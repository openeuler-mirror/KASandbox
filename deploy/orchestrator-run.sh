#!/bin/bash
# e2b-orchestrator / template-manager systemd wrapper
# 职责：加载 /opt/e2b-infra/.env → 解析节点标识与本机 IP → 映射兼容环境变量 → 启动进程
# 双模式：DEPLOY_MODE=nomad|k8s（由 .env 提供，默认 nomad）
#   - nomad：NODE_ID 通过 Nomad agent 查询（对齐 nomad 插值 ${node.unique.name}）
#   - k8s  ：NODE_ID = 主机名（对齐 Downward API spec.nodeName；
#            kubelet --hostname-override 场景须在 .env 显式配置 NODE_ID）
set -euo pipefail

E2B_DIR="/opt/e2b-infra"

# 加载 .env 并全部导出（orchestrator 依赖的数据库/存储/OTEL 等变量均在其中）
cd "$E2B_DIR"
set -a
# shellcheck disable=SC1091
source ./.env
set +a

# ---- 解析本机 IP ----
# 多节点集群中 .env 的 SERVER_IP 可能是其他节点（如 Master）地址，不能直接作为 Mooncake 本机地址
resolve_local_ip() {
    # 1) .env 显式指定（多网卡场景）
    if [ -n "${NODE_LOCAL_IP:-}" ]; then
        echo "$NODE_LOCAL_IP"
        return
    fi
    # 2) 默认路由出接口地址
    local ip
    ip=$(ip -4 route get 1.1.1.1 2>/dev/null | sed -n 's/.*src \([0-9.]\+\).*/\1/p' | head -n1 || true)
    # 3) 兜底：SERVER_IP（单机场景 == 本机）
    echo "${ip:-${SERVER_IP:-127.0.0.1}}"
}

# ---- 解析 NODE_ID（沙箱归属标识，必须与集群发现侧一致）----
resolve_node_id() {
    if [ -n "${NODE_ID:-}" ]; then
        echo "$NODE_ID"
        return
    fi
    if [ "${DEPLOY_MODE:-nomad}" = "k8s" ]; then
        hostname
        return
    fi
    # Nomad 模式：查询本机 Nomad agent 取 client 节点名（严格对齐插值 ${node.unique.name}）
    local nomad_addr="${NOMAD_ADDR:-http://127.0.0.1:4646}"
    local node_name=""
    local args=(-sf --max-time 3 "${nomad_addr}/v1/agent/self")
    if [ -n "${NOMAD_ACL_TOKEN:-}" ]; then
        args=(-H "X-Nomad-Token: ${NOMAD_ACL_TOKEN}" "${args[@]}")
    fi
    node_name=$(curl "${args[@]}" 2>/dev/null | jq -r '.config.NodeName // empty' 2>/dev/null || true)
    if [ -z "$node_name" ]; then
        node_name=$(hostname -s)
        printf 'WARN: 无法从 Nomad agent 获取 config.NodeName，NODE_ID 回退为 %s；请确认 ORCHESTRATOR_STATIC_NODES 的节点名一致，或在 .env 显式设置 NODE_ID。\n' "$node_name" >&2
    fi
    echo "$node_name"
}

LOCAL_IP="$(resolve_local_ip)"
export NODE_ID="$(resolve_node_id)"
export HOST_IP="$LOCAL_IP"
export LOCAL_IP="$LOCAL_IP"

# ---- 宿主机进程的环境变量映射（.env 显式配置优先）----
# Redis 可选：ENABLE_REDIS=false 时清空注入地址（触发代码内 ErrRedisDisabled 降级），存储后端强制 memory
if [ "${ENABLE_REDIS:-true}" != "true" ]; then
    unset REDIS_URL REDIS_CLUSTER_URL REDIS_ENDPOINT
    if [ "${SANDBOX_STORAGE_BACKEND:-redis}" = "redis" ]; then
        SANDBOX_STORAGE_BACKEND="memory"
    fi
    export SANDBOX_STORAGE_BACKEND
# K8S 模式 redis 走集群内 Service（.env 的 *.service.consul 为 nomad/consul 寻址，K8S 节点不可解析）
elif [ "${DEPLOY_MODE:-nomad}" = "k8s" ]; then
    case "${REDIS_URL:-}" in
        ""|*.service.consul|*.service.consul:*)
            # 集群 DNS（*.svc.cluster.local）对宿主机不可见，且 redis Service 为 headless（无 ClusterIP），
            # 经 apiserver 取 redis Endpoints 节点地址（redis 为 hostNetwork 部署，地址稳定）
            redis_host=$(kubectl get endpoints redis -n e2b -o jsonpath='{.subsets[0].addresses[0].ip}' 2>/dev/null || true)
            export REDIS_URL="${redis_host:-redis.e2b.svc.cluster.local}:${REDIS_PORT:-6379}" ;;
    esac
# Nomad mode: .env keeps REDIS_URL as a bare host and REDIS_ENDPOINT carries host:port for the Nomad jobs, but the
# orchestrator dials REDIS_URL as host:port, so add REDIS_PORT when the address has no port
elif [ -n "${REDIS_URL:-}" ] && ! [[ "$REDIS_URL" =~ :[0-9]+$ ]]; then
    export REDIS_URL="${REDIS_URL}:${REDIS_PORT:-6379}"
fi
export MOONCAKE_LOCAL_HOSTNAME="${MOONCAKE_LOCAL_HOSTNAME:-$LOCAL_IP}"
export MC_TCP_BIND_ADDRESS="${MC_TCP_BIND_ADDRESS:-$LOCAL_IP}"
export CONSUL_TOKEN="${CONSUL_TOKEN:-${CONSUL_ACL_TOKEN:-}}"
export GCP_DOCKER_REPOSITORY_NAME="${GCP_DOCKER_REPOSITORY_NAME:-${HARBOR_HOST:-}}"
export API_SECRET="${API_SECRET:-${EDGE_API_SECRET:-}}"
export ORCHESTRATOR_SERVICES="${ORCHESTRATOR_SERVICES:-orchestrator,template-manager}"
# Harbor 自签 CA：Go（go-containerregistry）经 SSL_CERT_FILE 加载
if [ -z "${SSL_CERT_FILE:-}" ] && [ -f /etc/harbor/certs/harbor.crt ]; then
    export SSL_CERT_FILE=/etc/harbor/certs/harbor.crt
fi

# 独立挂载命名空间隔离（对齐 K8s DaemonSet HostToContainer）：
# 1. 禁用内置 isolateNetNSDir，避免对 /run/netns 执行 MS_PRIVATE 切断宿主机 -> slave 的 e2b-* 传播；
# 2. unshare 之前先让 /run/netns 成为 shared 挂载点。否则 orchestrator 启动后，宿主机首次执行 ip netns add 时
#    iproute2 会把 /run/netns 绑定挂载到自身，新挂载传播进来盖住已建好的 ns-*，这些网络槽全部失效。
#    做法与 iproute2 一致：--rbind 会带上已有的 cni-* 等挂载，不会遮盖；/run 先设为 shared，宿主机删除这些
#    netns 时上下两层才会一起卸载。已经是挂载点时不再绑定，避免每次重启多叠一层；
# 3. 绑定前卸载旧版本 orchestrator 异常退出后残留在宿主机上的 ns-*，否则绑定后同一文件有两层挂载，启动回收
#    无法删除。仍有实例在运行时跳过（Nomad raw_exec 的进程名为 template-manager），避免卸掉正在使用的网络槽；
# 4. 通过 unshare --mount --propagation slave 阻断 orchestrator -> 宿主机的挂载传播，防止模板构建临时
#    loop/ext4 挂载被并发容器继承而损坏超级块，同时保持宿主机 cri-multiplex e2b-* 单向传播进进程。
export ORCHESTRATOR_ISOLATE_NETNS_DIR="${ORCHESTRATOR_ISOLATE_NETNS_DIR:-false}"
NETNS_DIR="${E2B_NETNS_DIR:-/run/netns}"
mkdir -p "$NETNS_DIR"
if mountpoint -q "$NETNS_DIR"; then
    mount --make-shared "$NETNS_DIR"
else
    mount --make-shared "$(dirname "$NETNS_DIR")"
    pgrep -f '/(orchestrator|template-manager) --port' >/dev/null || \
        find "$NETNS_DIR" -maxdepth 1 -regex '.*/ns-[0-9][0-9]*' -exec umount -l {} + 2>/dev/null || true
    mount --rbind "$NETNS_DIR" "$NETNS_DIR"
    mount --make-rshared "$NETNS_DIR"
fi

exec unshare --mount --propagation slave -- "$E2B_DIR/bin/orchestrator" --port "${TEMPLATE_MANAGER_PORT:-5008}"
