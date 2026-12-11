# Registers (or with -Unregister removes) the nightly conformance task, hb-conformance
# (ADR 0012).
#
#   powershell -File bench\conformance\register-task.ps1 [-At 03:30] [-Root DIR]
#
# The task runs as the signed-in user, only while that user is signed in (no stored
# password, no elevation), and at most four hours. It runs -Root\src's copy of run.ps1,
# which updates -Root\src to the tip of main first, so the task never needs registering
# again for a change to the scripts. A missed start (the machine was off or asleep)
# runs at the next chance. The window is hidden (conhost --headless).
#
# The account must be in Hyper-V Administrators: the runs start their engines with
# --backend hcs, not through the broker service.

[CmdletBinding()]
param(
    [string]$At = '03:30',
    [string]$Root = (Join-Path $env:USERPROFILE 'hb-conformance'),
    [string]$Repo = 'https://github.com/Higangssh/hyperbutler.git',
    [string]$TaskName = 'hb-conformance',
    [switch]$Unregister
)

$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest

if ($Unregister) {
    Unregister-ScheduledTask -TaskName $TaskName -Confirm:$false
    Write-Host "removed task $TaskName (results in $Root\results are kept)"
    exit 0
}

$Root = [IO.Path]::GetFullPath($Root)
$src = Join-Path $Root 'src'
if (-not (Test-Path (Join-Path $src '.git'))) {
    New-Item -ItemType Directory -Force $Root | Out-Null
    & git clone --quiet $Repo $src
    if ($LASTEXITCODE -ne 0) { throw "git clone $Repo failed" }
}
$script = Join-Path $src 'bench\conformance\run.ps1'
if (-not (Test-Path $script)) { throw "$script is missing: is bench/conformance on the default branch of $Repo yet?" }

$ps = Join-Path $env:SystemRoot 'System32\WindowsPowerShell\v1.0\powershell.exe'
$arg = "--headless `"$ps`" -NoProfile -ExecutionPolicy Bypass -File `"$script`" -Root `"$Root`" -Repo `"$Repo`""
$action = New-ScheduledTaskAction -Execute (Join-Path $env:SystemRoot 'System32\conhost.exe') -Argument $arg -WorkingDirectory $Root
$trigger = New-ScheduledTaskTrigger -Daily -At $At
$settings = New-ScheduledTaskSettingsSet -StartWhenAvailable -ExecutionTimeLimit (New-TimeSpan -Hours 4) -MultipleInstances IgnoreNew -DontStopOnIdleEnd
$principal = New-ScheduledTaskPrincipal -UserId "$env:USERDOMAIN\$env:USERNAME" -LogonType Interactive -RunLevel Limited
Register-ScheduledTask -TaskName $TaskName -Action $action -Trigger $trigger -Settings $settings -Principal $principal `
    -Description 'hyperbutler nightly conformance run (bench/conformance, ADR 0012)' -Force | Out-Null
Write-Host "registered ${TaskName}: daily at $At, results in $Root\results (latest.json, last-pass.json)"
Write-Host "run it now: Start-ScheduledTask -TaskName $TaskName"
