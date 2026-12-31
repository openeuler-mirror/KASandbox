# E2B with StratoVirt for Windows Sandbox User Guide

This guide uses a 920B ARM64 node and Windows 11 25H2 ARM64 to show how to create a system disk with envd from an installation ISO, import it into E2B, and use the Python SDK to create a Windows sandbox and run PowerShell commands.

If you already have a preconfigured image, check the envd installation path, logon task, and port in section 3, then start with section 4. If you already have a Windows template, go directly to section 5.

## 1. Prepare the nodes and installation media

| Environment | Requirements |
|---|---|
| Linux host | ARM64, KVM, StratoVirt with USB storage, ramfb, VirtIO GPU, and VNC support, plus `stratovirt-img`, `edk2-aarch64`, `iproute`, `iptables`, and `genisoimage` for the tools ISO. Reserve disk space for the qcow2 and raw images and the upload. The example system disk has a logical capacity of 30 GiB. |
| Windows installation media | A Windows 11 **25H2 ARM64** installation ISO and `virtio-win-0.1.285.iso` with ARM64 storage and network drivers. Microsoft updates the available release, so check the version of the ISO you download. See the [Windows 11 Arm64 download page](https://www.microsoft.com/en-us/software-download/windows11arm64) and the [VirtIO driver archive](https://fedorapeople.org/groups/virt/virtio-win/direct-downloads/archive-virtio/virtio-win-0.1.285-1/). |
| E2B build and runtime nodes | Deploy the API and client-proxy, manage the orchestrator with systemd on each node, and verify Harbor connectivity. Check that KVM, NBD, and sufficient memory are available. If using huge pages, reserve enough for the template size and expected concurrency. See the [E2B User Guide](./e2b_user_guide.md) for service deployment. |
| Build machine and SDK client | The [`android` branch of KASandbox](https://gitcode.com/openeuler/KASandbox/tree/android), a Go version that meets the requirements in `go.work`, Python 3.10 or later, and ORAS. You can build envd and run the SDK on Linux. |

### 1.1 Build the image tools from source

Build `stratovirt` and `stratovirt-img` on the Linux host. The examples clone the repository into your home directory and use the binaries in `target/release` to create the image.

```bash
cd ~
git clone --branch dev https://gitcode.com/openeuler/stratovirt.git
cd stratovirt
make build
cargo build --all-features --workspace --bins --release
ls -l target/release/stratovirt target/release/stratovirt-img
```

Install the ARM64 UEFI firmware and verify that the host can access KVM.

```bash
sudo dnf install -y edk2-aarch64
uname -m
ls -l /dev/kvm /usr/share/edk2/aarch64/QEMU_EFI-pflash.raw
```

### 1.2 Prepare runtime files for the systemd-managed orchestrator

Check the paths that the orchestrator uses on each build and runtime node. The default roots are `/stratovirt-versions` and `/firmware`.

```bash
pid=$(systemctl show e2b-orchestrator.service -p MainPID --value)
sudo cat "/proc/$pid/environ" | tr '\0' '\n' | grep -E '^(STRATOVIRT_VERSIONS_DIR|FIRMWARE_PACKAGES_ROOT)='
```

Substitute the paths you found above. For a new deployment, install the ARM64 firmware and runtime and copy any missing files. On configured nodes, check the existing files.

```bash
sudo dnf install -y edk2-aarch64 stratovirt
vmm_root=/stratovirt-versions
firmware_root=/firmware
if ! test -e "$vmm_root/v1.13.1/stratovirt"; then
    sudo install -Dm755 /usr/bin/stratovirt "$vmm_root/v1.13.1/stratovirt"
fi
if ! test -e "$firmware_root/QEMU_EFI-pflash.raw"; then
    sudo install -Dm644 /usr/share/edk2/aarch64/QEMU_EFI-pflash.raw "$firmware_root/QEMU_EFI-pflash.raw"
fi
"$vmm_root/v1.13.1/stratovirt" -version
test -r "$firmware_root/QEMU_EFI-pflash.raw"
```

Set `ORCHESTRATOR_TYPE=systemd` and enter the actual node names and IP addresses in `ORCHESTRATOR_STATIC_NODES`. The startup script for `e2b-orchestrator.service` reads `/opt/e2b-infra/.env` on each node. The default firmware directory is `/firmware` and the default StratoVirt root is `/stratovirt-versions`. After deployment, check the service status and logs on every node. See [section 4.7 of the E2B User Guide](./e2b_user_guide.md#47-orchestrator-hosting-modes-optional).

```bash
systemctl status e2b-orchestrator.service --no-pager
journalctl -u e2b-orchestrator.service -n 30 --no-pager
```

### 1.3 Install ORAS

Run these commands on the ARM64 Linux host that will upload the image.

```bash
wget https://github.com/oras-project/oras/releases/download/v1.3.3/oras_1.3.3_linux_arm64.tar.gz
tar -xvf oras_1.3.3_linux_arm64.tar.gz
sudo mv oras /usr/local/bin/
oras version
```

## 2. Create and preconfigure the Windows system disk

### 2.1 Prepare the working directory and install Windows

Create `~/win11-vm` on the Linux host and copy the Windows installation ISO and VirtIO driver ISO into it. Replace the example filenames with your actual filenames. For the initial installation, create a 30 GiB qcow2 system disk (adjust the size as needed) and make a writable copy of the UEFI firmware for Windows Setup.

```bash
mkdir -p ~/win11-vm
cd ~/win11-vm
ls -lh Win11_25H2_Chinese_Simplified_Arm64_v2.iso virtio-win-0.1.285.iso
cp /usr/share/edk2/aarch64/QEMU_EFI-pflash.raw ./install-pflash.raw
~/stratovirt/target/release/stratovirt-img create -f qcow2 win11.qcow2 30G
```

From the working directory, run the StratoVirt binary you built and attach the Windows installation and VirtIO driver ISOs.

```bash
cd ~/win11-vm
sudo ~/stratovirt/target/release/stratovirt \
  -machine type=virt -smp 8 -cpu host,pmu=on -m 8G \
  -drive file=./install-pflash.raw,if=pflash,unit=0,readonly=false \
  -drive file=./win11.qcow2,id=disk,format=qcow2,readonly=false,direct=off,aio=off \
  -device virtio-blk-pci,drive=disk,id=blk_1,bus=pcie.0,addr=0x2.0x0 \
  -qmp unix:/tmp/stratovirt.sock21,server,nowait -serial stdio \
  -device nec-usb-xhci,bus=pcie.0,addr=0x9,id=usb \
  -device usb-kbd,id=kbd -device usb-tablet,id=mse \
  -disable-seccomp -vnc 0.0.0.0:2 \
  -device ramfb,id=ramfb1 \
  -drive if=none,id=iso0,format=raw,media=cdrom,readonly=true,aio=off,direct=false,file=./Win11_25H2_Chinese_Simplified_Arm64_v2.iso \
  -device usb-storage,drive=iso0,id=win \
  -drive if=none,id=iso1,format=raw,media=cdrom,readonly=true,aio=off,direct=false,file=./virtio-win-0.1.285.iso \
  -device usb-storage,drive=iso1,id=virtio-win
```

On your PC, use a VNC client to connect to TCP port `5902` (display `:2`) on the Linux host. If the UEFI shell opens, enter `exit`. In **Boot Manager**, select the **UEFI StratoVirt USB Storage** entry for the Windows installation media. Choose the language and Windows edition, then continue with setup.

**If Windows Setup stops at the “This PC can’t run Windows 11” hardware check**, complete the following steps in the VM’s installation environment.

1. Press **Shift+F10** to open Command Prompt, enter `regedit`, and press Enter. Expand **HKEY_LOCAL_MACHINE → SYSTEM → Setup**.
2. Right-click **Setup** in the left pane, select **New → Key**, and name the key `LabConfig`. If the key already exists, select it. The address bar should show `Computer\HKEY_LOCAL_MACHINE\SYSTEM\Setup\LabConfig`.
3. Right-click the blank area in the right pane, select **New → DWORD (32-bit) Value**, and name the value `BypassTPMCheck`. Double-click it, set **Value data** to `1`, and click **OK**. Use DWORD (32-bit) even on an ARM64 guest.
4. Repeat the process under `LabConfig` for `BypassSecureBootCheck` and `BypassRAMCheck`. Set each value to `1`. Check that all three entries have type `REG_DWORD` and data `0x00000001 (1)`.
5. Close Registry Editor and enter `exit` in Command Prompt. In Windows Setup, click **Back** to return to edition selection. Select the edition again and click **Next** to repeat the check.

**Load the system disk driver and select the installation destination**

1. On the **Select location to install Windows 11** page, click **Load driver → Browse**. Expand the driver disc whose volume label starts with `virtio-win`.
2. Expand `viostor`, open the Windows 11 directory, and select `ARM64`. Depending on the media, the path is `viostor\win11\ARM64` or `viostor\w11\ARM64`. Select the folder and click **OK**.
3. Select **Red Hat VirtIO SCSI controller** and click **Install** or **Next**. If the list is empty, verify the architecture and directory. Once you have confirmed that you selected the ARM64 `viostor` driver, you can clear **Hide drivers that aren’t compatible with this computer’s hardware** to display the entries.
4. Return to the disk list and click **Refresh** if needed. With the example disk size, you should see about 30 GiB of **Disk 0 Unallocated Space**. Select the new system disk and click **Next**. Wait for Windows to create partitions, copy files, and restart. Continue from **Windows Boot Manager**.
5. The VM has no network adapter on its first boot. If the installation media provides `OOBE\BYPASSNRO`, press **Shift+F10** on the network setup page and run that command. Wait for the restart and choose offline setup. Create a dedicated local administrator account for the sandbox and set a password. Once the desktop opens, shut Windows down normally and wait for StratoVirt to exit on the host.

### 2.2 Create a TAP interface

On the Linux host, run `ip route show default` and replace `eth0` below with the actual outbound interface. The VM reaches external networks through the `win-tap0` TAP interface and NAT.

```bash
ip route show default
sudo ip tuntap add dev win-tap0 mode tap
sudo ip link set win-tap0 up
sudo ip addr add 169.254.0.22/30 dev win-tap0
sudo sysctl -w net.ipv4.ip_forward=1
sudo iptables -t nat -A POSTROUTING -s 169.254.0.20/30 -o eth0 -j MASQUERADE  # Replace eth0 with the host's outbound interface.
sudo iptables -A FORWARD -i win-tap0 -o eth0 -j ACCEPT
sudo iptables -A FORWARD -i eth0 -o win-tap0 -m state --state RELATED,ESTABLISHED -j ACCEPT
ip -br addr show win-tap0
```

### 2.3 Create the envd tools ISO on the host

On the **Linux build machine**, run the following commands from the root of the KASandbox source tree. The repository’s `make -C packages/envd build` targets Linux. The Windows system disk requires an ARM64 build of `envd.exe` for Windows.

```bash
(
  cd packages/envd &&
  mkdir -p bin &&
  CGO_ENABLED=0 GOOS=windows GOARCH=arm64 go build \
    -ldflags "-X=main.commitSHA=$(git rev-parse --short HEAD)" -o bin/envd.exe .
)
file packages/envd/bin/envd.exe
sha256sum packages/envd/bin/envd.exe
```

Check that the build succeeded and that `file` reports `PE32+` and `Aarch64`. Record the SHA-256 hash for comparison in the guest. Continue from the **repository root**. The tools disc uses the volume label `E2B_TOOLS` and Joliet to preserve long filenames on Windows. The command includes the Chinese guide from the `android` branch as `GUIDE.txt` so you can open it in Notepad.

```bash
sudo dnf install -y genisoimage
mkdir -p ~/win11-vm
genisoimage -J -R -V E2B_TOOLS -o ~/win11-vm/e2b-tools.iso -graft-points \
  GUIDE.txt=docs/zh/e2b_windows_user_guide.md \
  envd.exe=packages/envd/bin/envd.exe \
  install-envd.ps1=scripts/windows/install-envd.ps1 \
  uninstall-envd.ps1=scripts/windows/uninstall-envd.ps1 \
  Setup-E2B-Win11.ps1=scripts/windows/Setup-E2B-Win11.ps1
isoinfo -J -i ~/win11-vm/e2b-tools.iso -f
```

Verify that the ISO lists `GUIDE.txt`, `envd.exe`, `install-envd.ps1`, `uninstall-envd.ps1`, and `Setup-E2B-Win11.ps1`. If you build envd and create the Windows image on different machines, copy the ISO to `~/win11-vm/` on the Linux host. To include a corporate root certificate, append `"company-root.cer=/path/to/company-root.cer"` to the `genisoimage` command. Shut down any VM using the ISO before updating it. See the [installation script](https://gitcode.com/openeuler/KASandbox/blob/android/scripts/windows/install-envd.ps1), [uninstallation script](https://gitcode.com/openeuler/KASandbox/blob/android/scripts/windows/uninstall-envd.ps1), and [image configuration script](https://gitcode.com/openeuler/KASandbox/blob/android/scripts/windows/Setup-E2B-Win11.ps1).

### 2.4 Install the graphics and network drivers and configure networking

In `~/win11-vm`, boot Windows from the existing system disk with the VirtIO driver and envd tools ISOs attached. Once the desktop opens, you can follow section 3.1 to copy the tools to drive C, then copy the network commands below from `C:\e2b\tools\GUIDE.txt`.

```bash
cd ~/win11-vm
sudo ~/stratovirt/target/release/stratovirt \
  -machine type=virt -smp 8 -cpu host,pmu=on -m 8G \
  -drive file=./install-pflash.raw,if=pflash,unit=0,readonly=false \
  -drive file=./win11.qcow2,id=disk,format=qcow2,readonly=false,direct=off,aio=off \
  -device virtio-blk-pci,drive=disk,id=blk_1,bus=pcie.0,addr=0x2.0x0 \
  -qmp unix:/tmp/stratovirt.sock21,server,nowait -serial stdio \
  -device nec-usb-xhci,bus=pcie.0,addr=0x9,id=usb \
  -device usb-kbd,id=kbd -device usb-tablet,id=mse \
  -disable-seccomp -vnc 0.0.0.0:2 \
  -device ramfb,id=ramfb1 \
  -drive if=none,id=iso1,format=raw,media=cdrom,readonly=true,aio=off,direct=false,file=./virtio-win-0.1.285.iso \
  -device usb-storage,drive=iso1,id=virtio-win \
  -drive if=none,id=toolsiso,format=raw,media=cdrom,readonly=true,aio=off,direct=false,file=./e2b-tools.iso \
  -device usb-storage,drive=toolsiso,id=e2b-tools \
  -device virtio-gpu-pci,bus=pcie.0,addr=0x10,id=gpu \
  -netdev tap,ifname=win-tap0,id=hostnet0 \
  -device virtio-net-pci,netdev=hostnet0,id=net0,bus=pcie.0,addr=0x6,mac=02:FC:00:00:00:05
```

**Install the VirtIO GPU driver.** Connect over VNC and open **This PC** in Windows to find the VirtIO driver disc. Replace `E:` with the actual drive letter. Run the following commands in **PowerShell as administrator**.

```powershell
pnputil.exe /add-driver "E:\viogpudo\w11\ARM64\viogpudo.inf" /install
Get-CimInstance Win32_PnPEntity |
    Where-Object { $_.PNPDeviceID -like 'PCI\VEN_1AF4&DEV_1050*' } |
    Select-Object Name, Service, ConfigManagerErrorCode
```

Look for `Red Hat VirtIO GPU DOD controller` with `Service` set to `VioGpuDod` and `ConfigManagerErrorCode` set to `0`. Code `28` means the driver is still missing. If the query returns nothing, check that the startup command in this section includes `-device virtio-gpu-pci`.

**Install the network driver and configure networking.** In Windows, open **Device Manager → Network Controller → Update driver → Browse my computer for drivers** and select `NetKVM\w11\ARM64` on the VirtIO disc. After installation, open **Command Prompt as administrator**. Check the interface name first and replace `Ethernet` with the actual name. If you use an internal DNS server, replace `8.8.8.8` with its address.

```cmd
netsh interface show interface
netsh interface set interface "Ethernet" admin=enable
netsh interface ip set address "Ethernet" static 169.254.0.21 255.255.255.252 169.254.0.22
netsh interface ipv4 set dns name="Ethernet" static 8.8.8.8
ipconfig /all
```

Verify the IPv4 address (`169.254.0.21`), subnet mask (`255.255.255.252`), default gateway (`169.254.0.22`), and DNS server. Keep the VM running and continue with section 3.1 in the same desktop session.

## 3. Configure the Windows image and verify automatic startup

### 3.1 Copy the tools to drive C and install envd

1. Connect to the VM from section 2.4 over VNC and sign in with the dedicated local administrator account. Open **File Explorer → This PC** and locate the read-only disc labeled **E2B_TOOLS**. The Windows system disk is drive C.
2. If only drive C appears, press **Win+R**, enter `diskmgmt.msc`, and select **Action → Rescan Disks**. If the **E2B_TOOLS** volume appears without a drive letter, right-click it, select **Change Drive Letter and Paths → Add**, and accept the available letter. Return to **This PC** and open the disc by label. If Disk Management cannot find the disc, shut down the VM and check that the startup command in section 2.4 attaches `e2b-tools.iso`.
3. Create `C:\e2b\tools` and copy all files from the root of the tools disc into it. Open `C:\e2b\tools\GUIDE.txt` in Notepad to copy commands inside the guest.
4. Search for **Windows PowerShell** in the Start menu and select **Run as administrator**. Check that the SHA-256 hash matches the value from section 2.3 before running the installation script.

```powershell
Set-Location C:\e2b\tools
Get-FileHash .\envd.exe -Algorithm SHA256
powershell.exe -NoProfile -ExecutionPolicy Bypass -File .\install-envd.ps1
Get-ScheduledTask -TaskName envd-interactive | Select-Object TaskName, State
```

The installer copies the binary to `C:\e2b\envd\envd.exe`, verifies its version, adds an inbound rule for TCP port 49983, and starts the `envd-interactive` scheduled task (`Priority=3`). The task runs **at logon for the specified user** with **highest privileges**. It uses the desktop user’s interactive token, so registration requires no password. Open elevated PowerShell with the same account you used to sign in. The script checks the account and session and reports success only when `envd.exe` in that session listens on TCP port 49983.

**envd environment variables**. This guide uses the guest address `169.254.0.21` and a fixed executable path. Installation and removal require no changes to `PATH` or machine-wide environment variables.

| Optional variable | Windows default |
|---|---|
| `E2B_RUN_DIR` | Uses `%LOCALAPPDATA%\e2b\run` for the signed-in user. If `LOCALAPPDATA` is unavailable, it uses `e2b\run` under the temporary directory. |
| `E2B_FORWARD_BIND_IP` | The port forwarder binds to `169.254.0.21`. The task argument `-port 49983` sets the listening port for envd itself. |

Values already set in an older image take precedence. Run `Get-Item Env:E2B_RUN_DIR,Env:E2B_FORWARD_BIND_IP -ErrorAction SilentlyContinue` in the target user’s PowerShell session to inspect overrides. Both scripts preserve custom settings. If you change persistent user environment variables, sign in again and verify the newly started task.

### 3.2 Configure automatic logon, shutdown, and boot recovery

After a cold boot, the desktop user must sign in to trigger the envd task. Run the image configuration script in elevated PowerShell as the local administrator from section 3.1. The `-EnableAutoLogon` option detects the current local account and prompts for its Windows password. Winlogon requires the password and cannot use a PIN. Verify the password with the cold boot test in section 3.4. **Winlogon stores the password in a readable registry value in the image.** Use credentials dedicated to this template and restrict access to the raw image and Harbor project. Omit this option if you already configured the same account with Sysinternals Autologon. See [Microsoft’s automatic logon guidance](https://learn.microsoft.com/en-us/troubleshoot/windows-server/user-profiles-and-logon/turn-on-automatic-logon).

```powershell
Set-Location C:\e2b\tools
powershell.exe -NoProfile -ExecutionPolicy Bypass -File .\Setup-E2B-Win11.ps1 -EnableAutoLogon
```

In the guest, press **Win+R**, enter `ms-settings:powersleep`, and press Enter. Under **System → Power & battery (or Power) → Energy saver**, turn off **Always use energy saver**. If you see a battery level setting for automatic activation, set it to **Never**. Press **Win+A** to open Quick Settings and turn off **Energy saver** if it is still on.

| Image setting | Behavior and verification |
|---|---|
| Automatic logon | On a cold boot, Winlogon uses the current computer name and local username to sign in. You do not need to enter the Windows password over VNC. After logon, envd starts in the same desktop session. |
| Windows PowerShell execution policy | The script persistently sets the `LocalMachine` execution policy to `Bypass`. Open a new Windows PowerShell window, run `Get-ExecutionPolicy -List`, and check the `LocalMachine` row. |
| Screen saver, lock screen, and Dynamic Lock | The script sets `ScreenSaveActive` to `0` for the desktop user, clears `SCRNSAVE.EXE`, and configures the lock screen and machine inactivity timeout policies. It sets the machine-wide DWORD `DevicePresenceEnabled=0` under `HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\Authentication\LogonUI`. After a cold boot, check **Settings → Accounts → Sign-in options → Dynamic lock**. |
| Virtual hardware clock | StratoVirt provides a UTC hardware clock. The script sets `RealTimeIsUniversal` to DWORD `1`. After a cold boot, compare `(Get-Date).ToUniversalTime().ToString("o")` in the guest with `date -u` on the host. Clock skew can make newly issued CA or site certificates appear invalid because their validity period has yet to start. |
| Power and Fast Startup | The script disables automatic display shutdown and sleep on AC power, runs `powercfg /h off` to disable hibernation, and sets `HiberbootEnabled` to `0` to disable Fast Startup. |
| Boot failure handling | The script sets `bootstatuspolicy IgnoreAllFailures` and `recoveryenabled No` on the default Windows boot entry and removes any existing `recoverysequence`. After a failure, Boot Manager attempts a normal boot and skips automatic Windows Recovery Environment (WinRE) recovery triggered by the failure status. |
| Windows Update | The script disables automatic updates (`NoAutoUpdate=1`). Patch the base image regularly. |
| Defender | Real-time protection stays on. Defender skips catch-up quick and full scans. Scheduled scans run at low priority with a target average CPU usage of 15%. |
| Disk maintenance | The script disables `StartComponentCleanup` and `ScheduledDefrag`. |
| Windows SmartScreen | A machine policy turns off **Check apps and files** for all users. After a cold boot, check **Windows Security → App & browser control → Reputation-based protection settings**. See [SmartScreen policies](https://learn.microsoft.com/en-us/windows/security/operating-system-security/virus-and-threat-protection/microsoft-defender-smartscreen/available-settings). |
| UAC prompts | The script sets both `ConsentPromptBehaviorAdmin` and `EnableLUA` to `0`. After a cold boot, Admin Approval Mode is off and local administrators can run elevated programs without a confirmation prompt. |
| Windows Firewall | The script disables the domain, private, and public firewall profiles in the guest. After the cold boot in section 3.4, check that `Enabled` is `False` for all three. |

Run the following read-only checks in elevated PowerShell in the guest. Hibernation should be unavailable and `HiberbootEnabled` should be `0x0`. The default boot entry should show `IgnoreAllFailures` and `recoveryenabled No` and have no `recoverysequence` entry. These settings control recovery on the next boot. Windows crash dump settings separately control automatic restarts after a blue screen. See [Microsoft’s boot status policy documentation](https://learn.microsoft.com/en-us/windows-hardware/drivers/devtest/bcdedit--set).

```powershell
powercfg.exe /a
reg.exe query 'HKLM\SYSTEM\CurrentControlSet\Control\Session Manager\Power' /v HiberbootEnabled
bcdedit.exe /enum '{default}'
```

### 3.3 Preinstall desktop automation tools as needed

**Python, keyboard and mouse control, and screenshots**. For desktop automation, install Python and Git from elevated PowerShell in the guest, then reopen the terminal. This example uses a machine-wide installation of ARM64 Python 3.13.

```powershell
winget install --id Python.Python.3.13 -e --scope machine
winget install --id Git.Git -e --source winget
```

```powershell
py -3.13 -m pip install numpy pyautogui pillow requests
py -3.13 -c "import pyautogui; print(pyautogui.size())"
```

The output should give the desktop width and height. For image matching, also run `py -3.13 -m pip install opencv-python-headless`. For an offline installation, choose wheels that match the Python version and Windows ARM64 architecture.

**Edge and corporate certificates**. To automate Edge, run the commands below under the same account. The `-ConfigureEdge` option configures policies for first launch, sign-in and sync, password saving, autofill, notifications, and recommendations. Restart Edge and visit `edge://policy` to check the active policies. If you use a corporate HTTPS proxy or internal sites, verify the certificate fingerprint before importing the corporate root certificate from the tools disc into the machine certificate store.

```powershell
powershell.exe -NoProfile -ExecutionPolicy Bypass -File C:\e2b\tools\Setup-E2B-Win11.ps1 -ConfigureEdge
# For environments that use a corporate root certificate
certutil.exe -addstore -f Root C:\e2b\tools\company-root.cer
```

**Start noVNC at boot**. For browser access to the desktop, run `Test-NetConnection 169.254.0.22 -Port 5902` in the guest and verify that `TcpTestSucceeded` is `True`. In elevated PowerShell, install websockify using the machine-wide ARM64 Python 3.13 installation. If you installed Python elsewhere, set `$python` to the actual path of the system-wide interpreter.

```powershell
git clone https://github.com/novnc/noVNC.git C:\noVNC
$python = 'C:\Program Files\Python313-arm64\python.exe'
& $python -s -m pip install websockify
& $python -s -c "import websockify; print(websockify.__file__)"
```

Verify that the module path is under the machine-wide Python installation directory. Register the task in the same window. It starts at boot as `SYSTEM` with the highest privileges, using the same Python interpreter to run websockify. It listens on TCP port 6080 in the guest and forwards traffic to StratoVirt’s VNC port 5902.

```powershell
$action = New-ScheduledTaskAction -Execute $python -Argument '-m websockify --web C:\noVNC 0.0.0.0:6080 169.254.0.22:5902'
$trigger = New-ScheduledTaskTrigger -AtStartup
$principal = New-ScheduledTaskPrincipal -UserId 'SYSTEM' -LogonType ServiceAccount -RunLevel Highest
$settings = New-ScheduledTaskSettingsSet -ExecutionTimeLimit ([TimeSpan]::Zero) -RestartCount 10 -RestartInterval (New-TimeSpan -Minutes 1)
Register-ScheduledTask -TaskName noVNC -Action $action -Trigger $trigger -Principal $principal -Settings $settings -Force
if (-not (Get-NetFirewallRule -Name 'E2B-noVNC' -ErrorAction SilentlyContinue)) {
    New-NetFirewallRule -Name 'E2B-noVNC' -DisplayName 'E2B noVNC' -Direction Inbound -Protocol TCP -LocalPort 6080 -Action Allow
}
Start-ScheduledTask -TaskName noVNC
```

### 3.4 Cold boot and verify the image

Run `shutdown.exe /s /t 0` in Windows. Wait for StratoVirt to exit, then run the command below on the Linux host to boot Windows from the system disk with the TAP adapter attached. This cold boot uses the same read-only firmware and VirtIO GPU configuration as an E2B Windows sandbox (PCI address `0x7`, resolution 1280×720). Install the graphics driver as described in section 2.4 first.

```bash
cd ~/win11-vm
sudo ~/stratovirt/target/release/stratovirt \
  -machine type=virt -smp 8 -cpu host,pmu=on -m 8G \
  -drive file=/usr/share/edk2/aarch64/QEMU_EFI-pflash.raw,if=pflash,unit=0,readonly=true \
  -drive file=./win11.qcow2,id=disk,format=qcow2,readonly=false,direct=off,aio=off \
  -device virtio-blk-pci,drive=disk,id=blk_1,bus=pcie.0,addr=0x2.0x0 \
  -qmp unix:/tmp/stratovirt.sock21,server,nowait -serial stdio \
  -device nec-usb-xhci,bus=pcie.0,addr=0x9,id=usb \
  -device usb-kbd,id=kbd -device usb-tablet,id=mse \
  -disable-seccomp -vnc 0.0.0.0:2 \
  -device virtio-gpu-pci,id=gpu,bus=pcie.0,addr=0x7,xres=1280,yres=720 \
  -netdev tap,ifname=win-tap0,id=hostnet0 \
  -device virtio-net-pci,netdev=hostnet0,id=net0,bus=pcie.0,addr=0x6,mac=02:FC:00:00:00:05
```

Connect over VNC to confirm that Windows signed in automatically and opened the desktop. Run these checks in elevated PowerShell in the guest.

```powershell
Get-ScheduledTask -TaskName envd-interactive | Select-Object TaskName, State
Get-Process envd,explorer -IncludeUserName | Select-Object ProcessName, Id, SessionId, UserName
Get-NetTCPConnection -LocalPort 49983 -State Listen | Select-Object LocalAddress, OwningProcess
Get-NetFirewallProfile -PolicyStore ActiveStore | Select-Object Name, Enabled
```

The task should be `Running`. The envd process and the desktop `explorer` process should share the same user and session. The PID listening on port `49983` should belong to envd. On the **Linux host**, run `curl -fsS -o /dev/null -w '%{http_code}\n' http://169.254.0.21:49983/health` and check for HTTP `200`.

**Verify noVNC from your PC if installed**

1. In PowerShell in the Windows guest, check that `Get-ScheduledTask noVNC` shows `Running` and `Get-NetTCPConnection -LocalPort 6080 -State Listen` lists a listener.
2. In a terminal on **your PC**, replace `user@linux-host` with the SSH username and reachable address of the Linux host. Keep the terminal open. The tunnel forwards `127.0.0.1:6080` on your PC through the host to `169.254.0.21:6080` in the Windows guest.

   ```bash
   ssh -N -o ExitOnForwardFailure=yes -L 127.0.0.1:6080:169.254.0.21:6080 user@linux-host
   ```

3. Open `http://127.0.0.1:6080/vnc.html` in a browser on **your PC** and click **Connect**. Verify that you see the signed-in Windows desktop and can open the Start menu with the mouse. Press **Ctrl+C** in the SSH terminal to close the tunnel.

### 3.5 Uninstall or replace envd

To replace the binary, shut Windows down normally. Create a tools ISO with the new binary as described in section 2.3 and attach it as described in section 2.4. Copy the new files to `C:\e2b\tools` as in section 3.1, then run the following commands in elevated PowerShell.

```powershell
Set-Location C:\e2b\tools
powershell.exe -NoProfile -ExecutionPolicy Bypass -File .\uninstall-envd.ps1
Test-Path 'C:\e2b\envd\envd.exe'
Get-ScheduledTask -TaskPath '\' -TaskName envd-interactive -ErrorAction SilentlyContinue
Get-NetFirewallRule -Name E2B-Envd -ErrorAction SilentlyContinue
```

Expect `Test-Path` to return `False` and the last two queries to return no output. The uninstaller removes only the envd task, process, inbound rule, and installed binary. To prepare a working E2B template, run the installation script from `C:\e2b\tools` again, then boot from the system disk alone and verify it as described in section 3.4.

## 4. Upload the raw image and build a template

### 4.1 Convert and upload the system disk

Run `shutdown.exe /s /t 0` in the **Windows guest**. Once StratoVirt has exited, convert the disk on the **Linux host**. Choose a new output filename to preserve existing images.

```bash
cd ~/win11-vm
~/stratovirt/target/release/stratovirt-img convert -f qcow2 -O raw win11.qcow2 win11-25h2.raw
```

In a terminal with access to Harbor, change to the directory containing the raw file. Supply your registry, project, tag, and an account with push access. This example uses a trusted HTTPS registry.

```bash
export REGISTRY='<HARBOR_IP>:30443'
export PROJECT='e2b-orchestration'
export WINDOWS_OS_URL="$REGISTRY/$PROJECT/windows-os:25h2-arm64-v1"
read -rp 'Harbor username: ' HARBOR_USER
read -rsp 'Harbor password: ' HARBOR_PASS && echo
export HARBOR_USER HARBOR_PASS
printf '%s' "$HARBOR_PASS" | oras login "$REGISTRY" -u "$HARBOR_USER" --password-stdin
oras push "$WINDOWS_OS_URL" 'win11-25h2.raw:application/vnd.e2b.raw.image'
```
### 4.2 Build a template with the Python SDK

On the **SDK client**, install the SDK from the root of the KASandbox repository and set the cluster IP. Reuse `WINDOWS_OS_URL` from section 4.1. For a private Harbor project, also set `HARBOR_USER` and `HARBOR_PASS` for an account with pull access.

```bash
python3 -m venv .venv
source .venv/bin/activate
python -m pip install -e ./py-sdk
python -c 'from e2b import Template; assert callable(getattr(Template(), "from_image_raw", None)), "SDK lacks from_image_raw"'
export E2B_CLUSTER_IP='<CLUSTER_IP>'
export E2B_CONFIG_PATH='/root/.e2b/config.json'
```

Save the following script as `test_windows_sdk.py`. It loads the E2B configuration, builds a template from the raw image, and creates a sandbox for verification. It uses `E2B_API_KEY` if set, otherwise it reads `teamApiKey` from the configuration file. The API address defaults to `http://<CLUSTER_IP>:3000` and the domain defaults to `e2b.app`. Use `E2B_API_URL` and `E2B_DOMAIN` to override them. The SDK client normally reaches envd through a sandbox domain that points to the cluster’s client-proxy.

```python
import argparse
import json
import os
from pathlib import Path

from e2b import Sandbox, Template, default_build_logger


def load_and_set_env():
    if not os.getenv("E2B_API_KEY"):
        path = Path(os.getenv("E2B_CONFIG_PATH", "/root/.e2b/config.json"))
        if not path.is_file():
            raise SystemExit(f"E2B configuration file not found: {path}")
        config = json.loads(path.read_text(encoding="utf-8"))
        if not config.get("teamApiKey"):
            raise SystemExit(f"{path} is missing teamApiKey")
        os.environ["E2B_API_KEY"] = config["teamApiKey"]
        if config.get("accessToken"):
            os.environ.setdefault("E2B_ACCESS_TOKEN", config["accessToken"])

    if not os.getenv("E2B_API_URL"):
        os.environ["E2B_API_URL"] = f"http://{os.environ['E2B_CLUSTER_IP']}:3000"
    os.environ.setdefault("E2B_DOMAIN", "e2b.app")


def build_windows_template():
    template = Template().from_image_raw(
        url=os.environ["WINDOWS_OS_URL"],
        username=os.getenv("HARBOR_USER"),
        password=os.getenv("HARBOR_PASS"),
        os_type="windows",
    )
    build = Template.build(
        template,
        name="windows-25h2",
        vmm_type="stratovirt",
        cpu_count=4,
        memory_mb=8192,
        on_build_logs=default_build_logger(),
    )
    print("Windows template ID:", build.template_id)
    return build.template_id


def create_windows_sandbox(template_id):
    sbx = Sandbox.create(template_id, timeout=300)
    try:
        print("Sandbox ID:", sbx.sandbox_id)
        print("Current user:", sbx.commands.run("whoami").stdout.strip())
        print("Hostname:", sbx.commands.run("hostname").stdout.strip())
    finally:
        sbx.kill()


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--template", help="Use an existing template ID and skip the build")
    args = parser.parse_args()

    load_and_set_env()
    template_id = args.template or build_windows_template()
    create_windows_sandbox(template_id)
```

Run the script to build and verify the template for the first time.

```bash
python test_windows_sdk.py
```

## 5. Create and verify a Windows sandbox from an existing template

On the SDK client, reuse the virtual environment, script, and E2B connection settings from section 4.2. Pass an existing template ID to `--template` to create a sandbox directly.

```bash
python test_windows_sdk.py --template '<WINDOWS_TEMPLATE_ID>'
```

The script prints the sandbox ID, runs `whoami` and `hostname`, and prints the current user and hostname. The `finally` block releases the instance even if a command fails.

### 5.1 Enable a transparent proxy and automatic CA injection for Windows sandboxes (optional)

Use this section if Windows applications need to access HTTPS through a proxy under the node’s policy. You can reuse the existing Windows template. The proxy and CA private key stay on the **Linux runtime node**. When creating the sandbox, the orchestrator uses envd to import the public CA certificate into the **Windows sandbox**.

This example uses **systemd, native E2B networking, and a dedicated ARM64 test node**. Prepare an HTTPS test site you control, shown here as `probe.lab.example`. Make sure the sandbox can resolve and reach the site, traffic to the site goes through the proxy, the proxy trusts the site certificate, and `GET /e2b-proxy-check` returns HTTP 200. Use the same actual domain in the addon, node configuration, and verification request below.

#### Step 1. Install mitmdump on the Linux node

The repository scripts default to **mitmproxy 11.1.3**. The [official Linux ARM64 archive](https://downloads.mitmproxy.org/11.1.3/mitmproxy-11.1.3-linux-aarch64.tar.gz) includes `mitmdump`. Run the following commands on the ARM64 node.

```bash
(
  set -eu
  work=$(mktemp -d)
  trap 'rm -rf -- "$work"' EXIT
  version=11.1.3
  curl -fL --retry 3 -o "$work/mitmproxy.tar.gz" \
    "https://downloads.mitmproxy.org/$version/mitmproxy-$version-linux-aarch64.tar.gz"
  tar -xzf "$work/mitmproxy.tar.gz" -C "$work" mitmdump
  sudo install -Dm755 "$work/mitmdump" /opt/mitmproxy/mitmdump
  /opt/mitmproxy/mitmdump --version
)
```

#### Step 2. Install the test addon on the same node

`mitmdump` proxies the connections, and `addon.py` defines how the proxy handles requests. This minimal addon adds the sandbox ID to the test response and writes the same ID to the proxy log so you can compare them. Save the code as `addon.py` on the dedicated test node. Deployments with existing policies should keep their own addons. See the [official mitmproxy addon examples](https://docs.mitmproxy.org/stable/addons/examples/).

```python
import logging
import os

from mitmproxy import http


def response(flow: http.HTTPFlow) -> None:
    if (flow.request.method, flow.request.pretty_host, flow.request.path) != (
        "GET", "probe.lab.example", "/e2b-proxy-check"
    ):
        return
    sandbox_id = os.environ["SANDBOX_ID"]  # The orchestrator sets this when starting the proxy.
    flow.response.headers["X-E2B-Proxy-Check"] = sandbox_id
    logging.info("e2b-proxy-check sandbox=%s status=%s", sandbox_id, flow.response.status_code)
```

```bash
sudo install -Dm644 addon.py /opt/opensandbox-egress/windows-check/addon.py
```

#### Step 3. Enable the proxy and generate the default CA on the same node

Set these variables in `/opt/e2b-infra/.env` on the runtime node. This example uses separate directories for CA files and logs and limits HTTPS inspection to port 443 on the test site. The `--allow-hosts` value is a regular expression. Keep the literal dot matches when substituting your domain.

```bash
SANDBOX_EGRESS_PROXY_MODE=per-sandbox
SANDBOX_PROXY_BINARY=/opt/mitmproxy/mitmdump
SANDBOX_PROXY_ADDON=/opt/opensandbox-egress/windows-check/addon.py
SANDBOX_PROXY_CA_AUTO=true
SANDBOX_PROXY_CONFDIR=/var/lib/e2b/windows-check-ca
SANDBOX_PROXY_LOG_DIR=/var/log/e2b/windows-check-proxy
SANDBOX_PROXY_EXTRA_ARGS='--allow-hosts ^probe[.]lab[.]example:443$'
```

If the site uses a private CA, place the public certificate of the CA that issued the **site certificate** on the node. Append `--set ssl_verify_upstream_trusted_ca=/path/to/origin-ca.pem` to the same `SANDBOX_PROXY_EXTRA_ARGS` value. This option replaces the proxy’s default trust bundle for upstream connections.

**Start the orchestrator with `SANDBOX_PROXY_CA_AUTO=true` to generate the default CA.** On the first start with an empty directory, the orchestrator creates a CA named `e2b-egress-auto-ca`. On subsequent starts, it reuses the valid CA in that directory. These commands assume the systemd service runs as root. Other service accounts need write access to both directories. Run the commands when you can restart the service on the test node.

```bash
sudo install -d -m 700 /var/lib/e2b/windows-check-ca /var/log/e2b/windows-check-proxy
sudo systemctl restart e2b-orchestrator.service
systemctl is-active e2b-orchestrator.service
sudo openssl x509 -in /var/lib/e2b/windows-check-ca/current/mitmproxy-ca-cert.pem \
  -noout -subject -dates -fingerprint -sha256
```

Check that the service is `active`. Record the SHA-256 fingerprint after the equals sign on the last line for comparison on the SDK client. Windows receives the public certificate in `mitmproxy-ca-cert.pem`. Keep `mitmproxy-ca.pem` on the node because it contains the signing key. If `current/mitmproxy-ca-cert.pem` is missing, run `sudo journalctl -u e2b-orchestrator.service -n 50 --no-pager` and check the addon path, CA directory permissions, and startup errors.

#### Step 4. Create and verify an instance on the SDK client

Use the SDK environment from section 4.2. Save the verification script below alongside `test_windows_sdk.py`. Set `WINDOWS_TEMPLATE_ID` and `EXPECTED_CA_SHA256` before running it. Use the fingerprint from the previous step, with or without colons. In a cluster, ensure that the instance runs on the configured node and use that node’s fingerprint.

The `metadata` below selects a dedicated proxy for this instance, supplies a nonempty policy identity, and enables HTTPS proxy processing. PowerShell in the Windows sandbox checks the trusted root certificate store and then requests the test URL directly. Both checks must pass.

```python
import os

from e2b import Sandbox
from test_windows_sdk import load_and_set_env

load_and_set_env()
expected = os.environ["EXPECTED_CA_SHA256"].strip().replace(":", "")
sbx = Sandbox.create(
    os.environ["WINDOWS_TEMPLATE_ID"],
    timeout=600,
    metadata={
        "cri-multiplex.dev/egress-mode": "per-sandbox",
        "cri-multiplex.dev/sandbox-mis": "windows-validation",
        "cri-multiplex.dev/egress-mitm": "true",
    },
)
try:
    print("Sandbox ID", sbx.sandbox_id, flush=True)
    result = sbx.commands.run(r"""
$ErrorActionPreference = 'Stop'
$file = 'C:\ProgramData\E2B\certs\egress-ca.cer'
$cert = [Security.Cryptography.X509Certificates.X509Certificate2]::new($file)
$trusted = Get-Item -LiteralPath ("Cert:\LocalMachine\Root\" + $cert.Thumbprint)
$hash = [Security.Cryptography.SHA256]::Create()
try {
    $actual = [BitConverter]::ToString($hash.ComputeHash($trusted.RawData)).Replace('-', '')
} finally { $hash.Dispose() }
if ($actual -ne $env:EXPECTED_CA_SHA256) { throw "CA fingerprint mismatch: $actual" }
$r = Invoke-WebRequest -UseBasicParsing -Uri 'https://probe.lab.example/e2b-proxy-check' -TimeoutSec 20
if ($r.StatusCode -ne 200 -or $r.Headers['X-E2B-Proxy-Check'] -ne $env:EXPECTED_ID) {
    throw 'Missing response marker from the test proxy for this sandbox'
}
"CA SHA256=$actual HTTP=$($r.StatusCode) sandbox=$env:EXPECTED_ID"
""", envs={"EXPECTED_CA_SHA256": expected, "EXPECTED_ID": sbx.sandbox_id})
    print(result.stdout.strip())
finally:
    sbx.kill()
```

On the runtime node, use the sandbox ID printed by the script to check the addon log.

```bash
sid='<SANDBOX_ID_FROM_SCRIPT>'
sudo grep -F "e2b-proxy-check sandbox=$sid status=200" "/var/log/e2b/windows-check-proxy/$sid.log"
```

A matching fingerprint in the Windows trusted root store confirms CA injection. The same sandbox ID in the response header and node log confirms that the HTTPS request passed through this instance’s proxy.

### Troubleshooting

| Symptom | What to check |
|---|---|
| Windows Setup cannot find the system disk | Check that the driver ISO is attached during installation, the Windows 11 ARM64 `viostor` driver is loaded, and the system disk device is `virtio-blk-pci`. |
| The build cannot find the firmware or StratoVirt | On the affected node, check the paths and permissions of the firmware and RPM binary as described in section 1.2. Run `journalctl -u e2b-orchestrator.service` to check for startup errors. The Windows firmware filename is `QEMU_EFI-pflash.raw`. |
| The build times out waiting for envd | Cold boot from the system disk alone as described in section 3.4. Check automatic logon, task status, the process session, port `49983`, and the response to `/health` from the host. If all checks pass, compare the measured cold boot time with `ENVD_TIMEOUT` in `/opt/e2b-infra/.env` on the build node. |
| The guest is listening but the host cannot connect | Run `ipconfig /all` in the guest. Check the NetKVM driver, the static address and gateway on the active adapter, and the TAP address on the Linux host. If the guest firewall is back on, check the inbound rule for `envd.exe` on TCP port 49983. |
| The template cannot read the envd version | Run `& 'C:\e2b\envd\envd.exe' --version` manually. Verify the exact path, confirm that the binary is a Windows ARM64 executable, and check that it prints a nonempty version. |
| Sandbox creation succeeds but SDK commands cannot connect | Check sandbox domain resolution and routing through client-proxy from the SDK client. For local development, also check that `E2B_SANDBOX_URL` points to the actual proxy endpoint. |
