#!/bin/bash
set -euo pipefail
# .env 路径可通过 E2B_ENV_FILE 覆盖（便于测试/自定义部署）
ENV_FILE="${E2B_ENV_FILE:-/opt/e2b-infra/.env}"
if [ -f "$ENV_FILE" ]; then
    source "$ENV_FILE"
else
    echo "[deploy-worker] 警告: 未找到 env 文件: $ENV_FILE，部分配置将使用默认值" >&2
fi
# ========== 全局配置 ==========
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
source "$SCRIPT_DIR/common.sh"
REMOTE_SETUP_SCRIPT="${SCRIPT_DIR}/remote-worker-setup.sh"
SSH_KEY="${HOME}/.ssh/id_rsa"
SSH_OPTS="-o StrictHostKeyChecking=no -o ConnectTimeout=5 -o ServerAliveInterval=15 -o ServerAliveCountMax=3 -o BatchMode=yes"
SSH_CONTROL_PATH="${HOME}/.ssh/ctrl-%h-%p-%r"
SSH_MUX_OPTS="-o ControlMaster=auto -o ControlPath=${SSH_CONTROL_PATH} -o ControlPersist=60"
# 单条远程命令 / 传输的执行超时（秒，可用环境变量覆盖），避免连接已建立但命令卡死
SSH_CMD_TIMEOUT="${SSH_CMD_TIMEOUT:-1800}"
# 并行部署整批等待超时（秒），超时后终止未完成节点
WAIT_TIMEOUT="${WAIT_TIMEOUT:-3600}"
# kubectl 单次调用超时（秒），避免 API Server 不可达时阻塞
KUBECTL_TIMEOUT="${KUBECTL_TIMEOUT:-60}"
REGISTRY="${SERVER_IP}:30443"
CERT_SRC="${CERT_SRC:-/etc/containerd/certs.d/${REGISTRY}}"
INFRA_SRC="${E2B_INFRA_SRC:-/home/e2b}"
REMOTE_INFRA_DIR="/home/e2b"
DEPLOY_DIR="/opt/e2b-infra"
HARBOR_CERTS="${HARBOR_CERTS:-/etc/harbor/certs/harbor.crt}"
E2B_API_TOKEN="${E2B_API_TOKEN:-/root/.e2b/config.json}"
HTTP_PROXY="${HTTP_PROXY:-}"
CRI_MULTIPLEX_BIN="${CRI_MULTIPLEX_BIN:-/opt/e2b-infra/bin/cri-multiplex}"
CRI_MULTIPLEX_ORCHESTRATOR="${CRI_MULTIPLEX_ORCHESTRATOR:-localhost:5008}"
KUBELET_FLAGS_FILE="${KUBELET_FLAGS_FILE:-/var/lib/kubelet/kubeadm-flags.env}"
PARALLEL=1
# 并行部署结果（失败节点列表），由 deploy_parallel 写入供 main 读取
DEPLOY_FAILED=()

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
    node_ip=$(get_node_ip "$node")

    if [ ! -f "$SSH_KEY" ]; then
        log_warn "SSH 密钥不存在，正在生成: $SSH_KEY"
        ssh-keygen -t rsa -b 4096 -f "$SSH_KEY" -N "" -q
        log_info "SSH 密钥已生成"
    fi

    if [ ! -f "${SSH_KEY}.pub" ]; then
        log_warn "SSH 公钥不存在，正在从私钥导出: ${SSH_KEY}.pub"
        ssh-keygen -y -f "$SSH_KEY" > "${SSH_KEY}.pub"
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
preflight_check() {
    local errors=0

    log_step "预检" "检查本地环境..."

    command -v kubectl >/dev/null 2>&1 || { log_error "kubectl 未安装"; ((errors++)); }
    command -v ssh >/dev/null 2>&1 || { log_error "ssh 未安装"; ((errors++)); }
    command -v scp >/dev/null 2>&1 || { log_error "scp 未安装"; ((errors++)); }

    # SSH 私钥缺失时由 setup_ssh_key 自动生成，此处不检查
    [ -d "$INFRA_SRC" ] || { log_error "本地 e2b-infra 目录不存在: $INFRA_SRC"; ((errors++)); }
    [ -d "$CERT_SRC" ] || { log_error "containerd 证书目录不存在: $CERT_SRC"; ((errors++)); }
    [ -f "$HARBOR_CERTS" ] || { log_error "Harbor 证书不存在: $HARBOR_CERTS"; ((errors++)); }
    [ -f "$E2B_API_TOKEN" ] || { log_error "E2B API Token 不存在: $E2B_API_TOKEN"; ((errors++)); }

    if [ "$errors" -gt 0 ]; then
        log_error "前置检查失败，共 ${errors} 项错误"
        return 1
    fi

    log_info "前置检查通过"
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

# ========== 函数：在单个节点上执行部署 ==========
deploy_node() {
    local node="$1"
    local node_ip
    node_ip=$(get_node_ip "$node")
    if [ -z "$node_ip" ]; then
        log_error "无法获取节点 $node 的 IP"
        return 1
    fi

    log_header "部署节点: $node (IP: $node_ip)"

    # 免密已在 prepare_ssh_keys 阶段串行配置；此处只做快速校验，避免并行
    # 子 shell 里执行交互式 ssh-copy-id 因读 tty 而被 SIGTTIN 停住
    if ! ssh -i "$SSH_KEY" $SSH_OPTS "root@${node_ip}" "exit" 2>/dev/null; then
        log_error "无法免密登录 root@${node_ip}，请确认 SSH key 已分发"
        return 1
    fi
    ssh_open "${node_ip}"

    local step_total=6

    # ---------- 步骤 1：分发 e2b-infra 代码包 ----------
    log_step "1/${step_total}" "分发 e2b-infra 代码包到 $node ..."
    ssh_run "${node_ip}" "mkdir -p ${REMOTE_INFRA_DIR}" 2>/dev/null || true
    if scp_to "${node_ip}" -r "${INFRA_SRC}/"* "root@${node_ip}:${REMOTE_INFRA_DIR}/"; then
        log_info "代码包分发完成"
    else
        log_error "代码包分发失败"
        ssh_close "${node_ip}"
        return 1
    fi

    # ---------- 步骤 2：复制 containerd 证书 ----------
    log_step "2/${step_total}" "复制 containerd 证书到 $node ..."
    ssh_run "${node_ip}" "mkdir -p /etc/containerd/certs.d" 2>/dev/null || true
    if scp_to "${node_ip}" -r "$CERT_SRC" "root@${node_ip}:/etc/containerd/certs.d/"; then
        log_info "containerd 证书复制完成"
    else
        log_error "containerd 证书复制失败"
        ssh_close "${node_ip}"
        return 1
    fi

    # ---------- 步骤 3：复制 harbor 证书 ----------
    log_step "3/${step_total}" "复制 harbor 证书到 $node ..."
    ssh_run "${node_ip}" "mkdir -p /etc/harbor/certs" 2>/dev/null || true
    if scp_to "${node_ip}" "$HARBOR_CERTS" "root@${node_ip}:/etc/harbor/certs/"; then
        log_info "Harbor 证书复制完成"
    else
        log_error "Harbor 证书复制失败"
        ssh_close "${node_ip}"
        return 1
    fi

    # ---------- 步骤 4：复制 e2b-api-token ----------
    log_step "4/${step_total}" "复制 e2b-api-token 到 $node ..."
    ssh_run "${node_ip}" "mkdir -p /root/.e2b" 2>/dev/null || true
    if scp_to "${node_ip}" "$E2B_API_TOKEN" "root@${node_ip}:/root/.e2b/"; then
        log_info "E2B API Token 复制完成"
    else
        log_error "E2B API Token 复制失败"
        ssh_close "${node_ip}"
        return 1
    fi

    # ---------- 步骤 5：分发 orchestrator systemd 文件 ----------
    log_step "5/${step_total}" "分发 orchestrator systemd 文件到 $node ..."
    if [ ! -f "${DEPLOY_DIR}/bin/orchestrator-run.sh" ] || [ ! -f "${DEPLOY_DIR}/e2b-orchestrator.service" ]; then
        log_error "Master 侧缺少 orchestrator systemd 文件，请先执行 build.sh --install"
        ssh_close "${node_ip}"
        return 1
    fi
    ssh_run "${node_ip}" "mkdir -p ${DEPLOY_DIR}/bin" 2>/dev/null || true
    if scp_to "${node_ip}" "${DEPLOY_DIR}/bin/orchestrator-run.sh" "root@${node_ip}:${DEPLOY_DIR}/bin/orchestrator-run.sh" \
        && scp_to "${node_ip}" "${DEPLOY_DIR}/e2b-orchestrator.service" "root@${node_ip}:${DEPLOY_DIR}/e2b-orchestrator.service"; then
        log_info "orchestrator systemd 文件分发完成"
    else
        log_error "orchestrator systemd 文件分发失败"
        ssh_close "${node_ip}"
        return 1
    fi

    # ---------- 步骤 6：远程执行构建、重启服务 ----------
    log_step "6/${step_total}" "远程执行部署命令..."
    # 通过远程脚本 remote-worker-setup.sh 执行，本机配置以环境变量注入
    if ssh_run "${node_ip}" "HTTP_PROXY='${HTTP_PROXY}' SERVER_IP='${node_ip}' DEPLOY_DIR='${DEPLOY_DIR}' REMOTE_INFRA_DIR='${REMOTE_INFRA_DIR}' CRI_MULTIPLEX_BIN='${CRI_MULTIPLEX_BIN}' CRI_MULTIPLEX_ORCHESTRATOR='${CRI_MULTIPLEX_ORCHESTRATOR}' KUBELET_FLAGS_FILE='${KUBELET_FLAGS_FILE}' bash -s" < "${REMOTE_SETUP_SCRIPT}"; then
        log_info "远程命令执行成功"
    else
        log_error "远程命令执行失败"
        ssh_close "${node_ip}"
        return 1
    fi

    ssh_close "${node_ip}"
    log_info "$node 部署成功"
}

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
用法: $0 [选项] <节点1> [节点2] [节点3] ...

选项:
  -h, --help       显示帮助信息
  -p, --parallel   并行部署所有节点

示例:
  $0 worker1 worker2 worker8
  $0 --parallel worker1 worker2 worker8

环境变量:
  E2B_INFRA_SRC      本地 e2b-infra 代码路径 (默认: /home/e2b)
  SSH_CMD_TIMEOUT    单条远程命令/传输超时秒数 (默认: 1800)
  WAIT_TIMEOUT       并行部署整批等待超时秒数 (默认: 3600)
  KUBECTL_TIMEOUT    kubectl 单次调用超时秒数 (默认: 60)

部署流程:
  1. 分发 e2b-infra 代码包到目标节点
  2. 复制 containerd 私有仓库证书
  3. 复制 Harbor SSL 证书
  4. 复制 E2B API Token
  5. 分发 orchestrator systemd 文件
  6. 远程执行构建、安装、重启服务
EOF
}

main() {
    local nodes=()
    while [ $# -gt 0 ]; do
        case "$1" in
            -h|--help) show_usage; exit 0 ;;
            -p|--parallel) PARALLEL=0; shift ;;
            *) nodes+=("$1"); shift ;;
        esac
    done

    if [ ${#nodes[@]} -eq 0 ]; then
        show_usage
        exit 1
    fi

    configure_orchestrator_type k8s
    warn_worker_static_nodes "${nodes[@]}"

    local start_time
    start_time=$(date +%s)

    log_header "多节点部署"
    echo "目标节点: ${nodes[*]}"
    echo "本地 e2b-infra 路径: $INFRA_SRC"
    echo "部署模式: $(if [ $PARALLEL -eq 0 ] && [ ${#nodes[@]} -gt 1 ]; then echo '并行'; else echo '串行'; fi)"

    preflight_check || exit 1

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
    fi
}

main "$@"
