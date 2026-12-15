#!/bin/bash
set -euo pipefail
# Deployment controls come from CLI arguments. .env supplies service runtime settings.
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
source "$SCRIPT_DIR/common.sh"
source "$SCRIPT_DIR/cni-config.sh"
source "$SCRIPT_DIR/worker-common.sh"
declare -A WORKER_CNI_SUBNETS=() CLI_OPTIONS=()
NODES=()
DEPLOY_FAILED=()
WORKER_FILES=(build.sh common.sh init-client.sh orchestrator-run.sh e2b-orchestrator.service
              k8s-deploy.sh cni-config.sh worker-common.sh remote-worker-setup.sh)

parse_args() {
    NODES=()
    CLI_OPTIONS=()
    while [ "$#" -gt 0 ]; do
        case "$1" in
            -h|--help) show_usage; exit 0 ;;
            -p|--parallel|--switch-kubelet) CLI_OPTIONS["$1"]=true; shift ;;
            --env-file|--infra-src|--cni-subnet|--cni-subnets|--cni-enabled|--ready-timeout|--namespace|\
            --smoke-pod-config|--local-storage-dirs|--ssh-timeout|--wait-timeout|\
            --kubectl-timeout|--cert-src|--harbor-cert|--api-token|--http-proxy|\
            --cri-multiplex-bin|--orchestrator-address|--kubelet-flags-file)
                if [ "$#" -lt 2 ] || [ -z "$2" ] || [[ "$2" == -* ]]; then
                    log_error "$1 缺少参数值"; return 1
                fi
                CLI_OPTIONS["$1"]="$2"
                shift 2 ;;
            --) shift; NODES+=("$@"); break ;;
            -*) log_error "未知参数: $1"; return 1 ;;
            *) NODES+=("$1"); shift ;;
        esac
    done
    local option node
    for option in --ready-timeout --ssh-timeout --wait-timeout --kubectl-timeout; do
        if [[ -v CLI_OPTIONS[$option] ]] && [[ ! "${CLI_OPTIONS[$option]}" =~ ^[1-9][0-9]*$ ]]; then
            log_error "$option 须为正整数"; return 1
        fi
    done
    for node in "${NODES[@]}"; do
        [[ "$node" =~ ^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$ ]] || { log_error "无效节点名: $node"; return 1; }
    done
    if [[ -v CLI_OPTIONS[--cni-subnet] && -v CLI_OPTIONS[--cni-subnets] ]]; then
        log_error "--cni-subnet 与 --cni-subnets 不能同时使用"; return 1
    fi
    if [[ -v CLI_OPTIONS[--cni-enabled] ]]; then
        case "${CLI_OPTIONS[--cni-enabled]}" in
            true|false) ;;
            *) log_error "--cni-enabled 须为 true/false"; return 1 ;;
        esac
        if [ "${CLI_OPTIONS[--cni-enabled]}" = false ] && [[ -v CLI_OPTIONS[--cni-subnet] || -v CLI_OPTIONS[--cni-subnets] ]]; then
            log_error "--cni-enabled=false 不能与 --cni-subnet/--cni-subnets 同时使用"; return 1
        fi
    fi
}

load_worker_config() {
    ENV_FILE="${CLI_OPTIONS[--env-file]:-/opt/e2b-infra/.env}"
    [ -f "$ENV_FILE" ] || { log_error "Master 配置不存在: $ENV_FILE（可用 --env-file 指定）"; return 1; }
    source "$ENV_FILE" || return 1
    configure_orchestrator_type k8s
    # Ignore legacy deployment environment variables, including ones in an old .env.
    SSH_KEY="${HOME}/.ssh/id_rsa"
    SSH_OPTS="-o StrictHostKeyChecking=no -o ConnectTimeout=5 -o ServerAliveInterval=15 -o ServerAliveCountMax=3 -o BatchMode=yes"
    SSH_CONTROL_PATH="${HOME}/.ssh/ctrl-%h-%p-%r"
    SSH_MUX_OPTS="-o ControlMaster=auto -o ControlPath=${SSH_CONTROL_PATH} -o ControlPersist=60"
    SSH_CMD_TIMEOUT="${CLI_OPTIONS[--ssh-timeout]:-1800}"
    WAIT_TIMEOUT="${CLI_OPTIONS[--wait-timeout]:-3600}"
    KUBECTL_TIMEOUT="${CLI_OPTIONS[--kubectl-timeout]:-60}"
    # 与 build.sh 共用 common.sh 的 harbor_registry_key()：HARBOR_HOST 未带端口时补 HTTPS
    # 端口，否则 CERT_SRC 指向的证书目录与 Master 实际落点 certs.d/<host>:<port> 不一致
    REGISTRY="$(harbor_registry_key "${SERVER_IP:-}")"
    CERT_SRC="${CLI_OPTIONS[--cert-src]:-/etc/containerd/certs.d/${REGISTRY}}"
    INFRA_SRC="${CLI_OPTIONS[--infra-src]:-/home/e2b}"
    DEPLOY_DIR=/opt/e2b-infra
    HARBOR_CERTS="${CLI_OPTIONS[--harbor-cert]:-/etc/harbor/certs/harbor.crt}"
    E2B_API_TOKEN="${CLI_OPTIONS[--api-token]:-/root/.e2b/config.json}"
    HTTP_PROXY="${CLI_OPTIONS[--http-proxy]:-}"
    CRI_MULTIPLEX_BIN="${CLI_OPTIONS[--cri-multiplex-bin]:-/opt/e2b-infra/bin/cri-multiplex}"
    CRI_MULTIPLEX_ORCHESTRATOR="${CLI_OPTIONS[--orchestrator-address]:-localhost:5008}"
    KUBELET_FLAGS_FILE="${CLI_OPTIONS[--kubelet-flags-file]:-/var/lib/kubelet/kubeadm-flags.env}"
    E2B_CNI_SUBNET="${CLI_OPTIONS[--cni-subnet]:-}"
    E2B_CNI_SUBNETS="${CLI_OPTIONS[--cni-subnets]:-}"
    WORKER_CNI_ENABLED=false
    WORKER_CNI_SPECIFIED=false
    WORKER_SWITCH_KUBELET="${CLI_OPTIONS[--switch-kubelet]:-false}"
    WORKER_READY_TIMEOUT="${CLI_OPTIONS[--ready-timeout]:-180}"
    WORKER_NAMESPACE="${CLI_OPTIONS[--namespace]:-e2b}"
    WORKER_SMOKE_POD_CONFIG="${CLI_OPTIONS[--smoke-pod-config]:-}"
    WORKER_LOCAL_STORAGE_DIRS="${CLI_OPTIONS[--local-storage-dirs]:-}"
    PARALLEL=1
    if [[ -v CLI_OPTIONS[--parallel] || -v CLI_OPTIONS[-p] ]]; then PARALLEL=0; fi
}

# ========== 颜色定义 ==========
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[0;33m'
CYAN='\033[0;36m'
BOLD='\033[1m'
NC='\033[0m'

log_info()  { echo -e "${GREEN}[✓]${NC} $*"; }
log_warn()  { echo -e "${YELLOW}[!]${NC} $*"; }
log_error() { echo -e "${RED}[✗]${NC} $*" >&2; }
log_step()  { echo -e "${CYAN}${BOLD}[$1]${NC} $2"; }
log_header(){ echo -e "\n${BOLD}${CYAN}===== $1 =====${NC}"; }

# ========== 函数：SSH 连接管理 ==========
ssh_open() {
    local host="$1"
    mkdir -p "${HOME}/.ssh"
    ssh -i "$SSH_KEY" $SSH_OPTS $SSH_MUX_OPTS "root@${host}" "exit" 2>/dev/null || true
}

ssh_close() {
    local host="$1"
    ssh -i "$SSH_KEY" $SSH_OPTS $SSH_MUX_OPTS -O exit "root@${host}" 2>/dev/null || true
}

ssh_run() {
    timeout -k 10 "$SSH_CMD_TIMEOUT" ssh -i "$SSH_KEY" $SSH_OPTS $SSH_MUX_OPTS "root@$1" "${@:2}"
}

scp_to() {
    local host="$1"
    shift
    timeout -k 10 "$SSH_CMD_TIMEOUT" scp -i "$SSH_KEY" $SSH_OPTS $SSH_MUX_OPTS "$@"
}

# ========== 函数：获取节点 IP ==========
get_node_ip() {
    local node="$1"
    timeout -k 5 "$KUBECTL_TIMEOUT" kubectl get node "$node" -o jsonpath='{.status.addresses[?(@.type=="InternalIP")].address}'
}

# ========== 函数：配置 SSH 免密 ==========
setup_ssh_key() {
    local node="$1"
    local node_ip
    node_ip=$(get_node_ip "$node") || return 1
    [ -n "$node_ip" ] || return 1
    mkdir -p "${HOME}/.ssh" || return 1

    if [ ! -f "$SSH_KEY" ]; then
        log_warn "SSH 密钥不存在，正在生成: $SSH_KEY"
        ssh-keygen -t rsa -b 4096 -f "$SSH_KEY" -N "" -q || return 1
        log_info "SSH 密钥已生成"
    fi

    if [ ! -f "${SSH_KEY}.pub" ]; then
        log_warn "SSH 公钥不存在，正在从私钥导出: ${SSH_KEY}.pub"
        ssh-keygen -y -f "$SSH_KEY" > "${SSH_KEY}.pub" || return 1
    fi

    if ssh -i "$SSH_KEY" $SSH_OPTS "root@${node_ip}" "exit" 2>/dev/null; then
        log_info "SSH 免密已配置: root@${node_ip}"
    else
        log_warn "配置 SSH 免密登录: root@${node_ip} ..."
        ssh-copy-id -i "${SSH_KEY}.pub" "root@${node_ip}" 2>/dev/null
    fi
}

# ========== 函数：串行预备 SSH 免密 ==========
# 在进入并行阶段前，一次性生成密钥并逐个节点分发免密，避免并行子 shell
# 并发 ssh-keygen 或交互式 ssh-copy-id 造成竞态/卡死。
prepare_ssh_keys() {
    local nodes=("$@")
    mkdir -p "${HOME}/.ssh"

    if [ ! -f "$SSH_KEY" ]; then
        log_warn "SSH 密钥不存在，正在生成: $SSH_KEY"
        ssh-keygen -t rsa -b 4096 -f "$SSH_KEY" -N "" -q
        log_info "SSH 密钥已生成"
    fi

    if [ ! -f "${SSH_KEY}.pub" ]; then
        log_warn "SSH 公钥不存在，正在从私钥导出: ${SSH_KEY}.pub"
        ssh-keygen -y -f "$SSH_KEY" > "${SSH_KEY}.pub"
    fi

    for node in "${nodes[@]}"; do
        # 分发失败不中断，交由后续 deploy_node 快速失败并计入失败节点
        setup_ssh_key "$node" || log_warn "节点 $node 免密配置未完成，稍后将跳过或失败"
    done
}

# ========== 函数：前置检查 ==========
# CNI 启用规则：
#   - 显式 --cni-enabled=true：无子网映射也启用，适用于已手工配置 CNI 的节点
#     （k8s-deploy.sh 保留已有 conflist；目录为空时回落默认子网并告警）；
#   - 显式 --cni-enabled=false（不可与子网参数同用）：强制不启用；
#   - 显式 --cni-subnet/--cni-subnets：启用并按映射为各节点生成；
#   - 未指定任何 CNI 选项：沿用 Master .env 的 CRI_MULTIPLEX_CNI_ENABLED /
#     E2B_CNI_SUBNET；.env 未设置则 worker 默认不启用（不强制写入 false）。
prepare_cni_subnets() {
    local node entry subnet
    local -a entries=()
    WORKER_CNI_SUBNETS=()
    local cni_requested="${CLI_OPTIONS[--cni-enabled]:-}"
    if [ -n "$cni_requested" ] || [ -n "${E2B_CNI_SUBNET:-}" ] || [ -n "${E2B_CNI_SUBNETS:-}" ]; then
        WORKER_CNI_SPECIFIED=true
    fi
    if [ "$cni_requested" = false ]; then
        # 与子网参数同用已在 parse_args 拒绝；此时不生成映射，直接禁用
        WORKER_CNI_ENABLED=false
        return 0
    fi
    if [ -z "${E2B_CNI_SUBNET:-}" ] && [ -z "${E2B_CNI_SUBNETS:-}" ]; then
        # 无子网映射：尊重显式 --cni-enabled=true（手工配置 CNI 的节点），否则不启用
        if [ "$cni_requested" = true ]; then
            WORKER_CNI_ENABLED=true
        else
            WORKER_CNI_ENABLED=false
        fi
        return 0
    fi
    WORKER_CNI_ENABLED=true
    if [ -n "${E2B_CNI_SUBNETS:-}" ]; then
        if [[ "$E2B_CNI_SUBNETS" == *, || "$E2B_CNI_SUBNETS" == *$'\n'* ]]; then
            log_error "--cni-subnets 须为单行、逗号分隔的 node=IPv4/CIDR 列表，不能以逗号结尾"
            return 1
        fi
        IFS=, read -r -a entries <<< "$E2B_CNI_SUBNETS"
        for entry in "${entries[@]}"; do
            if [[ ! "$entry" =~ ^([a-z0-9][a-z0-9.-]*)=([^=]+)$ ]]; then
                log_error "无效的 --cni-subnets 项: $entry（格式 node=IPv4/CIDR，逗号分隔）"
                return 1
            fi
            node="${BASH_REMATCH[1]}"; subnet="${BASH_REMATCH[2]}"
            if [[ -v WORKER_CNI_SUBNETS[$node] ]]; then
                log_error "--cni-subnets 节点重复: $node"
                return 1
            fi
            WORKER_CNI_SUBNETS[$node]="$subnet"
        done
    elif [ "$#" -eq 1 ]; then
        WORKER_CNI_SUBNETS[$1]="$E2B_CNI_SUBNET"
    else
        log_error "批量部署须传入 --cni-subnets，如 worker1=10.240.4.0/22,worker2=10.240.8.0/22"
        return 1
    fi
    e2b_cni_validate_subnets "${WORKER_CNI_SUBNETS[@]}" || return 1
    for node in "$@"; do
        if [[ ! -v WORKER_CNI_SUBNETS[$node] ]]; then
            log_error "--cni-subnets 缺少节点: $node"
            return 1
        fi
    done
}

# 只检查 Master 本地清单并提示登记；不修改配置或自动重部署 API。
warn_worker_static_nodes() {
    local node entry registered
    local entries=() missing=()
    IFS=',' read -r -a entries <<< "${ORCHESTRATOR_STATIC_NODES:-}"
    for node in "$@"; do
        registered=false
        for entry in "${entries[@]}"; do
            entry="${entry//[[:space:]]/}"
            if [[ "$entry" == *=* ]] && [ "${entry%%=*}" = "$node" ] && [ -n "${entry#*=}" ]; then
                registered=true
                break
            fi
        done
        if [ "$registered" = false ]; then
            missing+=("$node")
            log_warn "$node 未登记到 ORCHESTRATOR_STATIC_NODES；若实际 NODE_ID 使用此节点名，API 无法发现或调度该节点。"
        fi
    done
    if [ "${#missing[@]}" -gt 0 ]; then
        log_warn "请在 Master 的 $ENV_FILE 中补充 nodeName=InternalIP（例如 ${missing[0]}=InternalIP），key 须与节点实际 NODE_ID 一致，然后执行 ./build.sh --deploy 更新 API 配置。"
    fi
}

preflight_check() {
    local tool file directory
    log_step "预检" "检查本地环境..."
    for tool in kubectl ssh scp rpm timeout jq; do
        command -v "$tool" >/dev/null 2>&1 || { log_error "$tool 未安装"; return 1; }
    done
    [ -f "$ENV_FILE" ] && [ -n "${SERVER_IP:-}" ] || { log_error "须提供已配置 SERVER_IP 的 $ENV_FILE"; return 1; }
    [ "$ORCHESTRATOR_TYPE" = systemd ] || { log_error "K8S worker 仅支持 systemd"; return 1; }
    case "$WORKER_SWITCH_KUBELET" in true|false) ;; *) log_error "--switch-kubelet 值无效"; return 1 ;; esac
    [[ "$WORKER_READY_TIMEOUT" =~ ^[1-9][0-9]*$ ]] || { log_error "--ready-timeout 须为正整数"; return 1; }
    validate_worker_rpms "$INFRA_SRC" || return 1
    for file in "${WORKER_FILES[@]}"; do
        [ -f "$SCRIPT_DIR/$file" ] || { log_error "缺少部署脚本: $SCRIPT_DIR/$file"; return 1; }
    done
    [ -d "$CERT_SRC" ] && [ -f "$HARBOR_CERTS" ] && [ -f "$E2B_API_TOKEN" ] || {
        log_error "缺少 containerd/Harbor 证书或 API Token"; return 1;
    }
    if [ -n "$WORKER_SMOKE_POD_CONFIG" ]; then
        [ -f "$WORKER_SMOKE_POD_CONFIG" ] || { log_error "冒烟测试配置不存在"; return 1; }
    fi
    if [ -n "$WORKER_LOCAL_STORAGE_DIRS" ]; then
        command -v rsync >/dev/null 2>&1 || { log_error "同步 Local 存储须安装 rsync"; return 1; }
        local -a directories
        IFS=, read -r -a directories <<< "$WORKER_LOCAL_STORAGE_DIRS"
        for directory in "${directories[@]}"; do
            [[ "$directory" == /* && "$directory" != / && "$directory" != *[[:space:]]* ]] && [ -d "$directory" ] || {
                log_error "Local 存储目录须为已存在的绝对路径（不能为 / 或含空白）: $directory"; return 1;
            }
        done
    fi
    log_info "前置检查通过"
    if [ "${STORAGE_PROVIDER:-}" = Local ] && [ -z "$WORKER_LOCAL_STORAGE_DIRS" ]; then
        log_warn "Local 存储需确保模板在 worker 可访问；可用 --local-storage-dirs 同步模板目录，或预先挂载共享目录"
    fi
}

# Resolve cluster addresses on the controller; workers need no kubeconfig.
resolve_worker_endpoints() {
    WORKER_REDIS_URL="${REDIS_URL:-}"
    if [ "${ENABLE_REDIS:-true}" = true ]; then
        case "$WORKER_REDIS_URL" in
            ""|*.service.consul|*.service.consul:*|*.svc.cluster.local|*.svc.cluster.local:*)
                local redis_ip
                redis_ip=$(timeout -k 5 "$KUBECTL_TIMEOUT" kubectl get endpoints redis -n "$WORKER_NAMESPACE" -o jsonpath='{.subsets[0].addresses[0].ip}') || return 1
                [ -n "$redis_ip" ] || { log_error "Redis Endpoints 为空，请先部署 Redis 或显式配置 REDIS_URL"; return 1; }
                WORKER_REDIS_URL="$redis_ip:${REDIS_PORT:-6379}" ;;
        esac
        [[ "$WORKER_REDIS_URL" == *:* ]] || WORKER_REDIS_URL+=":${REDIS_PORT:-6379}"
    else
        WORKER_REDIS_URL=""
    fi
    WORKER_API_GRPC_ADDRESS="${API_GRPC_ADDRESS:-}"
    case "$WORKER_API_GRPC_ADDRESS" in
        ""|localhost:*|127.0.0.1:*) WORKER_API_GRPC_ADDRESS="${SERVER_IP}:${API_GRPC_PORT:-5009}" ;;
    esac
}

write_worker_env() {
    local node="$1" node_ip="$2" target="$3"
    cp "$ENV_FILE" "$target" || return 1
    {
        printf '\n# Worker overrides generated by deploy-worker.sh\n'
        printf 'export DEPLOY_MODE=%q\n' k8s
        printf 'export ORCHESTRATOR_TYPE=%q\n' "${ORCHESTRATOR_TYPE:-systemd}"
        printf 'export NODE_ID=%q\n' "$node"
        printf 'export NODE_LOCAL_IP=%q\n' "$node_ip"
        printf 'export MOONCAKE_LOCAL_HOSTNAME=%q\n' "$node_ip"
        printf 'export MC_TCP_BIND_ADDRESS=%q\n' "$node_ip"
        printf 'export MOONCAKE_UPLOAD_PUBLIC_ENDPOINT=%q\n' "http://$node_ip:${TEMPLATE_MANAGER_PORT:-5008}"
        printf 'export REDIS_URL=%q\n' "$WORKER_REDIS_URL"
        printf 'export REDIS_ENDPOINT=%q\n' "$WORKER_REDIS_URL"
        printf 'export API_GRPC_ADDRESS=%q\n' "$WORKER_API_GRPC_ADDRESS"
        # 仅在命令行显式给出 CNI 选项时写入覆盖；未指定时沿用 Master .env，
        # 不再默认强制 CRI_MULTIPLEX_CNI_ENABLED=false（避免覆盖手工 CNI 配置与 .env）
        if [ "$WORKER_CNI_SPECIFIED" = true ]; then
            printf 'export CRI_MULTIPLEX_CNI_ENABLED=%q\n' "$WORKER_CNI_ENABLED"
        fi
        if [ -n "${WORKER_CNI_SUBNETS[$node]:-}" ]; then
            printf 'export E2B_CNI_SUBNET=%q\n' "${WORKER_CNI_SUBNETS[$node]}"
        fi
        printf 'export CRI_MULTIPLEX_BIN=%q\n' "$CRI_MULTIPLEX_BIN"
        printf 'export CRI_MULTIPLEX_ORCHESTRATOR=%q\n' "$CRI_MULTIPLEX_ORCHESTRATOR"
        printf 'export KUBELET_FLAGS_FILE=%q\n' "$KUBELET_FLAGS_FILE"
        printf 'export WORKER_SWITCH_KUBELET=%q\n' "$WORKER_SWITCH_KUBELET"
        printf 'export WORKER_READY_TIMEOUT=%q\n' "$WORKER_READY_TIMEOUT"
        printf 'export WORKER_SMOKE_POD_CONFIG=%q\n' ""
        if [ -n "$WORKER_SMOKE_POD_CONFIG" ]; then
            printf 'export WORKER_SMOKE_POD_CONFIG=%q\n' "$DEPLOY_DIR/worker-smoke-pod.json"
        fi
    } >> "$target" || return 1
    chmod 600 "$target"
}

# Each node gets a private staging directory, so old RPMs cannot enter a new run.
# Every failure is explicit: callers use if/!, which disables Bash errexit in functions.
deploy_node() (
    local node="$1" node_ip staging payload directory
    local -a packages=() directories=()
    node_ip=$(get_node_ip "$node") || exit 1
    [ -n "$node_ip" ] || { log_error "无法获取节点 $node 的 IP"; exit 1; }
    ssh -i "$SSH_KEY" $SSH_OPTS "root@${node_ip}" exit || exit 1
    ssh_open "$node_ip"
    payload=$(mktemp -d) || exit 1
    staging=""
    cleanup_worker_payload() {
        if [ -n "$staging" ]; then
            ssh_run "$node_ip" "rm -rf -- $(printf '%q' "$staging")" >/dev/null 2>&1 || true
        fi
        rm -rf -- "$payload"
        ssh_close "$node_ip"
    }
    trap cleanup_worker_payload EXIT
    staging=$(ssh_run "$node_ip" 'umask 077; mktemp -d /tmp/e2b-worker.XXXXXXXX') || exit 1
    [[ "$staging" =~ ^/tmp/e2b-worker\.[a-zA-Z0-9]+$ ]] || { staging=""; log_error "远端暂存路径无效"; exit 1; }
    log_header "部署节点: $node (IP: $node_ip)"
    write_worker_env "$node" "$node_ip" "$payload/worker.env" || exit 1
    for directory in "${WORKER_FILES[@]}"; do
        cp "$SCRIPT_DIR/$directory" "$payload/" || exit 1
    done
    if [ -n "$WORKER_SMOKE_POD_CONFIG" ]; then
        cp "$WORKER_SMOKE_POD_CONFIG" "$payload/worker-smoke-pod.json" || exit 1
    fi
    for directory in "$INFRA_SRC"/*.rpm; do [ ! -f "$directory" ] || packages+=("$directory"); done
    scp_to "$node_ip" "${packages[@]}" "$payload/"* "root@${node_ip}:${staging}/" || exit 1
    ssh_run "$node_ip" 'mkdir -p /etc/containerd/certs.d /etc/harbor/certs /root/.e2b' || exit 1
    scp_to "$node_ip" -r "$CERT_SRC" "root@${node_ip}:/etc/containerd/certs.d/" || exit 1
    scp_to "$node_ip" "$HARBOR_CERTS" "root@${node_ip}:/etc/harbor/certs/harbor.crt" || exit 1
    scp_to "$node_ip" "$E2B_API_TOKEN" "root@${node_ip}:/root/.e2b/config.json" || exit 1
    local remote_command
    printf -v remote_command 'WORKER_DEFER_VERIFY=true HTTP_PROXY=%q DEPLOY_DIR=%q WORKER_PAYLOAD_DIR=%q bash %q' \
        "$HTTP_PROXY" "$DEPLOY_DIR" "$staging" "$staging/remote-worker-setup.sh"
    ssh_run "$node_ip" "$remote_command" || exit 1
    # Optional snapshot of Local template data. Shared storage may be mounted separately.
    if [ -n "$WORKER_LOCAL_STORAGE_DIRS" ]; then
        IFS=, read -r -a directories <<< "$WORKER_LOCAL_STORAGE_DIRS"
        for directory in "${directories[@]}"; do
            ssh_run "$node_ip" "mkdir -p $(printf '%q' "$directory")" || exit 1
            timeout -k 10 "$SSH_CMD_TIMEOUT" rsync -a --protect-args -e "ssh -i $SSH_KEY $SSH_OPTS $SSH_MUX_OPTS" \
                "$directory/" "root@${node_ip}:$directory/" || exit 1
        done
    fi
    ssh_run "$node_ip" "DEPLOY_DIR=$(printf '%q' "$DEPLOY_DIR") bash $(printf '%q' "$DEPLOY_DIR/remote-worker-setup.sh") --verify" || exit 1
    timeout -k 5 "$WORKER_READY_TIMEOUT" kubectl wait --for=condition=Ready "node/$node" --timeout="${WORKER_READY_TIMEOUT}s" || exit 1
    log_info "$node 服务部署与健康检查通过"
)

# ========== 函数：并行部署 ==========
deploy_parallel() {
    local nodes=("$@")
    local pids=()
    local pid_nodes=()
    local tmpdir
    tmpdir=$(mktemp -d)

    for node in "${nodes[@]}"; do
        (
            # 显式捕获返回码，不依赖子 shell 的 set -e
            if deploy_node "$node" > "${tmpdir}/${node}.log" 2>&1; then
                echo "0" > "${tmpdir}/${node}.status"
            else
                echo "1" > "${tmpdir}/${node}.status"
            fi
        ) &
        pids+=("$!")
        pid_nodes+=("$node")
    done

    # 带超时等待：单个节点卡死时不拖住整批
    local deadline=$(( $(date +%s) + WAIT_TIMEOUT ))
    local i pid
    for i in "${!pids[@]}"; do
        pid="${pids[$i]}"
        while kill -0 "$pid" 2>/dev/null && [ ! -f "${tmpdir}/${pid_nodes[$i]}.status" ]; do
            if [ "$(date +%s)" -ge "$deadline" ]; then
                log_error "并行部署等待超过 ${WAIT_TIMEOUT}s，终止未完成节点: ${pid_nodes[$i]} 及其后续节点"
                break 2
            fi
            sleep 2
        done
    done

    # 终止仍在运行的子 shell（含其 timeout/ssh/scp 子进程）
    for pid in "${pids[@]}"; do
        if kill -0 "$pid" 2>/dev/null; then
            pkill -TERM -P "$pid" 2>/dev/null || true
            kill -TERM "$pid" 2>/dev/null || true
        fi
    done
    for pid in "${pids[@]}"; do
        wait "$pid" 2>/dev/null || true
    done

    # 汇总：无 status 文件（被超时终止/异常退出）或 status != 0 的节点记为失败
    DEPLOY_FAILED=()
    for node in "${nodes[@]}"; do
        if [ -f "${tmpdir}/${node}.log" ]; then
            cat "${tmpdir}/${node}.log"
        fi
        if [ ! -f "${tmpdir}/${node}.status" ] || [ "$(cat "${tmpdir}/${node}.status")" != "0" ]; then
            DEPLOY_FAILED+=("$node")
        fi
    done

    rm -rf "$tmpdir"
    return 0
}

# ========== 主流程 ==========
show_usage() {
    cat <<EOF
用法: $0 [选项] <节点1> [节点2] ...

选项:
  -h, --help                    显示帮助信息
  -p, --parallel                并行部署所有节点
  --env-file PATH               Master 运行配置 (默认: /opt/e2b-infra/.env)
  --infra-src DIR               RPM 安装包目录 (默认: /home/e2b)
  --cni-subnet CIDR             单节点启用 CNI 并指定子网（默认沿用 Master .env 的 CNI 设置）
  --cni-subnets NODE=CIDR,...    多节点启用 CNI 并指定子网映射；与 --cni-subnet 互斥
  --cni-enabled true|false      显式启用/禁用 CNI；true 用于已手工配置 CNI 的节点（已有配置保留，目录为空时回落默认子网并告警）。默认沿用 Master .env
  --switch-kubelet              将 kubelet 接入 cri-multiplex (默认: 保留当前 endpoint)
  --ready-timeout SECONDS       节点/服务就绪超时 (默认: 180)
  --smoke-pod-config PATH       E2B CRI PodSandbox JSON，逐节点创建并清理测试沙箱
  --local-storage-dirs DIR,...  同步 Local 存储绝对路径，不删除远端文件
  --namespace NAME             控制面命名空间 (默认: e2b)
  --ssh-timeout SECONDS        单条远程命令/传输超时 (默认: 1800)
  --wait-timeout SECONDS       并行部署整批等待超时 (默认: 3600)
  --kubectl-timeout SECONDS    kubectl 单次调用超时 (默认: 60)
  --cert-src DIR               containerd 仓库证书目录 (默认: /etc/containerd/certs.d/<HARBOR_HOST>)
  --harbor-cert PATH           Harbor CA (默认: /etc/harbor/certs/harbor.crt)
  --api-token PATH             E2B API Token (默认: /root/.e2b/config.json)
  --http-proxy URL             安装依赖时使用的 HTTP/HTTPS 代理 (默认: 不设置)
  --cri-multiplex-bin PATH      worker 上的 cri-multiplex (默认: /opt/e2b-infra/bin/cri-multiplex)
  --orchestrator-address ADDR   worker 上的 OC 地址 (默认: localhost:5008)
  --kubelet-flags-file PATH     worker 上的 kubelet 参数文件 (默认: /var/lib/kubelet/kubeadm-flags.env)

示例:
  $0 --cni-subnet 10.240.4.0/22 --switch-kubelet worker1
  $0 --parallel --cni-subnets 'worker1=10.240.4.0/22,worker2=10.240.8.0/22' worker1 worker2
  $0 --cni-enabled true worker1   # 节点已手工配置 CNI：已有配置保留；目录为空则回落默认子网

部署选项只从命令行读取；Master .env 保留服务运行配置（存储、Harbor、Redis 等）。
EOF
}

main() {
    parse_args "$@" || exit 1
    if [ "${#NODES[@]}" -eq 0 ]; then show_usage; exit 1; fi
    load_worker_config || exit 1
    local nodes=("${NODES[@]}")
    warn_worker_static_nodes "${nodes[@]}"

    local start_time
    start_time=$(date +%s)

    log_header "多节点部署"
    echo "目标节点: ${nodes[*]}"
    echo "本地 e2b-infra 路径: $INFRA_SRC"
    echo "部署模式: $(if [ $PARALLEL -eq 0 ] && [ ${#nodes[@]} -gt 1 ]; then echo '并行'; else echo '串行'; fi)"

    prepare_cni_subnets "${nodes[@]}" || exit 1
    if [ "$WORKER_CNI_SPECIFIED" = false ]; then
        log_info "未通过命令行指定 CNI 选项：worker 沿用 Master .env 的 CNI 设置（.env 未设置则默认不启用）；已手工配置 CNI 的节点可用 --cni-enabled true 启用"
    fi
    preflight_check || exit 1
    resolve_worker_endpoints || exit 1
    # Cluster resources are applied once on the controller.
    bash "$SCRIPT_DIR/k8s-deploy.sh" runtimeclasses || exit 1

    # 串行生成并分发 SSH 免密，避免并行阶段 ssh-keygen/ssh-copy-id 竞态或卡死
    log_step "准备" "串行配置 SSH 免密..."
    prepare_ssh_keys "${nodes[@]}"

    local failed=()

    if [ $PARALLEL -eq 0 ] && [ ${#nodes[@]} -gt 1 ]; then
        deploy_parallel "${nodes[@]}"
        if [ ${#DEPLOY_FAILED[@]} -gt 0 ]; then
            failed+=("${DEPLOY_FAILED[@]}")
        fi
    else
        for node in "${nodes[@]}"; do
            if ! deploy_node "$node"; then
                failed+=("$node")
            fi
        done
    fi

    local end_time elapsed
    end_time=$(date +%s)
    elapsed=$((end_time - start_time))

    log_header "部署结果"
    echo "总节点数: ${#nodes[@]}"
    echo "成功: $((${#nodes[@]} - ${#failed[@]}))"
    echo "失败: ${#failed[@]}"
    echo "耗时: ${elapsed}s"

    if [ ${#failed[@]} -gt 0 ]; then
        log_error "失败节点: ${failed[*]}"
        exit 1
    else
        log_info "全部节点部署成功"
        if [ "$WORKER_SWITCH_KUBELET" = false ]; then
            log_warn "kubelet endpoint 保持原值；Kubernetes 接入需使用 --switch-kubelet 重跑或在 worker 执行 k8s-deploy.sh kubelet-endpoint"
        fi
        if [ -z "$WORKER_SMOKE_POD_CONFIG" ]; then
            log_warn "未传入 --smoke-pod-config，本次未执行沙箱创建冒烟测试"
        fi
    fi
}

main "$@"
