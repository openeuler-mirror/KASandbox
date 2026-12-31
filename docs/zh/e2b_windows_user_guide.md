# E2B 对接 StratoVirt 支持 Windows 沙箱用户指南

本文以 920B ARM64 节点和 Windows 11 25H2 ARM64 为例，从安装 ISO 制作带 envd 的系统盘，将系统盘导入 E2B，再用 Python SDK 创建 Windows 沙箱并执行 PowerShell 命令。

如果已有预配置镜像，可先按第 3 节核对 envd 的安装路径、登录任务和端口，再从第 4 节开始。已有 Windows 模板可直接执行第 5 节。

## 1. 准备节点和安装介质

| 执行位置 | 需要准备的环境 |
|---|---|
| Linux 宿主机 | ARM64、KVM、带 USB 存储、ramfb、VirtIO GPU 和 VNC 支持的 StratoVirt、`stratovirt-img`、`edk2-aarch64`、`iproute`、`iptables`、制作工具盘的 `genisoimage`。为 qcow2、raw 和上传预留磁盘空间，示例系统盘的逻辑容量为 30 GiB。 |
| Windows 安装介质 | Windows 11 **25H2 ARM64** 安装 ISO，以及含 ARM64 存储和网卡驱动的 `virtio-win-0.1.285.iso`。微软下载页会更新发布版本，请核对实际取得的 ISO。[Windows 11 Arm64 下载页](https://www.microsoft.com/en-us/software-download/windows11arm64) · [VirtIO 驱动归档](https://fedorapeople.org/groups/virt/virtio-win/direct-downloads/archive-virtio/virtio-win-0.1.285-1/) |
| E2B 构建和运行节点 | 已部署 API 和 client-proxy，orchestrator 由节点上的 systemd 服务管理，可访问 Harbor。确认 KVM、NBD 和模板所需内存可用，使用大页时按模板内存和并发量预留。基础服务部署见 [E2B 使用文档](./e2b_user_guide.md)。 |
| 编译及 SDK 客户端 | KASandbox [`android` 分支](https://gitcode.com/openeuler/KASandbox/tree/android)的源码、满足仓库 `go.work` 要求的 Go、Python 3.10 或以上，以及 ORAS。编译 envd 和运行 SDK 均可在 Linux 上完成。 |

### 1.1 从源码编译制镜工具

在 Linux 宿主机上编译 `stratovirt` 和 `stratovirt-img`。下文从用户主目录检出源码，制镜时直接使用 `target/release` 下的二进制。

```bash
cd ~
git clone --branch dev https://gitcode.com/openeuler/stratovirt.git
cd stratovirt
make build
cargo build --all-features --workspace --bins --release
ls -l target/release/stratovirt target/release/stratovirt-img
```

安装 ARM64 UEFI 固件，确认宿主机能访问 KVM。

```bash
sudo dnf install -y edk2-aarch64
uname -m
ls -l /dev/kvm /usr/share/edk2/aarch64/QEMU_EFI-pflash.raw
```

### 1.2 为 systemd 部署的 orchestrator 准备运行文件

在每个构建和运行节点确认 orchestrator 的实际路径。在没有设置覆盖值时，默认根目录分别是 `/stratovirt-versions` 和 `/firmware`。

```bash
pid=$(systemctl show e2b-orchestrator.service -p MainPID --value)
sudo cat "/proc/$pid/environ" | tr '\0' '\n' | grep -E '^(STRATOVIRT_VERSIONS_DIR|FIRMWARE_PACKAGES_ROOT)='
```

将下面的根目录换为上一步查到的值。首次部署时安装节点所需的 ARM64 固件和运行时，补齐缺失文件；已配置的节点直接检查已有文件。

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

部署时设置 `ORCHESTRATOR_TYPE=systemd`，并在 `ORCHESTRATOR_STATIC_NODES` 中填入实际节点名和 IP。节点上的 `e2b-orchestrator.service` 通过启动脚本读取 `/opt/e2b-infra/.env`。默认固件目录是 `/firmware`，默认 StratoVirt 版本根目录是 `/stratovirt-versions`。服务部署后，在各节点检查状态和日志。[E2B 使用文档第 4.7 节](./e2b_user_guide.md#47-orchestrator-承载方式可选)

```bash
systemctl status e2b-orchestrator.service --no-pager
journalctl -u e2b-orchestrator.service -n 30 --no-pager
```

### 1.3 安装 ORAS

在负责上传镜像的 ARM64 Linux 宿主机执行：

```bash
wget https://github.com/oras-project/oras/releases/download/v1.3.3/oras_1.3.3_linux_arm64.tar.gz
tar -xvf oras_1.3.3_linux_arm64.tar.gz
sudo mv oras /usr/local/bin/
oras version
```

## 2. 制作并预配置 Windows 系统盘

### 2.1 准备工作目录并安装 Windows

在 Linux 宿主机上创建 `~/win11-vm`，将 Windows 安装 ISO 和 VirtIO 驱动 ISO 放入其中。下列命令中的 ISO 文件名请按实际文件名替换。首次安装时创建一块 30 GiB （可根据需要自行调整）的 qcow2 系统盘，并复制一份供安装程序写入的 UEFI 固件。

```bash
mkdir -p ~/win11-vm
cd ~/win11-vm
ls -lh Win11_25H2_Chinese_Simplified_Arm64_v2.iso virtio-win-0.1.285.iso
cp /usr/share/edk2/aarch64/QEMU_EFI-pflash.raw ./install-pflash.raw
~/stratovirt/target/release/stratovirt-img create -f qcow2 win11.qcow2 30G
```

在工作目录中直接运行源码编译的 StratoVirt，挂载 Windows 安装盘和 VirtIO 驱动盘。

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

在个人PC中，用 VNC 客户端连接 Linux 宿主机的 TCP 端口 `5902`（显示号 `:2`）。如果进入 UEFI Shell，输入 `exit`，在 **Boot Manager** 中选择 Windows 安装盘对应的 **UEFI StratoVirt USB Storage**。选好语言和 Windows 版本后继续安装。

**如果安装程序停在“这台电脑无法运行 Windows 11”硬件检查页**，在这台虚拟机的安装环境内完成以下操作：

1. 按 **Shift+F10** 打开命令提示符，输入 `regedit` 并按回车。展开 **HKEY_LOCAL_MACHINE → SYSTEM → Setup**。
2. 右键单击左侧的 **Setup → 新建 → 项**，命名为 `LabConfig`。如果该项已经存在，直接选中它。此时地址栏应为 `计算机\HKEY_LOCAL_MACHINE\SYSTEM\Setup\LabConfig`。
3. 在右侧空白处右键单击，选择 **新建 → DWORD（32 位）值**，命名为 `BypassTPMCheck`。双击该值，将“数值数据”填为 `1`，点击**确定**。即使客户机是 ARM64，此处也要选择 DWORD（32 位）。
4. 用相同方法在 `LabConfig` 中分别新建 `BypassSecureBootCheck` 和 `BypassRAMCheck`，将各自的数值数据设为 `1`。确认右侧三个值的类型均为 `REG_DWORD`，数据均为 `0x00000001 (1)`。
5. 关闭注册表编辑器，在命令提示符输入 `exit`。回到安装窗口，点击**上一步**返回版本选择页面，重新选定版本并点击**下一步**，让安装程序重新检查。

**加载系统盘驱动并选择安装位置**

1. 到达“选择安装 Windows 11 的位置”页面后，点击**加载驱动程序 → 浏览**。展开卷标以 `virtio-win` 开头的驱动光盘。
2. 在光盘中展开 `viostor`，进入 Windows 11 版本目录，再选 `ARM64`。根据介质目录名，路径为 `viostor\win11\ARM64` 或 `viostor\w11\ARM64`。选中该文件夹，点击**确定**。
3. 在列表中选择 **Red Hat VirtIO SCSI controller**，点击**安装**或**下一步**。若列表为空，先核对架构和目录。确认选中 ARM64 的 `viostor` 后，可取消勾选“隐藏与此计算机硬件不兼容的驱动程序”以查看条目。
4. 回到磁盘列表，必要时点击**刷新**。按示例建盘时，应看到约 30 GiB 的“磁盘 0 未分配空间”。选中这块新建的系统盘，点击**下一步**，等待 Windows 创建分区、复制文件并重启。重启时从 **Windows Boot Manager** 继续。
5. 首次启动尚未挂载网卡。若该安装介质提供 `OOBE\BYPASSNRO`，在联网设置页按 Shift+F10 执行该命令，等待重启，然后选择脱机设置。为沙箱创建专用本地管理员账户并设置密码。进入桌面后正常关机，等待宿主机上的 StratoVirt 退出。

### 2.2 创建 TAP 网络接口

在 Linux 宿主机运行以下命令。按 `ip route show default` 的结果将 `eth0` 替换为实际出口网卡。虚拟机通过 TAP 和 NAT 访问外部网络，TAP 名称为 `win-tap0`。

```bash
ip route show default
sudo ip tuntap add dev win-tap0 mode tap
sudo ip link set win-tap0 up
sudo ip addr add 169.254.0.22/30 dev win-tap0
sudo sysctl -w net.ipv4.ip_forward=1
sudo iptables -t nat -A POSTROUTING -s 169.254.0.20/30 -o eth0 -j MASQUERADE  # eth0 是 Linux 宿主机的出网网卡，请按实际网卡名替换
sudo iptables -A FORWARD -i win-tap0 -o eth0 -j ACCEPT
sudo iptables -A FORWARD -i eth0 -o win-tap0 -m state --state RELATED,ESTABLISHED -j ACCEPT
ip -br addr show win-tap0
```

### 2.3 在宿主机制作 envd 工具盘

在有源码的 **Linux 编译机**上从 KASandbox 仓库根目录执行。仓库的 `make -C packages/envd build` 固定为 Linux 目标，Windows 系统盘需要 ARM64 版 `envd.exe`。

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

确认编译成功，`file` 的结果包含 `PE32+` 和 `Aarch64`。记下 SHA-256，以便在客户机中比对。继续在**仓库根目录**执行以下命令。工具盘卷标为 `E2B_TOOLS`，Joliet 保留 Windows 长文件名。将本指南在盘内命名为 `GUIDE.txt`，以便直接用记事本打开。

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

确认卷内列出 `GUIDE.txt`、`envd.exe`、`install-envd.ps1`、`uninstall-envd.ps1` 和 `Setup-E2B-Win11.ps1`。如果编译和制镜在两台机器上，将 ISO 复制到 Linux 宿主机的 `~/win11-vm/`。如需同时带入企业根证书，可在制盘命令最后追加 `"company-root.cer=/实际路径/企业根证书.cer"`。更新 ISO 前，先关闭使用它的虚拟机。[安装脚本](https://gitcode.com/openeuler/KASandbox/blob/android/scripts/windows/install-envd.ps1) · [卸载脚本](https://gitcode.com/openeuler/KASandbox/blob/android/scripts/windows/uninstall-envd.ps1) · [镜像配置脚本](https://gitcode.com/openeuler/KASandbox/blob/android/scripts/windows/Setup-E2B-Win11.ps1)

### 2.4 安装显卡和网卡驱动并配置 Windows 网络

在放有两个光盘镜像的 `~/win11-vm` 目录执行以下命令，从已有系统盘启动 Windows，同时挂载 VirtIO 驱动盘和 envd 工具盘。进入桌面后，可先按第 3.1 节将工具盘文件复制到 C 盘，从 `C:\e2b\tools\GUIDE.txt` 复制本节的网络配置命令。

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

**安装 VirtIO GPU 显卡驱动。** 连接 VNC，在 Windows 的“此电脑”中确认 VirtIO 驱动光盘的盘符。以下以 `E:` 为例，请按实际盘符替换。在**管理员 PowerShell** 中运行：

```powershell
pnputil.exe /add-driver "E:\viogpudo\w11\ARM64\viogpudo.inf" /install
Get-CimInstance Win32_PnPEntity |
    Where-Object { $_.PNPDeviceID -like 'PCI\VEN_1AF4&DEV_1050*' } |
    Select-Object Name, Service, ConfigManagerErrorCode
```

需要确认输出中有 `Red Hat VirtIO GPU DOD controller`，`Service` 为 `VioGpuDod`，`ConfigManagerErrorCode` 为 `0`。错误码 `28` 表示该显卡仍缺驱动。若查询无输出，先检查本节启动命令是否包含 `-device virtio-gpu-pci`。

**安装网卡驱动并配置网络。** 在 Windows **设备管理器 → 网络控制器 → 更新驱动程序 → 浏览我的电脑以查找驱动程序** 中选择 VirtIO 光盘上的 `NetKVM\w11\ARM64`。安装完成后，在**管理员命令提示符**执行以下命令。先确认网卡名称，按实际名称替换“以太网”。若环境使用内部 DNS，将示例中的 `8.8.8.8` 替换为其地址。

```cmd
netsh interface show interface
netsh interface set interface "以太网" admin=enable
netsh interface ip set address "以太网" static 169.254.0.21 255.255.255.252 169.254.0.22
netsh interface ipv4 set dns name="以太网" static 8.8.8.8
ipconfig /all
```

确认 IPv4 地址为 `169.254.0.21`、子网掩码为 `255.255.255.252`、默认网关为 `169.254.0.22`，并核对 DNS 服务器。保持此次虚拟机运行，在同一桌面继续执行第 3.1 节。

## 3. 配置 Windows 镜像并验证开机自启动

### 3.1 将工具复制到 C 盘并安装 envd

1. 在第 2.4 节启动的 Windows 虚拟机中，用 VNC 登录沙箱专用的本地管理员账户。打开**文件资源管理器 → 此电脑**，按卷标找到 **E2B_TOOLS**。这是挂入虚拟机的只读光盘；Windows 系统盘为 C 盘。
2. 若只看到 C 盘，按 **Win+R**，输入 `diskmgmt.msc`，选择**操作 → 重新扫描磁盘**。若能看到标记为 **E2B_TOOLS** 的光盘卷，但它没有驱动器号，右键选择**更改驱动器号和路径 → 添加**，接受 Windows 提供的空闲光驱号，再回到“此电脑”按卷标打开它。若磁盘管理中也没有该光盘，关机后检查第 2.4 节启动命令是否挂载了 `e2b-tools.iso`。
3. 在 C 盘新建 `C:\e2b\tools`，将工具光盘根目录中的全部文件复制到该文件夹。用记事本打开 `C:\e2b\tools\GUIDE.txt`，即可在客户机内部复制命令。
4. 在开始菜单搜索 **Windows PowerShell**，选择**以管理员身份运行**。执行以下命令，先核对 SHA-256 与第 2.3 节的结果一致，然后运行安装脚本。

```powershell
Set-Location C:\e2b\tools
Get-FileHash .\envd.exe -Algorithm SHA256
powershell.exe -NoProfile -ExecutionPolicy Bypass -File .\install-envd.ps1
Get-ScheduledTask -TaskName envd-interactive | Select-Object TaskName, State
```

安装脚本将二进制写入 `C:\e2b\envd\envd.exe`，验证版本，为 TCP 49983 添加入站规则，并启动 `envd-interactive` 计划任务（`Priority=3`）。触发条件为**指定用户登录时**，运行身份为当前桌面用户，权限为**最高权限**。计划任务使用当前登录用户的交互令牌，注册时无需密码。请用桌面上的同一账户提权启动 PowerShell；脚本会核对会话和账户，并等待该会话中的 `envd.exe` 实际监听 TCP 49983 后才报告成功。

**envd 环境变量**：本指南使用客户机地址 `169.254.0.21` 和固定的程序路径。可直接安装或卸载，无需向 `PATH` 添加目录，也无需设置机器级环境变量。

| 可选变量 | Windows 默认行为 |
|---|---|
| `E2B_RUN_DIR` | 使用登录用户的 `%LOCALAPPDATA%\e2b\run`；若没有 `LOCALAPPDATA`，使用临时目录下的 `e2b\run`。 |
| `E2B_FORWARD_BIND_IP` | 端口转发器绑定 `169.254.0.21`。envd 自身监听端口由任务参数 `-port 49983` 指定。 |

如果旧镜像已经设置了这些变量，其值优先于默认值。可在目标用户的 PowerShell 中用 `Get-Item Env:E2B_RUN_DIR,Env:E2B_FORWARD_BIND_IP -ErrorAction SilentlyContinue` 查看当前会话的覆盖值。安装和卸载脚本均保留这些自定义设置。若修改了持久化的用户环境变量，请重新登录并验证新启动的任务。

### 3.2 配置自动登录、关机与启动恢复策略

Windows 冷启动后，需要先登录桌面用户，才能触发 envd 登录任务。使用第 3.1 节的同一本地管理员账户，在其管理员 PowerShell 中执行镜像配置脚本。`-EnableAutoLogon` 自动识别当前本地账户，提示手动输入该账户的 Windows 登录密码（PIN 不能用来配置 Winlogon）。请通过第 3.4 节的冷启动验证密码是否正确。Winlogon 会将密码以可读取的注册表值保存在镜像中，请使用只用于该模板的凭据，并限制 raw 镜像和 Harbor 项目的访问权限。若已通过 Sysinternals Autologon 配好同一账户，可省略该参数。[Windows 自动登录凭据说明](https://learn.microsoft.com/en-us/troubleshoot/windows-server/user-profiles-and-logon/turn-on-automatic-logon)

```powershell
Set-Location C:\e2b\tools
powershell.exe -NoProfile -ExecutionPolicy Bypass -File .\Setup-E2B-Win11.ps1 -EnableAutoLogon
```

在 Windows 客户机按 **Win+R**，输入 `ms-settings:powersleep` 并回车。在**系统 → 电源和电池（或“电源”）→ 节能模式**中，关闭**始终使用节能模式**。如果页面还显示按电池电量自动开启的选项，将其设为**从不**。按 **Win+A** 打开快速设置，若“节能模式”仍处于开启状态，点击将其关闭。

| 镜像内配置 | 生效条件和检查方法 |
|---|---|
| 自动登录 | 冷启动时，Winlogon 使用当前计算机名和本地用户名登录；无需通过 VNC 输入密码。登录后 envd 在同一桌面会话启动。 |
| Windows PowerShell 执行策略 | 脚本将 `LocalMachine` 执行策略持久设为 `Bypass`。在新开的 Windows PowerShell 中运行 `Get-ExecutionPolicy -List`，核对 `LocalMachine` 一行。 |
| 屏保、锁屏和动态锁 | 脚本将当前桌面用户的 `ScreenSaveActive` 设为 `0`，清空 `SCRNSAVE.EXE`，并设置锁屏及计算机空闲超时策略。动态锁按计算机配置，在 `HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\Authentication\LogonUI` 下写入 DWORD 值 `DevicePresenceEnabled=0`。冷启动后，在**设置 → 账户 → 登录选项 → 动态锁**核对实际状态。 |
| 虚拟硬件时钟 | StratoVirt 提供 UTC 硬件时钟。脚本将 `RealTimeIsUniversal` 设为 DWORD `1`。冷启动后，在客户机运行 `(Get-Date).ToUniversalTime().ToString("o")`，与宿主机 `date -u` 比较。时钟偏差可能使新签发的 CA 或站点证书显示尚未生效。 |
| 电源和快速启动 | 接通电源时关闭自动息屏和睡眠，执行 `powercfg /h off` 关闭休眠，并将 `HiberbootEnabled` 设为 `0` 关闭快速启动。 |
| 启动失败后的处理 | 默认 Windows 启动项设置 `bootstatuspolicy IgnoreAllFailures` 和 `recoveryenabled No`，并移除已有的 `recoverysequence`。启动失败后，启动管理器会尝试正常启动，跳过基于失败状态触发的自动 WinRE 恢复。 |
| Windows Update | 关闭自动更新（`NoAutoUpdate=1`），请定期为基础镜像安装补丁。 |
| Defender | 保留实时保护，不补跑错过的快速和完整扫描。计划扫描使用低优先级，平均 CPU 使用目标为 15%。 |
| 磁盘维护 | 禁用 `StartComponentCleanup` 和 `ScheduledDefrag`。 |
| Windows SmartScreen | 脚本通过计算机策略为所有用户关闭 Windows 的“检查应用和文件”。冷启动后在 **Windows 安全中心 → 应用和浏览器控制 → 基于声誉的保护设置**核对该项。[SmartScreen 策略说明](https://learn.microsoft.com/en-us/windows/security/operating-system-security/virus-and-threat-protection/microsoft-defender-smartscreen/available-settings) |
| UAC 提示 | 脚本将 `ConsentPromptBehaviorAdmin` 和 `EnableLUA` 都设为 `0`。冷启动后，客户机关闭管理员批准模式，本地管理员运行提权程序时无需确认。 |
| Windows 防火墙 | 脚本关闭客户机的域、专用和公用三个防火墙配置文件。第 3.4 节冷启动后，检查三个配置文件的 `Enabled` 均为 `False`。 |

在客户机的管理员 PowerShell 中执行以下只读检查。预期休眠不可用、`HiberbootEnabled` 为 `0x0`，且默认启动项显示 `IgnoreAllFailures`、`recoveryenabled No`，没有 `recoverysequence` 条目。这些设置控制下次引导时的恢复行为；蓝屏后的自动重启由 Windows 崩溃转储配置单独控制。[Microsoft 启动状态策略说明](https://learn.microsoft.com/en-us/windows-hardware/drivers/devtest/bcdedit--set)

```powershell
powercfg.exe /a
reg.exe query 'HKLM\SYSTEM\CurrentControlSet\Control\Session Manager\Power' /v HiberbootEnabled
bcdedit.exe /enum '{default}'
```

### 3.3 预装桌面自动化工具（按用途选择）

**Python、键鼠和截图**。需要桌面自动化时，在客户机管理员 PowerShell 中安装 Python 和 Git，再重新打开终端。下面以全机安装的 ARM64 Python 3.13 为例。

```powershell
winget install --id Python.Python.3.13 -e --scope machine
winget install --id Git.Git -e --source winget
```

```powershell
py -3.13 -m pip install numpy pyautogui pillow requests
py -3.13 -c "import pyautogui; print(pyautogui.size())"
```

预期输出当前桌面的宽度和高度。需要图像匹配时，再执行 `py -3.13 -m pip install opencv-python-headless`；若需离线安装，选取与 Python 版本和 Windows ARM64 架构匹配的 wheel。

**Edge 和企业证书**。需用脚本操作 Edge 时，在同一账户下执行下面的命令。`-ConfigureEdge` 设置首次启动、登录与同步、密码保存、自动填充、通知、推荐内容等策略。关闭并重新打开 Edge，访问 `edge://policy` 查看实际生效的策略。若使用企业 HTTPS 代理或内部站点，先核实证书指纹，再将工具盘带入的企业根证书导入计算机证书库。

```powershell
powershell.exe -NoProfile -ExecutionPolicy Bypass -File C:\e2b\tools\Setup-E2B-Win11.ps1 -ConfigureEdge
# 使用企业根证书的环境
certutil.exe -addstore -f Root C:\e2b\tools\company-root.cer
```

**noVNC 开机自启**。需要浏览器访问桌面时，先在客户机执行 `Test-NetConnection 169.254.0.22 -Port 5902`，确认 `TcpTestSucceeded` 为 `True`。在管理员 PowerShell 中使用全机安装的 ARM64 Python 3.13 安装 websockify。若 Python 装在其他目录，将 `$python` 改为该全局解释器的实际路径。

```powershell
git clone https://github.com/novnc/noVNC.git C:\noVNC
$python = 'C:\Program Files\Python313-arm64\python.exe'
& $python -s -m pip install websockify
& $python -s -c "import websockify; print(websockify.__file__)"
```

确认输出的模块路径位于全局 Python 安装目录下，再在同一窗口注册任务。任务在开机时以 `SYSTEM` 账户和最高权限启动，使用同一个 Python 解释器运行 websockify，在客户机监听 TCP 6080，并转发到 StratoVirt 的 VNC 端口 5902。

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

### 3.4 冷启动并验证镜像

在 Windows 中执行 `shutdown.exe /s /t 0`。等待 StratoVirt 退出后，在 Linux 宿主机执行以下命令，从系统盘启动 Windows 并接入 TAP 网卡。冷启动使用与 E2B Windows 沙箱一致的只读固件和 VirtIO GPU 配置（PCI 地址 `0x7`，分辨率 1280×720）。请先按第 2.4 节安装显卡驱动。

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

通过 VNC 确认 Windows 已自动进入桌面，在客户机管理员 PowerShell 中检查：

```powershell
Get-ScheduledTask -TaskName envd-interactive | Select-Object TaskName, State
Get-Process envd,explorer -IncludeUserName | Select-Object ProcessName, Id, SessionId, UserName
Get-NetTCPConnection -LocalPort 49983 -State Listen | Select-Object LocalAddress, OwningProcess
Get-NetFirewallProfile -PolicyStore ActiveStore | Select-Object Name, Enabled
```

预期任务为 `Running`，envd 与桌面 `explorer` 进程属于同一用户和会话，端口 `49983` 的监听 PID 为 envd。再从**Linux 宿主机**执行 `curl -fsS -o /dev/null -w '%{http_code}\n' http://169.254.0.21:49983/health`，预期返回 `200`。

**从个人电脑验证 noVNC（已安装 noVNC 时）**

1. 在 Windows 客户机的 PowerShell 中确认 `Get-ScheduledTask noVNC` 的状态为 `Running`，且 `Get-NetTCPConnection -LocalPort 6080 -State Listen` 能列出监听端口。
2. 在**个人电脑**的终端执行以下命令，将 `user@linux-host` 替换为 Linux 宿主机的 SSH 用户名和可达地址。保持终端打开。隧道将个人电脑的 `127.0.0.1:6080` 经宿主机转发到 Windows 客户机的 `169.254.0.21:6080`。

   ```bash
   ssh -N -o ExitOnForwardFailure=yes -L 127.0.0.1:6080:169.254.0.21:6080 user@linux-host
   ```

3. 在**个人电脑**的浏览器打开 `http://127.0.0.1:6080/vnc.html`，点击**连接**。看到自动登录后的 Windows 桌面，并能用鼠标打开开始菜单，即可确认从浏览器到桌面的链路正常。验证完毕，在 SSH 终端按 **Ctrl+C** 关闭隧道。

### 3.5 卸载或更换 envd

需要更换二进制时，先从安装了 envd 的 Windows 系统正常关机，按第 2.3 节生成带新二进制的工具盘，再按第 2.4 节挂载。按第 3.1 节将新版盘内文件复制到 `C:\e2b\tools` 后，在管理员 PowerShell 执行：

```powershell
Set-Location C:\e2b\tools
powershell.exe -NoProfile -ExecutionPolicy Bypass -File .\uninstall-envd.ps1
Test-Path 'C:\e2b\envd\envd.exe'
Get-ScheduledTask -TaskPath '\' -TaskName envd-interactive -ErrorAction SilentlyContinue
Get-NetFirewallRule -Name E2B-Envd -ErrorAction SilentlyContinue
```

预期 `Test-Path` 返回 `False`，后两条查询无输出。卸载只清理 envd 的任务、进程、入站规则和已安装的二进制。若要封装可用的 E2B 模板，从 `C:\e2b\tools` 运行安装脚本，再按第 3.4 节仅从系统盘启动并验收。

## 4. 上传 raw 镜像并构建模板

### 4.1 封装并上传系统盘

在 **Windows 客户机**执行 `shutdown.exe /s /t 0`，等 StratoVirt 完全退出后，在**Linux 宿主机**转换磁盘。使用新的输出文件名，以便保留已有镜像。

```bash
cd ~/win11-vm
~/stratovirt/target/release/stratovirt-img convert -f qcow2 -O raw win11.qcow2 win11-25h2.raw
```

在可访问 Harbor 的终端进入 raw 文件所在目录。填写实际仓库、项目、标签和有推送权限的账户。以下示例使用已受信任的 HTTPS 仓库。

```bash
export REGISTRY='<HARBOR_IP>:30443'
export PROJECT='e2b-orchestration'
export WINDOWS_OS_URL="$REGISTRY/$PROJECT/windows-os:25h2-arm64-v1"
read -rp 'Harbor 用户名: ' HARBOR_USER
read -rsp 'Harbor 密码: ' HARBOR_PASS && echo
export HARBOR_USER HARBOR_PASS
printf '%s' "$HARBOR_PASS" | oras login "$REGISTRY" -u "$HARBOR_USER" --password-stdin
oras push "$WINDOWS_OS_URL" 'win11-25h2.raw:application/vnd.e2b.raw.image'
```
### 4.2 用 Python SDK 构建模板

在 **SDK 客户端的 KASandbox 仓库根目录**安装当前仓库的 SDK，设置集群 IP。沿用第 4.1 节的 `WINDOWS_OS_URL`；私有 Harbor 还需要具有拉取权限的 `HARBOR_USER` 和 `HARBOR_PASS`。

```bash
python3 -m venv .venv
source .venv/bin/activate
python -m pip install -e ./py-sdk
python -c 'from e2b import Template; assert callable(getattr(Template(), "from_image_raw", None)), "SDK 缺少 from_image_raw"'
export E2B_CLUSTER_IP='<集群 IP>'
export E2B_CONFIG_PATH='/root/.e2b/config.json'
```

将下面的脚本保存为 `test_windows_sdk.py`。脚本按顺序加载 E2B 配置、从 raw 镜像构建模板，再创建沙箱执行验证。配置文件中的 `teamApiKey` 用于访问 API；若终端已设置 `E2B_API_KEY`，脚本可直接使用。API 地址默认是 `http://<集群 IP>:3000`，域名默认是 `e2b.app`；自定义部署可用 `E2B_API_URL`、`E2B_DOMAIN` 覆盖。SDK 客户端通常通过指向本集群 client-proxy 的沙箱域名访问 envd。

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
            raise SystemExit(f"找不到 E2B 配置文件：{path}")
        config = json.loads(path.read_text(encoding="utf-8"))
        if not config.get("teamApiKey"):
            raise SystemExit(f"{path} 缺少 teamApiKey")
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
    print("Windows 模板 ID:", build.template_id)
    return build.template_id


def create_windows_sandbox(template_id):
    sbx = Sandbox.create(template_id, timeout=300)
    try:
        print("沙箱 ID:", sbx.sandbox_id)
        print("当前用户:", sbx.commands.run("whoami").stdout.strip())
        print("主机名:", sbx.commands.run("hostname").stdout.strip())
    finally:
        sbx.kill()


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--template", help="使用已有模板 ID，跳过构建")
    args = parser.parse_args()

    load_and_set_env()
    template_id = args.template or build_windows_template()
    create_windows_sandbox(template_id)
```

首次构建并验证，执行

```bash
python test_windows_sdk.py
```

## 5. 用已有模板创建并验证 Windows 沙箱

在 SDK 客户端沿用第 4.2 节的虚拟环境、脚本和 E2B 连接配置。将已有模板 ID 传给 `--template`，即可直接创建沙箱：

```bash
python test_windows_sdk.py --template '<Windows 模板 ID>'
```

脚本输出沙箱 ID，然后依次执行 `whoami` 和 `hostname`，打印当前用户和主机名。脚本在 `finally` 中释放实例，命令报错时也会执行清理。

### 5.1 （可选）为 Windows 沙箱启用透明代理并自动注入 CA

需要让 Windows 应用按节点策略通过代理访问 HTTPS 时才执行本节。沿用已有 Windows 模板即可。代理程序和 CA 私钥在 **Linux 运行节点**上；创建沙箱时，orchestrator 通过 envd 把 CA 公钥证书导入 **Windows 沙箱**。

以下以 **systemd 部署、E2B 原生网络、一个专用 ARM64 测试节点**为例。准备一个自有 HTTPS 测试站点，示例名为 `probe.lab.example`。让沙箱能解析并访问它，确保其地址经过代理转发、站点证书受代理信任，并让 `GET /e2b-proxy-check` 返回 HTTP 200。在下面的插件、节点配置和验收请求中使用同一个实际域名。

#### 第一步　在 Linux 节点安装 mitmdump

仓库预置脚本的默认版本是 **mitmproxy 11.1.3**。`mitmdump` 包含在 Linux 压缩包中。以下命令在 ARM64 节点上执行。[Linux ARM64 官方下载](https://downloads.mitmproxy.org/11.1.3/mitmproxy-11.1.3-linux-aarch64.tar.gz).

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

#### 第二步　在同一节点放置测试插件 addon.py

`mitmdump` 负责代理连接，`addon.py` 定义代理如何处理请求。下面的最小插件给指定测试响应添加沙箱 ID，并把同一个 ID 写入代理日志，方便两端核对。在节点上将代码保存为 `addon.py`。已有业务策略的部署继续使用其配套插件；本示例用于专用测试节点。[mitmproxy 官方插件示例](https://docs.mitmproxy.org/stable/addons/examples/)

```python
import logging
import os

from mitmproxy import http


def response(flow: http.HTTPFlow) -> None:
    if (flow.request.method, flow.request.pretty_host, flow.request.path) != (
        "GET", "probe.lab.example", "/e2b-proxy-check"
    ):
        return
    sandbox_id = os.environ["SANDBOX_ID"]  # 由 orchestrator 启动代理时传入
    flow.response.headers["X-E2B-Proxy-Check"] = sandbox_id
    logging.info("e2b-proxy-check sandbox=%s status=%s", sandbox_id, flow.response.status_code)
```

```bash
sudo install -Dm644 addon.py /opt/opensandbox-egress/windows-check/addon.py
```

#### 第三步　在同一节点启用代理并生成默认 CA

在运行节点的 `/opt/e2b-infra/.env` 中设置以下变量。示例使用独立的 CA 和日志目录，并将 HTTPS 检查范围限定到测试站点的 443 端口。`--allow-hosts` 的值是正则表达式，替换域名时保留对字面点号的匹配。

```bash
SANDBOX_EGRESS_PROXY_MODE=per-sandbox
SANDBOX_PROXY_BINARY=/opt/mitmproxy/mitmdump
SANDBOX_PROXY_ADDON=/opt/opensandbox-egress/windows-check/addon.py
SANDBOX_PROXY_CA_AUTO=true
SANDBOX_PROXY_CONFDIR=/var/lib/e2b/windows-check-ca
SANDBOX_PROXY_LOG_DIR=/var/log/e2b/windows-check-proxy
SANDBOX_PROXY_EXTRA_ARGS='--allow-hosts ^probe[.]lab[.]example:443$'
```

如果测试站点使用私有 CA，请把签发**站点证书**的 CA 公钥证书放到节点上，并在同一个 `SANDBOX_PROXY_EXTRA_ARGS` 值末尾追加 `--set ssl_verify_upstream_trusted_ca=/实际路径/origin-ca.pem`。这个选项指定代理访问上游时使用的信任包，会替换代理默认的上游信任包。

**生成默认 CA 的操作就是让 orchestrator 带着 `SANDBOX_PROXY_CA_AUTO=true` 启动。** 首次使用空目录时，它会生成名为 `e2b-egress-auto-ca` 的 CA；再次启动时会复用目录中有效的 CA。以下命令假定 systemd 服务以 root 运行；其他服务账户需要对这两个目录有写权限。安排在测试节点可以重启服务时执行。

```bash
sudo install -d -m 700 /var/lib/e2b/windows-check-ca /var/log/e2b/windows-check-proxy
sudo systemctl restart e2b-orchestrator.service
systemctl is-active e2b-orchestrator.service
sudo openssl x509 -in /var/lib/e2b/windows-check-ca/current/mitmproxy-ca-cert.pem \
  -noout -subject -dates -fingerprint -sha256
```

预期服务状态为 `active`。记下最后一行等号右侧的 SHA-256 指纹，留给 SDK 客户端做比对。Windows 接收的是 `mitmproxy-ca-cert.pem` 中的公钥证书；同目录下的 `mitmproxy-ca.pem` 含有签发私钥，留在节点上。如果没有生成 `current/mitmproxy-ca-cert.pem`，先用 `sudo journalctl -u e2b-orchestrator.service -n 50 --no-pager` 检查插件路径、CA 目录权限和启动错误。

#### 第四步　在 SDK 客户端创建实例并验收

沿用第 4.2 节的 SDK 环境。在 `test_windows_sdk.py` 旁新建验收脚本，先设置 `WINDOWS_TEMPLATE_ID` 和 `EXPECTED_CA_SHA256`（上一步的指纹，可保留冒号）。使用多节点集群时，确保实例调度到已配置的节点，并采用该节点的指纹。

下面的 `metadata` 为本实例选择独立代理、指定非空策略身份并启用 HTTPS 代理处理。Windows 内的 PowerShell 先检查根证书库，再直接访问测试站点；两项必须都通过。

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
    print("沙箱 ID", sbx.sandbox_id, flush=True)
    result = sbx.commands.run(r"""
$ErrorActionPreference = 'Stop'
$file = 'C:\ProgramData\E2B\certs\egress-ca.cer'
$cert = [Security.Cryptography.X509Certificates.X509Certificate2]::new($file)
$trusted = Get-Item -LiteralPath ("Cert:\LocalMachine\Root\" + $cert.Thumbprint)
$hash = [Security.Cryptography.SHA256]::Create()
try {
    $actual = [BitConverter]::ToString($hash.ComputeHash($trusted.RawData)).Replace('-', '')
} finally { $hash.Dispose() }
if ($actual -ne $env:EXPECTED_CA_SHA256) { throw "CA 指纹不匹配 $actual" }
$r = Invoke-WebRequest -UseBasicParsing -Uri 'https://probe.lab.example/e2b-proxy-check' -TimeoutSec 20
if ($r.StatusCode -ne 200 -or $r.Headers['X-E2B-Proxy-Check'] -ne $env:EXPECTED_ID) {
    throw '未收到本沙箱测试代理的响应标记'
}
"CA SHA256=$actual HTTP=$($r.StatusCode) sandbox=$env:EXPECTED_ID"
""", envs={"EXPECTED_CA_SHA256": expected, "EXPECTED_ID": sbx.sandbox_id})
    print(result.stdout.strip())
finally:
    sbx.kill()
```

在运行节点上，用脚本打印的沙箱 ID 核对插件日志：

```bash
sid='<刚才打印的沙箱 ID>'
sudo grep -F "e2b-proxy-check sandbox=$sid status=200" "/var/log/e2b/windows-check-proxy/$sid.log"
```

Windows 根证书指纹匹配说明 CA 已注入；响应头和节点日志中出现同一个沙箱 ID，说明这次 HTTPS 请求经过该实例的代理。

### 常见问题

| 现象 | 检查方法 |
|---|---|
| Windows 安装程序找不到系统盘 | 确认安装模式挂载了驱动 ISO，已加载与 Windows 11 ARM64 匹配的 `viostor` 驱动，系统盘设备为 `virtio-blk-pci`。 |
| 构建时提示找不到固件或 StratoVirt | 在报错节点按第 1.2 节检查固件与 RPM 二进制的路径及权限，并用 `journalctl -u e2b-orchestrator.service` 查看启动错误。Windows 固件文件名为 `QEMU_EFI-pflash.raw`。 |
| 构建等待 envd 超时 | 按第 3.4 节仅从系统盘冷启动，先确认能自动登录，再核对任务状态、进程会话、`49983` 和宿主机访问 `/health` 的结果。如果均正常，比较实测冷启动耗时与构建节点 `/opt/e2b-infra/.env` 中的 `ENVD_TIMEOUT`。 |
| 已监听端口，但宿主机无法访问 | 在客户机执行 `ipconfig /all`，检查 NetKVM 驱动、实际网卡上的静态地址和网关，再核对 Linux 宿主机的 TAP 地址。如果客户机防火墙已重新启用，还需检查允许 `envd.exe` 通过 TCP 49983 的入站规则。 |
| 模板报 envd 版本读取失败 | 手动执行 `& 'C:\e2b\envd\envd.exe' --version`。确认路径完全匹配、文件为 Windows ARM64 可执行程序，并打印非空版本号。 |
| 已创建沙箱，但 SDK 命令连接失败 | 检查 SDK 客户端到沙箱域名的 DNS 和 client-proxy 路由。本地开发部署另核对 `E2B_SANDBOX_URL` 是否指向实际代理入口。 |
