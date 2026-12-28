# KASandbox Android（StratoVirt）部署与验证脚本

本目录提供在已部署 KASandbox（`e2b-orchestrator` systemd 模式）的 openEuler 24.03 LTS SP3 (aarch64) 节点上，快速使能、初始化、推送、校验与卸载 Android 14/15/16 沙箱能力的配套工具。

完整部署说明请阅读：[E2B 对接 StratoVirt 支持 Android 沙箱用户指南](../../docs/zh/e2b_android_user_guide.md)。

## 目录结构

```text
deploy/android/
├── android-deploy.sh             # 统一使能 / 镜像初始化 / Harbor 推送 / 状态巡检 / 卸载脚本
├── create_android_template.py    # 构建并验证 Android 14/15/16 E2B 模板与沙箱
└── scripts/                      # 手动调试/分步执行参考脚本（按 Android 版本区分）
    ├── android14/{run_qemu.sh, run_stratovirt2.sh}
    ├── android15/{run_qemu.sh, run_stratovirt2.sh}
    └── android16/{run_qemu.sh, run_stratovirt2.sh}
```

## 快速流程

> 除第 5 步“多节点部署”外，其余步骤均在**主节点**执行；单节点部署跳过第 5 步即可。主节点建议预留 **150 GB+** 空闲磁盘并保持根分区使用率低于 85%。安装 KASandbox RPM 后本目录默认落盘到 `/opt/e2b-infra/android/`；脚本默认使用代码内置路径 `/cvd-host-packages`、`/firmware`、`/stratovirt-versions`，依赖缓存放在脚本同级 `dep/` 目录，**无需修改 `/opt/e2b-infra/.env`**；`--role` 默认为 `master`，在其他节点执行只需追加 `--role worker`。

1. **下载依赖并安装环境**（自动装齐 `slirp4netns`、`StratoVirt`、`QEMU`、`ORAS`、`rsync` 与基础工具；离线或慢网可通过 `--oras-tarball`、`--stratovirt-rpm`、`--slirp4netns-rpm` 指定本地包）：
   ```bash
   cd /opt/e2b-infra/android
   ./android-deploy.sh --download --install
   ```
2. **准备 Cuttlefish 环境**：参考公开文档 [`boostkit/Kbox-patches/packaging/README.md`](https://gitcode.com/boostkit/Kbox-patches/blob/dev_Cuttlefish/packaging/README.md) 制作并安装 `cuttlefish-base` RPM，重开会话确认 `id -Gn` 包含 `kvm cvdnetwork cuttlefish`。
3. **放置编译产出的 Android 14/15/16 压缩包**（见 `boostkit/Kbox-patches` `dev_Cuttlefish`）到 `/cvd-host-packages/android-{14,15,16}/`。
4. **一键初始化、校验镜像并归档 `/firmware`**：
   ```bash
   ./android-deploy.sh --init-images --versions "14 15 16" --status
   ```
5. **（可选）多节点部署**：
   - 在其他节点执行 `./android-deploy.sh --download --install --role worker`；
   - 将主节点打好的 `cuttlefish-base` RPM 拷到其他节点执行 `dnf install -y ./cuttlefish-base-*.noarch.rpm`，重开会话确认 `id -Gn` 包含 `root kvm cvdnetwork cuttlefish`；
   - 将主节点的 `/firmware/android-{14,15,16}/` 与精简 `/cvd-host-packages/android-{14,15,16}/`（`bin/`、`lib64/`、`etc/`、`usr/` 与 `cuttlefish/assembly/cuttlefish_config.json`）同步到其他节点，随后在其他节点执行 `./android-deploy.sh --status --role worker` 核对。
6. **直接推送 Android OS 镜像到 Harbor**（自动从 `/opt/e2b-infra/.env` 读取仓库地址与凭证，不重复拷贝）：
   ```bash
   ./android-deploy.sh --push-images --versions "14 15 16"
   ```
7. **构建并验证 Android 模板与沙箱**（自动从 `/opt/e2b-infra/.env` 读取控制面 IP 与 Harbor 凭证、从 `/root/.e2b/config.json` 读取 `teamApiKey`；若 `.env` 中 `ENABLE_EDGE=false` 自动切为节点 `:5007` 代理校验；受限网络可为 `pip install` 加 `-i <PyPI镜像源>`）：
   ```bash
   git clone --depth 1 -b android https://gitcode.com/openeuler/KASandbox.git /opt/e2b-infra/android/KASandbox
   cd /opt/e2b-infra/android/KASandbox/py-sdk
   python3 -m venv .venv
   .venv/bin/pip install -e .
   .venv/bin/python /opt/e2b-infra/android/create_android_template.py --versions 14 15 16
   ```
8. **状态巡检与卸载**（卸载前请先销毁活动沙箱；同节点混部 Linux/Windows StratoVirt 时务必加 `--keep-rpms`；多节点需在各节点分别执行，其他节点加 `--role worker`；不动 `cuttlefish-base` 与 `.env`）：
   ```bash
   cd /opt/e2b-infra/android
   ./android-deploy.sh --status
   ./android-deploy.sh --uninstall --purge-data --status
   ```
