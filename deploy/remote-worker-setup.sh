#!/usr/bin/env bash
# Invoked by deploy-worker.sh with a private payload directory; --verify is read-only
# except for the optional create/remove smoke sandbox after node services become ready.
set -euo pipefail
: "${DEPLOY_DIR:=/opt/e2b-infra}"

fail() { echo "worker 部署失败: $*" >&2; exit 1; }

verify_worker() {
    local deadline=$((SECONDS + ${WORKER_READY_TIMEOUT:-180})) health=""
    local address="${CRI_MULTIPLEX_ORCHESTRATOR:-localhost:5008}"
    command -v crictl >/dev/null || fail "缺少 crictl"
    command -v curl >/dev/null || fail "缺少 curl"
    command -v jq >/dev/null || fail "缺少 jq"
    while ((SECONDS < deadline)); do
        if [ "${ORCHESTRATOR_TYPE:-systemd}" = systemd ]; then
            systemctl is-active --quiet e2b-orchestrator || { sleep 2; continue; }
        fi
        health=$(curl --noproxy '*' -fsS --connect-timeout 2 --max-time 3 "http://$address/health" 2>/dev/null || true)
        if printf '%s' "$health" | jq -e '.status == "healthy"' >/dev/null 2>&1 &&
            systemctl is-active --quiet cri-multiplex &&
            crictl --runtime-endpoint unix:///run/cri-multiplex.sock --timeout 5s info >/dev/null 2>&1; then
            echo "orchestrator /health 与 cri-multiplex CRI 检查通过"
            if [ -n "${WORKER_SMOKE_POD_CONFIG:-}" ]; then
                run_worker_smoke
            fi
            return 0
        fi
        sleep 2
    done
    fail "orchestrator/CRI 在 ${WORKER_READY_TIMEOUT:-180}s 内未就绪，请查看 journalctl -u e2b-orchestrator -u cri-multiplex"
}

run_worker_smoke() (
    local config="$WORKER_SMOKE_POD_CONFIG" pod_id="" smoke_file
    [ -f "$config" ] || fail "沙箱冒烟配置不存在: $config"
    smoke_file=$(mktemp) || exit 1
    cleanup_smoke() {
        local rc=$?
        if [ -n "$pod_id" ]; then
            crictl --runtime-endpoint unix:///run/cri-multiplex.sock --timeout 120s stopp "$pod_id" || rc=1
            crictl --runtime-endpoint unix:///run/cri-multiplex.sock --timeout 120s rmp "$pod_id" || rc=1
        fi
        rm -f "$smoke_file"
        exit "$rc"
    }
    trap cleanup_smoke EXIT
    # Direct CRI sandboxes must be hidden from kubelet's orphan collection.
    jq --arg uid "worker-smoke-$(date +%s)-$$" \
        '.metadata.uid = $uid | .labels["flux-sandbox.io/direct"] = "true"' "$config" > "$smoke_file"
    pod_id=$(crictl --runtime-endpoint unix:///run/cri-multiplex.sock --timeout 120s runp --runtime e2b "$smoke_file")
    [ -n "$pod_id" ] || fail "沙箱创建未返回 ID"
    crictl --runtime-endpoint unix:///run/cri-multiplex.sock --timeout 10s inspectp "$pod_id" |
        jq -e '.status.state == "SANDBOX_READY"' >/dev/null
    echo "E2B 沙箱创建冒烟检查通过"
)

if [ "${1:-}" = --verify ]; then
    set -a
    source "$DEPLOY_DIR/.env"
    set +a
    source "$DEPLOY_DIR/common.sh"
    configure_orchestrator_type k8s
    verify_worker
    exit 0
fi

: "${WORKER_PAYLOAD_DIR:?WORKER_PAYLOAD_DIR 未设置}"
source "$WORKER_PAYLOAD_DIR/worker-common.sh"
validate_worker_rpms "$WORKER_PAYLOAD_DIR" "$(uname -m)" || exit 1
[ -f "$WORKER_PAYLOAD_DIR/worker.env" ] || fail "缺少 worker.env"
export http_proxy="${HTTP_PROXY:-}" https_proxy="${HTTP_PROXY:-}"

# Runtime native libraries must be installed before RPM dependency checks.
# jq/curl are required by verify_worker() and are installed alongside.
if command -v dnf >/dev/null 2>&1; then
    dnf install -y glog gflags rsync sudo iptables kmod util-linux procps-ng jq curl
elif command -v yum >/dev/null 2>&1; then
    yum install -y glog gflags rsync sudo iptables kmod util-linux procps-ng jq curl
else
    fail "找不到 dnf/yum（worker 部署要求 RPM 系统）"
fi
if [ -f "$DEPLOY_DIR/.env" ]; then
    cp -p "$DEPLOY_DIR/.env" "$DEPLOY_DIR/.env.bak.$(date +%Y%m%d%H%M%S)"
fi
rpm -Uvh --replacepkgs --replacefiles "${WORKER_RPMS[@]}"

mkdir -p "$DEPLOY_DIR"
if [ "$WORKER_INFRA_VARIANT" = e2b-infra-android ]; then
    # Android RPM keeps its binaries in a separate tree; deployment uses the flat path.
    rsync -a /opt/e2b-infra-android/bin/ "$DEPLOY_DIR/bin/"
fi
cd "$DEPLOY_DIR"
# Install the deployment scripts AFTER RPMs so a package cannot overwrite them.
for helper in build.sh common.sh init-client.sh orchestrator-run.sh \
              k8s-deploy.sh cni-config.sh worker-common.sh remote-worker-setup.sh; do
    install -m 755 "$WORKER_PAYLOAD_DIR/$helper" "$DEPLOY_DIR/$helper"
done
install -m 644 "$WORKER_PAYLOAD_DIR/e2b-orchestrator.service" "$DEPLOY_DIR/e2b-orchestrator.service"
install -m 600 "$WORKER_PAYLOAD_DIR/worker.env" "$DEPLOY_DIR/.env"
if [ -f "$WORKER_PAYLOAD_DIR/worker-smoke-pod.json" ]; then
    install -m 600 "$WORKER_PAYLOAD_DIR/worker-smoke-pod.json" "$DEPLOY_DIR/worker-smoke-pod.json"
fi
set -a
source "$DEPLOY_DIR/.env"
set +a
source "$DEPLOY_DIR/common.sh"
configure_orchestrator_type k8s
command -v crictl >/dev/null || fail "缺少 crictl，请先完成 K8S/containerd 节点初始化"
command -v systemctl >/dev/null || fail "缺少 systemctl"

# Reject incomplete installations before changing services.
for binary in "$CRI_MULTIPLEX_BIN" "$DEPLOY_DIR/bin/envd" "$DEPLOY_DIR/bin/firecracker"; do
    [ -x "$binary" ] || fail "缺少可执行文件: $binary"
done
[ -s "$DEPLOY_DIR/bin/vmlinux.bin" ] || fail "缺少内核 vmlinux.bin"
if [ "$ORCHESTRATOR_TYPE" = systemd ]; then
    [ -x "$DEPLOY_DIR/bin/orchestrator" ] || fail "缺少 orchestrator 二进制"
    # Report unresolved shared libraries rather than a later restart loop.
    if command -v ldd >/dev/null 2>&1; then
        dependencies=$(ldd "$DEPLOY_DIR/bin/orchestrator" 2>&1 || true)
        [[ "$dependencies" != *"not found"* ]] || fail "orchestrator 缺少动态库: $dependencies"
    fi
fi

# Includes exactly one init-client invocation, followed by the OC restart in systemd mode.
bash "$DEPLOY_DIR/build.sh" --install-client
if [ "${CRI_MULTIPLEX_CNI_ENABLED:-false}" = true ]; then
    bash "$DEPLOY_DIR/k8s-deploy.sh" download-cni
fi
export CRI_MULTIPLEX_CNI_ENABLED="${CRI_MULTIPLEX_CNI_ENABLED:-false}"
export CRI_MULTIPLEX_CREATE_RUNTIMECLASSES=false
bash "$DEPLOY_DIR/k8s-deploy.sh" cri-multiplex
if [ "${WORKER_SWITCH_KUBELET:-false}" = true ]; then
    bash "$DEPLOY_DIR/k8s-deploy.sh" kubelet-endpoint
else
    # Refresh kubelet's hugepage capacity without changing its runtime endpoint.
    systemctl restart kubelet
fi
if [ "${WORKER_DEFER_VERIFY:-false}" != true ]; then
    verify_worker
else
    echo "等待 Master 同步 Local 数据并检查本节点服务后执行 --verify"
fi
