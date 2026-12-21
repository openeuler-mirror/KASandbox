#Requires -RunAsAdministrator
[CmdletBinding()]
param(
    [switch]$EnableAutoLogon,
    [switch]$ConfigureEdge
)
$ErrorActionPreference = 'Stop'

if ($EnableAutoLogon) {
    $user = [System.Security.Principal.WindowsIdentity]::GetCurrent().Name
    $domain, $account = $user -split '\\', 2
    if ($domain -ne $env:COMPUTERNAME -or -not $account) { throw 'Sign in with the local sandbox account.' }
    $sessionId = (Get-Process -Id $PID).SessionId
    $desktopOwner = Get-Process -Name explorer -IncludeUserName -ErrorAction SilentlyContinue |
        Where-Object { $_.SessionId -eq $sessionId -and $_.UserName -eq $user }
    if (-not $desktopOwner) { throw 'Run PowerShell elevated as the user signed in to this desktop.' }
    Write-Warning 'Winlogon stores this password in the image as readable registry data. Use a dedicated sandbox account.'
    $password = Read-Host "Password for $user" -AsSecureString
    if ($password.Length -eq 0) { throw 'Enter the password of the local sandbox account.' }
    $credential = [pscredential]::new($user, $password)
}

Set-ExecutionPolicy -ExecutionPolicy Bypass -Scope LocalMachine -Force

# Keep the signed-in desktop available for GUI automation.
$desktop = 'HKCU:\Control Panel\Desktop'
Set-ItemProperty -Path $desktop -Name ScreenSaveActive -Value '0'
Set-ItemProperty -Path $desktop -Name 'SCRNSAVE.EXE' -Value ''
$policies = 'HKLM:\SOFTWARE\Policies\Microsoft\Windows'
$update = "$policies\WindowsUpdate\AU"
$personalization = "$policies\Personalization"
$shellPolicy = "$policies\System"
$logonUI = 'HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Authentication\LogonUI'
foreach ($path in @($update, $personalization, $shellPolicy, $logonUI)) {
    if (-not (Test-Path $path)) { New-Item -Path $path -Force | Out-Null }
}

# Apply OS updates to the base image before publishing short-lived sandboxes.
New-ItemProperty $update -Name NoAutoUpdate -PropertyType DWord -Value 1 -Force | Out-Null
if ((Get-ItemProperty -Path $update).AUOptions -eq 2) {
    # Remove the notification policy written by older versions of this script.
    Remove-ItemProperty -Path $update -Name AUOptions
}
New-ItemProperty $update -Name NoAutoRebootWithLoggedOnUsers -PropertyType DWord -Value 1 -Force | Out-Null

# Avoid catch-up scans after the guest clock jumps. Keep real-time protection.
$scanPreferences = @{
    DisableCatchupQuickScan = $true
    DisableCatchupFullScan = $true
    EnableLowCpuPriority = $true
    ScanAvgCPULoadFactor = 15
    DisableCpuThrottleOnIdleScans = $false
}
try {
    Set-MpPreference @scanPreferences
    $current = Get-MpPreference
    foreach ($name in $scanPreferences.Keys) {
        if ($current.$name -ne $scanPreferences[$name]) {
            Write-Warning "Defender did not apply $name=$($scanPreferences[$name]). Check managed policies."
        }
    }
} catch {
    Write-Warning "Could not configure Defender scheduled scans. $_"
}

# Move disk maintenance to the base image. Leave other tasks and services alone.
$maintenanceTasks = @(
    @{ TaskPath = '\Microsoft\Windows\Servicing\'; TaskName = 'StartComponentCleanup' }
    @{ TaskPath = '\Microsoft\Windows\Defrag\'; TaskName = 'ScheduledDefrag' }
)
foreach ($target in $maintenanceTasks) {
    try {
        $task = Get-ScheduledTask @target
        if ($task.State -ne 'Disabled') {
            Disable-ScheduledTask -InputObject $task | Out-Null
        }
    } catch {
        Write-Warning "Could not disable $($target.TaskPath)$($target.TaskName). $_"
    }
}

New-ItemProperty $personalization -Name NoLockScreen -PropertyType DWord -Value 1 -Force | Out-Null
$systemPolicy = 'HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Policies\System'
New-ItemProperty $shellPolicy -Name EnableSmartScreen -PropertyType DWord -Value 0 -Force | Out-Null
New-ItemProperty $systemPolicy -Name ConsentPromptBehaviorAdmin -PropertyType DWord -Value 0 -Force | Out-Null
New-ItemProperty $systemPolicy -Name EnableLUA -PropertyType DWord -Value 0 -Force | Out-Null
Set-NetFirewallProfile -Profile Domain,Private,Public -Enabled False
New-ItemProperty $systemPolicy -Name InactivityTimeoutSecs -PropertyType DWord -Value 0 -Force | Out-Null
New-ItemProperty $logonUI -Name DevicePresenceEnabled -PropertyType DWord -Value 0 -Force | Out-Null
foreach ($timeout in @('monitor-timeout-ac', 'standby-timeout-ac')) {
    powercfg.exe /change $timeout 0
    if ($LASTEXITCODE -ne 0) { throw "powercfg failed for $timeout." }
}

# StratoVirt presents the hardware clock in UTC, including during offline boots.
New-ItemProperty 'HKLM:\SYSTEM\CurrentControlSet\Control\TimeZoneInformation' -Name RealTimeIsUniversal -PropertyType DWord -Value 1 -Force | Out-Null

# Use a full boot even after a normal shutdown.
powercfg.exe /h off
if ($LASTEXITCODE -ne 0) { throw 'Could not disable hibernation.' }
reg.exe add 'HKLM\SYSTEM\CurrentControlSet\Control\Session Manager\Power' /v HiberbootEnabled /t REG_DWORD /d 0 /f
if ($LASTEXITCODE -ne 0) { throw 'Could not disable Fast Startup.' }

# Keep the default loader from automatically switching to WinRE after failures.
bcdedit.exe /set '{default}' bootstatuspolicy IgnoreAllFailures
if ($LASTEXITCODE -ne 0) { throw 'Could not set bootstatuspolicy on the default loader.' }
bcdedit.exe /set '{default}' recoveryenabled No
if ($LASTEXITCODE -ne 0) { throw 'Could not disable automatic recovery on the default loader.' }
$loader = bcdedit.exe /enum '{default}'
if ($LASTEXITCODE -ne 0) { throw 'Could not read the default boot loader.' }
if ($loader -match '^\s*recoverysequence\s+') {
    bcdedit.exe /deletevalue '{default}' recoverysequence
    if ($LASTEXITCODE -ne 0) { throw 'Could not remove the recovery sequence from the default loader.' }
}

if ($ConfigureEdge) {
    $edge = 'HKLM:\SOFTWARE\Policies\Microsoft\Edge'
    if (-not (Test-Path $edge)) { New-Item -Path $edge -Force | Out-Null }
    $settings = @{
        HideFirstRunExperience = 1
        AutoImportAtFirstRun = 4
        BrowserSignin = 0
        ImplicitSignInEnabled = 0
        NonRemovableProfileEnabled = 0
        SyncDisabled = 1
        PasswordManagerEnabled = 0
        AutofillAddressEnabled = 0
        AutofillCreditCardEnabled = 0
        TranslateEnabled = 0
        DefaultBrowserSettingEnabled = 0
        DefaultBrowserSettingsCampaignEnabled = 0
        ShowRecommendationsEnabled = 0
        EdgeShoppingAssistantEnabled = 0
        ShowMicrosoftRewards = 0
        SpotlightExperiencesAndRecommendationsEnabled = 0
        MicrosoftEdgeInsiderPromotionEnabled = 0
        NewTabPageContentEnabled = 0
        NewTabPageHideDefaultTopSites = 1
        NewTabPageQuickLinksEnabled = 0
        DefaultNotificationsSetting = 2
        HideRestoreDialogEnabled = 1
    }
    foreach ($policy in $settings.GetEnumerator()) {
        New-ItemProperty $edge -Name $policy.Key -PropertyType DWord -Value $policy.Value -Force | Out-Null
    }
}

if ($EnableAutoLogon) {
    $winlogon = 'HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion\Winlogon'
    New-ItemProperty $winlogon -Name DefaultUserName -PropertyType String -Value $account -Force | Out-Null
    New-ItemProperty $winlogon -Name DefaultDomainName -PropertyType String -Value $domain -Force | Out-Null
    New-ItemProperty $winlogon -Name DefaultPassword -PropertyType String -Value $credential.GetNetworkCredential().Password -Force | Out-Null
    New-ItemProperty $winlogon -Name AutoAdminLogon -PropertyType String -Value '1' -Force | Out-Null
}
