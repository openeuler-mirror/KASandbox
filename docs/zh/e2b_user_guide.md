# E2B 使用文档

> E2B 是基于 Firecracker 微虚拟机的沙箱执行平台，可在隔离环境中安全运行用户代码。本文档覆盖从环境准备、两种模式部署（Nomad / K8S）、模板管理与沙箱创建、插件集成，到运维操作与故障排查的完整流程。

## 目录

- [1. 源码编译](#1-源码编译)
  - [1.1 编译环境准备](#11-编译环境准备)
  - [1.2 获取源码](#12-获取源码)
  - [1.3 编译组件二进制](#13-编译组件二进制)
  - [1.4 Mooncake 支持（已下沉到打包层）](#14-mooncake-支持已下沉到打包层)
  - [1.5 构建 RPM 安装包](#15-构建-rpm-安装包)
  - [1.6 构建 Docker 镜像（可选）](#16-构建-docker-镜像可选)
  - [1.7 源码打包分发（可选）](#17-源码打包分发可选)
- [2. 快速开始](#2-快速开始)
  - [2.1 部署模式选择](#21-部署模式选择)
  - [2.2 Nomad 模式快速上手](#22-nomad-模式快速上手)
  - [2.3 K8S 模式快速上手](#23-k8s-模式快速上手)
  - [2.4 安装 e2b-infra-android 变体（Android 与 StratoVirt 场景）](#24-安装-e2b-infra-android-变体android-与-stratovirt-场景)
- [3. 概述](#3-概述)
  - [3.1 核心概念](#31-核心概念)
  - [3.2 架构与端口一览](#32-架构与端口一览)
  - [3.3 目录结构](#33-目录结构)
- [4. 环境准备](#4-环境准备)
  - [4.1 系统要求](#41-系统要求)
  - [4.2 修改配置文件](#42-修改配置文件)
  - [4.3 关闭 SELinux](#43-关闭-selinux)
  - [4.4 组件下载](#44-组件下载)
    - [4.4.5 Python SDK 源码安装](#445-python-sdk-源码安装)
  - [4.5 Mooncake 配置（可选）](#45-mooncake-配置可选)
  - [4.6 组件开关（可选）](#46-组件开关可选)
  - [4.7 Orchestrator 承载方式（可选）](#47-orchestrator-承载方式可选)
  - [4.8 模板存储压缩配置（可选）](#48-模板存储压缩配置可选)
  - [4.9 关闭大页内存（可选）](#49-关闭大页内存可选)
- [5. 部署：Nomad 模式（单机）](#5-部署nomad-模式单机)
  - [5.1 下载组件](#51-下载组件)
  - [5.2 安装](#52-安装)
  - [5.3 启动服务](#53-启动服务)
  - [5.4 Harbor 协议配置](#54-harbor-协议配置)
  - [5.5 验证](#55-验证)
- [6. 部署：K8S 模式（生产）](#6-部署k8s-模式生产)
  - [6.1 前置条件](#61-前置条件)
  - [6.2 已有集群检查](#62-已有集群检查)
  - [6.3 Master 节点部署](#63-master-节点部署)
  - [6.4 Worker 节点部署](#64-worker-节点部署)
  - [6.5 配置域名访问](#65-配置域名访问)
  - [6.6 验证](#66-验证)
  - [6.7 可选组件：cri-multiplex](#67-可选组件cri-multiplex)
  - [6.8 可选组件：e2b-webhook](#68-可选组件e2b-webhook)
- [7. 模板管理](#7-模板管理)
  - [7.1 制作沙箱镜像](#71-制作沙箱镜像)
  - [7.2 上传镜像到 Harbor](#72-上传镜像到-harbor)
  - [7.3 构建模板](#73-构建模板)
- [8. 创建沙箱](#8-创建沙箱)
  - [8.1 方式一：SDK 创建](#81-方式一sdk-创建)
    - [8.1.5 SDK 常用接口](#815-sdk-常用接口)
  - [8.2 方式二：K8S 沙箱 Pod 创建](#82-方式二k8s-沙箱-pod-创建)
  - [8.3 环境变量说明](#83-环境变量说明)
  - [8.4 认证信息](#84-认证信息)
  - [8.5 Checkpoint 创建与恢复](#85-checkpoint-创建与恢复)
- [9. E2B 插件部署](#9-e2b-插件部署)
  - [9.1 部署插件](#91-部署插件)
  - [9.2 插件部署流程](#92-插件部署流程)
  - [9.3 插件配置参数](#93-插件配置参数)
- [10. 运维操作](#10-运维操作)
  - [10.1 服务管理](#101-服务管理)
  - [10.2 单独部署组件](#102-单独部署组件)
  - [10.3 单独卸载组件](#103-单独卸载组件)
  - [10.4 Harbor 项目管理](#104-harbor-项目管理)
  - [10.5 Nomad 任务管理](#105-nomad-任务管理)
  - [10.6 修改沙箱配置](#106-修改沙箱配置)
  - [10.7 下载离线包](#107-下载离线包)
  - [10.8 全量卸载](#108-全量卸载)
  - [10.9 组件更新](#109-组件更新)
- [11. 常见问题](#11-常见问题)
  - [11.1 部署脚本失败（Nomad 403 错误）](#111-部署脚本失败nomad-403-错误)
  - [11.2 模板构建失败（连接拒绝）](#112-模板构建失败连接拒绝)
  - [11.3 Consul 启动失败](#113-consul-启动失败)
  - [11.4 API 部署失败](#114-api-部署失败)
  - [11.5 Template 启动失败](#115-template-启动失败)
  - [11.6 Harbor 镜像拉取失败](#116-harbor-镜像拉取失败)
  - [11.7 K8S 域名解析失败](#117-k8s-域名解析失败)
  - [11.8 升级 e2b-infra 后找不到 Firecracker](#118-升级-e2b-infra-后找不到-firecracker)
- [12. 命令速查](#12-命令速查)
- [附录 A：环境变量全览](#附录-a环境变量全览)
- [附录 B：组件端口与地址](#附录-b组件端口与地址)
- [附录 C：目录结构](#附录-c目录结构)

---

## 1. 源码编译

> 直接使用 Releases 页面 RPM 安装包部署的用户可跳过本章。本章介绍如何从源码编译各组件二进制、构建 RPM 安装包及源码分发包。

### 1.1 编译环境准备

| 依赖 | 要求 | 用途 |
|---|---|---|
| Go | ≥ 1.25.4（以 go.mod 为准） | 编译 cri-multiplex / e2b-webhook |
| gcc / make / git | 系统包管理器安装 | 源码打包 |
| rpm-build | 仅构建 RPM 时需要 | 制作 RPM 安装包（在打包仓库执行，见 1.5） |
| Docker | 仅 `-i` / `-f` 选项需要 | 构建 e2b-webhook 镜像 / Firecracker |

```bash
# 国内环境建议先配置 Go 模块代理（RPM 构建 spec 已内置该配置）
export GOPROXY=https://mirrors.huaweicloud.com/repository/goproxy/,direct
export GONOSUMDB=*
```

### 1.2 获取源码

```bash
git clone https://gitcode.com/openeuler/KASandbox.git
cd KASandbox
```

### 1.3 编译组件二进制

```bash
# 标准构建：整理 e2b-webhook 的依赖并编译
./build.sh

# 追加编译 cri-multiplex（K8S 模式可选组件）
./build.sh -c
```

本仓只维护 KASandbox 自有的两个 Go 模块。编排栈（api / orchestrator / envd /
client-proxy / migrator / seed-db / fc-netns-exec）已迁至 e2b-infra 包，不在本仓编译：

| 产物 | 来源模块 | 说明 |
|---|---|---|
| `e2b-webhook` | `e2b-webhook/` | K8S 准入控制器（K8S 模式可选） |
| `cri-multiplex` | `cri-multiplex/` | CRI 多路复用器（K8S 模式可选，加 `-c` 才编译） |

产物输出到 `bin/<架构>/`（`amd64` 或 `arm64`）。

`build.sh` 编译相关选项一览：

| 选项 | 说明 |
|---|---|
| `-c, --cri-multiplex` | 编译 cri-multiplex |
| `-i, --images` | 构建 e2b-webhook Docker 镜像（见 1.6） |
| `-f, --firecracker` | 构建 Firecracker（依赖 Docker） |
| `-p, --package` / `--package-slim` | 源码打包分发（见 1.7） |
| `-n, --package-name` | 指定打包输出文件名 |
| `-m, --mooncake` | 已废弃，仅为兼容保留（见 1.4） |

### 1.4 Mooncake 支持（已下沉到打包层）

Mooncake 的编译已不在本仓进行：

- 运行时库（`mooncake`、`spdiag`、`spdiag-devel` 等）由 KASandbox RPM 的独立子包提供，源码与预编译产物随打包仓库分发；
- 带 Mooncake 存储后端的 `orchestrator` 由 e2b-infra 包在 aarch64 上以 `-tags mooncake` 重编，直接运行在宿主机。

因此本仓的 `./build.sh -m` 仅为历史兼容保留，**不再影响产物**（脚本会打印提示）。使用 Mooncake 时，按 [4.5.1](#451-orchestrator-宿主机运行依赖) 在每个 orchestrator 节点安装运行时依赖。

### 1.5 构建 RPM 安装包

RPM 由打包仓库 [src-openeuler/KASandbox](https://gitcode.com/src-openeuler/KASandbox) 的 `KASandbox.spec` 构建（本仓不提供 `scripts/build-rpm.sh`）：

```bash
# 1. 取打包仓库；openEuler 24.03 LTS 使用 openEuler-24.03-LTS-Next 分支
git clone https://gitcode.com/src-openeuler/KASandbox.git
cd KASandbox
git checkout openEuler-24.03-LTS-Next

# 2. 构建（需 rpm-build / gcc / make / golang，以及 spec 声明的 Mooncake 构建依赖）
rpmbuild -ba KASandbox.spec
```

> **说明**：
> - 自 **1.1.0** 起，KASandbox 不再区分 Android 与非 Android，RPM 名不再带 `.android` 后缀（如 `KASandbox-1.1.0-1.aarch64.rpm`）。
> - spec 从同目录读取 `KASandbox-<src_version>.tar.gz`（由本仓 `git archive` 生成）、Mooncake 分片、`tools-*.tar.gz` 等 Source；修改源码后需重新生成源码包并同步 `%global src_version`。
> - 产物输出到 `~/rpmbuild/RPMS/<架构>/`，可直接 `rpm -ivh` 安装。

```bash
# 安装 RPM 后，回到快速开始继续执行「修改 .env」及后续步骤。
# 编排栈二进制在 e2b-infra 包里，必须在 KASandbox 之后安装（见 2.2 / 2.3 / 4.1）
rpm -ivh ~/rpmbuild/RPMS/$(uname -m)/KASandbox-*.rpm
rpm -ivh firecracker-1.14-*.aarch64.rpm e2b-infra-*.aarch64.rpm
```

### 1.6 构建 Docker 镜像（可选）

本仓只产出 e2b-webhook 镜像；api / client-proxy / db-migrator 的镜像由 e2b-infra 包提供 `bin/*.Dockerfile`，在部署阶段由 `deploy.sh` 统一构建并推送到 Harbor。Orchestrator 直接运行宿主机二进制，不构建或推送容器镜像。

```bash
./build.sh -i            # 仅构建 e2b-webhook 镜像
./build.sh -i webhook    # 同上（webhook 是 e2b-webhook 的别名）
```

> 说明：部署阶段 `--deploy services` 本身会构建所需镜像；此选项适用于单独预构建 webhook 镜像，或需要自定义镜像内容的场景。

### 1.7 源码打包分发（可选）

用于将源码包拷贝到离线环境编译：

```bash
./build.sh -p                             # 完整源码包（排除 vendor / bin / firecracker / doc 等）
./build.sh --package-slim                 # 最小构建包（仅构建与部署所需文件，< 5MB）
./build.sh --package-slim -n my-release   # 指定输出名 my-release.tar.xz
```

目标机器解压后按 1.1 准备编译环境，再执行 `./build.sh` 即可；需要 RPM 时按 1.5 在打包仓库构建。

---

## 2. 快速开始

### 2.1 部署模式选择

| 场景 | 推荐路径 | 说明 |
|------|----------|------|
| 单机 / 小规模 / 快速体验 | [5. 部署：Nomad 模式（单机）](#5-部署nomad-模式单机) | Docker + Nomad + Consul，脚本一键部署 |
| 多节点 / 生产 / 需要 K8S 原生调度 | [6. 部署：K8S 模式（生产）](#6-部署k8s-模式生产) | Kubernetes + containerd + nerdctl，可选 cri-multiplex 与 e2b-webhook |

### 2.2 Nomad 模式快速上手

```bash
# 1. 安装 RPM 包（要下载哪些包、从哪里下载见 4.1；先 KASandbox，再 firecracker-1.14 与 e2b-infra，顺序不能反；或从源码构建，见第 1 章「源码编译」）
#    KASandbox：部署脚本、.env、helm、nomad、cri-multiplex、e2b-webhook
#    e2b-infra：api/orchestrator/envd/client-proxy 等编排二进制、镜像配方、DB 迁移、/fc-kernels 与 /fc-busybox
#    firecracker-1.14：/fc-versions 下的 Firecracker，e2b-infra 依赖它；2026.30-79 之前的 e2b-infra 自带 Firecracker，不用装
#    mooncake、spdiag：KASandbox 的依赖；x86_64 没有 spdiag，去掉这一项即可
#    KASandbox 与 e2b-infra 都落地 /opt/e2b-infra/，下述命令均在该目录执行
dnf install ./KASandbox-*.aarch64.rpm ./mooncake-*.aarch64.rpm ./spdiag-*.aarch64.rpm   # x86_64 机器选择对应 x86_64 包
dnf install ./firecracker-1.14-*.aarch64.rpm ./e2b-infra-*.aarch64.rpm   # Android / StratoVirt 场景改装 e2b-infra-android-*.aarch64.rpm，见 2.4

# （可选）如需使用 StratoVirt 运行 Linux 沙箱，需配套 e2b-infra-android 变体（见 2.4），并在执行部署脚本前从 openEuler 24.03-LTS-SP3 update 源安装最新 stratovirt RPM
ARCH=$(uname -m)
BASE_URL="https://dl-cdn.openeuler.openatom.cn/openEuler-24.03-LTS-SP3/update/${ARCH}/Packages"
PKG=$(curl -fsSL "${BASE_URL}/" | grep -oE "stratovirt-[0-9][^\"']*\.${ARCH}\.rpm" | sort -V | tail -n 1)
dnf install -y "${BASE_URL}/${PKG}"

cd /opt/e2b-infra

# 2. 修改 .env 中的 SERVER_IP 为本机 IP
vi .env

# 3. （可选但推荐）运行前置环境检查，按 FAIL 提示修复环境
./check-env.sh

# 4. 下载组件
./build.sh --download

# 5. 安装
./build.sh --install

# 6. 启动
./build.sh --start

# 7. 按 7.1 手动准备 ubuntu:22.04-custom，再上传 Harbor（详见 7.2）
docker login <SERVER_IP>:30443 -u admin
docker tag ubuntu:22.04-custom <SERVER_IP>:30443/e2b-orchestration/ubuntu:22.04-custom
docker push <SERVER_IP>:30443/e2b-orchestration/ubuntu:22.04-custom

# 8. 安装 Python SDK（RPM 包不带 SDK；也可按 4.4.5 从源码安装）
python3 -m pip install e2b==2.50.0

# 9. 构建模板（--server-ip / --harbor-ip 与 .env 中 SERVER_IP 保持一致，
#    默认基于镜像 ubuntu:22.04-custom 构建，产出模板别名 ubuntu-22-04-custom-1）
python3 create_template.py --server-ip <SERVER_IP> --harbor-ip <SERVER_IP>

# 10. 创建沙箱（默认模板即上一步产出的 ubuntu-22-04-custom-1，可用 --template 指定其他别名）
python3 create_sandbox.py --server-ip <SERVER_IP>
```

> **说明**：模板别名由 `create_template.py` 根据镜像名自动派生（规则见 [7.3.1 快速构建](#731-快速构建create_templatepy)），默认产出 `ubuntu-22-04-custom-1`；`create_sandbox.py` 默认使用同名模板，构建其他镜像时通过 `--template` 指定。

### 2.3 K8S 模式快速上手

**前提**：用户需自行安装并配置 Kubernetes 集群、containerd 和集群 CNI，使目标节点处于 `Ready` 状态，并在部署机器上安装 `kubectl`、配置可用的 kubeconfig。本文从已有集群上的 KASandbox 部署开始，集群检查见 [6.2](#62-已有集群检查)。

```bash
# 1. 安装 RPM 包（要下载哪些包、从哪里下载见 4.1；先 KASandbox，再 firecracker-1.14 与 e2b-infra，顺序不能反；或从源码构建，见第 1 章「源码编译」）
#    KASandbox：部署脚本、.env、helm、nomad、cri-multiplex、e2b-webhook
#    e2b-infra：api/orchestrator/envd/client-proxy 等编排二进制、镜像配方、DB 迁移、/fc-kernels 与 /fc-busybox
#    firecracker-1.14：/fc-versions 下的 Firecracker，e2b-infra 依赖它；2026.30-79 之前的 e2b-infra 自带 Firecracker，不用装
#    mooncake、spdiag：KASandbox 的依赖；x86_64 没有 spdiag，去掉这一项即可
#    KASandbox 与 e2b-infra 都落地 /opt/e2b-infra/，下述命令均在该目录执行
dnf install ./KASandbox-*.aarch64.rpm ./mooncake-*.aarch64.rpm ./spdiag-*.aarch64.rpm   # x86_64 机器选择对应 x86_64 包
dnf install ./firecracker-1.14-*.aarch64.rpm ./e2b-infra-*.aarch64.rpm   # Android / StratoVirt 场景改装 e2b-infra-android-*.aarch64.rpm，见 2.4

# （可选）如需使用 StratoVirt 运行 Linux 沙箱，需配套 e2b-infra-android 变体（见 2.4），并在执行部署脚本前从 openEuler 24.03-LTS-SP3 update 源安装最新 stratovirt RPM
ARCH=$(uname -m)
BASE_URL="https://dl-cdn.openeuler.openatom.cn/openEuler-24.03-LTS-SP3/update/${ARCH}/Packages"
PKG=$(curl -fsSL "${BASE_URL}/" | grep -oE "stratovirt-[0-9][^\"']*\.${ARCH}\.rpm" | sort -V | tail -n 1)
dnf install -y "${BASE_URL}/${PKG}"

cd /opt/e2b-infra

# 2. 修改 .env：SERVER_IP 为本机 IP，DEPLOY_MODE=k8s
vi .env

# 3. 下载组件、安装并启动 KASandbox Master 节点组件
./build.sh --download
./build.sh --k8s <节点名> --install --start

# 4. 在已加入集群的 Worker 节点上部署 KASandbox 组件（可多个）
#    未指定 CNI 选项时沿用 Master .env 的 CNI 设置；需要时按 6.4 添加 --cni-subnets 参数
./deploy-worker.sh worker1 worker2

# 5. 按 6.5 手动安装并验证 Ingress Controller 后，配置 *.e2b.app 域名访问
./k8s-deploy.sh configure-domain

# 6. 按 7.1 手动准备 ubuntu:22.04-custom，再上传 Harbor（详见 7.2）
docker login <SERVER_IP>:30443 -u admin
docker tag ubuntu:22.04-custom <SERVER_IP>:30443/e2b-orchestration/ubuntu:22.04-custom
docker push <SERVER_IP>:30443/e2b-orchestration/ubuntu:22.04-custom

# 7. 安装 Python SDK（RPM 包不带 SDK；也可按 4.4.5 从源码安装）
python3 -m pip install e2b==2.50.0

# 8. 构建模板（--server-ip / --harbor-ip 与 .env 中 SERVER_IP 保持一致，
#    默认基于镜像 ubuntu:22.04-custom 构建，产出模板别名 ubuntu-22-04-custom-1）
python3 create_template.py --server-ip <SERVER_IP> --harbor-ip <SERVER_IP>

# 9. 创建沙箱（默认模板即上一步产出的 ubuntu-22-04-custom-1，可用 --template 指定其他别名）
python3 create_sandbox.py --server-ip <SERVER_IP>
```

> **说明**：上述两条快速路径省略了大量可选项（Harbor 协议、Mooncake、cri-multiplex、e2b-webhook 等），完整步骤见对应章节。执行 `--install` 前可先运行 `./check-env.sh` 检查前置条件。

### 2.4 安装 e2b-infra-android 变体（Android 与 StratoVirt 场景）

e2b-infra 源码构建会同时产出两个变体 RPM，两者包内文件结构完全一致，唯一差别是运行栈二进制是否打入了 Android/Windows 与 StratoVirt 编排体系补丁（当前 Android 沙箱以及使用 StratoVirt 运行 Linux 沙箱均需安装 `e2b-infra-android` 变体）：

| 变体 | 说明 |
|------|------|
| `e2b-infra-<版本>.<arch>.rpm` | 标准变体，未打 Android 相关补丁 |
| `e2b-infra-android-<版本>.<arch>.rpm` | Android 变体，额外打入 VMM 抽象 / StratoVirt backend、hostservice、Android 模板构建等补丁 |

同一节点按场景二选一安装，**不要把两个变体同时当作生效运行栈使用**。Android 变体的安装路径是 `/opt/e2b-infra-android/`。

KASandbox RPM 负责提供部署脚本与 cri-multiplex / e2b-webhook，两个变体通用；差别只在 e2b-infra 这一个包上。安装流程：

```bash
# 1. 安装 KASandbox（提供部署资产与 cri-multiplex / e2b-webhook）
dnf install ./KASandbox-*.aarch64.rpm ./mooncake-*.aarch64.rpm ./spdiag-*.aarch64.rpm
cd /opt/e2b-infra

# 2. 安装 e2b-infra-android 变体（替代标准 e2b-infra 包；若已装标准包先 rpm -e e2b-infra）
dnf install ./firecracker-1.14-*.aarch64.rpm ./e2b-infra-android-*.aarch64.rpm

# 3. rsync 桥接：部署资产（deploy 脚本、systemd unit、helm、nomad）固定引用 /opt/e2b-infra，
#    需要把 Android 变体运行栈同步到 /opt/e2b-infra/bin/ 后才生效
rsync -a /opt/e2b-infra-android/bin/ /opt/e2b-infra/bin/
chmod +x /opt/e2b-infra/bin/*.sh

# 4. 重启运行栈使新二进制生效
systemctl restart e2b-orchestrator cri-multiplex
```

> **说明**：
> - KASandbox 自 1.1.0 起合并为单一包，不再区分 Android 与非 Android，RPM 名也不再带 `.android` 后缀；Android 能力差异只由 e2b-infra 变体决定，与本包无关。
> - 从 Release 43 起，`/fc-*` 资产已随 e2b-infra 两个变体包安装（2026.30-79 起 `/fc-versions` 由它们依赖的 firecracker-1.14 安装），桥接时无需另行处理 firecracker 内核镜像。
> - 重装 / 升级 KASandbox RPM 会用包内自带配置覆盖 `/opt/e2b-infra/.env`，升级后请重新检查关键配置项（`SERVER_IP`、`DEPLOY_MODE`、`ENABLE_WEBHOOK`、`ORCHESTRATOR_TYPE`、`ORCHESTRATOR_STATIC_NODES`、Mooncake 相关地址等），再执行部署或重启服务。
> - 切回标准变体：`rpm -e e2b-infra-android`，再安装标准 `e2b-infra-*.rpm`（标准包直接落位 `/opt/e2b-infra/`），随后 `systemctl restart e2b-orchestrator cri-multiplex`。

---
---

## 3. 概述

### 3.1 核心概念

| 概念 | 说明 |
|------|------|
| **Sandbox（沙箱）** | 基于 Firecracker 的隔离微虚拟机，用于执行代码 |
| **Template（模板）** | 沙箱的镜像定义，基于 Dockerfile 构建 |
| **API Service** | 沙箱管理 API 入口（端口 3000） |
| **Client Proxy（edge）** | 沙箱连接代理（端口 3002），K8S 模式下对应 Service 名 `edge-api` |
| **Template Manager / Orchestrator** | 模板构建与沙箱生命周期管理（端口 5008），两名称指同一服务 |
| **Harbor** | 本地镜像仓库，存储沙箱镜像 |
| **PostgreSQL** | 元数据存储（团队、用户、模板、沙箱配额） |
| **e2b-webhook** | K8S 准入控制器，拦截沙箱 Pod 创建（可选） |
| **cri-multiplex** | CRI 多路复用器，让 K8S 原生调度 E2B 沙箱 Pod（可选） |

### 3.2 架构与端口一览

```
┌────────────────────────────────────────────────────────────┐
│ API Service (3000) ─ Client Proxy / edge (3002)             │
│        │                                                     │
│  Template Manager / Orchestrator (5008)                     │
│        │                                                     │
│  Nomad (4646) + Consul         ── Nomad 模式                 │
│  Kubernetes + containerd       ── K8S 模式                   │
│        │                                                     │
│  Firecracker 微VM ── envd (49983)  ── 沙箱内代理              │
└────────────────────────────────────────────────────────────┘
```

完整端口与地址清单见 [附录 B：组件端口与地址](#附录-b组件端口与地址)，此处仅列核心服务：

| 组件 | 端口 / 地址 | 说明 |
|------|-------------|------|
| API Service | 3000 | 沙箱管理 API 入口 |
| Client Proxy（edge） | 3002 | 沙箱连接代理，配合 `*.e2b.app` 域名使用 |
| Template Manager / Orchestrator | 5008 | 模板构建与沙箱生命周期管理 |
| Nomad | 4646 | 调度器（Nomad 模式），Web UI |
| Harbor | 2900（HTTP）/ 30443（HTTPS） | 镜像仓库，docker 登录、推送和拉取都用 30443 |
| cri-multiplex | `/run/cri-multiplex.sock` | CRI gRPC 多路复用（K8S 模式可选） |
| envd | 49983（沙箱内） | 沙箱内守护进程，供 SDK 操作沙箱 |
| Checkpoint API | 49984（逻辑路由端口） | 由宿主 orchestrator 处理，经沙箱域名访问，见 [8.5](#85-checkpoint-创建与恢复) |

### 3.3 目录结构

完整的源码目录树与部署目标目录树见 [附录 C：目录结构](#附录-c目录结构)。要点如下：

- 源码仓库 `deploy/` 含构建 / 部署脚本（`build.sh`、`k8s-deploy.sh`、`deploy-worker.sh` 等）、配置模板（`.env`）与 Nomad 任务定义（`nomad/`）。
- 通过 RPM（先 KASandbox、后 e2b-infra 及其依赖 firecracker-1.14）安装后落地到 `/opt/e2b-infra/`：脚本、`.env`、`helm/`、`nomad/`、`dep/` 来自 KASandbox，`bin/` 下的编排二进制与 Dockerfile 来自 e2b-infra。
- 所有环境变量统一在 `.env` 中配置，详见 [4.2 修改配置文件](#42-修改配置文件) 与 [附录 A：环境变量全览](#附录-a环境变量全览)。

---

## 4. 环境准备

### 4.1 系统要求

| 项目 | 要求 |
|------|------|
| 操作系统 | openEuler2403sp3/openEuler2403sp5 |
| 架构 | x86_64 / arm64 |
| 内存 | ≥ 16GB（推荐 32GB） |
| 磁盘 | ≥ 100GB，不支持机械盘 |
| 网络 | 可访问外网（下载依赖包时） |
| 网络后端 | 必须使用 `iptables-nft`（nf_tables 后端），禁用 `iptables-legacy` |

> **⚠️ 网络后端要求（iptables-nft）**：Firecracker 微VM 与 cri-multiplex 会通过 `iptables` 下发 DNAT / MASQUERADE / FORWARD 等转发规则；cri-multiplex 的孤儿规则清理则是用 `nft list ruleset` 读取并删除。如果主机 `iptables` 落在 legacy（xtables）后端，这些规则与 K8s 网络栈 / nftables 不互通，会导致 HostPort 端口转发、沙箱外网访问失败。因此**必须让 `iptables` 使用 nf_tables 后端（iptables-nft）**。
>
> 检查当前后端：
> ```bash
> iptables -V                 # 应显示 ... (nf_tables)；若显示 (legacy) 则是 legacy 后端
> alternatives --display iptables
> ```
>
> 切换为 nft 后端（openEuler / RHEL 系）：
> ```bash
> alternatives --set iptables  /usr/sbin/iptables-nft
> alternatives --set ip6tables /usr/sbin/ip6tables-nft
> # 同时确保 iptables-save / iptables-restore / ip6tables-save / ip6tables-restore 也指向 -nft 变体
> ```

> **提示**：安装前建议先运行 `./check-env.sh` 检查前置条件（支持 `--install` / `--start` 分别检查），任何 FAIL 项均会给出修复提示。

**安装 RPM 包（第一步）**

部署所有组件前，必须先安装以下**三个** RPM 包及其依赖，前两个共同铺满 `/opt/e2b-infra/`：

| 包 | 提供内容 | 安装顺序 |
|---|---|---|
| `KASandbox-*.rpm` | 部署脚本（`build.sh` / `deploy.sh` / `k8s-deploy.sh` 等）、`.env` 模板、`helm/`、`nomad/`、`dep/`、`cri-multiplex`、`e2b-webhook` | 先装 |
| `e2b-infra-*.rpm` | `api` / `orchestrator` / `envd` / `client-proxy` / `migrator` / `seed-db` / `fc-netns-exec` 等编排二进制、`bin/*.Dockerfile`、PostgreSQL 与 ClickHouse 迁移、`/fc-kernels`、`/fc-busybox` | 后装 |
| `firecracker-1.14-*.rpm` | `/fc-versions/v1.14.4/<arm64 或 amd64>/firecracker`，须为 1.14.4-7 或更新。是否需要安装见下表 | 与 e2b-infra 在同一条命令里安装 |

**下载位置**

所有包都从同一个构建目录下载，不要把不同目录的包混在一起安装。目录地址为 `http://121.36.84.172/dailybuild/<系统目录>/<日期目录>/EPOL/main/<aarch64 或 x86_64>/Packages/`，日期目录取最新的一个：

| 系统目录 | 其中 e2b-infra 的版本 | 要下载的包 |
|---|---|---|
| `EBS-openEuler-24.03-LTS-Next` | 2026.30-79 或更新 | `KASandbox`、`e2b-infra`、`firecracker-1.14`、`mooncake`、`spdiag`（仅 aarch64） |
| `EBS-openEuler-24.03-LTS-SP5` | 2026.30-64 | `KASandbox`、`e2b-infra`、`mooncake`、`spdiag`（仅 aarch64） |

- **是否需要 `firecracker-1.14`**：以 e2b-infra 的版本为准。2026.30-79 及以后需要安装，更早的版本自带 Firecracker，不需要安装。
- **不要选错包名**：同一目录里还有 `firecracker` 和 `firecracker-1.15`，这里只用 `firecracker-1.14`。
- **`umdk-urma-lib`**：aarch64 的 e2b-infra 还依赖这个包，它在 SP5 的 everything 源里，SP5 系统配好 everything 源后会自动安装。Next 的源里目前没有，需要临时加上 SP5 的 everything 源，见下面的命令。

**安装**

```bash
rpm -K ./*.rpm      # 核对签名，每个包都应显示 digests signatures OK
dnf install ./KASandbox-*.rpm ./mooncake-*.rpm ./spdiag-*.rpm      # x86_64 去掉 spdiag
dnf install ./firecracker-1.14-*.rpm ./e2b-infra-*.rpm             # e2b-infra 早于 2026.30-79 时去掉 firecracker-1.14

# 仅 Next 的 aarch64 系统：第二条命令改用下面这条，从 SP5 的 everything 源补上 umdk-urma-lib
dnf install --repofrompath=sp5,http://121.36.84.172/dailybuild/EBS-openEuler-24.03-LTS-SP5/<日期目录>/everything/aarch64/ \
    --setopt=sp5.gpgcheck=1 --setopt=sp5.gpgkey=file:///etc/pki/rpm-gpg/RPM-GPG-KEY-openEuler \
    ./firecracker-1.14-*.rpm ./e2b-infra-*.rpm

# 后续所有命令均在 /opt/e2b-infra/ 下执行
cd /opt/e2b-infra
```

安装后核对 Firecracker 是否就位：

```bash
rpm -q KASandbox e2b-infra firecracker-1.14
/opt/e2b-infra/bin/firecracker --version      # 应输出 Firecracker v1.14.4
```

`--version` 这条命令提示找不到文件时，说明装的 `firecracker-1.14` 版本过旧，处理方法见 [11.8](#118-升级-e2b-infra-后找不到-firecracker)。

> **为什么顺序不能反**：KASandbox 只铺脚本与 `cri-multiplex` / `e2b-webhook`，`bin/` 里的编排二进制由 e2b-infra 填入；e2b-infra 的 `%pre` 还会先删掉旧版 KASandbox 留在 `/opt/e2b-infra/bin/migrations` 的重复迁移（与 2026.30 自带的 `volumes`、`env deleted_at` 迁移冲突，会让 db-migrator 失败）。先装 e2b-infra 再装 KASandbox，这次清理就不会发生。
>
> **只装 KASandbox 会怎样**：`bin/` 里没有 `orchestrator` / `api` / `envd`，`./build.sh --install` 复制 `/usr/bin/orchestrator` 会失败，`deploy.sh` 也没有 `bin/*.Dockerfile` 可构建，集群起不来。
>
> **Firecracker 单独成包**：e2b-infra 从 2026.30-79 起不再自带 Firecracker，改为依赖 `firecracker-1.14`，`bin/firecracker` 和 `/fc-versions/v1.14.4_optimized` 只是指向它的链接。从更早的 e2b-infra 升级时，两个包要放在同一条命令里，分开安装会因文件冲突或缺少依赖而失败。升级步骤和对沙箱的影响见 [10.9.5](#1095-升级-e2b-infra-的影响与步骤)。
>
> **鲲鹏 950 等支持硬件脏页跟踪的机器**：原来使用 `v1.14.4_optimized` 的节点换用 `firecracker-1.14` 后，会默认打开脏页跟踪，沙箱创建和恢复变慢。不需要增量 checkpoint 时，把 `FC_DIRTY_TRACKING` 设为 `off` 即可保持原来的行为：
>
> - `ORCHESTRATOR_TYPE=systemd`：在 `.env` 中加 `export FC_DIRTY_TRACKING=off`，再重启 `e2b-orchestrator`。
> - `ORCHESTRATOR_TYPE=nomad`（raw_exec）：`.env` 里的这一行不会传给 orchestrator，须在 `nomad/template-manager.hcl` 的 `env` 块中加 `FC_DIRTY_TRACKING = "off"`，再重新部署 template-manager。
>
> Android / StratoVirt 场景把 e2b-infra 换成 `e2b-infra-android-*.rpm`，并需要 rsync 桥接，见 [2.4](#24-安装-e2b-infra-android-变体android-与-stratovirt-场景)。

### 4.2 修改配置文件

编辑 `.env`，将 `SERVER_IP` 修改为本机 IP 地址：

```bash
vi .env
```

```bash
# 必须修改
export SERVER_IP="10.10.10.10"    # 改为本机 IP

# 部署模式选择
export DEPLOY_MODE=nomad          # nomad 或 k8s
```

`.env` 默认由 systemd 管理 orchestrator（`ORCHESTRATOR_TYPE=systemd`），API 按 `ORCHESTRATOR_STATIC_NODES` 查找 orchestrator 节点：

- Nomad 单机：可以留空，部署脚本自动使用“本机节点名=SERVER_IP”。KASandbox 1.1.6 及更早版本没有这个处理，留空时 `./build.sh --start` 会报错退出，需要填写 `export ORCHESTRATOR_STATIC_NODES="$(hostname -s)=$SERVER_IP"`。
- Nomad 多节点与 K8S：必须填写完整清单，见 [4.7](#47-orchestrator-承载方式可选)。

> 资源配额在 Nomad 与 K8S 两种模式下均生效（Nomad 任务资源限制 / K8S Deployment `resources`）。

可选：按机器规格调整 API 与 Template Manager 的资源配额（`RESOURCES` 为初始分配值，`LIMITS` 为上限，默认值按 32GB 内存 / 高核数机器设计）：

```bash
# API 服务（CPU 单位：K8S 为毫核 m，Nomad 为 MHz，20000m = 20 核）
export API_RESOURCES_CPU_COUNT=20000           # 初始 CPU 20 核
export API_RESOURCES_MEMORY_MB=20480           # 初始内存 20GB
export API_LIMITS_CPU_COUNT=20000              # CPU 上限 20 核
export API_LIMITS_MEMORY_MB=40960              # 内存上限 40GB

# Template Manager（2048m ≈ 2 核）
export TEMPLATE_MANAGER_RESOURCES_CPU_COUNT=2048        # 初始 CPU ≈2 核
export TEMPLATE_MANAGER_RESOURCES_MEMORY_MB=8192        # 初始内存 8GB
export TEMPLATE_MANAGER_LIMITS_CPU_COUNT=2048           # CPU 上限 ≈2 核
export TEMPLATE_MANAGER_LIMITS_MEMORY_MB=8192           # 内存上限 8GB
```

### 4.3 关闭 SELinux

```bash
setenforce 0
```

### 4.4 组件下载

> **重要**：安装前**必须**先下载好所有组件包，否则 `--install` 会失败。

#### 4.4.1 自动下载（推荐）

```bash
./build.sh --download
```

自动下载所有必需组件到 `dep/` 目录，包括二进制包、Docker 镜像、Python 依赖等。

#### 4.4.2 手动下载（二进制组件）

如网络受限，可手动下载以下组件到 `dep/` 目录。

**Nomad 模式组件**

| 组件 | 版本 | x86_64 下载地址 | arm64 下载地址 |
|------|------|----------------|---------------|
| Docker | 25.0.5 | https://download.docker.com/linux/static/stable/x86_64/docker-25.0.5.tgz | https://download.docker.com/linux/static/stable/aarch64/docker-25.0.5.tgz |
| Docker Compose | 2.40.2 | https://github.com/docker/compose/releases/download/v2.40.2/docker-compose-linux-x86_64 | https://github.com/docker/compose/releases/download/v2.40.2/docker-compose-linux-aarch64 |
| Nomad | 1.10.4 | https://releases.hashicorp.com/nomad/1.10.4/nomad_1.10.4_linux_amd64.zip | https://releases.hashicorp.com/nomad/1.10.4/nomad_1.10.4_linux_arm64.zip |
| Consul | 1.21.4 | https://releases.hashicorp.com/consul/1.21.4/consul_1.21.4_linux_amd64.zip | https://releases.hashicorp.com/consul/1.21.4/consul_1.21.4_linux_arm64.zip |
| Harbor | 2.13.0 | https://github.com/goharbor/harbor/releases/download/v2.13.0/harbor-offline-installer-v2.13.0.tgz | https://github.com/wise2c-devops/build-harbor-aarch64/releases/download/v2.13.0/harbor-offline-installer-aarch64-v2.13.0.tgz |

**K8S 模式额外组件**

K8S 模式包含 Nomad 模式的全部组件（除 Docker / Docker Compose 外），额外需要：

| 组件 | 说明 | 安装方式 |
|------|------|----------|
| Kubernetes | 已就绪的集群、节点 kubelet 与部署机器上的 kubectl | 用户自行安装并配置，本文不提供集群安装步骤 |
| Nginx Ingress Controller | Ingress 路由控制器 | 用户手动安装并验证就绪，部署脚本不安装（见 [6.5 配置域名访问](#65-配置域名访问)） |
| containerd | 容器运行时 | 用户在安装 Kubernetes 时自行准备并配置 |
| nerdctl | containerd CLI | 替代 Docker 命令 |
| helm | K8S 包管理器 | 用于卸载 e2b-api |

> **注意**：Kubernetes、containerd、集群 CNI 和 kubectl 需由用户在运行 KASandbox 部署脚本前自行安装配置。使用域名访问前，Ingress Controller 也需由用户手动安装并验证就绪，见 [6.5 配置域名访问](#65-配置域名访问)。

#### 4.4.3 容器镜像

以下镜像从华为云 SWR 镜像仓库拉取，部署时自动处理：

| 架构 | 镜像 | 本地标签 | 模式 | 下载地址 |
|------|------|----------|------|----------|
| x86_64 | Redis | redis:7.4.4-alpine | 通用 | swr.cn-north-4.myhuaweicloud.com/ddn-k8s/docker.io/redis:7.4.4-alpine |
| x86_64 | Debian | debian:bookworm-slim | 通用 | swr.cn-north-4.myhuaweicloud.com/ddn-k8s/docker.io/library/debian:bookworm-slim |
| x86_64 | PostgreSQL | postgres:latest | 通用 | swr.cn-north-4.myhuaweicloud.com/ddn-k8s/docker.io/postgres:latest |
| arm64 | Redis | redis:7.4.4-alpine | 通用 | swr.cn-north-4.myhuaweicloud.com/ddn-k8s/docker.io/redis:7.4.4-alpine-linuxarm64 |
| arm64 | Debian | debian:bookworm-slim | 通用 | swr.cn-north-4.myhuaweicloud.com/ddn-k8s/docker.io/library/debian:bookworm-slim-linuxarm64 |
| arm64 | PostgreSQL | postgres:latest | 通用 | swr.cn-north-4.myhuaweicloud.com/ddn-k8s/docker.io/postgres:latest-linuxarm64 |
| arm64 | BusyBox | busybox:latest | K8S | swr.cn-north-4.myhuaweicloud.com/ddn-k8s/docker.io/library/busybox:latest-linuxarm64 |
| arm64 | Ubuntu | ubuntu:24.04 | K8S | swr.cn-north-4.myhuaweicloud.com/ddn-k8s/docker.io/ubuntu:24.04-linuxarm64 |

**e2b-webhook 镜像（K8S 模式可选）**

仅当 K8S 模式下启用 webhook（`ENABLE_WEBHOOK=true`）时需要。e2b-webhook 镜像**不再单独下载**，由 `./build.sh -i` 基于本地源码（`e2b-webhook/` 目录）与其他组件镜像一并构建：

```bash
./build.sh       # 编译 bin/e2b-webhook（含其他组件二进制）
./build.sh -i    # 构建 e2b-webhook 镜像
```

> **说明**：
> - 镜像在源码树内构建，无需访问外部仓库。
> - 部署时由 `deploy.sh` 推送到 Harbor，详见 [6.8 可选组件：e2b-webhook](#68-可选组件e2b-webhook)。

#### 4.4.4 Python 与系统依赖

**Python 依赖**

| 包 | 版本 | 安装命令 | 用途 |
|-----|------|----------|------|
| e2b | PyPI 2.50.0（已验证） | `python3 -m pip install e2b==2.50.0` | 创建、暂停、恢复沙箱等标准操作，构建模板 |
| e2b | 本仓 `py-sdk/`（源码） | 按 [4.4.5](#445-python-sdk-源码安装) 源码安装 | 标准操作，另有 [8.5](#85-checkpoint-创建与恢复) 的 checkpoint 接口 |

两者选一个安装。RPM 包不带 SDK。

**系统依赖**

| 包 | 用途 | 安装命令 |
|----|------|----------|
| curl | HTTP 请求 | `yum install -y curl` |
| unzip | 解压 zip | `yum install -y unzip` |
| jq | JSON 处理 | `yum install -y jq` |
| tar | 解压 tar | `yum install -y tar` |
| rsync | 文件同步 | `yum install -y rsync` |
| dnsmasq | DNS 服务 | `yum install -y dnsmasq` |
| openssl | SSL 证书 | `yum install -y openssl` |
| python3 / pip | E2B SDK | `yum install -y python3 python3-pip` |
| socat | 端口转发 | `yum install -y socat` |
| websocat | WebSocket 代理（沙箱内 SSH 连接） | 本工具不提供下载，需自行获取与架构相符的静态可执行文件（musl 版本），见 7.1 制作沙箱镜像 |

#### 4.4.5 Python SDK 源码安装

本仓的 `py-sdk/` 提供同步 `Sandbox`、异步 `AsyncSandbox` 与模板构建接口，要求 Python 3.10 及以上、低于 4.0（`pyproject.toml` 声明 `^3.10`）。以下命令均在仓库根目录执行。

**虚拟环境安装（推荐）**——改动 `py-sdk/` 源码即时生效：

```bash
python3 -m venv ~/.venvs/kasandbox-sdk
source ~/.venvs/kasandbox-sdk/bin/activate
python -m pip install -e ./py-sdk
python -m pip check
```

**全局安装**——免 venv，多用户 / 脚本 / systemd 服务共用（需 `sudo`）：

```bash
sudo python3 -m pip install ./py-sdk
# 报 `externally-managed-environment`（PEP 668）时改用：
sudo python3 -m pip install --break-system-packages ./py-sdk
```

全局安装会占用系统 site-packages、可能与 `python3-*` RPM 包或其它 pip 安装互相覆盖，多版本 / 隔离场景仍用 venv。

**验证**（不连服务端）：

```bash
python -c "import e2b; print(e2b.__file__)"   # 开发安装应指向 py-sdk/e2b/__init__.py
```

**离线分发**：构建 wheel 后在目标机安装：

```bash
bash py-sdk/scripts/build-wheel.sh            # 产物 py-sdk/dist/
python -m pip install py-sdk/dist/e2b-*.whl  # 仍需满足运行依赖
```

安装时 pip 会按 `pyproject.toml` 拉取运行依赖并经隔离环境装 `poetry-core`，无需预装 Poetry；离线需自备依赖。完成安装后配置认证信息，按 [8.1 SDK 创建](#81-方式一sdk-创建) 使用。

### 4.5 Mooncake 配置（可选）

Mooncake 是分布式内存语义层组件，用于加速跨节点内存共享。**仅当 `STORAGE_PROVIDER=MooncakeBucket` 时需要配置**，其他存储后端可跳过本节。

```bash
export STORAGE_PROVIDER=MooncakeBucket
```

**必须配置**

| 变量 | 说明 | 示例 |
|------|------|------|
| `MOONCAKE_MASTER_ADDR` | 集群 Master 地址（固定节点） | `141.61.17.196:50055` |
| `MOONCAKE_METADATA_SERVER` | 元数据服务地址（固定节点） | `http://141.61.17.196:8015` |

> 外部客户端直连上传的完整配置、验证与排错流程见

> 层文件（`COPY`）上传端点由 `MOONCAKE_LOCAL_HOSTNAME`（节点 IP）与 `GRPC_PORT`（template-manager 端口）自动拼接，客户端直连 template-manager 的 HTTP 通道（与 gRPC 同端口），无需单独配置。

**自动获取（无需手动配置）**

以下变量自动获取节点 IP；systemd 多网卡场景可通过 `.env` 中的 `NODE_LOCAL_IP` 指定地址：

| 变量 | Nomad raw_exec | systemd（K8S / Nomad） |
|------|-----------|----------|
| `MOONCAKE_LOCAL_HOSTNAME` | `$${attr.unique.network.ip-address}` | `orchestrator-run.sh` 解析本机 IP |
| `MC_TCP_BIND_ADDRESS` | `$${attr.unique.network.ip-address}` | `orchestrator-run.sh` 解析本机 IP |

**可选配置**

| 变量 | 说明 | 默认值 |
|------|------|--------|
| `GLOG_logtostderr` | 日志输出到 stderr | `1` |
| `MOONCAKE_LOCAL_BUFFER_SIZE` | 本地缓冲区大小 | `536870912`（512MB） |
| `MOONCAKE_GLOBAL_SEGMENT_SIZE` | 全局段大小 | `0` |
| `MOONCAKE_PROTOCOL` | 传输协议 | `ub` |
| `MC_URMA_TRANS_MODE` | URMA 传输模式 | `RM` |
| `MOONCAKE_DEVICE_NAME` | 设备名 | `bonding_dev_0` |
| `MC_LOG_ENABLE` | 启用日志 | `1` |
| `MC_LOG_DIR` | 日志目录 | `/var/log/mooncake` |
| `MC_LOG_LEVEL` | 日志级别 | `TRACE` |
| `MC_STORE_LOCAL_HOT_CACHE_USE_SHM` | 热缓存使用共享内存 | `0` |
| `MC_STORE_LOCAL_HOT_BLOCK_SIZE` | 热缓存块大小 | `67108864`（64MB） |
| `MC_STORE_LOCAL_HOT_ADMISSION_THRESHOLD` | 热缓存准入阈值 | `1` |
| `MC_SLICE_SIZE` | 分片大小 | `1048576`（1MB） |
| `MC_WORKERS_PER_CTX` | 每上下文工作线程数 | `8` |
| `MC_MAX_WR` | 最大写并发 | `4` |
| `MC_URMA_BONDING_MULTIPATH_ENABLE` | URMA bonding 多路径传输开关 | `on` |
| `MC_UB_NUMA_AFFINITY_ENABLE` | UB NUMA 亲和开关 | `on` |
| `MOONCAKE_UPLOAD_SIGNING_SECRET` | 上传 URL 的 HMAC 密钥；默认进程内随机生成，多副本共用同一入口时必须显式配置且各节点一致 | 空（随机生成） |
| `MOONCAKE_UPLOAD_MAX_BYTES` | 单次上传体积上限（字节） | `10737418240`（10GiB） |

**配置示例**

```bash
# 编辑 .env，修改 Master 地址和元数据服务地址
vi .env

# --- Mooncake ---
export MOONCAKE_MASTER_ADDR="10.10.10.10:50055"             # 改为 Master 节点 IP
export MOONCAKE_METADATA_SERVER="http://10.10.10.10:8015"   # 改为元数据服务地址
export MOONCAKE_UPLOAD_PUBLIC_ENDPOINT="http://$SERVER_IP:5008"  # 须为客户端可达的 template-manager 地址，端口同 TEMPLATE_MANAGER_PORT
```

> **注意**：`MOONCAKE_LOCAL_HOSTNAME` 和 `MC_TCP_BIND_ADDRESS` 在 Nomad raw_exec 下通过 Nomad 属性获取节点 IP；systemd 下由 wrapper 获取本机 IP，并允许 `.env` 显式覆盖。

> **注意**：层文件上传 URL 由 `MOONCAKE_LOCAL_HOSTNAME`（节点 IP）与 `GRPC_PORT`（template-manager 端口）自动拼接后返回给 `e2b` CLI，由 CLI 直接请求，因此该节点地址必须是 CLI 所在机器可达的。构建节点池为多节点时，每个节点会签出各自可达的地址，无需额外配置；仅当多节点共用同一入口时才需显式配置各节点一致的 `MOONCAKE_UPLOAD_SIGNING_SECRET`。

#### 4.5.1 Orchestrator 宿主机运行依赖

Orchestrator 仅支持宿主机运行。启用 Mooncake 时，每个运行 orchestrator 的节点都需安装与编排二进制匹配的 Mooncake、spdiag 及 UMDK/URMA 依赖，不能仅把 RPM 复制到 `bin/` 目录。

```bash
# RPM 包下载地址（KASandbox 及 mooncake / spdiag 依赖包均在 Releases 页面发布）：
#   https://gitcode.com/src-openeuler/KASandbox/releases

# 示例：包名与版本以实际获取的为准（aarch64 / x86_64 与部署架构一致）
dnf install ./mooncake-*.rpm ./spdiag-*.rpm
ldconfig
ldd /opt/e2b-infra/bin/orchestrator | grep 'not found' # 正常时无输出

```

> **注意**：
> - RPM 的架构、系统版本和库版本需与 e2b-infra 编排二进制编译时链接的 Mooncake/spdiag 库匹配，UMDK/URMA 版本以对应发布包依赖为准；缺少库或版本不匹配会导致宿主机上的 orchestrator 启动失败。
> - 启动服务前确认 `ldd` 没有缺失库，尤其是 `libmooncake_store.so` 与 `libspdiag.so`；systemd 日志可通过 `journalctl -u e2b-orchestrator` 查看。

### 4.6 组件开关（可选）

PostgreSQL / Redis / edge（Client Proxy）三个组件支持按需裁剪，通过 `.env` 中的开关控制：

| 变量 | 默认值 | 关闭后的行为 |
|------|--------|--------------|
| `ENABLE_POSTGRES` | `true` | 不部署内置 PostgreSQL，改用外部实例（`POSTGRES_CONNECTION_STRING` 指向外部地址；K8S 模式另需将 `POSTGRES_URL` 改为外部实例地址） |
| `ENABLE_REDIS` | `true` | 不部署内置 Redis：`REDIS_ENDPOINT` 自动置空，API 降级为内存模式运行；`SANDBOX_STORAGE_BACKEND` 强制降级为 `memory` |
| `ENABLE_EDGE` | `true` | 不部署 edge（Client Proxy）：沙箱域名路由（`*.e2b.app`）不可用，SDK 通过域名连接沙箱受影响，API 直连（创建/管理沙箱）不受影响 |
| `ENABLE_API` | `true` | 不部署内置 api（仅 K8S 模式）：API 由外部承载；注意 edge（`api.e2b.svc` 上游）与 e2b-webhook 依赖内置 api Service，关闭 api 时需一并关闭 edge 或自行处理依赖 |

```bash
# .env 示例
export ENABLE_POSTGRES=true
export ENABLE_REDIS=true
export ENABLE_EDGE=true
export ENABLE_API=true
```

> **说明**：三个开关均为固定赋值，如需关闭某组件请直接改为 `false`（source `.env` 时会覆盖外部环境变量）。

关闭后部署脚本自动完成联动裁剪：

| 开关 | Nomad 模式 | K8S 模式 |
|------|-----------|----------|
| `ENABLE_POSTGRES=false` | 不启动 postgres 容器 | Helm 不渲染 postgres 资源，不注入 postgresUrl、不创建 wait-postgres initContainer，不打 postgres 节点标签 |
| `ENABLE_REDIS=false` | 不提交 redis job，跳过 redis 镜像拉取/推送 | Helm 不渲染 redis 资源，不注入 `REDIS_URL`，不创建 wait-redis initContainer |
| `ENABLE_EDGE=false` | 不提交 edge job | Helm 不渲染 edge Deployment 与 edge-api Service；`./k8s-deploy.sh configure-domain` 整体跳过（CoreDNS rewrite 与 wildcard Ingress 均指向 edge-api） |
| `ENABLE_API=false` | —（仅 K8S 模式生效） | Helm 不渲染 api Deployment 与 api Service |

### 4.7 Orchestrator 承载方式（可选）

Orchestrator（与 Template Manager 同一二进制）仅支持宿主机进程，通过 `.env` 的 `ORCHESTRATOR_TYPE` 选择管理方式。K8S 模式只支持 systemd，Nomad 模式也可使用 raw_exec Job：

| 取值 | 承载方式 | API 节点发现 |
|------|----------|--------------|
| `nomad`（Nomad 模式默认） | Nomad system job（raw_exec） | Nomad Nodes API |
| `systemd` | 节点 `e2b-orchestrator.service` 直跑二进制 | StaticDiscovery（静态清单 + gRPC 探活） |

```bash
# .env 示例：启用 systemd 承载
export ORCHESTRATOR_TYPE=systemd
# API 静态发现清单（systemd 模式必填）：
# 格式 "nodeName1=InternalIP1,nodeName2=InternalIP2"，key 必须与 orchestrator 的 NODE_ID 一致
export ORCHESTRATOR_STATIC_NODES="node1=10.0.0.11,node2=10.0.0.12"
```

Nomad 单机可以留空，部署脚本自动使用“本机节点名=SERVER_IP”（设置了 `NODE_ID` 时以它为节点名）。其他情况需要填写清单，例如 `export ORCHESTRATOR_STATIC_NODES="nomad-node1=$SERVER_IP"`；先设置实际 `SERVER_IP`，并将 `nomad-node1` 替换为该节点的 `NODE_ID`：

- Nomad 模式：未显式设置 `NODE_ID` 时，wrapper 查询本机 Nomad agent `/v1/agent/self` 的 `.config.NodeName`（不是 `.config.Name`），并携带配置的 `NOMAD_ACL_TOKEN`。可用下面的命令确认节点名。查询失败时回退到 `hostname -s` 并在服务日志中告警；此时清单 key 也须与回退值一致。
- K8s 模式：使用 K8s Node 名。wrapper 默认使用 `hostname`；若 kubelet 配置了 `--hostname-override` 等导致两者不同，须在该节点 `.env` 中显式设置 `NODE_ID`。
- 两种模式均以节点 `.env` 中显式配置的 `NODE_ID` 为最高优先级，静态清单 key 应使用这个值。

```bash
curl -fsS -H "X-Nomad-Token: ${NOMAD_ACL_TOKEN:-}" \
  "${NOMAD_ADDR:-http://127.0.0.1:4646}/v1/agent/self" | jq -r '.config.NodeName'
```

要点：

- 仓库 `.env` 预置 `systemd`。未设置该变量时，K8S 默认 `systemd`，Nomad 默认 `nomad`（raw_exec）；旧值 `k8s` 已移除，部署启动即校验并报错。
- `DEPLOY_MODE` 与 `ORCHESTRATOR_TYPE` 组合仅支持 `k8s:systemd`、`nomad:nomad`、`nomad:systemd`。
- systemd 模式由 `build.sh` 在节点安装并启动 `e2b-orchestrator.service`（崩溃自动拉起、日志进 journald）。停止或重启该服务时，本节点不再接收新沙箱，并最多等待 10 分钟让正在运行的沙箱结束，到时仍在运行的沙箱会被终止，见 [10.9.5](#1095-升级-e2b-infra-的影响与步骤)；Nomad 不提交 template-manager job。K8S Chart 不再包含 orchestrator 工作负载。
- systemd 模式下，K8S 部署 API 前必须配置 `ORCHESTRATOR_STATIC_NODES`，空值或仅空白会在构建、推送镜像及提交部署资源前报错退出。仅构建镜像、生成 API Key 或独立部署 webhook 不要求清单；K8s 的 `ENABLE_API=false` 不部署内置 API，也不要求填写（Nomad 的 API 不受此开关控制）。清单即节点真相，新增/下线节点后需手动更新该项并重跑 `./build.sh --deploy`。StaticDiscovery 默认周期 gRPC 探活（连续 2 次失败摘除、1 次成功加回，周期可通过 API 侧 `E2B_STATIC_DISCOVERY_INTERVAL` 调整；`E2B_STATIC_DISCOVERY_HEALTHCHECK=false` 时退化为纯静态模式不探活）。

### 4.8 模板存储压缩配置（可选）

平台支持对上传到存储后端的模板和沙箱快照（`memfile` 与 `rootfs.ext4`）按 2 MiB 分帧压缩，读取时按需透明解压并写入节点本地缓存，适用于平台支持的各类存储后端（如 `MinioBucket`、`MooncakeBucket`、`Local`）。压缩通过 `.env` 中的以下三个变量控制：

| 变量 | 说明 | 可选值 | 默认值 |
|------|------|--------|--------|
| `COMPRESS_ENABLED` | 是否开启模板与快照存储压缩 | `true` / `false`（严格布尔值，填写 `yes`、`on` 等非法值会导致 `orchestrator` 启动解析失败退出） | `false` |
| `COMPRESS_TYPE` | 压缩算法 | `lz4`（推荐，吞吐高、构建与快照延迟开销低，典型镜像体积可压缩至约 40%–50%）或 `zstd`（压缩率更高，可压缩至约 30%，但快照落盘 CPU 与内存开销更大）；**区分大小写**，写成其他值或留空会静默按不压缩处理 | `lz4` |
| `COMPRESS_LEVEL` | 压缩档位（整数；仅 `zstd` 生效，`lz4` 忽略取值，但非整数会导致 `orchestrator` 启动解析失败退出） | `1`–`4`（推荐 `2` 或 `3`）；`zstd` 模式下**必须显式设置**为 `1`–`4`，留空/未设置（进程默认 `0`）、`≤ 0` 或 `> 4` 都会导致上传全部失败 | `2`（`.env` 预置） |

```bash
# .env 示例：开启 lz4 压缩（推荐）
export COMPRESS_ENABLED=true
export COMPRESS_TYPE=lz4
export COMPRESS_LEVEL=2

# 如需更高压缩率，可切换为 zstd（档位 1-4）
# export COMPRESS_TYPE=zstd
# export COMPRESS_LEVEL=3
```

**部署后开启或切换压缩**：

1. 修改配置前确认**所有运行 `orchestrator` / `template-manager` 的节点**上都没有运行中的沙箱（暂停状态的沙箱可保留），若刚做过批量暂停，等待后台快照上传完成后再重启：

```bash
pgrep -c firecracker        # 输出应为 0
```

2. 修改 `/opt/e2b-infra/.env` 中的 `COMPRESS_*` 变量，再按当前承载方式使配置生效：

| 部署与承载方式 | 生效命令（在 `/opt/e2b-infra` 下执行） |
|----------------|----------------------------------------|
| `ORCHESTRATOR_TYPE=systemd`（K8S / Nomad 均适用） | `systemctl restart e2b-orchestrator`（`orchestrator-run.sh` 启动时自动重读本机 `.env`，无需重跑部署脚本；多节点部署需在每个运行该服务的节点同步修改 `.env` 并重启） |
| Nomad（`ORCHESTRATOR_TYPE=nomad`） | `bash deploy.sh --type nomad` |

3. 服务重启就绪后（约等待 1–2 分钟待 API 重新发现节点），可在运行 `orchestrator` / `template-manager` 的节点上确认进程已读取新配置：

```bash
pid=$(pgrep -x orchestrator | head -1)
[ -n "$pid" ] || pid=$(pgrep -x template-manage | head -1)
tr '\0' '\n' < "/proc/${pid}/environ" | grep '^COMPRESS_'
```

开启后新构建模板或暂停沙箱时，存储后端中对应 build 目录下会生成带压缩后缀的对象（如 `memfile.lz4`、`rootfs.ext4.lz4` 或 `.zstd`）。

要点：

- 压缩配置仅对开启或切换之后**新上传**的模板和快照生效，不会重压历史对象；同一条模板或快照链支持不同压缩格式（不压缩、`lz4`、`zstd`）的层混用，读取时自动透明解压。
- 开启压缩并写入压缩对象后，不可将服务回退到不支持压缩的旧版本。
- 全 0 区域在原始格式下本身不占用存储空间，随机或已压缩数据的压缩率有限，评估压缩效果以常规系统或业务镜像为准。
- 多节点部署时，`template-manager` 与各 `orchestrator` 节点的压缩配置应保持一致。

### 4.9 关闭大页内存（可选）

宿主机未预留 HugeTLB 大页，或希望使用普通内存页构建模板和运行沙箱时，应在构建模板前关闭大页。本节中的大页指 Firecracker 的 2 MiB HugeTLB 内存，不是透明大页（THP）；关闭 THP 不能代替本节配置。

API 与构建端的编排二进制均需支持 `E2B_USE_HUGE_PAGES`。

#### 4.9.1 配置位置与优先级

| 配置位置 | 作用 | 关闭大页时的处理 |
|----------|------|----------------|
| `/opt/e2b-infra/.env` | 部署配置来源 | 将 `E2B_USE_HUGE_PAGES` 明确设为 `false` |
| API 进程环境 | 决定模板构建请求、沙箱创建请求及 `/sandboxes/transform` 返回的大页参数 | 确认实际注入 `E2B_USE_HUGE_PAGES=false`，重新部署 API |
| Template Manager 构建进程环境 | 决定构建 VM 和模板内存文件的页大小 | 在所有构建节点同步注入 `E2B_USE_HUGE_PAGES=false`，按承载方式重启或重新部署 |
| 宿主机大页池 | 预留物理内存，与 VM 是否使用大页分别配置 | 仅关闭 VM 大页时可以保留；如需释放预留内存，按 [4.9.4](#494-可选释放宿主机预留大页) 单独处理 |

优先级与生效范围：

- **进程环境中的有效布尔值优先于 Firecracker 版本判断**：`false` 强制关闭，`true` 强制开启；未设置、留空或非法值则退回版本判断，支持大页的版本（通常为 1.7 及以上）仍可能开启。关闭时使用字面值 `false`，不要写 `off`、`no` 或留空。
- `.env` 中是固定赋值。部署脚本或 systemd wrapper 加载它时会覆盖同名外部环境变量，因此应直接修改 `.env` 中原有的配置行，而不是只在当前终端执行 `export`。
- 修改文件不会改变已运行进程的环境；API 和构建端需分别使配置生效。**只修改 API 或只修改构建端都不足以保持模板与沙箱配置一致**。
- 已运行沙箱、已有模板和内存快照不会自动转换为普通页。切换之后需重新构建模板，不能仅修改请求参数来转换旧模板；直接调用 orchestrator/CRI 接口的客户端也需使用与新模板一致的大页参数。

#### 4.9.2 修改配置并使服务生效

已有部署先停止提交新构建，等待现有构建、运行中的沙箱及后台快照上传完成，再重启相关服务。在部署机器及每个构建节点的 `/opt/e2b-infra/.env` 中修改原有配置行：

```bash
export E2B_USE_HUGE_PAGES=false
```

**Kubernetes 部署 API**：随包 `helm/values-template.yaml` 的 `useHugePages` 会传入 API Pod。修改 `.env` 后重新部署，并等待 API 就绪：

```bash
cd /opt/e2b-infra
bash deploy.sh --type k8s
kubectl -n e2b rollout status deployment/api
```

若直接用 Helm 管理 Chart，也可在持久化的 values 文件中设置 `useHugePages: "false"`，升级同一 release；随后用部署脚本重新生成 values 时仍以 `.env` 为准。关闭内置 API（`ENABLE_API=false`）的部署，需在外部 API 的启动配置中设置同名环境变量。

**systemd 承载构建端（Kubernetes / Nomad 均适用）**：`orchestrator-run.sh` 启动时读取本机 `.env`，在每个构建节点执行：

```bash
systemctl restart e2b-orchestrator
systemctl is-active e2b-orchestrator
```

只重启 API 不会重启此宿主机服务；只重启宿主机服务也不会更新 API 容器的环境。

**Nomad 部署 API 或 raw_exec 构建端**：`deploy.sh` 的渲染变量列表已包含 `E2B_USE_HUGE_PAGES`，`nomad/api.hcl` 和 `nomad/template-manager.hcl` 会将它注入各自的 `task "start"`。修改 `.env` 后重新渲染并提交 Job：

```bash
cd /opt/e2b-infra
bash deploy.sh --type nomad
nomad job status api
# 仅 ORCHESTRATOR_TYPE=nomad 时检查此 Job
nomad job status template-manager
```

`ORCHESTRATOR_TYPE=nomad` 时构建端由 raw_exec Job 承载，重新提交 Job 会更新其环境；`ORCHESTRATOR_TYPE=systemd` 时不提交该 Job，构建端仍需按上文修改本机 `.env` 并重启服务。

在 `rendered/api.hcl` 以及适用时的 `rendered/template-manager.hcl` 中，确认最终为 `E2B_USE_HUGE_PAGES = "false"`，而不是未替换的 `${E2B_USE_HUGE_PAGES}`。不要只编辑 `rendered/` 文件，下次部署会覆盖它们。

#### 4.9.3 重新构建模板

API 与构建端都确认生效后，按 [7.3 构建模板](#73-构建模板) 从原始镜像重新构建模板，并使用新 build 创建沙箱。不要以旧的大页模板为父模板，也不要用旧内存快照恢复来验证普通页模式；旧模板和快照中的内存页布局不会被环境变量重写。

修改配置后发起的 API 沙箱创建和 transform 请求会重新计算大页参数，因此也不能在切换期间继续混用旧大页模板。需要继续运行旧模板的环境应保留原配置，待模板迁移完成后再切换使用入口。

#### 4.9.4 可选：释放宿主机预留大页

`E2B_USE_HUGE_PAGES=false` 只控制 VM 用页方式，**不会释放已经预留的 HugeTLB 大页池**。`init-client.sh` 还会分配大页、生成 `setup-hugepages.sh` 并启用 `e2b-hugepages.service`，`start-client.sh` 也包含独立的大页分配逻辑。

仅当节点上所有使用大页的工作负载都已退出、且不再需要大页池时，在每个节点处理：

1. 停用开机配置服务，并将 `init-client.sh`、适用时的 `start-client.sh` 中大页分配和服务生成段从实际初始化流程中移除或跳过，保留其他初始化步骤。当前这些段不读取 `E2B_USE_HUGE_PAGES`；`build.sh --start` 会调用 `init-client.sh`，重新运行可能再次预留大页或启用服务。

   ```bash
   systemctl disable --now e2b-hugepages.service
   ```

2. 检查 `/etc/sysctl.conf`、`/etc/sysctl.d/`、启动参数和节点初始化配置，移除为 E2B 设置的非零大页预留；若配置了多个页大小或 NUMA 节点池，需分别检查。修改内核启动参数中的预留配置后，还需更新引导配置并在维护窗口重启节点，再检查实际值。不要改动其他工作负载需要的配置。
3. 对默认页大小的大页池，先关闭超额分配，再释放空闲预留页：

   ```bash
   sysctl -w vm.nr_overcommit_hugepages=0
   sysctl -w vm.nr_hugepages=0
   grep -E 'HugePages_(Total|Free|Rsvd|Surp)|Hugepagesize|Hugetlb' /proc/meminfo
   ```

   以上 `sysctl -w` 只修改当前运行值，持久化取决于前两步；使用中的大页不会被强制释放，`HugePages_Total` 仍非零时需先检查占用。若曾为 E2B 在 `/etc/fstab` 中增加 hugetlbfs 挂载，且已无使用者，可另行取消该挂载；hugetlbfs 挂载本身并不等于预留了大页。

#### 4.9.5 验证

**检查进程环境**，不能只查看 `.env`：

```bash
# Kubernetes API：应输出 false
kubectl -n e2b exec deployment/api -c api -- printenv E2B_USE_HUGE_PAGES

# systemd 构建端：应输出 E2B_USE_HUGE_PAGES=false；每个构建节点都需检查
builder_pid=$(systemctl show -p MainPID --value e2b-orchestrator)
tr '\0' '\n' < "/proc/${builder_pid}/environ" | grep '^E2B_USE_HUGE_PAGES='
```

Nomad API 可使用 `nomad alloc exec -task start API_ALLOC_ID printenv E2B_USE_HUGE_PAGES` 检查，`API_ALLOC_ID` 替换为当前运行的 API allocation ID。raw_exec 构建端需在对应节点检查实际进程的 `/proc/PID/environ`。

**验证新模板**：启用了链路追踪时，构建 span 的 `env.huge_pages` 应为 `false`；支持 `/sandboxes/transform` 的 API 可用新模板调用该接口，确认返回的 `sandbox.hugePages` 为 `false`。该接口只反映 API 计算出的参数，还需从新模板实际创建沙箱，确认成功且没有大页分配错误。

若没有释放宿主机大页池，`HugePages_Total` 非零并不代表 VM 仍使用大页；反过来，池为空也不代表 API 或构建端已关闭大页。以进程配置、新模板构建结果和实际创建结果共同确认。

---

## 5. 部署：Nomad 模式（单机）

适用于单机或小规模环境，使用 Docker + Nomad + Consul 调度。

### 5.1 下载组件

```bash
./build.sh --download
```

### 5.2 安装

```bash
./build.sh --install
```

安装过程包括：

- 系统依赖安装（curl, jq, dnsmasq 等）
- E2B SDK 及配置文件部署
- Docker / Consul / Nomad 安装
- 基础镜像拉取（Redis, PostgreSQL, Debian 等）
- PostgreSQL 容器启动
- Harbor 镜像仓库安装
- Harbor SSL 证书生成（/etc/harbor/certs/）

机器上没有 docker 时，这一步会自动安装。KASandbox 1.1.6 及更早版本会直接报“未检测到可用的容器运行时”并退出，需要先执行 `./build.sh --deploy docker`，再执行 `./build.sh --install`。

### 5.3 启动服务

```bash
./build.sh --start
```

启动过程包括：

- 客户端初始化
- PostgreSQL 启动（`ENABLE_POSTGRES=false` 时跳过）
- Harbor 启动并等待健康检查
- Harbor 登录并创建项目
- Nomad Server 启动
- Nomad 客户端配置追加
- E2B 业务服务部署（API, Template Manager, Redis 等；按 [4.6 组件开关](#46-组件开关可选) 裁剪，redis/edge 关闭时不提交对应 job）
- `ORCHESTRATOR_TYPE=systemd` 时：不提交 template-manager job，改为安装并启动 `e2b-orchestrator.service`（见 [4.7 Orchestrator 承载方式](#47-orchestrator-承载方式可选)）

**数据库初始化**：`deploy.sh` 在容器和 Kubernetes 模式下执行 `seed-db` 前，最多等待 180 秒，确认 `public.teams` 存在且 `bin/migrations/*.sql` 对应的迁移均已应用。仅创建 `teams` 表不会提前放行；迁移文件由 e2b-infra 包提供。超时会打印最后一次数据库检查结果并停止初始化；检查数据库连接和 `db-migrator` 日志、完成迁移后可重新执行部署或 `./deploy.sh createapikey --db-mode container`（Kubernetes 使用 `--db-mode k8s`）。`ENABLE_POSTGRES=false` 时仍跳过内置数据库初始化。

### 5.4 Harbor 协议配置

Harbor 同时监听两个端口：

| 端口 | 协议 | 用途 |
|------|------|------|
| `30443` | HTTPS | docker 登录、推送和拉取镜像。`./build.sh --start` 已为 docker 配好证书，可直接使用 |
| `2900` | HTTP | 健康检查和网页访问 |

docker 默认按 HTTPS 访问镜像仓库，直接向 2900 端口推送会报 `server gave HTTP response to HTTPS client`。部署脚本不会修改 docker 的信任配置，确实需要通过 2900 端口推送时，在 `/etc/docker/daemon.json` 中加入下面的内容并重启 docker：

```json
{
    "insecure-registries": ["<SERVER_IP>:2900"]
}
```

### 5.5 验证

```bash
# 检查 Nomad 状态
ss -tlnp | grep 4646
```

示例输出：

```
LISTEN 0      4096         0.0.0.0:4646       0.0.0.0:*   users:(("nomad",pid=1234,fd=11))
```

```bash
# 检查 Harbor 状态
curl -sk http://<SERVER_IP>:2900/api/v2.0/health | jq .
```

示例输出：

```json
{
  "status": "healthy",
  "components": [
    { "name": "core", "status": "healthy" },
    { "name": "portal", "status": "healthy" }
  ]
}
```

访问 Nomad Web 界面：`http://<SERVER_IP>:4646`，Token 在 `/opt/e2b-infra/.env` 的 `NOMAD_ACL_TOKEN` 字段。

---

## 6. 部署：K8S 模式（生产）

适用于多节点/生产环境，在已有 Kubernetes 集群上部署 KASandbox，使用 containerd + nerdctl。**Kubernetes 集群由用户自行安装、扩容和维护，本文不包含集群安装步骤。**

> **可选组件**：ingress-nginx（`*.e2b.app` 域名访问，通过 E2B SDK 执行沙箱命令时需要，见 [6.5 配置域名访问](#65-配置域名访问)）、cri-multiplex 与 e2b-webhook 均为 K8S 模式下的可选组件，分别见 [6.7 可选组件：cri-multiplex](#67-可选组件cri-multiplex) 与 [6.8 可选组件：e2b-webhook](#68-可选组件e2b-webhook)。如不需要 K8S 原生调度沙箱 Pod，可直接跳过。

### 6.1 前置条件

- 用户已自行安装 Kubernetes 集群，目标节点已加入集群且处于 `Ready` 状态
- 节点的 containerd、集群 CNI 与 DNS 已配置并正常运行
- 部署机器已安装 kubectl、配置 kubeconfig，当前上下文指向目标集群，并具有部署所需权限
- 配置 `ORCHESTRATOR_TYPE=systemd` 和 `ORCHESTRATOR_STATIC_NODES`（见 [4.7](#47-orchestrator-承载方式可选)）；启用 Mooncake 时，在每个 orchestrator 节点安装[宿主机运行依赖](#451-orchestrator-宿主机运行依赖)。

### 6.2 已有集群检查

在运行 KASandbox 部署脚本前，确认当前 kubectl 上下文和集群状态：

```bash
kubectl config current-context
kubectl cluster-info
kubectl get nodes -o wide
kubectl get pods -n kube-system -o wide
```

确认目标节点为 `Ready`，集群网络与 DNS 组件正常运行。若未满足上述条件，请先按所用 Kubernetes 发行版的文档自行完成安装或修复，再继续 [6.3 Master 节点部署](#63-master-节点部署)。

### 6.3 Master 节点部署

在已有集群上依次执行 KASandbox 组件下载、安装与启动三步。

**步骤一：组件下载**

```bash
./build.sh --download
```

**步骤二：Master 节点安装**

```bash
./build.sh --k8s <节点名> --install
```

不指定节点名时自动选择第一个节点：

```bash
./build.sh --k8s --install
```

**步骤三：Master 节点启动**

```bash
./build.sh --k8s <节点名> --start
```

启动过程额外步骤（相比 Nomad 模式）：

- Harbor 同时监听 HTTP（2900）与 HTTPS（30443）
- HTTPS 启用时配置 containerd 证书和仓库
- Kubelet 重启应用大页配置
- 为 API 和内置 PostgreSQL 设置节点调度标签（`ENABLE_POSTGRES=false` 时不打 postgres 标签）；orchestrator 节点通过静态清单发现
- K8S Deployment 部署
- 安装并启动宿主机 `e2b-orchestrator.service`（见 [4.7 Orchestrator 承载方式](#47-orchestrator-承载方式可选)）

### 6.4 Worker 节点部署

**前置条件确认**

在 Master 执行 `deploy-worker.sh`。目标节点须由用户预先加入 Kubernetes 集群并处于 `Ready` 状态，具备 containerd、kubelet、crictl 和可用的 RPM 软件源；脚本负责部署已有节点上的 orchestrator 与 cri-multiplex，不负责节点入群。worker 上的 `curl`、`jq` 用于部署后健康与 CRI 校验（`verify_worker`），脚本会在安装依赖阶段通过 dnf/yum 自动安装。Master 需具备 kubectl 集群管理权限以及 root SSH 访问权限。worker 无需管理员 kubeconfig。

如需在 Worker 节点使用 StratoVirt 运行 Linux 沙箱，安装包目录（`/home/e2b`）中应使用 `e2b-infra-android` 变体 RPM，并在执行 `deploy-worker.sh` 前于目标 Worker 上从 `https://dl-cdn.openeuler.openatom.cn/openEuler-24.03-LTS-SP3/update/$(uname -m)/Packages` 下载并安装最新 `stratovirt` RPM（命令同 2.3 步骤 1）；未安装时仅使用默认 Firecracker，不受影响。

部署行为通过命令行参数控制，不读取旧的部署环境变量；Master `.env` 仅提供存储、Harbor、Redis 等服务运行配置。执行 `bash ./deploy-worker.sh --help` 查看全部选项。执行前请确认以下安装包、证书和工具已就绪；脚本启动时会自动执行预检（`preflight_check`），任一缺失即报错退出：

| 项目 | 默认路径 | 说明 |
|------|----------|------|
| Master 运行配置 | `/opt/e2b-infra/.env`（`--env-file` 可覆盖） | 必须配置 `SERVER_IP`；继承存储、Harbor、Mooncake、组件开关等设置 |
| 安装包 | `/home/e2b`（`--infra-src` 可覆盖） | 仅保留一个 `KASandbox` RPM 与一个 `e2b-infra` RPM（或 android 变体）；e2b-infra 为 2026.30-79 或更新时，还须放入 `firecracker-1.14` RPM；可同时放入其他依赖 RPM。两种运行栈变体不能同时提供，整批节点须匹配安装包架构 |
| containerd 仓库证书 | `/etc/containerd/certs.d/<HARBOR_HOST>` | `--cert-src` 可覆盖；默认 Harbor 地址为 `<SERVER_IP>:30443` |
| Harbor CA | `/etc/harbor/certs/harbor.crt` | `--harbor-cert` 可覆盖 |
| E2B API Token | `/root/.e2b/config.json` | `--api-token` 可覆盖 |
| 本地工具 | `kubectl`、`ssh`、`scp`、`rpm`、`timeout`、`jq` | 同步 Local 模板时另需 `rsync` |

```bash
# 不指定 CNI 参数：worker 沿用 Master .env 的 CNI 设置（.env 未设置则默认不启用）
bash ./deploy-worker.sh worker1
bash ./deploy-worker.sh --parallel worker1 worker2

# 单节点显式启用 CNI；默认保留 kubelet 当前 endpoint
bash ./deploy-worker.sh --cni-subnet 10.240.4.0/22 worker1

# 同时将 kubelet 接入 cri-multiplex
bash ./deploy-worker.sh --switch-kubelet --cni-subnet 10.240.4.0/22 worker1

# 多节点并行部署
bash ./deploy-worker.sh --parallel \
  --cni-subnets 'worker1=10.240.4.0/22,worker2=10.240.8.0/22' worker1 worker2

# 节点已手工配置 CNI（见 6.7）：已有配置保留；配置目录为空则回落默认子网并告警
bash ./deploy-worker.sh --cni-enabled true worker1
```

脚本会检查 Master `.env` 的 `ORCHESTRATOR_STATIC_NODES`，目标节点缺失时输出告警，仍允许完成节点安装。请将新节点以 `nodeName=InternalIP` 加入 Master 清单（保留已有节点），并确认 key 与该节点实际 `NODE_ID` 一致，然后执行 `./build.sh --deploy` 更新 API 配置。只启动 worker 上的服务不会让 API 自动发现新节点；详见 [4.7 Orchestrator 承载方式](#47-orchestrator-承载方式可选)。

`--cni-subnet` 和 `--cni-subnets` 均为可选参数，两者互斥。未通过命令行指定任何 CNI 选项时，worker 沿用 Master `.env` 的 `CRI_MULTIPLEX_CNI_ENABLED` / `E2B_CNI_SUBNET`；`.env` 未设置时 worker 默认不启用 cri-multiplex CNI（不安装 CNI 插件、不生成配置，已有配置保留但不启用）。需要 CNI 时，单节点使用 `--cni-subnet` 或映射，多节点使用 `--cni-subnets` 为所有目标节点指定不同子网。显式提供参数后，脚本检查映射完整性、CIDR 格式、节点子网之间及与 E2B 原生网段的重叠，错误时仍会报错。映射仅用于首次生成配置，已有配置保留；更改已有节点子网须手动迁移，见 [6.7](#67-可选组件cri-multiplex)。Pod/Service CIDR 与宿主网段仍需按实际集群规划。

已在节点上手工配置 CNI（见 [6.7](#67-可选组件cri-multiplex)）时，使用 `--cni-enabled true` 启用而不指定子网：已有 conflist 原样保留（不生成、不改写），仅安装/校验 CNI 插件并以 `-cni-enabled=true` 启动 cri-multiplex；若节点 CNI 配置目录为空，脚本会回落生成默认子网 `10.240.0.0/22` 并输出告警，多节点请改用 `--cni-subnets` 为各节点显式规划互不重叠的子网。`--cni-enabled false` 可强制禁用（不可与子网参数同时使用）。

部署按以下顺序执行：

1. Master 校验包和配置、解析 Redis Endpoints，并创建 RuntimeClass。
2. 使用节点独立暂存目录传输 RPM、当前部署脚本、证书和专用配置。`SERVER_IP` 保留控制面地址，`NODE_ID` 使用 Kubernetes 节点名，`NODE_LOCAL_IP` 与 Mooncake 本机地址使用节点 InternalIP。
3. worker 备份原 `.env`，安装 RPM，再写入当前脚本和专用配置，防止 RPM 覆盖它们；android 变体自动桥接运行栈目录。缺少必需二进制、内核或 OC 动态库时报错退出。
4. 执行一次初始化，保留已挂载的 snapshot-cache/hugepages；systemd 模式安装并重启 OC，确保升级生效。启用 CNI（`.env` 中启用、显式指定子网或 `--cni-enabled true`）时安装插件并生成缺失配置，已有配置保留；未启用时跳过 CNI，随后启动 cri-multiplex。
5. 按需切换 kubelet endpoint，随后检查 OC `/health`、cri-multiplex CRI 接口及节点 Ready；任一步失败，该节点计为失败。

`--ready-timeout` 控制单项就绪等待，默认 180 秒。K8S worker 仅支持宿主机 systemd 承载 OC，旧的 `ORCHESTRATOR_TYPE=k8s` 配置会被拒绝；worker 脚本不会创建整套控制面或构建 OC 镜像。

**Local 存储与沙箱验收**

Local 模板数据需在目标 worker 可访问。可以预先挂载共享目录，也可以明确指定 Master 上的模板和构建缓存目录进行一次同步：

```bash
# 以实际存储配置为准；默认目录通常为 /tmp/templates、/tmp/build-cache
# 同步在 worker 安装依赖之后、沙箱冒烟检查之前执行，不删除远端文件。
bash ./deploy-worker.sh --cni-subnet 10.240.4.0/22 \
  --local-storage-dirs '/tmp/templates,/tmp/build-cache' \
  --smoke-pod-config /root/e2b-pod.json worker1
```

`--smoke-pod-config` 指定可用于 `crictl runp --runtime e2b` 的 PodSandbox JSON，须包含实际模板、build ID 等注解。脚本为每个 worker 生成独立 UID，创建沙箱、检查 Ready，再停止并删除；检查失败时也执行清理。未提供该文件时只检查服务和节点就绪，并明确提示未执行沙箱创建测试。Local 同步是部署时的数据副本，之后新构建的模板仍需再次同步或使用共享存储。

### 6.5 配置域名访问

通过 E2B SDK 执行沙箱命令时，需配置三层域名解析，确保宿主机和集群内部 Pod 均可通过 `*.e2b.app` 访问沙箱。可选自动或手动两种方式。

> **前提**：本节依赖 edge（Client Proxy）组件。若 `.env` 中 `ENABLE_EDGE=false`，`configure-domain` 会自动整体跳过，且 `*.e2b.app` 域名路由不可用（见 [4.6 组件开关（可选）](#46-组件开关可选)）。

**前置步骤：用户手动安装 Nginx Ingress Controller**

`*.e2b.app` 域名流量经由 Ingress 转发到 Client Proxy（edge-api:3002）。Ingress Controller 由用户自行安装、升级和维护；KASandbox 部署脚本（包括 `k8s-deploy.sh create/all`）不安装该组件。

请根据 Kubernetes 版本和节点架构（amd64/arm64）选择兼容版本，按 [ingress-nginx 安装文档](https://kubernetes.github.io/ingress-nginx/deploy/) 手动安装，并使用集群节点可访问的镜像源。已有 Controller 时也需确认就绪，不能仅根据 Namespace 或 Deployment 存在判断安装成功。

项目中的 [dep/ingress-nginx.yaml](../../deploy/dep/ingress-nginx.yaml) 仅供手动安装参考，包含 Controller v1.15.1 和证书工具 kube-webhook-certgen v1.6.9，镜像源为 `k8s.m.daocloud.io`。该 YAML 不包含镜像文件，不是可直接离线安装的镜像包。以下以该清单的资源名称为例；使用其他安装方式时，请替换为实际名称。

手动应用参考清单前：

- 根据网络环境修改三处 `image:`：Controller 一处、admission-create 和 admission-patch 证书 Job 各一处；离线环境需提前将两类镜像同步到节点可访问的内网仓库，或导入到各节点实际使用的 containerd 镜像存储。
- 镜像需包含目标节点架构。使用 `@sha256:` 时，应与目标仓库的实际 manifest digest 一致；相同 tag 不能保证 digest 相同。
- 参考清单的 Service 类型为 `LoadBalancer`。裸金属环境若无外部 LB，可按需使用 `NodePort` 或 MetalLB，并确认后续域名访问所需的 HTTP 80 端口可达。

```bash
# 在部署目录执行；先编辑副本中的镜像地址和 Service 配置
cp dep/ingress-nginx.yaml /tmp/ingress-nginx.yaml
vi /tmp/ingress-nginx.yaml
kubectl apply -f /tmp/ingress-nginx.yaml

# 确认证书 Job 完成，Controller 就绪
kubectl wait --namespace ingress-nginx \
  --for=condition=complete \
  job/ingress-nginx-admission-create job/ingress-nginx-admission-patch \
  --timeout=180s
kubectl rollout status deployment/ingress-nginx-controller \
  --namespace ingress-nginx --timeout=180s

kubectl get pods,jobs -n ingress-nginx
kubectl get secret ingress-nginx-admission -n ingress-nginx
kubectl get svc ingress-nginx-controller -n ingress-nginx
kubectl get ingressclass nginx
```

任一就绪检查失败时，应先排查并修复，再继续域名配置：

```bash
kubectl get events -n ingress-nginx --sort-by=.lastTimestamp
kubectl describe pods -n ingress-nginx
kubectl logs -n ingress-nginx job/ingress-nginx-admission-create
kubectl logs -n ingress-nginx job/ingress-nginx-admission-patch
```

`ImagePullBackOff` 或拉取超时应先检查镜像源、节点网络、仓库凭证和镜像架构。`secret "ingress-nginx-admission" not found` 通常是证书 Job 尚未成功的后果，需要先检查对应 Job。

**方式一：自动配置域名访问（推荐）**

```bash
./k8s-deploy.sh configure-domain
```

脚本一键完成三层配置：

| 步骤 | 操作 |
|------|------|
| 1 | 检查 Ingress Controller：验证 `ingress-nginx-controller` 是否暴露 80 端口，未暴露则告警提示 |
| 2 | 配置 CoreDNS 重写：自动在 Corefile 中添加 `rewrite name regex .*\.e2b\.app\.$ edge-api.e2b.svc.cluster.local` 并重启 coredns（幂等） |
| 3 | 创建 wildcard Ingress：`kubectl apply -f dep/wildcard-ingress.yaml`，将 `*.e2b.app` 转发到 `edge-api:3002`（依赖 `e2b` 命名空间，未部署则跳过） |

> 若 `e2b` 命名空间尚未创建，第 3 步会跳过并提示；待 e2b 部署完成后重新执行 `./k8s-deploy.sh configure-domain` 补建即可。

**方式二：手动配置域名访问（分三步）**

**步骤一：Ingress Controller 监听 80 端口**

```bash
kubectl edit svc -n ingress-nginx ingress-nginx-controller
# 在 ports 中增加 HTTP 80 端口映射
```

**步骤二：部署 wildcard Ingress**

创建 `*.e2b.app` 通配符 Ingress，将请求转发到 `edge-api:3002`：

```bash
# 按实际环境修改 dep/wildcard-ingress.yaml 中的 namespace（edge-api 所在命名空间）和服务名后应用
kubectl apply -f dep/wildcard-ingress.yaml
```

**步骤三：CoreDNS 重写规则**

```bash
kubectl edit configmap coredns -n kube-system
# 添加：rewrite name regex .*\.e2b\.app\.$ edge-api.e2b.svc.cluster.local

kubectl rollout restart deployment coredns -n kube-system
```

### 6.6 验证

验证 KASandbox 在已有 K8S 集群中是否部署成功，检查以下组件是否正常运行。

**核心组件（必须正常运行，位于 `e2b` 命名空间）**

```bash
kubectl get pods -n e2b -o wide
```

期望看到以下 Pod 均为 `Running` 且 `READY 1/1`：

| Pod | 说明 |
|-----|------|
| `postgres-*` | 元数据存储（teams / users / templates / 沙箱配额）；`ENABLE_POSTGRES=false` 时不部署 |
| `redis-*` | 缓存 / 会话存储；`ENABLE_REDIS=false` 时不部署，见 [4.6 组件开关（可选）](#46-组件开关可选) |
| `api-*` | API 服务（端口 3000），运行在控制节点池 |
| `edge-*` | 客户端代理（端口 3002），运行在控制节点池；`ENABLE_EDGE=false` 时不部署 |

> Template Manager / Orchestrator 由每个沙箱节点上的 systemd 承载，验证命令：`systemctl status e2b-orchestrator`、`journalctl -u e2b-orchestrator -f`（见 [4.7 Orchestrator 承载方式（可选）](#47-orchestrator-承载方式可选)）。


**可选组件（按需启用/部署）**

| 组件 | 命名空间 | 检查命令 | 期望 |
|------|---------|----------|------|
| e2b-webhook | `e2b` | `kubectl get pods -n e2b -l app.kubernetes.io/name=e2b-webhook` | Running（启用 `ENABLE_WEBHOOK=true` 时） |
| ingress-nginx | `ingress-nginx` | `kubectl get pods -n ingress-nginx` | Running |
| coredns | `kube-system` | `kubectl get pods -n kube-system \| grep coredns` | Running |
| wildcard-e2b-app | `e2b`（Ingress） | `kubectl get ingress -n e2b` | 存在 `wildcard-e2b-app`（域名访问配置后） |

### 6.7 可选组件：cri-multiplex

cri-multiplex 是 CRI gRPC 多路复用器，让 kubelet 通过单一 Unix socket 调度 **containerd**（普通 Pod）和 **E2B orchestrator**（沙箱 Pod）。

```
Kubelet ──Unix socket──▶ cri-multiplex
                           ├── RuntimeHandler != "e2b" ──▶ ContainerEngine ──▶ containerd
                           └── RuntimeHandler == "e2b" ──▶ E2BEngine ──▶ orchestrator:5008
```

**前置条件**：K8S 集群已就绪、kubelet 通过 kubeadm 初始化、containerd 运行中、orchestrator 可达（默认 `localhost:5008`）、二进制已随 RPM 安装至 `/opt/e2b-infra/bin/cri-multiplex`。

**部署流程**（拆分为三步，每个节点依次执行）：

**步骤一：安装 CNI 插件并规划子网**：执行 `./k8s-deploy.sh download-cni`（已通过 `prep` 安装则可跳过），按节点规划不重叠的子网及跨节点路由。部署时会自动生成缺失的 CNI 配置，无需手动创建配置文件。

**步骤二：部署 cri-multiplex 服务**（检查二进制、创建 systemd 服务、创建 RuntimeClass）：

```bash
./k8s-deploy.sh cri-multiplex
# 多节点时为每个节点指定各自的子网，例如：
# E2B_CNI_SUBNET=10.240.4.0/22 ./k8s-deploy.sh cri-multiplex
```

| 步骤 | 操作 |
|------|------|
| 1 | 检查二进制 `/opt/e2b-infra/bin/cri-multiplex` 与 CNI 插件，缺少则报错 |
| 2 | 缺少 CNI 配置时原子生成 `e2b-bridge.conflist`（临时文件写入后 `mv`，中断不会留下半截文件）；默认 `10.240.0.0/22`，可通过 `E2B_CNI_SUBNET` 指定。未指定子网时输出告警：多节点逐机部署须各节点显式指定互不重叠的子网。已有非空 `.conflist` / `.conf` / `.json` 配置保留；空文件视为写入中断残留，报错要求删除后重跑 |
| 3 | 创建 systemd 服务：开机自启 + 崩溃自动重启，等待 `/run/cri-multiplex.sock` 就绪 |
| 4 | 创建 RuntimeClass：`android`、`e2b`、`cube`，Pod 通过 `runtimeClassName` 选择后端 |

**步骤三：切换 kubelet endpoint**（确认服务及 socket 就绪后，把 kubelet 从 `containerd.sock` 切到 `cri-multiplex.sock` 并重启，使调度走 cri-multiplex）：

```bash
./k8s-deploy.sh kubelet-endpoint
```

| 步骤 | 操作 |
|------|------|
| 1 | 修改 kubelet 启动参数：将 runtime-endpoint 切到 `unix:///run/cri-multiplex.sock`（幂等，自动备份原文件）。默认改 `/var/lib/kubelet/kubeadm-flags.env`，**具体路径取决于 kubelet 启动方式**，见下方说明 |
| 2 | 重启 kubelet：使新 endpoint 生效，并确认 kubelet 运行中 |

> **说明**：
>
> 1. kubelet 启动方式不同，配置位置/参数形式可能不同——kubeadm 初始化的一般是 `/var/lib/kubelet/kubeadm-flags.env`（默认路径）；若是自定义 systemd unit 或其它方式启动，runtime-endpoint 可能写在启动参数或独立配置文件中。脚本默认处理 kubeadm 方式，其它场景需按实际启动方式调整，也可用 `KUBELET_FLAGS_FILE` 指定配置文件路径。
> 2. `cri-multiplex` 只负责部署服务，不切换 endpoint；`kubelet-endpoint` 幂等，若已指向 `cri-multiplex.sock` 则跳过修改。两者配合使用即为完整的 cri-multiplex 接入。也可通过 SSH 将 `kubelet-endpoint` 单独分发给其它节点执行。

**cri-multiplex 命令行参数**

部署脚本会把常用参数写入 systemd 单元（如 `-cni-enabled`、`-cni-conf-dir`）。以下为 `cri-multiplex` 全部启动参数的完整说明（`cri-multiplex -h` 亦可查看），供手工运行或调整 systemd 单元时参考。

**基础与套接字**

| 参数 | 默认值 | 说明 |
|------|--------|------|
| `-socket` | `/run/cri-multiplex.sock` | kubelet 接入的 CRI gRPC Unix socket |
| `-containerd-socket` | `/run/containerd/containerd.sock` | 代理普通 Pod 的 containerd socket |
| `-admin-socket` | `/run/cri-multiplex/admin.sock` | 节点本地 admin gRPC 服务 socket（Pause/Checkpoint/GetSandboxRuntime） |
| `-state-dir` | `/var/lib/cri-multiplex/state` | 持久化状态目录（JSON state store） |
| `-runtime-name` | `e2b-cri-shim` | CRI Version API 上报的运行时名称 |

**Orchestrator 连接**

| 参数 | 默认值 | 说明 |
|------|--------|------|
| `-orchestrator-address` | `localhost:5008` | E2B orchestrator gRPC 地址（SandboxService） |
| `-orchestrator-proxy-address` | `localhost:5007` | E2B orchestrator HTTP proxy 地址（envd 交互） |

**节点身份**

| 参数 | 默认值 | 说明 |
|------|--------|------|
| `-node-ip` | 空（自动探测） | host 网络模式下节点 IP，留空自动选择首个非虚拟网卡的 IPv4 |
| `-node-name` | `$NODE_NAME` 环境变量 | Kubernetes 节点名 |

**CNI 网络**

| 参数 | 默认值 | 说明 |
|------|--------|------|
| `-cni-enabled` | `false` | 为 E2B pod sandbox 启用 CNI 网络 |
| `-cni-conf-dir` | `/etc/cni/net-e2b.d` | e2b 专有 CNI 配置目录（与集群 `/etc/cni/net.d` 隔离） |
| `-cni-bin-dir` | `/opt/cni/bin` | CNI 插件二进制目录 |
| `-cni-ifname` | `eth0` | pod netns 内 CNI 接口名 |
| `-cni-netns-dir` | `/var/run/netns` | 命名 CNI 网络命名空间目录 |
| `-cni-pool-enabled` | `false` | 启用 CNI netns/veth 预热池（须与 `-cni-pool-size > 0` 一起生效） |
| `-cni-pool-size` | `0` | 预热池大小（0 禁用；预热项被 RunPodSandbox 复用以跳过并发下的串行 CNI ADD） |

**其它后端（AgentENV / Cube）**

| 参数 | 默认值 | 说明 |
|------|--------|------|
| `-agentenv-enabled` | `false` | 启用 AgentENV 运行时后端 |
| `-agentenv-runtime-address` | 空 | AgentENV Runtime gRPC 目标（如 `unix:///run/agentenv/agentenv-runtime.sock`） |
| `-cube-enabled` | `false` | 启用 Cube 运行时（Cubelet CubeboxMgr） |
| `-cubelet-address` | `127.0.0.1:9999` | 本地 Cubelet CubeboxMgr gRPC 地址 |

**孤儿资源清理**

| 参数 | 默认值 | 说明 |
|------|--------|------|
| `-orphan-reconcile-enabled` | `true` | 启用孤儿资源对账 |
| `-orphan-reconcile-interval` | `60s` | 孤儿对账间隔 |
| `-orphan-grace-period` | `120s` | 回收孤儿资源前的宽限期 |
| `-cleanup-max-retries` | `10` | 清理最大重试次数 |
| `-cleanup-dry-run` | `false` | 仅记录孤儿清理动作、不实际删除资源 |

**行为控制**

| 参数 | 默认值 | 说明 |
|------|--------|------|
| `-hide-sandbox-label` | 空 | 把携带该 label（`key=value`，如 `flux-sandbox.io/direct=true`）的直接 E2B/Cube/AgentENV sandbox 从 `ListPodSandbox`/`ListContainers` 隐藏，避免 kubelet 将其当孤儿回收；空则全部可见 |
| `-unknown-handler-policy` | `passthrough` | 未注册 runtime handler 的处理策略：`passthrough`（回退默认后端）或 `reject`（直接拒绝） |

**CNI 网络配置（bridge，自动生成）**

单独运行 `k8s-deploy.sh cri-multiplex` 时默认启用 `-cni-enabled=true`；`deploy-worker.sh` 默认沿用 Master `.env` 的 CNI 设置（`.env` 未设置则 worker 不启用），显式指定 CNI 子网参数或 `--cni-enabled true`（用于已手工配置 CNI 的节点）时启用。启用时沙箱 Pod 网络由 CNI 插件链配置，与集群 CNI（calico 等）相互独立：

- 启动时从 `-cni-conf-dir` 加载**文件名排序第一个**的 CNI 配置（优先 `.conflist`，无则退化 `.conf`/`.json`）；配置仅在启动时加载一次，修改后须 `systemctl restart cri-multiplex` 生效。
- 配置目录使用 e2b 专有路径 `/etc/cni/net-e2b.d`（systemd 单元内置），与集群 CNI 的 `/etc/cni/net.d`（calico 等）隔离。部署脚本仅在目录内没有 `.conflist` / `.conf` / `.json` 配置时创建目录并生成 `e2b-bridge.conflist`；自定义文件名的配置也会保留。
- 沙箱创建时执行配置中的插件链，已验证的组合为 `bridge` + `host-local`（IPAM）；插件二进制通过 `./k8s-deploy.sh download-cni` 安装到 `/opt/cni/bin`（版本由 `CNI_PLUGINS_VERSION` 控制，默认 v1.9.1）。

在每个节点上，以 root 身份执行；默认子网为 `10.240.0.0/22`，下面以另一节点的子网为例：

```bash
./k8s-deploy.sh download-cni
E2B_CNI_SUBNET=10.240.4.0/22 ./k8s-deploy.sh cri-multiplex
```

默认生成的配置如下。脚本在生成前校验 IPv4 CIDR，并拒绝与 E2B 原生网络重叠的子网；原生网络默认占用 `10.11.0.0/16`（Host）和 `10.12.0.0/16`（VRT）。若 orchestrator 调整过 `SANDBOXES_HOST_NETWORK_CIDR` 或 `SANDBOXES_VRT_NETWORK_CIDR`，运行部署脚本时也须传入实际值。Pod/Service CIDR 和主机网段需按实际网络规划自行避让，多节点子网须互不重叠（见下文）。

**升级已有节点**：旧版本生成的 `10.12.0.0/22` 配置会原样保留，升级脚本或设置 `E2B_CNI_SUBNET` 不会自动修正。迁移前先停止并删除使用旧 CNI 网络的沙箱，确认对应 netns/IPAM 分配已释放，再备份、编辑 conflist 的子网，并按实际情况调整旧 `e2b0` 网桥地址及跨节点路由，最后重启 cri-multiplex 并重新创建沙箱。不要在仍有沙箱使用该网桥时直接替换子网。

```json
{
  "cniVersion": "1.0.0",
  "name": "e2b-bridge",
  "plugins": [
    {
      "type": "bridge",
      "bridge": "e2b0",
      "isGateway": true,
      "ipMasq": true,
      "hairpinMode": true,
      "ipam": {
        "type": "host-local",
        "ranges": [
          [ { "subnet": "10.240.0.0/22" } ]
        ],
        "routes": [
          { "dst": "0.0.0.0/0" }
        ],
        "dataDir": "/var/lib/e2b/cni/networks"
      }
    }
  ]
}
```

| 字段 | 说明 |
|------|------|
| `bridge` | 宿主机网桥名（示例 `e2b0`），首次执行 CNI ADD 时自动创建 |
| `isGateway` | 网桥配置子网网关 IP，作为沙箱默认网关 |
| `ipMasq` | 沙箱出网流量 SNAT 为节点 IP（访问节点外网络必需） |
| `hairpinMode` | 允许沙箱经网桥回环访问映射到自身的端口/服务 |
| `ipam.ranges` | 沙箱 IP 池。**须与 E2B 原生网络（默认 `10.11.0.0/16`、`10.12.0.0/16`）、已有集群实际使用的 Pod CIDR、Service CIDR 及主机网段错开**；host-local 为节点本地分配，多节点时各节点划分不重叠子段（见下文多节点配置） |
| `ipam.routes` | 注入沙箱网络命名空间的路由，默认路由指向网桥网关 |
| `ipam.dataDir` | host-local 分配记录目录（按网络名分目录）；示例显式设为 e2b 专有路径，与集群 CNI 的默认 `/var/lib/cni/networks` 隔离 |

**多节点配置**

`bridge + host-local` 无跨节点协调机制：每个节点独立一份 conflist，**仅 `ipam.ranges` 子网不同**，节点间子网必须互不重叠。逐节点运行时通过 `E2B_CNI_SUBNET` 指定；使用 `deploy-worker.sh` 批量部署时通过 `--cni-subnets` 指定各节点映射（见 6.4）。以 3 节点（主机网段 192.168.1.0/24）为例：

| 节点 | 节点 IP | e2b 子网（ranges） | 网桥网关 IP |
|------|---------|--------------------|-------------|
| node1 | 192.168.1.11 | `10.240.0.0/22` | 10.240.0.1 |
| node2 | 192.168.1.12 | `10.240.4.0/22` | 10.240.4.1 |
| node3 | 192.168.1.13 | `10.240.8.0/22` | 10.240.8.1 |

各节点 conflist 与上文单节点示例一致，仅替换 ranges（以 node2 为例）：

```json
        "ranges": [
          [ { "subnet": "10.240.4.0/22" } ]
        ],
```

跨节点访问说明：

- **仅出网**（沙箱访问外部网络）：各节点 `ipMasq: true` 已足够（出节点时 SNAT 为节点 IP），无需额外配置。
- **跨节点访问沙箱 IP**（如 client-proxy 在 Master、沙箱在 Worker）：bridge 网络无 overlay，须在各节点添加到**其它节点 e2b 子网**的静态路由，并写入持久化配置（`/etc/sysconfig/network-scripts/route-*` 或 `nmcli`）：

```bash
# node1 上（添加到 node2 / node3 子网的路由，网关为对端节点 IP）
ip route add 10.240.4.0/22 via 192.168.1.12
ip route add 10.240.8.0/22 via 192.168.1.13
# node2 / node3 上同理，指向其余两个节点的子网
```

- 各节点须开启转发（calico 部署后通常已开启）：

```bash
sysctl net.ipv4.ip_forward          # 应为 1，否则执行：
sysctl -w net.ipv4.ip_forward=1
```

> **提示**：跨节点互访的流量出节点时会被 `ipMasq` SNAT 为本节点 IP，对端沙箱看到的源地址是中间节点 IP 而非真实沙箱 IP；依赖源 IP 识别的场景需知悉该限制。

**单节点沙箱容量上限**

每节点可分配的沙箱数量取以下三者最小值：

| 限制层 | 取值 | 超限表现 |
|--------|------|----------|
| orchestrator feature flag `max-sandboxes-per-node` | 默认 **10000** | 创建报 `ResourceExhausted: max number of running sandboxes on node reached` |
| CNI 子网可用 IP 数 | ≈ 2^(32-前缀) − 3（减网络地址、广播地址、网桥网关）；`/22` = 1021、`/20` = 4093、`/18` = 16381 | 创建报 CNI ADD `no IP addresses available` |
| 节点 CPU / 内存 | 按沙箱模板规格实测 | 沙箱启动失败或节点资源告警 |

按上文示例 `/22` 规划时 IP 容量（1021）先到达，即**每节点最多约 1021 个沙箱**；需更多时扩大子网即可（`/20` = 4093、`/18` = 16381），当子网容量超过 10000 后软件上限重新成为瓶颈。注意 `max-sandboxes-per-node` 走 LaunchDarkly feature flag，离线部署下固定为默认值，无环境变量可调——需超过 10000 时须修改源码 `packages/shared/pkg/feature-flags/flags.go` 中的 fallback 并重新编译。另外 `MAX_STARTING_INSTANCES_PER_NODE`（默认 30，环境变量可调）只限制**同时启动中**的沙箱并发数，不影响总容量。

已分配 IP 数量可查 host-local 记录：`ls /var/lib/e2b/cni/networks/e2b-bridge/ | wc -l`。

**CNI 验证**：

```bash
ls /opt/cni/bin/{bridge,host-local}      # 插件已安装
ip -d link show e2b0                      # 首个沙箱创建后网桥出现
ip netns list | grep ^e2b-                # 每个沙箱一个命名 netns（前缀 e2b-）
ls /var/lib/e2b/cni/networks/e2b-bridge/  # host-local 已分配 IP 记录
journalctl -u cri-multiplex | grep -i cni # 配置加载与插件执行日志
```

> **注意**：服务和 socket 就绪不代表 CNI 可用。master 中 E2B 初始化 CNI 失败只打印告警，创建 E2B 沙箱时报 `cni manager is not initialized`；Android 在创建时加载 CNI，缺失或无效配置会使创建失败。自定义配置须保证有效，修改后重启 cri-multiplex；Cube 的 TAP 网络由 Cubelet 管理，不依赖 E2B CNI。

**验证**：

```bash
systemctl status cri-multiplex
ls -l /run/cri-multiplex.sock
grep "cri-multiplex" /var/lib/kubelet/kubeadm-flags.env
kubectl get runtimeclass
```

**故障恢复**：

```bash
# 紧急回滚到 containerd
sed -i 's#unix:///run/cri-multiplex.sock#unix:///run/containerd/containerd.sock#g' \
    /var/lib/kubelet/kubeadm-flags.env
systemctl restart kubelet
```

> **注意**：切换 kubelet endpoint 会短暂影响节点上所有 Pod，建议在维护窗口操作；回滚只需改回 `containerd.sock` 并重启 kubelet。

### 6.8 可选组件：e2b-webhook

e2b-webhook 是 K8S 模式下的可选准入控制器，用于拦截沙箱 Pod（以及 BatchSandbox CR）的创建请求，自动注入沙箱配置注解。默认关闭，通过 `ENABLE_WEBHOOK` 控制。

**前提条件**

- 需在 e2b 部署完成后部署：已完成 [6.3 Master 节点部署](#63-master-节点部署) 至 [6.6 验证](#66-验证)，集群及 e2b 组件正常运行
- 已获取 E2B API Token（`/root/.e2b/config.json`，用于创建 `e2b-api-key` Secret）

在 `.env` 中设置：

```bash
export ENABLE_WEBHOOK=true
# 多节点且希望 webhook 只跑在 api 池：export WEBHOOK_REQUIRE_API_POOL=true
# 单节点 / 无 api 池标签：保持 false（默认），否则 Pod 会 Pending
# Cube 路径另见 cube_user_guide §8.4：CUBE_API_URL / CUBE_TEAM_ID
```

启用后，部署脚本自动完成：

| 步骤 | 操作 |
|------|------|
| 1 | 镜像推送：将本地 `e2b-webhook` 镜像推送到 Harbor |
| 2 | 自动创建 `e2b` 命名空间，生成自签 TLS 证书（10 年有效），创建/更新 Secret `e2b-webhook-tls` |
| 3 | API Key：如 `/root/.e2b/config.json` 含 `teamApiKey`，创建/更新 Secret `e2b-api-key`；缺失时保留已有 Secret |
| 4 | Helm 安装：Deployment（2 副本）、Service（443→8443）、携带非空 caBundle 的 MutatingWebhookConfiguration（pod + batchsandbox） |

Pod webhook 用 `matchConditions` 匹配：E2B spotbox 的 `pod-index` label，或 `runtimeClassName: cube`（以及配置了 AgentENV 时的 `agentenv`）。普通 Pod 不进 webhook。

**验证**：

```bash
kubectl get pods -n e2b -l app.kubernetes.io/name=e2b-webhook
kubectl get mutatingwebhookconfiguration e2b-webhook -o jsonpath='{.webhooks[0].clientConfig.caBundle}' | base64 -d | openssl x509 -text -noout
kubectl -n e2b get secret e2b-webhook-tls e2b-api-key
```

> **注意**：关闭时（`ENABLE_WEBHOOK=false`），部署脚本自动清理 Secret 和 MutatingWebhookConfiguration，Helm 资源由 `.Values.webhook.enabled` 同步控制。

**忘记部署怎么办**：若主流程部署时未启用或未成功部署 e2b-webhook，可后续单独部署，不影响其它组件：

```bash
# 1. 确保 .env 中 ENABLE_WEBHOOK=true
# 2. 单独部署 e2b-webhook（构建推送镜像 → 渲染 e2b-webhook.yaml → kubectl apply，
#    不经 helm install/upgrade，避免影响其它 Pod）
bash ./deploy.sh deploy-webhook
```

命令内部会自动完成：构建并推送镜像、创建 `e2b` 命名空间、准备 TLS/API Key Secret、部署并等待 Deployment 就绪，最后才创建携带 caBundle 的准入配置。证书摘要写入 Pod 模板，重跑时会滚动更新 Pod，使新证书和 API Key 生效。模板及 values 在临时目录内渲染，退出时清理，不会改写安装目录的 Helm 文件；`bash` 调用也兼容缺少执行位的旧 RPM 安装文件。

更新期间会暂时移除已有准入注册；部署失败会自动清理注册，保留 Deployment、Service、Secret 便于排查和重跑，不删除命名空间。若集群不可达导致自动清理失败，按脚本提示恢复连接后执行：

```bash
kubectl delete mutatingwebhookconfiguration e2b-webhook --ignore-not-found=true
kubectl -n e2b get pods -l app.kubernetes.io/name=e2b-webhook
kubectl -n e2b describe deployment e2b-webhook
bash ./deploy.sh deploy-webhook
```

---

## 7. 模板管理

模板是沙箱的镜像定义。创建沙箱前，必须先构建模板。

### 7.1 制作沙箱镜像

沙箱镜像需要推送到 Harbor 仓库，供后续模板构建使用。整个流程分为**可选的镜像制作**和**必需的 Harbor 上传**两部分。

**前置条件**

- Harbor 已启动并可访问（端口 30443）
- 已执行 `docker login` 或 containerd 已配置 Harbor 证书
- 本地或镜像仓库中已有基础镜像（如 `ubuntu:22.04`）

如果已有安装好必要组件的镜像，可直接进入 [7.2 上传镜像到 Harbor](#72-上传镜像到-harbor)。需要自定义镜像时，请按以下手动流程准备。

#### 7.1.1 方式一：手动制作

沙箱镜像需包含 systemd、openssh-server、websocat、socat、curl 等组件。请自行准备与镜像架构相符的 websocat 静态可执行文件（musl 版本）。以下给出 Ubuntu 与 openEuler 两个示例。

**Ubuntu 示例**

```bash
# 1. 保存原镜像的 Entrypoint 和 Cmd（join 输出空格分隔参数串，供 docker import 使用）
ORIG_ENTRY=$(docker inspect ubuntu:22.04 --format='{{join .Config.Entrypoint " "}}')
ORIG_CMD=$(docker inspect ubuntu:22.04 --format='{{join .Config.Cmd " "}}')
echo "原 ENTRYPOINT: $ORIG_ENTRY"
echo "原 CMD: $ORIG_CMD"
```

```bash
# 2. 启动临时容器
docker rm -f temp-images 2>/dev/null
docker run -d --name temp-images --privileged --entrypoint tail \
    ubuntu:22.04 -f /dev/null
```

```bash
# 3. 安装必要组件
docker exec temp-images bash -c " \
    apt-get update && \
    DEBIAN_FRONTEND=noninteractive apt-get install -y systemd systemd-sysv openssh-server sudo chrony \
    linuxptp socat curl wget iputils-ping bind9-utils iproute2 netcat-openbsd tcpdump passwd && \
    apt-get clean && rm -rf /var/lib/apt/lists/* /var/tmp/* /tmp/*"
```

```bash
# 4. 安装 websocat（用于 SSH 代理连接沙箱）
# websocat 需自行获取与镜像架构相符的静态可执行文件（musl 版本），此处假定其位于当前目录的 ./websocat
docker cp ./websocat temp-images:/usr/local/bin/websocat
docker exec temp-images bash -c 'chmod a+x /usr/local/bin/websocat && websocat --version'
```

```bash
# 5. 导出容器并恢复原始 ENTRYPOINT/CMD（原镜像无对应配置时跳过该 --change）
docker stop temp-images
CHANGE_ARGS=()
[ -n "$ORIG_ENTRY" ] && [ "$ORIG_ENTRY" != "<no value>" ] && CHANGE_ARGS+=(--change "ENTRYPOINT $ORIG_ENTRY")
[ -n "$ORIG_CMD" ] && [ "$ORIG_CMD" != "<no value>" ] && CHANGE_ARGS+=(--change "CMD $ORIG_CMD")
docker export temp-images | docker import "${CHANGE_ARGS[@]}" - ubuntu:22.04-custom
```

```bash
# 6. 清理临时容器
docker rm -f temp-images
```

**openEuler 示例**

```bash
# 1. 保存原镜像的 Entrypoint 和 Cmd（join 输出空格分隔参数串，供 docker import 使用）
ORIG_ENTRY=$(docker inspect openeuler/openeuler:24.03 --format='{{join .Config.Entrypoint " "}}')
ORIG_CMD=$(docker inspect openeuler/openeuler:24.03 --format='{{join .Config.Cmd " "}}')
echo "原 ENTRYPOINT: $ORIG_ENTRY"
echo "原 CMD: $ORIG_CMD"
```

```bash
# 2. 启动临时容器
docker rm -f temp-images 2>/dev/null
docker run -d --name temp-images --privileged --entrypoint tail \
    openeuler/openeuler:24.03 -f /dev/null
```

```bash
# 3. 安装必要组件
docker exec temp-images bash -c " \
    yum install -y systemd systemd-sysv openssh-server sudo chrony \
    linuxptp socat curl wget iputils bind-utils iproute nc tcpdump passwd && \
    yum clean all && rm -rf /var/cache/yum /var/tmp/* /tmp/*"
```

```bash
# 4. 安装 websocat（用于 SSH 代理连接沙箱）
# websocat 需自行获取与镜像架构相符的静态可执行文件（musl 版本），此处假定其位于当前目录的 ./websocat
docker cp ./websocat temp-images:/usr/local/bin/websocat
docker exec temp-images bash -c 'chmod a+x /usr/local/bin/websocat && websocat --version'
```

```bash
# 5. 导出容器并恢复原始 ENTRYPOINT/CMD（原镜像无对应配置时跳过该 --change）
docker stop temp-images
CHANGE_ARGS=()
[ -n "$ORIG_ENTRY" ] && [ "$ORIG_ENTRY" != "<no value>" ] && CHANGE_ARGS+=(--change "ENTRYPOINT $ORIG_ENTRY")
[ -n "$ORIG_CMD" ] && [ "$ORIG_CMD" != "<no value>" ] && CHANGE_ARGS+=(--change "CMD $ORIG_CMD")
docker export temp-images | docker import "${CHANGE_ARGS[@]}" - openeuler:24.03-custom
```

```bash
# 6. 清理临时容器
docker rm -f temp-images
```

> **提示**：除安装命令外，两示例其余步骤完全一致，仅替换基础镜像名与最终镜像标签即可。

#### 7.1.2 方式二：直接使用测试镜像

如果仅用于测试，可直接使用基础镜像跳过制作步骤。`--download` 阶段已拉取 `ubuntu:22.04`，可直接上传到 Harbor 使用：

```bash
# 直接使用已有的基础镜像作为沙箱镜像
docker tag ubuntu:22.04 <SERVER_IP>:30443/e2b-orchestration/ubuntu:22.04
docker push <SERVER_IP>:30443/e2b-orchestration/ubuntu:22.04
```

> **注意**：
> - 直接使用基础镜像缺少 systemd、sshd、websocat 等组件，沙箱功能受限（无法 SSH 连接、无法使用 websocat 代理）。仅推荐测试用途。
> - 该方式产出的镜像名为 `ubuntu:22.04`（无 `-custom` 后缀），对应 `create_template.py` 需传 `--image ubuntu:22.04`，模板别名为 `ubuntu-22-04-1`（别名派生规则见 [7.3.1 快速构建](#731-快速构建create_templatepy)）。

### 7.2 上传镜像到 Harbor

无论镜像是通过制作得到还是直接使用测试镜像，都必须上传到 Harbor 的 `e2b-orchestration` 项目下。

**登录 Harbor**

```bash
docker login <SERVER_IP>:30443 -u admin -p "${HARBOR_PASSWORD}"
```

**打标签并推送**

```bash
# 以制作好的 ubuntu:22.04-custom 为例
docker tag ubuntu:22.04-custom <SERVER_IP>:30443/e2b-orchestration/ubuntu:22.04-custom
docker push <SERVER_IP>:30443/e2b-orchestration/ubuntu:22.04-custom
```

**验证镜像已上传**

```bash
# 查看 Harbor 仓库中的镜像列表
curl -sk https://<SERVER_IP>:30443/api/v2.0/projects/e2b-orchestration/repositories \
    -u admin:"${HARBOR_PASSWORD}" -H "accept: application/json" | jq '.[].name'
```

示例输出：

```
e2b-orchestration/ubuntu:22.04-custom
e2b-orchestration/ubuntu:22.04
```

```bash
# 或通过 docker pull 验证
docker pull <SERVER_IP>:30443/e2b-orchestration/ubuntu:22.04-custom
```

### 7.3 构建模板

#### 7.3.1 快速构建（create_template.py）

`create_template.py` 支持批量构建模板，默认从 `<HARBOR_IP>:30443/e2b-orchestration/ubuntu:22.04-custom` 镜像构建 1 个模板（需先按 [7.1 制作沙箱镜像](#71-制作沙箱镜像) / [7.2 上传镜像到 Harbor](#72-上传镜像到-harbor) 准备好该镜像）。

**模板别名派生规则**：别名 = 镜像名最后一段（非小写字母/数字的字符转为 `-`，截断至 30 字符）+ 序号。默认镜像 `ubuntu:22.04-custom` → 模板别名 **`ubuntu-22-04-custom-1`**；批量构建时序号递增（`-1`、`-2`、...）。

```bash
# 使用默认镜像 ubuntu:22.04-custom（产出别名 ubuntu-22-04-custom-1）
python3 create_template.py --server-ip <SERVER_IP> --harbor-ip <SERVER_IP>

# 指定其他镜像（如 6.1.3 的测试镜像 ubuntu:22.04，产出别名 ubuntu-22-04-1）
python3 create_template.py --image ubuntu:22.04 --server-ip <SERVER_IP> --harbor-ip <SERVER_IP>
```

**常用参数**：

| 参数 | 默认值 | 说明 |
|------|--------|------|
| `--image` | `ubuntu:22.04-custom` | 基础镜像（不含仓库地址时自动补全 `<HARBOR_IP>:30443/e2b-orchestration/` 前缀） |
| `--template-count` | `1` | 创建模板个数 |
| `--concurrency` | `1` | 并发创建数 |
| `--image-count` | `1` | 根据基础镜像派生的镜像变体数 |
| `--server-ip` | `10.10.10.10` | E2B API 地址（与 `.env` 中 `SERVER_IP` 保持一致） |
| `--harbor-ip` | `10.10.10.10` | Harbor 地址 |

脚本内部流程：

1. 从 `/root/.e2b/config.json` 读取 API Token
2. 设置环境变量 `E2B_API_URL`、`E2B_API_KEY` 等
3. 调用 `Template.build()` 从 Harbor 镜像构建模板（默认 2 vCPU / 2048MB 内存）
4. 输出所有创建成功的模板别名列表

如需修改资源配置，编辑 [create_template.py](../../deploy/create_template.py) 中的 `CPU_COUNT` / `MEMORY_MB`。

#### 7.3.2 自定义模板构建

**基础示例**：

```python
from e2b import Template, default_build_logger, wait_for_port

Template.build(
    Template().from_dockerfile(
        'FROM <SERVER_IP>:30443/e2b-orchestration/ubuntu:22.04-custom'
    ),
    alias="my-template",
    cpu_count=2,
    memory_mb=2048,
    on_build_logs=default_build_logger(),
    skip_cache=True
)
```

**带启动命令的模板**：

```python
Template.build(
    Template().from_dockerfile(
        'FROM harbor:443/e2b-orchestration/openclaw-openviking:custom'
    ).set_start_cmd(
        'sudo websocat -b --exit-on-eof ws-l:0.0.0.0:8081 tcp:127.0.0.1:22',
        wait_for_port(8081)
    ),
    alias="openclaw",
    cpu_count=2,
    memory_mb=2048,
    on_build_logs=default_build_logger(),
    skip_cache=True
)
```

---

## 8. 创建沙箱

沙箱支持两种创建方式：

| 方式 | 入口 | 适用模式 | 说明 |
|------|------|----------|------|
| **SDK 创建** | E2B Python SDK / `create_sandbox.py` | Nomad / K8S | 通过 API 服务创建，返回沙箱 ID，可在脚本/程序中调用 |
| **K8S 沙箱 Pod** | `kubectl apply` 沙箱 Pod | 仅 K8S | 以 Pod 形式由 K8S 原生调度，webhook 自动注入沙箱配置 |

### 8.1 方式一：SDK 创建

#### 8.1.1 前提条件

- API 服务已启动（见 [5. 部署：Nomad 模式（单机）](#5-部署nomad-模式单机) / [6. 部署：K8S 模式（生产）](#6-部署k8s-模式生产)）
- 已安装 Python SDK：执行 `python3 -m pip install e2b==2.50.0`，或按 [4.4.5 源码安装](#445-python-sdk-源码安装) 安装本仓 SDK
- 认证信息已写入 `/root/.e2b/config.json`（部署时自动生成，见 [8.4 认证信息](#84-认证信息)）

#### 8.1.2 一键脚本

`create_sandbox.py` 通过 `--template` 指定模板别名，默认 `ubuntu-22-04-custom-1`（即 `create_template.py` 默认镜像构建产出，见 [7.3.1 快速构建](#731-快速构建create_templatepy)）：

```bash
# 创建沙箱（--server-ip 与 .env 中 SERVER_IP 保持一致）
python3 create_sandbox.py --server-ip <SERVER_IP>

# 指定其他模板别名
python3 create_sandbox.py --server-ip <SERVER_IP> --template <模板别名>
```

**常用参数**：

| 参数 | 默认值 | 说明 |
|------|--------|------|
| `--server-ip` | `10.10.10.10` | E2B API 地址（与 `.env` 中 `SERVER_IP` 保持一致） |
| `--template` | `ubuntu-22-04-custom-1` | 模板别名，需为已构建的模板 |

脚本内部流程：

1. 读取 `/root/.e2b/config.json` 获取认证信息
2. 设置环境变量（`E2B_API_URL`、`E2B_HTTP_SSL`、`E2B_SANDBOX_URL`、`E2B_DOMAIN`、`E2B_ACCESS_TOKEN`、`E2B_API_KEY`）
3. 调用 `Sandbox.create(<模板别名>)` 创建沙箱
4. 输出沙箱 ID，并执行 `whoami` 验证

> PyPI 上的 e2b 固定用 https 访问沙箱，而本地部署提供的是 http，因此要用 `E2B_SANDBOX_URL` 指定 edge 的地址，否则沙箱能创建，执行命令时会报 `Connection refused`。KASandbox 1.1.6 及更早版本的 `create_sandbox.py` 没有设置这个变量，运行前需要先执行 `export E2B_SANDBOX_URL=http://<SERVER_IP>:3002`。

#### 8.1.3 Python SDK 完整示例

```python
import os
import json
from e2b import Sandbox

# 1. 设置环境变量
os.environ["E2B_API_URL"] = "http://<SERVER_IP>:3000"
os.environ["E2B_SANDBOX_URL"] = "http://<SERVER_IP>:3002"
os.environ["E2B_HTTP_SSL"] = "false"
os.environ["E2B_DOMAIN"] = "e2b.app"

# 2. 读取认证信息
with open("/root/.e2b/config.json") as f:
    data = json.load(f)
if data.get("accessToken"):
    os.environ["E2B_ACCESS_TOKEN"] = data["accessToken"]
os.environ["E2B_API_KEY"] = data["teamApiKey"]

# 3. 创建沙箱（模板名替换为实际已构建的别名，默认镜像构建产出 ubuntu-22-04-custom-1）
sbx = Sandbox.create("ubuntu-22-04-custom-1")
print(f"沙箱 ID: {sbx.sandbox_id}")

# 4. 关闭沙箱
sbx.kill()
```

#### 8.1.4 SSH 连接沙箱

通过 websocat 代理连接沙箱的 SSH 服务。

**前提**：沙箱镜像包含 openssh-server 且镜像内已设置用户密码（[7.1.1 手动制作](#711-方式一手动制作) 示例已安装 openssh-server 与 passwd，构建镜像时可通过 `passwd <user>` 设置密码）；使用 [7.1.2 测试镜像](#712-方式二直接使用测试镜像) 的沙箱无法 SSH 连接。

```bash
# 设置沙箱 ID
export SANDBOX_ID=<sandbox_id>

# 添加域名解析（如未配置 dnsmasq）
echo "127.0.0.1 8081-${SANDBOX_ID}.e2b.app" | sudo tee -a /etc/hosts

# SSH 连接
ssh -o "ProxyCommand=websocat --binary -B 65536 ws://8081-${SANDBOX_ID}.e2b.app" \
    -o "StrictHostKeyChecking=no" \
    -o "UserKnownHostsFile=/dev/null" \
    user@8081-${SANDBOX_ID}.e2b.app
```

#### 8.1.5 SDK 常用接口

以下为同步接口的常用形式，省略可选参数；`sbx` 为 `Sandbox.create()` 或 `Sandbox.connect()` 返回的对象。

| 接口 | 返回值 | 说明 |
|------|--------|------|
| `Sandbox.create(template, timeout=..., request_timeout=...)` | `Sandbox` | 基于已构建的模板创建沙箱；`timeout` 为存活时间，`request_timeout` 为客户端请求超时，单位均为秒 |
| `Sandbox.connect(sandbox_id)` | `Sandbox` | 连接已有沙箱；接收沙箱 ID |
| `sbx.get_info()` | `SandboxInfo` | 查询沙箱及模板、存活时间等信息 |
| `sbx.set_timeout(timeout)` | `None` | 从当前时间起重设沙箱剩余存活时间（秒） |
| `sbx.commands.run(cmd)` | `CommandResult` | 前台执行命令，结果包含 `stdout`、`stderr` 和 `exit_code` |
| `sbx.files.write(path, data)` | `WriteInfo` | 写入单个文件，`data` 可为文本或字节 |
| `sbx.files.read(path)` | `str` | 读取文本；二进制读取使用 `format="bytes"`，返回 `bytearray` |
| `sbx.files.list(path)` | `List[EntryInfo]` | 列出目录内容 |
| `sbx.kill()` | `bool` | 销毁沙箱并释放资源 |

异步调用使用 `AsyncSandbox`，对应的网络操作需要 `await`，例如
`sbx = await AsyncSandbox.create(template)`、`await sbx.commands.run("whoami")` 和 `await sbx.kill()`。
认证配置见 [8.3](#83-环境变量说明) 和 [8.4](#84-认证信息)，模板构建见 [7.3](#73-构建模板)，
状态保存与回滚接口见 [8.5](#85-checkpoint-创建与恢复)。接口错误会抛出异常，示例程序应使用 `try/finally` 释放沙箱。

### 8.2 方式二：K8S 沙箱 Pod 创建

通过 K8S 自定义资源或直接创建沙箱 Pod，沙箱以 Pod 形式由 K8S 原生调度。

#### 8.2.1 前提条件

- K8S 模式部署完成，`cri-multiplex` 已部署并创建 RuntimeClass `e2b`（见 [6.7 可选组件：cri-multiplex](#67-可选组件cri-multiplex)）
- `ENABLE_WEBHOOK=true` 且 e2b-webhook 已部署（见 [6.8 可选组件：e2b-webhook](#68-可选组件e2b-webhook)）
- 目标模板已存在（如按 [7.3.1 快速构建](#731-快速构建create_templatepy) 默认产出的 `ubuntu-22-04-custom-1`）

#### 8.2.2 创建沙箱 Pod

webhook 通过 `generateName: spotbox-*` 与 `batch-sandbox.sandbox.opensandbox.io/pod-index` 标签识别沙箱 Pod（BatchSandbox CR 为可选的高层封装，最终也以带同样标识的 Pod 形式落地）。以下为沙箱 Pod 示例：

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: spotbox-example-0
  namespace: test
  generateName: spotbox-abc123-          # spotbox Pod 标识
  labels:
    batch-sandbox.sandbox.opensandbox.io/pod-index: "0"   # 必填: webhook objectSelector 依赖此 label
spec:
  restartPolicy: Never
  containers:
    - name: sandbox
      image: e2b.dev/k9tscfp28i8tjmm97c9b:6858033e-db33-40df-87ca-7734c94031d9
      env:
        - name: TEMPLATE_NAME            # 必填: webhook 据此调用 transform API
          value: "ubuntu-22-04-custom-1"  # 替换为实际已构建的模板别名
```

```bash
kubectl apply -f sandbox-demo.yaml
```

创建流程：

1. `kubectl` 提交沙箱 Pod，e2b-webhook 拦截 CREATE 请求
2. webhook 从 `containers[0].env` 读取 `TEMPLATE_NAME`，调用 API `POST /sandboxes/transform` 获取沙箱配置
3. webhook 将配置注入为 `e2b.dev/*` 注解，并设置 `runtimeClassName: e2b`
4. cri-multiplex 将带 `runtimeClassName: e2b` 的 Pod 调度到 E2B orchestrator，以 Firecracker 微虚拟机启动沙箱

#### 8.2.3 验证

```bash
# 查看沙箱 Pod
kubectl get pods -l batch-sandbox.sandbox.opensandbox.io/pod-index

# 查看注入的沙箱配置注解
kubectl get pod -l batch-sandbox.sandbox.opensandbox.io/pod-index \
    -o jsonpath='{.items[0].metadata.annotations}'
```

> 说明：通过 BatchSandbox CR 创建时，可用 `kubectl get batchsandbox` 查看 CR 状态。

### 8.3 环境变量说明

| 变量 | 说明 | 示例 |
|------|------|------|
| `E2B_API_URL` | E2B API 地址 | `http://<IP>:3000` |
| `E2B_HTTP_SSL` | 是否启用 SSL | `false`（本地部署） |
| `E2B_SANDBOX_URL` | SDK 访问沙箱的地址（edge） | `http://<SERVER_IP>:3002` |
| `E2B_DOMAIN` | E2B 域名 | `e2b.app` |
| `E2B_ACCESS_TOKEN` | 可选的访问令牌；部署仅提供 API Key 时不设置 | 从 `/root/.e2b/config.json` 获取非空的 `accessToken` |
| `E2B_API_KEY` | 团队 API Key | 从 `/root/.e2b/config.json` 获取 |

### 8.4 认证信息

认证信息存储在 `/root/.e2b/config.json`：

```json
{
    "accessToken": "<E2B_ACCESS_TOKEN>",
    "teamApiKey": "e2b_xxxxx"
}
```

部分 e2b-infra 版本只提供 `teamApiKey`，`accessToken` 为空或不存在；此时设置 `E2B_API_KEY` 即可，不要把空值或 `None` 写入 `os.environ`。

### 8.5 Checkpoint 创建与恢复

`sandbox.checkpoint` 用于保存运行中沙箱的内存、vCPU、设备和沙箱磁盘状态，并在**同一个沙箱内回滚**。创建期间虚机会短暂暂停，完成后继续运行；恢复会丢弃目标 checkpoint 之后的沙箱内部修改。

#### 8.5.1 前置条件与请求链路

- 按 [4.4.5](#445-python-sdk-源码安装) 安装本仓 SDK，并准备已构建的模板、API 地址和团队 API Key；
  可先用 `hasattr(Sandbox, "checkpoint")` 和 `hasattr(AsyncSandbox, "checkpoint")` 检查当前 SDK 是否提供接口。
- 宿主上的 e2b-infra orchestrator 及 Firecracker 需要支持 checkpoint / 原地恢复；只安装 SDK 不会给旧服务端增加该能力。
- SDK 所在机器应能访问 API 服务，以及 `*.e2b.app` 对应的沙箱代理入口。K8S 模式见 [6.5 配置域名访问](#65-配置域名访问)；在远程机器运行 SDK 时，也要在该机器配置解析和访问路由。

SDK 默认使用形如 `http://49984-<sandbox_id>.e2b.app` 的地址，实际域名以部署返回值为准。请求经代理到达宿主 orchestrator，由它执行 checkpoint，**沙箱内部不需要启动 checkpointd 进程**；沙箱内的 envd 仍用于命令执行和文件操作，默认端口为 49983。

这里的 49984 是沙箱地址中的逻辑路由端口，不表示服务器对外监听 `SERVER_IP:49984`。SDK 自动携带路由头和沙箱流量令牌。`is_available()` 返回 `True` 只说明宿主 checkpoint 接口应答，完整功能还需通过创建、恢复和状态校验确认。

#### 8.5.2 创建、恢复与清理示例

激活源码 SDK 虚拟环境，将下面代码保存为 `checkpoint_example.py`，替换 `SERVER_IP` 和 `TEMPLATE` 后执行 `python checkpoint_example.py`。认证文件路径也可按实际部署修改。示例会创建沙箱，并在结束或异常时销毁它。

```python
import json
import os
from time import perf_counter

from e2b import Sandbox

SERVER_IP = "<SERVER_IP>"
TEMPLATE = "ubuntu-22-04-custom-1"
CONFIG_PATH = "/root/.e2b/config.json"

os.environ["E2B_API_URL"] = f"http://{SERVER_IP}:3000"
os.environ["E2B_SANDBOX_URL"] = f"http://{SERVER_IP}:3002"
os.environ["E2B_HTTP_SSL"] = "false"
os.environ["E2B_DOMAIN"] = "e2b.app"
with open(CONFIG_PATH, encoding="utf-8") as f:
    config = json.load(f)
os.environ["E2B_API_KEY"] = config["teamApiKey"]
if config.get("accessToken"):
    os.environ["E2B_ACCESS_TOKEN"] = config["accessToken"]

# timeout 是沙箱存活时间；request_timeout 是客户端请求超时，单位均为秒。
sbx = Sandbox.create(TEMPLATE, timeout=3600, request_timeout=120)
try:
    sandbox_id = sbx.sandbox_id
    print("sandbox_id:", sandbox_id)
    if not sbx.checkpoint.is_available(request_timeout=10):
        raise RuntimeError("checkpoint 接口未就绪，请检查服务端及代理")

    # 1. 创建基线，供后续 checkpoint 建立增量链。
    root = sbx.checkpoint.create(name="root", request_timeout=120)
    print("root:", root.checkpoint_id, "mem_mode:", root.mem_mode)

    # 2. 在 tmpfs 写入并保留 8 MiB 数据，同时准备文件标记。
    # /dev/shm 需要有足够空间；此例用于功能校验，不用于精确测量脏页量。
    payload = b"A" * (8 * 1024 * 1024)
    sbx.files.write("/dev/shm/checkpoint-payload.bin", payload)
    sbx.files.write("/tmp/checkpoint-state.txt", "snapshot-1")
    sbx.commands.run("sync")

    start = perf_counter()
    target = sbx.checkpoint.create(name="snapshot-1", request_timeout=120)
    print("create wall ms:", (perf_counter() - start) * 1000)
    print("target:", target.checkpoint_id, "mem_mode:", target.mem_mode)

    # 3. 修改状态，再回滚到 snapshot-1。restore 接收 ID，而不是名称。
    sbx.files.write("/dev/shm/checkpoint-payload.bin", b"B" * len(payload))
    sbx.files.write("/tmp/checkpoint-state.txt", "after-snapshot")
    sbx.commands.run("sync")

    start = perf_counter()
    restored = sbx.checkpoint.restore(target.checkpoint_id, request_timeout=120)
    print("restore wall ms:", (perf_counter() - start) * 1000)
    if not restored:
        raise RuntimeError("服务端未确认恢复成功")

    # 4. 校验仍为原沙箱，且内存文件与文件标记均回到目标状态。
    assert sbx.sandbox_id == sandbox_id
    assert sbx.files.read("/tmp/checkpoint-state.txt") == "snapshot-1"
    assert bytes(sbx.files.read("/dev/shm/checkpoint-payload.bin", format="bytes")) == payload
    print("restore verified")

    for item in sbx.checkpoint.list(request_timeout=30):
        print(item.checkpoint_id, item.name, item.created_at, item.mem_mode)

    # 5. 用 ID 删除 checkpoint；先删目标，再删基线。
    if not sbx.checkpoint.delete(target.checkpoint_id, request_timeout=30):
        raise RuntimeError("目标 checkpoint 删除未成功")
    if not sbx.checkpoint.delete(root.checkpoint_id, request_timeout=30):
        raise RuntimeError("基线 checkpoint 删除未成功")
finally:
    sbx.kill()
```

流程为：创建沙箱 → 创建 root → 写入 8 MiB 和文件标记 → 创建 snapshot-1 → 修改状态 → 恢复 snapshot-1 → 校验 → 删除 checkpoint → 销毁沙箱。

`create wall ms` 和 `restore wall ms` 只包围各自的 SDK 调用，不包含前面的写入、`sync`、沙箱创建及后面的校验和删除；它们包含网络往返、代理、服务端处理及恢复接口的就绪等待，不能直接等同于 Firecracker 的底层快照或回滚耗时。写入 8 MiB 也不意味着实际脏页恰好为 8 MiB，guest 的文件服务和后台进程同样会修改内存。

#### 8.5.3 API 与返回信息

同步接口通过 `sbx.checkpoint` 调用：

| 方法 | 返回值 | 说明 |
|------|--------|------|
| `create(name=None, request_timeout=None)` | `CheckpointInfo` | 保存当前状态，`name` 为可选标签 |
| `restore(checkpoint_id, request_timeout=None)` | `bool` | 将当前沙箱回滚到指定 ID；失败也可能抛异常 |
| `list(request_timeout=None)` | `List[CheckpointInfo]` | 列出当前沙箱可见的 checkpoint |
| `delete(checkpoint_id, request_timeout=None)` | `bool` | 删除指定 ID；失败也可能抛异常 |
| `is_available(request_timeout=None)` | `bool` | 检查宿主 checkpoint 接口是否应答 |
| `is_running(request_timeout=None)` | `bool` | `is_available()` 的兼容名称 |

`CheckpointInfo` 包含 `checkpoint_id`、可选的 `name`、`created_at` 和 `mem_mode`。当前 SDK 的 `create()` 不填充 `created_at`，可通过 `list()` 获取服务端返回的创建时间戳（秒）。`mem_mode` 的含义见 [8.5.5](#855-增量与生命周期)。

健康检查收到 HTTP 502 时返回 `False`；请求超时会抛出 `httpx.TimeoutException`，认证错误或其他服务端错误也会抛异常，不会统一转成 `False`。

#### 8.5.4 异步调用

沿用上例的环境变量和认证配置，将沙箱操作部分改为 `AsyncSandbox`，checkpoint 方法需要 `await`：

```python
import asyncio
from e2b import AsyncSandbox


async def main():
    sbx = await AsyncSandbox.create(
        "ubuntu-22-04-custom-1", timeout=3600, request_timeout=120
    )
    try:
        if not await sbx.checkpoint.is_available(request_timeout=10):
            raise RuntimeError("checkpoint 接口未就绪")
        await sbx.files.write("/tmp/checkpoint-async.txt", "before")
        await sbx.commands.run("sync")
        target = await sbx.checkpoint.create(name="async-demo", request_timeout=120)
        await sbx.files.write("/tmp/checkpoint-async.txt", "after")
        if not await sbx.checkpoint.restore(target.checkpoint_id, request_timeout=120):
            raise RuntimeError("服务端未确认恢复成功")
        assert await sbx.files.read("/tmp/checkpoint-async.txt") == "before"
        for item in await sbx.checkpoint.list(request_timeout=30):
            print(item.checkpoint_id, item.mem_mode)
        if not await sbx.checkpoint.delete(target.checkpoint_id, request_timeout=30):
            raise RuntimeError("checkpoint 删除未成功")
    finally:
        await sbx.kill()


asyncio.run(main())
```

#### 8.5.5 增量与生命周期

- `mem_mode="incremental"` 表示内存镜像按脏页保存；`"full"` 表示保存完整 guest 内存；`None` 表示服务端未上报该字段。它描述的是内存保存方式，不能据此推断磁盘保存方式。
- 首个 checkpoint 通常需要完整基线，具体取决于服务端的根快照策略。后续 checkpoint 若持续为 `full`，应检查 Firecracker 脏页跟踪配置和服务端日志，也可能涉及基线或增量链重建；不能仅凭一个字段断定唯一原因。
- checkpoint 属于当前沙箱，存储于宿主本地；销毁沙箱会清理其 checkpoint。不要把它用作跨节点迁移、宿主重启后的持久备份，也不要把 `checkpoint_id` 传给 `Sandbox.create()`。
- 删除可能涉及增量链依赖处理，应以 `list()` 的可见结果为准，不应假设返回成功就立即释放所有关联磁盘空间。
- 回滚前停止并发写入和并行的 checkpoint / restore，按应用需要刷新缓冲。外部数据库、对象存储、挂载的外部卷和远端服务不会随沙箱一起回滚；网络连接和客户端流可能需要重新建立。

本仓同时提供另一套持久化快照 API，两者的 ID 和恢复方式不同：

| 场景 | 保存接口 | 恢复方式 | 生命周期 |
|------|----------|----------|----------|
| 当前沙箱内回滚 | `sbx.checkpoint.create()` | `sbx.checkpoint.restore(checkpoint_id)`，沙箱 ID 保持不变 | 随当前沙箱清理 |
| 保存为持久化快照，创建新沙箱 | `sbx.create_snapshot()` | `Sandbox.create(snapshot.snapshot_id)` | 成功持久化后可独立于源沙箱保留，需单独删除快照 |

#### 8.5.6 超时与故障排查

SDK 默认请求超时为 60 秒；可通过 `request_timeout=120` 覆盖某次请求，或在 `Sandbox.create(..., request_timeout=120)` 中设置返回对象的默认值。`request_timeout=0` 表示客户端不设超时，但代理和服务端仍可能设置独立超时。`Sandbox.create(timeout=3600)` 设置的是沙箱存活时间，不会把 checkpoint 请求超时改成一小时。

| 现象 | 检查与处理 |
|------|------------|
| `Sandbox` 没有 `checkpoint` 属性 | 检查当前解释器和 `e2b.__file__`，按 4.4.5 在同一环境重新安装源码；确认后续安装其他包没有替换它 |
| 健康检查超时、502 或域名无法解析 | 检查沙箱仍然存活、SDK 所在机器的域名解析、代理入口及 orchestrator；仅 API 端口 3000 可达不足以完成 checkpoint 调用 |
| 健康检查成功，但 create / restore 失败 | 查看同一 sandbox ID 的宿主 orchestrator 和 Firecracker 日志，确认服务端能力、存储空间和快照链；健康检查不验证这些条件 |
| restore 长时间不返回，日志出现 `rollback succeeded but the guest's envd never answered` | 说明底层回滚已经成功，后续 envd 就绪检查失败；分别检查 guest 是否运行、envd 状态、网络与代理可达性 |
| 日志出现 `syncing took too long` | 结合前后的 envd 重试和超时日志判断；此信息可能来自等待 envd 的超时，不代表示例中的 shell `sync` 命令耗时过长 |
| 已设置较长 `request_timeout`，仍然提前失败 | 检查服务端就绪等待和代理超时；客户端参数不能延长服务端内部截止时间 |

恢复报错或客户端超时后，沙箱可能已经完成回滚，不能据此判断它还停留在调用前的状态。先保存日志并检查沙箱状态，避免自动反复 restore；区分底层回滚耗时与 envd 就绪等待，才能判断性能瓶颈所在。

---

## 9. E2B 插件部署

将 E2B 沙箱能力集成到 OpenClaw 容器中。

### 9.1 部署插件

```bash
# Nomad 模式（Docker 容器）
./build.sh --deploy-plugin

# K8S 模式
./build.sh --deploy-plugin <pod名> <模板名> <selector> <namespace>
```

### 9.2 插件部署流程

```
[1/7] 克隆插件源码 (openclaw-sandbox-exec)
    │
    ▼
[2/7] 编译插件 (npm install && npm run build)
    │
    ▼
[3/7] 安装插件到 OpenClaw (openclaw plugins install)
    │
    ▼
[4/7] 修改 E2B SDK API 地址 (指向本地 E2B 服务)
    │
    ▼
[5/7] 注入 local-exec 配置到 openclaw.json
    │
    ▼
[6/7] 安装网络工具 (dnsmasq + socat)
    │
    ▼
[7/7] 配置 DNS 劫持 + 端口转发
```

### 9.3 插件配置参数

| 参数 | 说明 | 默认值 |
|------|------|--------|
| `target` | 容器/Pod 名 | 自动获取 |
| `template` | E2B 模板名 | `base`（Nomad）/ `openclaw`（K8S） |
| `selector` | K8S 标签选择器 | `app=openclaw-deploy-for-local-exec` |
| `namespace` | K8S 命名空间 | `default` |

> **注意**：`template` 参数需与实际已构建的模板别名一致（默认镜像构建产出为 `ubuntu-22-04-custom-1`，见 [7.3.1 快速构建](#731-快速构建create_templatepy)），否则插件创建沙箱时报 `Sandbox not found`。

---

## 10. 运维操作

### 10.1 服务管理

```bash
# 启动服务
./build.sh --start

# 停止服务
./build.sh --stop

# 重启服务
./build.sh --stop && ./build.sh --start

# 重新部署（不重启基础设施）
./build.sh --deploy
```

### 10.2 单独部署组件

```bash
./build.sh --deploy docker      # 安装 Docker & Docker Compose（需先 --download，版本以下载的组件包为准）
./build.sh --deploy nomad       # 重新部署 Nomad
./build.sh --deploy consul      # 重新部署 Consul
./build.sh --deploy postgres    # 重新部署 PostgreSQL
./build.sh --deploy harbor      # 重新部署 Harbor
./build.sh --deploy services    # 构建镜像并部署 E2B 服务（Nomad/K8S 任务 + 生成 Token）
```

### 10.3 单独卸载组件

```bash
./build.sh --remove nomad       # 卸载 Nomad
./build.sh --remove consul      # 卸载 Consul
./build.sh --remove harbor      # 卸载 Harbor
./build.sh --remove postgres    # 卸载 PostgreSQL
```

### 10.4 Harbor 项目管理

单独创建 Harbor 项目，无需重新部署 Harbor：

```bash
# 创建默认项目 e2b-orchestration
./build.sh --create-harbor-project ''

# 创建指定项目
./build.sh --create-harbor-project my-project
```

脚本会自动等待 Harbor 就绪、登录、然后创建项目。

### 10.5 Nomad 任务管理

对 Nomad 任务进行独立操作，不影响基础设施：

```bash
# 查看所有任务
./build.sh --nomad-job list

# 部署指定任务
./build.sh --nomad-job deploy redis
./build.sh --nomad-job deploy api
./build.sh --nomad-job deploy all      # 部署所有任务（构建镜像 + 部署 + 生成 Token）

# 停止任务（保留任务记录）
./build.sh --nomad-job stop api

# 启动已停止的任务
./build.sh --nomad-job start api

# 删除任务（彻底清除）
./build.sh --nomad-job delete api
```

| 操作 | 说明 | 底层命令 |
|------|------|----------|
| `deploy` | 部署任务 | `nomad job run` |
| `stop` | 停止任务（保留记录） | `nomad job stop` |
| `start` | 启动已停止的任务 | `nomad job run` |
| `delete` | 删除任务（彻底清除） | `nomad job stop -purge` |
| `list` | 查看所有任务 | `nomad job status` |

支持的任务名：`redis`、`template-manager`、`edge`、`api`、`all`（默认）

> **说明**：`all` 按组件开关动态裁剪——`ENABLE_REDIS=false` 时不含 redis、`ENABLE_EDGE=false` 时不含 edge、`ORCHESTRATOR_TYPE=systemd` 时不含 template-manager（由 `e2b-orchestrator.service` 承载，见 [4.6](#46-组件开关可选) / [4.7](#47-orchestrator-承载方式可选)）。

### 10.6 修改沙箱配置

以下以修改 `tiers` 表为例，按部署模式选择对应命令。

**修改默认超时时间**：

```bash
# Nomad 模式（默认 24 小时）
docker exec postgres psql -U postgres -d mydatabase \
    -c "UPDATE tiers SET max_length_hours = 24 WHERE id = 'base_v1';"

# K8S 模式
kubectl exec -n e2b deploy/postgres -- psql -U postgres -d mydatabase \
    -c "UPDATE tiers SET max_length_hours = 24 WHERE id = 'base_v1';"
```

**修改最大并发数**：

```bash
# Nomad 模式（默认 50）
docker exec postgres psql -U postgres -d mydatabase \
    -c "UPDATE tiers SET concurrent_instances = 50 WHERE id = 'base_v1';"

# K8S 模式
kubectl exec -n e2b deploy/postgres -- psql -U postgres -d mydatabase \
    -c "UPDATE tiers SET concurrent_instances = 50 WHERE id = 'base_v1';"
```

### 10.7 下载离线包

```bash
# x86_64
ARCH=x86 ./build.sh --download

# arm64
ARCH=arm64 ./build.sh --download
```

### 10.8 全量卸载

```bash
./build.sh --uninstall
```

### 10.9 组件更新

本节列出从源码或新 RPM 升级组件的步骤。通用前置：

```bash
# 1. 源码升级：拉取最新代码后编译（RPM 升级跳到第 2 步直接装包）
cd /path/to/KASandbox
git pull
./build.sh            # 或 ./build.sh -i 单独构建 e2b-webhook 镜像
# 需要 RPM 时，按 1.5 在打包仓库执行 rpmbuild -ba KASandbox.spec

# 2. RPM 安装后所有命令均在 /opt/e2b-infra/ 执行
cd /opt/e2b-infra
```

#### 10.9.1 Nomad 模式

**更新 api / edge / template-manager / redis**

```bash
# 单个任务热更新（无需停机，滚动替换）
./build.sh --nomad-job deploy api
./build.sh --nomad-job deploy edge
./build.sh --nomad-job deploy template-manager
./build.sh --nomad-job deploy redis

# 全部任务一起更新
./build.sh --deploy services
```

> 说明：`--nomad-job deploy` 只重跑 `rendered/<job>.hcl`，不构建镜像。`--deploy services` 用镜像内容的哈希作标签：程序有变化时构建新镜像并更换容器，没有变化时跳过构建，容器也不会重启。`.env` 中的镜像变量（如 `API_DOCKER_IMAGE`）自行写了标签时，以自行指定的镜像为准。

**更新基础设施（docker / nomad / consul / postgres / harbor）**

```bash
./build.sh --deploy docker        # 升级 docker 与 compose
./build.sh --deploy nomad         # 升级 nomad
./build.sh --deploy consul        # 升级 consul
./build.sh --deploy postgres      # 升级 postgres（会触发容器重建，注意备份）
./build.sh --deploy harbor        # 升级 harbor（含 nginx 配置）
```

#### 10.9.2 K8S 模式

**更新 E2B 服务（api / edge / postgres / harbor 等 Helm 管理组件）**

```bash
# 构建新镜像 + helm upgrade（自动滚动更新 Deployment）
./build.sh --deploy services

# 复用本地已有镜像并推送，更新 K8S 服务
cd /opt/e2b-infra
bash ./deploy.sh --type k8s     # 复用已有镜像，临时渲染 chart 并执行完整 K8S 部署
# values 和 caBundle 由部署脚本准备，不再写回 ./helm；不直接对安装目录运行 helm upgrade。

# 滚动重启指定 Deployment（镜像未变仅重启 Pod）
kubectl rollout restart deployment api -n e2b
kubectl rollout restart deployment postgres -n e2b
kubectl rollout restart deployment harbor -n e2b
```

**更新 e2b-webhook（K8S only）**

```bash
./deploy.sh deploy-webhook      # 仅重建镜像 + kubectl apply webhook manifest，不影响其它 Pod
```

**更新 cri-multiplex（K8S only）**

```bash
# 推荐直接用新包升级（systemd unit 的 ExecStart 指向 /opt/e2b-infra/bin/cri-multiplex）
rpm -Uvh KASandbox-*.aarch64.rpm
systemctl daemon-reload
systemctl restart cri-multiplex

# 或手工替换（同样要落到 /opt/e2b-infra/bin/，不要放 /usr/local/bin）
install -m 0755 /path/to/new/cri-multiplex /opt/e2b-infra/bin/cri-multiplex
systemctl restart cri-multiplex

# 验证
systemctl status cri-multiplex
curl --unix-socket /run/cri-multiplex.sock http://localhost/version
```

**更新 Orchestrator（仅 systemd 承载模式，`ORCHESTRATOR_TYPE=systemd`）**

```bash
# 推荐直接用新包升级（e2b-infra 提供 bin/orchestrator）；重启对正在运行的沙箱的影响见 10.9.5
rpm -Uvh --replacepkgs firecracker-1.14-*.aarch64.rpm e2b-infra-*.aarch64.rpm
systemctl daemon-reload
systemctl restart e2b-orchestrator.service

# 或手工替换：unit 的 ExecStart 是 bin/orchestrator-run.sh，后者 exec bin/orchestrator
install -m 0755 /path/to/new/orchestrator /opt/e2b-infra/bin/orchestrator
install -m 0755 /path/to/new/orchestrator /opt/e2b-infra/bin/template-manager   # 同一二进制两个名称
install -m 0755 /path/to/new/orchestrator-run.sh /opt/e2b-infra/bin/orchestrator-run.sh
systemctl daemon-reload
systemctl restart e2b-orchestrator.service
systemctl status e2b-orchestrator.service
journalctl -u e2b-orchestrator.service -f              # 查看日志
```

#### 10.9.3 模板与沙箱镜像

模板与沙箱镜像更新通过 Harbor + create_template.py 完成，不影响控制面组件：

```bash
# 1. 按 7.1 手动准备新沙箱镜像，再按 7.2 上传 Harbor
docker login <SERVER_IP>:30443 -u admin
docker tag ubuntu:22.04-custom <SERVER_IP>:30443/e2b-orchestration/ubuntu:22.04-custom
docker push <SERVER_IP>:30443/e2b-orchestration/ubuntu:22.04-custom

# 2. 构建新模板（模板别名递增，不覆盖旧模板）
python3 create_template.py --server-ip <SERVER_IP> --harbor-ip <SERVER_IP>

# 3. 已运行沙箱不受影响，新建沙箱自动使用新模板
python3 create_sandbox.py --server-ip <SERVER_IP> --template <新模板别名>
```

#### 10.9.4 更新策略对比

| 组件 | Nomad 模式 | K8S 模式 | 是否需停机 |
|------|-----------|----------|-----------|
| api | `--nomad-job deploy api` | `--deploy services`（helm upgrade） | 否（滚动） |
| edge | `--nomad-job deploy edge` | 同上 | 否（滚动） |
| template-manager | `--nomad-job deploy template-manager` | `systemd` 模式见 10.9.2；k8s 模式由 helm 管理 | 否 |
| orchestrator（systemd） | 同 template-manager | `systemctl restart e2b-orchestrator.service` | 短暂中断，对沙箱的影响见 10.9.5 |
| e2b-webhook | 不支持 | `./deploy.sh deploy-webhook` | 否 |
| cri-multiplex | 不支持 | `systemctl restart cri-multiplex` | 短暂中断 |
| postgres / harbor / consul / nomad | `--deploy <name>` | `kubectl rollout restart` 或 helm upgrade | postgres/harbor 短暂 |
| 沙箱镜像 / 模板 | `create_template.py` | 同左 | 否 |

> **建议**：生产环境升级前先备份 postgres 数据（`docker exec postgres pg_dump -U postgres mydatabase > backup.sql` 或 `kubectl exec -n e2b deploy/postgres -- pg_dump ...`），再按上表顺序逐个升级，每升一级验证沙箱创建/连接正常。

#### 10.9.5 升级 e2b-infra 的影响与步骤

升级 e2b-infra 需要重启 orchestrator，对已有沙箱的影响如下：

| 重启前的状态 | 重启期间和重启后 |
|---|---|
| 正在运行的沙箱 | 最多等待 10 分钟，期间可以正常使用，也可以暂停；到时仍在运行的会被终止，不能恢复 |
| 已暂停的沙箱 | 重启后可以恢复，内存和磁盘内容不变，原有进程继续运行 |
| 快照（checkpoint）与模板 | 重启后可以继续用来创建沙箱 |

重启期间本节点不接收新沙箱，重启后还需约 30 秒才会重新接收，这段时间创建沙箱可能返回 503。没有沙箱在运行时，重启只需几秒。

以上结果在 aarch64、Nomad 模式下由 2026.30-64 升级到 2026.30-80（同时换用 `firecracker-1.14`）时测得，跨度更大的升级请先在测试环境验证。K8S 模式的步骤相同，尚未实测。

升级步骤：

```bash
# 1. 暂停需要保留的沙箱（SDK 的 pause()）

# 2. 升级软件包，两个包放在同一条命令里（下载位置见 4.1）
rpm -Uvh firecracker-1.14-*.rpm e2b-infra-*.rpm

# 3. 更新服务文件并重启 orchestrator，有沙箱在运行时最多等待 10 分钟
cd /opt/e2b-infra
install -m 644 e2b-orchestrator.service /etc/systemd/system/
systemctl daemon-reload
systemctl restart e2b-orchestrator

# 4. 更新 api 与 edge
./build.sh --deploy services
```

升级不会改变 `/root/.e2b/config.json` 中的 API Key。

> **KASandbox 1.1.6 及更早版本**有两点不同，建议先升级 KASandbox（会覆盖 `.env`，请先备份）：
>
> - 重启 orchestrator 会立即终止正在运行的沙箱，不等待。
> - `./build.sh --deploy services` 发现同名镜像就跳过构建，api 与 edge 仍是旧程序。需要先执行 `docker rmi -f <SERVER_IP>:30443/e2b-orchestration/{api,client-proxy,db-migrator}`，再执行第 4 步，最后用 `./build.sh --nomad-job stop` 和 `start` 重启 `api`、`edge` 两个任务（停止 edge 时任务名写 `client-proxy`）。

---

## 11. 常见问题

### 11.1 部署脚本失败（Nomad 403 错误）

**现象**：

```
Error submitting job: Unexpected response code: 403 (Permission denied)
```

**原因**：Nomad 未完全启动。

**解决**：

```bash
# 检查 Nomad 端口
ss -tlnp | grep 4646

# 等待后重试
./build.sh --deploy

# 仍失败则重启
./build.sh --stop && ./build.sh --start
```

### 11.2 模板构建失败（连接拒绝）

**现象**：

```
BuildException: dial tcp xxx:5008: connect: connection refused
```

**原因**：Template Manager 内存不足。

**解决**：增加 Template Manager 资源（需与节点实际规格匹配，如 32GB 内存机器可设 16384）：

- 方式一（推荐）：修改 `.env` 中 `TEMPLATE_MANAGER_RESOURCES_MEMORY_MB` / `TEMPLATE_MANAGER_LIMITS_MEMORY_MB`（如 16384）后重新部署 `./build.sh --deploy services`
- 方式二：通过 Nomad Web 界面编辑任务资源：

```hcl
resources {
    memory = 16384
    cpu    = 4096
}
```

### 11.3 Consul 启动失败

**原因**：代理干扰。

**解决**：关闭系统代理后重启。

### 11.4 API 部署失败

**原因**：PostgreSQL 连接异常。

**解决**（Nomad 模式，详见 [5.3 启动服务](#53-启动服务)；K8S 模式，详见 [6.3 Master 节点部署](#63-master-节点部署)（步骤三））：

```bash
# 检查 PostgreSQL 状态
docker exec -it postgres psql -U postgres -d mydatabase -c "\q"

# 重启 PostgreSQL
docker restart postgres
```

K8S 模式下：

```bash
# 检查 PostgreSQL Pod
kubectl get pods -n e2b -l app=postgres

# 检查持久化目录
ls -ld /data/postgres

# 重启 Pod
kubectl delete pod -n e2b -l app=postgres
```

### 11.5 Template 启动失败

**原因**：`.env` 配置缺失。

**解决**：确保 `.env` 中包含：

```bash
export API_NODE_POOL=api
```

### 11.6 Harbor 镜像拉取失败

docker 登录、推送和拉取镜像都使用 30443 端口。报 `server gave HTTP response to HTTPS client` 时，说明用了 2900 端口，改为 30443 即可，原因见 [5.4](#54-harbor-协议配置)。

**Nomad 模式**：

```bash
# 检查 docker 是否信任 Harbor 证书
ls /etc/docker/certs.d/<SERVER_IP>:30443/

# 手动登录
docker login <SERVER_IP>:30443 -u admin -p "${HARBOR_PASSWORD}"
```

**K8S 模式**：

```bash
# 检查 containerd 证书
ls /etc/containerd/certs.d/<IP>:30443/

# 检查 containerd 配置
grep -A5 "<IP>:30443" /etc/containerd/config.toml

# 手动登录
nerdctl login <SERVER_IP>:30443 -u admin -p "${HARBOR_PASSWORD}"
```

### 11.7 K8S 域名解析失败

```bash
# 检查 dnsmasq
dig *.e2b.app @127.0.0.1

# 检查 CoreDNS
kubectl get configmap coredns -n kube-system -o yaml | grep rewrite

# 检查 Ingress
kubectl get ingress -n e2b
kubectl describe ingress wildcard-e2b-app -n e2b

# 检查 Ingress Controller 端口
kubectl get svc ingress-nginx-controller -n ingress-nginx
```

### 11.8 升级 e2b-infra 后找不到 Firecracker

**现象**：部署时报 `/opt/e2b-infra/bin/firecracker` 不存在，或创建沙箱失败；安装 e2b-infra 时也可能报 `/fc-versions/v1.14.4/arm64/firecracker is needed by e2b-infra`。

**原因**：机器上的 `firecracker-1.14` 早于 1.14.4-7，没有把程序安装到 `/fc-versions`，`bin/firecracker` 成了空链接。

**解决**：从 e2b-infra 所在的构建目录下载 `firecracker-1.14`，升级后重启 orchestrator：

```bash
rpm -q firecracker-1.14
rpm -Uvh firecracker-1.14-*.rpm
/opt/e2b-infra/bin/firecracker --version      # 应输出 Firecracker v1.14.4
systemctl restart e2b-orchestrator
```

包版本正确但文件仍不存在时，说明 `/fc-versions` 下的文件被删除过，执行 `rpm -Uvh --replacepkgs firecracker-1.14-*.rpm` 重新安装。

---

## 12. 命令速查

| 操作 | Nomad 模式 | K8S 模式 |
|------|-----------|----------|
| 下载组件 | `./build.sh --download` | `./build.sh --download` |
| 安装 | `./build.sh --install` | `./build.sh --k8s <node> --install` |
| 启动 | `./build.sh --start` | `./build.sh --k8s <node> --start` |
| 停止 | `./build.sh --stop` | `./build.sh --stop` |
| 部署 Worker | - | `./deploy-worker.sh worker1` |
| 上传镜像到 Harbor | `docker push <IP>:30443/...` | `docker push <IP>:30443/...` |
| 构建模板 | `python3 create_template.py` | `python3 create_template.py` |
| 创建沙箱（SDK） | `python3 create_sandbox.py --server-ip <IP>` | `python3 create_sandbox.py --server-ip <IP>` |
| 创建沙箱（K8S Pod） | - | `kubectl apply -f sandbox-demo.yaml` |
| 部署 E2B 插件 | `./build.sh --deploy-plugin` | `./build.sh --deploy-plugin <pod> <模板> <selector> <ns>` |
| 重新部署服务 | `./build.sh --deploy` | `./build.sh --deploy` |
| 单独部署组件 | `./build.sh --deploy <comp>` | `./build.sh --deploy <comp>` |
| 单独卸载组件 | `./build.sh --remove <comp>` | `./build.sh --remove <comp>` |
| Nomad 任务管理 | `./build.sh --nomad-job <op> <job>` | - |
| 修改沙箱配置 | `docker exec postgres psql ...` | `kubectl exec ...` |
| 下载离线包 | `ARCH=arm64 ./build.sh --download` | `ARCH=arm64 ./build.sh --download` |
| 全量卸载 | `./build.sh --uninstall` | `./build.sh --uninstall` |

---

## 附录 A：环境变量全览

按用途分组汇总文档中出现的全部配置项，统一在 `.env` 中设置。

**部署基础**

| 变量 | 说明 | 默认值 |
|------|------|--------|
| `SERVER_IP` | 本机 IP，必须修改 | 无（必填） |
| `DEPLOY_MODE` | 部署模式 | `nomad`（`nomad` 或 `k8s`） |
| `ARCH` | 架构（下载离线包用） | 自动探测（`x86` / `arm64`） |

**Harbor**

| 变量 | 说明 | 默认值 |
|------|------|--------|
| `HARBOR_HTTP_PORT` | Harbor HTTP 端口 | `2900` |
| `HARBOR_HTTPS_PORT` | Harbor HTTPS 端口 | `30443` |
| `HARBOR_USERNAME` | Harbor 登录用户名 | `admin` |
| `HARBOR_PASSWORD` | Harbor admin 密码 | 无（必填） |
| `REGISTRY_PROJECT` | 镜像仓库项目名 | `e2b-orchestration` |

**PostgreSQL**

| 变量 | 说明 | 默认值 |
|------|------|--------|
| `POSTGRES_PORT` | PostgreSQL 端口 | `5432` |
| `POSTGRES_USER` | 数据库用户 | `postgres` |
| `POSTGRES_PASSWORD` | 数据库密码 | `local` |
| `POSTGRES_DOCKER_IMAGE` | 镜像名 | `postgres` |
| `POSTGRES_CONNECTION_STRING` | 连接串 | `postgresql://postgres:local@<IP>:5432/mydatabase?sslmode=disable` |
| `POSTGRES_URL` | K8S 模式下 API/迁移器访问 postgres 的地址（`ENABLE_POSTGRES=false` 时改为外部实例地址） | `postgres.e2b.svc.cluster.local` |

**存储后端**

| 变量 | 说明 | 默认值 |
|------|------|--------|
| `STORAGE_PROVIDER` | 存储后端（`MooncakeBucket` 时需配置 Mooncake，见 [4.5 Mooncake 配置（可选）](#45-mooncake-配置可选)） | `Local` |
| `SANDBOX_STORAGE_BACKEND` | 沙箱元数据存储后端（`redis` / `memory`）；`ENABLE_REDIS=false` 时强制降为 `memory` | `redis` |

**模板存储压缩**（见 [4.8 模板存储压缩配置（可选）](#48-模板存储压缩配置可选)）

| 变量 | 说明 | 默认值 |
|------|------|--------|
| `COMPRESS_ENABLED` | 是否开启模板与快照存储压缩（`true` / `false`） | `false` |
| `COMPRESS_TYPE` | 压缩算法（`lz4` / `zstd`，区分大小写） | `lz4` |
| `COMPRESS_LEVEL` | 压缩档位（整数；仅 `zstd` 生效，必须显式设为 `1`–`4`） | `2`（`.env` 预置） |

**大页内存**（见 [4.9 关闭大页内存（可选）](#49-关闭大页内存可选)）

| 变量 | 说明 | 默认值 |
|------|------|--------|
| `E2B_USE_HUGE_PAGES` | 有效布尔值覆盖 Firecracker 版本判断；关闭时在 API 与构建进程均设置 `false`，旧模板需重建 | 空（按版本判断） |

**组件开关**（见 [4.6 组件开关（可选）](#46-组件开关可选)）

| 变量 | 说明 | 默认值 |
|------|------|--------|
| `ENABLE_POSTGRES` | 是否部署内置 PostgreSQL（`false` 时使用外部实例） | `true` |
| `ENABLE_REDIS` | 是否部署内置 Redis（`false` 时组件降级运行） | `true` |
| `ENABLE_EDGE` | 是否部署 edge / Client Proxy（`false` 时 `*.e2b.app` 域名路由不可用） | `true` |
| `ENABLE_API` | 是否部署内置 api（仅 K8S 模式；`false` 时 API 由外部承载） | `true` |

**Orchestrator 承载**（见 [4.7 Orchestrator 承载方式（可选）](#47-orchestrator-承载方式可选)）

| 变量 | 说明 | 默认值 |
|------|------|--------|
| `ORCHESTRATOR_TYPE` | 宿主机 Orchestrator 的管理方式（`systemd` / `nomad` raw_exec）；K8S 仅支持 `systemd` | `.env` 预置 `systemd`；未设置时 K8S 为 `systemd`，Nomad 为 `nomad` |
| `ORCHESTRATOR_STATIC_NODES` | systemd 模式静态发现清单，格式 `node1=ip1,node2=ip2` | 空（systemd 模式下，Nomad 单机可留空，其他情况必填） |

**Mooncake（仅 `STORAGE_PROVIDER=MooncakeBucket` 时需要）**

| 变量 | 说明 | 默认值 |
|------|------|--------|
| `MOONCAKE_MASTER_ADDR` | 集群 Master 地址（固定节点） | 无（必填） |
| `MOONCAKE_METADATA_SERVER` | 元数据服务地址（固定节点） | 无（必填） |
| `MOONCAKE_LOCAL_HOSTNAME` | 本地节点 IP（自动获取，可显式覆盖） | Nomad raw_exec：`$${attr.unique.network.ip-address}`；systemd：wrapper 解析本机 IP |
| `MC_TCP_BIND_ADDRESS` | 本地绑定地址（自动获取，无需设置） | 同上 |
| `MOONCAKE_LOCAL_BUFFER_SIZE` | 本地缓冲区大小 | `536870912`（512MB） |
| `MOONCAKE_GLOBAL_SEGMENT_SIZE` | 全局段大小 | `0` |
| `MOONCAKE_PROTOCOL` | 传输协议 | `ub` |
| `MC_URMA_TRANS_MODE` | URMA 传输模式 | `RM` |
| `MOONCAKE_DEVICE_NAME` | 设备名 | `bonding_dev_0` |
| `MC_LOG_ENABLE` | 启用日志 | `1` |
| `MC_LOG_DIR` | 日志目录 | `/var/log/mooncake` |
| `MC_LOG_LEVEL` | 日志级别 | `TRACE` |
| `MC_STORE_LOCAL_HOT_CACHE_USE_SHM` | 热缓存使用共享内存 | `0` |
| `MC_STORE_LOCAL_HOT_BLOCK_SIZE` | 热缓存块大小 | `67108864`（64MB） |
| `MC_STORE_LOCAL_HOT_ADMISSION_THRESHOLD` | 热缓存准入阈值 | `1` |
| `MC_SLICE_SIZE` | 分片大小 | `1048576`（1MB） |
| `MC_WORKERS_PER_CTX` | 每上下文工作线程数 | `8` |
| `MC_MAX_WR` | 最大写并发 | `4` |
| `MOONCAKE_UPLOAD_SIGNING_SECRET` | 上传 URL 的 HMAC 密钥（多副本共用同一入口时必填） | 空（进程内随机生成） |
| `MOONCAKE_UPLOAD_MAX_BYTES` | 单次上传体积上限（字节） | `10737418240`（10GiB） |

**已有 K8S 集群上的 KASandbox 组件配置**

| 变量 | 说明 | 默认值 |
|------|------|--------|
| `CNI_PLUGINS_VERSION` | cri-multiplex 沙箱使用的 CNI 插件版本（`k8s-deploy.sh download-cni`） | `v1.9.1` |
| `KUBELET_FLAGS_FILE` | kubelet 配置文件路径（cri-multiplex 用） | `/var/lib/kubelet/kubeadm-flags.env` |
| `ENABLE_WEBHOOK` | 是否启用 e2b-webhook | `false` |
| `WEBHOOK_REQUIRE_API_POOL` | webhook Deployment 是否强制 `node-role.kubernetes.io/<API_NODE_POOL>` | `false` |
| `CUBE_API_URL` / `CUBE_TEAM_ID` | CubeProvider（见 cube 指南 §8.4） | 空 |
| `API_NODE_POOL` | API 节点池名（Template 启动需配置） | - |

**E2B 客户端环境变量**（SDK / 脚本中设置，见 [8.3 环境变量说明](#83-环境变量说明)）

| 变量 | 说明 | 示例 |
|------|------|------|
| `E2B_API_URL` | E2B API 地址 | `http://<IP>:3000` |
| `E2B_HTTP_SSL` | 是否启用 SSL | `false` |
| `E2B_SANDBOX_URL` | SDK 访问沙箱的地址（edge） | `http://<SERVER_IP>:3002` |
| `E2B_DOMAIN` | E2B 域名 | `e2b.app` |
| `E2B_ACCESS_TOKEN` | 访问令牌 | 取自 `/root/.e2b/config.json` |
| `E2B_API_KEY` | 团队 API Key | 取自 `/root/.e2b/config.json` |

---

## 附录 B：组件端口与地址

> 端口默认值均可在 `.env` 中调整，此处为默认配置。

| 组件 | 端口 / 地址 | 模式 | 说明 |
|------|-------------|------|------|
| API Service | `3000` | 通用 | 沙箱管理 API 入口（`API_PORT`） |
| Client Proxy（edge/session） | `3002` | 通用 | 沙箱连接代理，配合 `*.e2b.app` 域名（`EDGE_PROXY_PORT`） |
| Edge API | `3001` | 通用 | 内部集群端点（`EDGE_API_PORT`，K8S Service 名 `edge-api`） |
| Template Manager / Orchestrator | `5008` | 通用 | 模板构建与沙箱生命周期管理（`TEMPLATE_MANAGER_PORT` / `ORCHESTRATOR_PORT`） |
| API gRPC | `5009` | 通用 | API gRPC 端口（`API_GRPC_PORT`） |
| Nomad | `4646` | Nomad | 调度器，Web UI（`NOMAD_PORT`） |
| Consul HTTP | `8500` | Nomad | Consul 服务发现（`CONSUL_HTTP_PORT`） |
| Consul DNS | `8600` | Nomad | dnsmasq 通过 `server=/consul/127.0.0.1#8600` 解析 consul 域 |
| Harbor HTTP | `2900` | 通用 | 健康检查与网页访问（`HARBOR_HTTP_PORT`） |
| Harbor HTTPS | `30443` | 通用 | docker 登录、推送和拉取镜像（`HARBOR_HTTPS_PORT`） |
| PostgreSQL | `5432` | 通用 | 元数据存储（`POSTGRES_PORT`） |
| Redis | `6379` | 通用 | 缓存 / 会话存储（`REDIS_PORT`） |
| docker-reverse-proxy | `5000` | 通用 | Harbor 镜像代理（`DOCKER_REVERSE_PROXY_PORT`） |
| Loki | `3100` | 通用 | 日志聚合（`LOKI_SERVICE_PORT`） |
| OTEL Collector gRPC | `4317` | 通用 | 遥测收集（`OTEL_COLLECTOR_GRPC_PORT`） |
| ClickHouse | `9010` | 可选 | 分析存储（`CLICKHOUSE_SERVER_PORT`） |
| cri-multiplex | `/run/cri-multiplex.sock` | K8S 可选 | CRI gRPC 多路复用器 socket |
| e2b-webhook Service | `443 → 8443` | K8S 可选 | 准入控制器 Service |
| envd | `49983`（沙箱内） | 通用 | 沙箱内守护进程，供 SDK 操作沙箱 |
| Checkpoint API | `49984`（逻辑路由端口） | 通用 | 经沙箱域名代理，由宿主 orchestrator 应答；无需在 guest 内监听 |
| Mooncake Master | `50055` | 可选 | 分布式内存语义层 Master（`MOONCAKE_MASTER_ADDR`） |
| Mooncake Metadata | `8015` | 可选 | 元数据服务（`MOONCAKE_METADATA_SERVER`） |
| dnsmasq | `5353` | 通用 | 本地 DNS（`DNS_PORT`） |

---

## 附录 C：目录结构

### C.1 源码仓库 `deploy/`

```
deploy/
├── .env                      # 环境变量配置（必须修改 SERVER_IP）
├── build.sh                  # 主部署脚本（安装/启动/停止/卸载/部署）
├── k8s-deploy.sh             # 已有集群上的辅助配置（cri-multiplex / 域名等）
├── deploy-worker.sh          # K8S Worker 节点部署脚本
├── remote-worker-setup.sh    # Worker 远程初始化脚本（deploy-worker.sh 调用）
├── check-env.sh              # 部署前环境检查脚本
├── create_sandbox.py         # 沙箱创建脚本
├── create_template.py        # 模板创建脚本
├── patch_e2b.py              # E2B SDK 兼容性补丁
├── README.md                 # 项目说明
├── DEPLOY_DESIGN.md          # 部署设计文档
├── e2b-orchestrator.service  # Orchestrator systemd unit（ORCHESTRATOR_TYPE=systemd 时安装）
├── orchestrator-run.sh       # Orchestrator systemd wrapper 脚本
├── common.sh                 # 公共函数（日志输出等）
├── dep/                      # 部署依赖资源
│   ├── harbor.cnf            # Harbor SSL 证书配置模板
│   ├── ingress-nginx.yaml    # Ingress Controller 手动安装参考清单
│   ├── wildcard-ingress.yaml # K8S Ingress 规则（*.e2b.app 域名）
│   └── openclaw.yaml         # OpenClaw 配置
└── nomad/                    # Nomad 任务定义
    ├── api.hcl               # API 服务任务
    ├── edge.hcl              # Edge/Client Proxy 任务
    ├── redis.hcl             # Redis 任务
    └── template-manager.hcl  # Template Manager 任务
```

### C.2 部署目标目录 `/opt/e2b-infra/`

通过 RPM 包安装（先 `rpm -ivh KASandbox-*.aarch64.rpm`，再 `rpm -ivh firecracker-1.14-*.aarch64.rpm e2b-infra-*.aarch64.rpm`）后落地：脚本与 `deploy/` 结构基本一致，`bin/` 下的编排二进制、`*.Dockerfile` 与迁移来自 e2b-infra：

```
/opt/e2b-infra/
├── .env                      # 环境变量配置（必须修改 SERVER_IP）
├── build.sh                  # 主部署脚本
├── k8s-deploy.sh             # 已有集群上的辅助配置（cri-multiplex / 域名等）
├── deploy.sh                 # K8S 部署执行脚本
├── deploy-worker.sh          # Worker 节点部署脚本
├── deploy-e2b-plugin.sh      # E2B 插件部署脚本
├── remote-worker-setup.sh    # Worker 远程初始化脚本
├── check-env.sh              # 环境检查脚本
├── create_sandbox.py         # 沙箱创建脚本
├── create_template.py        # 模板创建脚本
├── patch_e2b.py              # E2B SDK 补丁
├── init-client.sh            # 客户端初始化脚本
├── install-nomad.sh          # Nomad 安装脚本
├── install-consul.sh         # Consul 安装脚本
├── uninstall-nomad.sh        # Nomad 卸载脚本
├── uninstall-consul.sh       # Consul 卸载脚本
├── start-server.sh           # Nomad Server 启动脚本
├── start-client.sh           # Nomad Client 启动脚本
├── run-nomad.sh              # Nomad 运行脚本
├── run-consul.sh             # Consul 运行脚本
├── e2b-orchestrator.service  # Orchestrator systemd unit（ORCHESTRATOR_TYPE=systemd 时安装）
├── orchestrator-run.sh       # Orchestrator wrapper（安装后复制到 bin/）
├── harbor.cnf                # Harbor SSL 证书配置模板（dep/ 副本）
├── openclaw.yaml             # OpenClaw 配置（dep/ 副本）
├── ingress-nginx.yaml        # Ingress Controller 手动安装参考清单（dep/ 副本）
├── wildcard-ingress.yaml     # Ingress 规则（dep/ 副本）
├── README.md / DEPLOY_DESIGN.md
├── bin/                      # 二进制与 Dockerfile（根 build.sh 打包）
│   ├── api.Dockerfile        # API 服务镜像构建文件
│   ├── client-proxy.Dockerfile
│   ├── e2b-webhook.Dockerfile
│   ├── db-migrator.Dockerfile
│   ├── migrations/           # PostgreSQL 迁移 SQL 文件
│   ├── migrations-clickhouse/ # ClickHouse 迁移 SQL 文件
│   ├── api                   # API 服务二进制
│   ├── orchestrator          # Orchestrator 二进制
│   ├── client-proxy          # Client Proxy 二进制
│   ├── envd                  # envd 二进制
│   ├── e2b-webhook           # Webhook 二进制
│   ├── migrator              # 数据库迁移工具
│   ├── seed-db               # 数据库种子工具
│   ├── fc-netns-exec         # 网络命名空间工具
│   └── cri-multiplex         # CRI 多路复用器二进制
├── dep/                      # 部署依赖脚本（原始副本，build.sh 引用）
│   ├── deploy.sh / main.py / nginx.conf / init-client.sh
│   ├── install-nomad.sh / install-consul.sh
│   ├── uninstall-nomad.sh / uninstall-consul.sh
│   ├── start-server.sh / start-client.sh / run-nomad.sh / run-consul.sh
│   ├── deploy-e2b-plugin.sh / harbor.cnf / openclaw.yaml
│   └── ingress-nginx.yaml / wildcard-ingress.yaml
├── helm/                     # Helm 部署模板
│   ├── Chart.yaml            # Helm Chart 定义
│   ├── values-template.yaml  # Helm values 模板
│   └── templates/
│       ├── api.yaml          # API 服务 Deployment
│       ├── edge.yaml         # Edge/Client-Proxy Deployment
│       ├── postgres.yaml     # PostgreSQL Deployment
│       └── redis.yaml        # Redis Deployment
└── nomad/                    # Nomad 任务定义
    ├── api.hcl / edge.hcl / redis.hcl / template-manager.hcl
```

> **说明**：`dep/` 保留原始副本供 `build.sh --install` 引用；`bin/` 与 `helm/` 由 RPM 打包进入 `/opt/e2b-infra/`，不属于源码 `deploy/`。
