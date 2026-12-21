# AgentENV 使用与部署指南

使用本指南在 Kubernetes 中创建和管理 AgentENV Sandbox。AgentENV 负责模板、虚拟机和网络，KASandbox 的 cri-multiplex 接收 kubelet 的 CRI 请求。业务命令和文件操作使用 AgentENV 的 E2B 兼容 SDK。

**文档基线：2026-12-16。** 按节点发行版和架构选择对应的发布制品。

| 组件 | 版本与选择方式 |
| --- | --- |
| 原生 AgentENV | 上游 `v0.2.4` Linux 制品，按 `uname -m` 选择 `aarch64` 或 `x86_64` |
| AgentENV Runtime | 与原生 `0.2.4` 配套的 RPM。现行包名为 `agentenv`，旧制品可能名为 `agentenv-cri-runtime` |
| KASandbox | 安装包含 AgentENV handler 的部署 RPM；需要模板准入时，统一 Webhook 镜像也须包含 AgentENV provider |
| Kubernetes | issue 复核使用 v1.32.5。统一 Webhook 使用本文规则时需 v1.30 或更高版本。KASandbox 集群部署脚本默认使用 KubeKey v4.0.8 |
| openEuler 与宿主内核 | 选择目标发行版对应的 RPM 仓库。实际宿主内核必须提供可访问的 KVM 和 ublk，见第 4 章 |

## 目录

- [1. 与 E2B 路径的关系](#1-与-e2b-路径的关系)
- [2. 快速开始](#2-快速开始)
- [3. 概述](#3-概述)
  - [3.1 核心概念](#31-核心概念)
  - [3.2 架构与端口一览](#32-架构与端口一览)
  - [3.3 组件与 RPM 分工](#33-组件与-rpm-分工)
- [4. 环境准备](#4-环境准备)
  - [4.1 系统要求](#41-系统要求)
  - [4.2 检查宿主机 ublk](#42-检查宿主机-ublk)
  - [4.3 安装部署工具](#43-安装部署工具)
- [5. 安装 AgentENV](#5-安装-agentenv)
  - [5.1 安装原生 AgentENV](#51-安装原生-agentenv)
  - [5.2 安装和激活 Runtime RPM](#52-安装和激活-runtime-rpm)
  - [5.3 验证 Runtime](#53-验证-runtime)
- [6. 模板管理](#6-模板管理)
  - [6.1 选择 AgentENV 模板](#61-选择-agentenv-模板)
  - [6.2 从 OCI 镜像构建与查询](#62-从-oci-镜像构建与查询)
  - [6.3 使用已有模板](#63-使用已有模板)
  - [6.4 修复模板构建时的 TAP 权限错误](#64-修复模板构建时的-tap-权限错误)
    - [6.4.1 保留现有 RPM 的临时验证](#641-保留现有-rpm-的临时验证)
    - [6.4.2 使用修复后的 Runtime RPM](#642-使用修复后的-runtime-rpm)
- [7. 接入 Kubernetes](#7-接入-kubernetes)
  - [7.1 检查集群和节点](#71-检查集群和节点)
  - [7.2 启用 AgentENV handler](#72-启用-agentenv-handler)
  - [7.3 配置 RuntimeClass](#73-配置-runtimeclass)
  - [7.4 统一 e2b-webhook（可选）](#74-统一-e2b-webhook可选)
- [8. 部署验收](#8-部署验收)
  - [8.1 创建和删除测试 Pod](#81-创建和删除测试-pod)
  - [8.2 验证模板准入（可选）](#82-验证模板准入可选)
  - [8.3 通过 SDK 访问 Sandbox](#83-通过-sdk-访问-sandbox)
  - [8.4 Kubernetes 能力边界](#84-kubernetes-能力边界)
- [9. OpenFuyao 接入（可选）](#9-openfuyao-接入可选)
- [10. 运维操作](#10-运维操作)
  - [10.1 服务管理](#101-服务管理)
  - [10.2 下线 AgentENV CRI 接入](#102-下线-agentenv-cri-接入)
  - [10.3 回退或卸载 AgentENV Runtime](#103-回退或卸载-agentenv-runtime)
  - [10.4 停用 Webhook 和内部 API 接入](#104-停用-webhook-和内部-api-接入)
- [11. 常见问题](#11-常见问题)
- [12. 开发者验证与排查](#12-开发者验证与排查)
  - [12.1 验证 6.6 宿主内核的 ublk](#121-验证-66-宿主内核的-ublk)
  - [12.2 构建与直连 CRI 验证](#122-构建与直连-cri-验证)
  - [12.3 排查原生 Sandbox ID](#123-排查原生-sandbox-id)
  - [12.4 自动化验收](#124-自动化验收)
- [13. 命令速查](#13-命令速查)
- [附录 A：环境变量](#附录-a环境变量)
- [附录 B：端口与路径](#附录-b端口与路径)
- [附录 C：注解字段](#附录-c注解字段)

## 1. 与 E2B 路径的关系

| 维度 | E2B | AgentENV |
| --- | --- | --- |
| CRI 入口 | cri-multiplex，handler 为 `e2b` | 共用 cri-multiplex，handler 为 `agentenv` |
| Sandbox 生命周期 | E2B orchestrator | 节点上的 AgentENV Runtime |
| 模板 | 由 E2B 模板构建流程生成 | 由 AgentENV 构建，使用模板 ID 或别名 |
| 网络 | 由 E2B 后端和对应 CNI 配置管理 | 由 AgentENV Runtime 管理 |
| 业务访问 | E2B SDK | E2B 兼容 SDK，通过 AgentENV HTTP API 和 proxy |

AgentENV 与 E2B、CubeSandbox 可共享 cri-multiplex。各后端有自己的 Runtime 和模板。其他部署流程见 [E2B 使用文档](./e2b_user_guide.md)和 [Cube 使用文档](./cube_user_guide.md)。

## 2. 快速开始

1. 在计划运行 AgentENV Pod 的节点检查 KVM、ublk 和数据盘，见[环境准备](#4-环境准备)。先自行准备 Kubernetes 集群，再按 [已有集群检查](./e2b_user_guide.md#62-已有集群检查)确认目标节点为 `Ready`。
2. 在目标节点[安装原生 AgentENV](#51-安装原生-agentenv)，再[安装并激活 Runtime RPM](#52-安装和激活-runtime-rpm)。
3. 安装 KASandbox 部署 RPM、启用 AgentENV handler，并创建 `agentenv` RuntimeClass，见[接入 Kubernetes](#7-接入-kubernetes)。
4. [选择 AgentENV 模板](#6-模板管理)，将 ID 或别名填入 Pod 的 `sandbox.cri/template` 注解，[验证 Pod 创建、Ready 和删除回收](#8-部署验收)。

只通过 CLI 或 SDK 在单机使用 Sandbox 时，安装原生 AgentENV 即可。节点直连 CRI 的自测见[开发者验证](#12-开发者验证与排查)。需要由 OpenFuyao 调度和管理直连 CRI 实例时，按[第 9 章](#9-openfuyao-接入可选)接入。

## 3. 概述

### 3.1 核心概念

| 概念 | 说明 |
| --- | --- |
| Template | 创建 Sandbox 所用的 AgentENV 模板，提供根文件系统及运行环境 |
| CRI Sandbox ID | kubelet 和 cri-multiplex 使用的实例标识。首次创建取 Pod UID，kubelet 重建时可附加 attempt 序号 |
| AgentENV 原生 Sandbox ID | Runtime 分配的 UUID，用于连接 AgentENV SDK |
| CRI Container | Pod 容器在 CRI 中的状态记录，业务程序由模板和 SDK 管理 |

### 3.2 架构与端口一览

```text
Kubernetes API Server → 统一 e2b-webhook → AgentENV HTTP API（准入和模板查询）
kubelet / crictl      → cri-multiplex   → AgentENV Runtime → Sandbox
AgentENV SDK          → HTTP API / proxy                 → Sandbox
```

| 入口 | 用途 |
| --- | --- |
| `/run/cri-multiplex.sock` | kubelet 和 crictl 的 CRI socket |
| `/run/cri-multiplex/admin.sock` | 节点本机 Admin v2 接口，用于查询运行状态、暂停及检查点 |
| `/run/aenv/agentenv-runtime.sock` | cri-multiplex 调用 AgentENV Runtime |
| `http://127.0.0.1:8000` | AgentENV HTTP 健康检查、模板接口与 SDK proxy |

AgentENV 使用 Runtime 原生网络，AgentENV Pod 无需配置 CNI 或 HostPort。

### 3.3 组件与 RPM 分工

| 制品 | 安装内容 |
| --- | --- |
| AgentENV 上游制品 | 原生服务与 CLI、Firecracker、客户机内核和 ublk daemon |
| AgentENV Runtime RPM | 在已有 AgentENV v0.2.4 安装上启用 Runtime 接口，沿用 `aenv.service` |
| `KASandbox` RPM | cri-multiplex、统一 `e2b-webhook` 的程序和部署配置 |

原生服务与 Runtime RPM 安装在运行 AgentENV 的节点。KASandbox 部署 RPM 安装于承载 cri-multiplex 的目标节点。宿主机的 `ublk_drv` 由节点管理员准备。

## 4. 环境准备

### 4.1 系统要求

在每台目标宿主机执行：

```bash
uname -m
uname -r
test -c /dev/kvm && echo 'KVM 设备已就绪'
df -h /var/lib/aenv 2>/dev/null || df -h /var/lib
```

内核需启用 KVM 和 ublk。硬件、发行版构建配置和设备权限共同决定这些能力是否可用。数据盘容量按模板、镜像缓存、并发 Sandbox 及临时构建空间规划；自定义安装对实际数据目录执行 `df -h`。

### 4.2 检查宿主机 ublk

ublk 是 AgentENV 的虚拟磁盘驱动。先检查实际运行内核的配置、发行版模块和控制设备。

```bash
kernel_release=$(uname -r)
if test -r "/boot/config-$kernel_release"; then
  grep 'CONFIG_BLK_DEV_UBLK' "/boot/config-$kernel_release"
elif test -r /proc/config.gz; then
  zgrep 'CONFIG_BLK_DEV_UBLK' /proc/config.gz
fi
modinfo -k "$kernel_release" -F filename ublk_drv
test -c /dev/ublk-control && echo '发现 ublk 控制设备'
```

| 检查结果 | 下一步 |
| --- | --- |
| `CONFIG_BLK_DEV_UBLK=m` 且 `modinfo` 返回匹配模块 | 在维护窗口执行 `sudo modprobe ublk_drv`，再确认控制设备出现。 |
| `CONFIG_BLK_DEV_UBLK=m` 但查不到模块 | 请管理员从发行版仓库补齐同一 `uname -r` 和架构对应的模块包。 |
| `CONFIG_BLK_DEV_UBLK=y` | 驱动已编入内核。设备缺失时，请管理员查看 `sudo journalctl -k -b` 的 ublk 初始化记录。 |
| 配置未启用或来源不明 | 即使设备存在，也先确认其是否来自临时加载的模块。正式部署使用发行版提供并支持的内核和模块。 |
| 当前 openEuler 6.6 制品缺少 ublk | 请管理员准备支持 ublk 的宿主内核或匹配的发行版模块。第 12.1 节仅用于特定内核版本的开发验证。 |

安装原生服务后，核对服务账号的设备权限。示例适用于标准安装，若 unit 另有设备限制，也要核对实际生效配置。

```bash
(
  set -eu
  service_user=$(systemctl show aenv.service -p User --value)
  service_user=${service_user:-root}
  for dev in /dev/kvm /dev/ublk-control; do
    test -c "$dev" &&
      sudo -u "$service_user" test -r "$dev" &&
      sudo -u "$service_user" test -w "$dev" ||
      { echo "设备检查失败：$dev，服务用户：$service_user" >&2; exit 1; }
    echo "设备可读写：$dev"
  done
)
```

两项设备检查均通过后，再用实际 Sandbox 创建与删除检查 ublk I/O。

### 4.3 安装部署工具

在节点使用发行版仓库安装 `curl` 和 `jq`。按集群版本准备 [crictl](https://github.com/kubernetes-sigs/cri-tools/releases) 和 [kubectl](https://kubernetes.io/docs/tasks/tools/install-kubectl-linux/)。

```bash
sudo dnf install curl jq
curl --version
jq --version
crictl --version
kubectl version --client
```

在节点执行 `crictl`，在有集群访问凭据的终端执行 `kubectl`。SDK 和开发者工具按对应章节准备。

## 5. 安装 AgentENV

在每台 AgentENV 节点依次安装原生服务和 Runtime RPM，并激活 Runtime。

### 5.1 安装原生 AgentENV

已有原生 v0.2.4 且健康检查通过时，直接进入第 5.2 节。首次安装使用 [AgentENV v0.2.4 发布页](https://github.com/kvcache-ai/AgentENV/releases/tag/v0.2.4)的安装器。安装器默认查询最新版本。以下命令先校验脚本，再将发布查询锁定为 v0.2.4。

```bash
(
  set -euo pipefail
  workdir=$(mktemp -d)
  cd "$workdir"
  curl -fsSLO https://github.com/kvcache-ai/AgentENV/releases/download/v0.2.4/install.sh
  printf '%s
' '0e4e491e9f273917781e4ae856ed9c9d243a23c3756cab745d9c230a520e77e8  install.sh' |
    sha256sum -c -
  sed 's|/releases/latest"$|/releases/tags/v0.2.4"|' install.sh > install-v0.2.4.sh
  grep -Fx 'RELEASE_API="https://api.github.com/repos/${REPO}/releases/tags/v0.2.4"' install-v0.2.4.sh
  sudo bash install-v0.2.4.sh
)
aenv --version
sudo systemctl is-active aenv.service
curl -fsS -o /dev/null -w '%{http_code}
' http://127.0.0.1:8000/health
```

预期 CLI 显示 `0.2.4`，服务为 `active`，健康接口返回 `204`。如果服务启动失败，先查看 `sudo journalctl -u aenv.service -n 80 --no-pager`，并按第 4.2 节核对设备访问权限。

### 5.2 安装和激活 Runtime RPM

从已配置的目标发行版仓库（如 EPOL）查询实际可用制品，再按相应包名安装。发行分支见 [AgentENV 打包仓](https://atomgit.com/src-openeuler/AgentENV)。仓库使用旧包名时，把命令中的 `agentenv` 改为 `agentenv-cri-runtime`。

```bash
sudo dnf repolist
sudo dnf --showduplicates list --available agentenv
sudo dnf install agentenv
sudo agentenv-runtime-package status
```

离线安装时，先用 `rpm -K` 核验签名，再用 `sudo dnf install ./实际文件名.rpm` 安装发行版和架构匹配的包。找不到匹配制品时，先请管理员提供该发行版的 RPM。全新安装后 `status` 显示 `native`；已经激活其他版本时，先按第 10.3 节停用再更换。

**激活前排空。** 停止向目标节点投递，等待在途请求完成，按原创建方式回收 Sandbox。已有 Kubernetes 实例由其控制方迁移或删除对应 Pod。原生服务仍在运行时，使用安装助手所在的 root 身份登录并确认列表为空。

```bash
sudo -H aenv auth
sudo -H aenv list --output json | jq -e 'type == "array" and length == 0'
```

`aenv auth` 使用管理员提供的 API Key 和本机 HTTP 地址。通过条件是列表检查返回 `true`。如果列表查不到或服务已停止且仍有存量实例，请先核实实例归属与排空状态。

**在维护窗口激活。** 正常停止已排空的服务，由服务清理自己的预热进程。标准安装使用下列 Firecracker 路径，自定义安装应检查对应进程路径。

```bash
(
  set -euo pipefail
  sudo systemctl stop aenv.service
  if sudo pgrep -af '^/var/lib/aenv/deps/firecracker/'; then
    echo '仍有 AgentENV VM 进程，请先核实归属并确认正常回收' >&2
    exit 1
  fi
  sudo agentenv-runtime-package activate --drained
  sudo agentenv-runtime-package status
  sudo systemctl start aenv.service
)
```

`--drained` 是管理员对已排空的确认。激活会备份原生 server，并保留激活前的服务启停状态，所以停止服务后完成激活还需显式启动。提示「存在 Sandbox 或无法确认排空」时，检查 root CLI 凭据及列表结果。排空后激活失败时，按安装助手输出确认恢复结果。在确认服务配置已恢复后，再启动此前停止的原生服务。若出现残留 VM 提示，先检查服务和实例状态。

### 5.3 验证 Runtime

```bash
sudo agentenv-runtime-package status
sudo systemctl is-active aenv.service
curl -fsS -o /dev/null -w '%{http_code}
' http://127.0.0.1:8000/health
sudo test -S /run/aenv/agentenv-runtime.sock && echo 'Runtime socket 就绪'
```

预期分别为 Runtime 版本号、`active`、`204` 和 `Runtime socket 就绪`。自定义监听配置按实际地址与 socket 检查。失败时用 `sudo journalctl -u aenv.service -n 80 --no-pager` 定位问题，需要恢复原生程序时按第 10.3 节操作。

## 6. 模板管理

### 6.1 选择 AgentENV 模板

`sandbox.cri/template` 是 Pod 的业务注解，用来选择 AgentENV 模板。已有 E2B 模板时，先按 AgentENV 的流程准备对应模板。创建 Pod 之前，先在 AgentENV 侧准备模板。多节点部署时，所有承载 AgentENV Pod 的节点均需能解析并加载该模板。

### 6.2 从 OCI 镜像构建与查询

在目标 Runtime 节点运行 `aenv auth` 并按提示配置 AgentENV HTTP 地址和 API Key。默认本机地址为 `http://127.0.0.1:8000`。下例从公开 OCI 镜像创建模板。构建前先确认节点可访问 registry。HTTP `200` 或 `401` 表示节点已连通。遇到超时或连接重置时，改用管理员已配置且被 AgentENV 允许的镜像仓库，并修改镜像引用。

```bash
curl -sS --max-time 10 -o /dev/null -w '%{http_code}
' https://registry-1.docker.io/v2/
```

```bash
aenv pull docker.io/library/ubuntu:22.04 --name agentenv-demo
aenv template list
```

使用内网镜像仓库时，将仓库主机名和端口加入 AgentENV 实际配置的 `[image.resolver]` 下的 `allowed_registries`（如果启用了白名单），并在镜像引用中写全仓库地址。优先使用 HTTPS。若专用测试仓库只提供 HTTP，需在 AgentENV 服务使用的 `REGCTL_CONFIG` 中为该仓库配置 HTTP；只在 CLI 终端配置对已运行的服务无效。若构建已进入快照阶段并出现 `Invalid cross-device link`，用 `findmnt -T` 核对服务的临时目录与 Firecracker 工作目录，按部署方式将服务的 `TMPDIR` 放在同一挂载下。

### 6.3 使用已有模板

通过 `aenv template list` 确认已有模板的 ID 或别名，将其中一个值填入 Pod 的 `sandbox.cri/template`。同一个模板可分别用 ID 和别名验证。

### 6.4 修复模板构建时的 TAP 权限错误

如果 `aenv pull` 已解析基础镜像，但在 `Starting template build sandbox` 阶段报告 `Open tap device failed`、`Operation not permitted` 和 `Invalid TUN/TAP Backend provided by tap0`，先用 `rpm -q agentenv` 和 `uname -r` 核对包版本和内核。`agentenv-0.2.4-12` 在部分内核上会遇到这个问题。只有原 RPM 时，可请管理员在测试节点验证第 6.4.1 节的临时方案。

#### 6.4.1 保留现有 RPM 的临时验证

临时脚本通过 systemd drop-in 将 `ip` 包装器加入 `aenv.service` 的 PATH。旧 Runtime 创建 `tap0` 时，包装器用 Runtime 已有的 `CAP_NET_ADMIN` 将该接口的所有者设为 Runtime 的有效 UID，其余 `ip` 调用原样转发。宿主内核、内核模块、sysctl、Firecracker 文件权限和服务的 capability 配置均保持原状，`NoNewPrivileges` 保持为 `yes`。 [AgentENV 上游 TAP 修复](https://github.com/kvcache-ai/AgentENV/commit/0f43858dda8cf5553ab1c7b023b3e4b1ba756d2a) · [iproute2 TAP 所有权实现](https://github.com/iproute2/iproute2/blob/main/ip/iptuntap.c)

脚本需要 root 权限，会在 `/usr/local/libexec/agentenv-tap-owner-workaround/` 写入包装器和 PATH 文件，在 `/etc/systemd/system/aenv.service.d/99-agentenv-tap-owner-workaround.conf` 写入服务配置，并重启 `aenv.service`。重启期间该节点的 AgentENV 请求会中断。脚本已通过 Bash 语法和参数转发模拟测试，SP5 干净机上的启用、模板构建和回退仍需验证。应用和回退均由节点管理员在隔离测试节点的维护窗口执行。

1. **确认默认权限。** `aenv.service` 应以 `aenv` 用户运行，`NoNewPrivileges=yes`，两个 capability 集均为 `CAP_NET_ADMIN` 与 `CAP_SYS_ADMIN`。确认实际使用的 Firecracker 无 file capability。下例使用默认依赖目录。

   ```bash
   sudo systemctl show aenv.service -p ActiveState -p User -p NoNewPrivileges \
     -p AmbientCapabilities -p CapabilityBoundingSet -p DropInPaths
   sudo getcap /var/lib/aenv/deps/firecracker/*/firecracker
   ```

2. **排空后启用。** 停止向目标节点投递，等待在途请求结束，并回收现有 Sandbox。保持 `aenv.service` 运行，以便脚本检查 Sandbox 列表和读取服务的原 PATH。由节点管理员将 [临时验证脚本](../../cri-multiplex/agentenv-verify/packaging/agentenv-tap-owner-workaround.sh) 复制到测试节点，在脚本所在目录执行。

   ```bash
   sudo -H aenv auth
   sudo -H aenv list --output json | jq -e 'type == "array" and length == 0'
   sudo -H bash ./agentenv-tap-owner-workaround.sh apply --drained
   ```

3. **用原镜像复验。** 按第 5.3 节确认服务健康，用之前失败的同一个镜像和新模板名重跑 `aenv pull`。将示例镜像地址替换为复验用镜像。

   ```bash
   since=$(date -Iseconds)
   aenv pull docker.io/library/ubuntu:22.04 --name "agentenv-tap-verify-$(date +%s)"
   sudo journalctl -u aenv.service --since "$since" --no-pager | grep -F 'agentenv-tap-owner:'
   ```

   通过条件是日志出现 `agentenv-tap-owner: tap0 owner uid=...`，且模板 VM 启动、快照捕获和发布全部成功。若失败，记录 `rpm -q agentenv`、`uname -r` 和模板构建日志。

4. **结束后回退。** 再次停止投递并排空。脚本移除这次的 drop-in 和包装器，按原配置重新启动 `aenv.service`。如果服务当时已停止，回退也会尝试启动它。按第 5.3 节确认恢复后的服务健康。

   ```bash
   sudo -H bash ./agentenv-tap-owner-workaround.sh remove --drained
   sudo systemctl is-active aenv.service
   ```

#### 6.4.2 使用修复后的 Runtime RPM

修复后的 Runtime 在创建 `tap0` 时直接指定所有者。完成临时验证后，先按第 6.4.1 节回退临时配置，再安装修复包。

**已有修复 RPM 时直接安装。** 从管理员或发布渠道获取匹配目标发行版和架构的 RPM，并按第 5.2 节核验制品。若已激活旧 Runtime，先停止投递、排空 Sandbox、停止 `aenv.service`，再执行 `sudo agentenv-runtime-package deactivate --drained`。随后在维护窗口安装并激活修复包。

```bash
fixed_rpm=/绝对路径/修复后的-agentenv.rpm
sudo dnf install "$fixed_rpm" &&
  sudo agentenv-runtime-package activate --drained &&
  sudo systemctl start aenv.service
```

**只有原始源码包时自行构建。** 在与目标节点发行版和架构匹配的构建机上，准备可信来源的 `agentenv-0.2.4-12` 源码 RPM（`.src.rpm`）和 [Release 12 TAP 修复补丁](../../cri-multiplex/agentenv-verify/packaging/agentenv-0.2.4-12-tap-owner-rpm.patch)。补丁更新源码包里的 `0001-agentenv-cri-runtime.patch`，并将本地重建的 RPM Release 改为 `12.1`。其他 Release 应使用相应版本的修复包。

构建机需要 `git`、`rpm-build`、`cpio` 以及 spec 声明的构建依赖，包括 Rust 和 Cargo 1.96 或更新版本。先替换下面两个文件的绝对路径，再用普通用户执行。若 `git apply --check` 失败，核对源码包来源和版本。

```bash
(
  set -euo pipefail
  srpm=/绝对路径/agentenv-0.2.4-12.src.rpm
  fix=/绝对路径/agentenv-0.2.4-12-tap-owner-rpm.patch
  topdir=$(mktemp -d "$PWD/agentenv-tap-rpm.XXXXXX")
  mkdir -p "$topdir"/{BUILD,BUILDROOT,RPMS,SOURCES,SPECS,SRPMS}
  cd "$topdir/SOURCES"
  rpm2cpio "$srpm" | cpio -id --quiet --no-absolute-filenames
  git init -q
  git -c core.autocrlf=false apply --check --whitespace=nowarn "$fix"
  git -c core.autocrlf=false apply --whitespace=nowarn "$fix"
  mv agentenv.spec "$topdir/SPECS/"
  rpmbuild -bb --define "_topdir $topdir" "$topdir/SPECS/agentenv.spec"
  find "$topdir/RPMS" -type f -name 'agentenv-0.2.4-12.1*.rpm' -print
)
```

如果提示构建依赖缺失，在构建机上按 spec 的 `BuildRequires` 安装依赖后重新执行构建。将输出的 `agentenv-0.2.4-12.1` 二进制 RPM 交给目标节点管理员，按上面的步骤安装并激活。

**验证修复。** 按第 5.3 节确认服务健康，再用允许访问的 OCI 镜像和新模板名重跑 `aenv pull`。日志应依次显示模板 VM 启动、快照捕获、快照发布，最后显示模板已就绪。`status` 仍可能显示 `0.2.4-cri.22`，可通过 RPM Release 和载荷比较确认实际生效的版本。示例中的镜像地址可替换为第 6.2 节配置的镜像。

```bash
rpm -q agentenv
sudo cmp /usr/local/bin/server /usr/libexec/agentenv-cri-runtime/server
aenv pull docker.io/library/ubuntu:22.04 --name "agentenv-tap-check-$(date +%s)"
```

候选包已在 aarch64 openEuler 24.03 LTS SP4 上完成模板构建和快照发布验证。用于 SP5 环境时，先在同版本内核的干净测试节点复验。需要回退时，按第 10.3 节排空并停用修复包。

## 7. 接入 Kubernetes

### 7.1 检查集群和节点

开始前，在每台计划承载 AgentENV Pod 的节点完成下列检查。

- AgentENV Runtime 已激活，`aenv.service` 通过第 5.3 节检查，目标节点能解析第 6 章准备的模板。
- 安装下文的 KASandbox 部署 RPM 后，确认 cri-multiplex 的 `--help` 输出包含 AgentENV 参数。已有共享 mux 时，核对当前服务实际使用的二进制。
- `kubectl get nodes` 能看到目标节点为 `Ready`。已有测试命名空间可用于后续验证。

**Kubernetes 集群由用户自行安装和维护。** 两份指南均从已有集群开始，部署前请完成 [已有集群检查](./e2b_user_guide.md#62-已有集群检查)。

如果选择使用 KubeKey 新建集群，请使用 `v4.0.8`。旧版 `v3.1.10` 至 `v3.1.12` 会尝试把 `iptables` 切到 legacy，可能导致 AgentENV 网络初始化失败。部署脚本按版本保存二进制，可用 `./kk-v4.0.8 version --short` 确认版本。

部署前用实际制品核对脚本默认版本。已发布的旧 RPM 可能仍使用 `v3.1.10`。如果下面的版本检查未通过，请获取包含 KubeKey v4 流程的新版部署制品，再开始新建集群。

```bash
deploy_script=$(rpm -ql KASandbox | grep '/k8s-deploy\.sh$')
bash "$deploy_script" help | grep -F 'KubeKey 版本（默认 v4.0.8）'
```

部署前后，在目标节点执行 `iptables --version` 和 `iptables-restore --version`。KubeKey 4 会保留节点已有的后端。若部署前输出 `(legacy)`，请先让集群管理员核对 CNI、kube-proxy 和 AgentENV 的网络配置。若 `aenv.service` 使用自定义 PATH，也要按该 PATH 核对 `iptables-restore`。集群就绪后，继续完成下面的安装和接入步骤。

按第 7.2 和 7.3 节依次确认两段连接。kubelet 连接 cri-multiplex 的 **CRI socket**，cri-multiplex 连接 AgentENV 的 **Runtime socket**。

在每台 AgentENV 节点，从目标发行版的已配置仓库（如 EPOL）查询并安装 [KASandbox 部署 RPM](https://atomgit.com/src-openeuler/KASandbox)。该包提供 cri-multiplex 与 Kubernetes 节点部署脚本。

```bash
sudo dnf --showduplicates list --available KASandbox
sudo dnf install KASandbox
rpm -ql KASandbox | grep -E '/(cri-multiplex|k8s-deploy\.sh)$'
/opt/e2b-infra/bin/cri-multiplex --help 2>&1 |
  grep -E 'agentenv-enabled|agentenv-runtime-address'
```

二进制路径以 RPM 文件列表为准。共享服务还需核对实际运行的二进制。帮助中的 Runtime socket 是示例，部署时使用第 5.3 节实际验证的路径。

### 7.2 启用 AgentENV handler

**先判断节点上是否已有 mux。** 在目标节点检查服务、启动命令和 drop-in。

```bash
sudo systemctl status cri-multiplex --no-pager
sudo systemctl cat cri-multiplex
sudo systemctl show cri-multiplex -p ExecStart -p DropInPaths --no-pager
```

服务已存在时，沿用当前服务。在维护窗口修改前保存现有配置，回退时对照。

```bash
backup=$(mktemp -d)
sudo systemctl cat cri-multiplex > "$backup/unit.txt"
sudo systemctl show cri-multiplex -p ExecStart -p DropInPaths > "$backup/effective.txt"
printf '本次配置记录：%s
' "$backup"
```

首次部署服务时，从第 7.1 节安装的部署 RPM 定位脚本。以下用于仅启用 AgentENV 的新节点。需要 E2B 或 CubeSandbox 时沿用其 CNI 和后端配置。

```bash
deploy_script=$(rpm -ql KASandbox | grep '/k8s-deploy\.sh$')
test -f "$deploy_script" &&
  sudo env CRI_MULTIPLEX_CREATE_RUNTIMECLASSES=false CRI_MULTIPLEX_CNI_ENABLED=false     bash "$deploy_script" cri-multiplex
```

该子命令写入基础 unit 并启动 cri-multiplex。按第 7.3 节单独检查或切换 kubelet endpoint。

**给当前 mux 增加 AgentENV 参数。** 复制上一步查到的完整 `ExecStart=` 启动命令，先用 systemctl cat 确认 99-agentenv.conf 未被使用，创建一个单独的 drop-in。下面用 sudoedit 编辑，兼容手工管理的现有 unit。

```bash
sudo install -d -m 0755 /etc/systemd/system/cri-multiplex.service.d
sudoedit /etc/systemd/system/cri-multiplex.service.d/99-agentenv.conf
```

将下方结构写入该文件。空的 `ExecStart=` 用于清除原定义，下一条 `ExecStart=` 写完整启动命令。选择一个本次专用、位于现有 ExecStart 覆盖之后的 drop-in 文件名；如果示例文件已有其他配置，换一个文件名并记录。保留原有 CRI socket、状态目录、CubeSandbox、E2B 和其他后端参数，再在命令末尾追加 AgentENV 参数。

```ini
[Service]
ExecStart=
ExecStart=<复制原来的完整启动命令> --agentenv-enabled=true --agentenv-runtime-address=unix:///run/aenv/agentenv-runtime.sock
```

示例使用默认 Runtime socket。自定义路径请替换为第 5.3 节确认的值。标准 Runtime 安装会授权 root 运行的 mux。手动部署 Runtime 或更换 mux 运行账号时，请核对 socket 权限和 `aenv.service` 的 `AENV_RUNTIME_GRPC_ALLOWED_UIDS`。若 CRI 返回 `broken pipe` 或 `connection reset by peer`，可在 `aenv.service` 日志中检查是否有 `unauthorized UID/GID`。

**加载、检查并重启。** 保存后，先确认 `DropInPaths` 列出本次写入的文件，`ExecStart` 同时包含 `agentenv-enabled` 和 `agentenv-runtime-address`。显示较长时可用 `--no-pager` 查看完整输出。如果 `DropInPaths` 为空，回到编辑器检查配置是否写在有效区域。

```bash
sudo systemctl daemon-reload
sudo systemctl show cri-multiplex -p DropInPaths -p ExecStart --no-pager
```

确认配置正确后，在维护窗口重启共享 mux，再检查服务和 CRI socket。下面以默认 CRI socket 为例。

```bash
sudo systemctl restart cri-multiplex
sudo systemctl is-active cri-multiplex
cri_socket=/run/cri-multiplex.sock
sudo crictl --runtime-endpoint "unix://$cri_socket" info
mux_pid=$(systemctl show cri-multiplex -p MainPID --value)
sudo cat "/proc/$mux_pid/cmdline" | tr '\0' '\n' | grep -E '^-{1,2}agentenv-'
```

预期服务为 `active`，`crictl info` 成功，并且运行中的进程参数包含这两个 AgentENV 设置。加载配置与重启是两个步骤，只有重启后运行中的进程才会使用新参数。

如果 socket 尚未就绪，查看 `sudo journalctl -u cri-multiplex -n 80 --no-pager`。共享服务异常时按第 10.2 节移除本次专用配置并恢复服务。

### 7.3 配置 RuntimeClass

**先核对 kubelet 的 CRI endpoint。** 在目标节点查看运行参数。

```bash
kubelet_pid=$(systemctl show kubelet -p MainPID --value)
sudo cat "/proc/$kubelet_pid/cmdline" | tr '\0' '\n' |
  grep -E '^--(container-runtime-endpoint|config)(=|$)'
```

默认预期为 `--container-runtime-endpoint=unix:///run/cri-multiplex.sock`，与第 7.2 节的 CRI socket 一致。若 endpoint 由 kubelet 配置文件管理，检查实际加载的配置。已经一致时可直接继续。确需切换时，按集群管理方式更新并在维护窗口重启 kubelet。使用 kubeadm 且 endpoint 由 `/var/lib/kubelet/kubeadm-flags.env` 管理时，也可用实际安装目录中的 `k8s-deploy.sh kubelet-endpoint`。该命令会写入 kubelet 启动参数并重启 kubelet。适用于上述 kubeadm 配置方式，执行前备份：

```bash
sudo cp -a /var/lib/kubelet/kubeadm-flags.env "/var/lib/kubelet/kubeadm-flags.env.before-agentenv.$(date +%s)"
deploy_script=$(rpm -ql KASandbox | grep '/k8s-deploy\.sh$')
test -f "$deploy_script" && sudo bash "$deploy_script" kubelet-endpoint
```

切换后复查生效 endpoint，并确认目标节点 `Ready`。失败时由管理员从备份恢复原配置、在维护窗口重启 kubelet，再复查原 endpoint。

**再确认集群中的 RuntimeClass。** 在能访问集群的终端执行下方命令。

```bash
kubectl get runtimeclass agentenv -o jsonpath='{.handler}{"\n"}'
```

输出 `agentenv` 时，先用 `kubectl get runtimeclass agentenv -o yaml` 核对节点选择条件，再沿用已有对象。首次创建时执行下方示例。以下示例使用节点标签，将 AgentENV Pod 调度到已部署并验证过的节点。如果已有同名 RuntimeClass 的 handler 不同，请由集群管理员确认它的现有用途。

```bash
read -rp '已通过 Runtime 和 CRI 检查的节点名：' node
kubectl label node "$node" sandbox.cri/agentenv=enabled && kubectl create -f - <<'EOF'
apiVersion: node.k8s.io/v1
kind: RuntimeClass
metadata:
  name: agentenv
handler: agentenv
scheduling:
  nodeSelector:
    sandbox.cri/agentenv: enabled
EOF
kubectl get runtimeclass agentenv
```

Pod 的 `spec.runtimeClassName` 选择运行后端，`metadata.annotations["sandbox.cri/template"]` 选择该后端的模板。完整示例见[第 8.1 节](#81-创建和删除测试-pod)。

### 7.4 统一 e2b-webhook（可选）

只验证 Pod 创建和删除时，可直接进入第 8.1 节。需要在 Kubernetes 准入阶段校验 AgentENV 模板时，配置统一 Webhook。

1. 确认部署模板和镜像都包含 AgentENV provider。已有统一 `e2b-webhook` 时，沿用其 Deployment、Service 和 `MutatingWebhookConfiguration`。首次启用时，先准备 `e2b` 命名空间和含 AgentENV provider 的部署制品。
2. 准备从 Webhook Pod 可访问的 AgentENV API 地址。若 AgentENV 只监听宿主机的 `127.0.0.1`，普通 Webhook Pod 无法连接。由部署方提供集群可达的受控内网地址，按 AgentENV 实际监听地址、节点防火墙和集群 NetworkPolicy 授权访问。使用前从集群侧确认 `/health` 返回 `204`。
3. 在 `e2b` 命名空间创建 `agentenv-api-key` Secret。将 `AGENTENV_KEY_FILE` 指向执行端可读取的受限文件，文件内容为实际生效的 AgentENV API Key，且无尾部换行。AgentENV 自动生成的 Key 默认位于数据目录下的 `secrets/api-key`。如果配置了外部 Key，使用部署方提供的文件。

```bash
AGENTENV_KEY_FILE='/实际路径/agentenv-api-key'
kubectl -n e2b create secret generic agentenv-api-key \
  --from-file=api-key="$AGENTENV_KEY_FILE" --dry-run=client -o yaml | kubectl apply -f -
```

通过 KASandbox 部署脚本管理时，在实际部署目录的 `.env` 中配置以下变量，替换成第 2 步验证过的地址。该文件只需配置 URL，API Key 由 Secret 注入。

```dotenv
ENABLE_WEBHOOK=true
AGENTENV_API_URL=https://agentenv-api.example.com
```

使用独立 Webhook 部署流程时，先按 [E2B 环境配置](./e2b_user_guide.md#42-修改配置文件)初始化部署目录的 `.env`，按 [Harbor 配置](./e2b_user_guide.md#54-harbor-协议配置)准备镜像仓库和 Docker 构建权限。用 `rpm -ql KASandbox | grep '/deploy\.sh$'` 定位部署脚本，从含 `.env` 的实际部署目录运行 `./deploy.sh deploy-webhook`。Helm 管理的集群在现有 release 中设置 `webhook.enabled: true` 和 `webhook.agentenvApiURL`，沿用原来的 provider 配置和证书注入流程。发布后检查 Deployment 是否 Ready、Service 是否存在，以及注册项是否包含 CA 证书。

```bash
kubectl -n e2b rollout status deployment/e2b-webhook --timeout=300s
kubectl -n e2b get service e2b-webhook
kubectl get mutatingwebhookconfiguration e2b-webhook -o json |
  jq -e 'all(.webhooks[]; (.clientConfig.caBundle // "") != "")'
```

统一规则会处理 `runtimeClassName: agentenv` 的 Pod，默认排除 `e2b` 和 Kubernetes 系统命名空间。启用 AgentENV provider 后，模板解析失败时会拒绝准入。常见原因包括缺少模板注解、模板不存在、最新 build 未就绪，以及 API 鉴权失败或不可达。校验通过时，Webhook 保留 Pod 已填写的模板 ID 或别名。若测试命名空间仍被旧版独立 Webhook 拦截，请管理员先核对旧规则和端点。统一规则通过第 8.2 节的验证后，再由管理员移除确认已停用的旧注册。

## 8. 部署验收

### 8.1 创建和删除测试 Pod

在可调度到 AgentENV 节点的测试命名空间中保存以下内容为 `agentenv-demo.yaml`。将 `sandbox.cri/template` 改为第 6 章查到的模板 ID 或别名。这是 AgentENV Pod 唯一必填的业务注解。`containers[].image` 是 Kubernetes 的必填字段。镜像字段必须使用 `agentenv.dev/` 前缀。启用第 7.4 节的准入时，Webhook 可补齐模板规格。未启用时，请按第 8.4 节在容器的 requests 和 limits 中填写模板对应的 CPU 和内存。

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: agentenv-demo
  annotations:
    sandbox.cri/template: agentenv-demo
spec:
  runtimeClassName: agentenv
  restartPolicy: Never
  containers:
    - name: app
      image: agentenv.dev/app:v1
      imagePullPolicy: IfNotPresent
```

将 `namespace` 设为你获准使用的测试命名空间，在保存 YAML 的目录执行以下命令。预期 `kubectl get pod` 显示 `1/1 Running`。

```bash
namespace=agentenv-test
kubectl get namespace "$namespace" &&
  kubectl -n "$namespace" create -f agentenv-demo.yaml &&
  kubectl -n "$namespace" wait --for=condition=Ready pod/agentenv-demo --timeout=300s &&
  kubectl -n "$namespace" get pod agentenv-demo -o wide
```

如果等待超时，用 `kubectl -n "$namespace" describe pod agentenv-demo` 查看底部的 `Events`，按第 11 章定位问题。首次验收可用别名和对应模板 ID 各测一次。如需验证 SDK，在 Pod Ready 后按第 8.3 节操作。每轮结束后删除测试 Pod，由 kubelet 清理对应 Sandbox。

```bash
kubectl -n "$namespace" delete pod agentenv-demo --wait=true
# 在原 Pod 所在节点检查，预期只剩表头。
cri_socket=/run/cri-multiplex.sock
sudo crictl --runtime-endpoint "unix://$cri_socket" pods --namespace "$namespace" --name agentenv-demo
```

### 8.2 验证模板准入（可选）

先按第 8.1 节保存 `agentenv-demo.yaml`。把 `namespace` 换成已有且获准使用的测试命名空间。下面的服务端 dry-run 会经过 API Server 和命中的准入规则，返回 YAML 中的模板注解应保留原值。

```bash
namespace=agentenv-test
kubectl get namespace "$namespace"
kubectl -n "$namespace" create --dry-run=server -f agentenv-demo.yaml -o yaml
```

dry-run 返回准入处理后的 YAML，`kubectl get pods` 中不会出现新 Pod。启用了 AgentENV provider 时，检查 `spec.containers[0].resources` 是否包含模板的 CPU 和内存，再使用下列命令查看各副本的准入日志。

```bash
kubectl -n e2b logs deployment/e2b-webhook --all-pods=true --since=5m --prefix |
  grep 'AgentENV admission'
```

按日志中的 `namespace` 和 `name` 找到本次请求。就绪模板对应 `resolve=allowed`。如需验证拒绝行为，将示例 YAML 另存一份，把 `sandbox.cri/template` 换成确认不存在的模板名，再执行同一条服务端 dry-run 命令。应收到 `agentenv template resolution failed`，日志中同时出现 `resolve=denied`。验证通过后，用原来的模板按第 8.1 节实际创建、等待 Ready 和删除。

### 8.3 通过 SDK 访问 Sandbox

如果业务已经持有 AgentENV 原生 Sandbox ID，可直接通过 SDK 连接。只有 Pod 名称时，现有实现需要节点侧查询 ID 映射，见[开发者排查](#123-排查原生-sandbox-id)。Pod 创建和删除的基本验收可独立完成。

**准备 SDK 和 API Key。** 在运行 SDK 的终端安装依赖。以下示例在 Runtime 节点使用默认本机地址。远程执行时，把 `E2B_API_URL` 换成客户端可达的 AgentENV HTTP 地址，并将已取得的原生 ID 设置为 `AGENTENV_SANDBOX_ID`。输入部署方提供的 AgentENV API Key 时，终端会隐藏输入。

```bash
python3 -m venv .venv-agentenv
source .venv-agentenv/bin/activate
python -m pip install e2b
export E2B_API_URL=http://127.0.0.1:8000
read -rsp 'AgentENV API Key: ' E2B_API_KEY
export E2B_API_KEY
printf '\n'
```

**连接并执行命令。** 将下面的内容保存为 `verify-agentenv-sdk.py`，在同一终端运行 `python verify-agentenv-sdk.py`。预期输出 `agentenv-ok`。

```python
import os
from e2b import Sandbox

api_url = os.environ["E2B_API_URL"].rstrip("/")
sandbox_id = os.environ["AGENTENV_SANDBOX_ID"]
sandbox = Sandbox.connect(
    sandbox_id,
    api_key=os.environ["E2B_API_KEY"],
    api_url=api_url,
    sandbox_url=f"{api_url}/proxy",
    headers={
        "E2b-Sandbox-Id": sandbox_id,
        "E2b-Sandbox-Port": "49983",
    },
)
print(sandbox.commands.run("echo agentenv-ok").stdout.strip())
```

这里的两个路由头告诉 `/proxy` 将命令送到哪个原生 Sandbox，以及 Sandbox 内 `envd` 的哪个端口。示例使用默认 envd 端口 `49983`。验证结束后可在当前终端执行 `unset E2B_API_KEY`，并按第 8.1 节删除测试 Pod。

对启用 envd 鉴权的 Sandbox，`Sandbox.connect` 使用 API Key 连接控制面，并使用返回的 `envdAccessToken` 访问 envd。直接向 `/proxy` 发送 envd 请求时，授权方也可通过 `GET /sandboxes/{sandboxID}` 获取该字段，用 `X-Access-Token` 请求头传递。这里的 `sandboxID` 是原生 Sandbox ID。token 只用于对应的 Sandbox，不写入 Pod YAML、注解或日志。

AgentENV Sandbox 内的命令、文件和业务流量通过 SDK 或 AgentENV proxy 访问。CRI 逻辑容器可用于查询状态和管理生命周期。以下是常见命令的表现。

| 命令 | 典型结果 | 怎么操作 |
| --- | --- | --- |
| `kubectl logs` | 退出码 0，显示 `AgentENV does not expose workload logs through CRI`。这是 Runtime 写入的说明。 | 用 SDK 读取业务日志或接入应用自己的日志采集。 |
| `kubectl exec`、`kubectl attach`、`kubectl cp` | 退出码非 0，可能显示 `error stream protocol error: unknown error`。 | 用 SDK 执行命令或读写文件。需要探针时可使用应用提供的 HTTP 健康端点。 |
| `kubectl port-forward` | 退出码非 0，可能显示 `error upgrading connection`。 | 通过 AgentENV proxy 访问业务端口。 |

直接调用 CRI 的 `Exec`、`ExecSync`、`Attach` 和 `PortForward` 会收到 gRPC `Unimplemented`，其中包含 SDK 或 proxy 提示。Kubernetes 的流式代理可能只显示通用错误。判断 Sandbox 是否启动，请查看 `kubectl describe pod` 的状态和事件，或在目标节点用 `crictl inspectp`、`aenv list` 确认状态，再用 SDK 或 HTTP 请求验证业务服务。

### 8.4 Kubernetes 能力边界

一个 AgentENV Pod 对应一台使用模板启动的 microVM。建议用一个逻辑容器承载 Pod 状态，应用在 VM 内通过 SDK 或 AgentENV proxy 操作。

| 项目 | 行为和用法 |
| --- | --- |
| CPU、内存、磁盘 | VM 使用模板规格，Kubernetes 按 Pod requests 调度。启用 AgentENV 准入后，Webhook 为唯一的逻辑容器补齐 CPU、内存，显式填写的值须与模板一致。未启用准入时，把 requests 和 limits 手动填为模板的 CPU、内存值。VM 磁盘大小由模板管理。 |
| 镜像、命令、环境变量 | Pod 的 `image` 是逻辑容器占位。VM 的根文件系统、环境和启动命令来自模板。业务命令及其环境变量可由 SDK 传给 VM。 |
| 多容器与 init container | 同一 Pod 的逻辑容器共享一台 VM。启用了 AgentENV 准入时，Pod 必须使用一个普通容器。需要独立运行环境时，使用多个 Pod。 |
| 探针、日志、远程执行 | 应用在 Pod IP 上提供健康端点时，使用 `httpGet` 或 `tcpSocket` 探针。AgentENV 的 CRI `ExecSync` 返回 `Unimplemented`，`startupProbe`、`readinessProbe` 和 `livenessProbe` 都不支持 `exec`。业务日志、命令、文件和端口访问见第 8.3 节。 |
| 容量 | Kubernetes 按 Pod requests 调度 AgentENV Pod。这条路径使用 Kubernetes 调度。 |
| 生命周期 | 更新 mux 和 Runtime 后，新建的 Kubernetes Sandbox 由 kubelet 管理。通过 Kubernetes 创建和删除 Pod。模板不配置实例 TTL，Admin Pause 和 HTTP timeout 会拒绝这类 Sandbox。Runtime 重启后，kubelet 可以根据 Pod 策略新建 Sandbox。业务应按新实例处理。 |
| envd 鉴权 | 更新 mux 和 Runtime 后，经 kubelet 新建的 Sandbox 自动启用每个 Sandbox 独立的 envd token。Pod 仍只需填写模板注解。已有 Sandbox 在重建后使用该策略。 |

## 9. OpenFuyao 接入（可选）

OpenFuyao 在 Kubernetes 环境中为上层业务提供调度和生命周期接口。它可由节点 agent 直连 cri-multiplex 创建 AgentENV Sandbox，并继续管理该实例。只通过 Kubernetes Pod 使用 AgentENV 时，可跳过本章。以下流程需要对应版本的接口，打桩验证和调用方环境联调分别记录。

接入 OpenFuyao 时，给调用方提供它能访问的 AgentENV HTTP 地址和部署方管理的凭据。先在当前 Runtime 的 OpenAPI 中确认支持 `POST /sandboxes/transform`，再按下方步骤接入。

1. 用 `X-API-Key` 调用 `POST /sandboxes/transform`，JSON 请求为 `{"templateName":"agentenv-demo"}`。把示例值换成已就绪模板的 ID 或别名。
2. 从响应的 `sandbox.teamId` 读取 AgentENV 持久化的默认团队 UUID。响应还包含 `templateId`、`baseTemplateId`、`buildId` 和模板配置。调用方可记录这些值用于后续请求。
3. OpenFuyao 直连 CRI 创建的 Sandbox 可调用 `POST /internal/sandboxes/{sandboxID}/pause-snapshot` 或 `POST /internal/sandboxes/{sandboxID}/snapshot-templates`。路径填 **CRI Sandbox ID**，请求体传 `team_id` 和 `operation_id`。`team_id` 取上一步的 `sandbox.teamId`，`operation_id` 由调用方生成，同一个操作重试时沿用原值。其余快照元数据由 Runtime 补齐。Kubernetes Pod 的生命周期见第 8.4 节。

`/internal/*` 使用 `X-Admin-Token`。部署方可在 `aenv.service` 的受控环境配置中设置 `AENV_INTERNAL_ADMIN_TOKEN`。未单独设置时，Runtime 使用 AgentENV API Key 作为 Admin Token。凭据通过访问受限的文件或 Secret 分发。打桩验证见[第 12.4 节](#124-自动化验收)。

OpenFuyao 直连 CRI 创建时，在 PodSandbox 的 **labels** 中传入 `flux-sandbox.io/direct=true`。mux 配置 `-hide-sandbox-label flux-sandbox.io/direct=true` 后，kubelet 的普通列表看不到这些直连实例。OpenFuyao 可用相同的 label selector 查询。

AgentENV 的 Admin Pause 将直连 Sandbox 暂停，并发布可独立启动的快照。只有制品发布和登记成功后，才返回 `snapshotPersisted=true`。调用方应在收到该结果后再清理原 Sandbox。快照发布失败时，应保留原实例及 CRI 映射。

恢复时，通过 `GET /internal/sandboxes/{sandboxID}/last-snapshot` 查询快照，将返回的 `template_id` 填到新的 `RunPodSandbox` 请求的 `sandbox.cri/template` 注解中。如果原实例已清理，可继续使用原 CRI Sandbox ID，Runtime 会按快照重建原生实例。需要保持源实例运行时，可以使用 `CheckpointSandbox`。

## 10. 运维操作

### 10.1 服务管理

```bash
sudo systemctl status aenv.service cri-multiplex --no-pager
sudo journalctl -u aenv.service -u cri-multiplex -n 80
kubectl -n e2b rollout status deployment/e2b-webhook
```

最后一条命令用于部署了统一 Webhook 的集群。

计划停止或重启 `aenv.service` 前，先停止向目标节点提交新的 AgentENV Pod，再按第 10.2 节回收该节点的 AgentENV Sandbox。单纯维护 Runtime 时，排空后即可操作服务。停服期间要同时检查 Pod 的 Ready 条件、Service 对应的 EndpointSlice 和实际业务请求，避免只根据此前的 Ready 状态判断服务可用。

Runtime 恢复后，`restartPolicy: Always` 的 Pod 可以由 kubelet 创建新的 Sandbox，使用原生 Sandbox ID 建立连接的客户端要重新查询 ID。`restartPolicy: Never` 的 Pod 若已终止，需要重新创建 Pod。供 Service 访问的应用应配置业务 `readinessProbe`。

### 10.2 下线 AgentENV CRI 接入

先停止新建 AgentENV Pod，删除已有 AgentENV Pod 并确认对应 Sandbox 已清理。在维护窗口恢复第 7.2 节记录的 mux 参数并重启，只移除本次部署加入的 AgentENV 配置。确认 CubeSandbox、E2B 等后端的参数仍在。`systemctl cat cri-multiplex` 可用于核对配置来自哪个文件。第 7.2 节只新增独立 drop-in 时，移除本次文件即可恢复此前的启动命令。先核对文件及其归属，下面以 `99-agentenv.conf` 为例：

```bash
sudo rm -- /etc/systemd/system/cri-multiplex.service.d/99-agentenv.conf
sudo systemctl daemon-reload
sudo systemctl restart cri-multiplex
sudo systemctl is-active cri-multiplex
sudo crictl --runtime-endpoint unix:///run/cri-multiplex.sock info
```

查询是否还有使用该 RuntimeClass 的 Pod。只在查询无结果且确认没有控制器继续投递后，删除本次创建的 RuntimeClass 和节点标签。

```bash
kubectl get pods -A -o json |
  jq -r '.items[] | select(.spec.runtimeClassName == "agentenv") | [.metadata.namespace, .metadata.name] | @tsv'
kubectl delete runtimeclass agentenv
read -rp '移除 AgentENV 标签的节点名：' node
kubectl label node "$node" sandbox.cri/agentenv-
```

共享 mux 继续承载其他后端时，保留 kubelet 到 mux 的 endpoint。若此次部署独占 mux 并切换过 endpoint，按节点原配置恢复。

### 10.3 回退或卸载 AgentENV Runtime

先完成第 10.2 节下线，按第 5.2 节确认业务排空、正常停服且没有残留 AgentENV VM，再恢复原生 Runtime。

```bash
sudo agentenv-runtime-package deactivate --drained &&
  sudo agentenv-runtime-package status &&
  sudo systemctl start aenv.service
```

预期状态为 `native`、服务 `active`、`/health` 返回 `204`。用原生模板重新验证创建和删除。若回退失败，保留 RPM 和安装助手以便排查。仅在确认已恢复原生 Runtime 后再卸载。

```bash
rpm -q agentenv agentenv-cri-runtime
sudo dnf remove agentenv
```

如果节点安装的是旧包，将最后一条命令的包名改为 `agentenv-cri-runtime`。模板、Sandbox 数据及凭据目录按节点数据策略保留。

### 10.4 停用 Webhook 和内部 API 接入

确认相应调用已停用后，从统一 Webhook 的部署配置移除 AgentENV URL，应用原发布流程，并确认 Deployment 滚动更新成功、Secret 已无引用后，可执行 `kubectl -n e2b delete secret agentenv-api-key`。保留统一 Webhook 及其他 provider 配置。OpenFuyao 接入停用时，按环境策略撤销其 Admin Token 并收回到内部 API 的访问授权。

## 11. 常见问题

| 现象 | 检查方法 |
| --- | --- |
| `aenv.service` 启动失败或找不到 Runtime socket | `sudo journalctl -u aenv.service -n 80`。按[检查宿主机 ublk](#42-检查宿主机-ublk)核对驱动和控制设备，并检查服务账号对 `/dev/kvm` 和 `/dev/ublk-control` 的访问权限。 |
| dry-run 成功，`kubectl get pods` 查不到 Pod | dry-run 只做准入校验。按第 8.1 节运行实际创建命令。 |
| `no runtime for "agentenv" is configured` | 确认 kubelet 的 endpoint。若已指向 mux，按第 7.2 节检查 drop-in、当前进程的 AgentENV 参数和 Runtime socket。 |
| Pod 一直 `Pending` 或 `FailedCreatePodSandBox` | `kubectl describe pod` 查看调度和创建事件。确认 RuntimeClass、节点 endpoint、mux 启动参数、socket 路径与访问权限。 |
| `iptables-restore preflight failed` 或 `xtables.lock: Permission denied` | 查看 `aenv.service` 日志。若 iptables 后端发生变化，按第 7.1 节核对 KubeKey 版本和实际后端。若日志提示 `xtables.lock` 权限错误，请核对服务用户是否能访问所需的锁文件。 |
| Pod 准入失败 | 检查 `e2b-webhook` 的 Deployment、Service、`caBundle` 与日志，确认 AgentENV HTTP 地址可达、Secret 键名正确。 |
| 准入报 `agentenv template resolution failed` | 按第 8.2 节查看 `resolve=denied` 的原因，核对 `sandbox.cri/template`、模板 build 状态和 Webhook API 鉴权。 |
| `aenv pull` 启动构建 Sandbox 时提示 `tap0: Operation not permitted` | 只有原 RPM 时，请管理员按[第 6.4.1 节](#641-保留现有-rpm-的临时验证)在测试节点验证。已有修复包时，按[第 6.4.2 节](#642-使用修复后的-runtime-rpm)安装。 |
| 模板无法启动 | 到 Pod 所在节点用 `aenv template list` 确认模板 ID 或别名，检查 Runtime 日志和对应模板是否可运行。 |
| SDK 无法连接 | 核对原生 Sandbox ID、API Key 和客户端到 AgentENV HTTP API 及 `/proxy` 的连通性。 |
| `kubectl logs` 只显示 AgentENV CRI 说明，或 Exec、Attach、PortForward 报流式错误 | 按第 8.3 节改用 SDK 或 proxy。若 `kubectl logs` 报日志文件不存在，检查 cri-multiplex 是否已更新，以及服务账号能否在 `/var/log/agentenv/containers` 写入说明文件。 |
| SDK 执行命令报 `missing sandbox routing header` | 按第 8.3 节传入 `E2b-Sandbox-Id` 和 `E2b-Sandbox-Port`，分别使用 AgentENV 原生 Sandbox ID 和 envd 端口 `49983`。更新后的验收脚本会自动传入。 |
| CRI 验收报 `nc: No such file or directory` 或 `timeout: PodIP HTTP` | 旧脚本用模板内的 `nc` 启动 HTTP 服务。更新后的脚本使用 AgentENV 自带的 BusyBox `httpd`。如果仍超时，检查测试 Sandbox 内的 HTTP 服务和节点到 PodIP 的连通性。 |
| PodIP 直连通过，HTTP 代理检查报 `404 Not Found` | 确认请求 URL 为 `http://127.0.0.1:8000/proxy`。更新后的脚本已使用不带尾斜杠的代理根路径。 |
| 验收刚启动就报 `FileExistsError` | 按第 12.4 节重新生成 `--output` 路径。已有目录中的结果可以保留。 |

## 12. 开发者验证与排查

### 12.1 验证 6.6 宿主内核的 ublk

openEuler 6.6 源码中已有 ublk。已在特定 openEuler 6.6 aarch64 版本上验证过临时加载后的 CRI 创建、执行和删除；其他内核版本需要重新验证。以下步骤只编译一个模块，由管理员在同架构的测试节点按维护计划执行。宿主机驱动由发行版或节点管理员提供。

**1. 准备用于当前内核的构建文件。** 从配置好的 openEuler 官方仓库获取匹配的 `kernel-devel` 和 `kernel-source`。`uname -r` 的完整输出必须匹配，包括发行版后缀和架构。缺少对应版本、或只能找到其他 6.6 小版本的包时，先请管理员补齐对应制品。

```bash
kernel_release=$(uname -r)
sudo dnf install "kernel-devel-$kernel_release" "kernel-source-$kernel_release" \
  gcc make binutils elfutils-libelf-devel
```

**2. 校验构建目录并编译。** `Module.symvers` 是当前内核构建生成的符号版本表。构建树缺少它、未启用 `CONFIG_MODULES` 或 `CONFIG_IO_URING` 时，下面的检查会中止。该段在 Bash 中执行，成功后会输出模块路径、vermagic 和 ELF 架构。

```bash
(
  set -eu
  kernel_release=$(uname -r)
  kdir="/lib/modules/$kernel_release/build"
  case "$(uname -m)" in
    aarch64) kbuild_arch=arm64 ;;
    x86_64) kbuild_arch=x86 ;;
    *) echo '当前架构不在本文示例范围内'; exit 1 ;;
  esac

  test -s "$kdir/Module.symvers" || { echo '缺少匹配的 Module.symvers'; exit 1; }
  test "$(make -s -C "$kdir" ARCH="$kbuild_arch" kernelrelease)" = "$kernel_release" ||
    { echo '构建目录与运行内核版本不一致'; exit 1; }
  grep -qx 'CONFIG_MODULES=y' "$kdir/include/config/auto.conf" ||
    { echo '目标内核未启用模块加载支持'; exit 1; }
  grep -qx 'CONFIG_IO_URING=y' "$kdir/include/config/auto.conf" ||
    { echo '目标内核未启用 io_uring'; exit 1; }

  mapfile -t sources < <(rpm -ql "kernel-source-$kernel_release" | grep '/drivers/block/ublk_drv\.c$')
  test "${#sources[@]}" -eq 1 || { echo '未找到唯一匹配的 ublk_drv.c'; exit 1; }
  workdir=$(mktemp -d /tmp/agentenv-ublk.XXXXXX)
  cp -- "${sources[0]}" "$workdir/ublk_drv.c"
  printf '%s\n' 'obj-m := ublk_drv.o' > "$workdir/Kbuild"
  make -C "$kdir" ARCH="$kbuild_arch" M="$workdir" modules

  module="$workdir/ublk_drv.ko"
  vermagic=$(modinfo -F vermagic "$module")
  test "${vermagic%% *}" = "$kernel_release"
  printf '模块路径：%s\nvermagic：%s\n' "$module" "$vermagic"
LC_ALL=C readelf -h "$module" | grep 'Machine:'
)
```

如果源码包的文件列表中没有唯一的 `drivers/block/ublk_drv.c`，请管理员从同一发行版、同一内核构建的源码树确认驱动来源后再继续。内核构建和符号版本说明见 [Linux kbuild 文档](https://docs.kernel.org/kbuild/modules.html)。

**3. 临时加载并验证。** 确认 ELF 架构与目标机 `uname -m` 一致，节点尚未注册 ublk 控制设备，且 `ublk_drv` 未加载。将下面的路径替换为上一步输出的完整路径，然后在维护窗口执行。

```bash
if test -e /sys/module/ublk_drv || test -e /dev/ublk-control; then
  echo '检测到现有 ublk，请先检查当前驱动状态'
else
  sudo insmod /tmp/agentenv-ublk.XXXXXX/ublk_drv.ko &&
    test -c /dev/ublk-control && echo 'ublk 控制设备已就绪'
fi
sudo journalctl -k -b -n 50 --no-pager
```

遇到 `invalid module format` 或 `Unknown symbol` 时，核对源码、`Module.symvers`、内核版本和架构。遇到签名拒绝时，由管理员按 [内核模块签名规则](https://docs.kernel.org/admin-guide/module-signing.html)使用目标内核信任的签名模块。遇到内核告警时保留日志并停止验收。临时 `insmod` 仅在本次启动期间生效，重启或更换内核后重新检查。维护结束需要卸载时，请管理员先确认没有进程或 Sandbox 在使用 ublk，再执行 `sudo rmmod ublk_drv`。

### 12.2 构建与直连 CRI 验证

在 KASandbox 源码根目录执行 `./build.sh -c` 构建 cri-multiplex。自建 RPM 时，使用 [KASandbox 打包仓](https://atomgit.com/src-openeuler/KASandbox)中和目标发行版匹配的分支，准备 spec 对应的 Source 和 BuildRequires 后，执行 `rpmbuild -ba KASandbox.spec`。

按[第 7.2 节](#72-启用-agentenv-handler)启用 AgentENV handler 并启动 mux。在专用测试节点用以下命令直连 CRI socket。将 `template` 替换为可用模板 ID 或别名。该步骤无需 Kubernetes 集群。命令参数见 [crictl 文档](https://github.com/kubernetes-sigs/cri-tools/blob/master/docs/crictl.md)。

```bash
(
  set -eo pipefail
  template=agentenv-demo
  uid=$(cat /proc/sys/kernel/random/uuid)
  work_dir=$(mktemp -d)
  pod_config="$work_dir/pod.json"
  cri=(sudo crictl --runtime-endpoint unix:///run/cri-multiplex.sock)
  cleanup() {
    if [ "$?" -ne 0 ]; then
      "${cri[@]}" stopp "$uid" >/dev/null 2>&1 || true
      "${cri[@]}" rmp "$uid" >/dev/null 2>&1 || true
    fi
    rm -f -- "$pod_config"
    rmdir -- "$work_dir"
  }
  trap cleanup EXIT

  jq -n --arg uid "$uid" --arg template "$template" '{
    metadata: {name: ("agentenv-smoke-" + $uid), namespace: "agentenv-test", uid: $uid, attempt: 0},
    annotations: {"sandbox.cri/template": $template}
  }' > "$pod_config"
  id=$("${cri[@]}" runp -r agentenv -T 300s "$pod_config")
  "${cri[@]}" inspectp -o json "$id" | jq -e '.status.state == "SANDBOX_READY"'
  "${cri[@]}" stopp "$id"
  "${cri[@]}" rmp "$id"
  remaining=$("${cri[@]}" pods -q --id "$id")
  test -z "$remaining"
)
```

### 12.3 排查原生 Sandbox ID

先用 Pod UID 找到当前 Ready 的 CRI Sandbox ID，再到所在节点查询 Admin v2。从 KASandbox 源码根目录执行以下示例，按环境调整命名空间、Pod 名称和 socket。

```bash
namespace=agentenv-test
pod=agentenv-demo
admin_socket=/run/cri-multiplex/admin.sock
cri_socket=/run/cri-multiplex.sock
pod_uid=$(kubectl -n "$namespace" get pod "$pod" -o jsonpath='{.metadata.uid}')
cri_id=$(
  set -o pipefail
  sudo crictl --runtime-endpoint "unix://$cri_socket" pods -o json |
    jq -er --arg uid "$pod_uid" '
      [.items[] | select(.metadata.uid == $uid and .state == "SANDBOX_READY")]
      | sort_by(.metadata.attempt // 0) | last | .id | strings'
)
AGENTENV_SANDBOX_ID=$(
  set -o pipefail
  jq -nc --arg id "$cri_id" '{backend:"agentenv",criSandboxId:$id}' |
    sudo grpcurl -plaintext -import-path cri-multiplex/proto -proto admin_v2.proto \
      -d @ "unix://$admin_socket" \
      crimultiplex.admin.v2.SandboxAdminService/GetSandboxRuntime |
    jq -er '.runtime.extra.native_sandbox_id | strings | select(length > 0)'
)
export AGENTENV_SANDBOX_ID
printf '%s\n' "$AGENTENV_SANDBOX_ID"
```

Admin v2 的运行信息包括 CRI 请求携带的 `pod_name`、`pod_namespace` 和 `pod_uid`。`node_name` 来自 mux 的 `--node-name` 或 `NODE_NAME`。每次重建后都重新查询当前 Sandbox ID。

节点未安装 `grpcurl` 时，可只读查询 mux 的 JSON 状态文件。先执行上例到 `cri_id` 赋值为止，再将 `mux_state_file` 改成第 7.2 节生效的 `-state-dir` 下的 `state.json`。自动化接入使用上面的 Admin v2 接口。

```bash
mux_state_file=/var/lib/cri-multiplex/state/state.json
AGENTENV_SANDBOX_ID=$(
  sudo jq -er --arg id "$cri_id" '
    .agentenv.pods.pods[] | select(.cri_sandbox_id == $id) |
      .native_sandbox_id | strings | select(length > 0)
  ' "$mux_state_file"
)
export AGENTENV_SANDBOX_ID
printf '%s\n' "$AGENTENV_SANDBOX_ID"
```

AgentENV 的 Admin v2 能力如下。其他后端的能力以各自的用户指南为准。

| 接口 | AgentENV 行为 |
| --- | --- |
| `GetSandboxRuntime` | 按当前 CRI Sandbox ID 查询，响应中包括原生 Sandbox ID 和 Pod 标识。 |
| `PauseSandbox`、`CheckpointSandbox` | 支持符合对应接口前置条件的直连 Sandbox。kubelet 管理的实例拒绝 Admin Pause。 |
| `AdminCreateSandbox`、`AdminUpdateSandbox`、`AdminListSandboxes`、`AdminDeleteSandbox`、`AdminListCachedBuilds` | 返回 `Unimplemented`。PodSandbox 的创建和删除走 CRI。 |
| 恢复仍保留在原节点的暂停实例 | 在原节点用相同的 CRI ID 和创建参数再次调用 `RunPodSandbox`。mux 发现原实例处于暂停状态时，调用 AgentENV Runtime 恢复同一实例。 |

如果创建请求超时，使用原请求重试，mux 会继续使用已记录的创建操作 ID。启用 mux 的 `-orphan-reconcile-enabled` 并更新 Runtime 后，超过创建等待上限和 `-orphan-grace-period` 的未完成记录会参加对账。mux 按 Runtime 返回的原生实例 ID 确认归属后回收，已确认 Ready 的实例继续由其调用方管理。

Runtime 的 `Capabilities` 和 `GetOperation` 通过 AgentENV Runtime Unix socket 调用，使用与运行时版本匹配的 Runtime proto。模板和原生实例详情通过 AgentENV HTTP API 查询。

### 12.4 自动化验收

**先从 KASandbox 主仓获取最新验收脚本。** KASandbox 和 AgentENV 的 RPM 均不包含 `agentenv-verify`。即使刚安装了新版 RPM，验收前也要从 KASandbox 主仓 `master` 获取最新的 `cri-multiplex/agentenv-verify/` 整个目录。`run.sh` 会调用目录下的 Python 脚本。旧版脚本可能仍要求已经移除的 Pod 注解，导致验收报错。

在目标节点首次获取源码时执行：

```bash
git clone --depth 1 --branch master https://atomgit.com/openeuler/KASandbox.git kasandbox-verify-src &&
  cd kasandbox-verify-src
```

已有主仓 `master` 的本地副本时，在源码根目录执行 `git pull --ff-only` 更新后再验收。

在目标节点的 KASandbox 源码根目录运行 [agentenv-verify/run.sh](../../cri-multiplex/agentenv-verify/run.sh)。`cri` 套件会创建一个真实的测试 Pod，检查 CRI 状态、SDK 命令、HTTP 访问和资源回收。

**准备环境。** 按第 7 章完成 Kubernetes 接入，确认 `agentenv` RuntimeClass 和测试命名空间已就绪。选择没有存量 AgentENV Pod 或 Sandbox 的测试环境。运行脚本的 root 用户需要能使用 `kubectl`、`crictl` 和 Python 3.11+，能导入 `e2b`，并已通过 `sudo -H aenv auth` 配置凭据。统一 Webhook 可选。未启用 AgentENV 准入时，需要显式传入模板的 CPU 和内存。

首次运行时，请确认专用命名空间存在，并验证 root 所用的 Python 环境。缺少 e2b 时，在同一 Python 环境从批准的软件源安装 SDK。

```bash
kubectl get namespace agentenv-e2e || kubectl create namespace agentenv-e2e
sudo python3 -c 'import sys, tomllib, e2b; assert sys.version_info >= (3, 11)'
sudo -H aenv auth
```

新版脚本用 AgentENV 自带的 BusyBox httpd 启动测试服务。较旧源码副本请先更新。

**执行验收。** 将 `template` 改为第 6 章查到的就绪模板 ID 或别名，将 `node` 改为 `kubectl get nodes` 列出的目标节点名。每次运行都生成新的输出路径，脚本会创建最后一级 `cri` 目录。

```bash
template='agentenv-demo'
node='<目标 Kubernetes 节点名>'
out_parent="$(mktemp -d /tmp/agentenv-verify.XXXXXX)" &&
  out="$out_parent/cri" &&
  sudo bash cri-multiplex/agentenv-verify/run.sh cri \
    --template "$template" --node "$node" --output "$out"
```

CRI socket 默认是 `/run/cri-multiplex.sock`。使用自定义路径时，加上 `--socket <实际的 socket 路径>`。命名空间默认为 `agentenv-e2e`，可用 `--namespace` 指定其他获准使用的测试命名空间。未启用 AgentENV 准入时，在上述调用后加上 `--vcpu 2 --ram-mb 1024`，并将数值换成 `aenv template list` 显示的规格。

**查看结果。** 终端出现 `PASS native installed cleanup and shared service audit`，即功能检查和资源回收均通过。在同一个终端查看结果：

```bash
sudo cat "$out/result.json"
sudo jq '{pod_ip, envd_token_auth, sdk_exec, exit37, stats, pod_ip_http, native_proxy_http}' \
  "$out/live-result.json"
```

| 文件 | 怎么看 |
| --- | --- |
| `result.json` | `result` 为 `PASS`，`cleanup` 为 `true`，表示本次测试 Pod、CRI Sandbox 和 AgentENV Sandbox 已回收。 |
| `live-result.json` | `envd_token_auth`、`sdk_exec`、`exit37`、`stats`、`pod_ip_http` 和 `native_proxy_http` 均为 `true`。`envd_token_auth` 表示缺失或无效 token 被拒绝，且正确 token 可访问 envd。最后两项分别验证 PodIP 直连和通过 AgentENV `/proxy` 访问 Sandbox 内的 18080 端口。 |
| `cri-pod.json`、`cri-container.json` | 记录测试 Pod 运行时的 CRI 状态，分别应为 `SANDBOX_READY` 和 `CONTAINER_RUNNING`。 |

脚本会在退出时清理本次测试 Pod。正常完成后，在本次测试命名空间的 `kubectl get pods` 输出中查不到它。如果没有生成 `result.json`，先看终端最后一条错误，再查看本次输出目录里已生成的记录。每次重跑要重新执行生成输出路径的命令。

查看套件参数时使用 `--help`。单独运行 `webhook` 套件时，使用 Kubernetes 服务端 dry-run 验证模板 ID 和别名保持原值、CPU 和内存已补齐，并验证缺失和未知模板被拒绝。

```bash
bash cri-multiplex/agentenv-verify/run.sh cri --help
bash cri-multiplex/agentenv-verify/run.sh webhook --help
```

**OpenFuyao 打桩。** 在专用测试环境中，`openfuyao` 套件直接向统一 Webhook 提交 AdmissionReview，然后调用 CRI、Admin v2 和 AgentENV `/internal/*`，验证创建、查询、检查点、暂停及清理。该套件使用打桩调用方。按 [cri-multiplex README](../../cri-multiplex/README.md#agentenv-原生网络接入)准备 Python 3.11+、`grpcurl`、测试凭据、模板、Webhook CA 和各 Unix socket。

完整暂停恢复验收要求 Runtime 的 `Pause` 支持持久化快照，且操作结果包含 `snapshot_ref`。如果 mux 报 `AgentENV Runtime did not publish a pause snapshot`，请核对 RPM 与 mux 对应的源码版本，使用包含快照发布实现的 Runtime 复验。

```bash
bash cri-multiplex/agentenv-verify/run.sh openfuyao --help
```

## 13. 命令速查

```bash
# Runtime 与模板
sudo systemctl is-active aenv.service
curl -fsS -o /dev/null -w '%{http_code}\n' http://127.0.0.1:8000/health
aenv template list

# CRI 和 Kubernetes
sudo crictl --runtime-endpoint unix:///run/cri-multiplex.sock info
kubectl get runtimeclass agentenv

# 验证入口（从 KASandbox 源码根目录运行）
bash cri-multiplex/agentenv-verify/run.sh --help
```

## 附录 A：环境变量

| 变量 | 使用位置 | 用途 |
| --- | --- | --- |
| `ENABLE_WEBHOOK` | KASandbox 部署 `.env` | 设为 `true` 启用统一 Webhook |
| `AGENTENV_API_URL` | 统一 Webhook | 从 Webhook Pod 可达的 AgentENV HTTP 地址 |
| `AGENTENV_API_KEY` | 统一 Webhook | 来自 `e2b/agentenv-api-key` Secret 的 `api-key` |
| `E2B_API_URL`、`E2B_API_KEY` | SDK 客户端 | 客户端可达的 HTTP 地址和 AgentENV API Key |
| `AENV_INTERNAL_ADMIN_TOKEN` | AgentENV Runtime | OpenFuyao `/internal/*` 请求的 Admin Token |

## 附录 B：端口与路径

| 端口或路径 | 用途 |
| --- | --- |
| `127.0.0.1:8000` | AgentENV HTTP API 示例地址，实际监听地址以节点配置为准 |
| `/run/aenv/agentenv-runtime.sock` | AgentENV Runtime gRPC socket |
| `/run/cri-multiplex.sock` | cri-multiplex CRI socket |
| `/run/cri-multiplex/admin.sock` | cri-multiplex Admin v2 socket |
| `/var/lib/aenv` | AgentENV 默认数据目录 |
| `/opt/e2b-infra/bin/cri-multiplex` | KASandbox RPM 安装的 mux |
| `k8s-deploy.sh` | Kubernetes 节点侧部署脚本，目录随 RPM 变体或安装方式变化，可用 `rpm -ql` 定位 |
| `cri-multiplex/agentenv-verify/` | KASandbox 源码仓中的验证入口及脚本 |

## 附录 C：注解字段

| 字段 | 要求 | 说明 |
| --- | --- | --- |
| `spec.runtimeClassName` | 必填，值为 `agentenv` | Kubernetes 根据 RuntimeClass 选择 AgentENV handler |
| `metadata.annotations["sandbox.cri/template"]` | 唯一必填的 AgentENV 业务注解 | 填写模板 ID 或别名，统一 Webhook 保留原值 |

仅填写 `sandbox.cri/backend` 无法选中 AgentENV。模板可使用 ID 或别名，容器的 `TEMPLATE_NAME` 不参与 AgentENV 模板选择。启用统一 Webhook 后，它会保留原模板引用，写入内部注解 `aenv.dev/admitted-template`，并校验或补齐逻辑容器的 CPU 和内存。用户只需填写表中的字段。

旧版的 Build、资源、网络和安全配置等 AgentENV 注解已退出创建参数。升级前先更新 Pod 模板。
