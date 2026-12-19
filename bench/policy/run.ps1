# bench/policy: the managed policy end to end (REQ-POL-002, -003, -004; ADR 0013). A
# policy in HKLM, the broker that hashes it, the engine that sends it and the VM that
# enforces it, against the ways around it that a user has. See README.md.
#
#   powershell -File bench\policy\run.ps1 -Bin <dir> [-BaselineOnly]
#
# It asks for administrator rights once, at the start (UAC), for a second copy of this
# script that writes HKLM\SOFTWARE\Policies\hyperbutler for the second half and removes it
# again. Everything else runs as the user.

[CmdletBinding()]
param(
    [string]$Bin = '',            # hyperbutler.exe, hyperbutler-broker.exe and image\ of the tree under test
    [string]$Docker = 'C:\Program Files\hyperbutler\clients\docker.exe',
    [string]$Memory = '3GiB',
    [switch]$BaselineOnly,        # without the policy: no administrator rights needed
    # The elevated part, which this script starts itself.
    [switch]$HoldPolicy,
    [string]$Flag = '',
    [int]$OwnerPid = 0
)

$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest

$key = 'HKLM:\SOFTWARE\Policies\hyperbutler'
$allow = @('docker.io', 'ghcr.io', 'quay.io', 'mcr.microsoft.com', 'public.ecr.aws')

# --- the elevated part: the policy is there while the flag file is -----------------------

if ($HoldPolicy) {
    if (Test-Path $key) { throw "$key exists: this PC has a policy, which this bench must not touch" }
    $deadline = (Get-Date).AddMinutes(30)
    function Go-On { (Get-Date) -lt $deadline -and (Get-Process -Id $OwnerPid -ErrorAction SilentlyContinue) }
    while (-not (Test-Path -LiteralPath $Flag)) {
        if (-not (Go-On)) { exit 1 }
        Start-Sleep -Milliseconds 500
    }
    if (Test-Path $key) { throw "$key appeared: this bench must not touch it" }
    try {
        New-Item $key | Out-Null
        New-ItemProperty $key -Name BlockImageLoad -PropertyType DWord -Value 1 | Out-Null
        # As the Group Policy template writes it: the switch, and the entries in a subkey.
        New-Item "$key\RegistryAllowList" | Out-Null
        for ($i = 0; $i -lt $allow.Count; $i++) {
            New-ItemProperty "$key\RegistryAllowList" -Name ($i + 1) -PropertyType String -Value $allow[$i] | Out-Null
        }
        New-ItemProperty $key -Name RegistryAllowList -PropertyType DWord -Value 1 | Out-Null
        while ((Test-Path -LiteralPath $Flag) -and (Go-On)) { Start-Sleep -Milliseconds 500 }
    } finally {
        Remove-Item $key -Recurse -Force -ErrorAction SilentlyContinue
    }
    exit 0
}

# --- helpers -----------------------------------------------------------------------------

$script:failed = 0
$script:results = New-Object System.Collections.Generic.List[object]

function Invoke-Tool([string]$exe, [string[]]$argv, [string]$stdin = '', [int]$seconds = 240) {
    $psi = New-Object System.Diagnostics.ProcessStartInfo
    $psi.FileName = $exe
    $psi.Arguments = ($argv | ForEach-Object { if ($_ -eq '' -or $_ -match '[\s"]') { '"' + ($_ -replace '"', '\"') + '"' } else { $_ } }) -join ' '
    $psi.UseShellExecute = $false
    $psi.CreateNoWindow = $true
    $psi.RedirectStandardInput = $true
    $psi.RedirectStandardOutput = $true
    $psi.RedirectStandardError = $true
    $p = [System.Diagnostics.Process]::Start($psi)
    $out = $p.StandardOutput.ReadToEndAsync()
    $err = $p.StandardError.ReadToEndAsync()
    # Bytes: the stream's own writer would put a byte order mark first.
    $b = [Text.Encoding]::ASCII.GetBytes($stdin)
    try { $p.StandardInput.BaseStream.Write($b, 0, $b.Length); $p.StandardInput.Close() } catch { }
    if (-not $p.WaitForExit($seconds * 1000)) { $p.Kill(); $p.WaitForExit() }
    [pscustomobject]@{ Code = $p.ExitCode; Out = $out.Result; Err = $err.Result; All = $out.Result + $err.Result }
}

function Check([string]$name, [bool]$ok, [string]$detail = '') {
    $detail = ($detail -replace '\s+', ' ').Trim()
    if ($detail.Length -gt 400) { $detail = '...' + $detail.Substring($detail.Length - 400) }
    if ($ok) { Write-Host "PASS  $name"; $detail = '' } else { $script:failed++; Write-Host "FAIL  $name  $detail" }
    $script:results.Add([pscustomobject]@{ name = $name; ok = $ok; detail = $detail })
}

function HB([string[]]$argv) { Invoke-Tool $hyperbutler $argv }
function D([string[]]$argv, [string]$stdin = '') { Invoke-Tool $Docker (@('-H', $dockerHost) + $argv) $stdin }

# A user's certificate authority, as ca.extraFile takes it. It goes in no store.
function New-UserCA([string]$path) {
    $rsa = [Security.Cryptography.RSA]::Create(2048)
    $req = New-Object Security.Cryptography.X509Certificates.CertificateRequest('CN=hb bench policy user CA', $rsa,
        [Security.Cryptography.HashAlgorithmName]::SHA256, [Security.Cryptography.RSASignaturePadding]::Pkcs1)
    $req.CertificateExtensions.Add((New-Object Security.Cryptography.X509Certificates.X509BasicConstraintsExtension($true, $false, 0, $true)))
    $c = $req.CreateSelfSigned([DateTimeOffset]::Now.AddDays(-1), [DateTimeOffset]::Now.AddDays(2))
    $b64 = [Convert]::ToBase64String($c.RawData)
    $lines = for ($i = 0; $i -lt $b64.Length; $i += 64) { $b64.Substring($i, [Math]::Min(64, $b64.Length - $i)) }
    [IO.File]::WriteAllText($path, "-----BEGIN CERTIFICATE-----`n" + ($lines -join "`n") + "`n-----END CERTIFICATE-----`n")
    # A line from the middle, to find it in the VM's bundle.
    $lines[[int]($lines.Count / 2)]
}

# Test-Phase starts hyperbutler and makes every attempt. With the policy each must be
# refused by name; without it each must work, which shows that the policy, not something
# else, refuses them.
function Test-Phase([string]$label, [bool]$policy) {
    $r = HB @('start', '--broker', $brokerPipe, '--pipe', $pipe, '--no-context', '--memory', $Memory, '--disk-size', '64GiB')
    Check "${label}: hyperbutler start" ($r.Code -eq 0) $r.All
    if ($r.Code -ne 0) { return }
    try {
        $st = ((HB @('status', '--json')).Out | ConvertFrom-Json).state
        $mode = if ($st.PSObject.Properties['policyMode']) { $st.policyMode } else { '' }
        $want = if ($policy) { 'enforced' } else { '' }
        Check "${label}: the VM's policy mode is '$want'" ($mode -eq $want) "it is '$mode'"

        # Allowed registries, whose downloads come from other hosts (the gate's alias table).
        foreach ($ref in @('alpine:3.20', 'nginx:alpine', 'docker:29-cli', 'ghcr.io/linuxcontainers/alpine:latest', 'quay.io/podman/hello:latest',
                'mcr.microsoft.com/cbl-mariner/distroless/minimal:2.0', 'public.ecr.aws/docker/library/busybox:latest')) {
            $r = D @('pull', '-q', $ref)
            Check "${label}: pull $ref" ($r.Code -eq 0) $r.All
        }
        $r = D @('build', '-q', '--no-cache', '-') "FROM alpine:3.20`nRUN wget -qO- https://example.com >/dev/null`n"
        Check "${label}: a build whose RUN step uses the network" ($r.Code -eq 0) $r.All

        $tar = Join-Path $root 'alpine.tar'
        $r = D @('save', '-o', $tar, 'alpine:3.20')
        Check "${label}: docker save" ($r.Code -eq 0) $r.All
        # In a container with the Docker socket, a client of the user's reaches dockerd
        # without passing hyperbutler.exe: only the VM can refuse.
        $inside = @('run', '--rm', '-v', '/var/run/docker.sock:/var/run/docker.sock', 'docker:29-cli', 'sh', '-c')
        $list = 'RegistryAllowList'; $load = 'BlockImageLoad'
        $attempts = @(
            @('docker pull', $list, @('pull', '-q', 'gcr.io/distroless/static:latest'), ''),
            @('the pull of docker create', $list, @('create', 'registry.k8s.io/pause:3.10'), ''),
            @('FROM in a build', $list, @('build', '--no-cache', '-'), "FROM gcr.io/distroless/static-debian12:latest`nLABEL a=b`n"),
            @('ADD url in a build', $list, @('build', '--no-cache', '-'), "FROM alpine:3.20`nADD https://example.com/ /x`n"),
            @('docker load', $load, @('load', '-i', $tar), ''),
            @('docker import', $load, @('import', $tar, 'imported'), ''),
            @('docker pull in a container', $list, ($inside + 'docker pull -q gcr.io/distroless/base:latest'), ''),
            @('docker load in a container', $load, ($inside + 'docker save alpine:3.20 | docker load'), ''),
            @('docker import in a container', $load, ($inside + 'tar -c /etc/passwd | docker import - imported2'), '')
        )
        foreach ($a in $attempts) {
            $r = D $a[2] $a[3]
            if ($policy) {
                Check "${label}: $($a[0]) is refused, naming $($a[1])" ($r.Code -ne 0 -and $r.All -match $a[1]) "exit $($r.Code): $($r.All)"
            } else {
                Check "${label}: $($a[0]) works" ($r.Code -eq 0) "exit $($r.Code): $($r.All)"
            }
        }

        # What the user put in daemon.json and ca.extraFile before the start.
        $info = (D @('info', '--format', '{{json .RegistryConfig}}')).Out
        Check "${label}: the user's registry mirror is $(if ($policy) { 'not ' })used" (($info -match 'mirror\.gcr\.io') -ne $policy) $info
        Check "${label}: the user's insecure registry is $(if ($policy) { 'not ' })used" (($info -match '10\.99\.0\.0/16') -ne $policy) $info
        $r = D @('run', '--rm', '--privileged', '--pid=host', 'alpine:3.20', 'sh', '-c',
            "b=/proc/1/root/run/hyperbutler/ca-certificates.crt; if grep -qF '$caLine' `$b; then echo trusted; else echo no; fi")
        $wantCA = if ($policy) { 'no' } else { 'trusted' }
        Check "${label}: dockerd $(if ($policy) { 'does not trust' } else { 'trusts' }) the user's CA" ($r.Out.Trim() -eq $wantCA) $r.All

        if ($policy) {
            # A policy that goes away is not the user's doing, and a running VM keeps its own.
            Remove-Item -LiteralPath $flagFile
            for ($i = 0; $i -lt 40 -and (Test-Path $key); $i++) { Start-Sleep -Milliseconds 500 }
            Check 'the policy key is removed again' (-not (Test-Path $key)) $key
            $r = D ($inside + 'docker pull -q gcr.io/distroless/base:latest')
            Check "${label}: the running VM keeps its policy after the key is gone" ($r.Code -ne 0 -and $r.All -match $list) $r.All
        }
    } finally {
        $r = HB @('stop')
        Check "${label}: hyperbutler stop" ($r.Code -eq 0) $r.All
    }
}

# --- the bench ---------------------------------------------------------------------------

if (-not $Bin) { throw 'pass -Bin: a folder with hyperbutler.exe, hyperbutler-broker.exe and image\ of the tree under test (README.md)' }
$Bin = (Resolve-Path -LiteralPath $Bin).ProviderPath
$hyperbutler = Join-Path $Bin 'hyperbutler.exe'
$broker = Join-Path $Bin 'hyperbutler-broker.exe'
foreach ($f in @($hyperbutler, $broker, (Join-Path $Bin 'image\image.json'), $Docker)) {
    if (-not (Test-Path -LiteralPath $f)) { throw "no $f" }
}
if (Test-Path $key) { throw "$key exists: this PC has a policy, which this bench must not touch" }
# A broker in the foreground ends the VMs its user's earlier brokers left, and cannot
# tell those from the VM of a hyperbutler that runs now.
if (Get-Process hyperbutler -ErrorAction SilentlyContinue) { throw 'hyperbutler is running: stop it first (hyperbutler stop)' }

if (-not $BaselineOnly) { Write-Host 'asking for administrator rights, to write the policy to HKLM and remove it again' }
$tag = [guid]::NewGuid().ToString('N').Substring(0, 8)
$root = Join-Path $env:USERPROFILE "hb-bench-policy-$tag"
$home1 = Join-Path $root 'home' # hyperbutler makes it: the broker refuses a folder other accounts can open
$env:HYPERBUTLER_HOME = $home1
$env:DOCKER_CONFIG = Join-Path $root 'docker'
Remove-Item Env:DOCKER_HOST, Env:DOCKER_CONTEXT -ErrorAction SilentlyContinue
$pipe = "\\.\pipe\docker_engine_hbpolicy_$tag"
$dockerHost = "npipe:////./pipe/docker_engine_hbpolicy_$tag"
$brokerPipe = "\\.\pipe\hb-bench-policy-$tag"
$flagFile = Join-Path $root 'policy.hold'

if (-not $BaselineOnly) {
    # Nothing is made yet: a refused prompt ends the bench here.
    Start-Process powershell.exe -Verb RunAs -WindowStyle Minimized -ArgumentList @('-NoProfile', '-ExecutionPolicy', 'Bypass', '-File', "`"$PSCommandPath`"",
        '-HoldPolicy', '-Flag', "`"$flagFile`"", '-OwnerPid', $PID)
}
New-Item -ItemType Directory -Force (Join-Path $root 'docker') | Out-Null
$plugins = Join-Path (Split-Path $Docker) 'cli-plugins'
[IO.File]::WriteAllText((Join-Path $root 'docker\config.json'), (@{ cliPluginsExtraDirs = @($plugins) } | ConvertTo-Json))
Write-Host "test installation: $root"

$bp = $null
try {
    $bp = Start-Process $broker -ArgumentList @('-hcs-backend', '-allow-unpinned-image', '-pipe', $brokerPipe) -PassThru -WindowStyle Hidden `
        -RedirectStandardError (Join-Path $root 'broker.log') -RedirectStandardOutput (Join-Path $root 'broker.out')
    $caFile = Join-Path $root 'user-ca.pem'
    $caLine = New-UserCA $caFile
    $r = HB @('config', 'set', 'ca.extraFile', $caFile)
    Check 'config set ca.extraFile' ($r.Code -eq 0) $r.All
    [IO.File]::WriteAllText((Join-Path $home1 'daemon.json'), '{"registry-mirrors":["https://mirror.gcr.io"],"insecure-registries":["10.99.0.0/16"]}')

    Test-Phase 'no policy' $false

    if (-not $BaselineOnly) {
        # The images of the first phase would answer for the second.
        Remove-Item -LiteralPath (Join-Path $home1 'data.vhdx'), (Join-Path $home1 'disk.json') -ErrorAction SilentlyContinue
        [IO.File]::WriteAllText($flagFile, '')
        # RegistryAllowList is written last.
        for ($i = 0; $i -lt 40 -and -not (Get-ItemProperty $key -Name RegistryAllowList -ErrorAction SilentlyContinue); $i++) { Start-Sleep -Milliseconds 500 }
        $on = [bool](Get-ItemProperty $key -Name RegistryAllowList -ErrorAction SilentlyContinue)
        Check 'the policy is in HKLM' $on 'the elevated part did not write it'
        if ($on) { Test-Phase 'policy' $true }
    }
} finally {
    Remove-Item -LiteralPath $flagFile -ErrorAction SilentlyContinue
    if ($bp -and -not $bp.HasExited) { $bp.Kill(); $bp.WaitForExit() }
    for ($i = 0; $i -lt 20 -and (Test-Path $key); $i++) { Start-Sleep -Milliseconds 500 }
    if (Test-Path $key) { Write-Host "STILL THERE: $key. Remove it as an administrator." }
    $doc = [pscustomobject]@{ finished = (Get-Date).ToUniversalTime().ToString('o'); failed = $script:failed; checks = $script:results.ToArray() }
    [IO.File]::WriteAllText((Join-Path $root 'results.json'), ($doc | ConvertTo-Json -Depth 4))
}
Write-Host "$($script:results.Count) checks, $($script:failed) failed; results, logs and the test installation: $root"
if ($script:failed -gt 0) { exit 1 }
