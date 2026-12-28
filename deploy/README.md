# E2B 部署工具

本目录包含 E2B 基础设施部署、已有 Kubernetes 集群上的节点配置和沙箱模板工具。Kubernetes 集群需由用户自行安装并配置。

## 使用说明

完整的安装、部署、升级、验证、故障排查和模板操作说明请参阅：

- [用户指南](../docs/zh/e2b_user_guide.md)
- [Android 沙箱用户指南](../docs/zh/e2b_android_user_guide.md)
- [Python SDK 源码安装](../docs/zh/e2b_user_guide.md#445-python-sdk-源码安装)
- [SDK 常用接口](../docs/zh/e2b_user_guide.md#815-sdk-常用接口)
- [关闭大页内存](../docs/zh/e2b_user_guide.md#49-关闭大页内存可选)（配置位置、优先级、生效步骤及宿主机大页池处理）

开始使用前：

1. 复制并填写部署环境配置：`.env`
2. 按用户指南中的部署模式选择 Nomad 或 Kubernetes 流程；Kubernetes 模式要求集群及目标节点已就绪，部署机器上的 kubectl 可正常访问集群
3. 不要将包含密码、Token 或 API Key 的本地配置提交到仓库

Orchestrator 仅支持直接运行宿主机二进制：Kubernetes 模式使用 `e2b-orchestrator.service`；Nomad 模式可选 systemd 或 `raw_exec` Job。Kubernetes 模式需配置 `ORCHESTRATOR_TYPE=systemd` 和 `ORCHESTRATOR_STATIC_NODES`，不构建或部署 orchestrator 容器镜像。

部署或启动 API 时，systemd 模式必须填写 `ORCHESTRATOR_STATIC_NODES="node1=192.0.2.1,node2=192.0.2.2"`（节点名须与 orchestrator 的 `NODE_ID` 一致），Kubernetes 与 Nomad 均适用。仅构建镜像、初始化数据库、部署独立 webhook、安装 worker，以及 Kubernetes 下 `ENABLE_API=false` 的场景不要求该清单。停止、卸载和下载等操作允许使用旧的承载方式配置；重新部署前仍需更新为支持的配置。

## 主要入口

| 文件 | 用途 |
| --- | --- |
| `build.sh` | 主机依赖、服务和部署流程入口 |
| `k8s-deploy.sh` | 在已有集群上配置域名访问、cri-multiplex 等辅助组件 |
| `deploy-worker.sh` | 在已加入集群的 Worker 节点上部署 KASandbox 组件 |
| `deploy.sh` | 部署 E2B 服务和 Helm Chart |
| `build_prod.py` | 构建 E2B 沙箱模板 |
| `create_sandbox.py` | 创建沙箱实例 |
| `create_template.py` | 创建模板 |
| `android/android-deploy.sh` | Android (StratoVirt) 节点使能、镜像初始化、推送与卸载 |
| `android/create_android_template.py` | 构建并验证 Android 14/15/16 模板与沙箱 |

## 配置

`.env` 仅用于本地部署，不应提交。模板和变量说明见用户指南（`docs/zh/e2b_user_guide.md`）的配置章节。

常用的敏感配置包括：

- `POSTGRES_CONNECTION_STRING`
- `HARBOR_PASSWORD`
- `NOMAD_ACL_TOKEN`
- `E2B_ACCESS_TOKEN`
- `E2B_API_KEY`

## 目录结构

```text
deploy/
├── build.sh                  # 主管理脚本
├── deploy.sh                 # K8S 部署执行脚本
├── k8s-deploy.sh             # 已有集群上的辅助组件和域名配置
├── deploy-worker.sh          # K8S Worker 节点部署
├── remote-worker-setup.sh    # Worker 远程安装（分发至目标节点执行）
├── common.sh                 # 公共函数（日志输出等）
├── check-env.sh              # 部署前环境检查
├── .env                      # 环境变量配置
├── e2b-orchestrator.service  # orchestrator systemd unit
├── orchestrator-run.sh       # orchestrator systemd wrapper
├── install-/run-/start-/init-/uninstall-*.sh   # Nomad/Consul 生命周期脚本
├── build_prod.py
├── create_sandbox.py
├── create_template.py
├── nomad/                    # Nomad Job 定义
├── android/                  # Android (StratoVirt) 使能/初始化/卸载与模板脚本
└── dep/                      # 部署资源（镜像包/证书/Ingress 配置）
    ├── harbor.cnf
    ├── ingress-nginx.yaml
    ├── wildcard-ingress.yaml
    └── openclaw.yaml
```
