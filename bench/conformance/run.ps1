# bench/conformance: the nightly conformance run (ADR 0012; REQ-API-001, REQ-API-002).
#
#   powershell -File bench\conformance\run.ps1 [-Root DIR] [-ImageDir DIR]
#
# Run by the scheduled task that register-task.ps1 creates, or by hand. See README.md for
# what it does. Exit code: 0 every suite passed, 1 a suite failed or the run could not
# start, 2 skipped (the machine is busy, or CI for the commit has not finished).
#
# Isolation: everything is under -Root (default %USERPROFILE%\hb-conformance; not under
# %LOCALAPPDATA%, which an MSIX-packaged caller would redirect). The engines have their
# own HYPERBUTLER_HOME, DOCKER_CONFIG and pipe; the user's own hyperbutler, ~/.docker and
# Docker Desktop are not read or touched.
#
# The parent run (no -Updated) updates the checkout and starts the checkout's copy with
# the parameters below. Keep them compatible: a renamed or removed one breaks the night
# after it lands, until the task's own copy is updated by that run.

[CmdletBinding()]
param(
    [string]$Root = (Join-Path $env:USERPROFILE 'hb-conformance'),
    [string]$Repo = 'https://github.com/Higangssh/hyperbutler.git',
    [string]$Ref = 'origin/main',
    # Used when the commit's CI run has no guest-image artifact (kept 14 days).
    [string]$ImageDir = (Join-Path $env:ProgramFiles 'hyperbutler\image'),
    # The docker CLI; its folder's cli-plugins hold compose and buildx.
    [string]$Docker = (Join-Path $env:ProgramFiles 'hyperbutler\clients\docker.exe'),
    [int]$Keep = 30,
    [switch]$SkipTools,
    # Set by the script itself after updating the checkout.
    [switch]$Updated
)

$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest

$Root = [IO.Path]::GetFullPath($Root)
foreach ($real in @((Join-Path $env:LOCALAPPDATA 'hyperbutler'), (Join-Path $env:USERPROFILE '.docker'))) {
    if ($Root -ieq $real -or $Root.StartsWith("$real\", [StringComparison]::OrdinalIgnoreCase)) { throw "-Root must not be $real" }
}
$src = Join-Path $Root 'src'
$results = Join-Path $Root 'results'
New-Item -ItemType Directory -Force $Root, $results | Out-Null
$repoSlug = 'Higangssh/hyperbutler'

function Write-Json([string]$path, $o) { [IO.File]::WriteAllText($path, ($o | ConvertTo-Json -Depth 5)) }

function Write-Skip([string]$why) {
    Write-Host "skipped: $why"
    Write-Json (Join-Path $results 'last-skip.json') ([ordered]@{ time = (Get-Date).ToString('o'); status = 'skipped'; reason = $why })
    exit 2
}

# A failure nobody sees is no better than no run: a Windows notification for the
# signed-in user. Local only; one that cannot be shown is not an error.
function Show-Failure([string]$title, [string]$body) {
    try {
        [void][Windows.UI.Notifications.ToastNotificationManager, Windows.UI.Notifications, ContentType = WindowsRuntime]
        $xml = [Windows.UI.Notifications.ToastNotificationManager]::GetTemplateContent([Windows.UI.Notifications.ToastTemplateType]::ToastText02)
        $texts = $xml.GetElementsByTagName('text')
        [void]$texts.Item(0).AppendChild($xml.CreateTextNode($title))
        [void]$texts.Item(1).AppendChild($xml.CreateTextNode($body))
        $appId = '{1AC14E77-02E7-4E5D-B744-2EB1AE5198B7}\WindowsPowerShell\v1.0\powershell.exe'
        [Windows.UI.Notifications.ToastNotificationManager]::CreateToastNotifier($appId).Show([Windows.UI.Notifications.ToastNotification]::new($xml))
    } catch { Write-Host "no notification: $_" }
}

# A failure before the child's results exist still has to show in latest.json.
function Write-BootstrapFailure([string]$why) {
    Write-Host "failed: $why"
    Show-Failure 'hyperbutler conformance could not run' $why
    $o = [ordered]@{ time = (Get-Date).ToString('o'); status = 'fail'; reason = $why; log = (Join-Path $results 'bootstrap.log') }
    Write-Json (Join-Path $results 'latest.json') $o
    exit 1
}

# --- 1. skip while the machine is busy ---------------------------------------------------

function Test-Busy {
    # A soak needs the machine quiet: a task (in any folder) or a soak started by hand.
    $soak = @(Get-ScheduledTask -TaskPath '\*' -TaskName 'hb-soak-*' -ErrorAction SilentlyContinue | Where-Object { $_.State -eq 'Running' })
    if ($soak.Count -gt 0) { return "a soak task is running ($($soak[0].TaskName))" }
    $proc = @(Get-Process -Name 'soak' -ErrorAction SilentlyContinue)
    if ($proc.Count -gt 0) { return "a soak process is running (pid $($proc[0].Id))" }
    $null
}

$lockPath = Join-Path $Root 'run.lock'
try { $lock = [IO.File]::Open($lockPath, 'OpenOrCreate', 'ReadWrite', 'None') }
catch { Write-Skip 'another conformance run holds run.lock' }

# --- 2. the commit under test (the parent run) -------------------------------------------

if (-not $Updated) {
    $busy = Test-Busy
    if ($busy) { Write-Skip $busy }
    $bootLog = Join-Path $results 'bootstrap.log'
    Start-Transcript -Path $bootLog | Out-Null
    try {
        function Invoke-Git([string[]]$argv) {
            & git -C $src @argv
            if ($LASTEXITCODE -ne 0) { throw "git $($argv -join ' '): exit $LASTEXITCODE" }
        }
        if (-not (Test-Path (Join-Path $src '.git'))) {
            & git clone --quiet $Repo $src
            if ($LASTEXITCODE -ne 0) { throw "git clone $Repo failed" }
        }
        Invoke-Git @('fetch', '--quiet', '--prune', 'origin')
        # A run killed in the middle of a checkout or clean leaves a dirty tree.
        Invoke-Git @('reset', '--quiet', '--hard')
        Invoke-Git @('checkout', '--quiet', '--detach', $Ref)
        Invoke-Git @('clean', '--quiet', '-fdx')
    } catch {
        Stop-Transcript | Out-Null
        $lock.Dispose()
        Write-BootstrapFailure "updating $src to ${Ref}: $_"
    }
    Stop-Transcript | Out-Null
    # Run the copy of this script that belongs to the commit under test.
    $lock.Dispose()
    $next = Join-Path $src 'bench\conformance\run.ps1'
    $argv = @('-NoProfile', '-ExecutionPolicy', 'Bypass', '-File', $next, '-Updated',
        '-Root', $Root, '-Repo', $Repo, '-Ref', $Ref, '-ImageDir', $ImageDir, '-Docker', $Docker, '-Keep', "$Keep")
    if ($SkipTools) { $argv += '-SkipTools' }
    & powershell.exe @argv
    $code = $LASTEXITCODE
    # 0, 1 and 2 are the child's own answers; anything else means it did not get that far
    # (a parameter it no longer takes, a parse error) and wrote no result.
    if ($code -notin 0, 1, 2) { Write-BootstrapFailure "the checkout's run.ps1 exited $code before writing a result" }
    exit $code
}

# --- the child: from here on the code is the commit's own --------------------------------

$sha = (& git -C $src rev-parse HEAD).Trim()
$subject = (& git -C $src log -1 --format=%s).Trim()
$stamp = Get-Date -Format 'yyyyMMdd-HHmmss'
$out = Join-Path $results $stamp
$suites = New-Object System.Collections.ArrayList
$summary = [ordered]@{ time = (Get-Date).ToString('o'); commit = $sha; subject = $subject; ref = $Ref }
$t0 = Get-Date

function Add-Suite([string]$name, [string]$status, [string]$note, [double]$seconds) {
    [void]$suites.Add([pscustomobject]@{ suite = $name; status = $status; note = $note; seconds = [math]::Round($seconds) })
    Write-Host ("== {0}: {1} {2}" -f $name, $status.ToUpper(), $note)
}

# Run a script in a child powershell.exe with a time limit, its output to the host (and
# so to the transcript). On a timeout the child's process tree is killed.
function Invoke-Suite([string]$script, [string[]]$argv, [int]$minutes) {
    $all = @('-NoProfile', '-ExecutionPolicy', 'Bypass', '-File', $script) + $argv
    $psi = New-Object System.Diagnostics.ProcessStartInfo
    $psi.FileName = 'powershell.exe'
    $psi.Arguments = ($all | ForEach-Object { if ($_ -eq '' -or $_ -match '[\s"]') { '"' + ($_ -replace '"', '\"') + '"' } else { $_ } }) -join ' '
    $psi.UseShellExecute = $false
    $psi.RedirectStandardOutput = $true
    $psi.RedirectStandardError = $true
    $p = [System.Diagnostics.Process]::Start($psi)
    $so = $p.StandardOutput.ReadToEndAsync()
    $se = $p.StandardError.ReadToEndAsync()
    $timedOut = -not $p.WaitForExit($minutes * 60000)
    if ($timedOut) {
        $ErrorActionPreference = 'Continue'
        & "$env:SystemRoot\System32\taskkill.exe" /T /F /PID $p.Id 2>&1 | Out-Null
        $ErrorActionPreference = 'Stop'
        [void]$p.WaitForExit(30000)
    }
    [void]$so.Wait(10000)
    [void]$se.Wait(10000)
    $text = $(if ($so.IsCompleted) { $so.Result } else { '' }) + $(if ($se.IsCompleted) { $se.Result } else { '' })
    Write-Host $text
    [pscustomobject]@{ Code = if ($timedOut) { -1 } else { $p.ExitCode }; TimedOut = $timedOut; Text = $text }
}

function Status($r) { if ($r.TimedOut) { 'timeout' } elseif ($r.Code -eq 0) { 'pass' } else { 'fail' } }

# The environment of the engine and the suites; restored afterwards.
function Set-Vars([hashtable]$vars) {
    $saved = @{}
    foreach ($k in $vars.Keys) { $saved[$k] = [Environment]::GetEnvironmentVariable($k); [Environment]::SetEnvironmentVariable($k, $vars[$k]) }
    $saved
}

# Stop an engine left in this home by an earlier run that was killed before its own stop
# (the engine outlives its parent by design). `stop` of a stopped engine exits 0.
function Stop-Leftover([string]$hb, [string]$engHome) {
    if (-not (Test-Path (Join-Path $engHome 'state.json'))) { return }
    $saved = Set-Vars @{ HYPERBUTLER_HOME = $engHome; HYPERBUTLER_NO_LAUNCHER = '1' }
    try {
        & $hb stop | Out-Host
        if ($LASTEXITCODE -ne 0) { throw "an engine is left in $engHome and hyperbutler stop exited $LASTEXITCODE" }
    } finally { [void](Set-Vars $saved) }
}

# After a start, the engine must be the one just built: a start that finds an engine
# running reports success without starting anything.
function Assert-OurEngine([string]$hb, [string]$engHome, [string]$startOutput) {
    if ($startOutput -match 'already running') { throw "a stale engine was running in ${home}: $startOutput" }
    $st = Get-Content (Join-Path $engHome 'state.json') -Raw | ConvertFrom-Json
    if ([IO.Path]::GetFullPath($st.executable) -ine [IO.Path]::GetFullPath($hb)) { throw "the engine in $engHome is $($st.executable), not $hb" }
}

# --- 3a. is there a guest image for this commit? (before any result is written) ----------
# Everything the guest image is built from: the guest's own code, the packages of this
# module it links (internal/), the module's dependencies, and the image recipe. This
# over-approximates (any internal/ change counts); a needless download costs minutes.
$guestPaths = @('guest', 'internal', 'go.mod', 'go.sum', 'scripts/guest-image', '.github/workflows/guest-image.yml')
$imageCache = Join-Path $Root 'image'
$imageStamp = Join-Path $imageCache 'from-commit.txt'
$image = $null
$imageNote = ''
$runs = @()
# Windows PowerShell turns a native command's redirected stderr into errors, which Stop
# would make fatal: these may print to stderr and are judged by exit code.
$ErrorActionPreference = 'Continue'
if (Test-Path $imageStamp) {
    $from = (Get-Content $imageStamp -Raw).Trim()
    & git -C $src diff --quiet $from $sha -- @guestPaths 2>$null
    if ($LASTEXITCODE -eq 0) { $image = $imageCache; $imageNote = "CI artifact of $($from.Substring(0, 7)) (no guest input changed since)" }
}
if (-not $image) {
    $j = & gh run list --repo $repoSlug --workflow ci.yml --commit $sha --limit 5 --json databaseId,status,conclusion 2>$null
    if ($LASTEXITCODE -eq 0 -and $j) { $runs = @(($j -join "`n") | ConvertFrom-Json | ForEach-Object { $_ }) }
}
$ErrorActionPreference = 'Stop'
$ok = @($runs | Where-Object { $_.status -eq 'completed' -and $_.conclusion -eq 'success' })
$pending = @($runs | Where-Object { $_.status -ne 'completed' })
if (-not $image -and $ok.Count -eq 0 -and $pending.Count -gt 0) {
    # Testing new host code against an older guest is a configuration nobody ships; the
    # next night tests this commit or a later one.
    $lock.Dispose()
    Write-Skip "CI for $($sha.Substring(0, 7)) has not finished (run $($pending[0].databaseId))"
}

New-Item -ItemType Directory -Force $out | Out-Null
Start-Transcript -Path (Join-Path $out 'run.log') | Out-Null
$exitCode = 1
try {
    Write-Host "commit $sha $subject"

    # --- 3b. the guest image -----------------------------------------------------------------
    if (-not $image) {
        if ($ok.Count -gt 0) {
            $runId = $ok[0].databaseId
            $dl = Join-Path $Root 'image-new'
            Remove-Item -Recurse -Force $dl -ErrorAction SilentlyContinue
            $ErrorActionPreference = 'Continue'
            & gh run download $runId --repo $repoSlug -n guest-image -D $dl
            $dlCode = $LASTEXITCODE
            $ErrorActionPreference = 'Stop'
            if ($dlCode -eq 0) {
                $bad = @()
                foreach ($line in Get-Content (Join-Path $dl 'SHA256SUMS')) {
                    if ($line -notmatch '^([0-9a-f]{64})\s+\*?(.+)$') { continue }
                    $f = Join-Path $dl $Matches[2]
                    if (-not (Test-Path $f) -or (Get-FileHash -Algorithm SHA256 $f).Hash -ine $Matches[1]) { $bad += $Matches[2] }
                }
                if ($bad.Count -eq 0) {
                    Remove-Item -Recurse -Force $imageCache -ErrorAction SilentlyContinue
                    Move-Item $dl $imageCache
                    [IO.File]::WriteAllText($imageStamp, $sha)
                    $image = $imageCache
                    $imageNote = "CI artifact of this commit (run $runId)"
                } else { $imageNote = "the guest-image artifact of run $runId failed SHA256SUMS ($($bad -join ', ')); " }
            } else { $imageNote = "downloading the guest-image artifact of run $runId failed (expired?); " }
        } elseif ($runs.Count -gt 0) {
            $imageNote = "CI for this commit did not pass ($($runs[0].conclusion)); "
        } else {
            $imageNote = 'no CI run for this commit; '
        }
    }
    if (-not $image) {
        $image = $ImageDir
        $imageNote += "fell back to -ImageDir $ImageDir"
    }
    $summary.image = $imageNote
    Write-Host "guest image: $imageNote"

    # --- 4. build ----------------------------------------------------------------------------
    $bin = Join-Path $Root 'bin'
    New-Item -ItemType Directory -Force $bin | Out-Null
    $hb = Join-Path $bin 'hyperbutler.exe'
    $engineHome = Join-Path $Root 'engine-home'
    $toolsRoot = Join-Path $Root 'tools'
    # Stop leftovers with the binary that started them, before replacing it.
    if (Test-Path $hb) {
        Stop-Leftover $hb $engineHome
        Stop-Leftover $hb (Join-Path $toolsRoot 'engine-home')
    }
    Push-Location $src
    try {
        & go build -o $hb ./cmd/hyperbutler
        if ($LASTEXITCODE -ne 0) { throw 'go build ./cmd/hyperbutler failed' }
    } finally { Pop-Location }
    $summary.hyperbutler = ((& $hb version) -split "`r?`n")[0]
    $summary.dockerCli = "$((& $Docker --version) -join ' ') ($Docker)"
    # The clients under test are the installed release's, not this commit's
    # dist/clients.lock; say which, so a difference is visible.
    $lockFile = Join-Path $src 'dist\clients.lock'
    if (Test-Path $lockFile) { $summary.clientsLock = ((Get-Content $lockFile | Where-Object { $_ -match '\S' -and $_ -notmatch '^\s*#' }) -join '; ') }

    # --- 5. bench/compat and bench/compose, through the hyperbutler context ------------------
    # The engine keeps its home between runs (its image cache spares Docker Hub's pull
    # limit); the suites remove what they create.
    $dockerConfig = Join-Path $Root 'docker-config'
    New-Item -ItemType Directory -Force $dockerConfig | Out-Null
    $plugins = Join-Path (Split-Path $Docker) 'cli-plugins'
    [IO.File]::WriteAllText((Join-Path $dockerConfig 'config.json'), (@{ cliPluginsExtraDirs = @($plugins) } | ConvertTo-Json))
    # No DOCKER_HOST: start creates and selects the hyperbutler context, in this
    # DOCKER_CONFIG, and the suites reach the engine through it, as a user's CLI does.
    $saved = Set-Vars @{
        HYPERBUTLER_HOME = $engineHome; DOCKER_CONFIG = $dockerConfig; HYPERBUTLER_NO_LAUNCHER = '1'
        DOCKER_HOST = $null; DOCKER_CONTEXT = $null
    }
    $started = $false
    try {
        $t = Get-Date
        $startOut = (& $hb start --image-dir $image --pipe '\\.\pipe\hb_conformance' --backend hcs --memory 4GiB --disk-size 32GiB) -join "`n"
        Write-Host $startOut
        if ($LASTEXITCODE -ne 0) { throw "hyperbutler start: exit $LASTEXITCODE" }
        $started = $true
        Assert-OurEngine $hb $engineHome $startOut
        $ctx = (& $Docker context show).Trim()
        if ($ctx -ne 'hyperbutler') { throw "docker context show says '$ctx', not hyperbutler" }
        $summary.dockerd = (& $Docker version --format '{{.Server.Version}} (API {{.Server.APIVersion}})').Trim()
        Add-Suite 'engine start, hyperbutler context' 'pass' "$([math]::Round(((Get-Date) - $t).TotalSeconds, 1)) s" ((Get-Date) - $t).TotalSeconds

        $t = Get-Date
        $r = Invoke-Suite (Join-Path $src 'bench\compat\run.ps1') @('-Docker', $Docker, '-Out', (Join-Path $out 'compat')) 30
        $n = ''
        $cj = Join-Path $out 'compat\compat.json'
        if (Test-Path $cj) {
            # Windows PowerShell's ConvertFrom-Json returns a JSON array as one object;
            # the pipeline unrolls it.
            $c = @(Get-Content $cj -Raw | ConvertFrom-Json | ForEach-Object { $_ })
            $bad = @($c | Where-Object { -not $_.ok } | ForEach-Object { $_.name })
            $n = "$($c.Count - $bad.Count)/$($c.Count) checks"
            if ($bad.Count -gt 0) { $n += "; failed: $($bad -join '; ')" }
        }
        Add-Suite 'bench/compat (docker CLI)' (Status $r) $n ((Get-Date) - $t).TotalSeconds

        $t = Get-Date
        $r = Invoke-Suite (Join-Path $src 'bench\compose\run.ps1') @('-Docker', $Docker) 20
        $failedChecks = @($r.Text -split "`r?`n" | Where-Object { $_ -match '^FAIL' }) -join '; '
        Add-Suite 'bench/compose (docker compose)' (Status $r) $failedChecks ((Get-Date) - $t).TotalSeconds
    } catch {
        Add-Suite 'engine' 'fail' "$_" 0
    } finally {
        if ($started) { & $hb stop | Out-Host }
        [void](Set-Vars $saved)
    }

    # --- 6. bench/compat-tools ---------------------------------------------------------------
    if (-not $SkipTools) {
        $t = Get-Date
        # -SkipOptIn: the opt-in would hold \\.\pipe\docker_engine for the whole machine.
        $r = Invoke-Suite (Join-Path $src 'bench\compat-tools\run.ps1') @('-ImageDir', $image, '-Hyperbutler', $hb, '-Docker', $Docker,
            '-Root', $toolsRoot, '-Pipe', 'hb_conformance_tools', '-Out', (Join-Path $out 'compat-tools'), '-SkipOptIn') 90
        $n = ''
        $tj = Join-Path $out 'compat-tools\results.json'
        if (Test-Path $tj) {
            $tools = @((Get-Content $tj -Raw | ConvertFrom-Json).tools | ForEach-Object { $_ })
            $n = (@('pass', 'fail', 'skipped') | ForEach-Object { $s = $_; "$s $(@($tools | Where-Object { $_.status -eq $s }).Count)" }) -join ', '
            $f = @($tools | Where-Object { $_.status -eq 'fail' } | ForEach-Object { $_.id })
            if ($f.Count -gt 0) { $n += "; failed: $($f -join ', ')" }
            $sk = @($tools | Where-Object { $_.status -eq 'skipped' } | ForEach-Object { $_.id })
            if ($sk.Count -gt 0) { $n += "; skipped: $($sk -join ', ')" }
        }
        Add-Suite 'bench/compat-tools (Testcontainers, SDKs, Dev Containers)' (Status $r) $n ((Get-Date) - $t).TotalSeconds
        if ($r.TimedOut) { Stop-Leftover $hb (Join-Path $toolsRoot 'engine-home') }
    }

    $exitCode = if (@($suites | Where-Object { $_.status -ne 'pass' }).Count -eq 0) { 0 } else { 1 }
} catch {
    Add-Suite 'run' 'fail' "$_" 0
    $exitCode = 1
} finally {
    $summary.status = if ($exitCode -eq 0) { 'pass' } else { 'fail' }
    $summary.minutes = [math]::Round(((Get-Date) - $t0).TotalMinutes, 1)
    $summary.suites = @($suites)
    $winKey = Get-ItemProperty 'HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion'
    $summary.windows = "$(if ([int]$winKey.CurrentBuildNumber -ge 22000) { $winKey.ProductName -replace 'Windows 10', 'Windows 11' } else { $winKey.ProductName }) $($winKey.DisplayVersion) build $($winKey.CurrentBuildNumber).$($winKey.UBR)"

    $md = New-Object System.Text.StringBuilder
    [void]$md.AppendLine("# Conformance run ${stamp}: $($summary.status.ToUpper())")
    [void]$md.AppendLine()
    foreach ($k in @('commit', 'subject', 'image', 'hyperbutler', 'dockerd', 'dockerCli', 'clientsLock', 'windows', 'minutes')) {
        if ($summary.Contains($k)) { [void]$md.AppendLine("- ${k}: $($summary[$k])") }
    }
    [void]$md.AppendLine()
    [void]$md.AppendLine('| Suite | Result | Note | Seconds |')
    [void]$md.AppendLine('|---|---|---|---|')
    foreach ($s in $suites) { [void]$md.AppendLine("| $($s.suite) | $($s.status) | $(($s.note -replace '\|', '\|') -replace "\r?\n", ' ') | $($s.seconds) |") }
    [IO.File]::WriteAllText((Join-Path $out 'summary.md'), $md.ToString())
    Write-Json (Join-Path $out 'summary.json') $summary
    Write-Json (Join-Path $results 'latest.json') $summary
    if ($exitCode -eq 0) { Write-Json (Join-Path $results 'last-pass.json') $summary }

    Get-ChildItem $results -Directory | Sort-Object Name -Descending | Select-Object -Skip $Keep |
        ForEach-Object { Remove-Item -Recurse -Force $_.FullName -ErrorAction SilentlyContinue }
    Write-Host ''
    Write-Host $md.ToString()
    # A failure nobody sees is no better than no run: tell the signed-in user. Local only;
    # a notification that cannot be shown is not an error.
    if ($exitCode -ne 0) {
        Show-Failure "hyperbutler conformance FAILED on $($sha.Substring(0, 7))" ((@($suites | Where-Object { $_.status -ne 'pass' } | ForEach-Object { $_.suite }) -join ', ') + " - $out")
    }
    Stop-Transcript | Out-Null
    $lock.Dispose()
}
exit $exitCode
