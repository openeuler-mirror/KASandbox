#!/usr/bin/env bash
set -euo pipefail

# ===================== 基础配置 =====================
# 使用 KubeKey 部署 K8S 集群（支持 x86_64 / arm64）
# 用法:
#   ./k8s-deploy.sh prep     # 安装依赖、下载 kk/cni、生成集群配置（生成后需手动编辑节点信息）
#   ./k8s-deploy.sh create   # 根据配置文件创建集群
#   ./k8s-deploy.sh all      # prep + create（需先通过 CONFIG_FILE 指定已编辑的配置文件）
#   ./k8s-deploy.sh configure-domain  # 单独配置 *.e2b.app 域名访问
#   ./k8s-deploy.sh cri-multiplex   # 生成 CNI 配置、部署 cri-multiplex、创建 RuntimeClass（默认不改 kubelet）
#   ./k8s-deploy.sh cri-multiplex-uninstall  # 卸载 cri-multiplex（若曾切换则恢复 kubelet）
#   ./k8s-deploy.sh kubelet-endpoint  # 显式切换 kubelet endpoint 并重启
#   ./k8s-deploy.sh buildkit        # 安装并启用 buildkit
#   ./k8s-deploy.sh download-cni    # 单独下载 CNI 插件
# 完整说明执行: ./k8s-deploy.sh help

DEFAULT_KUBEKEY_VERSION=v4.0.8
DEFAULT_CNI_PLUGINS_VERSION=v1.9.1
KUBEKEY_VERSION="${KUBEKEY_VERSION:-$DEFAULT_KUBEKEY_VERSION}"
K8S_VERSION="${K8S_VERSION:-v1.32.5}"
CNI_PLUGINS_VERSION="${CNI_PLUGINS_VERSION:-$DEFAULT_CNI_PLUGINS_VERSION}"
CLUSTER_NAME="${CLUSTER_NAME:-k8s}"
CONFIG_FILE="${CONFIG_FILE:-}"

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
source "$SCRIPT_DIR/cni-config.sh"
KUBEKEY_BIN="$SCRIPT_DIR/kk-$KUBEKEY_VERSION"

# ===================== 输出函数 =====================
info()    { echo "==> $*"; }
warn()    { echo "==> WARN: $*"; }
success() { echo "==> OK: $*"; }
error()   { echo "==> ERROR: $*" >&2; exit 1; }

# ===================== 工具函数 =====================
# 检测当前架构并映射为 KubeKey 配置名
detect_arch() {
    local raw_arch
    raw_arch="$(uname -m)"
    case "$raw_arch" in
        x86_64)         echo "amd64" ;;
        aarch64|arm64)  echo "arm64" ;;
        *)              error "不支持的架构: $raw_arch（仅支持 x86_64 / arm64）" ;;
    esac
}

# 识别系统包管理器
detect_pkg_manager() {
    if command -v dnf >/dev/null 2>&1; then
        echo "dnf"
    elif command -v yum >/dev/null 2>&1; then
        echo "yum"
    elif command -v apt-get >/dev/null 2>&1; then
        echo "apt-get"
    else
        error "不支持的发行版（未找到 dnf/yum/apt-get）"
    fi
}

# ===================== 步骤函数 =====================
# 安装 K8S 所需系统依赖
install_system_deps() {
    info "安装系统依赖 ..."
    local pkg_mgr
    pkg_mgr="$(detect_pkg_manager)"
    case "$pkg_mgr" in
        dnf|yum)
            "$pkg_mgr" update -y
            "$pkg_mgr" install -y conntrack socat ipvsadm ipset curl tar hostname chrony
            ;;
        apt-get)
            apt-get update -y
            apt-get install -y conntrack socat ipvsadm ipset curl tar hostname chrony
            ;;
    esac
    # 加载内核模块（ipvs 转发依赖）
    info "加载内核模块 ..."
    modprobe ip_vs ip_vs_rr ip_vs_wrr ip_vs_sh nf_conntrack 2>/dev/null || warn "部分内核模块加载失败，可能已内置"
    success "系统依赖安装完成"
}

# 下载 KubeKey 二进制
download_kubekey() {
    if [[ ! "$KUBEKEY_VERSION" =~ ^v[34]\.[0-9]+\.[0-9]+(-[[:alnum:].-]+)?$ ]]; then
        error "无效的 KubeKey 版本: $KUBEKEY_VERSION"
    fi
    if [ -f "$KUBEKEY_BIN" ] && [ -x "$KUBEKEY_BIN" ]; then
        info "已找到 KubeKey $KUBEKEY_VERSION: $KUBEKEY_BIN"
        return
    fi
    info "下载 KubeKey $KUBEKEY_VERSION ..."
    if ! (
        set -o pipefail
        download_dir="$(mktemp -d "$SCRIPT_DIR/.kk-download.XXXXXX")" || exit 1
        trap 'rm -rf -- "$download_dir"' EXIT
        cd "$download_dir" || exit 1
        if ! curl -sfL "https://get-kk.kubesphere.io" |
            KKZONE="${KKZONE-cn}" VERSION="$KUBEKEY_VERSION" SKIP_WEB_INSTALLER=true SKIP_PACKAGE=true sh - || [ ! -f kk ]; then
            if [ "${KKZONE-cn}" != cn ]; then
                exit 1
            fi
            warn "中国区源下载失败，改用 KubeKey 官方发布包"
            archive="kubekey-$KUBEKEY_VERSION-linux-$(detect_arch).tar.gz"
            curl -fSL -o "$archive" "https://github.com/kubesphere/kubekey/releases/download/$KUBEKEY_VERSION/$archive" || exit 1
            tar -xzf "$archive" --no-same-owner || exit 1
        fi
        chmod +x kk && mv -fT -- kk "$KUBEKEY_BIN"
    ); then
        error "KubeKey 下载失败，请检查网络连接，或将官方 $KUBEKEY_VERSION 的 kk 二进制安装到 $KUBEKEY_BIN"
    fi
    success "KubeKey 下载完成: $KUBEKEY_BIN"
}

# 下载 CNI 插件二进制到 /opt/cni/bin
# KubeKey 默认使用 calico，但节点上仍需 bridge/host-local 等基础 CNI 插件
# 环境变量 CNI_PLUGINS_VERSION 可指定版本。
download_cni_plugins() {
    local version arch tar_name download_url
    version="$CNI_PLUGINS_VERSION"
    arch="$(detect_arch)"
    tar_name="cni-plugins-linux-${arch}-${version}.tgz"
    download_url="https://github.com/containernetworking/plugins/releases/download/${version}/${tar_name}"

    # 幂等检查：已有核心插件则跳过
    if [ -x /opt/cni/bin/bridge ] && [ -x /opt/cni/bin/host-local ]; then
        info "CNI 插件已存在，跳过下载"
        return
    fi

    info "下载 CNI 插件 ${version} (${arch}) ..."
    mkdir -p /opt/cni/bin
    curl -sfkL "$download_url" -o "/tmp/${tar_name}" || error "CNI 插件下载失败: $download_url"
    tar -xzf "/tmp/${tar_name}" -C /opt/cni/bin || error "CNI 插件解压失败"
    [ -x /opt/cni/bin/bridge ] && [ -x /opt/cni/bin/host-local ] || error "CNI 插件包缺少 bridge/host-local 可执行文件"
    rm -f "/tmp/${tar_name}"
    success "CNI 插件已安装到 /opt/cni/bin"
}

# 生成集群配置文件
# 使用内置模板，自动填充本机 IP 和架构，无需调用 kk create config
generate_config() {
    local arch config_name host_ip
    arch="$(detect_arch)"
    config_name="config-${CLUSTER_NAME}-${arch}.yaml"
    host_ip="${HOST_IP:-$(hostname -I | awk '{print $1}')}"
    [ -z "$host_ip" ] && error "无法获取本机 IP，请通过 HOST_IP 环境变量指定"

    info "生成集群配置: $config_name（K8S $K8S_VERSION, arch=$arch, ip=$host_ip）"

    cat > "$SCRIPT_DIR/$config_name" << EOF
apiVersion: kubekey.kubesphere.io/v1alpha2
kind: Cluster
metadata:
  name: ${CLUSTER_NAME}-${arch}
spec:
  hosts:
   - {name: node1, address: ${host_ip}, internalAddress: ${host_ip}, user: root, password: "${NODE_PASSWORD:-}", arch: ${arch}}
  roleGroups:
    etcd:
    - node1
    control-plane:
    - node1
    worker:
    - node1
  controlPlaneEndpoint:
    ## Internal loadbalancer for apiservers
    # internalLoadbalancer: haproxy

    domain: lb.kubesphere.local
    address: ""
    port: 6443
  kubernetes:
    version: ${K8S_VERSION}
    clusterName: cluster.local
    autoRenewCerts: true
    containerManager: containerd
  etcd:
    type: kubekey
  network:
    plugin: calico
    kubePodsCIDR: 10.233.64.0/18
    kubeServiceCIDR: 10.233.0.0/18
    ## multus support. https://github.com/k8snetworkplumbingwg/multus-cni
    multusCNI:
      enabled: false
  registry:
    privateRegistry: ""
    namespaceOverride: ""
    registryMirrors: []
    insecureRegistries: []
  addons: []
EOF

    if [ -f "$SCRIPT_DIR/$config_name" ]; then
        success "配置文件已生成: $SCRIPT_DIR/$config_name"
        echo ""
        echo "------> 如需修改，请编辑 $config_name:"
        echo "  - hosts.password: 节点 SSH 密码（通过 NODE_PASSWORD 环境变量提供）"
        echo "  - 多节点: 在 hosts 中追加节点，并在 roleGroups 分配角色"
        echo "  - 离线安装: 配置 registry.privateRegistry"
        echo ""
        echo "------> 编辑完成后执行:"
        echo "  CONFIG_FILE=$config_name $0 create"
        echo ""
        GENERATED_CONFIG="$SCRIPT_DIR/$config_name"
    else
        error "配置文件生成失败: $config_name"
    fi
}

# 解析配置文件路径
resolve_config_file() {
    if [ -n "$CONFIG_FILE" ]; then
        # 用户通过环境变量指定
        if [ ! -f "$CONFIG_FILE" ]; then
            error "配置文件不存在: $CONFIG_FILE"
        fi
        RESOLVED_CONFIG="$CONFIG_FILE"
        return
    fi
    # 默认按集群名 + 架构推断
    local arch config_name
    arch="$(detect_arch)"
    config_name="config-${CLUSTER_NAME}-${arch}.yaml"
    if [ ! -f "$SCRIPT_DIR/$config_name" ]; then
        error "未找到配置文件 $SCRIPT_DIR/$config_name，请先执行 '$0 prep' 生成并编辑"
    fi
    RESOLVED_CONFIG="$SCRIPT_DIR/$config_name"
}

# 创建 K8S 集群
create_cluster() (
    resolve_config_file
    case "$RESOLVED_CONFIG" in
        /*) ;;
        *) RESOLVED_CONFIG="$PWD/$RESOLVED_CONFIG" ;;
    esac
    download_kubekey
    info "根据配置创建集群: $RESOLVED_CONFIG"
    cd "$SCRIPT_DIR"
    export KKZONE="${KKZONE-cn}"
    if [[ "$KUBEKEY_VERSION" == v4.* ]]; then
        # 转换后的 inventory 含节点 SSH 配置，只在本次部署中使用。
        work_dir="$(mktemp -d)"
        trap 'rm -f -- "$work_dir/inventory.yaml" "$work_dir/config.yaml"; rmdir -- "$work_dir"' EXIT
        "$KUBEKEY_BIN" create convert --input "$RESOLVED_CONFIG" --output "$work_dir" || exit $?
        # 让 kubeadm 按 Kubernetes 版本选择内置 etcd 的镜像标签和仓库。
        local -a settings=(--set "zone=$KKZONE" --set "cni.cni_plugins_version=$CNI_PLUGINS_VERSION"
            --set 'etcd.image.registry=' --set 'etcd.image.tag=')
        # 转换器仅在指定了私有仓库时生成 image_registry。中国区缺失的镜像改用有对应标签的仓库。
        if [ "$KKZONE" = cn ] && ! grep -q '^[[:blank:]]*image_registry:' "$work_dir/config.yaml"; then
            settings+=(--set 'kubernetes.image_repository=registry.aliyuncs.com/google_containers')
        fi
        "$KUBEKEY_BIN" create cluster -i "$work_dir/inventory.yaml" -c "$work_dir/config.yaml" "${settings[@]}" || exit $?
    else
        "$KUBEKEY_BIN" create cluster -f "$RESOLVED_CONFIG" || exit $?
    fi
    success "K8S 集群创建完成"
)

# 验证集群状态
verify_cluster() {
    info "验证集群状态 ..."
    # kk 创建完成后 kubeconfig 已写入 ~/.kube/config
    if ! command -v kubectl >/dev/null 2>&1; then
        warn "kubectl 未安装，跳过验证（可在 master 节点手动检查）"
        return
    fi
    echo "------> 节点状态"
    kubectl get nodes -o wide || warn "获取节点失败"
    echo "------> 组件状态"
    kubectl get cs || warn "获取组件状态失败"
    echo "------> Pod 状态（kube-system）"
    kubectl get pods -n kube-system || warn "获取 Pod 失败"
    success "集群验证完成"
}

# 部署 ingress-nginx 控制器（K8S 集群创建后执行）
deploy_ingress() {
    local ingress_yaml="$SCRIPT_DIR/dep/ingress-nginx.yaml"
    if [ ! -f "$ingress_yaml" ]; then
        warn "未找到 $ingress_yaml，跳过 ingress-nginx 部署"
        return
    fi
    if ! command -v kubectl >/dev/null 2>&1; then
        warn "kubectl 未安装，跳过 ingress-nginx 部署"
        return
    fi
    info "部署 ingress-nginx ..."
    # 已安装则跳过（幂等）
    if kubectl get namespace ingress-nginx >/dev/null 2>&1 \
       && kubectl get deployment -n ingress-nginx ingress-nginx-controller >/dev/null 2>&1; then
        success "ingress-nginx 已部署，跳过"
        return
    fi
    kubectl apply -f "$ingress_yaml"
    # 等待 controller 就绪（裸金属环境 LoadBalancer 无外部 IP 时会卡住，故仅等待 Pod Running）
    info "等待 ingress-nginx-controller Pod 就绪（超时 180s）..."
    if kubectl wait --namespace ingress-nginx \
        --for=condition=ready pod \
        --selector=app.kubernetes.io/component=controller \
        --timeout=180s >/dev/null 2>&1; then
        success "ingress-nginx 部署完成"
        kubectl get pods -n ingress-nginx -o wide
    else
        warn "ingress-nginx Pod 未在 180s 内就绪，请检查: kubectl get pods -n ingress-nginx"
    fi
}

# 配置 *.e2b.app 域名访问（三层配置）
# ① 验证 ingress-nginx-controller 暴露 80 端口
# ② CoreDNS rewrite 规则：*.e2b.app -> edge-api.e2b.svc.cluster.local
# ③ 创建 wildcard Ingress（依赖 e2b 命名空间，未部署则跳过）
configure_domain_access() {
    # ENABLE_EDGE=false 时不部署 edge（client-proxy），CoreDNS rewrite 与 wildcard Ingress 均指向 edge-api，整体跳过
    if [ "${ENABLE_EDGE:-true}" != "true" ]; then
        info "ENABLE_EDGE=false，跳过 *.e2b.app 域名访问配置（edge 未部署）"
        return
    fi
    if ! command -v kubectl >/dev/null 2>&1; then
        warn "kubectl 未安装，跳过域名访问配置"
        return
    fi

    # ① 验证 ingress-nginx-controller 80 端口
    info "① 验证 ingress-nginx-controller 80 端口 ..."
    if kubectl get svc -n ingress-nginx ingress-nginx-controller \
        -o jsonpath='{.spec.ports[?(@.name=="http")]}' 2>/dev/null | grep -q "80"; then
        success "ingress-nginx-controller 已暴露 80 端口"
    else
        warn "ingress-nginx-controller 未暴露 80 端口，请手动检查"
    fi

    # ② CoreDNS rewrite 规则
    info "② 配置 CoreDNS 重写规则 ..."
    local tmp_corefile
    tmp_corefile="$(mktemp)"
    if ! kubectl get configmap coredns -n kube-system \
        -o jsonpath='{.data.Corefile}' > "$tmp_corefile" 2>/dev/null; then
        warn "无法获取 CoreDNS Corefile，跳过 rewrite 配置"
        rm -f "$tmp_corefile"
        return
    fi

    local rewrite_rule='rewrite name regex .*\.e2b\.app\.$ edge-api.e2b.svc.cluster.local'
    if grep -qF "$rewrite_rule" "$tmp_corefile" ||
       grep -qF 'rewrite name regex .*.e2b.app.$ edge-api.e2b.svc.cluster.local' "$tmp_corefile"; then
        success "CoreDNS rewrite 规则已存在，跳过"
    else
        # KubeKey 3 和 4 的缩进不同，沿用对应插件行的缩进。
        local anchor=ready
        if ! grep -qE '^[[:blank:]]+ready[[:blank:]]*$' "$tmp_corefile"; then
            anchor=errors
        fi
        local anchor_pattern='^([[:blank:]]+)'"$anchor"'[[:blank:]]*$'
        if grep -qE "$anchor_pattern" "$tmp_corefile"; then
            sed -i -E "0,/$anchor_pattern/s//&\n\\1${rewrite_rule//\\/\\\\}/" "$tmp_corefile"
        else
            warn "无法识别 Corefile 结构，请手动添加: $rewrite_rule"
            rm -f "$tmp_corefile"
            return
        fi

        kubectl create configmap coredns -n kube-system \
            --from-file=Corefile="$tmp_corefile" -o yaml --dry-run=client | kubectl apply -f -
        kubectl rollout restart deployment coredns -n kube-system
        success "CoreDNS rewrite 规则已添加，coredns 已重启"
    fi
    rm -f "$tmp_corefile"

    # ③ 创建 wildcard Ingress（依赖 e2b 命名空间）
    info "③ 创建 wildcard Ingress ..."
    local wildcard_yaml="$SCRIPT_DIR/dep/wildcard-ingress.yaml"
    if [ ! -f "$wildcard_yaml" ]; then
        warn "未找到 $wildcard_yaml，跳过"
        return
    fi
    if ! kubectl get namespace e2b >/dev/null 2>&1; then
        warn "e2b 命名空间不存在，跳过 wildcard Ingress（e2b 部署后执行: $0 configure-domain）"
        return
    fi
    kubectl apply -f "$wildcard_yaml"
    kubectl get ingress -n e2b || true
    success "wildcard Ingress 创建完成"
}

# 切换 kubelet 运行时 endpoint（containerd.sock -> cri-multiplex.sock），幂等
# 节点级操作，可单独通过子命令 kubelet-endpoint 执行，或配合 ssh 分发到其它节点
switch_kubelet_endpoint() {
    local mux_socket="/run/cri-multiplex.sock"
    local flags_file="${KUBELET_FLAGS_FILE:-/var/lib/kubelet/kubeadm-flags.env}"

    info "修改 kubelet 运行时 endpoint ..."
    if [ ! -f "$flags_file" ]; then
        error "未找到 $flags_file，请确认 kubelet 已通过 kubeadm 初始化"
    fi
    grep -q -- '--container-runtime-endpoint=' "$flags_file" || error "$flags_file 缺少 --container-runtime-endpoint，未修改 kubelet"
    crictl --runtime-endpoint "unix://${mux_socket}" --timeout 5s info >/dev/null || error "cri-multiplex 未就绪，未修改 kubelet"
    if grep -q "unix://${mux_socket}" "$flags_file"; then
        success "kubelet 已使用 cri-multiplex endpoint，保留配置"
    else
        cp -a "$flags_file" "${flags_file}.bak.$(date +%s)"
        sed -i "s#--container-runtime-endpoint=[^ \"']*#--container-runtime-endpoint=unix://${mux_socket}#g" "$flags_file"
        success "kubeadm-flags.env 已更新: endpoint=${mux_socket}"
    fi

    # 重启 kubelet 使配置生效
    info "重启 kubelet ..."
    systemctl restart kubelet
    sleep 3
    if systemctl is-active --quiet kubelet; then
        success "kubelet 已重启并运行中"
    else
        error "kubelet 未正常运行，请检查: journalctl -u kubelet -n 50"
    fi
}

# 未设置 CRI_MULTIPLEX_BIN 时解析二进制路径（平铺 /opt/e2b-infra）：
# 1) 与本脚本同树的 bin/cri-multiplex（/opt/e2b-infra/k8s-deploy.sh → …/bin/cri-multiplex）
# 2) 固定布局 /opt/e2b-infra/bin/cri-multiplex
default_cri_multiplex_bin() {
    if [ -n "${CRI_MULTIPLEX_BIN:-}" ]; then
        printf '%s\n' "${CRI_MULTIPLEX_BIN}"
        return
    fi
    local script_dir beside flat
    script_dir="$(cd "$(dirname "$0")" && pwd)"
    beside="${script_dir}/bin/cri-multiplex"
    flat="/opt/e2b-infra/bin/cri-multiplex"
    if [ -x "${beside}" ]; then
        printf '%s\n' "${beside}"
    else
        printf '%s\n' "${flat}"
    fi
}

# 部署 cri-multiplex（多 runtime 复用器，让 kubelet 通过单一 socket 调度 containerd / 自定义 runtime）
# 流程: 校验 CNI 插件 -> 生成缺失的 CNI 配置 -> 创建 systemd 服务 -> 启动 cri-multiplex -> 创建 RuntimeClass
# 默认不切换 kubelet endpoint；需要时另跑: ./k8s-deploy.sh kubelet-endpoint
deploy_cri_multiplex() {
    local bin
    bin="$(default_cri_multiplex_bin)"
    local mux_socket="/run/cri-multiplex.sock"
    local containerd_socket="/run/containerd/containerd.sock"
    local orchestrator_addr="${CRI_MULTIPLEX_ORCHESTRATOR:-localhost:5008}"
    local cni_enabled="${CRI_MULTIPLEX_CNI_ENABLED:-true}"
    # Cube CRI backend. Defaults keep android/e2b-only behavior;
    # export CRI_MULTIPLEX_CUBE_ENABLED=true to open Cube.
    local cube_enabled="${CRI_MULTIPLEX_CUBE_ENABLED:-false}"
    local cubelet_address="${CRI_MULTIPLEX_CUBELET:-127.0.0.1:9999}"
    local unit_file="/etc/systemd/system/cri-multiplex.service"

    info "部署 cri-multiplex ..."
    info "cube-enabled=${cube_enabled} cubelet-address=${cubelet_address}"

    # ① 检查二进制
    if [ ! -x "$bin" ]; then
        error "未找到可执行文件 $bin（可通过 CRI_MULTIPLEX_BIN 指定路径）"
    fi

    case "$cni_enabled" in
        true)
            # 先校验插件、再落盘配置：插件缺失时不在磁盘残留 conflist，
            # 否则重跑会命中"配置已存在"分支，规划的 E2B_CNI_SUBNET 被静默忽略
            [ -x /opt/cni/bin/bridge ] && [ -x /opt/cni/bin/host-local ] || error "缺少 CNI 插件，请先执行: $0 download-cni"
            configure_e2b_cni /etc/cni/net-e2b.d || error "CNI 配置失败，尚未修改或重启 cri-multiplex 服务"
            ;;
        false) info "不启用 CNI，跳过插件检查和配置生成，已有配置保留" ;;
        *) error "CRI_MULTIPLEX_CNI_ENABLED 须为 true/false" ;;
    esac

    # ② 创建 systemd 服务单元（保证开机自启与崩溃重启）
    info "创建 systemd 服务: $unit_file"
    cat > "$unit_file" << EOF
[Unit]
Description=cri-multiplex (CRI multi-runtime multiplexer)
After=containerd.service
Wants=containerd.service

[Service]
ExecStart=${bin} -socket ${mux_socket} -containerd-socket ${containerd_socket} -orchestrator-address ${orchestrator_addr} \
-orchestrator-proxy-address localhost:5007 \
  -state-dir /var/lib/cri-multiplex/state \
  -orphan-reconcile-enabled=1 \
  -orphan-reconcile-interval 60s \
  -orphan-grace-period 120s \
  -cleanup-max-retries 10 \
  -cni-enabled=${cni_enabled} \
  -cni-conf-dir /etc/cni/net-e2b.d \
  -cni-bin-dir /opt/cni/bin \
  -cni-ifname eth0 \
  -cni-netns-dir /var/run/netns \
  -hide-sandbox-label flux-sandbox.io/direct=true \
  -cube-enabled=${cube_enabled} \
  -cubelet-address ${cubelet_address}
Restart=always
RestartSec=3
# 运行时 socket 目录
RuntimeDirectory=cri-multiplex

[Install]
WantedBy=multi-user.target
EOF
    systemctl daemon-reload
    systemctl enable cri-multiplex
    systemctl restart cri-multiplex
    # 持续等待 socket 就绪
    info "等待 cri-multiplex socket 就绪: $mux_socket ..."
    local wait_i=0
    while [ ! -S "$mux_socket" ]; do
        wait_i=$((wait_i + 1))
        if [ "$wait_i" -gt 60 ]; then
            error "cri-multiplex socket 未就绪: $mux_socket（见 journalctl -u cri-multiplex -n 50）"
        fi
        sleep 0.5
    done
    success "cri-multiplex socket 已就绪: $mux_socket"
    info "未切换 kubelet endpoint（默认保留 containerd）。需要时执行: $0 kubelet-endpoint"

    # worker 由 Master 统一创建集群资源，不需要管理员 kubeconfig。
    if [ "${CRI_MULTIPLEX_CREATE_RUNTIMECLASSES:-true}" = true ]; then
        create_runtimeclasses
    fi
}

create_runtimeclasses() {
    if ! command -v kubectl >/dev/null 2>&1; then
        error "kubectl 未安装，无法创建 RuntimeClass（纯节点部署可设 CRI_MULTIPLEX_CREATE_RUNTIMECLASSES=false）"
    fi
    info "创建 RuntimeClass (android / e2b / cube) ..."
    cat << 'EOF' | kubectl apply -f -
apiVersion: node.k8s.io/v1
kind: RuntimeClass
metadata:
  name: android
handler: android
---
apiVersion: node.k8s.io/v1
kind: RuntimeClass
metadata:
  name: e2b
handler: e2b
---
apiVersion: node.k8s.io/v1
kind: RuntimeClass
metadata:
  name: cube
handler: cube
EOF
    kubectl get runtimeclass 2>/dev/null || true
    success "RuntimeClass 创建完成"
}

# 卸载 cri-multiplex
# 流程: 恢复 kubelet endpoint -> 删除 RuntimeClass -> 停止并移除 systemd 服务 -> 清理状态目录
uninstall_cri_multiplex() {
    local mux_socket="/run/cri-multiplex.sock"
    local unit_file="/etc/systemd/system/cri-multiplex.service"

    info "卸载 cri-multiplex ..."

    # ① 恢复 kubelet 运行时 endpoint（cri-multiplex.sock -> containerd.sock）
    info "① 恢复 kubelet 运行时 endpoint ..."
    local flags_file="${KUBELET_FLAGS_FILE:-/var/lib/kubelet/kubeadm-flags.env}"
    if [ -f "$flags_file" ] && grep -q "unix://${mux_socket}" "$flags_file"; then
        # 备份后替换回 containerd.sock
        cp -a "$flags_file" "${flags_file}.bak.$(date +%s)"
        sed -i "s#--container-runtime-endpoint=[^ \"']*#--container-runtime-endpoint=unix:///run/containerd/containerd.sock#g" "$flags_file"
        success "kubeadm-flags.env 已恢复: endpoint=/run/containerd/containerd.sock"
        systemctl restart kubelet
        sleep 3
        if systemctl is-active --quiet kubelet; then
            success "kubelet 已重启并运行中"
        else
            warn "kubelet 未正常运行，请检查: journalctl -u kubelet -n 50"
        fi
    else
        info "kubelet 未使用 cri-multiplex endpoint，跳过恢复"
    fi

    # ② 删除 RuntimeClass（android / e2b / cube）
    if command -v kubectl >/dev/null 2>&1; then
        info "② 删除 RuntimeClass (android / e2b / cube) ..."
        kubectl delete runtimeclass android --ignore-not-found >/dev/null 2>&1 || true
        kubectl delete runtimeclass e2b --ignore-not-found >/dev/null 2>&1 || true
        kubectl delete runtimeclass cube --ignore-not-found >/dev/null 2>&1 || true
        success "RuntimeClass 已删除"
    else
        warn "kubectl 未安装，跳过 RuntimeClass 删除（可手动执行: kubectl delete runtimeclass android e2b cube）"
    fi

    # ③ 停止并禁用 systemd 服务，删除单元文件
    info "③ 停止并移除 cri-multiplex 服务 ..."
    if [ -f "$unit_file" ]; then
        systemctl stop cri-multiplex >/dev/null 2>&1 || true
        systemctl disable cri-multiplex >/dev/null 2>&1 || true
        rm -f "$unit_file"
        systemctl daemon-reload
        success "cri-multiplex 服务已停止并移除"
    else
        info "未找到 $unit_file，跳过服务卸载"
    fi

    # ④ 清理状态目录
    info "④ 清理状态目录 ..."
    rm -rf /var/lib/cri-multiplex

    success "cri-multiplex 卸载完成"
}

install_buildkit() {
    case "$(uname -m)" in
        x86_64)
            ARCH=amd64
            ;;
        aarch64*)
            ARCH=arm64
            ;;
        *)
            echo "$(uname -m), isn't supported"
            exit 1
            ;;
    esac

    wget --no-check-certificate https://openfuyao.obs.cn-north-4.myhuaweicloud.com/moby/buildkit/releases/download/v0.27.1/buildkit-v0.27.1.linux-${ARCH}.tar.gz

    tar -xvzf buildkit-v0.27.1.linux-${ARCH}.tar.gz -C /usr/local/bin/
    mv /usr/local/bin/bin/buildctl /usr/local/bin/bin/buildkitd /usr/local/bin/
    mkdir -p /etc/buildkit
    cat > /etc/buildkit/buildkitd.toml <<'EOF'
[worker.oci]
  enabled = false

[worker.containerd]
  namespace = "default"
  address = "/run/containerd/containerd.sock"
EOF
    cat > /usr/lib/systemd/system/buildkit.service <<'EOF'
[Unit]
Description=BuildKit
Requires=buildkit.socket
After=buildkit.socket
Documentation=https://github.com/moby/buildkit

[Service]
Type=notify
ExecStart=/usr/local/bin/buildkitd --addr fd://

[Install]
WantedBy=multi-user.target
EOF
    cat > /usr/lib/systemd/system/buildkit.socket <<'EOF'
[Unit]
Description=BuildKit
Documentation=https://github.com/moby/buildkit

[Socket]
ListenStream=%t/buildkit/buildkitd.sock
SocketMode=0660

[Install]
WantedBy=sockets.target
EOF
    systemctl enable --now buildkit.service buildkit.socket
}

# ===================== 主流程 =====================
main() {
    local action="${1:-help}"
    # 全局变量（由子函数设置）
    GENERATED_CONFIG=""
    RESOLVED_CONFIG=""

    case "$action" in
        prep)
            install_system_deps
            download_kubekey
            download_cni_plugins
            generate_config
            ;;
        create)
            create_cluster
            verify_cluster
            deploy_ingress
            configure_domain_access
            ;;
        all)
            # all 流程: prep 生成配置后，要求用户通过 CONFIG_FILE 指定已编辑的配置
            if [ -z "$CONFIG_FILE" ]; then
                install_system_deps
                download_kubekey
                download_cni_plugins
                generate_config
                warn "all 流程需要已编辑的配置文件"
                error "请编辑 $GENERATED_CONFIG 后重新执行: CONFIG_FILE=<path> $0 all"
            fi
            create_cluster
            verify_cluster
            deploy_ingress
            configure_domain_access
            ;;
        configure-domain)
            # 单独执行域名访问配置（e2b 部署后补建 wildcard Ingress）
            configure_domain_access
            ;;
        cri-multiplex)
            # 生成 CNI 配置后部署 cri-multiplex 并创建 RuntimeClass（默认不改 kubelet endpoint）
            deploy_cri_multiplex
            ;;
        cri-multiplex-uninstall)
            # 卸载 cri-multiplex：若曾切换则恢复 kubelet endpoint、删除 RuntimeClass、移除 systemd 服务
            uninstall_cri_multiplex
            ;;
        runtimeclasses)
            create_runtimeclasses
            ;;
        kubelet-endpoint)
            # 显式切换 kubelet 运行时 endpoint（containerd.sock -> cri-multiplex.sock）并重启 kubelet
            # 须在 cri-multiplex 已部署后按需执行，不作为 cri-multiplex 子命令的默认步骤
            switch_kubelet_endpoint
            ;;
        buildkit)
            # 安装 buildkit（节点级操作）
            install_buildkit
            ;;
        download-cni)
            # 单独下载 CNI 插件
            download_cni_plugins
            ;;
        help|--help|-h)
            echo "用法: $0 <prep|create|all|configure-domain|cri-multiplex|cri-multiplex-uninstall|kubelet-endpoint|runtimeclasses|buildkit|download-cni>"
            echo ""
            echo "  prep              安装依赖、下载 kk 和 CNI 插件、生成集群配置（需手动编辑节点信息）"
            echo "  create            根据配置文件创建集群、验证状态、部署 ingress-nginx、配置域名访问"
            echo "  all               prep + create（需通过 CONFIG_FILE 指定已编辑的配置）"
            echo "  configure-domain  单独配置 *.e2b.app 域名访问（CoreDNS rewrite + wildcard Ingress）"
            echo "                    （e2b 部署后执行以补建 wildcard Ingress）"
            echo "  cri-multiplex     部署 cri-multiplex、创建 RuntimeClass（默认不切换 kubelet endpoint）"
            echo "                    （需先安装二进制和 CNI 插件；缺失时自动生成 CNI 配置，已有配置保留）"
            echo "  runtimeclasses    在 Master 创建 android/e2b/cube RuntimeClass（不安装节点服务）"
            echo "  cri-multiplex-uninstall  卸载 cri-multiplex：若曾切换则恢复 kubelet endpoint、删除 RuntimeClass、"
            echo "                    移除 systemd 服务（节点级操作，需在每个节点执行）"
            echo "  kubelet-endpoint  显式切换 kubelet 运行时 endpoint 并重启 kubelet"
            echo "                    （cri-multiplex 已部署后按需执行；不随 cri-multiplex 默认执行）"
            echo "  buildkit          安装并启用 buildkit"
            echo "  download-cni      单独下载并安装 CNI 插件到 /opt/cni/bin"
            echo ""
            echo "环境变量:"
            echo "  KUBEKEY_VERSION      KubeKey 版本（默认 $DEFAULT_KUBEKEY_VERSION）"
            echo "  K8S_VERSION          K8S 版本（默认 v1.32.5）"
            echo "  CNI_PLUGINS_VERSION  CNI 插件版本（默认 $DEFAULT_CNI_PLUGINS_VERSION）"
            echo "  CLUSTER_NAME         集群名（默认 k8s）"
            echo "  CONFIG_FILE              指定配置文件路径（create/all 使用）"
            echo "  HOST_IP                  本机 IP（默认自动探测，prep 生成配置时使用）"
            echo "  NODE_PASSWORD            节点 SSH 密码（必须通过环境变量提供）"
            echo "  CRI_MULTIPLEX_BIN          cri-multiplex 二进制路径（默认：脚本同目录 bin/cri-multiplex → /opt/e2b-infra/bin/cri-multiplex）"
            echo "  CRI_MULTIPLEX_ORCHESTRATOR orchestrator 地址（默认 localhost:5008）"
            echo "  KUBELET_FLAGS_FILE         kubelet 启动参数文件路径（默认 /var/lib/kubelet/kubeadm-flags.env）"
            echo "  CRI_MULTIPLEX_CREATE_RUNTIMECLASSES  是否创建集群资源（默认 true；worker 设 false）"
            echo "  CRI_MULTIPLEX_CNI_ENABLED   是否启用 CNI（单独运行默认 true；deploy-worker.sh 按子网参数决定）"
            echo "  E2B_CNI_SUBNET             首次生成 CNI 配置的子网（默认 $E2B_CNI_DEFAULT_SUBNET；多节点须互不重叠）"
            echo ""
            echo "示例:"
            echo "  $0 prep                                  # 生成 config-k8s-arm64.yaml（自动填充本机 IP）"
            echo "  vi config-k8s-arm64.yaml                 # 按需修改多节点/密码"
            echo "  $0 create                                # 创建集群"
            echo "  HOST_IP=10.0.0.5 NODE_PASSWORD=secret $0 prep   # 指定 IP 和密码生成配置"
            echo "  $0 buildkit                              # 安装 buildkit"
            echo "  $0 download-cni                          # 下载 CNI 插件"
            echo "  $0 cri-multiplex                         # 默认子网 $E2B_CNI_DEFAULT_SUBNET"
            echo "  E2B_CNI_SUBNET=10.240.4.0/22 $0 cri-multiplex  # 为本节点指定子网"
            echo "  $0 kubelet-endpoint                      # 单独切换 kubelet endpoint 并重启"
            echo "  $0 cri-multiplex-uninstall               # 卸载 cri-multiplex 并恢复 kubelet endpoint"
            echo "  CNI_PLUGINS_VERSION=$DEFAULT_CNI_PLUGINS_VERSION $0 download-cni    # 指定版本下载 CNI 插件"
            ;;
        *)
            error "未知操作: $action（支持: prep / create / all / configure-domain / cri-multiplex / cri-multiplex-uninstall / kubelet-endpoint / runtimeclasses / buildkit / download-cni / help）"
            ;;
    esac
}

main "$@"
