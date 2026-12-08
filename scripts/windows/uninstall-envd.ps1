#Requires -RunAsAdministrator
$ErrorActionPreference = 'Stop'

$taskName = 'envd-interactive'
$ruleName = 'E2B-Envd'
$exe = 'C:\e2b\envd\envd.exe'
$task = Get-ScheduledTask -TaskPath '\' -TaskName $taskName -ErrorAction SilentlyContinue
$rule = Get-NetFirewallRule -Name $ruleName -ErrorAction SilentlyContinue
if ($rule -and ($rule | Get-NetFirewallApplicationFilter).Program -ne $exe) {
    throw "Firewall rule $ruleName belongs to a different program. Check it before uninstalling envd."
}
if ($task) {
    if ($task.Actions.Count -ne 1 -or $task.Actions[0].Execute -ne $exe) {
        throw "Task $taskName runs a different program. Check its action before removing it."
    }
    Disable-ScheduledTask -InputObject $task | Out-Null
    if ($task.State -eq 'Running') { Stop-ScheduledTask -InputObject $task }
    Unregister-ScheduledTask -TaskPath '\' -TaskName $taskName -Confirm:$false
}
Get-Process -Name envd -ErrorAction SilentlyContinue |
    Where-Object { $_.Path -eq $exe } |
    ForEach-Object {
        $_ | Stop-Process -Force -ErrorAction SilentlyContinue
        if (-not $_.WaitForExit(10000)) { throw "Timed out stopping $exe." }
    }

if ($rule) { $rule | Remove-NetFirewallRule }
if (Test-Path -LiteralPath $exe) { Remove-Item -LiteralPath $exe -Force }
Write-Output "Removed $taskName, $ruleName and $exe."
