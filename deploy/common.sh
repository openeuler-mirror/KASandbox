#!/usr/bin/env bash
# 公共输出函数库：build.sh 与 deploy.sh 共用（source 引入，勿直接执行）
# info/success/warn 输出带颜色与图标；error 输出后 exit 1（等价原 deploy.sh 预期的 err 语义）
info() {
    echo -e "\033[34mℹ️ $*\033[0m"
}
success() {
    echo -e "\033[32m✅ $*\033[0m"
}
error() {
    echo -e "\033[31m❌ $*\033[0m"
    exit 1
}
warn() {
    echo -e "\033[33m⚠️ $*\033[0m"
}

# orchestrator 直接运行在宿主机：K8S 使用 systemd，Nomad 可使用 raw_exec Job。
# 必须在部署模式确定后调用，避免旧配置重新启用已移除的容器化链路。
configure_orchestrator_type() {
    local deploy_mode="$1"
    ORCHESTRATOR_TYPE="${ORCHESTRATOR_TYPE:-}"
    if [ -z "${ORCHESTRATOR_TYPE:-}" ]; then
        case "$deploy_mode" in
            k8s) ORCHESTRATOR_TYPE=systemd ;;
            nomad) ORCHESTRATOR_TYPE=nomad ;;
        esac
    fi
    case "$deploy_mode:$ORCHESTRATOR_TYPE" in
        k8s:systemd|nomad:systemd|nomad:nomad) ;;
        *) error "不支持 DEPLOY_MODE=${deploy_mode} / ORCHESTRATOR_TYPE=${ORCHESTRATOR_TYPE}：K8S 仅支持 systemd，Nomad 支持 nomad（raw_exec）或 systemd；不支持容器化 orchestrator" ;;
    esac
    export ORCHESTRATOR_TYPE
}

# 仅在部署或启动 API 前调用；Nomad 始终部署 API，ENABLE_API 仅控制 K8S chart。
validate_orchestrator_static_nodes() {
    local deploy_mode="$1"
    [ "${ORCHESTRATOR_TYPE:-}" = "systemd" ] || return 0
    if [ "$deploy_mode" = "k8s" ] && [ "${ENABLE_API:-true}" != "true" ]; then
        return 0
    fi
    local static_nodes="${ORCHESTRATOR_STATIC_NODES:-}"
    if [ -z "${static_nodes//[[:space:]]/}" ]; then
        if [ "$deploy_mode" = "nomad" ] && [ -n "${SERVER_IP:-}" ]; then
            # 节点名与 run-nomad.sh 写入的 Nomad 节点名、orchestrator-run.sh 的回退值一致
            export ORCHESTRATOR_STATIC_NODES="${NODE_ID:-$(hostname -s)}=$SERVER_IP"
            info "ORCHESTRATOR_STATIC_NODES 未配置，按单机部署使用 $ORCHESTRATOR_STATIC_NODES；还有其他节点时，请在 .env 中填写完整清单"
            return 0
        fi
        error "部署 systemd 模式 API 必须配置 ORCHESTRATOR_STATIC_NODES，格式：node1=192.0.2.1,node2=192.0.2.2（节点名须与 orchestrator 的 NODE_ID 一致）"
    fi
}

# 默认架构检测：x86_64→x86_64，aarch64/arm64→arm64，其他→unknown（通过 echo 返回，调用方用 $(detect_default_arch) 接收）
detect_default_arch() {
    case "$(uname -m)" in
        x86_64)        echo "x86_64" ;;
        aarch64|arm64) echo "arm64" ;;
        *)             echo "unknown" ;;
    esac
}

# 统一的 Harbor registry 键（host:port）：build.sh 的证书目录/镜像前缀/harbor_get_url 与
# deploy-worker.sh 的 CERT_SRC 共用，避免证书落点与镜像引用的 key 不一致。
# HARBOR_HOST 优先（.env 默认已含端口）；未带端口时补 HTTPS 端口；
# 未设置时回退 $1:${HARBOR_HTTPS_PORT:-30443}（$1 缺省为 HOST_IP，build.sh 场景；
# deploy-worker.sh 显式传 SERVER_IP）。
harbor_registry_key() {
    local registry="${HARBOR_HOST:-${1:-${HOST_IP:-}}:${HARBOR_HTTPS_PORT:-30443}}"
    case "$registry" in
        *:*) ;;
        *) registry="$registry:${HARBOR_HTTPS_PORT:-30443}" ;;
    esac
    printf '%s\n' "$registry"
}
