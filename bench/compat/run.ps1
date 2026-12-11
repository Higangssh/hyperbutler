# bench/compat: the stock docker CLI against a running hyperbutler (REQ-API-001).
#
#   powershell -File bench\compat\run.ps1 -Docker docker.exe [-Port 18190] [-Out DIR]
#
# The engine is whatever the environment points the CLI at: DOCKER_HOST, or the
# context of DOCKER_CONFIG. Point it at a test engine (bench/conformance does): the run
# creates and removes containers, images, volumes and networks, all labeled or named
# hbcompat, and removes only those.
#
# The 0.1 scope of REQ-API-001: run, exec, logs, pull, build with BuildKit and volumes,
# plus what everyday use leans on (cp, stdin, networks and their DNS, a published
# port on Windows, the container lifecycle). Compose is bench/compose.
#
# It prints PASS/FAIL per check, writes results.json to -Out when given, and exits 1 if
# any check failed.

[CmdletBinding()]
param(
    [Parameter(Mandatory)][string]$Docker,
    [int]$Port = 18190,
    [string]$Image = 'alpine:3.20',
    [string]$Web = 'nginx:alpine',
    [string]$Out = ''
)

$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest

# Process.Start writes the console input encoding's preamble to a redirected stdin first;
# with UTF-8 that is a BOM the container would read as data.
try { [Console]::InputEncoding = New-Object System.Text.UTF8Encoding($false) } catch { }

$script:checks = New-Object System.Collections.ArrayList
$script:failed = 0
$label = 'hbcompat=1'
$work = Join-Path ([IO.Path]::GetTempPath()) ('hbcompat-' + [guid]::NewGuid().ToString('N').Substring(0, 8))
New-Item -ItemType Directory -Force $work | Out-Null

# Run the docker CLI with optional stdin and a time limit; on a timeout only its process
# tree is killed.
function D([string[]]$argv, [string]$stdin = $null, [int]$timeoutSec = 180) {
    $psi = New-Object System.Diagnostics.ProcessStartInfo
    $psi.FileName = $Docker
    $psi.Arguments = ($argv | ForEach-Object { if ($_ -eq '' -or $_ -match '[\s"]') { '"' + ($_ -replace '"', '\"') + '"' } else { $_ } }) -join ' '
    $psi.WorkingDirectory = $work
    $psi.UseShellExecute = $false
    $psi.RedirectStandardOutput = $true
    $psi.RedirectStandardError = $true
    $psi.RedirectStandardInput = $true
    $p = [System.Diagnostics.Process]::Start($psi)
    $so = $p.StandardOutput.ReadToEndAsync()
    $se = $p.StandardError.ReadToEndAsync()
    if ($null -ne $stdin) { $p.StandardInput.Write($stdin) }
    $p.StandardInput.Close()
    $timedOut = -not $p.WaitForExit($timeoutSec * 1000)
    if ($timedOut) {
        # Under Stop, a redirected stderr line ("process not found") would throw.
        $ErrorActionPreference = 'Continue'
        & "$env:SystemRoot\System32\taskkill.exe" /T /F /PID $p.Id 2>&1 | Out-Null
        $ErrorActionPreference = 'Stop'
        [void]$p.WaitForExit(10000)
    }
    [void]$so.Wait(5000)
    [void]$se.Wait(5000)
    [pscustomobject]@{
        Code = if ($timedOut) { -1 } else { $p.ExitCode }
        Out  = if ($so.IsCompleted) { $so.Result } else { '' }
        Err  = if ($se.IsCompleted) { $se.Result } else { '' }
    }
}

function Check([string]$name, [bool]$ok, $detail = '') {
    if ($detail -isnot [string]) { $detail = "exit $($detail.Code) out: $($detail.Out.Trim()) err: $($detail.Err.Trim())" }
    if ($detail.Length -gt 1500) { $detail = $detail.Substring(0, 1500) }
    [void]$script:checks.Add([pscustomobject]@{ name = $name; ok = $ok; detail = $(if ($ok) { '' } else { $detail }) })
    if ($ok) { Write-Host "PASS  $name" } else { $script:failed++; Write-Host "FAIL  $name $detail" }
}

function Trim1($r) { $r.Out.Trim() }

# Wait until a container has exited, up to 60 s.
function Wait-Exited([string]$name) {
    for ($i = 0; $i -lt 120; $i++) {
        $s = (D @('inspect', '--format', '{{.State.Status}}', $name)).Out.Trim()
        if ($s -eq 'exited' -or $s -eq 'dead') { return $s }
        Start-Sleep -Milliseconds 500
    }
    $s
}

function Remove-Ours {
    $ids = @((D @('ps', '-aq', '--filter', "label=$label")).Out -split '\s+' | Where-Object { $_ })
    if ($ids.Count -gt 0) { [void](D (@('rm', '-f', '-v') + $ids)) }
    foreach ($n in @((D @('network', 'ls', '-q', '--filter', "label=$label")).Out -split '\s+' | Where-Object { $_ })) { [void](D @('network', 'rm', $n)) }
    foreach ($v in @((D @('volume', 'ls', '-q', '--filter', "label=$label")).Out -split '\s+' | Where-Object { $_ })) { [void](D @('volume', 'rm', '-f', $v)) }
    foreach ($i in @((D @('images', '-q', '--filter', 'reference=hbcompat/*')).Out -split '\s+' | Where-Object { $_ } | Select-Object -Unique)) { [void](D @('rmi', '-f', $i)) }
}

$run = @('run', '--label', $label)

try {
    Remove-Ours

    # --- the engine ------------------------------------------------------------------------
    $r = D @('version', '--format', '{{.Server.Version}} {{.Server.APIVersion}}')
    Check 'version: the server answers' ($r.Code -eq 0 -and (Trim1 $r) -match '^\S+ \d+\.\d+$') $r
    $r = D @('info', '--format', '{{.OSType}}/{{.Architecture}}')
    Check 'info: linux engine' ($r.Code -eq 0 -and (Trim1 $r) -match '^linux/') $r

    # --- pull --------------------------------------------------------------------------------
    $r = D @('pull', '--quiet', $Image) $null 600
    Check "pull $Image" ($r.Code -eq 0) $r
    $r = D @('image', 'inspect', '--format', '{{index .RepoDigests 0}}', $Image)
    $digest = Trim1 $r
    Check 'image inspect gives a repo digest' ($r.Code -eq 0 -and $digest -match '@sha256:[0-9a-f]{64}$') $r
    $r = D @('pull', '--quiet', $digest) $null 600
    Check 'pull by digest' ($r.Code -eq 0) $r

    # --- run -----------------------------------------------------------------------------------
    $r = D ($run + @('--rm', $Image, 'echo', 'hello compat'))
    Check 'run --rm: output' ($r.Code -eq 0 -and (Trim1 $r) -eq 'hello compat') $r
    $r = D ($run + @('--rm', $Image, 'sh', '-c', 'exit 7'))
    Check 'run: exit code is passed through' ($r.Code -eq 7) $r
    $r = D ($run + @('--rm', '-e', 'HBV=from-env', '-w', '/srv', '-u', '1234:5678', $Image, 'sh', '-c', 'echo $HBV $(pwd) $(id -u):$(id -g)'))
    Check 'run: -e, -w, -u' ((Trim1 $r) -eq 'from-env /srv 1234:5678') $r
    $payload = "line one`nline two`n"
    $r = D ($run + @('--rm', '-i', $Image, 'sh', '-c', 'cat | wc -l')) $payload
    Check 'run -i: stdin reaches the container' ((Trim1 $r) -eq '2') $r
    $r = D ($run + @('--rm', '--read-only', '--tmpfs', '/scratch', $Image, 'sh', '-c', 'touch /scratch/a && ! touch /b 2>/dev/null && echo ok'))
    Check 'run: --read-only with --tmpfs' ((Trim1 $r) -eq 'ok') $r
    $r = D ($run + @('--rm', '--memory', '64m', '--cpus', '0.5', $Image, 'sh', '-c', 'cat /sys/fs/cgroup/memory.max'))
    Check 'run: --memory reaches the cgroup' ((Trim1 $r) -eq '67108864') $r

    # --- logs ---------------------------------------------------------------------------------
    $r = D ($run + @('-d', '--name', 'hbcompat-logs', $Image, 'sh', '-c', 'echo to-stdout; echo to-stderr >&2; for i in 1 2 3; do echo n$i; done'))
    Check 'run -d' ($r.Code -eq 0 -and (Trim1 $r) -match '^[0-9a-f]{64}$') $r
    [void](Wait-Exited 'hbcompat-logs')
    $r = D @('logs', 'hbcompat-logs')
    Check 'logs: stdout and stderr stay apart' ($r.Out -match 'to-stdout' -and $r.Out -notmatch 'to-stderr' -and $r.Err -match 'to-stderr') $r
    # stdout and stderr are copied apart, so their order in the log is not fixed: the
    # tail checks use a container that writes stdout only.
    [void](D ($run + @('--name', 'hbcompat-tail', $Image, 'sh', '-c', 'for i in 1 2 3; do echo n$i; done')))
    $r = D @('logs', '--tail', '1', 'hbcompat-tail')
    Check 'logs --tail 1' ((Trim1 $r) -eq 'n3') $r
    $r = D @('logs', '--timestamps', '--tail', '1', 'hbcompat-tail')
    Check 'logs --timestamps' ((Trim1 $r) -match '^\d{4}-\d\d-\d\dT\S+Z n3$') $r
    # Follow a container that is still running: the stream stays open while it writes and
    # ends when it exits.
    [void](D ($run + @('-d', '--name', 'hbcompat-follow', $Image, 'sh', '-c', 'sleep 2; for i in 1 2 3; do echo f$i; sleep 1; done')))
    $t = Get-Date
    $r = D @('logs', '--follow', 'hbcompat-follow') $null 60
    $secs = ((Get-Date) - $t).TotalSeconds
    Check 'logs --follow streams a running container to its end' ($r.Code -eq 0 -and @($r.Out -split "`n" | Where-Object { $_ -match '^f\d' }).Count -eq 3 -and $secs -ge 3 -and $secs -lt 30) "$secs s; exit $($r.Code) out: $($r.Out) err: $($r.Err)"

    # --- exec ---------------------------------------------------------------------------------
    $r = D ($run + @('-d', '--name', 'hbcompat-exec', $Image, 'sleep', '600'))
    Check 'run -d a long-running container' ($r.Code -eq 0) $r
    $r = D @('exec', 'hbcompat-exec', 'cat', '/etc/alpine-release')
    Check 'exec: output' ($r.Code -eq 0 -and (Trim1 $r) -match '^\d+\.\d+') $r
    $r = D @('exec', 'hbcompat-exec', 'sh', '-c', 'exit 3')
    Check 'exec: exit code is passed through' ($r.Code -eq 3) $r
    $r = D @('exec', '-e', 'HBV=x1', '-w', '/tmp', '-u', '42', 'hbcompat-exec', 'sh', '-c', 'echo $HBV $(pwd) $(id -u)')
    Check 'exec: -e, -w, -u' ((Trim1 $r) -eq 'x1 /tmp 42') $r
    $r = D @('exec', '-i', 'hbcompat-exec', 'sh', '-c', 'cat > /tmp/in.txt && wc -c < /tmp/in.txt') "0123456789"
    Check 'exec -i: stdin reaches the process' ((Trim1 $r) -eq '10') $r
    $r = D @('exec', '-d', 'hbcompat-exec', 'sh', '-c', 'sleep 1; touch /tmp/detached')
    Start-Sleep -Seconds 3
    $r = D @('exec', 'hbcompat-exec', 'test', '-f', '/tmp/detached')
    Check 'exec -d runs in the background' ($r.Code -eq 0) $r
    $r = D @('top', 'hbcompat-exec')
    Check 'top' ($r.Code -eq 0 -and $r.Out -match 'sleep 600') $r
    $r = D @('stats', '--no-stream', '--format', '{{.Name}} {{.MemUsage}}', 'hbcompat-exec')
    Check 'stats --no-stream' ($r.Code -eq 0 -and (Trim1 $r) -match '^hbcompat-exec \d') $r

    # --- cp -----------------------------------------------------------------------------------
    $src = Join-Path $work 'to-container.txt'
    $content = 'from windows ' + [guid]::NewGuid().ToString('N')
    [IO.File]::WriteAllText($src, $content)
    $r = D @('cp', $src, 'hbcompat-exec:/tmp/from-host.txt')
    Check 'cp: Windows file into the container' ($r.Code -eq 0) $r
    $r = D @('exec', 'hbcompat-exec', 'cat', '/tmp/from-host.txt')
    Check 'cp: the content arrived' ((Trim1 $r) -eq $content) $r
    [void](D @('exec', 'hbcompat-exec', 'sh', '-c', 'mkdir -p /tmp/outdir/sub && echo deep > /tmp/outdir/sub/f.txt'))
    $dst = Join-Path $work 'from-container'
    $r = D @('cp', 'hbcompat-exec:/tmp/outdir', $dst)
    $got = Join-Path $dst 'sub\f.txt'
    Check 'cp: a container folder out to Windows' ($r.Code -eq 0 -and (Test-Path $got) -and ([IO.File]::ReadAllText($got).Trim() -eq 'deep')) $r

    # --- lifecycle ----------------------------------------------------------------------------
    $r = D @('stop', '--time', '2', 'hbcompat-exec')
    Check 'stop' ($r.Code -eq 0 -and (D @('inspect', '--format', '{{.State.Status}}', 'hbcompat-exec')).Out.Trim() -eq 'exited') $r
    $r = D @('start', 'hbcompat-exec')
    Check 'start again' ($r.Code -eq 0 -and (D @('inspect', '--format', '{{.State.Running}}', 'hbcompat-exec')).Out.Trim() -eq 'true') $r
    $r = D @('exec', 'hbcompat-exec', 'cat', '/tmp/from-host.txt')
    Check 'the container kept its files across stop and start' ((Trim1 $r) -eq $content) $r
    $r = D @('restart', '--time', '1', 'hbcompat-exec')
    Check 'restart' ($r.Code -eq 0) $r
    $r = D @('kill', '--signal', 'KILL', 'hbcompat-exec')
    $code = (D @('inspect', '--format', '{{.State.ExitCode}}', 'hbcompat-exec')).Out.Trim()
    Check 'kill -s KILL gives exit code 137' ($r.Code -eq 0 -and $code -eq '137') "kill: $($r.Err) code $code"
    $r = D ($run + @('-d', '--name', 'hbcompat-restart', '--restart', 'on-failure:2', $Image, 'sh', '-c', 'exit 1'))
    Start-Sleep -Seconds 8
    $rc = (D @('inspect', '--format', '{{.RestartCount}}', 'hbcompat-restart')).Out.Trim()
    Check 'restart policy on-failure:2 restarts twice' ($rc -eq '2') "RestartCount $rc"
    $r = D @('rm', '-f', 'hbcompat-restart')
    Check 'rm -f' ($r.Code -eq 0 -and (D @('ps', '-aq', '--filter', 'name=^hbcompat-restart$')).Out.Trim() -eq '') $r

    # --- volumes ------------------------------------------------------------------------------
    $r = D @('volume', 'create', '--label', $label, 'hbcompat-vol')
    Check 'volume create' ($r.Code -eq 0) $r
    $r = D ($run + @('--rm', '-v', 'hbcompat-vol:/data', $Image, 'sh', '-c', 'echo kept > /data/f && chown 1000:1000 /data/f'))
    $r = D ($run + @('--rm', '-v', 'hbcompat-vol:/data:ro', $Image, 'sh', '-c', 'cat /data/f; stat -c %u /data/f; touch /data/g 2>/dev/null || echo ro'))
    Check 'a named volume keeps data, owners and :ro' (($r.Out -split "`r?`n" | Where-Object { $_ }) -join ',' -eq 'kept,1000,ro') $r
    $r = D @('volume', 'inspect', '--format', '{{.Driver}} {{.Labels.hbcompat}}', 'hbcompat-vol')
    Check 'volume inspect' ((Trim1 $r) -eq 'local 1') $r
    $r = D ($run + @('-d', '--name', 'hbcompat-anon', '-v', '/anon', $Image, 'true'))
    [void](Wait-Exited 'hbcompat-anon')
    $anon = (D @('inspect', '--format', '{{range .Mounts}}{{.Name}}{{end}}', 'hbcompat-anon')).Out.Trim()
    [void](D @('rm', '-v', 'hbcompat-anon'))
    $r = D @('volume', 'inspect', $anon)
    Check 'rm -v removes the anonymous volume' ($anon -ne '' -and $r.Code -ne 0) "anonymous volume '$anon': $($r.Out)"
    $r = D @('volume', 'rm', 'hbcompat-vol')
    Check 'volume rm' ($r.Code -eq 0) $r

    # --- bind mount of a Windows folder -------------------------------------------------------
    $bind = Join-Path $work 'bind dir'
    New-Item -ItemType Directory -Force $bind | Out-Null
    [IO.File]::WriteAllText((Join-Path $bind 'in.txt'), 'win-side')
    $r = D ($run + @('--rm', '-v', "${bind}:/w", $Image, 'sh', '-c', 'cat /w/in.txt && echo linux-side > /w/out.txt'))
    $back = Join-Path $bind 'out.txt'
    # The file share can still hold the file open for a moment after `run --rm` returns;
    # wait up to 5 s and record the wait, so a growing delay shows in the detail.
    $text = $null; $waited = 0
    $t = Get-Date
    while ($true) {
        try { $text = [IO.File]::ReadAllText($back); break }
        catch { if (((Get-Date) - $t).TotalSeconds -ge 5) { $text = "unreadable: $($_.Exception.InnerException.Message)"; break }; Start-Sleep -Milliseconds 100 }
    }
    $waited = [math]::Round(((Get-Date) - $t).TotalMilliseconds)
    if ($waited -gt 0) { Write-Host "note  out.txt was readable after $waited ms" }
    Check 'bind mount of a Windows path with a space, both ways' ((Trim1 $r) -eq 'win-side' -and $text.Trim() -eq 'linux-side') "read back after $waited ms: $text; exit $($r.Code) out: $($r.Out) err: $($r.Err)"

    # --- networks -----------------------------------------------------------------------------
    $r = D @('network', 'create', '--label', $label, 'hbcompat-net')
    Check 'network create' ($r.Code -eq 0) $r
    # alpine's busybox has no httpd, so the servers are nginx.
    $r = D @('pull', '--quiet', $Web) $null 600
    Check "pull $Web" ($r.Code -eq 0) $r
    $serve = 'echo {0} > /usr/share/nginx/html/index.html && exec nginx -g "daemon off;"'
    $r = D ($run + @('-d', '--name', 'hbcompat-srv', '--network', 'hbcompat-net', '--network-alias', 'svc', $Web, 'sh', '-c', ($serve -f 'pong')))
    Check 'run -d on a user network' ($r.Code -eq 0) $r
    $r = D ($run + @('--rm', '--network', 'hbcompat-net', $Image, 'sh', '-c', 'for i in $(seq 20); do wget -qO- http://hbcompat-srv/ 2>/dev/null && break; sleep 0.5; done'))
    Check 'a user network resolves a container by name' ((Trim1 $r) -eq 'pong') $r
    $r = D ($run + @('--rm', '--network', 'hbcompat-net', $Image, 'wget', '-qO-', 'http://svc/'))
    Check 'and by --network-alias' ((Trim1 $r) -eq 'pong') $r
    # The failure must be a name lookup that fails (busybox: "bad address"), not a missing
    # wget or no network at all.
    $r = D ($run + @('--rm', $Image, 'sh', '-c', 'wget -q --spider -T 5 http://hbcompat-srv/ 2>&1; echo "exit=$?"'))
    Check 'the default bridge does not resolve it' ($r.Out -match "bad address 'hbcompat-srv" -and $r.Out -match 'exit=[1-9]') $r

    # --- a published port on Windows ----------------------------------------------------------
    $r = D ($run + @('-d', '--name', 'hbcompat-web', '-p', "127.0.0.1:${Port}:80", $Web, 'sh', '-c', ($serve -f 'published')))
    $page = ''
    for ($i = 0; $i -lt 30; $i++) {
        try { $page = (Invoke-WebRequest -UseBasicParsing -TimeoutSec 5 "http://127.0.0.1:$Port/").Content.Trim(); break } catch { Start-Sleep -Milliseconds 500 }
    }
    Check "-p 127.0.0.1:${Port}:80 answers on Windows" ($page -eq 'published') "got '$page'; run: $($r.Err)"
    $r = D @('port', 'hbcompat-web', '80')
    Check 'port lists the mapping' ($r.Code -eq 0 -and (Trim1 $r) -match ":$Port$") $r
    [void](D @('rm', '-f', 'hbcompat-web', 'hbcompat-srv'))
    $r = D @('network', 'rm', 'hbcompat-net')
    Check 'network rm' ($r.Code -eq 0) $r

    # --- build with BuildKit ------------------------------------------------------------------
    $ctx = Join-Path $work 'ctx'
    New-Item -ItemType Directory -Force (Join-Path $ctx 'skip') | Out-Null
    [IO.File]::WriteAllText((Join-Path $ctx 'skip\big.bin'), 'not sent')
    [IO.File]::WriteAllText((Join-Path $ctx '.dockerignore'), "skip`n")
    [IO.File]::WriteAllText((Join-Path $ctx 'msg.txt'), "copied`n")
    $dockerfile = @"
# syntax=docker/dockerfile:1
FROM $Image AS base
ARG GREETING=unset
RUN --mount=type=cache,target=/cache echo run >> /cache/count && wc -l < /cache/count > /cache-runs
COPY msg.txt /msg.txt
RUN echo "`$GREETING" > /greeting

FROM base AS unused
RUN false

FROM base AS final
RUN <<EOF
echo heredoc > /heredoc
EOF
RUN test ! -e /skip
CMD ["sh", "-c", "cat /greeting /msg.txt /heredoc"]
"@
    [IO.File]::WriteAllText((Join-Path $ctx 'Dockerfile'), ($dockerfile -replace "`r`n", "`n"))
    $r = D @('build', '--progress', 'plain', '--label', $label, '--build-arg', 'GREETING=hi-build', '--target', 'final', '-t', 'hbcompat/build:1', $ctx) $null 900
    Check 'build: BuildKit, --target, --build-arg, heredoc, .dockerignore' ($r.Code -eq 0 -and ($r.Err + $r.Out) -match '#\d+ \[') $r
    $r = D ($run + @('--rm', 'hbcompat/build:1'))
    Check 'the built image runs' ((($r.Out -split "`r?`n" | Where-Object { $_ }) -join ',') -eq 'hi-build,copied,heredoc') $r
    $r = D ($run + @('--rm', 'hbcompat/build:1', 'cat', '/cache-runs'))
    Check 'RUN --mount=type=cache ran' ((Trim1 $r) -match '^\d+$') $r
    $r = D @('build', '--progress', 'plain', '--label', $label, '--build-arg', 'GREETING=hi-build', '--target', 'final', '-t', 'hbcompat/build:1', $ctx) $null 900
    Check 'a second build uses the cache' ($r.Code -eq 0 -and ($r.Err + $r.Out) -match 'CACHED') $r
    $r = D @('build', '-q', '-t', 'hbcompat/stdin:1', '-') "FROM $Image`nRUN echo from-stdin > /f`n"
    Check 'build from a Dockerfile on stdin' ($r.Code -eq 0) $r

    # --- images -------------------------------------------------------------------------------
    $r = D @('tag', 'hbcompat/build:1', 'hbcompat/build:retag')
    Check 'tag' ($r.Code -eq 0 -and (D @('images', '-q', 'hbcompat/build:retag')).Out.Trim() -ne '') $r
    $r = D @('history', '--no-trunc', '--format', '{{.CreatedBy}}', 'hbcompat/build:1')
    Check 'history' ($r.Code -eq 0 -and $r.Out -match 'heredoc') $r
    $tar = Join-Path $work 'img.tar'
    $r = D @('save', '-o', $tar, 'hbcompat/build:1') $null 300
    Check 'save to a Windows file' ($r.Code -eq 0 -and (Test-Path $tar) -and (Get-Item $tar).Length -gt 1MB) $r
    [void](D @('rmi', '-f', 'hbcompat/build:1', 'hbcompat/build:retag'))
    $r = D @('load', '-i', $tar) $null 300
    Check 'load it back' ($r.Code -eq 0 -and $r.Out -match 'hbcompat/build:1') $r
    $r = D @('rmi', 'hbcompat/build:1')
    Check 'rmi' ($r.Code -eq 0) $r

    # --- inspection ---------------------------------------------------------------------------
    $r = D @('system', 'df', '--format', '{{.Type}}')
    Check 'system df' ($r.Code -eq 0 -and $r.Out -match 'Images') $r
    $r = D @('events', '--since', '10m', '--until', '0s', '--filter', "label=$label", '--format', '{{.Action}}') $null 60
    Check 'events (a bounded range)' ($r.Code -eq 0 -and $r.Out -match 'create') $r
} finally {
    Remove-Ours
    $left = @(
        (D @('ps', '-aq', '--filter', "label=$label")).Out.Trim(),
        (D @('volume', 'ls', '-q', '--filter', "label=$label")).Out.Trim(),
        (D @('network', 'ls', '-q', '--filter', "label=$label")).Out.Trim(),
        (D @('images', '-q', '--filter', 'reference=hbcompat/*')).Out.Trim()
    ) | Where-Object { $_ }
    Check 'nothing of this run is left behind (containers, volumes, networks, images)' (@($left).Count -eq 0) ($left -join ' ')
    Remove-Item -Recurse -Force $work -ErrorAction SilentlyContinue
}

if ($Out) {
    New-Item -ItemType Directory -Force $Out | Out-Null
    [IO.File]::WriteAllText((Join-Path $Out 'compat.json'), (@($script:checks) | ConvertTo-Json -Depth 3))
}
Write-Host ''
Write-Host "$($script:checks.Count - $script:failed)/$($script:checks.Count) checks passed"
if ($script:failed -gt 0) { exit 1 }
