# bench/installed: an installed release end to end, with nobody at the PC.
#
#   powershell -File bench\installed\run.ps1 [-Dir "C:\Program Files\hyperbutler"] [-Work DIR]
#                                            [-AcceptJobBound] [-SkipDocker]
#
# It uses state, docker configuration and pipes of its own under -Work (default: a new
# folder in the user profile), so it runs next to a hyperbutler in use. It needs the main
# MSI and the sandbox MSI installed, git and Go, and no other docker-compose.exe in
# "C:\Program Files\Docker\cli-plugins" (docs/usage.md). .github/workflows/installed.yml
# runs it on a clean Windows machine. Started from an administrator's shell, the background
# processes must be without administrator rights, except where UAC does not apply to the
# account, as for the built-in Administrator (ADR 0016).
#
#  1. `hyperbutler start` through the broker service; `doctor`; bench/compat and
#     bench/compose; a volume survives stop and start;
#  2. a detached sandbox task: its network limits, diff, apply, commits;
#  3. the engine's and the sandbox manager's rights;
#  4. `hyperbutler mcp` handing over work (main_windows.go).
#
# It prints PASS/FAIL per check and exits 1 if any failed.

[CmdletBinding()]
param(
    [string]$Dir = 'C:\Program Files\hyperbutler',
    [string]$Work = (Join-Path $env:USERPROFILE ('hb-installed-' + [guid]::NewGuid().ToString('N').Substring(0, 8))),
    [switch]$AcceptJobBound, # for a shell whose job object the sandbox manager inherits
    [switch]$SkipDocker
)

$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest
$script:failed = 0
$hb = Join-Path $Dir 'hyperbutler.exe'
$docker = Join-Path $Dir 'clients\docker.exe'
$bench = Split-Path $PSScriptRoot
New-Item -ItemType Directory -Force $Work, "$Work\dc" | Out-Null

function Check([string]$what, [bool]$ok, [string]$detail = '') {
    if ($ok) { Write-Host "PASS  $what"; return }
    $script:failed++
    Write-Host "FAIL  $what  $detail"
}

# Runs a program with a time limit; stdout and stderr go to files, so that a background
# process that inherits them cannot keep this script waiting.
function Invoke-Tool([string]$exe, [string[]]$argv, [int]$seconds = 120) {
    $o = Join-Path $Work 'out.txt'; $e = Join-Path $Work 'err.txt'
    $quoted = $argv | ForEach-Object { if ($_ -match '[\s"]') { '"' + ($_ -replace '"', '\"') + '"' } else { $_ } }
    $p = Start-Process -FilePath $exe -ArgumentList $quoted -NoNewWindow -PassThru -RedirectStandardOutput $o -RedirectStandardError $e
    $null = $p.Handle # keeps the exit code readable
    if (-not $p.WaitForExit($seconds * 1000)) {
        $p.Kill()
        return @{ code = -1; out = "no end after $seconds s"; err = '' }
    }
    @{ code = $p.ExitCode; out = [string](Get-Content $o -Raw); err = [string](Get-Content $e -Raw) }
}

Add-Type -TypeDefinition @'
using System; using System.ComponentModel; using System.Runtime.InteropServices;
public static class HbToken {
    [DllImport("kernel32", SetLastError = true)] static extern IntPtr OpenProcess(uint access, bool inherit, int pid);
    [DllImport("kernel32")] static extern bool CloseHandle(IntPtr h);
    [DllImport("advapi32", SetLastError = true)] static extern bool OpenProcessToken(IntPtr p, uint access, out IntPtr token);
    [DllImport("advapi32", SetLastError = true)] static extern bool GetTokenInformation(IntPtr t, int cls, byte[] b, int len, out int used);
    public static bool Elevated; public static int Integrity;
    public static int Type; // TokenElevationType: 1 without UAC, 2 and 3 the two halves of a UAC pair
    public static void Read(int pid) {
        IntPtr p = OpenProcess(0x1000, false, pid), t;
        if (p == IntPtr.Zero) throw new Win32Exception();
        if (!OpenProcessToken(p, 8, out t)) throw new Win32Exception();
        byte[] b = new byte[256]; int n;
        if (!GetTokenInformation(t, 20, b, 4, out n)) throw new Win32Exception(); // TokenElevation
        Elevated = BitConverter.ToInt32(b, 0) != 0;
        if (!GetTokenInformation(t, 18, b, 4, out n)) throw new Win32Exception();
        Type = BitConverter.ToInt32(b, 0);
        if (!GetTokenInformation(t, 25, b, b.Length, out n)) throw new Win32Exception(); // TokenIntegrityLevel
        Integrity = BitConverter.ToInt32(b, n - 4); // the SID's last part ends the buffer
        CloseHandle(t); CloseHandle(p);
    }
}
'@

[HbToken]::Read($PID)
$noUac = [HbToken]::Type -eq 1 -and [HbToken]::Elevated
Write-Host "this shell: elevation type $([HbToken]::Type), elevated $([HbToken]::Elevated), integrity 0x$('{0:x}' -f [HbToken]::Integrity)"

function Test-Rights([string]$what, [int]$id) {
    if ($noUac) { Write-Host "SKIP  $what runs without administrator rights: UAC does not apply to this account"; return }
    [HbToken]::Read($id)
    Check "$what runs without administrator rights" (-not [HbToken]::Elevated -and [HbToken]::Integrity -eq 0x2000) `
        "elevated $([HbToken]::Elevated), integrity 0x$('{0:x}' -f [HbToken]::Integrity)"
}

# The hyperbutler.exe processes of this run: those that were not there before.
$before = @(Get-Process hyperbutler -ErrorAction SilentlyContinue | ForEach-Object Id)
function Get-NewProcess { @(Get-Process hyperbutler -ErrorAction SilentlyContinue | Where-Object { $before -notcontains $_.Id }) }

$saved = @{}
$vars = @{
    HYPERBUTLER_HOME = "$Work\home"; DOCKER_CONFIG = "$Work\dc"; HYPERBUTLER_NO_LAUNCHER = '1'
    DOCKER_HOST = $null; DOCKER_CONTEXT = $null; HYPERBUTLER_SANDBOX_IMAGE = $null; HYPERBUTLER_SANDBOX_BROKER = $null
}
foreach ($k in $vars.Keys) { $saved[$k] = [Environment]::GetEnvironmentVariable($k); [Environment]::SetEnvironmentVariable($k, $vars[$k]) }
$jobBound = @(); if ($AcceptJobBound) { $jobBound = @('--accept-job-bound') }

try {
    $me = New-Object Security.Principal.WindowsPrincipal([Security.Principal.WindowsIdentity]::GetCurrent())
    Write-Host "administrator's shell: $($me.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator))"
    $r = Invoke-Tool $hb @('version'); Write-Host $r.out
    Check 'version' ($r.code -eq 0) $r.err

    if (-not $SkipDocker) {
        $r = Invoke-Tool $hb @('start', '--backend', 'broker', '--pipe', '\\.\pipe\docker_engine_hbinstalled', '--memory', '3GiB', '--disk-size', '32GiB')
        Check 'start' ($r.code -eq 0) ($r.out + $r.err)
        if ($r.code -eq 0) {
            $engine = @(Get-NewProcess)
            Check 'one engine process' ($engine.Count -eq 1) "$($engine.Count)"
            foreach ($p in $engine) { Test-Rights 'the engine' $p.Id }
            foreach ($b in 'compat', 'compose') {
                & powershell -NoProfile -ExecutionPolicy Bypass -File "$bench\$b\run.ps1" -Docker $docker | Out-Host
                Check "bench/$b" ($LASTEXITCODE -eq 0)
            }
            $r = Invoke-Tool $docker @('run', '--rm', '-v', 'keep:/k', 'alpine:3.20', 'sh', '-c', 'echo kept > /k/a')
            Check 'write to a volume' ($r.code -eq 0) $r.err
            $null = Invoke-Tool $hb @('stop')
            $r = Invoke-Tool $hb @('start')
            Check 'start again' ($r.code -eq 0) ($r.out + $r.err)
            $r = Invoke-Tool $docker @('run', '--rm', '-v', 'keep:/k', 'alpine:3.20', 'cat', '/k/a')
            Check 'the volume kept its data' ($r.out.Trim() -eq 'kept') ($r.out + $r.err)
            $r = Invoke-Tool $hb @('doctor'); Write-Host $r.out
            Check 'doctor' ($r.code -eq 0) $r.err
        }
        $r = Invoke-Tool $hb @('stop')
        Check 'stop' ($r.code -eq 0) ($r.out + $r.err)
    }

    # A task of an agent sandbox, in the background.
    $proj = "$Work\proj"
    New-Item -ItemType Directory -Force $proj | Out-Null
    [IO.File]::WriteAllText("$proj\a.txt", "one`ntwo`n")
    [IO.File]::WriteAllText("$proj\t.sh", @'
printf 'one\nTWO\n' > a.txt; echo new > new.txt
git -c user.name=a -c user.email=a@example.com commit -qam "from the session"
for h in registry.npmjs.org example.com; do curl -s -o /dev/null -m 8 -w "$h %{http_code}\n" https://$h/; done
exit 0
'@.Replace("`r`n", "`n"))
    foreach ($g in @('init', '-q'), @('config', 'core.autocrlf', 'false'), @('add', '.'), @('-c', 'user.name=t', '-c', 'user.email=t@example.com', 'commit', '-qm', 'first')) {
        $r = Invoke-Tool 'git.exe' (@('-C', $proj) + $g)
        if ($r.code -ne 0) { throw "git $g`: $($r.err)" }
    }
    $r = Invoke-Tool $hb (@('sandbox', 'run', '--detach') + $jobBound + @('--name', 'inst', '--egress', 'dev', $proj, 'bash', 't.sh')) 180
    Check 'sandbox run --detach' ($r.code -eq 0) ($r.out + $r.err)
    if ($r.code -eq 0) {
        $mgr = @(Get-NewProcess)
        Check 'one sandbox manager' ($mgr.Count -eq 1) "$($mgr.Count)"
        foreach ($p in $mgr) { Test-Rights 'the sandbox manager' $p.Id }
        $r = Invoke-Tool $hb @('sandbox', 'task', 'wait', '--timeout', '2m', 'inst') 150
        Check 'the task ends with code 0' ($r.code -eq 0) ($r.out + $r.err)
        $r = Invoke-Tool $hb @('sandbox', 'task', 'logs', 'inst')
        Check 'dev egress: the registry yes, other hosts no' ($r.out -match 'registry\.npmjs\.org 200' -and $r.out -match 'example\.com 000') $r.out
        Check 'the project did not change before apply' (-not (Test-Path "$proj\new.txt"))
        $r = Invoke-Tool $hb @('sandbox', 'diff', 'inst')
        $review = [regex]::Matches($r.err, '[0-9a-f]{64}') | Select-Object -Last 1
        Check 'diff names a review' ($null -ne $review) ($r.out + $r.err)
        if ($review) {
            $r = Invoke-Tool $hb @('sandbox', 'apply', 'inst', '--all', '--review', $review.Value)
            Check 'apply' ($r.code -eq 0 -and (Test-Path "$proj\new.txt") -and [IO.File]::ReadAllText("$proj\a.txt") -match 'TWO') ($r.out + $r.err)
        }
        $r = Invoke-Tool $hb @('sandbox', 'commits', 'inst')
        Check 'commits' ($r.code -eq 0 -and ($r.out + $r.err) -match 'from the session') ($r.out + $r.err)
        $r = Invoke-Tool $hb @('sandbox', 'rm', 'inst', '--discard')
        Check 'sandbox rm' ($r.code -eq 0) ($r.out + $r.err)
    }

    # MCP does not accept a job-bound manager, by design; with -AcceptJobBound there is one.
    if ($AcceptJobBound) {
        Write-Host 'SKIP  MCP: this shell is in a job object'
    } else {
        Push-Location (Split-Path $bench)
        try { & go run ./bench/installed -hyperbutler $hb -work "$Work\mcp" | Out-Host } finally { Pop-Location }
        Check 'MCP' ($LASTEXITCODE -eq 0)
    }
    $r = Invoke-Tool $hb @('sandbox', 'quit')
    Check 'sandbox quit' ($r.code -eq 0) ($r.out + $r.err)
} finally {
    $null = Invoke-Tool $hb @('stop')
    foreach ($k in $saved.Keys) { [Environment]::SetEnvironmentVariable($k, $saved[$k]) }
}
if ($script:failed -gt 0) { Write-Host "$script:failed check(s) failed; the logs are in $Work"; exit 1 }
Write-Host 'all checks passed'
