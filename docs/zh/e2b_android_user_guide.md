# E2B 对接 StratoVirt 支持 Android 沙箱用户指南

本文说明如何在已部署 KASandbox（`e2b-orchestrator` systemd 模式）的 **openEuler 24.03 LTS SP3（aarch64）** 环境上，部署 **Android 14 / 15 / 16（StratoVirt + Cuttlefish）** 沙箱环境并构建验证模板。

> 本文全部依赖均来自公开仓库（`openeuler/KASandbox`、`boostkit/Kbox-patches`、openEuler 官方软件源与 GitHub Releases），全程沿用 KASandbox 代码默认目录（`/cvd-host-packages`、`/firmware`、`/stratovirt-versions`），**无需修改 `/opt/e2b-infra/.env`**。

## 目录

- [1. 配套版本与前置确认](#1-配套版本与前置确认)
- [2. 快速开始（推荐：自动化脚本）](#2-快速开始推荐自动化脚本)
- [3. 手动步骤：安装依赖与基础环境](#3-手动步骤安装依赖与基础环境)
- [4. 手动步骤：编译、放置并解压安卓镜像](#4-手动步骤编译放置并解压安卓镜像)
- [5. 手动步骤：创建临时 TAP 网络接口](#5-手动步骤创建临时-tap-网络接口)
- [6. 手动步骤：使用 QEMU 与 StratoVirt 初始化并校验镜像](#6-手动步骤使用-qemu-与-stratovirt-初始化并校验镜像)
- [7. 手动步骤：归档固件、上传 Harbor 与多节点同步](#7-手动步骤归档固件上传-harbor-与多节点同步)
- [8. 手动步骤：构建并验证 Android 模板与沙箱](#8-手动步骤构建并验证-android-模板与沙箱)
- [9. 可选调优参数](#9-可选调优参数)

---

## 1. 配套版本与前置确认

| 组件 | 版本 / 公开来源 |
| --- | --- |
| 宿主机操作系统 | openEuler 24.03 LTS SP3（aarch64，启用 KVM；主节点建议预留 **150 GB+** 空闲磁盘并保持根分区使用率低于 85%，空间不足时可将 `/cvd-host-packages` 挂盘或软链到数据盘） |
| StratoVirt | `stratovirt-2.4.0-15.oe2403sp3.aarch64.rpm`（<https://dl-cdn.openeuler.openatom.cn/openEuler-24.03-LTS-SP3/update/aarch64/Packages/stratovirt-2.4.0-15.oe2403sp3.aarch64.rpm>） |
| slirp4netns | `slirp4netns-1.2.3-1.oe2403sp3.aarch64.rpm`（<https://dl-cdn.openeuler.openatom.cn/openEuler-24.03-LTS-SP3/EPOL/main/aarch64/Packages/slirp4netns-1.2.3-1.oe2403sp3.aarch64.rpm>） |
| Android 补丁与打包工具 | `boostkit/Kbox-patches` `dev_Cuttlefish` 分支（<https://gitcode.com/boostkit/Kbox-patches/tree/dev_Cuttlefish>） |
| ORAS | `v1.3.3`（<https://github.com/oras-project/oras/releases/tag/v1.3.3>） |

**前置确认**：
- 控制面本地 Harbor（`:30443`）已就绪且存在 `e2b-orchestration` 项目；
- 主节点 `/root/.e2b/config.json` 已就绪（含 `teamApiKey`）；
- 若仅需部署单个版本（如仅 Android 14），将下文命令中的版本列表 `14 15 16` 统一替换为 `14` 即可。

---

## 2. 快速开始（推荐：自动化脚本）

> 推荐使用 KASandbox `android` 分支的 [`deploy/android/android-deploy.sh`](https://gitcode.com/openeuler/KASandbox/blob/android/deploy/android/android-deploy.sh) 与 [`deploy/android/create_android_template.py`](https://gitcode.com/openeuler/KASandbox/blob/android/deploy/android/create_android_template.py) 完成全流程部署。**按本节完成部署后，无需再执行下方第 3~8 节手动步骤**。除 2.5 节“可选：多节点部署”外，其余命令均在主节点执行。

### 2.1 安装依赖与 StratoVirt

安装 KASandbox RPM 后，Android 部署脚本默认位于 `/opt/e2b-infra/android/`：

```bash
cd /opt/e2b-infra/android
./android-deploy.sh --download --install
```

> 离线环境或访问 GitHub 下载 ORAS 较慢时，可通过 `--oras-tarball`、`--stratovirt-rpm`、`--slirp4netns-rpm` 指定本地包（`--install` 仍需可用 dnf 源安装基础系统包），完整参数见 `./android-deploy.sh --help`。

### 2.2 准备 Cuttlefish 环境

参考 <https://gitcode.com/boostkit/Kbox-patches/blob/dev_Cuttlefish/packaging/README.md> 制作并安装 `cuttlefish-base` RPM：

```bash
git clone --depth 1 -b dev_Cuttlefish https://gitcode.com/boostkit/Kbox-patches.git /opt/e2b-infra/android/Kbox-patches
cd /opt/e2b-infra/android/Kbox-patches/packaging
./build-rpm.sh
dnf install -y ./.build/rpmbuild/RPMS/noarch/cuttlefish-base-*.noarch.rpm
```

安装完成后重开终端（或执行 `sudo -i`），确认当前会话包含 `kvm`、`cvdnetwork`、`cuttlefish` 组：

```bash
id -Gn
# 预期包含：root kvm cvdnetwork cuttlefish
```

### 2.3 获取并放置安卓镜像

参考 <https://gitcode.com/boostkit/Kbox-patches/blob/dev_Cuttlefish/docs/zh/compile_guide.md>（`dev_Cuttlefish` 分支，`--damon` 选项，按指南内置 `envd-android-arm64`）编译生成 Android 14 / 15 / 16 宿主机包与设备镜像包，创建目录 `mkdir -p /cvd-host-packages/android-{14,15,16}` 后放置到对应目录下：

```text
/cvd-host-packages
├── android-14
│   ├── aosp_cf_arm64_only_phone-img-eng.android-build.zip
│   └── cvd-host_package.tar.gz
├── android-15
│   ├── aosp_cf_arm64_only_phone-img-android-build.zip
│   └── cvd-host_package.tar.gz
└── android-16
    ├── aosp_cf_arm64_only_phone-img-android-build.zip
    └── cvd-host_package.tar.gz
```

### 2.4 一键初始化、校验镜像并归档固件

```bash
cd /opt/e2b-infra/android
./android-deploy.sh --init-images --versions "14 15 16" --status
```

确认输出中三个版本的 `firmware`、`cvd-host-packages`、`os_composite` 均为 `就绪`，且 `活动 StratoVirt 进程: 0`。

### 2.5 可选：多节点部署

单节点部署跳过本步；多节点集群在此处为**每个其他节点**完成以下 3 步（需先确保主节点可 SSH 登录各其他节点，建议配置免密）后，再继续 2.6 与 2.7：

1. **在其他节点安装依赖与 StratoVirt**（追加 `--role worker`）：
   ```bash
   cd /opt/e2b-infra/android
   ./android-deploy.sh --download --install --role worker
   ```
2. **在其他节点安装 `cuttlefish-base` RPM**：将主节点 `/opt/e2b-infra/android/Kbox-patches/packaging/.build/rpmbuild/RPMS/noarch/cuttlefish-base-*.noarch.rpm` 拷贝到其他节点的 `/opt/e2b-infra/android/` 并安装，重开会话确认 `id -Gn` 包含 `root kvm cvdnetwork cuttlefish`：
   ```bash
   cd /opt/e2b-infra/android
   dnf install -y ./cuttlefish-base-*.noarch.rpm
   ```
3. **在主节点同步固件与精简宿主机运行时包到其他节点**。请将下方占位符替换为各节点的实际 IP 地址。
   ```bash
   for host in '<其他节点1_IP>' '<其他节点2_IP>'; do
     for v in 14 15 16; do
       ssh "root@${host}" "mkdir -p /firmware/android-${v} /cvd-host-packages/android-${v}/cuttlefish/assembly"
       rsync -az "/firmware/android-${v}/" "root@${host}:/firmware/android-${v}/"
       rsync -az /cvd-host-packages/android-${v}/{bin,lib64,etc,usr} "root@${host}:/cvd-host-packages/android-${v}/"
       rsync -az "/cvd-host-packages/android-${v}/cuttlefish/assembly/cuttlefish_config.json" \
         "root@${host}:/cvd-host-packages/android-${v}/cuttlefish/assembly/"
     done
   done
   ```
   同步完成后在各其他节点核对状态（确认 `RPM cuttlefish-base` 已安装、`firmware=就绪`、`cvd-host-packages=就绪`、`e2b-orchestrator: active`）：
   ```bash
   cd /opt/e2b-infra/android
   ./android-deploy.sh --status --role worker
   ```

### 2.6 推送 Android OS 镜像到本地 Harbor

```bash
cd /opt/e2b-infra/android
./android-deploy.sh --push-images --versions "14 15 16"
```

> 默认自动从 `/opt/e2b-infra/.env` 读取 Harbor 配置；若 `.env` 未配置 `HARBOR_PASSWORD` 且 Harbor 项目为私有，可通过环境变量 `HARBOR_PASS` 或 `--harbor-user`/`--harbor-pass` 传入，完整参数见 `./android-deploy.sh --help`。

### 2.7 构建并验证 Android 模板与沙箱

```bash
git clone --depth 1 -b android https://gitcode.com/openeuler/KASandbox.git /opt/e2b-infra/android/KASandbox
cd /opt/e2b-infra/android/KASandbox/py-sdk
python3 -m venv .venv
.venv/bin/pip install -e .
.venv/bin/python /opt/e2b-infra/android/create_android_template.py --versions 14 15 16
```

> 默认自动从 `/opt/e2b-infra/.env` 读取控制面 IP 与 Harbor 凭证、从 `/root/.e2b/config.json` 读取 `teamApiKey`；常用参数包括 `--action build|verify`、`--template-prefix <前缀>`、`--skip-cache`，完整参数见 `.venv/bin/python /opt/e2b-infra/android/create_android_template.py --help`。受限网络安装 `py-sdk` 时可为 `pip install` 追加 `-i <PyPI镜像源>`。
>
> **无 `edge` 环境提示（`ENABLE_EDGE=false`）**：脚本会自动检测 `.env` 中的 `ENABLE_EDGE=false`（也可显式传 `--no-edge` / `--orchestrator-nodes`），绕过 `*.e2b.app` 域名并探测计算节点 `orchestrator` `:5007` 代理完成校验。**若自行编写 E2B SDK 代码对接无 `edge` 集群**，调用 `sbx.commands.run()` 前需显式设置 `E2B_SANDBOX_URL`（Pod / `flux-sandbox` 模式设为 `http://<Pod_IP>:49983`；裸沙箱直连节点代理设为 `http://<节点IP>:5007`，依赖 `ENVIRONMENT=local`），并在配了企业代理时确保目标 IP 已加入 `no_proxy`。

### 2.8 状态巡检与卸载

```bash
cd /opt/e2b-infra/android

# 查看节点状态（其他节点追加 --role worker；单版本部署可追加 --versions "14"）
./android-deploy.sh --status

# 卸载 Android 使能（请先销毁所有活动沙箱；加 --purge-data 同时清理 Android 产物与缓存目录，不动 cuttlefish-base 与 .env）
# 若同节点同时运行 Linux/Windows StratoVirt 沙箱，务必追加 --keep-rpms 以保留 stratovirt
# 多节点环境需在各节点分别执行（其他节点追加 --role worker）
./android-deploy.sh --uninstall --purge-data --status
```

---

## 3. 手动步骤：安装依赖与基础环境

> 以下第 3~8 节为不使用 `android-deploy.sh` 时的完整手动部署参考（适用于排障或细粒度定制）。

### 3.1 安装基础工具、QEMU、`slirp4netns` 与 ORAS

```bash
mkdir -p /tmp/android-deps && cd /tmp/android-deps

# 基础工具与 QEMU（主节点用于 launch_cvd 组装磁盘、构建 RPM 与安装 Python SDK；所有节点均需安装 rsync）
dnf install -y qemu unzip tar iproute iptables git rpm-build rsync python3-pip
[ -e /usr/bin/qemu-system-aarch64 ] || ln -sf /usr/bin/qemu-kvm /usr/bin/qemu-system-aarch64

# slirp4netns（所有节点均需安装，为 cuttlefish-base RPM 依赖）
curl -fLO https://dl-cdn.openeuler.openatom.cn/openEuler-24.03-LTS-SP3/EPOL/main/aarch64/Packages/slirp4netns-1.2.3-1.oe2403sp3.aarch64.rpm
dnf install -y ./slirp4netns-1.2.3-1.oe2403sp3.aarch64.rpm

# ORAS（主节点用于推送镜像到 Harbor）
curl -fLO https://github.com/oras-project/oras/releases/download/v1.3.3/oras_1.3.3_linux_arm64.tar.gz
tar -xzf oras_1.3.3_linux_arm64.tar.gz oras
install -m 755 oras /usr/local/bin/oras
```

### 3.2 准备 Cuttlefish 环境

参考 <https://gitcode.com/boostkit/Kbox-patches/blob/dev_Cuttlefish/packaging/README.md> 制作并安装 `cuttlefish-base` RPM（多节点部署时可将打好的 RPM 拷贝到其他节点直接 `dnf install`）：

```bash
git clone --depth 1 -b dev_Cuttlefish https://gitcode.com/boostkit/Kbox-patches.git /opt/e2b-infra/android/Kbox-patches
cd /opt/e2b-infra/android/Kbox-patches/packaging
./build-rpm.sh
dnf install -y ./.build/rpmbuild/RPMS/noarch/cuttlefish-base-*.noarch.rpm
```

安装完成后重开终端（或执行 `sudo -i`），确认当前会话包含 `kvm`、`cvdnetwork`、`cuttlefish` 组：

```bash
id -Gn
# 预期包含：root kvm cvdnetwork cuttlefish
```

### 3.3 安装 StratoVirt（每个节点均需执行）

```bash
mkdir -p /tmp/android-deps && cd /tmp/android-deps
curl -fLO https://dl-cdn.openeuler.openatom.cn/openEuler-24.03-LTS-SP3/update/aarch64/Packages/stratovirt-2.4.0-15.oe2403sp3.aarch64.rpm
dnf install -y ./stratovirt-2.4.0-15.oe2403sp3.aarch64.rpm

# orchestrator 默认按 /stratovirt-versions/v1.13.1/stratovirt 查找二进制，目录名须为 v1.13.1
mkdir -p /stratovirt-versions/v1.13.1
cp -f /usr/bin/stratovirt /stratovirt-versions/v1.13.1/stratovirt
chmod 755 /stratovirt-versions/v1.13.1/stratovirt
ldd /stratovirt-versions/v1.13.1/stratovirt
```

---

## 4. 手动步骤：编译、放置并解压安卓镜像

按照公开编译指南 <https://gitcode.com/boostkit/Kbox-patches/blob/dev_Cuttlefish/docs/zh/compile_guide.md>，在 x86_64 编译机上：

1. 从 `openeuler/KASandbox`（`android` 分支）交叉编译 guest daemon `envd-android-arm64` 并放入 `Kbox-patches/patchForCuttlefish/envd-android-arm64`；
2. 分别执行 `./build_cf.sh <AOSP_ROOT> a14 --damon`、`a15 --damon`、`a16 --damon`（产物 `cvd-host_package.tar.gz` 已内置 `etc/bootloader_aarch64/bootloader.stratovirt`）；
3. 创建 `mkdir -p /cvd-host-packages/android-{14,15,16}` 并将产物放入对应目录（目录结构同第 2.3 节）。

先解压压缩包，再拷贝对应版本的 [`deploy/android/scripts/android{14,15,16}/`](https://gitcode.com/openeuler/KASandbox/tree/android/deploy/android/scripts/) 启动脚本（避免解压覆盖脚本；14 与 15/16 的脚本**切勿混用**）：

```bash
for v in 14 15 16; do
  pushd "/cvd-host-packages/android-${v}"
  unzip -oq aosp_cf_arm64_only_phone-img-*.zip
  tar -xf cvd-host_package.tar.gz
  if [ ! -f etc/bootloader_aarch64/bootloader.stratovirt ]; then
    echo "android-${v} 缺少 bootloader.stratovirt" >&2
    popd >/dev/null
    break
  fi
  popd
  cp -f "/opt/e2b-infra/android/scripts/android${v}/run_qemu.sh" "/cvd-host-packages/android-${v}/"
  cp -f "/opt/e2b-infra/android/scripts/android${v}/run_stratovirt2.sh" "/cvd-host-packages/android-${v}/"
  chmod 755 "/cvd-host-packages/android-${v}/run_qemu.sh" "/cvd-host-packages/android-${v}/run_stratovirt2.sh"
done
```

---

## 5. 手动步骤：创建临时 TAP 网络接口

手动拉起 StratoVirt/Android 需要 1 个移动网络 TAP 接口与 2 个附加 TAP 接口：

```bash
N="${INSTANCE:-01}"
getent group cvdnetwork >/dev/null || groupadd cvdnetwork
ip tuntap add dev "cvd-mtap-${N}" mode tap group cvdnetwork vnet_hdr
ip link set "cvd-mtap-${N}" up
ip addr add 192.168.97.1/30 broadcast + dev "cvd-mtap-${N}"
iptables -w 10 -t nat -C POSTROUTING -s 192.168.97.0/30 -j MASQUERADE 2>/dev/null || \
  iptables -w 10 -t nat -A POSTROUTING -s 192.168.97.0/30 -j MASQUERADE
ip tuntap add dev "cvd-etap-${N}" mode tap group cvdnetwork vnet_hdr
ip link set "cvd-etap-${N}" up
ip tuntap add dev "cvd-wtap-${N}" mode tap group cvdnetwork vnet_hdr
ip link set "cvd-wtap-${N}" up
```

三个版本全部验证完成后，执行以下命令清理临时 TAP 与 NAT 规则：

```bash
N="${INSTANCE:-01}"
iptables -w 10 -t nat -D POSTROUTING -s 192.168.97.0/30 -j MASQUERADE 2>/dev/null || true
ip addr del 192.168.97.1/30 dev "cvd-mtap-${N}" 2>/dev/null || true
for dev in "cvd-mtap-${N}" "cvd-etap-${N}" "cvd-wtap-${N}"; do
  ip link set "$dev" down 2>/dev/null || true
  ip tuntap del dev "$dev" mode tap 2>/dev/null || true
done
```

---

## 6. 手动步骤：使用 QEMU 与 StratoVirt 初始化并校验镜像

> 执行本节前请确认本节点无运行中的 Android 沙箱；若该节点此前运行过 Android 沙箱导致 `e2b-orchestrator` 持续占用 vsock 端口（`6800`/`9600`/`7000`/`7100`），请先执行 `systemctl restart e2b-orchestrator` 释放端口后再开始。

每个版本均需生成 `cuttlefish/instances/cvd-1/os_composite.img`、`cuttlefish/instances/cvd-1/persistent_composite.img`、`cuttlefish/instances/cvd-1/sdcard.img` 与 `cuttlefish/assembly/cuttlefish_config.json`，再用 StratoVirt + ADB 实机校验（以下以 Android 14 为例，15/16 按同流程依次执行）：

1. **终端 1：运行 `run_qemu.sh` 组装磁盘与宿主机模拟服务**：
   ```bash
   cd /cvd-host-packages/android-14
   echo n | LD_LIBRARY_PATH= bash run_qemu.sh
   ```
   > Android 16 下 `launch_cvd` 拉起的 QEMU 进程可能启动即退（`Subprocess ... exited with exit code 1`），属正常现象，只要磁盘文件和宿主机模拟服务已就绪即可继续。

2. **终端 2：确认产物与模拟服务就绪后，停 QEMU 并启动 StratoVirt**：
   ```bash
   cd /cvd-host-packages/android-14
   ls -lh cuttlefish/instances/cvd-1/{os_composite.img,persistent_composite.img,sdcard.img} cuttlefish/assembly/cuttlefish_config.json
   pgrep -fa "simulator|vsock_proxy|secure_env"

   pkill -9 -f "[q]emu-system-aarch64.*/cvd-host-packages/android-14" || true
   sleep 2
   rm -f /tmp/stratovirt.sock
   LD_LIBRARY_PATH= bash run_stratovirt2.sh
   ```
   > **Android 14 vs 15/16 差异**：Android 14 裁剪了 `secure_env`，因此 `hvc3/4/10/11` 为 `null`；**Android 15/16 强依赖 `secure_env`**，`hvc3/4/10/11` 必须保持 `pipe`，若报找不到 `keymaster_fifo_vm` 等 FIFO，应先确认 `secure_env` 已拉起，切勿在 15/16 中改为 `null`。

3. **终端 3：等待 1~2 分钟开机后，通过 ADB 验证**：
   ```bash
   cd /cvd-host-packages/android-14
   LD_LIBRARY_PATH= ./bin/adb connect 127.0.0.1:6520
   LD_LIBRARY_PATH= ./bin/adb devices
   LD_LIBRARY_PATH= ./bin/adb -s 127.0.0.1:6520 shell
   ```
   在 Android Shell 中核对：
   ```bash
   ip -br addr                 # 预期 buried_eth0 为 192.168.97.2，eth1 为 169.254.0.21
   ss -lntp | grep ':49983'    # 预期 envd 监听 49983 端口
   getprop ro.build.version.release
   getprop sys.boot_completed  # 预期输出 1
   exit
   ```
   若设备长期 `offline`，查看 `./cuttlefish/instances/cvd-1/internal/kernel-log-file` 定位内核启动状态。

4. **每个版本收尾清场（切换 14 → 15 → 16 前必须执行，否则端口/TAP/CID 会冲突）**：
   ```bash
   # 先在终端 2 Ctrl+C 停止 StratoVirt，再彻底清理 Cuttlefish 后台服务与 adb server
   cd /cvd-host-packages/android-14
   HOME="$PWD" LD_LIBRARY_PATH= ./bin/stop_cvd || true
   LD_LIBRARY_PATH= ./bin/adb kill-server || true
   rm -f /tmp/stratovirt.sock
   pgrep -fa "stratovirt|simulator|vsock_proxy|secure_env" || echo "已清空"
   # 若上述 pgrep 仍有当前目录残留，执行：pkill -9 -f "/cvd-host-packages/android-14/[b]in/" || true
   ```

三个版本全部完成后，按第 5 节末尾命令清理临时 TAP 接口。

---

## 7. 手动步骤：归档固件、上传 Harbor 与多节点同步

> 7.2 与 7.3 节互不依赖，顺序可互换。

### 7.1 归档固件目录

将解压出的 `bootloader.stratovirt` 与 `launch_cvd` 生成的 `persistent_composite.img` 归档到 `/firmware/android-<v>/`：

```bash
for v in 14 15 16; do
  mkdir -p "/firmware/android-${v}"
  cp -f "/cvd-host-packages/android-${v}/etc/bootloader_aarch64/bootloader.stratovirt" "/firmware/android-${v}/bootloader.stratovirt"
  cp -f "/cvd-host-packages/android-${v}/cuttlefish/instances/cvd-1/persistent_composite.img" "/firmware/android-${v}/persistent.img"
done
```

### 7.2 推送 Android OS 镜像到本地 Harbor

> 推荐以 `application/vnd.e2b.raw.image` 媒体类型直接推送 `cuttlefish/instances/cvd-1/os_composite.img`，无需额外复制副本。

```bash
export REGISTRY='<E2B控制面节点IP>:30443'
oras login "$REGISTRY" -u '<Harbor_用户名>' --insecure
for v in 14 15 16; do
  (
    cd "/cvd-host-packages/android-${v}/cuttlefish/instances/cvd-1"
    oras push --insecure "${REGISTRY}/e2b-orchestration/android-os-${v}:latest" \
      --disable-path-validation "os_composite.img:application/vnd.e2b.raw.image"
  )
done
oras repo ls "${REGISTRY}/e2b-orchestration" --insecure
```

### 7.3 多节点集群同步（单节点跳过）

在**每个其他节点**依次完成以下前置安装（无需克隆 `Kbox-patches` 或重新编译 RPM）：
1. 安装 `rsync` 与 `slirp4netns`：`dnf install -y rsync` 并按第 3.1 节安装 `slirp4netns-1.2.3-1.oe2403sp3.aarch64.rpm`；
2. 安装 `cuttlefish-base`：将主节点打好的 `/opt/e2b-infra/android/Kbox-patches/packaging/.build/rpmbuild/RPMS/noarch/cuttlefish-base-*.noarch.rpm` 拷贝到该节点并执行 `dnf install -y ./cuttlefish-base-*.noarch.rpm`（重开终端确认 `id -Gn` 包含 `kvm cvdnetwork cuttlefish`）；
3. 按第 3.3 节安装 `StratoVirt` 并放置 `/stratovirt-versions/v1.13.1/stratovirt`。

随后在**主节点**按第 2.5 节第 3 步的 `rsync` 命令同步 `/firmware/android-<v>/` 与精简 `/cvd-host-packages/android-<v>/`，最后在各其他节点检查 `/stratovirt-versions/v1.13.1/stratovirt`、`/firmware/android-<v>/` 与 `/cvd-host-packages/android-<v>/cuttlefish/assembly/cuttlefish_config.json` 均已就绪。

---

## 8. 手动步骤：构建并验证 Android 模板与沙箱

```bash
git clone --depth 1 -b android https://gitcode.com/openeuler/KASandbox.git /opt/e2b-infra/android/KASandbox
cd /opt/e2b-infra/android/KASandbox/py-sdk
python3 -m venv .venv
.venv/bin/pip install -e .
.venv/bin/python /opt/e2b-infra/android/create_android_template.py --versions 14 15 16
```

- 默认自动从 `/opt/e2b-infra/.env` 读取控制面 IP 与 Harbor 配置、从 `/root/.e2b/config.json` 读取 `teamApiKey`；若 7.2 节推送到了非 `.env` 默认 Harbor，可显式传 `--harbor-ip` / `--harbor-project` / `--harbor-user` / `--harbor-pass`（完整参数见 `--help`）；
- 受限网络安装 `py-sdk` 时可为 `pip install` 追加 `-i <PyPI镜像源>`；
- 仅构建模板：加 `--action build`；仅验证已有模板：加 `--action verify`；
- 自定义模板名前缀或跳过构建缓存（测试验证推荐）：加 `--template-prefix test-android --skip-cache`；
- 验证沙箱默认在核对完 `ro.build.version.release`、`sys.boot_completed`、`eth1 (169.254.0.21)` 后自动销毁；如需保留调试可加 `--keep-sandbox`；
- **无 `edge` 集群（`ENABLE_EDGE=false`）**：脚本会自动探测各计算节点 `:5007` 代理完成校验（也可传 `--no-edge` / `--orchestrator-nodes`）。自行使用 E2B SDK 调用 `sbx.commands.run()` 时，由于无 `*.e2b.app` 域名路由，需显式设置 `E2B_SANDBOX_URL`（`http://<Pod_IP>:49983` 或直连节点代理 `http://<节点IP>:5007`），并将目标 IP 加入 `no_proxy`。

---

## 9. 可选调优参数

默认无需修改 `/opt/e2b-infra/.env`；特殊环境如需调优，可在 `/opt/e2b-infra/.env` 中调整以下环境变量后重启 `e2b-orchestrator`（多节点集群需在**所有节点**同步修改并重启 `e2b-orchestrator`）：

- `ANDROID_BOOT_TIMEOUT`（默认 `300s`）：慢盘、低配或高负载环境构建冷启动超时时可调大至 `600s`。
- `READY_CHECK_TIMEOUT`（默认 `30s`）：宿主机模拟服务与热恢复后 RIL 重启就绪检查超时。
- `ANDROID_FINAL_SNAPSHOT_WAIT`（默认 `60s`）：`finalize` 阶段打最终快照前的固定稳定等待时长。
- `ANDROID_TEMPLATE_BUILD_BALLOON_ENABLED`（默认 `false`）：仅影响从原始镜像新构建的模板是否启用 virtio-balloon 空闲页上报。
- `ADB_VSOCK_PORT`（默认 `5555`）：仅在自定义修改了 guest 内 `adbd` 端口时同步修改。
