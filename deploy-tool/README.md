# KASandbox 一键部署工具

在 openEuler ARM64 节点上离线安装和管理 KASandbox、E2B Runtime、Cube 和 AgentENV。[kasandbox-deploy](https://gitcode.com/yuqixu/kasandbox-deploy) 提供部署命令和交互菜单，[kasandbox-package](https://gitcode.com/yuqixu/kasandbox-package) 提供 RPM、镜像、安装脚本和校验清单。

**部署 E2B Runtime 或 AgentENV 前，必须先安装 KASandbox。** Cube 本机模式可独立部署。完成离线包准备和校验后，部署 E2B 请按第 3 步操作，部署 Cube 或 AgentENV 请查看[其他安装方式](#其他安装方式)。

## 1. 在联网机器上准备离线包

安装 Git 和 Git LFS，在同一目录下执行以下命令。打包前确认 `git lfs pull` 成功，否则 RPM 和镜像可能只有指针文件。

```bash
git lfs install
git clone https://gitcode.com/yuqixu/kasandbox-deploy.git
git clone https://gitcode.com/yuqixu/kasandbox-package.git
git -C kasandbox-package lfs pull
tar --exclude=.git --exclude=envinfo.txt -cf kasandbox-offline.tar kasandbox-deploy kasandbox-package
```

将 `kasandbox-offline.tar` 复制到目标节点的 `/home/`。首次安装 Harbor 需要 `e2b/harbor/*.tgz`，请保留 `kasandbox/` 和 `e2b/` 两个同级目录。

## 2. 在目标节点上校验

以下命令以 **root** 身份在 **openEuler 24.03 LTS SP4、aarch64** 节点执行。确保 `python3` 为 **3.11 或更高版本**；`./kasandbox` 启动脚本会校验版本，低于 3.11 时直接报错退出。离线前备好系统依赖或可用的本地 DNF 源。

```bash
cd /home
tar -xf kasandbox-offline.tar
cd /home/kasandbox-deploy
python3 --version
./kasandbox doctor
./kasandbox check-bundle --bundle /home/kasandbox-package
```

`doctor` 列出缺少的命令和设备，按所选产品补齐依赖。`check-bundle` 校验本地制品，完整包应显示四项 `OK`。单独校验 E2B 可加 `--product e2b`。首次安装 Harbor 时，还要单独核对其子目录下的校验清单。

```bash
(cd /home/kasandbox-package/e2b/harbor && sha256sum -c SHA256SUMS)
```

| 部署目标 | 安装前准备 |
| --- | --- |
| KASandbox / E2B | 已有 Kubernetes 集群，目标节点为 `Ready`，root 可使用 `kubectl`、`helm`、`crictl` 和 `ctr`。首次部署 Harbor 默认要求 Docker ≥ 25.0.5、Compose ≥ 2.40.2。E2B 还需 `/dev/kvm` 和匹配内核的 `nbd` 模块 |
| Cube 本机部署 | `/dev/kvm`、Docker 服务端 ≥ 25、Compose v2、XFS 数据目录。若 `/data` 为 XFS，工具会自动创建 `/data/cubelet` |
| AgentENV | 已完成 KASandbox 安装，Harbor 可用。另需 Kubernetes 1.30+、本机节点 Ready、`/dev/kvm`、匹配内核的 `ublk_drv`。若缺少 `wheels/requirements.txt`，提前安装 E2B Python SDK。另需准备下文的模板和 Webhook 镜像 |

## 3. 安装并验证 E2B

在 `/home/kasandbox-deploy` 运行 `./kasandbox` 打开交互菜单。用方向键选择产品，按 `Enter` 安装。离线包路径直接回车即可使用 `/home/kasandbox-package/<产品名>`。

1. 选择 **KASandbox**，确认安装计划，等待基础组件和 Harbor 安装完成。
2. 选择 **E2B Runtime**，用空格切换可选组件，按 `Enter` 确认，再检查安装计划。集群已有 Ingress 控制器时可取消 `ingress-nginx`。启用 `cri-multiplex` 会切换容器运行时入口并重启 kubelet。
3. 安装完成后按 `Q` 退出，检查服务和 API。

```bash
./kasandbox status
kubectl get pods -n e2b
systemctl is-active e2b-orchestrator
curl -fsS http://127.0.0.1:13000/health
```

确认服务 Pod 全部就绪、Orchestrator 返回 `active`、健康检查成功。以上检查覆盖控制面。要验证沙箱内的命令执行，还需一个 `READY` 模板。

### 创建第一个 E2B 沙箱

已有可用模板时，直接使用其 ID。首次构建时，若 Harbor 缺少模板底图，先导入离线镜像。

```bash
docker load -i /home/kasandbox-package/e2b/images/openeuler-24.03-custom.tar
./kasandbox templates
```

在 Harbor 页按 `P`，填写 `docker load` 输出的本地镜像名，仓库填 `openeuler`，标签填 `24.03-custom`。推送成功后按 `Tab` 切到 E2B，按 `B` 使用刚推送的完整镜像地址构建，按 `R` 刷新并记下就绪模板的 ID。

以下示例使用节点上已安装的 E2B Python SDK 和部署时同步的凭据。输入模板 ID，看到 `sandbox-ok` 即可确认命令执行成功。脚本会自动销毁本次创建的沙箱。

```bash
python3 -c '
import os
from kasandbox_deploy.engine.template_e2b import api_base

url, key = api_base()
if not key:
    raise SystemExit("未找到 E2B API Key，请检查 SDK 凭据同步步骤")
os.environ.update(E2B_API_URL=url, E2B_API_KEY=key, E2B_DOMAIN="e2b.app", E2B_HTTP_SSL="false")
from e2b import Sandbox

template = input("请输入 READY 模板 ID > ").strip()
if not template:
    raise SystemExit("模板 ID 不能为空")
sandbox = Sandbox.create(template, timeout=120)
try:
    print(sandbox.commands.run("printf sandbox-ok", timeout=30).stdout)
finally:
    sandbox.kill()
'
```

## 其他安装方式

以下命令均在部署工具目录执行。若离线包放在其他位置，给 `install` 加上 `--bundle /实际路径/kasandbox-package`。

**通过命令行安装 E2B**，可用以下命令代替第 3 步的菜单操作。示例包含入口控制器、CRI 多运行时接入和 Pod 准入组件。命令行只安装 `--optional` 明确列出的可选组件，请按需删减。

```bash
./kasandbox install --product kasandbox
./kasandbox install --product e2b --optional ingress_nginx,cri_multiplex,e2b_webhook
```

**单独部署 Cube**，本机模式下安装完成后检查 Cube API。

```bash
./kasandbox install --product cube
curl -fsS http://127.0.0.1:3000/health
```

### 部署 AgentENV

**先安装 KASandbox，再安装 AgentENV。** 首次部署时执行以下命令。若已完成 KASandbox 安装且 Harbor 可用，可跳过此步。

```bash
./kasandbox install --product kasandbox
```

AgentENV 安装器自动补装基础 RPM 时会跳过 Harbor 部署。请先确认 Harbor 可用，再准备以下两类镜像。

- **模板底图**。使用本机可访问的完整 OCI 地址，默认底图为 `openeuler:24.03`。需要从离线包导入并推送时，先准备 Docker 并登录有推送权限的 Harbor 项目。
- **Webhook**。若包内缺少 `agentenv/images/agentenv-webhook-arm64.tar`，请先确认 containerd 的 `k8s.io` 命名空间已有 Chart 指定的镜像或可复用的兼容镜像。可用 `ctr -n k8s.io images ls | grep webhook` 查看，并对照 `agentenv/helm/values.yaml` 核对。

复制示例配置，将 `context`、`node` 和 `image` 设置为当前集群上下文、本机节点名和模板底图地址。

```bash
kubectl config current-context
kubectl get nodes
cp /home/kasandbox-package/agentenv/agentenv.toml.example ./agentenv.toml
vi ./agentenv.toml
```

在维护窗口停止投递并排空沙箱后执行安装。`--drained` 表示操作者已完成排空。

```bash
./kasandbox install --product agentenv --config ./agentenv.toml --drained
```

安装过程会分别用模板 ID 和别名验证 Pod 生命周期及 SDK 命令执行。用 `./kasandbox status` 查看验收步骤结果。

## 常用操作与排障

| 需要做什么 | 操作 |
| --- | --- |
| 查看安装步骤和步骤 ID | `./kasandbox plan --product e2b` |
| 核对端口 | `./kasandbox ports` 检查预设之间的冲突，用 `ss -lntup` 查看本机实际监听 |
| 管理模板、监控沙箱或压测 | 运行 `./kasandbox`，按 `Tab` 切换到功能区。压测页的清理操作可能删除当前后端已有实例，请在隔离环境使用 |
| 处理 LFS 指针 | 在联网机器上重新执行 `git -C kasandbox-package lfs pull`，重新打包、传输并校验 |
| SHA256 校验失败 | 对照失败文件检查包版本和传输完整性，重新获取对应制品后再校验 |
| 定位安装失败 | 运行 `./kasandbox status`，按提示查看 `/var/log/kasandbox-installer/` 下的步骤日志 |
| 从失败步骤重试 | 修复原因后，在原安装命令后加 `--resume-from <步骤ID>`。AgentENV 需重新执行完整安装命令 |
| 查看命令参数 | `./kasandbox install --help`。自动化安装可用 `--yes` 跳过确认，排障可加 `--verbose` |
| 升级时处理已有 `.env` 配置 | 交互安装会在 `env_migrate` 步骤询问是否迁移用户修改过的配置；自动化可用 `--env-migration=migrate` 或 `--env-migration=new`（`--yes` 未指定时默认 `migrate`） |
| 卸载指定产品 | 例如 `./kasandbox uninstall --product e2b`。先备份配置与数据，确认卸载计划后再执行。默认会停止 Harbor 容器（保留数据）并删除 `e2b` 命名空间；Harbor 处理方式可用 `--harbor=stop\|remove\|keep` 选择。AgentENV 卸载也需排空后加 `--drained` |

### 卸载时的 Harbor 选项

`./kasandbox uninstall` 默认 `--harbor=stop`：停止 Harbor 容器但保留 `/data` 等持久化数据，并删除本工具部署的 `e2b` 命名空间资源（检测到共享 Webhook 等外部占用时会保留运行并跳过删除）。可用 `--harbor` 选择以下行为：

| 取值 | Harbor 行为 |
| --- | --- |
| `stop`（默认） | 停止 Harbor 容器，保留数据 |
| `remove` | 移除 Harbor 容器（`docker compose down --remove-orphans`），保留数据 |
| `keep` | 保持 Harbor 容器运行，不改动 |

更多说明见[上游中文使用指南](https://atomgit.com/openeuler/KASandbox/tree/master/docs/zh)。
