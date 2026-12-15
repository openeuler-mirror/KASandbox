# AgentENV 使用与部署指南

AgentENV 通过 KASandbox 的 cri-multiplex 接入 CRI。AgentENV Runtime 负责创建虚拟机和管理 Sandbox 网络，业务命令和文件操作通过 AgentENV 的 E2B 兼容 SDK 执行。本文覆盖环境准备、Runtime 部署、模板管理、本机验证、Kubernetes 接入和回退。

## 目录

- [1. 与 E2B 路径的关系](#1-与-e2b-路径的关系)
- [2. 快速开始](#2-快速开始)
  - [2.1 路径选择](#21-路径选择)
  - [2.2 本机验证快速上手](#22-本机验证快速上手)
  - [2.3 K8S 快速上手](#23-k8s-快速上手)
- [3. 概述](#3-概述)
  - [3.1 核心概念](#31-核心概念)
  - [3.2 架构与端口一览](#32-架构与端口一览)
  - [3.3 组件与 RPM 分工](#33-组件与-rpm-分工)
- [4. 环境准备](#4-环境准备)
  - [4.1 系统要求](#41-系统要求)
  - [4.2 设置前提（安装前必做）](#42-设置前提安装前必做)
  - [4.3 部署与验证工具](#43-部署与验证工具)
- [5. 部署 AgentENV](#5-部署-agentenv)
  - [5.1 补丁包安装](#51-补丁包安装)
  - [5.2 RPM 安装（src-openeuler/AgentENV）](#52-rpm-安装src-openeuleragentenv)
  - [5.3 验证 Runtime](#53-验证-runtime)
  - [5.4 OpenFuyao /internal 元数据（可选）](#54-openfuyao-internal-元数据可选)
- [6. 模板管理](#6-模板管理)
  - [6.1 与 E2B 模板流程的差异](#61-与-e2b-模板流程的差异)
  - [6.2 从 OCI 镜像构建与查询](#62-从-oci-镜像构建与查询)
  - [6.3 使用已有模板](#63-使用已有模板)
- [7. 本机验证（agentenv-verify）](#7-本机验证agentenv-verify)
  - [7.1 编译或安装 cri-multiplex](#71-编译或安装-cri-multiplex)
  - [7.2 启动与生命周期冒烟](#72-启动与生命周期冒烟)
  - [7.3 自动化验收](#73-自动化验收)
- [8. 部署：K8S 模式](#8-部署k8s-模式)
  - [8.1 前置条件](#81-前置条件)
  - [8.2 部署 cri-multiplex（启用 AgentENV）](#82-部署-cri-multiplex启用-agentenv)
  - [8.3 RuntimeClass 与 Pod 注解](#83-runtimeclass-与-pod-注解)
  - [8.4 统一 e2b-webhook（可选）](#84-统一-e2b-webhook可选)
  - [8.5 验证](#85-验证)
  - [8.6 Kubernetes 能力边界](#86-kubernetes-能力边界)
- [9. 创建沙箱](#9-创建沙箱)
  - [9.1 E2B 兼容 SDK](#91-e2b-兼容-sdk)
  - [9.2 通过 K8S Pod 创建和删除](#92-通过-k8s-pod-创建和删除)
  - [9.3 OpenFuyao 接入验证（可选）](#93-openfuyao-接入验证可选)
- [10. 运维操作](#10-运维操作)
  - [10.1 服务管理](#101-服务管理)
  - [10.2 下线 AgentENV CRI 接入](#102-下线-agentenv-cri-接入)
  - [10.3 回退或卸载 AgentENV Runtime](#103-回退或卸载-agentenv-runtime)
  - [10.4 停用 Webhook 和内部 API 接入](#104-停用-webhook-和内部-api-接入)
- [11. 常见问题](#11-常见问题)
- [12. 命令速查](#12-命令速查)
- [附录 A：环境变量](#附录-a环境变量)
- [附录 B：端口与路径](#附录-b端口与路径)
- [附录 C：注解字段](#附录-c注解字段)

---

## 1. 与 E2B 路径的关系

| 维度 | E2B | AgentENV |
| --- | --- | --- |
| CRI 入口 | cri-multiplex，handler 为 `e2b` | 共用 cri-multiplex，handler 为 `agentenv` |
| Sandbox 生命周期 | E2B orchestrator | 节点上的 AgentENV Runtime |
| 模板 | 由 E2B 模板构建流程生成 | 由 AgentENV 构建，使用模板 ID 或别名 |
| 网络 | 由 E2B 后端和对应 CNI 配置管理 | 由 AgentENV Runtime 管理 |
| 业务访问 | E2B SDK | E2B 兼容 SDK，通过 AgentENV HTTP API 和 proxy |

AgentENV 与 E2B、CubeSandbox 可共享 cri-multiplex。各后端有自己的 Runtime 和模板。其他部署流程见 [E2B 使用文档](./e2b_user_guide.md)和 [Cube 使用文档](./cube_user_guide.md)。

---

## 2. 快速开始

### 2.1 路径选择

| 场景 | 操作 |
| --- | --- |
| 单节点创建和删除 Sandbox | [部署 Runtime](#5-部署-agentenv)、[准备模板](#6-模板管理)，然后做[本机验证](#7-本机验证agentenv-verify) |
| 使用 kubelet 调度 AgentENV Pod | 完成节点 Runtime 和模板准备后，[部署 Kubernetes 接入](#8-部署k8s-模式)并[创建测试 Pod](#92-通过-k8s-pod-创建和删除) |
| 验证 OpenFuyao 接口 | [运行调用方打桩测试](#93-openfuyao-接入验证可选) |

### 2.2 本机验证快速上手

1. 完成[环境检查](#4-环境准备)，安装配套的 [AgentENV CRI 补丁包](#51-补丁包安装)或 [Runtime RPM](#52-rpm-安装src-openeuleragentenv)。
2. 用 `aenv template list` 选择可用模板，或按第 6 章创建模板。
3. 启动 cri-multiplex，通过 `crictl` 直连创建、查询和删除 Sandbox。命令见[第 7 章](#7-本机验证agentenv-verify)。

### 2.3 K8S 快速上手

1. 按第 4 至 6 章在目标节点检查 KVM 和 ublk、安装并激活 Runtime、准备模板。
2. 按[第 8 章](#8-部署k8s-模式)在 cri-multiplex 启用 `agentenv` handler，确认 kubelet 指向该 mux，并检查集群中是否已有 `agentenv` RuntimeClass。
3. 使用 `runtimeClassName: agentenv`，在 `sandbox.cri/template` 填写模板 ID 或别名。[创建测试 Pod](#92-通过-k8s-pod-创建和删除)，等待 Ready 后用 SDK 执行命令，再删除 Pod。需要验证模板准入时，再启用统一 `e2b-webhook`。

---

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
| AgentENV CRI 补丁包或 `agentenv` RPM | 在已有 AgentENV v0.2.4 安装上启用 Runtime 接口，沿用 `aenv.service` |
| `KASandbox` RPM | cri-multiplex、统一 `e2b-webhook` 的程序和部署配置 |

两类制品分别安装。AgentENV 的原生 CLI、Firecracker、客户机内核和 ublk daemon 由原生 AgentENV 安装提供。宿主机的 `ublk_drv` 由节点管理员准备。

---

## 4. 环境准备

### 4.1 系统要求

- 宿主机内核需启用 KVM 和 ublk，并提供 `/dev/kvm` 和 `/dev/ublk-control`。Linux 6.8 及更新版本具备这两项特性。`aenv.service` 的运行账号需要对这两个设备有读写权限。设备检查和 openEuler 6.6 的实验验证方法见[第 4.2 节](#42-设置前提安装前必做)。
- 数据盘有足够空间存放模板和 Sandbox。
- 节点已运行原生 AgentENV v0.2.4，能启动原生 Sandbox。新节点先按 [AgentENV 上游文档](https://kvcache-ai.github.io/AgentENV/)部署原生服务。
- 补丁包或 Runtime RPM 与节点架构和原生版本匹配。

### 4.2 设置前提（安装前必做）

在准备运行 Sandbox 的宿主机执行。下面用 AgentENV 默认数据目录举例，自定义安装使用实际目录。

```bash
uname -m
uname -r
sudo systemctl status aenv.service --no-pager
ls -l /dev/kvm /dev/ublk-control
df -h /var/lib/aenv
```

先用 `uname -m` 选择制品架构，再用 `uname -r` 核对宿主内核。若原生 `aenv.service` 尚未安装，先按第 4.1 节完成原生部署。若已有原生服务，可用 `sudo systemctl show aenv.service -p User -p Group` 查看运行账号，核对该账号对 KVM 和 ublk 控制设备的读写权限。

安装或切换版本前，暂停向目标节点提交新的 AgentENV 请求，等待在途操作结束，按实例的创建方式删除仍在运行的 Sandbox。Kubernetes 创建的实例应通过删除对应 Pod 回收。确认 AgentENV Sandbox 已排空，再备份原生程序和配置。节点上的 cri-multiplex 可能同时承载 CubeSandbox、E2B 或普通容器。重启共享 mux 或切换 kubelet endpoint 前，先记录当前配置并协调维护窗口。

#### 检查宿主机 ublk

AgentENV 通过 ublk 向 Sandbox 提供虚拟磁盘。请在运行 `aenv.service` 的宿主机上执行以下检查。`ublk_drv` 是内核驱动名，`/dev/ublk-control` 是驱动注册后出现的控制设备。

```bash
kernel_release=$(uname -r)
uname -m
test -c /dev/ublk-control && echo 'ublk 控制设备已就绪'
grep 'CONFIG_BLK_DEV_UBLK' "/boot/config-$kernel_release"
modinfo -k "$kernel_release" -F filename ublk_drv
```

| 检查结果 | 下一步 |
| --- | --- |
| 显示 `ublk 控制设备已就绪` | 检查服务账号的访问权限，然后继续安装。可用 `systemctl show -p User -p Group aenv.service` 和 `ls -l /dev/ublk-control` 核对。 |
| `CONFIG_BLK_DEV_UBLK=m`，且 `modinfo` 返回模块路径 | 在维护窗口加载发行版模块。执行 `sudo modprobe ublk_drv`，然后用 `test -c /dev/ublk-control && echo 'ublk 控制设备已就绪'` 验证。 |
| `CONFIG_BLK_DEV_UBLK=m`，但 `modinfo` 找不到模块 | 请管理员按完整的 `uname -r` 和 `uname -m` 从发行版仓库补齐对应的模块包，再执行上一行的加载和验证步骤。 |
| `CONFIG_BLK_DEV_UBLK=y`，但控制设备缺失 | 驱动已编入内核。请管理员检查 `sudo journalctl -k -b` 中的 ublk 初始化日志和设备节点。 |
| `# CONFIG_BLK_DEV_UBLK is not set` | 常规部署请选用发行版提供 ublk 的受支持内核。必须在现有 openEuler 6.6 节点复测时，请管理员参考下方实验步骤。 |

如果 `/boot/config-$(uname -r)` 不存在，可用 `zgrep CONFIG_BLK_DEV_UBLK /proc/config.gz` 查询。两个位置都查不到时，向管理员确认该内核的构建配置。控制设备通过检查后，还需用现有模板实际创建、执行和删除一个 Sandbox，确认服务账号能完成 ublk I/O。

<details>
<summary>实验环境：管理员在缺少 ublk 的 openEuler 6.6 上临时编译和加载驱动</summary>

openEuler 6.6 源码中已有 ublk。已在特定 openEuler 6.6 aarch64 版本上验证过临时加载后的 CRI 创建、执行和删除；其他内核版本需要重新验证。以下步骤只编译一个模块，由管理员在同架构的测试节点按维护计划执行。AgentENV RPM 和补丁包不提供该模块。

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
  readelf -h "$module" | grep 'Machine:'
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

</details>

### 4.3 部署与验证工具

本机 CRI 冒烟需要 `crictl` 和 `jq`，SDK 验证需要 Python 3 和 E2B SDK。用 Admin v2 将 CRI Sandbox ID 查成 AgentENV 原生 ID 时，需要 `grpcurl`。Kubernetes 部署另需 `kubectl` 和可用的集群。启用普通 AgentENV Pod 的统一 Webhook 准入规则时，集群需为 Kubernetes 1.30 或更新版本。

---

## 5. 部署 AgentENV

以下两种方式任选其一。装完后按第 5.3 节检查服务。

### 5.1 补丁包安装

将与目标节点架构匹配的补丁包和 SHA-256 校验文件放在同一目录，进入该目录执行。先校验下载文件，再解包并执行预检。把 `package` 改成下载的文件名去掉 `.tar.gz` 后的部分。

```bash
package='agentenv-cri-runtime-patch-<Runtime版本>-linux-<架构>'
sha256sum -c "$package.tar.gz.sha256" &&
  tar -xzf "$package.tar.gz" &&
  cd "$package" &&
  sudo ./install.sh --dry-run
```

确认预检成功和 Sandbox 排空后，在解包目录执行 `sudo ./install.sh`。安装脚本会备份原生程序和配置并重启 `aenv.service`。记下输出中的备份目录，保留解包目录供第 10.3 节回退使用。制品操作详见 [AgentENV 低级运行时安装指南](https://atomgit.com/m0_73757964/Agentenv-test/blob/master/agentenv-cri-selftest/%E5%AE%89%E8%A3%85%E6%8C%87%E5%8D%97.md)。

### 5.2 RPM 安装（src-openeuler/AgentENV）

从配置好的软件仓库取得目标架构的二进制 RPM。文件名格式为 `agentenv-<Version>-<Release>.<架构>.rpm`。`Release` 可能含发行版后缀，以实际下载的文件为准。

**先安装 RPM。** 把 `rpm_file` 改成下载文件的路径。先用 `rpm -qp` 查看包名、版本和架构，再核验制品签名或来源提供的校验值。

```bash
rpm_file='./agentenv-<Version>-<Release>.<架构>.rpm'
rpm -qp --queryformat '%{NAME} %{VERSION}-%{RELEASE} %{ARCH}\n' "$rpm_file"
sudo dnf install "$rpm_file"
sudo agentenv-runtime-package status
```

`status` 显示 `native` 表示仍使用原生程序。RPM 安装只写入 Runtime 载荷，下一步激活后才切换运行时。

**再激活 Runtime。** 确认第 4.2 节的 ublk、流量停投和 Sandbox 排空检查均已完成，再执行下方命令。

```bash
sudo agentenv-runtime-package activate --drained &&
  sudo agentenv-runtime-package status
```

`--drained` 是你对已排空的确认。若提示 `仍有 AgentENV VM 进程`，先查清并回收对应的 Sandbox，再重试。成功后 `status` 显示激活的 Runtime 版本，例如 `0.2.4-cri.<修订号>`。激活会保留 `aenv.service` 原有的启停状态。激活前服务处于停止状态时，执行 `sudo systemctl start aenv.service`，然后做第 5.3 节检查。

**从旧包迁移或更换版本。** 仍在使用旧版 `agentenv-cri-runtime` 或已激活其他 RPM 版本时，先排空 Sandbox 并执行 `sudo agentenv-runtime-package deactivate --drained`，确认 `status` 显示 `native`。再安装目标 RPM，并在 DNF 事务摘要中核对旧包是否会被替换。如果需要手动卸载旧包，先完成停用，再卸载 `agentenv-cri-runtime`，最后安装并激活新包。两个包使用同一套 Runtime 文件路径。

### 5.3 验证 Runtime

```bash
sudo systemctl is-active aenv.service
curl -fsS -o /dev/null -w '%{http_code}\n' http://127.0.0.1:8000/health
sudo test -S /run/aenv/agentenv-runtime.sock
```

预期服务为 `active`，HTTP 健康接口返回 `204`，且 socket 检查退出码为 0。`test -S` 成功时没有输出。自定义 HTTP 监听地址或 socket 路径的节点使用实际配置，并在第 8.2 节给 mux 配置相同的 Runtime socket。检查失败时先看 `sudo journalctl -u aenv.service -n 80 --no-pager`。

### 5.4 OpenFuyao /internal 元数据（可选）

接入 OpenFuyao 时，给调用方提供它能访问的 AgentENV HTTP 地址和部署方管理的凭据。先在当前 Runtime 的 OpenAPI 中确认支持 `POST /sandboxes/transform`，再按下方步骤接入。

1. 用 `X-API-Key` 调用 `POST /sandboxes/transform`，JSON 请求为 `{"templateName":"agentenv-demo"}`。把示例值换成已就绪模板的 ID 或别名。
2. 从响应的 `sandbox.teamId` 读取 AgentENV 持久化的默认团队 UUID。响应还包含 `templateId`、`baseTemplateId`、`buildId` 和模板配置。调用方可记录这些值用于后续请求。
3. OpenFuyao 直连 CRI 创建的 Sandbox 可调用 `POST /internal/sandboxes/{sandboxID}/pause-snapshot` 或 `POST /internal/sandboxes/{sandboxID}/snapshot-templates`。路径填 **CRI Sandbox ID**，请求体传 `team_id` 和 `operation_id`。`team_id` 取上一步的 `sandbox.teamId`，`operation_id` 由调用方生成，同一个操作重试时沿用原值。其余快照元数据由 Runtime 补齐。Kubernetes Pod 的生命周期见第 8.6 节。

`/internal/*` 使用 `X-Admin-Token`。部署方可在 `aenv.service` 的受控环境配置中设置 `AENV_INTERNAL_ADMIN_TOKEN`。未单独设置时，Runtime 使用 AgentENV API Key 作为 Admin Token。凭据通过访问受限的文件或 Secret 分发。打桩验证见[第 9.3 节](#93-openfuyao-接入验证可选)。

---

## 6. 模板管理

### 6.1 与 E2B 模板流程的差异

`sandbox.cri/template` 引用 AgentENV 模板。创建 Pod 之前，先在 AgentENV 侧准备模板。多节点部署时，所有承载 AgentENV Pod 的节点均需能解析并加载该模板。

### 6.2 从 OCI 镜像构建与查询

在目标 Runtime 节点运行 `aenv auth` 并按提示配置 AgentENV HTTP 地址和 API Key。默认本机地址为 `http://127.0.0.1:8000`。下例从公开 OCI 镜像创建模板。使用私有镜像时，先按 AgentENV 的镜像仓库配置准备访问权限。

```bash
aenv pull docker.io/library/ubuntu:22.04 --name agentenv-demo
aenv template list
```

### 6.3 使用已有模板

通过 `aenv template list` 确认已有模板的 ID 或别名，将其中一个值填入 Pod 的 `sandbox.cri/template`。同一个模板可分别用 ID 和别名验证。

---

## 7. 本机验证（agentenv-verify）

### 7.1 编译或安装 cri-multiplex

使用含 AgentENV handler 和统一 Webhook provider 的 KASandbox 版本。已有对应 RPM 可直接安装。在构建机自行打包时，于打包仓库（`src-openeuler/KASandbox`）的 `openEuler-24.03-LTS-Next` 分支执行以下命令，产物默认在 `~/rpmbuild/RPMS/` 下。

```bash
rpmbuild -ba KASandbox.spec
```

在目标节点安装对应架构的 RPM。以下使用常见的 cri-multiplex 安装路径，自定义安装或 RPM 变体以 `rpm -ql <已安装的KASandbox包名>` 和服务的 `ExecStart` 为准。共享服务已经运行时，可直接检查其生效二进制是否支持 AgentENV，再决定是否需要替换。

```bash
kasandbox_rpm='./<实际的KASandbox RPM文件名>'
sudo dnf install "$kasandbox_rpm"
mux_bin=/opt/e2b-infra/bin/cri-multiplex
"$mux_bin" --help 2>&1 | grep -E 'agentenv-enabled|agentenv-runtime-address'
```

开发环境也可以从 KASandbox 源码根目录执行 `./build.sh -c`，按构建输出选择节点架构对应的 cri-multiplex 二进制。

### 7.2 启动与生命周期冒烟

按[第 8.2 节](#82-部署-cri-multiplex启用-agentenv)启用 AgentENV handler 并启动 mux。在专用测试节点用以下命令直连 CRI socket。将 `template` 替换为可用模板 ID 或别名。该步骤无需 Kubernetes 集群。命令参数见 [crictl 文档](https://github.com/kubernetes-sigs/cri-tools/blob/master/docs/crictl.md)。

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

### 7.3 自动化验收

**先从 KASandbox 主仓获取最新验收脚本。** KASandbox 和 AgentENV 的 RPM 均不包含 `agentenv-verify`。即使刚安装了新版 RPM，验收前也要从 KASandbox 主仓 `master` 获取最新的 `cri-multiplex/agentenv-verify/` 整个目录。`run.sh` 会调用目录下的 Python 脚本。旧版脚本可能仍要求已经移除的 Pod 注解，导致验收报错。

在目标节点首次获取源码时执行：

```bash
git clone --depth 1 --branch master https://atomgit.com/openeuler/KASandbox.git kasandbox-verify-src &&
  cd kasandbox-verify-src
```

已有主仓 `master` 的本地副本时，在源码根目录执行 `git pull --ff-only` 更新后再验收。

在目标节点的 KASandbox 源码根目录运行 [agentenv-verify/run.sh](../../cri-multiplex/agentenv-verify/run.sh)。`cri` 套件会创建一个真实的测试 Pod，检查 CRI 状态、SDK 命令、HTTP 访问和资源回收。

**准备环境。** 按第 8 章完成 Kubernetes 接入，确认 `agentenv` RuntimeClass、`e2b` 命名空间中的 `e2b-webhook` Deployment 和专用 `agentenv-e2e` 命名空间已就绪。选择没有存量 AgentENV Pod 或 Sandbox 的测试环境。运行脚本的 root 用户需要能使用 `kubectl`、`crictl` 和 Python 3.11+，能导入 `e2b`，并已通过 `sudo -H aenv auth` 配置凭据。

**执行验收。** 将 `template` 改为第 6 章查到的就绪模板 ID 或别名，将 `node` 改为 `kubectl get nodes` 列出的目标节点名。每次运行都生成新的输出路径，脚本会创建最后一级 `cri` 目录。

```bash
template='agentenv-demo'
node='<目标 Kubernetes 节点名>'
out_parent="$(mktemp -d /tmp/agentenv-verify.XXXXXX)" &&
  out="$out_parent/cri" &&
  sudo bash cri-multiplex/agentenv-verify/run.sh cri \
    --template "$template" --node "$node" --output "$out"
```

CRI socket 默认是 `/run/cri-multiplex.sock`。使用自定义路径时，加上 `--socket <实际的 socket 路径>`。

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

脚本会在退出时清理本次测试 Pod，正常完成后在 `kubectl -n agentenv-e2e get pods` 中查不到它。如果没有生成 `result.json`，先看终端最后一条错误，再查看本次输出目录里已生成的记录。每次重跑要重新执行生成输出路径的命令。

查看套件参数时使用 `--help`。单独运行 `webhook` 套件时，使用 Kubernetes 服务端 dry-run 验证模板 ID 和别名保持原值。

```bash
bash cri-multiplex/agentenv-verify/run.sh cri --help
bash cri-multiplex/agentenv-verify/run.sh webhook --help
```

---

## 8. 部署：K8S 模式

### 8.1 前置条件

开始前，在每台计划承载 AgentENV Pod 的节点完成下列检查。

- AgentENV Runtime 已激活，`aenv.service` 通过第 5.3 节检查，目标节点能解析第 6 章准备的模板。
- cri-multiplex 二进制已安装，其 `--help` 输出包含 AgentENV 参数。已有共享 mux 时，核对当前服务实际使用的二进制。
- `kubectl get nodes` 能看到目标节点为 `Ready`。已有测试命名空间可用于后续验证。

**使用 KubeKey 新建集群时**，按 [集群部署流程](./e2b_user_guide.md#62-集群部署)使用默认的 `v4.0.8`。旧版 `v3.1.10` 至 `v3.1.12` 会尝试把 `iptables` 切到 legacy，可能导致 AgentENV 网络初始化失败。部署脚本按版本保存二进制，可用 `./kk-v4.0.8 version --short` 确认版本。

部署前后，在目标节点执行 `iptables --version` 和 `iptables-restore --version`。KubeKey 4 会保留节点已有的后端。若部署前输出 `(legacy)`，请先让集群管理员核对 CNI、kube-proxy 和 AgentENV 的网络配置。若 `aenv.service` 使用自定义 PATH，也要按该 PATH 核对 `iptables-restore`。集群就绪后，执行第 8.5 节的 Pod 创建和删除验证。

从第 8.2 节到第 8.3 节，依次确认两段连接。kubelet 连接 cri-multiplex 的 **CRI socket**，cri-multiplex 连接 AgentENV 的 **Runtime socket**。

### 8.2 部署 cri-multiplex（启用 AgentENV）

**先判断节点上是否已有 mux。** 在目标节点检查服务、启动命令和 drop-in。

```bash
sudo systemctl status cri-multiplex --no-pager
sudo systemctl cat cri-multiplex
sudo systemctl show cri-multiplex -p ExecStart -p DropInPaths --no-pager
```

服务已存在时，沿用当前服务，直接进入下一步。首次部署时，由管理员从已安装的 KASandbox RPM 中定位 `k8s-deploy.sh`，通常可用 `rpm -ql <已安装的KASandbox包名> | grep '/k8s-deploy.sh$'` 查找。用实际路径执行 `sudo bash /实际安装目录/k8s-deploy.sh cri-multiplex`。这个子命令会写入基础 unit 并启动 mux。kubelet endpoint 按第 8.3 节单独配置。

**给当前 mux 增加 AgentENV 参数。** 复制上一步查到的完整 `ExecStart=` 启动命令，运行 `sudo systemctl edit cri-multiplex`。将下方结构写到编辑器顶部的修改区域。若看到注明下方内容会被丢弃的分界线，请把配置写在分界线之上。空的 `ExecStart=` 用于清除原定义，下一条 `ExecStart=` 写完整启动命令。保留原有 CRI socket、状态目录、CubeSandbox、E2B 和其他后端参数，再在命令末尾追加 AgentENV 参数。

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

### 8.3 RuntimeClass 与 Pod 注解

**先核对 kubelet 的 CRI endpoint。** 在目标节点查看运行参数。

```bash
kubelet_pid=$(systemctl show kubelet -p MainPID --value)
sudo cat "/proc/$kubelet_pid/cmdline" | tr '\0' '\n' |
  grep -E '^--(container-runtime-endpoint|config)(=|$)'
```

默认预期为 `--container-runtime-endpoint=unix:///run/cri-multiplex.sock`，与第 8.2 节的 CRI socket 一致。若 endpoint 由 kubelet 配置文件管理，检查实际加载的配置。已经一致时可直接继续。确需切换时，按集群管理方式更新并在维护窗口重启 kubelet。使用 kubeadm 且 endpoint 由 `/var/lib/kubelet/kubeadm-flags.env` 管理时，也可用实际安装目录中的 `k8s-deploy.sh kubelet-endpoint`。该命令会重启 kubelet。

**再确认集群中的 RuntimeClass。** 在能访问集群的终端执行下方命令。

```bash
kubectl get runtimeclass agentenv -o jsonpath='{.handler}{"\n"}'
```

输出 `agentenv` 时可直接沿用。首次创建时执行下方示例。如果仅部分节点部署了 AgentENV，先由管理员为这些节点设置标签，再把对应选择条件加到 RuntimeClass 的 `scheduling.nodeSelector`。如果已有同名 RuntimeClass 的 handler 不同，请由集群管理员确认它的现有用途。

```bash
kubectl create -f - <<'EOF'
apiVersion: node.k8s.io/v1
kind: RuntimeClass
metadata:
  name: agentenv
handler: agentenv
EOF
kubectl get runtimeclass agentenv
```

Pod 的 `spec.runtimeClassName` 选择运行后端，`metadata.annotations["sandbox.cri/template"]` 选择该后端的模板。完整示例见[第 9.2 节](#92-通过-k8s-pod-创建和删除)。

### 8.4 统一 e2b-webhook（可选）

只验证 Pod 创建、SDK 执行和删除时，可直接进入第 8.5 节。需要在 Kubernetes 准入阶段校验 AgentENV 模板时，配置统一 Webhook。

1. 确认部署模板和镜像都包含 AgentENV provider。已有统一 `e2b-webhook` 时，沿用其 Deployment、Service 和 `MutatingWebhookConfiguration`。首次启用时，先准备 `e2b` 命名空间和含 AgentENV provider 的部署制品。
2. 准备从 Webhook Pod 可访问的 AgentENV API 地址。若 AgentENV 只监听宿主机的 `127.0.0.1`，普通 Webhook Pod 无法连接。由部署方提供集群可达的受控内网地址，使用前从集群侧确认 `/health` 返回 `204`。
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

使用独立 Webhook 部署流程的环境，从实际部署目录运行 `./deploy.sh deploy-webhook`。Helm 管理的集群在现有 release 中设置 `webhook.enabled: true` 和 `webhook.agentenvApiURL`，沿用原来的 provider 配置和证书注入流程。发布后检查 Deployment 是否 Ready、Service 是否存在，以及注册项是否包含 CA 证书。

```bash
kubectl -n e2b rollout status deployment/e2b-webhook --timeout=300s
kubectl -n e2b get service e2b-webhook
kubectl get mutatingwebhookconfiguration e2b-webhook -o json |
  jq -e 'all(.webhooks[]; (.clientConfig.caBundle // "") != "")'
```

统一规则会处理 `runtimeClassName: agentenv` 的 Pod，默认排除 `e2b` 和 Kubernetes 系统命名空间。启用 AgentENV provider 后，模板解析失败时会拒绝准入。常见原因包括缺少模板注解、模板不存在、最新 build 未就绪，以及 API 鉴权失败或不可达。校验通过时，Webhook 保留 Pod 已填写的模板 ID 或别名。若测试命名空间仍被旧版独立 Webhook 拦截，请管理员先核对旧规则和端点。统一规则通过第 8.5 节的验证后，再由管理员移除确认已停用的旧注册。

### 8.5 验证

先按第 9.2 节保存 `agentenv-demo.yaml`。把 `namespace` 换成已有且获准使用的测试命名空间。下面的服务端 dry-run 会经过 API Server 和命中的准入规则，返回 YAML 中的模板注解应保留原值。

```bash
namespace=agentenv-test
kubectl get namespace "$namespace"
kubectl -n "$namespace" create --dry-run=server -f agentenv-demo.yaml -o yaml
```

dry-run 返回准入处理后的 YAML，`kubectl get pods` 中不会出现新 Pod。启用了 AgentENV provider 时，检查 `spec.containers[0].resources` 是否包含模板的 CPU 和内存，再使用下列命令查看各副本的准入日志。

```bash
kubectl -n e2b logs -l app.kubernetes.io/name=e2b-webhook --since=5m --prefix |
  grep 'AgentENV admission'
```

按日志中的 `namespace` 和 `name` 找到本次请求。就绪模板对应 `resolve=allowed`。如需验证拒绝行为，将示例 YAML 另存一份，把 `sandbox.cri/template` 换成确认不存在的模板名，再执行同一条服务端 dry-run 命令。应收到 `agentenv template resolution failed`，日志中同时出现 `resolve=denied`。验证通过后，用原来的模板按第 9.2 节实际创建、等待 Ready 和删除。

---

### 8.6 Kubernetes 能力边界

一个 AgentENV Pod 对应一台使用模板启动的 microVM。建议用一个逻辑容器承载 Pod 状态，应用在 VM 内通过 SDK 或 AgentENV proxy 操作。

| 项目 | 行为和用法 |
| --- | --- |
| CPU、内存、磁盘 | VM 使用模板规格，Kubernetes 按 Pod requests 调度。启用 AgentENV 准入后，Webhook 为唯一的逻辑容器补齐 CPU、内存，显式填写的值须与模板一致。未启用准入时，把 requests 和 limits 手动填为模板的 CPU、内存值。VM 磁盘大小由模板管理。 |
| 镜像、命令、环境变量 | Pod 的 `image` 是逻辑容器占位。VM 的根文件系统、环境和启动命令来自模板。业务命令及其环境变量可由 SDK 传给 VM。 |
| 多容器与 init container | 同一 Pod 的逻辑容器共享一台 VM。启用了 AgentENV 准入时，Pod 必须使用一个普通容器。需要独立运行环境时，使用多个 Pod。 |
| 探针、日志、远程执行 | 应用在 Pod IP 上提供健康端点时，使用 `httpGet` 或 `tcpSocket` 探针。AgentENV 的 CRI `ExecSync` 返回 `Unimplemented`，`startupProbe`、`readinessProbe` 和 `livenessProbe` 都不支持 `exec`。业务日志、命令、文件和端口访问见第 9.1 节。 |
| 容量 | Kubernetes 按 Pod requests 调度 AgentENV Pod。这条路径绕过 E2B scheduler 的 Sandbox 数量限制。 |
| 生命周期 | 更新 mux 和 Runtime 后，新建的 Kubernetes Sandbox 由 kubelet 管理。通过 Kubernetes 创建和删除 Pod。模板不配置实例 TTL，Admin Pause 和 HTTP timeout 会拒绝这类 Sandbox。Runtime 重启后，kubelet 可以根据 Pod 策略新建 Sandbox。业务应按新实例处理。 |
| envd 鉴权 | 更新 mux 和 Runtime 后，经 kubelet 新建的 Sandbox 自动启用每个 Sandbox 独立的 envd token。Pod 仍只需填写模板注解。已有 Sandbox 在重建后使用该策略。 |

AgentENV 的 Admin v2 能力如下。其他后端的能力以各自的用户指南为准。

| 接口 | AgentENV 行为 |
| --- | --- |
| `GetSandboxRuntime` | 按当前 CRI Sandbox ID 查询，响应中包括原生 Sandbox ID 和 Pod 标识。 |
| `PauseSandbox`、`CheckpointSandbox` | 支持符合对应接口前置条件的直连 Sandbox。kubelet 管理的实例拒绝 Admin Pause。 |
| `AdminCreateSandbox`、`AdminUpdateSandbox`、`AdminListSandboxes`、`AdminDeleteSandbox`、`AdminListCachedBuilds` | 返回 `Unimplemented`。PodSandbox 的创建和删除走 CRI。 |
| 恢复直连 Sandbox | 在原节点用相同的 CRI ID 和创建参数再次调用 `RunPodSandbox`。mux 发现原实例处于暂停状态时，调用 AgentENV Runtime 恢复同一实例。 |

OpenFuyao 直连 CRI 创建时，在 PodSandbox 的 **labels** 中传入 `flux-sandbox.io/direct=true`。mux 配置 `-hide-sandbox-label flux-sandbox.io/direct=true` 后，kubelet 的普通列表看不到这些直连实例。OpenFuyao 可用相同的 label selector 查询。

AgentENV 的 Admin Pause 将直连 Sandbox 暂停，并发布可独立启动的快照。只有制品发布和登记成功后，才返回 `snapshotPersisted=true`。调用方应在收到该结果后再清理原 Sandbox。快照发布失败时，应保留原实例及 CRI 映射。

恢复时，通过 `GET /internal/sandboxes/{sandboxID}/last-snapshot` 查询快照，将返回的 `template_id` 填到新的 `RunPodSandbox` 请求的 `sandbox.cri/template` 注解中。如果原实例已清理，可继续使用原 CRI Sandbox ID，Runtime 会按快照重建原生实例。需要保持源实例运行时，可以使用 `CheckpointSandbox`。
| 流式 `Exec`、`Attach`、`PortForward`、`ReopenContainerLog` | 返回 `Unimplemented`。通过 SDK 或 AgentENV proxy 访问 VM。 |

如果创建请求超时，使用原请求重试，mux 会继续使用已记录的创建操作 ID。启用 mux 的 `-orphan-reconcile-enabled` 并更新 Runtime 后，超过创建等待上限和 `-orphan-grace-period` 的未完成记录会参加对账。mux 按 Runtime 返回的原生实例 ID 确认归属后回收，已确认 Ready 的实例继续由其调用方管理。

## 9. 创建沙箱

### 9.1 E2B 兼容 SDK

先按第 9.2 节创建测试 Pod，等它 Ready 后再继续。本节先把 Kubernetes 的 Pod UID 查成 AgentENV 原生 Sandbox ID，再用 SDK 连接这个实例并执行一条命令。

**第一步，查询原生 Sandbox ID。** 先用 Pod UID 找到当前 Ready 的 CRI Sandbox ID，再到所在节点查询 Admin v2。从 KASandbox 源码根目录执行以下示例，按环境调整命名空间、Pod 名称和 socket。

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
    sudo grpcurl -plaintext -unix -import-path cri-multiplex/proto -proto admin_v2.proto \
      -d @ "$admin_socket" \
      crimultiplex.admin.v2.SandboxAdminService/GetSandboxRuntime |
    jq -er '.runtime.extra.native_sandbox_id | strings | select(length > 0)'
)
export AGENTENV_SANDBOX_ID
printf '%s\n' "$AGENTENV_SANDBOX_ID"
```

Admin v2 的运行信息包括 CRI 请求携带的 `pod_name`、`pod_namespace` 和 `pod_uid`。`node_name` 来自 mux 的 `--node-name` 或 `NODE_NAME`。每次重建后都重新查询当前 Sandbox ID。

节点未安装 `grpcurl` 时，可只读查询 mux 的 JSON 状态文件。先执行上例到 `cri_id` 赋值为止，再将 `mux_state_file` 改成第 8.2 节生效的 `-state-dir` 下的 `state.json`。自动化接入使用上面的 Admin v2 接口。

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

**第二步，准备 SDK 和 API Key。** 在运行 SDK 的终端安装依赖。以下示例在 Runtime 节点使用默认本机地址。远程执行时，把 `E2B_API_URL` 换成客户端可达的 AgentENV HTTP 地址，并将上一步查到的原生 ID 设置为 `AGENTENV_SANDBOX_ID`。输入部署方提供的 AgentENV API Key 时，终端会隐藏输入。

```bash
python3 -m venv .venv-agentenv
source .venv-agentenv/bin/activate
python -m pip install e2b
export E2B_API_URL=http://127.0.0.1:8000
read -rsp 'AgentENV API Key: ' E2B_API_KEY
export E2B_API_KEY
printf '\n'
```

**第三步，连接并执行命令。** 将下面的内容保存为 `verify-agentenv-sdk.py`，在同一终端运行 `python verify-agentenv-sdk.py`。预期输出 `agentenv-ok`。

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

这里的两个路由头告诉 `/proxy` 将命令送到哪个原生 Sandbox，以及 Sandbox 内 `envd` 的哪个端口。示例使用默认 envd 端口 `49983`。验证结束后可在当前终端执行 `unset E2B_API_KEY`，并按第 9.2 节删除测试 Pod。

对启用 envd 鉴权的 Sandbox，`Sandbox.connect` 使用 API Key 连接控制面，并使用返回的 `envdAccessToken` 访问 envd。直接向 `/proxy` 发送 envd 请求时，授权方也可通过 `GET /sandboxes/{sandboxID}` 获取该字段，用 `X-Access-Token` 请求头传递。这里的 `sandboxID` 是原生 Sandbox ID。token 只用于对应的 Sandbox，不写入 Pod YAML、注解或日志。

AgentENV Sandbox 内的命令、文件和业务流量通过 SDK 或 AgentENV proxy 访问。CRI 逻辑容器可用于查询状态和管理生命周期。以下是常见命令的表现。

| 命令 | 典型结果 | 怎么操作 |
| --- | --- | --- |
| `kubectl logs` | 退出码 0，显示 `AgentENV does not expose workload logs through CRI`。这是 Runtime 写入的说明。 | 用 SDK 读取业务日志或接入应用自己的日志采集。 |
| `kubectl exec`、`kubectl attach`、`kubectl cp` | 退出码非 0，可能显示 `error stream protocol error: unknown error`。 | 用 SDK 执行命令或读写文件。需要探针时可使用应用提供的 HTTP 健康端点。 |
| `kubectl port-forward` | 退出码非 0，可能显示 `error upgrading connection`。 | 通过 AgentENV proxy 访问业务端口。 |

直接调用 CRI 的 `Exec`、`ExecSync`、`Attach` 和 `PortForward` 会收到 gRPC `Unimplemented`，其中包含 SDK 或 proxy 提示。Kubernetes 的流式代理可能只显示通用错误。判断 Sandbox 是否启动，请查看 `kubectl describe pod` 的状态和事件，或在目标节点用 `crictl inspectp`、`aenv list` 确认状态，再用 SDK 或 HTTP 请求验证业务服务。

### 9.2 通过 K8S Pod 创建和删除

在可调度到 AgentENV 节点的测试命名空间中保存以下内容为 `agentenv-demo.yaml`。将 `sandbox.cri/template` 改为第 6 章查到的模板 ID 或别名。这是 AgentENV Pod 唯一必填的业务注解。`containers[].image` 是 Kubernetes 的必填字段。示例依赖第 8.4 节的 Webhook 补齐 CPU 和内存。未启用准入时，请按第 8.6 节显式填写。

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

将 `namespace` 设为第 8.5 节选用的命名空间，在保存 YAML 的目录执行以下命令。预期 `kubectl get pod` 显示 `1/1 Running`。

```bash
namespace=agentenv-test
kubectl -n "$namespace" create -f agentenv-demo.yaml
kubectl -n "$namespace" wait --for=condition=Ready pod/agentenv-demo --timeout=300s
kubectl -n "$namespace" get pod agentenv-demo -o wide
```

如果等待超时，用 `kubectl -n "$namespace" describe pod agentenv-demo` 查看底部的 `Events`，按第 11 章定位问题。首次验收可用别名和对应模板 ID 各测一次。如需验证 SDK，在 Pod Ready 后按第 9.1 节操作。每轮结束后删除测试 Pod，由 kubelet 清理对应 Sandbox。

```bash
kubectl -n "$namespace" delete pod agentenv-demo --wait=true
# 在原 Pod 所在节点检查，预期只剩表头。
cri_socket=/run/cri-multiplex.sock
sudo crictl --runtime-endpoint "unix://$cri_socket" pods --namespace "$namespace" --name agentenv-demo
```

### 9.3 OpenFuyao 接入验证（可选）

在专用测试环境中，`openfuyao` 套件直接向统一 Webhook 提交 AdmissionReview，然后调用 CRI、Admin v2 和 AgentENV `/internal/*`，验证创建、查询、检查点、暂停及清理。该套件使用打桩调用方。按 [cri-multiplex README](../../cri-multiplex/README.md#agentenv-原生网络接入)准备 Python 3.11+、`grpcurl`、测试凭据、模板、Webhook CA 和各 Unix socket。

```bash
bash cri-multiplex/agentenv-verify/run.sh openfuyao --help
```

---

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

先停止新建 AgentENV Pod，删除已有 AgentENV Pod 并确认对应 Sandbox 已清理。在维护窗口恢复第 8.2 节记录的 mux 参数并重启，只移除本次部署加入的 AgentENV 配置。确认 CubeSandbox、E2B 等后端的参数仍在。`systemctl cat cri-multiplex` 可用于核对配置来自哪个文件。仅为 AgentENV 新建的 RuntimeClass 可在停用后移除。共享 mux 继续承载其他后端时，保留 kubelet 到 mux 的 endpoint。若此次部署独占 mux 并切换过 endpoint，按节点原配置恢复。

### 10.3 回退或卸载 AgentENV Runtime

完成第 10.2 节的下线和排空后，根据安装方式选择对应的回退步骤。

- 补丁包部署，在原解包目录运行 `sudo ./rollback.sh`。需要选择备份时，使用 `sudo ./rollback.sh --backup-dir /实际备份目录`，目录取第 5.1 节记录的值。
- RPM 部署，先执行 `sudo agentenv-runtime-package deactivate --drained`。用 `sudo agentenv-runtime-package status` 确认返回 `native`。如需移除已安装的 RPM，再执行 `sudo dnf remove agentenv`。旧版本安装的包名以 RPM 查询结果为准。

检查 `aenv.service` 和 HTTP `/health`，再用已有原生模板验证。模板、Sandbox 数据及凭据目录按节点的数据管理策略保留。

### 10.4 停用 Webhook 和内部 API 接入

确认相应调用已停用后，从统一 Webhook 的部署配置移除 AgentENV URL，应用原发布流程，并按集群策略清理 AgentENV 专用 Secret。保留统一 Webhook 及其他 provider 配置。OpenFuyao 接入停用时，按环境策略撤销其 Admin Token 并收回到内部 API 的访问授权。

---

## 11. 常见问题

| 现象 | 检查方法 |
| --- | --- |
| `aenv.service` 启动失败或找不到 Runtime socket | `sudo journalctl -u aenv.service -n 80`。按[检查宿主机 ublk](#检查宿主机-ublk)核对驱动和控制设备，并检查服务账号对 `/dev/kvm` 和 `/dev/ublk-control` 的访问权限。 |
| dry-run 成功，`kubectl get pods` 查不到 Pod | dry-run 只做准入校验。按第 9.2 节运行实际创建命令。 |
| `no runtime for "agentenv" is configured` | 确认 kubelet 的 endpoint。若已指向 mux，按第 8.2 节检查 drop-in、当前进程的 AgentENV 参数和 Runtime socket。 |
| Pod 一直 `Pending` 或 `FailedCreatePodSandBox` | `kubectl describe pod` 查看调度和创建事件。确认 RuntimeClass、节点 endpoint、mux 启动参数、socket 路径与访问权限。 |
| `iptables-restore preflight failed` 或 `xtables.lock: Permission denied` | 查看 `aenv.service` 日志。若 iptables 后端发生变化，按第 8.1 节核对 KubeKey 版本和实际后端。若日志提示 `xtables.lock` 权限错误，请核对服务用户是否能访问所需的锁文件。 |
| Pod 准入失败 | 检查 `e2b-webhook` 的 Deployment、Service、`caBundle` 与日志，确认 AgentENV HTTP 地址可达、Secret 键名正确。 |
| 准入报 `agentenv template resolution failed` | 按第 8.5 节查看 `resolve=denied` 的原因，核对 `sandbox.cri/template`、模板 build 状态和 Webhook API 鉴权。 |
| 模板无法启动 | 到 Pod 所在节点用 `aenv template list` 确认模板 ID 或别名，检查 Runtime 日志和对应模板是否可运行。 |
| SDK 无法连接 | 核对原生 Sandbox ID、API Key 和客户端到 AgentENV HTTP API 及 `/proxy` 的连通性。 |
| `kubectl logs` 只显示 AgentENV CRI 说明，或 Exec、Attach、PortForward 报流式错误 | 按第 9.1 节改用 SDK 或 proxy。若 `kubectl logs` 报日志文件不存在，检查 cri-multiplex 是否已更新，以及服务账号能否在 `/var/log/agentenv/containers` 写入说明文件。 |
| SDK 执行命令报 `missing sandbox routing header` | 按第 9.1 节传入 `E2b-Sandbox-Id` 和 `E2b-Sandbox-Port`，分别使用 AgentENV 原生 Sandbox ID 和 envd 端口 `49983`。更新后的验收脚本会自动传入。 |
| CRI 验收报 `nc: No such file or directory` 或 `timeout: PodIP HTTP` | 旧脚本用模板内的 `nc` 启动 HTTP 服务。更新后的脚本使用 AgentENV 自带的 BusyBox `httpd`。如果仍超时，检查测试 Sandbox 内的 HTTP 服务和节点到 PodIP 的连通性。 |
| PodIP 直连通过，HTTP 代理检查报 `404 Not Found` | 确认请求 URL 为 `http://127.0.0.1:8000/proxy`。更新后的脚本已使用不带尾斜杠的代理根路径。 |
| 验收刚启动就报 `FileExistsError` | 按第 7.3 节重新生成 `--output` 路径。已有目录中的结果可以保留。 |

---

## 12. 命令速查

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

---

## 附录 A：环境变量

| 变量 | 使用位置 | 用途 |
| --- | --- | --- |
| `ENABLE_WEBHOOK` | KASandbox 部署 `.env` | 设为 `true` 启用统一 Webhook |
| `AGENTENV_API_URL` | 统一 Webhook | 从 Webhook Pod 可达的 AgentENV HTTP 地址 |
| `AGENTENV_API_KEY` | 统一 Webhook | 来自 `e2b/agentenv-api-key` Secret 的 `api-key` |
| `E2B_API_URL`、`E2B_API_KEY` | SDK 客户端 | 客户端可达的 HTTP 地址和 AgentENV API Key |
| `AENV_INTERNAL_ADMIN_TOKEN` | AgentENV Runtime | OpenFuyao `/internal/*` 请求的 Admin Token |

---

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

---

## 附录 C：注解字段

| 字段 | 要求 | 说明 |
| --- | --- | --- |
| `spec.runtimeClassName` | 必填，值为 `agentenv` | Kubernetes 根据 RuntimeClass 选择 AgentENV handler |
| `metadata.annotations["sandbox.cri/template"]` | 唯一必填的 AgentENV 业务注解 | 填写模板 ID 或别名，统一 Webhook 保留原值 |

仅填写 `sandbox.cri/backend` 无法选中 AgentENV。模板可使用 ID 或别名，容器的 `TEMPLATE_NAME` 不参与 AgentENV 模板选择。启用统一 Webhook 后，它会保留原模板引用，写入内部注解 `aenv.dev/admitted-template`，并校验或补齐逻辑容器的 CPU 和内存。用户只需填写表中的字段。

旧版的 Build、资源、网络和安全配置等 AgentENV 注解已退出创建参数。升级前先更新 Pod 模板。
