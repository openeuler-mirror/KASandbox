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

# 仅在部署或启动 API 前调用；Nomad 始终部署 API，ENABLE_API 仅控制 K8S chart。
validate_orchestrator_static_nodes() {
    local deploy_mode="$1"
    [ "${ORCHESTRATOR_TYPE:-}" = "systemd" ] || return 0
    if [ "$deploy_mode" = "k8s" ] && [ "${ENABLE_API:-true}" != "true" ]; then
        return 0
    fi
    local static_nodes="${ORCHESTRATOR_STATIC_NODES:-}"
    if [ -z "${static_nodes//[[:space:]]/}" ]; then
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
