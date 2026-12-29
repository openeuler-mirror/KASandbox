#Requires -RunAsAdministrator
$ErrorActionPreference = 'Stop'

$taskName = 'envd-interactive'
$ruleName = 'E2B-Envd'
$source = Join-Path $PSScriptRoot 'envd.exe'
$installDir = 'C:\e2b\envd'
$exe = Join-Path $installDir 'envd.exe'
$identity = [System.Security.Principal.WindowsIdentity]::GetCurrent()
$user = $identity.Name
$sessionId = (Get-Process -Id $PID).SessionId
$desktopOwner = Get-Process -Name explorer -IncludeUserName -ErrorAction SilentlyContinue |
    Where-Object { $_.SessionId -eq $sessionId -and $_.UserName -eq $user }
if (-not $desktopOwner) { throw 'Run PowerShell elevated as the user signed in to this desktop.' }

$existingTask = Get-ScheduledTask -TaskPath '\' -TaskName $taskName -ErrorAction SilentlyContinue
if ($existingTask -and ($existingTask.Actions.Count -ne 1 -or $existingTask.Actions[0].Execute -ne $exe)) {
    throw "Task $taskName runs a different program. Check its action before installing envd."
}
if ($existingTask -and $existingTask.Principal.UserId -notin @($user, $identity.User.Value, $env:USERNAME)) {
    throw "Task $taskName belongs to another account. Run uninstall-envd.ps1 before changing users."
}
$rule = Get-NetFirewallRule -Name $ruleName -ErrorAction SilentlyContinue
if ($rule -and ($rule | Get-NetFirewallApplicationFilter).Program -ne $exe) {
    throw "Firewall rule $ruleName belongs to a different program."
}
$sourceHash = (Get-FileHash -LiteralPath $source -Algorithm SHA256).Hash
if (Test-Path -LiteralPath $exe) {
    if ((Get-FileHash -LiteralPath $exe -Algorithm SHA256).Hash -ne $sourceHash) {
        throw 'A different envd.exe is installed. Run uninstall-envd.ps1 before installing this version.'
    }
} else {
    New-Item -ItemType Directory -Path $installDir -Force | Out-Null
    $stage = Join-Path $installDir ([IO.Path]::GetRandomFileName())
    try {
        Copy-Item -LiteralPath $source -Destination $stage
        if ((Get-FileHash -LiteralPath $stage -Algorithm SHA256).Hash -ne $sourceHash) {
            throw 'SHA256 mismatch while copying envd.exe.'
        }
        Move-Item -LiteralPath $stage -Destination $exe
    } finally {
        if (Test-Path -LiteralPath $stage) { Remove-Item -LiteralPath $stage -Force }
    }
}
& $exe --version
if ($LASTEXITCODE -ne 0) { throw 'Could not run envd.exe --version.' }

$action = New-ScheduledTaskAction -Execute $exe -Argument '-port 49983' -WorkingDirectory $installDir
$trigger = New-ScheduledTaskTrigger -AtLogOn -User $user
$principal = New-ScheduledTaskPrincipal -UserId $user -LogonType Interactive -RunLevel Highest
$settings = New-ScheduledTaskSettingsSet -Priority 3 -ExecutionTimeLimit ([TimeSpan]::Zero) -RestartCount 3 -RestartInterval (New-TimeSpan -Minutes 1)
Register-ScheduledTask -TaskPath '\' -TaskName $taskName -Action $action -Trigger $trigger -Principal $principal -Settings $settings -Force | Out-Null
if ($rule) {
    Set-NetFirewallRule -Name $ruleName -Direction Inbound -Protocol TCP -LocalPort 49983 -Action Allow -Enabled True | Out-Null
} else {
    New-NetFirewallRule -Name $ruleName -DisplayName 'E2B envd' -Direction Inbound -Protocol TCP -LocalPort 49983 -Program $exe -Action Allow | Out-Null
}
Start-ScheduledTask -TaskPath '\' -TaskName $taskName
$deadline = (Get-Date).AddSeconds(20)
do {
    $listeners = Get-NetTCPConnection -State Listen -LocalPort 49983 -ErrorAction SilentlyContinue
    $ready = Get-Process -Name envd -IncludeUserName -ErrorAction SilentlyContinue | Where-Object {
        $_.Path -eq $exe -and $_.SessionId -eq $sessionId -and $_.UserName -eq $user -and $_.Id -in $listeners.OwningProcess
    }
    if ($ready) {
        Write-Output "Installed $exe (SHA256 $sourceHash). TCP 49983 is ready for $user in session $sessionId."
        return
    }
    Start-Sleep -Milliseconds 500
} while ((Get-Date) -lt $deadline)
throw "Task $taskName did not start a listener on TCP 49983 for $user in session $sessionId. Check task history and port ownership."
