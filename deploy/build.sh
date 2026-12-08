#!/bin/bash

# ===================== 基础配置 =====================
WORK_DIR=$(cd "$(dirname "$0")" && pwd)  # 转为绝对路径，避免相对路径问题
DEP_DIR="$WORK_DIR/dep"
E2B_DIR="/opt/e2b-infra"
mkdir -p "$DEP_DIR"
# 定义默认端口（可通过参数覆盖，后续扩展）
NOMAD_PORT=4646
# 用绝对路径加载 .env：从任意 CWD 调用脚本都能命中；此处 error() 尚未定义（common.sh 在下方加载），内联 echo+exit
source "$WORK_DIR/.env" || { echo "❌ .env 加载失败：$WORK_DIR/.env" >&2; exit 1; }
# build.sh 内部统一使用 HARBOR_USER；.env 中的变量名为 HARBOR_USERNAME（改 .env 即生效）
HARBOR_USER="${HARBOR_USERNAME:-admin}"
# PG_PORT 派生自 .env 的 POSTGRES_PORT，保持单一数据源（须在 source .env 之后）
PG_PORT="${POSTGRES_PORT:-5432}"
# orchestrator 直接运行宿主机二进制：K8S 使用 systemd，Nomad 支持 raw_exec 或 systemd。
ORCHESTRATOR_TYPE="${ORCHESTRATOR_TYPE:-}"
# PostgreSQL 组件开关：默认安装内置 postgres；显式置 false 时跳过（使用外部实例，POSTGRES_CONNECTION_STRING 指向外部地址）
ENABLE_POSTGRES="${ENABLE_POSTGRES:-true}"
# Redis 组件开关：默认安装内置 redis；显式置 false 时跳过（组件降级运行，edge 域名路由目录不可用）
export ENABLE_REDIS="${ENABLE_REDIS:-true}"
# ENABLE_REDIS=false 时组件注入地址置空（REDIS_URL 为空触发代码内 ErrRedisDisabled 降级），存储后端强制 memory
if [ "$ENABLE_REDIS" = "true" ]; then
    export REDIS_ENDPOINT="${REDIS_ENDPOINT:-${REDIS_URL:-redis.service.consul}:${REDIS_PORT:-6379}}"
else
    export REDIS_ENDPOINT=""
    if [ "${SANDBOX_STORAGE_BACKEND:-redis}" = "redis" ]; then
        echo "ENABLE_REDIS=false，SANDBOX_STORAGE_BACKEND 强制降级为 memory（原值 redis 需要 Redis）"
        export SANDBOX_STORAGE_BACKEND="memory"
    fi
fi
# edge（client-proxy）组件开关：默认安装；显式置 false 时跳过（沙箱域名路由 *.e2b.app 不可用，API 直连功能不受影响）
export ENABLE_EDGE="${ENABLE_EDGE:-true}"
# api 组件开关：默认部署内置 api；显式置 false 时 helm 不渲染 api Deployment/Service（API 由外部承载，仅 k8s 模式生效）
export ENABLE_API="${ENABLE_API:-true}"
# Nomad/Consul 健康检查端口
CONSUL_HTTP_PORT=8500
HOST_IP="$SERVER_IPS"
CONTAINER_RUNTIME=""

# 设置容器运行时命令
# 优先使用 docker，若不存在则回退到 nerdctl（通常用于 k8s 节点）
# 可通过 --runtime docker|nerdctl 显式指定
set_container_runtime() {
    local explicit_runtime="${1:-}"

    if [ -n "$explicit_runtime" ]; then
        case "$explicit_runtime" in
            docker)
                if ! command -v docker >/dev/null 2>&1; then
                    error "显式指定 docker，但系统中未找到 docker 命令"
                    exit 1
                fi
                DOCKER_CMD="docker"
                DOCKER_COMPOSE_CMD="docker-compose"
                CONTAINERD_SERVICE="docker"
                ;;
            nerdctl)
                if ! command -v nerdctl >/dev/null 2>&1; then
                    error "显式指定 nerdctl，但系统中未找到 nerdctl 命令"
                    exit 1
                fi
                DOCKER_CMD="nerdctl"
                DOCKER_COMPOSE_CMD="nerdctl compose"
                CONTAINERD_SERVICE="containerd"
                ;;
            *)
                error "不支持的容器运行时: $explicit_runtime（仅支持 docker/nerdctl）"
                exit 1
                ;;
        esac
        info "使用显式指定的容器运行时: $DOCKER_CMD"
        return
    fi

    if command -v docker >/dev/null 2>&1; then
        DOCKER_CMD="docker"
        DOCKER_COMPOSE_CMD="docker-compose"
        CONTAINERD_SERVICE="docker"
    elif command -v nerdctl >/dev/null 2>&1; then
        DOCKER_CMD="nerdctl"
        DOCKER_COMPOSE_CMD="nerdctl compose"
        CONTAINERD_SERVICE="containerd"
    else
        error "未检测到可用的容器运行时（docker/nerdctl）"
        exit 1
    fi
}

# ===================== 颜色输出函数（公共库，与 deploy.sh 共用）=====================
source "$WORK_DIR/common.sh"

# 设置初始架构为自动检测值（common.sh::detect_default_arch），可用 --arch 覆盖
ARCH="$(detect_default_arch)"

# ===================== 安装函数 =====================
install_base_packages() {
    # 自动识别包管理器，兼容 yum/apt
    if command -v apt-get >/dev/null 2>&1; then
        apt-get update && apt-get install -y curl unzip jq tar rsync dnsmasq
    elif command -v yum >/dev/null 2>&1; then
        yum install -y curl unzip jq tar rsync dnsmasq
    else
        error "不支持的包管理器，仅支持 yum / apt"
    fi
}

# --- 函数：拉取并重命名 Docker 镜像 (带存在性检查) ---
pull_docker_images() {

    # openEuler 基础镜像仅 ARM 架构使用，x86_64 跳过下载与解压
    if [ "$ARCH" = "arm64" ]; then
        local base_image_tar="$DEP_DIR/openEuler-docker.aarch64.tar.xz"
        if [ ! -s "$base_image_tar" ]; then
            wget https://repo.openeuler.org/openEuler-24.03-LTS-SP3/docker_img/aarch64/openEuler-docker.aarch64.tar.xz -O "$base_image_tar" \
                || error "openEuler 基础镜像下载失败"
        fi

        # 解压 tar.xz 得到 docker load 可识别的 tar 镜像并加载（-k 保留源文件）
        local base_image_inner_tar="$DEP_DIR/openEuler-docker.aarch64.tar"
        if [ -s "$base_image_tar" ] && [ ! -f "$base_image_inner_tar" ]; then
            echo "正在解压: $base_image_tar"
            xz -dk "$base_image_tar" || error "openEuler 基础镜像解压失败"
        fi
    fi

    # 加载本地镜像包（.tar / .tar.gz）
    local file
    for file in "$DEP_DIR"/*.tar "$DEP_DIR"/*.tar.gz; do
        [ -f "$file" ] || continue
        echo "正在加载镜像: $file"
        $DOCKER_CMD load -i "$file"
    done

    echo ">>> 正在检查并拉取 Docker 镜像..."
    # 架构后缀映射：arm64 镜像带 -linuxarm64 后缀，x86_64 无后缀
    local arch_suffix=""
    [ "$ARCH" = "arm64" ] && arch_suffix="-linuxarm64"

    local images=(
        "swr.cn-north-4.myhuaweicloud.com/ddn-k8s/docker.io/library/debian:bookworm-slim${arch_suffix}|debian:bookworm-slim"
    )
    # Redis 可选：ENABLE_REDIS=false 时不拉取内置 redis 镜像（组件降级运行）
    if [ "$ENABLE_REDIS" = "true" ]; then
        images+=(
            "swr.cn-north-4.myhuaweicloud.com/ddn-k8s/docker.io/redis:7.4.4-alpine${arch_suffix}|redis:7.4.4-alpine"
        )
    fi
    # PostgreSQL 可选：ENABLE_POSTGRES=false 时不拉取内置 postgres 镜像（使用外部实例）
    if [ "$ENABLE_POSTGRES" = "true" ]; then
        images+=(
            "swr.cn-north-4.myhuaweicloud.com/ddn-k8s/docker.io/postgres:latest${arch_suffix}|postgres:latest"
        )
    fi
    # K8S 模式额外拉取 busybox 和 ubuntu（两种架构均需要）
    if [ "$DEPLOY_MODE" = "k8s" ]; then
        images+=(
            "swr.cn-north-4.myhuaweicloud.com/ddn-k8s/docker.io/library/busybox:latest${arch_suffix}|busybox:latest"
            "swr.cn-north-4.myhuaweicloud.com/ddn-k8s/docker.io/ubuntu:24.04${arch_suffix}|ubuntu:24.04"
        )
    fi
    
    for item in "${images[@]}"; do
        local remote_img="${item%|*}"
        local local_tag="${item#*|}"
        
        # 1. 检查本地是否已经存在目标标签 (local_tag)
        if $DOCKER_CMD inspect --type=image "$local_tag" >/dev/null 2>&1; then
            echo "  [跳过] 镜像 $local_tag 已存在，无需拉取。"
            continue
        fi
        if $DOCKER_CMD inspect --type=image "$remote_img" >/dev/null 2>&1; then
            echo "  [发现] 本地已存在原始镜像，正在直接重命名..."
            $DOCKER_CMD tag "$remote_img" "$local_tag"
            $DOCKER_CMD rmi "$remote_img" >/dev/null 2>&1
            continue
        fi

        # 2. 如果不存在，则拉取并重命名
        echo "  [执行] 正在从远程拉取: $remote_img"
        if $DOCKER_CMD pull "$remote_img"; then
            echo "  [成功] 重命名为: $local_tag"
            $DOCKER_CMD tag "$remote_img" "$local_tag"
            $DOCKER_CMD rmi "$remote_img" >/dev/null 2>&1
        else
            error "  [错误] 无法拉取镜像: $remote_img"
        fi
    done
    # K8S 模式：将 busybox 导入 containerd
    if [ "$DEPLOY_MODE" = "k8s" ]; then
        $DOCKER_CMD save -o busybox.tar busybox:latest
        ctr -n k8s.io images import busybox.tar
    fi
}

install_consul() {
    info "开始安装 Consul..."
    # 兼容旧 RPM 中脚本缺少执行位，并从脚本目录定位安装器。
    bash "$WORK_DIR/install-consul.sh" --version "${CONSUL_VERSION}" || error "Consul 安装失败"
}

install_nomad() {
    info "开始安装 Nomad..."
    bash "$WORK_DIR/install-nomad.sh" --version "${NOMAD_VERSION}" || error "Nomad 安装失败"
}

install_docker() {
    info "开始安装 Docker..."
    # 本机可能尚无任何容器运行时（--deploy docker 场景），docker 由本函数自行安装
    DOCKER_CMD="${DOCKER_CMD:-docker}"
    DOCKER_COMPOSE_CMD="${DOCKER_COMPOSE_CMD:-docker-compose}"

    # 1. 安装 docker 运行依赖（仅依赖包，docker 本体由下方 tgz 安装）
    if command -v apt-get >/dev/null 2>&1; then
        apt-get update -qq && apt-get install -y iptables ca-certificates xz-utils tar || error "安装 docker 依赖失败"
    elif command -v yum >/dev/null 2>&1; then
        yum install -y iptables ca-certificates xz tar || error "安装 docker 依赖失败"
    else
        error "不支持的包管理器，仅支持 yum / apt"
    fi

    # 2. 按架构选择 docker-compose 二进制
    local compose_file
    case "$ARCH" in
        x86_64) compose_file="docker-compose-linux-x86_64" ;;
        arm64)  compose_file="docker-compose-linux-aarch64" ;;
        *)      error "不支持的架构: $ARCH（仅支持 x86_64 / arm64）" ;;
    esac

    # 3. 校验依赖文件齐全
    if [ ! -f "$DEP_DIR/$compose_file" ] || [ ! -f "$DEP_DIR/docker-25.0.5.tgz" ]; then
        error "Docker 依赖文件缺失，请检查 $DEP_DIR 目录"
    fi

    # 4. 安装 docker-compose（标准路径 /usr/local/bin/）
    cp -f "$DEP_DIR/$compose_file" /usr/local/bin/docker-compose || error "复制 docker-compose 失败"
    chmod +x /usr/local/bin/docker-compose || error "添加 docker-compose 执行权限失败"

    # 5. 解压并安装 docker 二进制
    tar -xzf "$DEP_DIR/docker-25.0.5.tgz" -C "$DEP_DIR" || error "解压 docker 包失败"
    cp -f "$DEP_DIR/docker/"* /usr/bin/ || error "复制 docker 二进制文件失败"
    rm -rf "$DEP_DIR/docker" || true  # 清理解压残留

    # 6. 确保 docker systemd unit 存在（全新机器默认无 docker.service）
    if [ ! -f /etc/systemd/system/docker.service ] && [ ! -f /usr/lib/systemd/system/docker.service ]; then
        cat > /etc/systemd/system/docker.service <<'EOF'
[Unit]
Description=Docker Application Container Engine
Documentation=https://docs.docker.com
After=network-online.target firewalld.service
Wants=network-online.target

[Service]
Type=notify
ExecStart=/usr/bin/dockerd
ExecReload=/bin/kill -s HUP $MAINPID
LimitNOFILE=infinity
LimitNPROC=infinity
LimitCORE=infinity
TasksMax=infinity
Delegate=yes
KillMode=process
Restart=always
RestartSec=2
TimeoutStartSec=0

[Install]
WantedBy=multi-user.target
EOF
        warn "系统无 docker.service，已生成默认 unit（/etc/systemd/system/docker.service）"
    fi
    systemctl daemon-reload || error "systemd daemon-reload 失败"

    # 7. 启动并设置自启
    systemctl enable docker >/dev/null 2>&1 || warn "设置 docker 开机自启失败（非致命）"
    systemctl restart docker || error "重启 docker 服务失败"

    # 8. 验证 docker 守护进程可用（info 校验 daemon 可达，version 只校验客户端）
    if ! $DOCKER_CMD info >/dev/null 2>&1; then
        error "Docker 守护进程不可达，建议查看日志：journalctl -u docker -n 50"
    fi
    success "Docker 安装成功！版本：$($DOCKER_CMD --version | awk '{print $3}')"
    info "docker-compose 版本：$($DOCKER_COMPOSE_CMD --version)"
}

install_minio() {
    info "开始安装 MinIO..."
    # 检查依赖文件
    if [ ! -f "$DEP_DIR/minio" ] || [ ! -f "$DEP_DIR/minio.yml" ] || [ ! -f "$DEP_DIR/minio.service" ]; then
        error "MinIO 依赖文件缺失，请检查 $DEP_DIR 目录"
    fi
    
    # 安装 minio 二进制文件
    cp -f "$DEP_DIR/minio" /usr/local/bin || error "复制 minio 二进制文件失败"
    chmod +x /usr/local/bin/minio || error "添加 minio 执行权限失败"
    
    # 创建数据目录
    mkdir -p /root/data/minio || error "创建 MinIO 数据目录失败"
    
    # 复制配置文件
    cp -f "$DEP_DIR/minio.yml" /etc/default/minio || error "复制 minio 配置文件失败"
    cp -f "$DEP_DIR/minio.service" /etc/systemd/system/minio.service || error "复制 minio 服务文件失败"
    
    # 启动并设置自启
    systemctl daemon-reload || error "daemon-reload 失败"
    systemctl enable minio || warn "设置 minio 开机自启失败（非致命）"
    systemctl start minio || error "启动 minio 服务失败"
    
    # 健康检查
    info "等待 MinIO 健康检查通过..."
    HEALTH_CHECK=""
    for ((i=0; i<10; i++)); do
        HEALTH_CHECK=$(curl -s -o /dev/null -w "%{http_code}" --connect-timeout 2 "http://$HOST_IP:$MINIO_PORT/minio/health/ready")
        if [ "$HEALTH_CHECK" = "200" ]; then
            break
        fi
        sleep 2
    done
    
    if [ "$HEALTH_CHECK" = "200" ]; then
        success "MinIO 安装并启动成功！健康检查通过（HTTP 200）"
        info "控制台访问地址：http://$HOST_IP:$MINIO_CONSOLE_PORT"
        return 0
    else
        error "MinIO 启动失败！健康检查返回码：$HEALTH_CHECK\n建议查看日志：journalctl -u minio -f"
    fi
}

install_harbor() {
    info "开始安装 Harbor..."
    # 已解压则跳过（重复执行幂等）；以官方包标志 install.sh 为准，缺失说明上次解压不完整，重新解压
    if [ -f "$WORK_DIR/harbor/install.sh" ]; then
        info "Harbor 已解压（$WORK_DIR/harbor），跳过解压步骤"
        cd "$WORK_DIR/harbor" || error "进入 Harbor 目录失败"
        return 0
    fi

    # 检查安装包（按架构选择）
    local harbor_tar
    case "$ARCH" in
        x86_64) harbor_tar="$DEP_DIR/harbor-offline-installer-v2.13.0.tgz" ;;
        arm64)  harbor_tar="$DEP_DIR/harbor-offline-installer-aarch64-v2.13.0.tgz" ;;
    esac
    if [ ! -f "$harbor_tar" ]; then
        error "Harbor 安装包不存在：$harbor_tar"
    fi

    # 解压安装包
    tar -xvf "$harbor_tar" -C "$WORK_DIR" || error "解压 Harbor 安装包失败"
    cd "$WORK_DIR/harbor" || error "进入 Harbor 目录失败"
}

# Harbor nginx 实际挂载的是 $HARBOR_DATA_DIR/secret/cert/server.{crt,key}（不是 /etc/harbor/certs）
harbor_sync_runtime_certs() {
    local secret_dir="${HARBOR_DATA_DIR%/}/secret/cert"
    if [ -z "${HARBOR_DATA_DIR:-}" ]; then
        warn "HARBOR_DATA_DIR 未设置，跳过同步 runtime 证书"
        return 0
    fi
    if [ ! -f "$HARBOR_CERTS_DIR/harbor.crt" ] || [ ! -f "$HARBOR_CERTS_DIR/harbor.key" ]; then
        warn "缺少 $HARBOR_CERTS_DIR/harbor.crt|key，跳过同步 runtime 证书"
        return 0
    fi
    mkdir -p "$secret_dir" || error "创建 $secret_dir 失败"
    cp -f "$HARBOR_CERTS_DIR/harbor.crt" "$secret_dir/server.crt" || error "同步 server.crt 失败"
    cp -f "$HARBOR_CERTS_DIR/harbor.key" "$secret_dir/server.key" || error "同步 server.key 失败"
    # Harbor 容器内证书属主多为 uid 10000
    chown 10000:10000 "$secret_dir/server.crt" "$secret_dir/server.key" 2>/dev/null || true
    chmod 644 "$secret_dir/server.crt" 2>/dev/null || true
    chmod 600 "$secret_dir/server.key" 2>/dev/null || true
    info "已同步 Harbor 运行时证书到 $secret_dir"
    local runtime="${DOCKER_CMD:-docker}"
    if command -v "$runtime" >/dev/null 2>&1 && \
       $runtime ps --format '{{.Names}}' 2>/dev/null | grep -qx 'nginx'; then
        info "重启 Harbor nginx 以加载新证书..."
        $runtime restart nginx >/dev/null 2>&1 || warn "重启 nginx 失败，请手动 docker restart nginx"
    fi
}

harbor_cert_is_ca_true() {
    local crt="$1"
    [ -f "$crt" ] || return 1
    openssl x509 -in "$crt" -noout -ext basicConstraints 2>/dev/null | grep -q 'CA:TRUE'
}

install_harbor_certs() {
    info "生成 Harbor SSL 证书..."
    mkdir -p "$HARBOR_CERTS_DIR" || error "创建 Harbor 证书目录失败"

    local need_gen=true
    # 幂等：已有且带 CA:TRUE 则跳过；旧版 CA:FALSE 自签叶子证会导致 containerd unknown authority，强制重签
    if [ -f "$HARBOR_CERTS_DIR/harbor.crt" ] && [ -f "$HARBOR_CERTS_DIR/harbor.key" ]; then
        if harbor_cert_is_ca_true "$HARBOR_CERTS_DIR/harbor.crt"; then
            info "Harbor 证书已存在且 CA:TRUE（$HARBOR_CERTS_DIR），跳过生成；如需重签请先删除 crt/key 并重新分发信任"
            need_gen=false
        else
            warn "检测到旧证书 basicConstraints 非 CA:TRUE（containerd 无法作信任根），将重签"
            mv -f "$HARBOR_CERTS_DIR/harbor.crt" "$HARBOR_CERTS_DIR/harbor.crt.bak.$(date +%s)" 2>/dev/null || true
            mv -f "$HARBOR_CERTS_DIR/harbor.key" "$HARBOR_CERTS_DIR/harbor.key.bak.$(date +%s)" 2>/dev/null || true
        fi
    fi

    if [ "$need_gen" = true ]; then
        if [ ! -f "$DEP_DIR/harbor.cnf" ]; then
            error "证书配置文件缺失，请检查 $DEP_DIR/harbor.cnf"
        fi
        cp -f "$DEP_DIR/harbor.cnf" "$HARBOR_CERTS_DIR/" || error "复制 harbor.cnf 失败"
        # 只替换占位符 {ip}（勿用裸 s/ip/，会误伤 keyEncipherment）
        sed -i "s/{ip}/$HOST_IP/g" "$HARBOR_CERTS_DIR/harbor.cnf" || error "修改 harbor.cnf 中的 IP 地址失败"

        openssl req -x509 -nodes -days 3650 -newkey rsa:2048 \
            -keyout "$HARBOR_CERTS_DIR/harbor.key" \
            -out "$HARBOR_CERTS_DIR/harbor.crt" \
            -config "$HARBOR_CERTS_DIR/harbor.cnf" \
            -extensions v3_req || error "生成 SSL 证书失败"

        if ! harbor_cert_is_ca_true "$HARBOR_CERTS_DIR/harbor.crt"; then
            error "新证书仍无 CA:TRUE，请检查 $DEP_DIR/harbor.cnf 的 [v3_req]"
        fi
        success "Harbor SSL 证书生成完成（CA:TRUE）: $HARBOR_CERTS_DIR/"
    fi

    # 同步到 Harbor 实际挂载路径，并刷新 docker/containerd 信任材料的调用方见 configure_harbor_cert_trust
    harbor_sync_runtime_certs

    if [ "$DEPLOY_MODE" = "k8s" ]; then
        # configmap 创建依赖集群，前置可达性检查避免抛出 kubectl 原始连接错误
        if ! kubectl cluster-info >/dev/null 2>&1; then
            error "创建 harbor-ca-cert ConfigMap 需要 K8S 集群就绪，当前 kubectl 无法连接集群"
        fi
        # 确保 e2b 命名空间存在，不存在则创建
        if ! kubectl get namespace e2b >/dev/null 2>&1; then
            info "命名空间 e2b 不存在，创建 ..."
            kubectl create namespace e2b || error "创建命名空间 e2b 失败"
        fi
        if ! kubectl create configmap harbor-ca-cert \
            --from-file=harbor.crt="$HARBOR_CERTS_DIR/harbor.crt" \
            -n e2b \
            --dry-run=client -o yaml | kubectl apply -f -; then
            error "创建 harbor-ca-cert ConfigMap 失败，请检查 kubectl 连接与证书路径: $HARBOR_CERTS_DIR/harbor.crt"
        fi
    fi
}

install_postgres() {
    # 停止并删除已有容器（避免冲突）
    if $DOCKER_CMD ps -a --format "{{.Names}}" | grep -q "^postgres$"; then
        warn "检测到已有 postgres 容器，先停止并删除"
        $DOCKER_CMD stop postgres || true
        $DOCKER_CMD rm postgres || true
    fi
    
    # 启动容器（添加 --restart=always 保证开机自启）
    $DOCKER_CMD run -d --name postgres \
        -e POSTGRES_USER=postgres \
        -e POSTGRES_PASSWORD=local \
        -e POSTGRES_DB=mydatabase \
        -p "$PG_PORT:$PG_PORT" \
        --restart=always \
        postgres:latest || error "启动 PostgreSQL 容器失败"
}


dnsmasq_add_address() {
    local domain="${1:?请提供域名}"
    local ip="${2:?请提供IP地址}"
    local config_file="/etc/dnsmasq.conf"
    local entry="address=/${domain}/${ip}"
    
    if ! grep -qF "$entry" "$config_file"; then
        echo "$entry" >> "$config_file"
        info "DNS 配置已添加: $entry"
        systemctl restart dnsmasq
    else
        info "DNS 配置已存在，无需重复添加: $entry"
    fi
}

# 兼容 yum/dnf 安装 e2b-infra
install_e2b() {
    info "开始安装 e2b-infra..."
    # 单机替换相关文件
    local e2b_dir="/opt/e2b-infra"
    # 部署脚本已平铺于 deploy/ 并随分发流程同步至 $e2b_dir，install 不再重复拷贝
    # helm 目录随 RPM 包安装到 /opt/e2b-infra/helm，无需在此拷贝
    cp -fv "$e2b_dir/bin/orchestrator" /usr/bin/orchestrator
    cp -fv "$e2b_dir/bin/orchestrator" /usr/bin/template-manager
    chmod +x /usr/bin/orchestrator /usr/bin/template-manager
}

# ===================== orchestrator systemd 服务 =====================
# 安装 unit 与 wrapper（双模式同一份；K8S 模式 unit 的 After= 去掉 nomad.service）
# - k8s  ：安装并 enable（集群节点就绪后由 start_orchestrator_systemd 启动）
# - nomad：仅落盘 + daemon-reload，不 enable（避免与未迁移的 nomad job 双跑，迁移步骤见
#          docs/zh/orchestrator-systemd-deploy.md §5）
install_orchestrator_systemd() {
    if [ "$ORCHESTRATOR_TYPE" != "systemd" ]; then
        info "ORCHESTRATOR_TYPE=$ORCHESTRATOR_TYPE，跳过 orchestrator systemd 安装"
        return 0
    fi
    info "安装 e2b-orchestrator systemd 服务..."
    local src_unit="$E2B_DIR/e2b-orchestrator.service"
    local src_wrapper="$E2B_DIR/orchestrator-run.sh"
    # install_client 场景（K8S worker）：文件由 deploy-worker.sh 分发到 $E2B_DIR，或随 RPM 落盘
    [ -f "$src_unit" ] || src_unit="$WORK_DIR/e2b-orchestrator.service"
    [ -f "$src_wrapper" ] || src_wrapper="$WORK_DIR/orchestrator-run.sh"
    [ -f "$src_unit" ] || error "缺少 unit 文件：$E2B_DIR/e2b-orchestrator.service"
    [ -f "$src_wrapper" ] || error "缺少 wrapper 脚本：$E2B_DIR/orchestrator-run.sh"

    mkdir -p "$E2B_DIR/bin"
    cp -fv "$src_wrapper" "$E2B_DIR/bin/orchestrator-run.sh"
    chmod +x "$E2B_DIR/bin/orchestrator-run.sh"

    if [ "$DEPLOY_MODE" = "k8s" ]; then
        sed '/^After=/s/ nomad\.service//' "$src_unit" > /etc/systemd/system/e2b-orchestrator.service
    else
        cp -fv "$src_unit" /etc/systemd/system/e2b-orchestrator.service
    fi
    systemctl daemon-reload
    if [ "$DEPLOY_MODE" = "k8s" ]; then
        systemctl enable e2b-orchestrator
    else
        info "nomad 模式：unit 已落盘但未 enable，完成迁移后执行 systemctl enable --now e2b-orchestrator"
    fi
    success "e2b-orchestrator systemd 服务安装完成"
}

# 启动（幂等）：K8S 集群节点/单机部署完成后调用
start_orchestrator_systemd() {
    if [ "$ORCHESTRATOR_TYPE" != "systemd" ]; then
        return 0
    fi
    systemctl daemon-reload
    systemctl enable --now e2b-orchestrator || error "启动 e2b-orchestrator 服务失败"
}

uninstall_orchestrator_systemd() {
    if [ -f /etc/systemd/system/e2b-orchestrator.service ]; then
        info "卸载 e2b-orchestrator systemd 服务..."
        systemctl disable --now e2b-orchestrator 2>/dev/null || true
        rm -fv /etc/systemd/system/e2b-orchestrator.service
        systemctl daemon-reload
    fi
}

# ===================== 卸载函数 =====================
uninstall_postgres() {
    info "开始卸载 PostgreSQL..."
    if [ "$DEPLOY_MODE" = "k8s" ]; then
        # k8s 模式：PostgreSQL 由 helm 管理，stop() 中 helm uninstall 已删除 Deployment
        # 仅清理宿主机持久化数据（可选，默认保留以防误删）
        if [ -d /data/postgres ]; then
            warn "K8S 模式 PostgreSQL 数据目录 /data/postgres 仍保留，如需清除请手动 rm -rf"
        fi
    else
        # nomad 模式：清理 Docker 容器
        $DOCKER_CMD stop postgres || true
        $DOCKER_CMD rm postgres || true
        $DOCKER_CMD rmi postgres:latest || true
        pkill postgres 2>/dev/null || true
    fi
    success "PostgreSQL 卸载完成"
}

uninstall_docker() {
    info "开始卸载 Docker..."
    dnf remove docker -y
    success "Docker 卸载完成"
}

uninstall_minio() {
    info "开始卸载 MinIO..."
    systemctl stop minio || true
    systemctl disable minio || true
    rm -rf /usr/local/bin/minio /etc/default/minio /etc/systemd/system/minio.service /root/data/minio || true
    success "MinIO 卸载完成"
}

# Harbor 数据目录安全校验：拒绝 /、/data 等宽路径，避免 rm -rf 误伤 cubesandbox
harbor_assert_safe_data_dir() {
    local d="${HARBOR_DATA_DIR:-}"
    local op="${1:-use}"
    if [ -z "$d" ]; then
        error "HARBOR_DATA_DIR 未设置；请在 .env 设为独立目录（推荐 /data/harbor）"
    fi
    # 去掉末尾 /
    d="${d%/}"
    case "$d" in
        /|/data|/var|/usr|/home|/root|/opt|/etc|/tmp|/boot|/srv)
            error "HARBOR_DATA_DIR=$HARBOR_DATA_DIR 过于宽泛，拒绝${op}。请改为独立目录如 /data/harbor"
            ;;
    esac
    if [ "$op" = "delete" ]; then
        if command -v mountpoint >/dev/null 2>&1 && mountpoint -q "$d" 2>/dev/null; then
            error "HARBOR_DATA_DIR=$d 是挂载点，拒绝 rm -rf"
        fi
        # 无 Harbor 特征时不删，防止误指到其它业务目录
        if [ -d "$d" ] && \
           [ ! -d "$d/registry" ] && [ ! -d "$d/database" ] && \
           [ ! -d "$d/redis" ] && [ ! -f "$d/secret/keys" ]; then
            warn "HARBOR_DATA_DIR=$d 不像 Harbor 数据目录（无 registry/database 等），跳过删除"
            return 1
        fi
    fi
    return 0
}

harbor_port_in_use() {
    local port="$1"
    ss -lnt 2>/dev/null | grep -qE ":${port}[[:space:]]" && return 0
    return 1
}

harbor_precheck_host_ports() {
    local http_port="${HARBOR_HTTP_PORT:-2900}"
    local https_port="${HARBOR_HTTPS_PORT:-30443}"
    info "Harbor 端口预检: HTTP ${http_port} / HTTPS ${https_port}"
    if harbor_port_in_use 80; then
        warn "宿主 :80 已被占用（常见为 cube-proxy）。将使用 HARBOR_HTTP_PORT=${http_port}，不再映射 80"
    fi
    if harbor_port_in_use "$http_port"; then
        error "HARBOR_HTTP_PORT=${http_port} 已被占用，请修改 .env 后重试"
    fi
    if harbor_port_in_use "$https_port"; then
        error "HARBOR_HTTPS_PORT=${https_port} 已被占用，请修改 .env 后重试"
    fi
}

# prepare/install 生成的 compose 常仍写死 80:8080；按 .env 改宿主映射
harbor_patch_compose_ports() {
    local compose="${1:-$WORK_DIR/harbor/docker-compose.yml}"
    local http_port="${HARBOR_HTTP_PORT:-2900}"
    local https_port="${HARBOR_HTTPS_PORT:-30443}"
    [ -f "$compose" ] || return 0
    # HTTP: 任意宿主口:8080 → HARBOR_HTTP_PORT:8080（含默认 80）
    sed -i -E "s/([[:space:]-]+)\"?[0-9]+:8080\"?/\1${http_port}:8080/g" "$compose"
    # HTTPS: 任意宿主口:8443 → HARBOR_HTTPS_PORT:8443
    sed -i -E "s/([[:space:]-]+)\"?[0-9]+:8443\"?/\1${https_port}:8443/g" "$compose"
    info "已将 compose 端口映射调整为 ${http_port}:8080 / ${https_port}:8443（$compose）"
}

uninstall_harbor() {
    info "开始卸载 Harbor..."

    # Harbor 是容器集群，先停止并删除容器
    cd "$WORK_DIR/harbor" 2>/dev/null || {
        warn "Harbor 目录不存在，跳过卸载"
        return
    }

    info "停止 Harbor 容器..."
    $DOCKER_COMPOSE_CMD down -v 2>/dev/null || true

    # 删除 Harbor 相关镜像
    info "删除 Harbor 相关镜像..."
    local harbor_images
    harbor_images=$(docker images --format "{{.Repository}}:{{.Tag}}" | grep -E 'harbor|goharbor')
    if [ -n "$harbor_images" ]; then
        while IFS= read -r image; do
            info "删除镜像: $image"
            docker rmi -f "$image" 2>/dev/null || true
        done <<< "$harbor_images"
        success "Harbor 镜像清理完成"
    else
        info "未找到 Harbor 相关镜像"
    fi

    # 删除 Harbor 安装目录
    info "删除 Harbor 安装目录: $WORK_DIR/harbor"
    rm -rf "$WORK_DIR/harbor" 2>/dev/null || true

    # 清理 Harbor 相关的容器运行时证书配置
    info "清理 Docker/Containerd 证书配置: /etc/docker/certs.d/$HOST_IP:$HARBOR_HTTPS_PORT 及 /etc/containerd/certs.d/$HOST_IP:$HARBOR_HTTPS_PORT"
    rm -rf /etc/docker/certs.d/${HOST_IP}:$HARBOR_HTTPS_PORT 2>/dev/null || true
    rm -rf /etc/containerd/certs.d/${HOST_IP}:*$HARBOR_HTTPS_PORT 2>/dev/null || true
    info "删除 Harbor 证书目录: $HARBOR_CERTS_DIR"
    rm -rf $HARBOR_CERTS_DIR 2>/dev/null || true
    # 删除 Harbor 数据目录（带安全校验，拒绝 /data 等宽路径）
    if harbor_assert_safe_data_dir delete; then
        info "删除 Harbor 数据目录: $HARBOR_DATA_DIR"
        rm -rf "$HARBOR_DATA_DIR" 2>/dev/null || true
    fi

    success "Harbor 卸载完成"
}

uninstall_nomad() {
    info "开始卸载 Nomad/Consul..."
    local uninstall_nomad_sh="/opt/e2b-infra/uninstall-nomad.sh"
    local uninstall_consul_sh="/opt/e2b-infra/uninstall-consul.sh"

    if [ -f "$uninstall_nomad_sh" ]; then
        bash "$uninstall_nomad_sh" --force || warn "卸载 Nomad 失败"
    else
        warn "Nomad 卸载脚本不存在：$uninstall_nomad_sh"
    fi

    if [ -f "$uninstall_consul_sh" ]; then
        bash "$uninstall_consul_sh" --force || warn "卸载 Consul 失败"
    else
        warn "Consul 卸载脚本不存在：$uninstall_consul_sh"
    fi
    pkill nomad
    pkill consul
}

uninstall_e2b() {
    info "remove nbd"
    modprobe -r nbd
}

# 清理 Firecracker 运行时目录（由 init-client.sh 创建）
uninstall_fc_directories() {
    info "开始清理 Firecracker 运行时目录..."
    local fc_dirs=(
        "/fc-envd"
        "/fc-kernels"
        "/fc-versions"
        "/fc-vm"
    )
    local d
    for d in "${fc_dirs[@]}"; do
        if [ -d "$d" ]; then
            info "删除目录: $d"
            rm -rf "$d" || warn "删除 $d 失败（可能权限不足）"
        else
            info "目录不存在，跳过: $d"
        fi
    done
    success "Firecracker 运行时目录清理完成"
}

# ===================== 主函数 =====================
install() {
    info "===== 开始批量安装组件（本机IP：$HOST_IP）====="
    install_base_packages
    command -v setenforce >/dev/null 2>&1 && setenforce 0
    install_e2b
    install_orchestrator_systemd
    if [ "$DEPLOY_MODE" = "nomad" ]; then
        install_docker
        install_consul
        install_nomad
    fi
    pull_docker_images
    # PostgreSQL：nomad 模式通过 Docker 容器启动；k8s 模式由 helm postgres.yaml 部署为 Pod
    # ENABLE_POSTGRES=false 时跳过（使用外部 PostgreSQL 实例）
    if [ "$DEPLOY_MODE" = "nomad" ] && [ "$ENABLE_POSTGRES" = "true" ]; then
        install_postgres
    fi
    # install_minio
    install_harbor
    install_harbor_certs
    
    success "===== 所有组件安装完成 ====="
}

# 在k8s其他节点部署template-manager
install_client() {
    info "===== 开始批量安装客户端组件（本机IP：$HOST_IP）====="
    install_base_packages
    command -v setenforce >/dev/null 2>&1 && setenforce 0
    # 配置harbor证书
    configure_harbor_cert_trust
    cp -fv "$WORK_DIR/init-client.sh" "$E2B_DIR/init-client.sh"
    bash $E2B_DIR/init-client.sh || error "初始化客户端组件失败"
    # orchestrator systemd 化：worker 节点安装后立即启用（新部署无 DaemonSet，无 5008 端口冲突）
    install_orchestrator_systemd
    start_orchestrator_systemd
    success "===== 所有客户端组件安装完成 ====="
}

start_client() {
    info "===== 开始启动客户端组件（本机IP：$HOST_IP）====="
    bash "$E2B_DIR/init-client.sh" api "$HOST_IP" || error "启动客户端组件失败"
    systemctl restart kubelet || true
    success "===== 所有客户端组件启动完成 ====="
}


# 下载离线依赖。可选组件：all（默认）| harbor | docker | compose | nomad | consul | firecracker | openeuler
# 与 --deploy 对称：./build.sh --download harbor 只拉 Harbor 离线包到 dep/
download_packages() {
    local filter="${1:-all}"
    local pkg_dir="$DEP_DIR"
    # 架构相关变量映射
    local docker_arch nomad_arch consul_arch fc_arch oe_arch harbor_pkg
    case "$ARCH" in
        x86_64)
            docker_arch="x86_64"
            nomad_arch="amd64"
            consul_arch="amd64"
            fc_arch="x86_64"
            oe_arch="x86_64"
            harbor_pkg="harbor-offline-installer-v2.13.0.tgz"
            ;;
        arm64)
            docker_arch="aarch64"
            nomad_arch="arm64"
            consul_arch="arm64"
            fc_arch="aarch64"
            oe_arch="aarch64"
            harbor_pkg="harbor-offline-installer-aarch64-v2.13.0.tgz"
            ;;
        *)
            error "不支持的架构 $ARCH，仅支持 x86_64/arm64"
            ;;
    esac

    case "$filter" in
        all|harbor|docker|compose|nomad|consul|firecracker|openeuler) ;;
        *)
            error "未知 --download 组件: $filter（支持: all harbor docker compose nomad consul firecracker openeuler）"
            ;;
    esac

    echo "开始下载 $ARCH 架构软件包（组件: $filter）..."

    # 国内网络不可达源使用镜像: docker 用华为云镜像, github 用 ghfast.top 代理
    local gh_proxy="https://ghfast.top"
    local docker_mirror harbor_url
    case "$ARCH" in
        x86_64)
            docker_mirror="https://mirrors.huaweicloud.com/docker-ce/linux/static/stable/x86_64"
            harbor_url="${gh_proxy}/https://github.com/goharbor/harbor/releases/download/v2.13.0"
            ;;
        arm64)
            docker_mirror="https://mirrors.huaweicloud.com/docker-ce/linux/static/stable/aarch64"
            # aarch64 官方包不完整，用第三方构建仓（与 e2b_user_guide §4.4.2 一致）
            harbor_url="${gh_proxy}/https://github.com/wise2c-devops/build-harbor-aarch64/releases/download/v2.13.0"
            ;;
    esac

    # 定义下载列表: URL|目标文件名|组件名
    local downloads=(
        "${docker_mirror}/docker-25.0.5.tgz|docker-25.0.5.tgz|docker"
        "${gh_proxy}/https://github.com/docker/compose/releases/download/v2.40.2/docker-compose-linux-${docker_arch}|docker-compose-linux-${docker_arch}|compose"
        "https://releases.hashicorp.com/nomad/1.10.4/nomad_1.10.4_linux_${nomad_arch}.zip|nomad_1.10.4_linux_${nomad_arch}.zip|nomad"
        "https://releases.hashicorp.com/consul/1.21.4/consul_1.21.4_linux_${consul_arch}.zip|consul_1.21.4_linux_${consul_arch}.zip|consul"
        "${gh_proxy}/https://github.com/firecracker-microvm/firecracker/releases/download/v1.13.1/firecracker-v1.13.1-${fc_arch}.tgz|firecracker-v1.13.1-${fc_arch}.tgz|firecracker"
        "https://dl-cdn.openeuler.openatom.cn/openEuler-24.03-LTS-SP3/docker_img/${oe_arch}/openEuler-docker.${oe_arch}.tar.xz|openEuler-docker.${oe_arch}.tar.xz|openeuler"
        "${harbor_url}/${harbor_pkg}|${harbor_pkg}|harbor"
    )

    local entry url filename comp matched=0
    for entry in "${downloads[@]}"; do
        url="${entry%%|*}"
        local rest="${entry#*|}"
        filename="${rest%%|*}"
        comp="${rest##*|}"
        if [ "$filter" != "all" ] && [ "$comp" != "$filter" ]; then
            continue
        fi
        matched=1
        # 幂等：已存在且非空则跳过
        if [ -s "$pkg_dir/$filename" ]; then
            echo "已存在，跳过 $comp: $pkg_dir/$filename"
            continue
        fi
        echo "正在下载 $comp: $url"
        echo "目标文件: $pkg_dir/$filename"
        # --timeout/--tries 防止不可达源无限挂起; 失败时删除残缺文件，避免下次误判为完整
        wget -q --show-progress --no-check-certificate --timeout=60 --tries=3 "$url" -O "$pkg_dir/$filename" \
            || { rm -f "$pkg_dir/$filename"; error "$comp 下载失败（可手工下载到 $pkg_dir/$filename 后重试）"; }
    done

    if [ "$matched" -eq 0 ]; then
        error "未匹配到可下载组件: $filter"
    fi

    echo "软件包下载完成（组件: $filter），保存路径：$pkg_dir"
    if [ "$filter" = "harbor" ] || [ "$filter" = "all" ]; then
        echo "Harbor 离线包文件名: $harbor_pkg"
    fi
    return 0
}

uninstall_docker_resources() {
    info "清理脚本创建的 Docker 容器和镜像..."
    
    # 定义脚本创建的容器名称列表
    local script_containers=(
        "temp-images"
    )
    
    # 停止并删除脚本创建的容器
    for container in "${script_containers[@]}"; do
        if $DOCKER_CMD ps -a --format "{{.Names}}" | grep -q "^${container}$"; then
            info "停止并删除容器: $container"
            $DOCKER_CMD stop "$container" 2>/dev/null || true
            $DOCKER_CMD rm -f "$container" 2>/dev/null || true
            success "容器 $container 已清理"
        else
            info "容器 $container 不存在，跳过"
        fi
    done
    
    # 定义脚本拉取的镜像列表（根据 pull_docker_images 函数中的定义）
    local script_images=(
        "redis:7.4.4-alpine"
        "debian:bookworm-slim"
        "api:latest"
        "client-proxy:latest"
    )
    # K8S 模式额外清理
    if [ "$DEPLOY_MODE" = "k8s" ]; then
        script_images+=("busybox:latest" "ubuntu:24.04")
        script_images+=("e2b-webhook:latest")
    fi
    
    # 删除脚本拉取的镜像
    for image in "${script_images[@]}"; do
        if $DOCKER_CMD images --format "{{.Repository}}:{{.Tag}}" | grep -q "^${image}$"; then
            info "删除镜像: $image"
            $DOCKER_CMD rmi -f "$image" 2>/dev/null || true
            success "镜像 $image 已清理"
        else
            info "镜像 $image 不存在，跳过"
        fi
    done
    
    # 清理推送到 Harbor 的 orchestration 镜像（如 193.12.7.2:30443/e2b-orchestration/o*）
    local registry_prefix="${SERVER_IP}:${HARBOR_HTTPS_PORT}/${REGISTRY_PROJECT}"
    info "清理 Harbor 镜像: ${registry_prefix}/..."
    local harbor_images
    harbor_images=$($DOCKER_CMD images --format "{{.Repository}}:{{.Tag}}" | grep "^${registry_prefix}/" || true)
    if [ -n "$harbor_images" ]; then
        while IFS= read -r image; do
            [ -n "$image" ] || continue
            info "删除 Harbor 镜像: $image"
            $DOCKER_CMD rmi -f "$image" 2>/dev/null || true
        done <<< "$harbor_images"
        success "Harbor 镜像已清理"
    else
        info "未找到 Harbor 镜像，跳过"
    fi
    # 清理 crictl/containerd(k8s.io ns) 缓存的 Harbor 镜像（K8S 模式）
    if [ "$DEPLOY_MODE" = "k8s" ] && command -v ctr >/dev/null 2>&1; then
        info "清理 containerd (k8s.io) 中的 Harbor 镜像: ${registry_prefix}/..."
        local ctr_harbor_images ctr_harbor_count=0
        ctr_harbor_images=$(ctr -n k8s.io images ls -q | grep "^${registry_prefix}/" || true)
        if [ -n "$ctr_harbor_images" ]; then
            while IFS= read -r image; do
                [ -n "$image" ] || continue
                info "删除 containerd 镜像: $image"
                ctr -n k8s.io images rm "$image" >/dev/null 2>&1 || true
                ctr_harbor_count=$((ctr_harbor_count + 1))
            done <<< "$ctr_harbor_images"
            success "containerd Harbor 镜像已清理 (${ctr_harbor_count} 个)"
        else
            info "containerd 中未找到 Harbor 镜像，跳过"
        fi
        # 清理 K8S 导入的 busybox（容器运行时缓存）
        if ctr -n k8s.io images ls -q | grep -q "^docker.io/library/busybox:latest$"; then
            info "删除 containerd 镜像: docker.io/library/busybox:latest"
            ctr -n k8s.io images rm docker.io/library/busybox:latest >/dev/null 2>&1 || true
        fi
    fi


    # 清理悬空镜像
    info "清理悬空镜像..."
    $DOCKER_CMD image prune -f 2>/dev/null || true
    # 打印当前镜像列表
    info "当前镜像列表:"
    $DOCKER_CMD images
}

# 卸载 cri-multiplex（K8S 专属组件），调用 k8s-deploy.sh 完成
uninstall_cri_multiplex() {
    if [ ! -f "$WORK_DIR/k8s-deploy.sh" ]; then
        warn "未找到 k8s-deploy.sh，跳过 cri-multiplex 卸载"
        return
    fi
    info "卸载 cri-multiplex ..."
    bash "$WORK_DIR/k8s-deploy.sh" cri-multiplex-uninstall || error "cri-multiplex 卸载失败"
    success "cri-multiplex 已卸载"
}

uninstall() {
    info "===== 开始批量卸载组件 ====="
    stop
    # Nomad 仅在 nomad 模式下部署，K8S 模式跳过
    if [ "$DEPLOY_MODE" = "nomad" ]; then
        uninstall_nomad
    fi
    # cri-multiplex 仅在 K8S 模式下部署，nomad 模式跳过
    if [ "$DEPLOY_MODE" = "k8s" ]; then
        uninstall_cri_multiplex
    fi
    uninstall_orchestrator_systemd
    uninstall_e2b
    uninstall_fc_directories
    uninstall_harbor
    # uninstall_minio
    uninstall_postgres
    #uninstall_docker
    uninstall_docker_resources
    success "===== 所有组件卸载完成 ====="
}


# ===================== 追加 Nomad 客户端配置到 default.hcl =====================
append_nomad_client_config() {
    local nomad_config_file="/etc/nomad.d/default.hcl"
    local node_pool_name="api"  # 可根据实际需求修改节点池名称
    
    # 1. 定义要追加的配置内容（替换变量）
    local client_config
    client_config=$(cat <<EOF
# === 自动追加的客户端配置 ===
client {
enabled = true
node_pool = "$node_pool_name"
max_kill_timeout = "10m"
meta {
    node_pool = "$node_pool_name"
}
}

plugin "raw_exec" {
config {
    enabled = true
}
}
# === 客户端配置结束 ===
EOF
)

    # 2. 检查配置是否已存在（避免重复追加）
    if grep -q "# === 自动追加的客户端配置 ===" "$nomad_config_file" 2>/dev/null; then
        info "Nomad 客户端配置已存在于 $nomad_config_file，跳过追加"
        return 0
    fi

    # 3. 确保配置文件目录存在
    mkdir -p "$(dirname "$nomad_config_file")" || error "创建 Nomad 配置目录失败"

    # 4. 追加配置到文件末尾
    info "追加 Nomad 客户端配置到 $nomad_config_file..."
    echo -e "\n$client_config" >> "$nomad_config_file" || error "追加配置到 $nomad_config_file 失败"
}

# ===================== 通用等待端口启动函数 =====================
# 函数名：wait_for_port
# 功能：等待指定端口启动（监听状态），直到端口可用或超时
# 参数说明：
#   $1 - 目标端口号（必填，如4646）
#   $2 - 端口类型（可选，默认tcp，支持tcp/udp/all）
#   $3 - 检查间隔（可选，默认2秒，单位：秒）
#   $4 - 超时时间（可选，默认300秒，0表示永不超时，单位：秒）
# 返回值：
#   0 - 端口成功启动
#   1 - 超时/参数错误
# 使用示例：
#   wait_for_port 4646 tcp 2 300  # 等待TCP 4646端口，间隔2秒，超时300秒
#   wait_for_port 8080 udp 1 0    # 等待UDP 8080端口，间隔1秒，永不超时
# =================================================================
wait_for_port() {
    # 解析参数（设置默认值）
    local TARGET_PORT=${1:?"参数错误：必须指定目标端口号！"}  # 必填参数，无则报错
    local PORT_TYPE=${2:-tcp}
    local CHECK_INTERVAL=${3:-2}
    local TIMEOUT_SECONDS=${4:-300}

    # 校验参数合法性
    if ! [[ "$TARGET_PORT" =~ ^[0-9]+$ ]]; then
        echo "❌ 错误：端口号必须是数字（当前值：$TARGET_PORT）"
        return 1
    fi
    if ! [[ "$PORT_TYPE" =~ ^(tcp|udp|all)$ ]]; then
        echo "❌ 错误：端口类型只能是 tcp/udp/all（当前值：$PORT_TYPE）"
        return 1
    fi
    if ! [[ "$CHECK_INTERVAL" =~ ^[0-9]+$ ]]; then
        echo "❌ 错误：检查间隔必须是数字（当前值：$CHECK_INTERVAL）"
        return 1
    fi
    if ! [[ "$TIMEOUT_SECONDS" =~ ^[0-9]+$ ]]; then
        echo "❌ 错误：超时时间必须是数字（当前值：$TIMEOUT_SECONDS）"
        return 1
    fi

    # 初始化变量
    local start_time
    start_time=$(date +%s)
    local elapsed_time=0

    # 内部函数：检查端口监听状态
    check_port_listening() {
        local port=$1
        local type=$2
        case $type in
            tcp)  ss -tln | grep -q ":$port\b" ;;
            udp)  ss -uln | grep -q ":$port\b" ;;
            all)  ss -tuln | grep -q ":$port\b" ;;
        esac
        return $?
    }

    # 打印启动信息
    echo "========================================"
    echo "开始等待 $PORT_TYPE 端口 $TARGET_PORT 启动..."
    echo "检查间隔：$CHECK_INTERVAL 秒 | 超时时间：${TIMEOUT_SECONDS:-永不超时} 秒"
    echo "========================================"

    # 循环检查端口
    while true; do
        # 检查端口是否已启动
        if check_port_listening "$TARGET_PORT" "$PORT_TYPE"; then
            echo -e "\n✅ 端口 $TARGET_PORT ($PORT_TYPE) 已成功启动！"
            return 0
        fi

        # 超时判断（0表示永不超时）
        if [ "$TIMEOUT_SECONDS" -ne 0 ]; then
            local current_time
            current_time=$(date +%s)
            elapsed_time=$((current_time - start_time))
            if [ "$elapsed_time" -ge "$TIMEOUT_SECONDS" ]; then
                echo -e "\n❌ 超时错误：等待 $TIMEOUT_SECONDS 秒后，端口 $TARGET_PORT ($PORT_TYPE) 仍未启动！"
                return 1
            fi
            # 打印等待进度
            echo -n "⏳ 已等待 $elapsed_time 秒，端口仍未启动... "
            echo "剩余超时时间：$((TIMEOUT_SECONDS - elapsed_time)) 秒"
        else
            echo "⏳ 端口未启动，继续等待...（永不超时）"
        fi

        # 等待指定间隔后重试
        sleep "$CHECK_INTERVAL"
    done
}

start_postgres() {
    info "开始启动 PostgreSQL..."
    $DOCKER_CMD start postgres || error "启动 PostgreSQL 容器失败"
    sleep 5
    local pg_container="postgres"
    local pg_user="postgres"
    local pg_db="mydatabase"
    $DOCKER_CMD exec -it "$pg_container" psql -U "$pg_user" -d "$pg_db" -c "\q" > /dev/null 2>&1
    if [ $? -eq 0 ]; then
        success "PostgreSQL 启动成功！可正常连接和使用"
    else
        echo "--- 最近20行错误日志 ---"
        $DOCKER_CMD logs --tail 20 "$pg_container"
        error "PostgreSQL 启动失败！无法连接数据库"
    fi
}

start_harbor() {
    cd "$WORK_DIR/harbor" || error "进入 Harbor 目录失败"

    HARBOR_HTTP_PORT="${HARBOR_HTTP_PORT:-2900}"
    HARBOR_HTTPS_PORT="${HARBOR_HTTPS_PORT:-30443}"
    harbor_assert_safe_data_dir deploy

    # 检查 Harbor 是否已经启动，若已启动且健康则跳过重启
    if [ -n "$($DOCKER_COMPOSE_CMD ps -q 2>/dev/null)" ]; then
        local harbor_url
        harbor_url=$(harbor_get_url)
        local health_json
        health_json=$(set +e; curl -sk --connect-timeout 3 --max-time 10 "${harbor_url}/api/v2.0/health" 2>/dev/null)
        if echo "$health_json" | grep -q '"status":"healthy"'; then
            success "Harbor 已启动且状态健康，跳过重启"
            return 0
        else
            warn "Harbor 容器在运行但状态不健康，将重新启动..."
            $DOCKER_COMPOSE_CMD down -v 2>/dev/null || true
        fi
    fi

    # 修改 Harbor 配置文件
    echo ">>> 正在将 Harbor 域名/IP 修改为: $HOST_IP"
    local harbor_config="harbor.yml"
    if [ ! -f "$harbor_config" ]; then
        cp -f harbor.yml.tmpl harbor.yml || error "生成 harbor.yml 失败"
    fi
    sed -i "s/^hostname: .*/hostname: $HOST_IP/" "$harbor_config" || error "修改 hostname 失败"
    mkdir -p "$HARBOR_DATA_DIR" || error "创建 Harbor 数据目录失败"
    sed -i "s|^#*data_volume: .*|data_volume: $HARBOR_DATA_DIR|" "$harbor_config" || error "修改 data_volume 失败"
    # 确保运行时挂载证书与 /etc/harbor/certs 一致（含 CA:TRUE 重签后）
    harbor_sync_runtime_certs
    # 根据当前使用的容器运行时修改 harbor/install.sh 和 prepare
    # 若使用 nerdctl（通常为 k8s 节点），则需跳过 install.sh 自带的 docker 检查
    sed -i "s|^DOCKER_COMPOSE=.*$|DOCKER_COMPOSE='$DOCKER_COMPOSE_CMD'|" install.sh
    sed -i "s|docker load|$DOCKER_CMD load|g" install.sh
    if [ -f "prepare" ]; then
        sed -i "s|docker run|$DOCKER_CMD run|g" prepare
    fi
    if [ "$DOCKER_CMD" = "nerdctl" ]; then
        sed -i "/check_docker/d" install.sh
        sed -i "/check_dockercompose/d" install.sh
    fi

    # HTTP：写入 HARBOR_HTTP_PORT（默认可避开 cube-proxy :80）；取消旧版「整段注释 http」做法
    # 若上次运行把 http 块注释掉了，先恢复 http: 行
    sed -i 's/^#http:/http:/' "$harbor_config"
    info "配置 Harbor HTTP (宿主端口: $HARBOR_HTTP_PORT)"
    # 仅改 http: 段内的 port（到下一空行或顶格键）
    awk -v p="$HARBOR_HTTP_PORT" '
      /^http:/ {inhttp=1; print; next}
      inhttp && /^[[:space:]]*(#)?port:[[:space:]]*[0-9]+/ {
        sub(/^([[:space:]]*#?)port:[[:space:]]*[0-9]+/, "  port: " p); print; next
      }
      inhttp && (/^[^#[:space:]]/ || /^$/) {inhttp=0}
      {print}
    ' "$harbor_config" > "${harbor_config}.tmp" && mv "${harbor_config}.tmp" "$harbor_config"

    # HTTPS：启用并限定只改 https: 段内 port / 证书路径
    info "配置 Harbor HTTPS (端口: $HARBOR_HTTPS_PORT)"
    sed -i 's/^#\(https:\)/\1/' "$harbor_config"
    awk -v p="$HARBOR_HTTPS_PORT" '
      /^https:/ {inhttps=1; print; next}
      inhttps && /^[[:space:]]*(#)?port:[[:space:]]*[0-9]+/ {
        sub(/^([[:space:]]*#?)port:[[:space:]]*[0-9]+/, "  port: " p); print; next
      }
      inhttps && (/^[^#[:space:]]/ || /^$/) {inhttps=0}
      {print}
    ' "$harbor_config" > "${harbor_config}.tmp" && mv "${harbor_config}.tmp" "$harbor_config"
    sed -i "s|^  #*certificate: .*|  certificate: /etc/harbor/certs/harbor.crt|" "$harbor_config"
    sed -i "s|^  #*private_key: .*|  private_key: /etc/harbor/certs/harbor.key|" "$harbor_config"

    # 根据容器运行时配置 HTTPS 证书信任
    configure_harbor_cert_trust

    # 修正 /etc/hosts (追加 harbor 映射)；匹配独立词 harbor，避免注释行误判
    echo ">>> 正在配置 /etc/hosts..."
    if ! grep -qE '(^|[[:space:]])harbor([[:space:]]|$)' /etc/hosts; then
        echo "127.0.0.1 harbor" >> /etc/hosts || error "写入 /etc/hosts 失败"
        echo "[OK] 已追加 127.0.0.1 harbor"
    else
        echo "[SKIP] harbor 已存在于 /etc/hosts"
    fi

    harbor_precheck_host_ports

    # install.sh 在 compose up 时才会绑端口；用包装器在 up 前强制改写 80:8080
    local compose_wrap="$WORK_DIR/harbor/.kasandbox-compose-wrap.sh"
    cat > "$compose_wrap" <<EOF
#!/bin/bash
set -e
REAL_COMPOSE="$DOCKER_COMPOSE_CMD"
COMPOSE_FILE="$WORK_DIR/harbor/docker-compose.yml"
if echo "\$*" | grep -qE '(^|[ ])up([ ]|\$)'; then
  if [ -f "\$COMPOSE_FILE" ]; then
    sed -i -E "s/([[:space:]-]+)\\"?[0-9]+:8080\\"?/\\1${HARBOR_HTTP_PORT}:8080/g" "\$COMPOSE_FILE"
    sed -i -E "s/([[:space:]-]+)\\"?[0-9]+:8443\\"?/\\1${HARBOR_HTTPS_PORT}:8443/g" "\$COMPOSE_FILE"
  fi
fi
exec \$REAL_COMPOSE "\$@"
EOF
    chmod +x "$compose_wrap"
    sed -i "s|^DOCKER_COMPOSE=.*$|DOCKER_COMPOSE='$compose_wrap'|" install.sh

    if ! bash install.sh; then
        warn "Harbor install.sh 失败，尝试修正 compose 端口后重新 up..."
        harbor_patch_compose_ports "$WORK_DIR/harbor/docker-compose.yml"
        $DOCKER_COMPOSE_CMD up -d || error "Harbor 安装/启动失败（已尝试修正端口）"
    else
        # 成功路径再核对映射（防止某些版本 prepare 写死后 wrap 未命中）
        harbor_patch_compose_ports "$WORK_DIR/harbor/docker-compose.yml"
    fi
}

# 根据容器运行时配置 Harbor HTTPS 证书信任
# nerdctl（通常为 k8s 节点）直接配置 containerd；docker 则配置 Docker daemon
configure_harbor_cert_trust() {
    if [ "$DEPLOY_MODE" = "k8s" ]; then
        # 1. 准备 certs.d 目录与 hosts.toml（containerd 现代配置方式）
        mkdir -p "/etc/containerd/certs.d/$HOST_IP:$HARBOR_HTTPS_PORT"
        # 幂等：证书内容一致则跳过拷贝
        local ctr_crt="/etc/containerd/certs.d/$HOST_IP:$HARBOR_HTTPS_PORT/harbor.crt"
        if [ -f "$ctr_crt" ] && cmp -s "$HARBOR_CERTS_DIR/harbor.crt" "$ctr_crt"; then
            info "containerd harbor.crt 已存在且内容一致，跳过"
        else
            cp -f "$HARBOR_CERTS_DIR/harbor.crt" "$ctr_crt" || error "复制 harbor.crt 失败"
        fi
        # 幂等：hosts.toml 内容一致则跳过重写
        local hosts_toml="/etc/containerd/certs.d/$HOST_IP:$HARBOR_HTTPS_PORT/hosts.toml"
        local tmp_hosts_toml
        tmp_hosts_toml="$(mktemp)"
        cat > "$tmp_hosts_toml" << EOF
server = "https://$HOST_IP:$HARBOR_HTTPS_PORT"
[host."https://$HOST_IP:$HARBOR_HTTPS_PORT"]
  capabilities = ["pull", "resolve", "push"]
  ca = "/etc/containerd/certs.d/$HOST_IP:$HARBOR_HTTPS_PORT/harbor.crt"
  skip_verify = false
EOF
        if [ -f "$hosts_toml" ] && cmp -s "$tmp_hosts_toml" "$hosts_toml"; then
            info "hosts.toml 已存在且内容一致，跳过"
            rm -f "$tmp_hosts_toml"
        else
            mv "$tmp_hosts_toml" "$hosts_toml"
        fi

        # 2. 检查 containerd config.toml 是否已配置 config_path 指向 certs.d 目录
        #    只有配置了 config_path，上面的 hosts.toml 才会生效
        info "检查 containerd config_path 配置..."
        local containerd_config="/etc/containerd/config.toml"
        [ ! -f "$containerd_config" ] && containerd config default > "$containerd_config"
        local need_restart=false
        # 仅在确实需要修改 config.toml 时才备份（幂等：避免每次运行都写 /etc）
        local backup_containerd_config=false
        if ! grep -q 'config_path = "/etc/containerd/certs.d"' "$containerd_config" || \
           grep -qE '^\s*\[plugins\."io\.containerd\.grpc\.v1\.cri"\.registry\.mirrors' "$containerd_config"; then
            backup_containerd_config=true
        fi
        [ "$backup_containerd_config" = true ] && cp "$containerd_config" "$containerd_config.bak"
        if grep -q 'config_path = "/etc/containerd/certs.d"' "$containerd_config"; then
            info "containerd config_path 已指向 certs.d，跳过"
        elif grep -q 'config_path =' "$containerd_config"; then
            # config_path 已存在但指向其它目录，替换其值为 certs.d
            info "containerd config_path 指向其它目录，替换为 certs.d ..."
            sed -i 's#config_path = .*#config_path = "/etc/containerd/certs.d"#' "$containerd_config"
            need_restart=true
        else
            # 没有 config_path，确保存在 [plugins."io.containerd.grpc.v1.cri".registry] 段后添加
            info "containerd 未配置 config_path，正在添加..."
            if ! grep -q '\[plugins."io.containerd.grpc.v1.cri".registry\]' "$containerd_config"; then
                cat >> "$containerd_config" << EOF

[plugins."io.containerd.grpc.v1.cri".registry]
  config_path = "/etc/containerd/certs.d"
EOF
            else
                # 段已存在但缺少 config_path，在段内追加
                sed -i '/\[plugins."io.containerd.grpc.v1.cri".registry\]/a\  config_path = "/etc/containerd/certs.d"' "$containerd_config"
            fi
            need_restart=true
        fi

        # 3. containerd 1.7 起 registry.config_path 与 registry.mirrors 互斥（CRI 插件会加载失败，
        #    kubelet 报 unknown service runtime.v1.RuntimeService）。kk 生成的 config.toml 自带
        #    docker.io mirrors，配置 config_path 后必须删除 mirrors 段
        if grep -qE '^\s*\[plugins\."io\.containerd\.grpc\.v1\.cri"\.registry\.mirrors' "$containerd_config"; then
            info "删除与 config_path 互斥的 registry.mirrors 配置 ..."
            # 先删 mirrors."X" 子表及其下一行 endpoint
            sed -i -E '/^\s*\[plugins\."io\.containerd\.grpc\.v1\.cri"\.registry\.mirrors\."[^"]*"\]/,+1d' "$containerd_config"
            # 再删 mirrors 父表头
            sed -i -E '/^\s*\[plugins\."io\.containerd\.grpc\.v1\.cri"\.registry\.mirrors\]\s*$/d' "$containerd_config"
            need_restart=true
        fi

        if [ "$need_restart" = true ]; then
            systemctl daemon-reload
            systemctl restart containerd
            # 等待 containerd 启动成功（socket 就绪），带超时
            info "等待 containerd 启动 ..."
            local _wait=0
            while [ ! -S /run/containerd/containerd.sock ] && [ "$_wait" -lt 30 ]; do
                sleep 1
                _wait=$((_wait+1))
            done
            if systemctl is-active --quiet containerd && [ -S /run/containerd/containerd.sock ]; then
                success "containerd 已启动"
            else
                error "containerd 未启动成功，请检查: journalctl -u containerd -n 50"
            fi
        fi
    fi
    if [ "$DOCKER_CMD" = "docker" ]; then
        # Docker 模式：配置 Docker 信任 Harbor HTTPS 证书
        info "配置 Docker 信任 Harbor HTTPS 证书..."
        mkdir -p "/etc/docker/certs.d/$HOST_IP:$HARBOR_HTTPS_PORT"
        # 幂等：证书内容一致则跳过拷贝与运行时重启
        local docker_crt="/etc/docker/certs.d/$HOST_IP:$HARBOR_HTTPS_PORT/ca.crt"
        if [ -f "$docker_crt" ] && cmp -s "$HARBOR_CERTS_DIR/harbor.crt" "$docker_crt"; then
            info "Docker ca.crt 已存在且内容一致，跳过（不重启运行时）"
        else
            cp -f "$HARBOR_CERTS_DIR/harbor.crt" "$docker_crt" || error "复制 ca.crt 失败"
            systemctl restart "$CONTAINERD_SERVICE"
            info "Docker Harbor HTTPS 证书已配置: $docker_crt"
        fi
    fi
}

harbor_get_url() {
    # Harbor 固定 HTTPS-only
    echo "https://$HOST_IP:$HARBOR_HTTPS_PORT"
}

harbor_wait_healthy() {
    local harbor_url
    harbor_url=$(harbor_get_url)
    # 同机 Harbor 冷启动可超过 60s；超时可用 HARBOR_HEALTH_TIMEOUT 覆盖（默认 600s）
    local timeout_s="${HARBOR_HEALTH_TIMEOUT:-600}"
    local interval=10
    local elapsed=0
    if [ -z "$HOST_IP" ] || [ -z "$HARBOR_HTTPS_PORT" ]; then
        error "Harbor URL 无效（HOST_IP/HARBOR_HTTPS_PORT 为空）: $harbor_url"
    fi
    info "等待 Harbor 就绪: $harbor_url （超时 ${timeout_s}s）..."
    while [ "$elapsed" -lt "$timeout_s" ]; do
        local health_json http_code
        http_code=$(set +e; curl -sk --connect-timeout 3 --max-time 10 \
            -o /tmp/harbor-health.json -w "%{http_code}" \
            "${harbor_url}/api/v2.0/health" 2>/dev/null)
        health_json=$(set +e; cat /tmp/harbor-health.json 2>/dev/null)
        if echo "$health_json" | grep -q '"status":"healthy"'; then
            info "Harbor 已就绪（${elapsed}s）"
            local comp
            for comp in core database jobservice portal redis registry registryctl; do
                if ! echo "$health_json" | grep -q "\"name\":\"$comp\",\"status\":\"healthy\""; then
                    warn "Harbor 组件 $comp 未就绪（不影响整体状态）"
                fi
            done
            return 0
        fi
        warn "Harbor 未就绪（${elapsed}s/${timeout_s}s）http=${http_code:-000} body=$(echo "$health_json" | tr '\n' ' ' | cut -c1-160)"
        if [ -d "$WORK_DIR/harbor" ]; then
            (cd "$WORK_DIR/harbor" && $DOCKER_COMPOSE_CMD ps 2>/dev/null | head -n 20) || true
        fi
        sleep "$interval"
        elapsed=$((elapsed + interval))
    done
    error "Harbor 在 ${timeout_s}s 内未 healthy。url=$harbor_url；请检查 compose/ps、磁盘与 ${HARBOR_DATA_DIR}"
}

harbor_login() {
    local harbor_url
    harbor_url=$(harbor_get_url)
    info "登录 Harbor 仓库：$harbor_url ..."
    if ! $DOCKER_CMD login -u "$HARBOR_USER" -p "$HARBOR_PASSWORD" "$harbor_url"; then
        warn "Harbor 登录失败（可能凭证错误或Harbor未就绪），继续执行部署..."
    fi
}

harbor_create_project() {
    local project_name="${1:-e2b-orchestration}"
    local harbor_url
    harbor_url=$(harbor_get_url)
    info "创建 Harbor 项目: $project_name"
    local resp
    resp=$(curl -sk -o /dev/null -w "%{http_code}" \
        -X POST "${harbor_url}/api/v2.0/projects" \
        -u "${HARBOR_USER}:${HARBOR_PASSWORD}" \
        -H "Content-Type: application/json" \
        -d "{\"project_name\": \"${project_name}\", \"public\": true}")
    if [ "$resp" -eq 201 ] || [ "$resp" -eq 409 ]; then
        info "Harbor 项目 $project_name 已就绪 (HTTP $resp)"
    else
        warn "Harbor 项目 $project_name 创建返回 HTTP $resp"
    fi
}

deploy_harbor() {
    start_harbor
    harbor_wait_healthy
    harbor_login
    harbor_create_project
}

# ===================== 部署后组件健康自检 =====================
# start() 收尾时调用：按部署模式逐项检查组件状态并输出摘要。
# 全部通过返回 0；任一项异常返回 1（由调用方决定整体退出码）。
check_deployment_health() {
    info "===== 部署组件健康自检 ====="
    local pass=0 fail=0

    # 单项检查：check_item <名称> <命令...>
    check_item() {
        local name="$1"; shift
        if "$@" >/dev/null 2>&1; then
            success "  [正常] $name"
            pass=$((pass+1))
        else
            warn "  [异常] $name"
            fail=$((fail+1))
        fi
    }

    _svc_active() { systemctl is-active --quiet "$1"; }
    _port_listening() { ss -tln 2>/dev/null | grep -q ":$1 "; }
    _container_running() { $DOCKER_CMD ps --format '{{.Names}}' 2>/dev/null | grep -qx "$1"; }
    # Harbor：harbor-core 容器在运行且无 unhealthy 容器
    _harbor_healthy() {
        _container_running harbor-core || return 1
        ! $DOCKER_CMD ps --filter health=unhealthy --format '{{.Names}}' 2>/dev/null | grep -q .
    }
    # 命名空间内非 Completed 的 pod 全部 Running 且 N/N Ready（无 pod 视为异常）
    _ns_pods_ready() {
        local out
        out=$(kubectl get pods -n "$1" --no-headers 2>/dev/null) || return 1
        [ -n "$out" ] || return 1
        echo "$out" | awk '$3=="Completed"{next} {split($2,a,"/"); if ($3!="Running" || a[1]!=a[2]) bad=1} END{exit bad}'
    }
    # API /health：先试 ClusterIP（k8s 模式），再退回本机地址（hostNetwork / nomad 形态）
    _api_healthy() {
        local ip
        ip=$(kubectl get svc api -n e2b -o jsonpath='{.spec.clusterIP}' 2>/dev/null)
        if [ -n "$ip" ] && [ "$ip" != "None" ] && curl -sf -m 5 "http://$ip:3000/health" >/dev/null 2>&1; then
            return 0
        fi
        curl -sf -m 5 "http://127.0.0.1:3000/health" >/dev/null 2>&1
    }

    check_item "容器运行时 ($DOCKER_CMD)" $DOCKER_CMD info
    check_item "Harbor 仓库" _harbor_healthy

    if [ "$DEPLOY_MODE" = "k8s" ]; then
        check_item "containerd 服务" _svc_active containerd
        check_item "kubelet 服务" _svc_active kubelet
        check_item "K8S 节点 Ready" kubectl wait --for=condition=Ready nodes --all --timeout=10s
        [ "$ENABLE_API" = "true" ] && check_item "API /health" _api_healthy
        check_item "e2b 命名空间 Pod" _ns_pods_ready e2b
        # flux-sandbox 已部署时一并检查
        if kubectl get pods -n flux-system --no-headers 2>/dev/null | grep -q .; then
            check_item "flux-system 组件 Pod" _ns_pods_ready flux-system
        fi
    else
        check_item "Consul 服务" _svc_active consul
        check_item "Nomad 服务" _svc_active nomad
        check_item "Nomad API 端口 $NOMAD_PORT" _port_listening "$NOMAD_PORT"
        if [ "$ENABLE_POSTGRES" = "true" ]; then
            check_item "PostgreSQL 容器" _container_running postgres
        fi
        [ "$ENABLE_REDIS" = "true" ] && check_item "Redis 端口 ${REDIS_PORT:-6379}" _port_listening "${REDIS_PORT:-6379}"
        [ "$ENABLE_API" = "true" ] && check_item "API /health" _api_healthy
        [ "$ENABLE_EDGE" = "true" ] && check_item "edge 端口 3002" _port_listening 3002
    fi

    # orchestrator：systemd 模式查 unit 状态，两种模式都校验 gRPC 端口
    if [ "$ORCHESTRATOR_TYPE" = "systemd" ]; then
        check_item "e2b-orchestrator 服务" _svc_active e2b-orchestrator
    fi
    check_item "orchestrator gRPC 端口 5008" _port_listening 5008

    echo
    if [ "$fail" -eq 0 ]; then
        success "===== 健康自检通过：$pass 项全部正常 ====="
        return 0
    fi
    warn "===== 健康自检完成：$pass 项正常，$fail 项异常，请检查上述异常项 ====="
    return 1
}

start() {
    info "开始启动 e2b-infra 服务（本机IP：$HOST_IP）..."

    # 检查关键目录/文件（init-client.sh / deploy_harbor 均依赖 E2B_DIR，须最先检查）
    [ ! -d "$E2B_DIR" ] && error "e2b-infra 目录不存在：$E2B_DIR"

    bash "$E2B_DIR/init-client.sh" || error "初始化客户端失败"

    deploy_harbor

    cd "$E2B_DIR" || error "进入 $E2B_DIR 目录失败"

    if [ "$DEPLOY_MODE" = "k8s" ]; then
        # 重启 K8S 应用大页
        info "重启 K8S 应用大页..."
        systemctl restart kubelet || error "重启 K8S 应用大页失败"

        # 检查 kubectl 是否安装
        if ! command -v kubectl &> /dev/null; then
            error "kubectl 未安装，请先安装 Kubernetes 命令行工具"
        fi

        # 检查 K8S 集群状态
        info "检查 K8S 集群状态..."
        if ! kubectl cluster-info > /dev/null 2>&1; then
            error "K8S 集群未就绪，请确保集群已正确配置"
        fi

        # 使用传入的节点名，如果未传入则使用默认的第一个节点
        local node_name
        if [ -n "$K8S_NODE_NAME" ]; then
            node_name="$K8S_NODE_NAME"
            info "使用指定的节点名：$node_name"
        else
            node_name=$(kubectl get nodes -o jsonpath='{.items[0].metadata.name}')
            info "未指定节点名，使用默认节点：$node_name"
        fi

        # 检查节点是否存在
        if ! kubectl get node "$node_name" > /dev/null 2>&1; then
            error "节点 $node_name 不存在，请检查节点名是否正确"
        fi

        # orchestrator 节点通过 ORCHESTRATOR_STATIC_NODES 发现；仅为应用 Pod 设置调度标签。
        kubectl label node "$node_name" node-role.kubernetes.io/$API_NODE_POOL= --overwrite || error "设置 API 节点池标签失败"
        # ENABLE_POSTGRES=false 时无需 postgres 节点池标签（helm postgres.yaml 不渲染）
        if [ "$ENABLE_POSTGRES" = "true" ]; then
            kubectl label node "$node_name" node-role.kubernetes.io/postgres= --overwrite || error "设置 postgres 节点标签失败"
        fi
        # orchestrator 须在 API（deploy.sh helm）之前启动：API 启动即按静态清单探测 orchestrator 健康，后启动会导致 API /health 失败
        install_orchestrator_systemd
        start_orchestrator_systemd
        bash deploy.sh --type k8s || error "K8S 模式部署失败"

    else
        # ENABLE_POSTGRES=false 时使用外部 PostgreSQL 实例，跳过内置容器启动
        if [ "$ENABLE_POSTGRES" = "true" ]; then
            start_postgres
        fi
        # 检查 nomad 和 consul 是否已安装（systemd unit 文件存在）
        if [[ -f /etc/systemd/system/nomad.service && -f /etc/systemd/system/consul.service ]]; then
            info "Nomad 和 Consul 已安装，通过 systemctl 启动..."
            systemctl daemon-reload
            systemctl restart consul || error "启动 Consul 服务失败"
            # nomad 不在此重启：下方 append_nomad_client_config 后统一重启
        else
            info "Nomad/Consul 尚未安装 systemd 服务，通过 start-server.sh 启动..."
            bash "$E2B_DIR/start-server.sh" "$HOST_IP" || error "启动 Nomad 服务端失败"
        fi

        append_nomad_client_config

        # 重启 nomad 服务
        systemctl restart nomad || error "重启 Nomad 服务失败"

        wait_for_port "$NOMAD_PORT" tcp 1 0
        # orchestrator 须在 API（deploy.sh nomad job）之前启动，原因同 k8s 分支
        install_orchestrator_systemd
        start_orchestrator_systemd
        info "执行部署脚本..."
        bash "$E2B_DIR/deploy.sh" || error "执行部署脚本失败"
        # edge 关闭时 3002 无监听，不能劫持 80；-C 先查保证重复执行不累积规则
        if [ "$ENABLE_EDGE" = "true" ]; then
            iptables -t nat -C PREROUTING -p tcp --dport 80 -j REDIRECT --to-port 3002 2>/dev/null \
                || iptables -t nat -A PREROUTING -p tcp --dport 80 -j REDIRECT --to-port 3002 \
                || error "配置 80→3002 PREROUTING 重定向失败"
            iptables -t nat -C OUTPUT -p tcp -d 127.0.0.1 --dport 80 -j REDIRECT --to-port 3002 2>/dev/null \
                || iptables -t nat -A OUTPUT -p tcp -d 127.0.0.1 --dport 80 -j REDIRECT --to-port 3002 \
                || error "配置 80→3002 OUTPUT 重定向失败"
        fi
    fi

    # 部署后自检：任一项异常则以非零退出，便于自动化识别
    if check_deployment_health; then
        success "e2b-infra 服务启动完成（$DEPLOY_MODE 模式），所有组件健康检查通过"
    else
        error "e2b-infra 服务启动完成（$DEPLOY_MODE 模式），但部分组件未通过健康自检"
    fi
}

deploy() {
    info "执行部署脚本..."
    bash "$E2B_DIR/deploy.sh" || error "执行部署脚本失败"
}

# Nomad 任务管理
# 支持的任务名: redis, template-manager, edge, api, all
# Redis/edge 可选、systemd 模式 template-manager 由 systemd 承载：对应组件未部署时 all 不包含其任务（保持原顺序: redis, template-manager, edge, api）
NOMAD_JOBS=()
[ "$ENABLE_REDIS" = "true" ] && NOMAD_JOBS+=("redis")
[ "${ORCHESTRATOR_TYPE:-nomad}" != "systemd" ] && NOMAD_JOBS+=("template-manager")
[ "$ENABLE_EDGE" = "true" ] && NOMAD_JOBS+=("edge")
NOMAD_JOBS+=("api")

nomad_get_token() {
    source /opt/e2b-infra/.env 2>/dev/null
    echo "${NOMAD_ACL_TOKEN:-}"
}

nomad_job_list() {
    local token
    token=$(nomad_get_token)
    info "Nomad 任务列表:"
    nomad job status -token "$token" 2>/dev/null || warn "无法获取 Nomad 任务列表"
}

nomad_job_deploy() {
    local job="$1"
    local token
    token=$(nomad_get_token)
    local rendered_dir="$E2B_DIR/rendered"

    if [ ! -d "$rendered_dir" ]; then
        error "渲染目录不存在: $rendered_dir，请先执行 --start 完成初始部署"
    fi

    if [ "$job" = "all" ]; then
        for j in "${NOMAD_JOBS[@]}"; do
            nomad_job_deploy "$j"
        done
        return
    fi

    local hcl_file="$rendered_dir/${job}.hcl"
    if [ ! -f "$hcl_file" ]; then
        error "任务文件不存在: $hcl_file"
    fi

    info "部署 Nomad 任务: $job"
    nomad job run -token "$token" "$hcl_file" || error "部署任务失败: $job"
    success "任务 $job 部署完成"
}

nomad_job_stop() {
    local job="$1"
    local token
    token=$(nomad_get_token)

    if [ "$job" = "all" ]; then
        for j in "${NOMAD_JOBS[@]}"; do
            nomad_job_stop "$j"
        done
        return
    fi

    info "停止 Nomad 任务: $job"
    nomad job stop -token "$token" "$job" || warn "停止任务失败: $job"
    success "任务 $job 已停止"
}

nomad_job_start() {
    local job="$1"
    local token
    token=$(nomad_get_token)
    local rendered_dir="$E2B_DIR/rendered"

    if [ "$job" = "all" ]; then
        for j in "${NOMAD_JOBS[@]}"; do
            nomad_job_start "$j"
        done
        return
    fi

    local hcl_file="$rendered_dir/${job}.hcl"
    if [ ! -f "$hcl_file" ]; then
        error "任务文件不存在: $hcl_file"
    fi

    info "启动 Nomad 任务: $job"
    nomad job run -token "$token" "$hcl_file" || error "启动任务失败: $job"
    success "任务 $job 已启动"
}

nomad_job_delete() {
    local job="$1"
    local token
    token=$(nomad_get_token)

    if [ "$job" = "all" ]; then
        for j in "${NOMAD_JOBS[@]}"; do
            nomad_job_delete "$j"
        done
        return
    fi

    info "删除 Nomad 任务: $job"
    nomad job stop -purge -token "$token" "$job" || warn "删除任务失败: $job"
    success "任务 $job 已删除"
}

# 部署 E2B 插件
# 参数: [target] [template] [selector] [namespace]
deploy_plugin() {
    local target="$1"
    local template="$2"
    local selector="$3"
    local namespace="$4"
    
    info "部署 E2B 插件..."
    local plugin_script="$WORK_DIR/deploy-e2b-plugin.sh"
    if [ ! -f "$plugin_script" ]; then
        error "插件部署脚本不存在：$plugin_script"
    fi

    local E2B_HOST_IP="${SERVER_IP}"
    local E2B_API_PORT="${API_PORT}"
    local E2B_ENVD_PORT="${EDGE_PROXY_PORT}"
    local E2B_API_KEY
    E2B_API_KEY=$(python3 -c "import json; print(json.load(open('/root/.e2b/config.json')).get('teamApiKey',''))" 2>/dev/null || true)
    local E2B_TIMEOUT="${E2B_TIMEOUT:-400}"
    local E2B_TEMPLATE="${template:-base}"
    local E2B_TARGET="${target:-}"
    local E2B_K8S_SELECTOR="${selector:-app=openclaw-deploy-for-local-exec}"
    local E2B_K8S_NAMESPACE="${namespace:-default}"
    echo "部署插件参数：target=$E2B_TARGET, template=$E2B_TEMPLATE, selector=$E2B_K8S_SELECTOR, namespace=$E2B_K8S_NAMESPACE"
    if [ "$DEPLOY_MODE" = "k8s" ]; then
        if [ -z "$E2B_TARGET" ]; then
            E2B_TARGET=$(kubectl get pods -n "$E2B_K8S_NAMESPACE" -l "$E2B_K8S_SELECTOR" -o jsonpath='{.items[0].metadata.name}' 2>/dev/null || true)
        fi
        bash "$plugin_script" k8s \
            "$E2B_TARGET" "$E2B_K8S_NAMESPACE" "$E2B_K8S_SELECTOR" \
            "$E2B_HOST_IP" "$E2B_API_PORT" "$E2B_ENVD_PORT" \
            "$E2B_API_KEY" "$E2B_TIMEOUT" "$E2B_TEMPLATE"
    else
        E2B_TARGET="${E2B_TARGET:-openclaw-deploy-for-local-exec-6d8696984f-8wb5h}"
        bash "$plugin_script" docker \
            "$E2B_TARGET" \
            "$E2B_HOST_IP" "$E2B_API_PORT" "$E2B_ENVD_PORT" \
            "$E2B_API_KEY" "$E2B_TIMEOUT" "$E2B_TEMPLATE"
    fi
}

stop() {
    info "开始停止 e2b-infra 服务..."
    local e2b_dir="/opt/e2b-infra"

    # 检查目录是否存在
    if [ ! -d "$e2b_dir" ]; then
        warn "e2b-infra 目录不存在：$e2b_dir，跳过停止操作"
        return 0
    fi
    if [ "$DEPLOY_MODE" = "nomad" ]; then
        cd "$e2b_dir" || error "进入 $e2b_dir 目录失败"
        systemctl stop nomad
        systemctl stop consul

        local tasks=("redis" "/client-proxy" "/api" "template-manager")
        local task pids remaining_pids
        for task in "${tasks[@]}"; do
            # 查找进程PID：排除当前脚本PID（$$），避免误杀自己
            pids=$(pgrep -f "^$task" | grep -v $$)
            if [ -n "$pids" ]; then
                echo "正在关闭 $task 进程，PID列表：$pids"
                echo "$pids" | xargs -r kill 2>/dev/null
                sleep 1
                remaining_pids=$(pgrep -f "^$task" | grep -v $$)
                if [ -z "$remaining_pids" ]; then
                    success "$task 进程已全部关闭"
                else
                    warn "部分 $task 进程未优雅关闭，强制终止（PID：$remaining_pids）"
                    echo "$remaining_pids" | xargs -r kill -9 2>/dev/null
                fi
            else
                info "未找到运行中的 $task 进程"
            fi
        done

    else
        helm uninstall e2b-api -n e2b 2>/dev/null || true
        # 停止 orchestrator systemd 服务（SIGTERM 后等待沙箱排空，TimeoutStopSec=600）
        systemctl stop e2b-orchestrator 2>/dev/null || true
        # 清理 e2b-webhook 手动创建的 Secret（helm uninstall 不管理这些）
        info "清理 e2b-webhook Secret 资源..."
        kubectl -n e2b delete secret e2b-webhook-tls --ignore-not-found=true 2>/dev/null || true
        kubectl -n e2b delete secret e2b-api-key --ignore-not-found=true 2>/dev/null || true
    fi
    # 关闭harbor容器
    cd "$WORK_DIR/harbor" 2>/dev/null || return 0
    if [ -n "$($DOCKER_COMPOSE_CMD ps -q 2>/dev/null)" ]; then
        info "stopping existing Harbor instance ..."
        $DOCKER_COMPOSE_CMD down -v
    fi

    # 清理创建的template
    rm -rf "$ORCHESTRATOR_DIR/template/*"
    rm -rf /tmp/templates/*
    success "e2b-infra 服务停止完成！"
}

make_images() {
    # 1. 保存原镜像的 Entrypoint 和 Cmd 配置
    # 注意: join 输出的是空格分隔的参数串，可直接用于 --change "ENTRYPOINT ..."
    local image_name="$1"
    # websocat is prepared by the user beforehand, see the E2B user guide
    local websocat_bin="${WEBSOCAT_BIN:-$DEP_DIR/websocat}"
    if [ ! -f "$websocat_bin" ]; then
        error "未找到 websocat 可执行文件：${websocat_bin}。请参考《E2B 使用文档》准备 websocat，或通过环境变量 WEBSOCAT_BIN 指定其路径后重新执行。"
    fi
    local orig_entry orig_cmd
    orig_entry=$($DOCKER_CMD inspect "$image_name" --format='{{join .Config.Entrypoint " "}}')
    orig_cmd=$($DOCKER_CMD inspect "$image_name" --format='{{join .Config.Cmd " "}}')

    echo "原 ENTRYPOINT: $orig_entry"
    echo "原 CMD: $orig_cmd"

    local temp_image="temp-images"
    # 2. 清理并启动临时容器（用 tail 保持运行，覆盖原 entrypoint）
    $DOCKER_CMD rm -f "$temp_image" 2>/dev/null
    $DOCKER_CMD run -d --name "$temp_image" --privileged --network host --entrypoint tail \
        "$image_name" \
        -f /dev/null

    # 3. 进入容器安装组件（自动识别 yum / apt 包管理器）
    $DOCKER_CMD exec "$temp_image" bash -c '
    if command -v yum >/dev/null 2>&1; then
        PKG_MGR="yum"
        PKGS="systemd systemd-sysv openssh-server sudo chrony linuxptp socat curl wget iputils bind-utils iproute nc tcpdump passwd"
        INSTALL_CMD="yum install -y ${PKGS} && yum clean all && rm -rf /var/cache/yum /var/tmp/* /tmp/*"
    elif command -v apt-get >/dev/null 2>&1; then
        PKG_MGR="apt"
        PKGS="systemd systemd-sysv openssh-server sudo chrony linuxptp socat curl wget iputils-ping bind9-utils iproute2 netcat-openbsd tcpdump passwd"
        INSTALL_CMD="apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y ${PKGS} && apt-get clean && rm -rf /var/lib/apt/lists/* /var/tmp/* /tmp/*"
    else
        echo "不支持的包管理器，仅支持 yum / apt" >&2
        exit 1
    fi
    echo "使用包管理器: ${PKG_MGR}"
    eval "${INSTALL_CMD}"
    '

    # Install the websocat provided by the user (checked at the top of this function)
    $DOCKER_CMD cp "$websocat_bin" "$temp_image:/usr/local/bin/websocat" &&
        $DOCKER_CMD exec "$temp_image" bash -c 'chmod a+x /usr/local/bin/websocat && websocat --version' || {
        $DOCKER_CMD rm -f "$temp_image" >/dev/null 2>&1
        error "websocat 无法在镜像内运行：${websocat_bin}。请确认该文件为静态可执行文件，且其架构与镜像一致。"
    }

    # 4. 停止容器并导出导入（关键：恢复原来的 Entrypoint 和 Cmd）
    # 原镜像无 ENTRYPOINT/CMD 时（join 输出为空或 <no value>）跳过对应 --change，
    # 避免 docker import 把 "null"/"<no value>" 写成字面量入口
    local harbor_url
    harbor_url=$(harbor_get_url)
    local registry_addr="${harbor_url#*://}"
    local change_args=()
    if [ -n "$orig_entry" ] && [ "$orig_entry" != "<no value>" ]; then
        change_args+=(--change "ENTRYPOINT $orig_entry")
    fi
    if [ -n "$orig_cmd" ] && [ "$orig_cmd" != "<no value>" ]; then
        change_args+=(--change "CMD $orig_cmd")
    fi
    $DOCKER_CMD stop "$temp_image"
    $DOCKER_CMD export "$temp_image" | $DOCKER_CMD import \
        "${change_args[@]}" \
        - "${registry_addr}/e2b-orchestration/${image_name}"

    # 5. 推送新镜像
    $DOCKER_CMD push "${registry_addr}/e2b-orchestration/${image_name}"

    # 6. 验证配置是否与原镜像一致
    $DOCKER_CMD inspect "${registry_addr}/e2b-orchestration/${image_name}" \
        --format='Entrypoint: {{.Config.Entrypoint}} Cmd: {{.Config.Cmd}}'

    # 7. 清理临时容器
    $DOCKER_CMD rm -f "$temp_image"
}

# =============================================================================
# 单独部署组件函数
# =============================================================================
deploy_component() {
    local comp="$1"
    case "$comp" in
        nomad)
            info "单独部署 Nomad..."
            systemctl stop nomad 2>/dev/null || true
            pkill nomad 2>/dev/null || true
            cd "$E2B_DIR" || error "进入 $E2B_DIR 目录失败"
            bash install-nomad.sh --version "${NOMAD_VERSION}"
            bash run-nomad.sh --server --num-servers "${NUM_SERVERS}" --consul-token "${CONSUL_ACL_TOKEN}" --instance-ip-address "${HOST_IP}"
            append_nomad_client_config
            systemctl restart nomad 2>/dev/null || true
            wait_for_port "$NOMAD_PORT"
            success "Nomad 部署完成，监听端口 $NOMAD_PORT"
            ;;
        consul)
            info "单独部署 Consul..."
            systemctl stop consul 2>/dev/null || true
            pkill consul 2>/dev/null || true
            cd "$E2B_DIR" || error "进入 $E2B_DIR 目录失败"
            bash install-consul.sh --version "${CONSUL_VERSION}"
            bash run-consul.sh --server --server-ips "${SERVER_IPS}" --instance-ip-address "${HOST_IP}"
            systemctl restart consul 2>/dev/null || true
            success "Consul 部署完成，监听端口 $CONSUL_HTTP_PORT"
            ;;
        postgres)
            info "单独部署 PostgreSQL..."
            if [ "$DEPLOY_MODE" = "k8s" ]; then
                # k8s 模式：重启 postgres Deployment（helm release 管理的资源）
                kubectl rollout restart deployment postgres -n e2b || error "重启 PostgreSQL Deployment 失败"
                success "PostgreSQL Deployment 重启完成"
            else
                install_postgres
                success "PostgreSQL 部署完成，监听端口 $PG_PORT"
            fi
            ;;
        docker)
            info "单独部署 Docker & Docker Compose..."
            install_docker
            success "Docker & Docker Compose 部署完成"
            ;;
        harbor)
            info "单独部署 Harbor..."
            install_harbor
            install_harbor_certs
            deploy_harbor
            success "Harbor 部署完成"
            ;;
        services|"")
            info "构建镜像并部署服务 (Nomad/K8S 任务 + 生成 E2B Token)..."
            deploy
            success "服务部署完成"
            ;;
        *)
            error "未知组件: $comp。支持: docker, nomad, consul, postgres, harbor, services"
            ;;
    esac
}

undeploy_component() {
    local comp="$1"
    case "$comp" in
        nomad)
            info "单独卸载 Nomad..."
            uninstall_nomad
            success "Nomad 卸载完成"
            ;;
        consul)
            info "单独卸载 Consul..."
            systemctl stop consul 2>/dev/null || true
            pkill consul 2>/dev/null || true
            rm -f /usr/local/bin/consul /etc/systemd/system/consul.service 2>/dev/null || true
            systemctl daemon-reload 2>/dev/null || true
            success "Consul 卸载完成"
            ;;
        harbor)
            info "单独卸载 Harbor..."
            uninstall_harbor
            success "Harbor 卸载完成"
            ;;
        postgres)
            info "单独卸载 PostgreSQL..."
            uninstall_postgres
            success "PostgreSQL 卸载完成"
            ;;
        *)
            error "未知组件: $comp。支持: nomad, consul, harbor, postgres"
            ;;
    esac
}

# =============================================================================
# E2B Infra 管理脚本
# 支持长参数: --install, --uninstall, --start, --stop, --deploy, --make <target>
# =============================================================================
show_help() {
    echo -e "${GREEN}E2B Infra 管理工具 v1.0 (ARM64 Support)${NC}"
    echo -e "${YELLOW}用法:${NC}"
    echo -e "  $0 [选项]"
    echo ""
    echo -e "${YELLOW}核心选项:${NC}"
    echo -e "  ${GREEN}--download${NC} [组件] 下载离线依赖到 dep/（默认 all；可: harbor docker compose nomad consul firecracker openeuler）"
    echo -e "  ${GREEN}--install${NC}       安装 Consul, Nomad, DNS 引导及环境初始化"
    echo -e "  ${GREEN}--install-client${NC}  安装客户端组件"
    echo -e "  ${GREEN}--uninstall${NC}     卸载所有组件"
    echo -e "  ${GREEN}--remove <组件名>${NC}  单独卸载指定组件 (支持: nomad, consul, harbor, postgres)"
    echo -e "  ${GREEN}--start${NC}         启动基础服务 (Consul/Nomad/Dnsmasq)"
    echo -e "  ${GREEN}--stop${NC}          停止服务并清理残留的沙箱实例"
    echo -e "  ${GREEN}--deploy <组件名>${NC}  单独部署指定组件 (支持: docker, nomad, consul, postgres, harbor, services)"
    echo -e "  ${GREEN}--deploy-plugin${NC} [<target>] [<template>] [<selector>] [<namespace>] 部署 E2B 插件到 OpenClaw 容器 (需先 --start)"
    echo -e "    <target>: 容器/Pod 名 (自动获取)"
    echo -e "    <template>: 模板名 (默认: base)"
    echo -e "    <selector>: K8s 选择器 (默认: app=openclaw-deploy-for-local-exec)"
    echo -e "    <namespace>: K8s 命名空间 (默认: default)"
    echo -e "  ${GREEN}--make <target>${NC}  在当前环境下制作镜像"
    echo -e "  ${GREEN}--nomad-job <操作> [任务名]${NC}  管理 Nomad 任务"
    echo -e "    操作: deploy(部署) | stop(停止) | start(启动) | delete(删除) | list(列表)"
    echo -e "    任务名: redis | template-manager | edge | api | all (默认: all)"
    echo -e "  ${GREEN}--create-harbor-project [项目名]${NC}  创建 Harbor 项目 (默认: e2b-orchestration)"
    echo -e "  ${GREEN}--k8s [node-name]${NC}  启用 K8S 模式启动服务"
    echo -e "                      不指定节点名时自动选择第一个节点"
    echo -e "  ${GREEN}--runtime docker|nerdctl${NC}  显式指定容器运行时（默认自动检测）"
    echo ""
    echo -e "${YELLOW}使用示例:${NC}"
    echo -e "  ${GREEN}# 初次完整安装:${NC}"
    echo -e "  $0 --download --install --start"
    echo ""
    echo -e "  ${GREEN}# 快速重启环境:${NC}"
    echo -e "  $0 --stop --start"
    echo ""
    echo -e "  ${GREEN}# 单独下载 / 部署组件:${NC}"
    echo -e "  $0 --download harbor      # 只下载 Harbor 离线包到 dep/"
    echo -e "  $0 --deploy harbor        # 仅部署 Harbor（需 dep/ 已有离线包；建议先 --download harbor）"
    echo -e "  $0 --deploy docker        # 安装 Docker & Docker Compose (需先 --download)"
    echo -e "  $0 --deploy postgres      # 重新部署 PostgreSQL"
    echo -e "  $0 --deploy nomad         # 重新部署 Nomad"
    echo -e "  $0 --deploy consul        # 重新部署 Consul"
    echo -e "  $0 --deploy services      # 构建镜像并部署 E2B 服务 (Nomad/K8S 任务 + 生成 Token)"
    echo ""
    echo -e "  ${GREEN}# K8S 模式部署:${NC}"
    echo -e "  $0 --k8s worker1 --start   # 指定节点名部署"
    echo -e "  $0 --k8s --start          # 自动选择第一个节点"
    echo ""
    echo -e "  ${GREEN}# 指定容器运行时:${NC}"
    echo -e "  $0 --runtime nerdctl --install --start  # 强制使用 nerdctl"
    echo -e "  $0 --runtime docker --install --start   # 强制使用 docker"
    echo ""
    echo -e "  ${GREEN}# 卸载组件:${NC}"
    echo -e "  $0 --uninstall              # 卸载所有组件"
    echo -e "  $0 --remove harbor          # 单独卸载 Harbor"
    echo -e "  $0 --remove nomad           # 单独卸载 Nomad"
    echo -e "  $0 --remove consul          # 单独卸载 Consul"
    echo ""
    echo -e "  ${GREEN}# Harbor 项目管理:${NC}"
    echo -e "  $0 --create-harbor-project ''                  # 创建默认项目 e2b-orchestration"
    echo -e "  $0 --create-harbor-project my-project          # 创建指定项目"
    echo ""
    echo -e "  ${GREEN}# Nomad 任务管理:${NC}"
    echo -e "  $0 --nomad-job list                            # 查看所有任务"
    echo -e "  $0 --nomad-job deploy redis                    # 部署指定任务"
    echo -e "  $0 --nomad-job deploy all                      # 部署所有任务"
    echo -e "  $0 --nomad-job stop api                        # 停止指定任务"
    echo -e "  $0 --nomad-job start api                       # 启动指定任务"
    echo -e "  $0 --nomad-job delete api                      # 删除指定任务"
    echo ""
    echo -e "${YELLOW}说明:${NC}"
    echo "  - 脚本必须以 root 权限运行。"
}
# 1. 使用 getopt 解析长参数
# 注意：deploy-plugin 不带冒号，因为它需要处理多个可选参数
PARSED_ARGUMENTS=$(getopt \
  --options "h" \
  --longoptions "help,download,install,install-client,uninstall,remove:,start,stop,deploy:,deploy-plugin,nomad-job,make:,k8s:,create-harbor-project:,runtime:" \
  --name "$0" \
  -- "$@")

# 检查解析是否成功
if [ $? -ne 0 ]; then
    echo "错误: 参数解析失败。请检查输入是否正确。"
    exit 1
fi

# 重新设置位置参数
eval set -- "$PARSED_ARGUMENTS"

# ===================== 参数解析阶段 =====================
# 初始化动作标志
ACTION_DOWNLOAD=false
DOWNLOAD_COMPONENT="all"
ACTION_INSTALL=false
ACTION_INSTALL_CLIENT=false
ACTION_UNINSTALL=false
REMOVE_COMPONENT=""
ACTION_START=false
ACTION_STOP=false
DEPLOY_COMPONENT=""
DEPLOY_PLUGIN=false
DEPLOY_PLUGIN_ARGS=()
NOMAD_JOB=false
NOMAD_JOB_ARGS=()
MAKE_TARGET=""
K8S_NODE_NAME=""
CREATE_PROJECT=""

# 解析参数
while true; do
    case "$1" in
        -h|--help)
            ACTION_HELP=true
            ;;
        --download)
            ACTION_DOWNLOAD=true
            # 可选组件名：--download harbor（getopt 未声明参数，残留在 -- 之后或紧跟下一词）
            if [ -n "${2:-}" ] && [[ "$2" != --* ]]; then
                case "$2" in
                    all|harbor|docker|compose|nomad|consul|firecracker|openeuler)
                        DOWNLOAD_COMPONENT="$2"
                        shift
                        ;;
                esac
            fi
            ;;
        --install)
            ACTION_INSTALL=true
            ;;
        --install-client)
            ACTION_INSTALL_CLIENT=true
            ;;
        --uninstall)
            ACTION_UNINSTALL=true
            ;;
        --remove)
            REMOVE_COMPONENT="$2"
            shift
            ;;
        --start)
            ACTION_START=true
            ;;
        --stop)
            ACTION_STOP=true
            ;;
        --deploy)
            DEPLOY_COMPONENT="$2"
            shift
            ;;
        --deploy-plugin)
            DEPLOY_PLUGIN=true
            # 收集所有后续参数直到遇到选项或结束
            shift
            if [ $# -gt 0 ] && [[ "$1" == -- ]]; then
                shift
            fi
            while [ $# -gt 0 ] && [[ "$1" != --* ]]; do
                DEPLOY_PLUGIN_ARGS+=("$1")
                shift
            done
            continue  # 跳过默认的 shift
            ;;
        --nomad-job)
            NOMAD_JOB=true
            shift
            if [ $# -gt 0 ] && [[ "$1" == -- ]]; then
                shift
            fi
            while [ $# -gt 0 ] && [[ "$1" != --* ]]; do
                NOMAD_JOB_ARGS+=("$1")
                shift
            done
            continue
            ;;
        --make)
            MAKE_TARGET="$2"
            shift
            ;;
        --k8s)
            export DEPLOY_MODE="k8s"
            # getopt 带 : 会将参数设为空字符串（--k8s ''）或实际值（--k8s worker1）
            if [ -n "$2" ] && [[ "$2" != --* ]]; then
                K8S_NODE_NAME="$2"
                shift
            else
                K8S_NODE_NAME=""
            fi
            echo "K8S 节点名: ${K8S_NODE_NAME:-自动选择}"
            ;;
        --create-harbor-project)
            # 类似 --k8s：getopt 带 : 会将参数设为空字符串或实际值
            if [ -n "$2" ] && [[ "$2" != --* ]]; then
                CREATE_PROJECT="$2"
                shift
            else
                CREATE_PROJECT="e2b-orchestration"
            fi
            ;;
        --runtime)
            CONTAINER_RUNTIME="$2"
            shift
            ;;
        --)
            shift
            break
            ;;
        *)
            break
            ;;
    esac
    shift
done

# --download 的组件名也可能落在 getopt 的剩余参数里：./build.sh --download harbor
if [ "$ACTION_DOWNLOAD" = true ] && [ -n "${1:-}" ]; then
    case "$1" in
        all|harbor|docker|compose|nomad|consul|firecracker|openeuler)
            DOWNLOAD_COMPONENT="$1"
            shift
            ;;
    esac
fi

# ===================== 执行逻辑阶段 =====================
echo "------------------------------$DEPLOY_MODE---------------------------------"

# 显示帮助
if [ "${ACTION_HELP:-false}" = true ]; then
    show_help
    exit 0
fi

# 清理与下载/镜像制作等操作允许读取旧配置；仅部署、启动时校验承载方式。
if [ "$ACTION_INSTALL" = true ] || [ "$ACTION_INSTALL_CLIENT" = true ] || \
   [ "$ACTION_START" = true ] || [ "$DEPLOY_COMPONENT" = "services" ] || \
   { [ "$NOMAD_JOB" = true ] && [[ "${NOMAD_JOB_ARGS[0]:-}" = deploy || "${NOMAD_JOB_ARGS[0]:-}" = start ]]; }; then
    configure_orchestrator_type "$DEPLOY_MODE"
fi

# 安装 worker 不需要 API 节点清单；启动/部署 API 时须在任何运行时操作前检查。
if [ "$ACTION_START" = true ] || [ "$DEPLOY_COMPONENT" = "services" ] || \
   { [ "$NOMAD_JOB" = true ] && \
     [[ "${NOMAD_JOB_ARGS[0]:-}" = deploy || "${NOMAD_JOB_ARGS[0]:-}" = start ]] && \
     [[ "${NOMAD_JOB_ARGS[1]:-all}" = api || "${NOMAD_JOB_ARGS[1]:-all}" = all ]]; }; then
    validate_orchestrator_static_nodes "$DEPLOY_MODE"
fi

# 仅在需要容器运行时的操作前初始化
# install-client、download、help 等不依赖容器运行时，避免在无 docker/nerdctl 环境报错
# 部署 docker 组件本身不需要预装容器运行时（install_docker 会自行安装 docker），故排除
if [ "$ACTION_INSTALL" = true ] || \
   [ "$ACTION_UNINSTALL" = true ] || \
   [ "$ACTION_START" = true ] || \
   [ "$ACTION_STOP" = true ] || \
   [ "$DEPLOY_PLUGIN" = true ] || \
   [ "$NOMAD_JOB" = true ] || \
   [ -n "$MAKE_TARGET" ] || \
   [ -n "$CREATE_PROJECT" ] || \
   [ -n "$REMOVE_COMPONENT" ] || \
   ( [ -n "$DEPLOY_COMPONENT" ] && [ "$DEPLOY_COMPONENT" != "docker" ] ); then
    set_container_runtime "$CONTAINER_RUNTIME"
fi


# 执行下载
if [ "$ACTION_DOWNLOAD" = true ]; then
    echo "[Action] 下载依赖包..."
    download_packages "$DOWNLOAD_COMPONENT"
fi

# 执行安装
if [ "$ACTION_INSTALL" = true ]; then
    echo "[Action] 执行安装逻辑..."
    install
fi

# 执行客户端安装
if [ "$ACTION_INSTALL_CLIENT" = true ]; then
    echo "[Action] 执行安装客户端逻辑..."
    install_client
fi

# 执行卸载
if [ "$ACTION_UNINSTALL" = true ]; then
    echo "[Action] 卸载所有组件..."
    uninstall
fi

# 执行单独卸载组件
if [ -n "$REMOVE_COMPONENT" ]; then
    echo "[Action] 单独卸载组件: $REMOVE_COMPONENT"
    undeploy_component "$REMOVE_COMPONENT"
fi

# 执行停止
if [ "$ACTION_STOP" = true ]; then
    echo "[Action] 停止服务..."
    stop
fi

# 执行启动
if [ "$ACTION_START" = true ]; then
    echo "[Action] 启动服务..."
    unset http_proxy https_proxy
    start
fi

# 执行部署组件
if [ -n "$DEPLOY_COMPONENT" ]; then
    echo "[Action] 单独部署组件: $DEPLOY_COMPONENT"
    unset http_proxy https_proxy
    deploy_component "$DEPLOY_COMPONENT"
fi

# 执行部署插件
if [ "$DEPLOY_PLUGIN" = true ]; then
    echo "[Action] 部署 E2B 插件..."
    deploy_plugin "${DEPLOY_PLUGIN_ARGS[@]}"
fi

# 执行 Nomad 任务管理
if [ "$NOMAD_JOB" = true ]; then
    NOMAD_ACTION="${NOMAD_JOB_ARGS[0]:-}"
    NOMAD_TARGET="${NOMAD_JOB_ARGS[1]:-all}"
    case "$NOMAD_ACTION" in
        deploy)
            echo "[Action] 部署 Nomad 任务: $NOMAD_TARGET"
            nomad_job_deploy "$NOMAD_TARGET"
            ;;
        stop)
            echo "[Action] 停止 Nomad 任务: $NOMAD_TARGET"
            nomad_job_stop "$NOMAD_TARGET"
            ;;
        start)
            echo "[Action] 启动 Nomad 任务: $NOMAD_TARGET"
            nomad_job_start "$NOMAD_TARGET"
            ;;
        delete)
            echo "[Action] 删除 Nomad 任务: $NOMAD_TARGET"
            nomad_job_delete "$NOMAD_TARGET"
            ;;
        list)
            echo "[Action] 查看 Nomad 任务列表"
            nomad_job_list
            ;;
        *)
            echo "错误: 未知 Nomad 任务操作: $NOMAD_ACTION"
            echo "支持的操作: deploy, stop, start, delete, list"
            echo "用法: $0 --nomad-job <操作> [任务名|all]"
            exit 1
            ;;
    esac
fi

# 执行镜像制作
if [ -n "$MAKE_TARGET" ]; then
    echo "[Action] 镜像制作，目标: $MAKE_TARGET"
    make_images "$MAKE_TARGET"
fi

# 执行创建 Harbor 项目
if [ -n "$CREATE_PROJECT" ]; then
    echo "[Action] 创建 Harbor 项目: $CREATE_PROJECT"
    harbor_wait_healthy
    harbor_login
    harbor_create_project "$CREATE_PROJECT"
fi

# 兜底逻辑：无参数时自动显示 Help
if [ "$ACTION_DOWNLOAD" = false ] && \
   [ "$ACTION_INSTALL" = false ] && \
   [ "$ACTION_INSTALL_CLIENT" = false ] && \
   [ "$ACTION_UNINSTALL" = false ] && \
   [ -z "$REMOVE_COMPONENT" ] && \
   [ "$ACTION_START" = false ] && \
   [ "$ACTION_STOP" = false ] && \
   [ -z "$DEPLOY_COMPONENT" ] && \
   [ "$DEPLOY_PLUGIN" = false ] && \
   [ "$NOMAD_JOB" = false ] && \
   [ -z "$MAKE_TARGET" ] && \
   [ -z "$CREATE_PROJECT" ] && \
   [ -z "${ACTION_HELP:-}" ]; then
    show_help
    exit 0
fi
