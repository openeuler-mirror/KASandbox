#!/usr/bin/env bash
set -euo pipefail

# 用法:
#   ./deploy.sh --type k8s              # K8S 部署，自动使用 k8s pod 模式初始化数据库
#   ./deploy.sh --type nomad            # Nomad 部署，自动使用容器模式初始化数据库
#   ./deploy.sh --type k8s --db-mode container  # K8S 部署但使用容器模式初始化数据库
#   ./deploy.sh --type nomad --db-mode k8s      # Nomad 部署但使用 k8s pod 模式初始化数据库
#   ./deploy.sh createapikey --type k8s # 仅执行数据库初始化（跳过 build/push/deploy）
#   ./deploy.sh deploy-webhook          # 仅部署 e2b-webhook（构建镜像 + 渲染模板 + kubectl apply，不经 helm）
#   ./deploy.sh --build-image api,client-proxy # 仅构建指定镜像（默认 nomad，可加 --type k8s）
#   ./deploy.sh --build-image ""                # 构建所有镜像

# ===================== 基础配置 =====================
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
BIN_DIR="$SCRIPT_DIR/bin"
DEPLOY_TYPE="nomad"
DB_MODE=""
CREATE_API_KEY_MODE=false
BUILD_ONLY_MODE=false
DEPLOY_WEBHOOK_MODE=false
BUILD_IMAGES=""
REGISTRY_URL=""
CONTAINER_RUNTIME=""
DOCKER_CMD=""

# ===================== 输出函数 =====================
# info/success/error/warn 来自公共库（与 deploy/build.sh 共用）
source "$SCRIPT_DIR/common.sh"
step()  { echo "------> $*"; }
step2() { echo "======  $*  ======"; }

show_help() {
    cat <<'EOF'
Usage: ./deploy.sh [OPTIONS]

Options:
  --type <k8s|nomad>          Deployment type (default: nomad)
  --db-mode <container|k8s>   Database initialization mode
  --runtime <docker|nerdctl>  Container runtime (default: auto-detect docker/nerdctl)
  createapikey                Only initialize database (skip build/push/deploy)
  deploy-webhook              Deploy only e2b-webhook (build image + render template + kubectl apply)
  --build-image <images>      Only build specified images, comma separated;
                              use empty string "" to build all images
  -h, --help                  Show this help message

Examples:
  ./deploy.sh --type k8s
  ./deploy.sh --type nomad
  ./deploy.sh --type k8s --db-mode container
  ./deploy.sh --type nomad --runtime nerdctl
  ./deploy.sh createapikey --type k8s
  ./deploy.sh deploy-webhook
  ./deploy.sh --build-image api,client-proxy
  ./deploy.sh --build-image ""
EOF
}

# ===================== 参数解析 =====================
parse_args() {
    while [[ "$#" -gt 0 ]]; do
        case "$1" in
            --type)
                DEPLOY_TYPE="$2"
                shift 2
                ;;
            --db-mode)
                DB_MODE="$2"
                shift 2
                ;;
            createapikey)
                CREATE_API_KEY_MODE=true
                shift
                ;;
            deploy-webhook)
                DEPLOY_WEBHOOK_MODE=true
                shift
                ;;
            --build-image)
                BUILD_ONLY_MODE=true
                BUILD_IMAGES="$2"
                shift 2
                ;;
            --runtime)
                CONTAINER_RUNTIME="$2"
                shift 2
                ;;
            -h|--help)
                show_help
                exit 0
                ;;
            *)
                echo "Unknown parameter: $1"
                show_help
                exit 1
                ;;
        esac
    done
}

# ===================== 环境加载 =====================
load_env() {
    if [ ! -f "$SCRIPT_DIR/.env" ]; then
        echo "==> please cp .env.example .env and fill it with your current variable"
        exit 1
    fi
    # set -a 使 source 进来的变量自动 export，供 envsubst/helm 等子进程使用
    set -a
    source "$SCRIPT_DIR/.env"
    set +a
    REGISTRY_URL="$SERVER_IP:$HARBOR_HTTPS_PORT/$REGISTRY_PROJECT"
    export REGISTRY_URL
    if [[ ",${BUILD_IMAGES}," == *,orchestrator,* ]]; then
        error "不支持构建 orchestrator 容器镜像，请使用宿主机二进制"
    fi
    # PostgreSQL 组件开关：默认部署内置 postgres；显式置 false 时使用外部实例（POSTGRES_CONNECTION_STRING 指向外部地址）
    if [ -z "${ENABLE_POSTGRES:-}" ]; then
        ENABLE_POSTGRES="true"
    fi
    export ENABLE_POSTGRES
    # Redis 组件开关：默认部署内置 redis；显式置 false 时跳过部署，组件降级运行（REDIS_URL 置空触发代码内 ErrRedisDisabled 降级）
    if [ -z "${ENABLE_REDIS:-}" ]; then
        ENABLE_REDIS="true"
    fi
    export ENABLE_REDIS
    if [ "$ENABLE_REDIS" = "true" ]; then
        # 兼容旧 .env：未定义 REDIS_ENDPOINT 时按 host:port 组合
        REDIS_ENDPOINT="${REDIS_ENDPOINT:-${REDIS_URL:-redis.service.consul}:${REDIS_PORT:-6379}}"
    else
        REDIS_ENDPOINT=""
        # redis 存储后端依赖 Redis，无 Redis 时强制降级为 memory
        if [ "${SANDBOX_STORAGE_BACKEND:-redis}" = "redis" ]; then
            warn "ENABLE_REDIS=false，SANDBOX_STORAGE_BACKEND 强制降级为 memory（原值 redis 需要 Redis）"
            SANDBOX_STORAGE_BACKEND="memory"
        fi
    fi
    export REDIS_ENDPOINT SANDBOX_STORAGE_BACKEND
    # edge（client-proxy）组件开关：默认部署；显式置 false 时跳过（沙箱域名路由不可用，API 直连功能不受影响）
    if [ -z "${ENABLE_EDGE:-}" ]; then
        ENABLE_EDGE="true"
    fi
    export ENABLE_EDGE
    # api 组件开关：默认部署内置 api；显式置 false 时 helm 不渲染 api 资源（API 由外部承载，仅 k8s 模式生效）
    if [ -z "${ENABLE_API:-}" ]; then
        ENABLE_API="true"
    fi
    export ENABLE_API
    # 静态清单供 systemd 模式 API 使用；在实际部署前校验。
    export ORCHESTRATOR_STATIC_NODES="${ORCHESTRATOR_STATIC_NODES:-}"
}

# ===================== 容器运行时 =====================
# 设置容器运行时命令（build/push/exec 用）
# 优先使用 docker，若不存在则回退到 nerdctl（通常用于 k8s 节点）
# 可通过 --runtime docker|nerdctl 显式指定
set_container_runtime() {
    local explicit_runtime="${1:-}"

    if [ -n "$explicit_runtime" ]; then
        case "$explicit_runtime" in
            docker)
                if ! command -v docker >/dev/null 2>&1; then
                    echo "==> ERROR: 显式指定 docker，但系统中未找到 docker 命令"
                    exit 1
                fi
                DOCKER_CMD="docker"
                ;;
            nerdctl)
                if ! command -v nerdctl >/dev/null 2>&1; then
                    echo "==> ERROR: 显式指定 nerdctl，但系统中未找到 nerdctl 命令"
                    exit 1
                fi
                DOCKER_CMD="nerdctl"
                ;;
            *)
                echo "==> ERROR: 不支持的容器运行时: $explicit_runtime（仅支持 docker/nerdctl）"
                exit 1
                ;;
        esac
        echo "==> 使用显式指定的容器运行时: $DOCKER_CMD"
        return
    fi

    if command -v docker >/dev/null 2>&1; then
        DOCKER_CMD="docker"
    elif command -v nerdctl >/dev/null 2>&1; then
        DOCKER_CMD="nerdctl"
    else
        echo "==> ERROR: 未检测到可用的容器运行时（docker/nerdctl）"
        exit 1
    fi
    echo "==> 使用容器运行时: $DOCKER_CMD"
}

# ===================== 镜像构建与推送 =====================
# 镜像配方及其 COPY 的文件的内容哈希，用作镜像标签：内容变了标签才变
image_source_hash() {
    local dockerfile="$1"
    {
        cat "$dockerfile"
        awk '$1 == "COPY" && $2 !~ /^--/ { for (i = 2; i < NF; i++) print $i }' "$dockerfile" |
            xargs -r -I{} find {} -type f | LC_ALL=C sort | xargs -r sha256sum
    } | sha256sum | cut -c1-12
}

# 让 Nomad job / Helm values 引用带标签的镜像：升级后标签变化，调度器才会更换容器。
# .env 中自行写了标签的镜像保持不变。
use_image_tag() {
    local name="$1" tag="$2" var
    case "$name" in
        api) var=API_DOCKER_IMAGE ;;
        client-proxy) var=CLIENT_PROXY_DOCKER_IMAGE ;;
        db-migrator) var=DB_MIGRATOR_DOCKER_IMAGE ;;
        e2b-webhook) var=WEBHOOK_DOCKER_IMAGE ;;
        *) return 0 ;;
    esac
    if [ "${!var:-}" = "$name" ]; then
        export "$var=$name:$tag"
    fi
}

# 构建 bin 目录下的 *.Dockerfile 并推送到 Harbor
build_and_push_dockerfiles() {
    local push_images="${1:-true}"
    local filter="${2:-}"
    cd "$BIN_DIR"
    local dockerfile name version tag
    for dockerfile in *.Dockerfile; do
        # 无 Dockerfile 时 glob 返回字面量，跳过
        [ -e "$dockerfile" ] || continue
        name="${dockerfile%.Dockerfile}"
        # 如果指定了镜像过滤，只构建匹配的镜像
        if [ -n "$filter" ] && [[ ",${filter}," != *,${name},* ]]; then
            continue
        fi
        # 兼容旧 RPM 仍携带该 Dockerfile 的情况；所有部署模式均在宿主机运行 orchestrator。
        if [ "$name" = "orchestrator" ]; then
            step "orchestrator 直接运行宿主机二进制，跳过镜像构建与推送"
            continue
        fi
        if $DOCKER_CMD image inspect "$name" >/dev/null 2>&1; then
            # 本机预先构建好的同名镜像，以镜像 ID 作标签
            version=$($DOCKER_CMD image inspect --format '{{.Id}}' "$name")
            version="${version#sha256:}"
            version="${version:0:12}"
            tag="${REGISTRY_URL}/${name,,}:$version"
            $DOCKER_CMD tag "$name" "$tag"
            step "镜像 $name 已存在，跳过构建"
        else
            version=$(image_source_hash "$dockerfile")
            tag="${REGISTRY_URL}/${name,,}:$version"
            step "检查镜像 $tag 是否存在"
            if $DOCKER_CMD image inspect "$tag" >/dev/null 2>&1; then
                step "镜像 $tag 已存在，跳过构建"
            else
                step "构建镜像 $tag"
                if [ "$DOCKER_CMD" = "docker" ]; then
                    $DOCKER_CMD build --pull=false -t "$tag" -f "$dockerfile" .
                else
                    # nerdctl（尤其老版本）不认 --pull=false；BuildKit 默认本地有基础镜像就不去拉
                    $DOCKER_CMD build -t "$tag" -f "$dockerfile" .
                fi
            fi
        fi
        use_image_tag "$name" "$version"
        if [ "$push_images" = true ]; then
            step "推送镜像 $tag"
            $DOCKER_CMD push "$tag"
        fi
    done
}

# 推送预构建镜像（redis/postgres；busybox 仅 K8S 模式推送）到 Harbor
push_prebuilt_images() {
    local push_images="${1:-true}"
    local filter="${2:-}"
    declare -A imgs=(
        [redis]="redis:${REDIS_VERSION}"
        [postgres]="postgres:latest"
        # [vector]="timberio/vector:${LOGS_COLLECTOR_VERSION}"
        # [loki]="grafana/loki:${LOKI_VERSION}"
        # [otel]="otel/opentelemetry-collector-contrib:${OTEL_COLLECTOR_VERSION}"
        # [clickhouse]="clickhouse/clickhouse-server:${CLICKHOUSE_VERSION}"
    )
    # PostgreSQL 可选：ENABLE_POSTGRES=false 时不推送内置 postgres 镜像（使用外部实例）
    if [ "$ENABLE_POSTGRES" != "true" ]; then
        unset 'imgs[postgres]'
    fi
    # Redis 可选：ENABLE_REDIS=false 时不推送内置 redis 镜像（组件降级运行）
    if [ "$ENABLE_REDIS" != "true" ]; then
        unset 'imgs[redis]'
    fi
    # busybox 为 K8S 专属镜像（helm api init 容器使用），仅 K8S 模式推送
    if [ "$DEPLOY_TYPE" = "k8s" ]; then
        imgs[busybox]="busybox:latest"
    fi
    local name src tag
    for name in "${!imgs[@]}"; do
        # 如果指定了镜像过滤，只处理匹配的预构建镜像
        if [ -n "$filter" ] && [[ ",${filter}," != *,${name},* ]]; then
            continue
        fi
        src="${imgs[$name]}"
        tag="${REGISTRY_URL}/${src}"
        step2 "$src  ->  $tag"
        $DOCKER_CMD tag "$src" "$tag"
        if [ "$push_images" = true ]; then
            $DOCKER_CMD push "$tag"
        fi
    done
}

# ===================== K8S 部署 =====================
# K8S 部署在子 shell 中运行；退出时清理临时渲染目录及失败的准入注册。
prepare_k8s_deployment() {
    DEPLOY_WORK_DIR="$(mktemp -d)"
    HELM_CHART_DIR="$DEPLOY_WORK_DIR/helm"
    WEBHOOK_DEPLOYING=false
    trap 'cleanup_k8s_deployment "$?"' EXIT
    trap 'exit 130' INT
    trap 'exit 143' TERM
    : > "$DEPLOY_WORK_DIR/ca-bundle"
}

cleanup_k8s_deployment() {
    local status="$1"
    trap - EXIT
    if [ "$status" -ne 0 ] && [ "$WEBHOOK_DEPLOYING" = true ]; then
        warn "e2b-webhook 部署失败，移除准入注册以免阻塞沙箱 Pod 创建"
        if ! kubectl delete mutatingwebhookconfiguration e2b-webhook --ignore-not-found=true; then
            warn "自动清理失败，请执行: kubectl delete mutatingwebhookconfiguration e2b-webhook --ignore-not-found=true"
        fi
        warn "排查: kubectl -n e2b get pods -l app.kubernetes.io/name=e2b-webhook; kubectl -n e2b describe deployment e2b-webhook"
        warn "修复镜像拉取、调度或网络问题后，重跑: bash ./deploy.sh deploy-webhook"
    fi
    rm -rf "$DEPLOY_WORK_DIR"
    exit "$status"
}

render_helm_values() {
    info "rendering helm values.yaml in temporary chart ..."
    local chart_source="$SCRIPT_DIR/helm"
    # 同时支持源码目录 deploy/ 和 RPM 的平铺安装目录。
    if [ ! -d "$chart_source" ]; then
        chart_source="$SCRIPT_DIR/../helm"
    fi
    cp -a "$chart_source" "$HELM_CHART_DIR"
    envsubst < "$HELM_CHART_DIR/values-template.yaml" > "$HELM_CHART_DIR/values.yaml"
    # 仅在临时副本中清理旧 orchestrator 容器模板和未启用的可选组件，
    # 保留 RPM / 源码中的全部模板和 values。
    rm -f "$HELM_CHART_DIR/templates/clickhouse.yaml" \
          "$HELM_CHART_DIR/templates/logs-collector.yaml" \
          "$HELM_CHART_DIR/templates/otel-collector.yaml" \
          "$HELM_CHART_DIR/templates/loki.yaml" \
          "$HELM_CHART_DIR/templates/orchestrator.yaml" \
          "$HELM_CHART_DIR/templates/template-manager.yaml" \
          "$HELM_CHART_DIR/templates/rbac-orchestrator.yaml"
}

install_helm_chart() {
    info "installing with helm ..."
    if helm status e2b-api -n e2b >/dev/null 2>&1; then
        info "release e2b-api 已存在，执行 helm upgrade ..."
        helm upgrade e2b-api "$HELM_CHART_DIR" -n e2b \
            --set-file "webhook.caBundle=$DEPLOY_WORK_DIR/ca-bundle"
    else
        helm install e2b-api "$HELM_CHART_DIR" --create-namespace -n e2b \
            --set-file "webhook.caBundle=$DEPLOY_WORK_DIR/ca-bundle"
    fi
}

# 必须在应用 webhook 清单前准备 Secret 和 caBundle。
setup_webhook_certificates() {
    if [ "${ENABLE_WEBHOOK:-false}" != "true" ]; then
        info "ENABLE_WEBHOOK=false, 跳过 e2b-webhook 证书配置"
        # 开关关闭时清理可能遗留的 webhook 资源
        kubectl delete mutatingwebhookconfiguration e2b-webhook --ignore-not-found=true >/dev/null 2>&1 || true
        kubectl -n e2b delete secret e2b-webhook-tls --ignore-not-found=true >/dev/null 2>&1 || true
        kubectl -n e2b delete secret e2b-api-key --ignore-not-found=true >/dev/null 2>&1 || true
        return
    fi

    info "ENABLE_WEBHOOK=true, 开始配置 e2b-webhook 证书 ..."

    local tls_dir webhook_svc webhook_svc_fqdn
    tls_dir="$DEPLOY_WORK_DIR/tls"
    mkdir -p "$tls_dir"
    webhook_svc="e2b-webhook.e2b"
    webhook_svc_fqdn="e2b-webhook.e2b.svc"

    # 更新证书期间停用旧注册，也清理上次失败留下的空 caBundle 配置。
    # 镜像构建/模板渲染在此之前完成；失败时由 EXIT trap 再次清理。
    WEBHOOK_DEPLOYING=true
    kubectl delete mutatingwebhookconfiguration e2b-webhook --ignore-not-found=true

    # 1. 生成自签 TLS 证书（用于 webhook 服务 HTTPS）
    openssl req -x509 -newkey rsa:2048 -nodes -days 3650 \
        -keyout "$tls_dir/tls.key" \
        -out "$tls_dir/tls.crt" \
        -subj "/CN=${webhook_svc}" \
        -addext "subjectAltName=DNS:${webhook_svc},DNS:${webhook_svc_fqdn},DNS:${webhook_svc_fqdn}.cluster.local" \
        >/dev/null 2>&1

    # 2. 使用 apply 创建/更新 Secret，避免先删后建造成短暂缺失。
    kubectl -n e2b create secret tls e2b-webhook-tls \
        --cert="$tls_dir/tls.crt" \
        --key="$tls_dir/tls.key" --dry-run=client -o yaml \
        | kubectl apply -f - >/dev/null
    base64 < "$tls_dir/tls.crt" | tr -d '\n' > "$DEPLOY_WORK_DIR/ca-bundle"
    if [ ! -s "$DEPLOY_WORK_DIR/ca-bundle" ]; then
        error "e2b-webhook caBundle 为空，停止部署"
    fi

    # 3. 创建 E2B_API_KEY Secret（如 config.json 存在则注入）
    local api_key=""
    if [ -f /root/.e2b/config.json ]; then
        api_key=$(python3 -c "import json; print(json.load(open('/root/.e2b/config.json')).get('teamApiKey',''))" 2>/dev/null || true)
    fi
    if [ -n "$api_key" ]; then
        printf '%s' "$api_key" > "$DEPLOY_WORK_DIR/api-key"
        kubectl -n e2b create secret generic e2b-api-key \
            --from-file="api-key=$DEPLOY_WORK_DIR/api-key" --dry-run=client -o yaml \
            | kubectl apply -f - >/dev/null
    fi
}

# Wait for the deployments this run enables, 5 minutes in all. Each one is guarded by the
# same switch as in helm/values-template.yaml (apiEnabled, edgeEnabled, redisEnabled,
# postgresEnabled, webhook.enabled): add a line here when the chart gains a component.
wait_for_pods() {
    local deploys=() pending=() d deadline left
    [ "${ENABLE_API:-}" = "true" ] && deploys+=(api)
    [ "${ENABLE_EDGE:-}" = "true" ] && deploys+=(edge)
    [ "${ENABLE_REDIS:-}" = "true" ] && deploys+=(redis)
    [ "${ENABLE_POSTGRES:-}" = "true" ] && deploys+=(postgres)
    [ "${ENABLE_WEBHOOK:-}" = "true" ] && deploys+=(e2b-webhook)
    if [ "${#deploys[@]}" -eq 0 ]; then
        info "no component is enabled, nothing to wait for"
        return 0
    fi
    info "waiting for the enabled deployments: ${deploys[*]} (timeout: 5min)..."
    deadline=$(( $(date +%s) + 300 ))
    pending=("${deploys[@]}")
    while [ "${#pending[@]}" -gt 0 ]; do
        for d in "${pending[@]}"; do
            left=$(( deadline - $(date +%s) ))
            if [ "$left" -le 0 ] || ! kubectl rollout status "deployment/$d" -n e2b --timeout="${left}s"; then
                echo "==> ERROR: deployment $d is not ready"
                echo "==> current status:"
                kubectl get deploy,pods -n e2b || true
                exit 1
            fi
        done
        # One found ready earlier can lose readiness (a container restart, say) while the
        # later ones are waited for: check them all again, and wait once more, within the
        # same 5 minutes, for those that are no longer ready.
        pending=()
        for d in "${deploys[@]}"; do
            kubectl rollout status "deployment/$d" -n e2b --timeout=1s >/dev/null 2>&1 || pending+=("$d")
        done
        if [ "${#pending[@]}" -gt 0 ]; then
            info "no longer ready: ${pending[*]}, waiting again..."
        fi
    done
    info "all enabled deployments are ready!"
    kubectl get pods -n e2b || true
}

# K8S 模式（含 deploy-webhook）依赖 helm（3.2+），脚本不负责安装；缺了会在推完镜像之后才报错，提前检查
check_k8s_helm() {
    if ! command -v helm >/dev/null 2>&1; then
        echo "==> ERROR: K8S 模式需要 helm（3.2 以上），当前未安装；请先安装 helm 再运行（见 docs/zh/e2b_user_guide.md）"
        exit 1
    fi
}

deploy_k8s() (
    prepare_k8s_deployment
    render_helm_values
    kubectl create namespace e2b --dry-run=client -o yaml | kubectl apply -f - >/dev/null
    setup_webhook_certificates
    install_helm_chart
    wait_for_pods
    WEBHOOK_DEPLOYING=false
)

# 单独部署 e2b-webhook（不影响其它组件）
# 流程：临时渲染 → 构建推送镜像 → 创建 namespace/Secret
#      → 应用服务清单 → 等待 Deployment 就绪 → 注册准入配置
deploy_webhook() (
    if [ "${ENABLE_WEBHOOK:-false}" != "true" ]; then
        warn "ENABLE_WEBHOOK=false，跳过 e2b-webhook 部署（请在 .env 中设置 ENABLE_WEBHOOK=true）"
        exit 1
    fi
    check_k8s_helm

    info "deploy-webhook mode: 仅部署 e2b-webhook（不通过 helm，避免影响其它 Pod）"

    prepare_k8s_deployment
    # 镜像标签由构建步骤确定，须在渲染 values 之前
    build_and_push_dockerfiles true "e2b-webhook"
    render_helm_values

    kubectl create namespace e2b --dry-run=client -o yaml | kubectl apply -f - >/dev/null
    setup_webhook_certificates

    # 先部署服务，避免未就绪的 webhook 拦截 Pod。caBundle 和证书摘要在
    # 渲染时写入；重跑时证书摘要变化会触发 Deployment 滚动更新。
    # Helm 在 --show-only 过滤前会执行所有模板；仅本次渲染禁用 API，
    # 避免独立 webhook 部署依赖静态节点清单。
    local manifest="$DEPLOY_WORK_DIR/e2b-webhook.yaml"
    helm template e2b-api "$HELM_CHART_DIR" -n e2b \
        --show-only templates/e2b-webhook.yaml \
        --set apiEnabled=false \
        --set webhook.registerAdmission=false \
        --set-file "webhook.caBundle=$DEPLOY_WORK_DIR/ca-bundle" > "$manifest"
    info "applying e2b-webhook manifest ..."
    kubectl apply -f "$manifest"

    info "waiting for e2b-webhook deployment to be ready (timeout: 5min)..."
    kubectl rollout status deployment/e2b-webhook -n e2b --timeout=300s

    helm template e2b-api "$HELM_CHART_DIR" -n e2b \
        --show-only templates/e2b-webhook.yaml \
        --set apiEnabled=false \
        --set webhook.registerAdmission=true \
        --set-file "webhook.caBundle=$DEPLOY_WORK_DIR/ca-bundle" > "$manifest"
    kubectl apply -f "$manifest"
    WEBHOOK_DEPLOYING=false
    info "e2b-webhook deploy complete!"
)

# ===================== Nomad 部署 =====================
# envsubst 渲染所需的全部环境变量（新增 .env 变量时需同步追加到此列表）
render_hcl_files() {
    mkdir -p "$SCRIPT_DIR/rendered"
    info "rendering hcl ..."
    local env_vars='$ENVIRONMENT $DOMAIN_NAME $GCP_ZONE $CONSUL_ACL_TOKEN $NOMAD_ACL_TOKEN $EDGE_SECRET $LOKI_URL $CLIENT_PROXY_DOCKER_IMAGE $LOKI_SERVICE_PORT_NAME $LOKI_PROXY_MAX_RESOURCES_MEMORY_MB $LOKI_PROXY_RESOURCES_MEMORY_MB $LOKI_RESOURCES_CPU_COUNT
$POSTGRES_CONNECTION_STRING $REDIS_URL $REDIS_PORT $REDIS_ENDPOINT $CLIENT_PROXY_COUNT $EDGE_PROXY_PORT_NAME $EDGE_API_PORT_NAME $CLIENT_PROXY_MAX_RESOURCES_MEMORY_MB $CLIENT_PROXY_RESOURCES_MEMORY_MB $CLIENT_PROXY_RESOURCES_CPU_COUNT
$SUPABASE_JWT_SECRETS $POSTHOG_API_KEY $ANALYTICS_COLLECTOR_HOST $ANALYTICS_COLLECTOR_API_TOKEN $HARBOR_HOST $HARBOR_PROJECT $HARBOR_USERNAME $HARBOR_PASSWORD $DOCKER_REVERSE_PROXY_DOCKER_IMAGE $DOCKER_REVERSE_PROXY_PORT_NAME
$LAUNCH_DARKLY_API_KEY $API_ADMIN_TOKEN $EDGE_API_SECRET $SANDBOX_ACCESS_TOKEN_HASH_SEED $CLICKHOUSE_RESOURCES_CPU_COUNT $CLICKHOUSE_RESOURCES_MEMORY_MB $CLICKHOUSE_SERVER_SECRET $REDIS_PORT_NAME $BUILD_CACHE_BUCKET_NAME
$CLICKHOUSE_SERVER_COUNT $CLICKHOUSE_BACKUPS_BUCKET_NAME $CLICKHOUSE_USERNAME $CLICKHOUSE_DATABASE $DNS_PORT $LOCAL_CLUSTER_ENDPOINT $API_DOCKER_IMAGE $API_PORT_NAME $DB_MIGRATOR_DOCKER_IMAGE $CLICKHOUSE_NODE_POOL $CLICKHOUSE_VERSION $MINIO_ENDPOINT $MINIO_ACCESS_KEY $MINIO_SECRET_KEY
$LOKI_BUCKET_NAME $LOGS_COLLECTOR_PUBLIC_IP $TEMPLATE_MANAGER_HOST $CLICKHOUSE_PASSWORD $OTEL_TRACING_PRINT $LOGS_COLLECTOR_ADDRESS $OTEL_COLLECTOR_GRPC_ENDPOINT $REDIS_CLUSTER_URL $OTEL_COLLECTOR_GRPC_PORT $REDIS_VERSION
$API_PORT $EDGE_API_PORT $EDGE_PROXY_PORT $ORCHESTRATOR_PORT $ORCHESTRATOR_PROXY_PORT $ENVD_TIMEOUT $TEMPLATE_BUCKET_NAME $ALLOW_SANDBOX_INTERNET $SHARED_CHUNK_CACHE_PATH $GRAFANA_OTLP_URL $CLICKHOUSE_HOST $REGISTRY_URL
$TEMPLATE_MANAGER_PORT $DOCKER_REVERSE_PROXY_PORT $LOKI_SERVICE_PORT $OTEL_COLLECTOR_PROXY_MAX_RESOURCES_MEMORY_MB $OTEL_COLLECTOR_PROXY_RESOURCES_MEMORY_MB $OTEL_COLLECTOR_RESOURCES_CPU_COUNT $GRAFANA_USERNAME $GRAFANA_OTEL_COLLECTOR_TOKEN
$LOGS_PROXY_PORT $LOGS_HEALTH_PROXY_PORT $STORAGE_PROVIDER $ARTIFACTS_REGISTRY_PROVIDER $API_NODE_POOL $BUILD_NODE_POOL $LOGS_COLLECTOR_VERSION $LOKI_VERSION $OTEL_COLLECTOR_VERSION $CLICKHOUSE_SERVER_PORT $CLICKHOUSE_METRICS_PORT $API_GRPC_PORT $EDGE_HEALTH_PORT $API_GRPC_ADDRESS $DOMAIN_NAME $SANDBOX_STORAGE_BACKEND $ORCHESTRATOR_TYPE $ORCHESTRATOR_STATIC_NODES
$HARBOR_CERTS_DIR $NODE_ID $GLOG_logtostderr $MOONCAKE_MASTER_ADDR $MOONCAKE_METADATA_SERVER $MOONCAKE_LOCAL_BUFFER_SIZE $MOONCAKE_GLOBAL_SEGMENT_SIZE $MOONCAKE_PROTOCOL $MC_URMA_TRANS_MODE $MOONCAKE_DEVICE_NAME $MC_LOG_ENABLE $MC_LOG_DIR $MC_LOG_LEVEL $MC_STORE_LOCAL_HOT_CACHE_USE_SHM $MC_STORE_LOCAL_HOT_BLOCK_SIZE $MC_STORE_LOCAL_HOT_ADMISSION_THRESHOLD $MC_SLICE_SIZE $MC_WORKERS_PER_CTX $MC_MAX_WR $MC_URMA_BONDING_MULTIPATH_ENABLE $MC_UB_NUMA_AFFINITY_ENABLE
$MOONCAKE_UPLOAD_SIGNING_SECRET $MOONCAKE_UPLOAD_MAX_BYTES
$E2B_USE_HUGE_PAGES $E2B_VMM_NETNS_EXEC_HELPER $E2B_USE_FC_NETNS_EXEC_HELPER
$API_RESOURCES_CPU_COUNT $API_RESOURCES_MEMORY_MB $API_LIMITS_CPU_COUNT $API_LIMITS_MEMORY_MB $API_GOGC
$TEMPLATE_MANAGER_RESOURCES_CPU_COUNT $TEMPLATE_MANAGER_RESOURCES_MEMORY_MB $TEMPLATE_MANAGER_LIMITS_CPU_COUNT $TEMPLATE_MANAGER_LIMITS_MEMORY_MB
$COMPRESS_ENABLED $COMPRESS_TYPE $COMPRESS_LEVEL
$E2B_FC_NO_SECCOMP $E2B_SLOT_DISABLE_IPV6 $E2B_UFFD_PREFETCH_COPIERS $E2B_SKIP_UNCHANGED_MAX_BLOCKS $E2B_CACHE_META_SKIP_FSYNC $E2B_FS_STORE_LINK $FC_PREGROW_STACK_KB $E2B_INPLACE_CHECKPOINT $E2B_BUILD_KERNEL_CMDLINE_ARGS $E2B_FF_OVERRIDES_HCL'

    # E2B_FF_OVERRIDES is a JSON object: escape its backslashes and quotes for the HCL string it lands in.
    local ff=${E2B_FF_OVERRIDES:-}
    ff=${ff//\\/\\\\}
    export E2B_FF_OVERRIDES_HCL=${ff//\"/\\\"}

    local hcl outfile
    for hcl in "$SCRIPT_DIR"/nomad/*.hcl; do
        [ -e "$hcl" ] || continue
        outfile="$SCRIPT_DIR/rendered/$(basename "$hcl")"
        envsubst "$env_vars" < "$hcl" > "$outfile"
    done
}

submit_nomad_jobs() {
    # Redis 可选：ENABLE_REDIS=false 时不提交内置 redis job（组件降级运行）
    local jobs=(edge api)
    # systemd 模式：template-manager 由节点 e2b-orchestrator.service 承载，不提交 nomad job
    if [ "${ORCHESTRATOR_TYPE:-nomad}" != "systemd" ]; then
        jobs=(template-manager "${jobs[@]}")
    fi
    if [ "$ENABLE_REDIS" = "true" ]; then
        jobs=(redis "${jobs[@]}")
    fi
    # edge 可选：ENABLE_EDGE=false 时不提交 client-proxy job（沙箱域名路由不可用）
    if [ "$ENABLE_EDGE" != "true" ]; then
        local filtered=() j
        for j in "${jobs[@]}"; do
            [ "$j" = "edge" ] || filtered+=("$j")
        done
        jobs=("${filtered[@]}")
    fi
    info "submitting nomad job..."
    local j
    for j in "${jobs[@]}"; do
        if [ -f "$SCRIPT_DIR/rendered/${j}.hcl" ]; then
            echo "-----> $j"
            nomad job run --token "$NOMAD_ACL_TOKEN" "$SCRIPT_DIR/rendered/${j}.hcl"
        fi
    done
}

deploy_nomad() {
    render_hcl_files
    submit_nomad_jobs
}

# ===================== 数据库初始化 =====================
# 迁移探测共享截止时间；同时限制客户端等待和服务端 SQL 执行。
query_database_before_deadline() {
    local deadline="$1" query="$2"
    shift 2
    local remaining=$((deadline - SECONDS))
    if [ "$remaining" -le 0 ]; then
        return 124
    fi
    timeout --foreground --kill-after=1s "${remaining}s" "$@" -X -qAt -v ON_ERROR_STOP=1 \
        -c "SET statement_timeout = '${remaining}s'; $query"
}

# teams 在早期迁移就会创建，seed-db 还依赖后续表/字段。
# 按同一安装包的迁移文件检查每个版本，不能只等 teams 或比较最大版本号。
wait_for_database_migrations() {
    local timeout_seconds="$1"
    shift
    local migration filename versions="" expected_count=0
    for migration in "$BIN_DIR"/migrations/*.sql; do
        [ -f "$migration" ] || continue
        filename="${migration##*/}"
        if [[ "$filename" =~ ^([0-9]+)_.+\.sql$ ]]; then
            versions+="${versions:+,}${BASH_REMATCH[1]}"
            expected_count=$((expected_count + 1))
        fi
    done
    if [ "$expected_count" -eq 0 ]; then
        error "找不到 PostgreSQL 迁移文件：$BIN_DIR/migrations，请先安装完整的 e2b-infra 包"
    fi

    local deadline=$((SECONDS + timeout_seconds)) result last_error
    local probe="SELECT to_regclass('public.teams') IS NOT NULL AND to_regclass('public._migrations') IS NOT NULL;"
    # 同一版本回滚后不能把之前的 is_applied=true 当作已完成。
    local query="SELECT COUNT(*) = $expected_count FROM (
        SELECT DISTINCT ON (version_id) version_id, is_applied
        FROM public._migrations WHERE version_id IN ($versions)
        ORDER BY version_id, id DESC
    ) AS latest WHERE is_applied;"

    info "等待 PostgreSQL 迁移完成（超时 ${timeout_seconds}s）..."
    last_error="尚未确认 PostgreSQL 迁移状态"
    while [ "$SECONDS" -lt "$deadline" ]; do
        if result=$(query_database_before_deadline "$deadline" "$probe" "$@" 2>&1); then
            if [ "$result" = "t" ]; then
                [ "$SECONDS" -lt "$deadline" ] || break
                if result=$(query_database_before_deadline "$deadline" "$query" "$@" 2>&1); then
                    if [ "$result" = "t" ]; then
                        info "PostgreSQL 迁移已完成"
                        return 0
                    fi
                    last_error="迁移记录尚未全部应用（需要 ${expected_count} 个版本，检查结果：$result）"
                else
                    last_error="${result:-$last_error；数据库查询超时或未返回诊断}"
                fi
            else
                last_error="public.teams 或 public._migrations 尚未创建（检查结果：$result）"
            fi
        else
            last_error="${result:-$last_error；数据库查询超时或未返回诊断}"
        fi

        local remaining=$((deadline - SECONDS))
        [ "$remaining" -gt 0 ] || break
        if [ "$remaining" -gt 2 ]; then
            sleep 2
        else
            sleep "$remaining"
        fi
    done
    printf '最后一次数据库检查：%s\n' "$last_error" >&2
    error "等待 db-migrator 完成 PostgreSQL 迁移超时（${timeout_seconds}s），未执行 seed-db；请检查 db-migrator 日志和数据库连接"
}

# 检查 E2B 团队是否已初始化，未初始化则导入默认用户并调整 sandbox 配额
# 容器模式：直接 $DOCKER_CMD exec 进 postgres 容器执行
init_database_container() {
    local pg_container="postgres"
    local pg_user="postgres"
    local pg_db="mydatabase"
    local query="SELECT EXISTS (SELECT 1 FROM public.teams WHERE name = 'E2B');"
    local -a pg_command=("$DOCKER_CMD" exec "$pg_container" psql -U "$pg_user" -d "$pg_db")

    wait_for_database_migrations 180 "${pg_command[@]}"
    local result
    if ! result=$(query_database_before_deadline "$((SECONDS + 10))" "$query" "${pg_command[@]}" 2>&1); then
        printf '%s\n' "$result" >&2
        error "查询 E2B 团队失败，未执行 seed-db"
    fi
    case "$result" in
        t|f) ;;
        *) error "查询 E2B 团队返回异常结果：$result，未执行 seed-db" ;;
    esac

    if [ "$result" != "t" ]; then
        info "importing default E2B user..."
        mkdir -p /root/.e2b
        cat > /root/.e2b/config.json <<'EOF'
{
    "email": "admin@e2b.dev",
    "accessToken": "",
    "teamName": "E2B",
    "teamId": "",
    "teamApiKey": ""
}
EOF

        info "initializing user into postgres..."
        chmod +x "$BIN_DIR/seed-db"
        # seed-db reads the e-mail from stdin; feed the same default as the k8s path so that an unattended deploy works
        if ! POSTGRES_CONNECTION_STRING="$POSTGRES_CONNECTION_STRING" "$BIN_DIR/seed-db" \
            > "$SCRIPT_DIR/user.txt" 2>&1 <<< "admin@e2b.dev"; then
            cat "$SCRIPT_DIR/user.txt"
            error "初始化用户失败（seed-db），输出如上。请排查原因后重新执行部署，部署脚本会在团队尚未创建时重新初始化用户。"
        fi
        cat "$SCRIPT_DIR/user.txt"

        # 从 user.txt 中提取变量
        local team_id token api_key
        team_id=$(grep "Team ID:" "$SCRIPT_DIR/user.txt" | awk -F': ' '{print $2}')
        # 2026.30 的 seed-db 不输出 Access Token，grep 无匹配时不能让 pipefail 中断部署
        token=$(grep "Access Token:" "$SCRIPT_DIR/user.txt" | awk -F': ' '{print $2}' || true)
        api_key=$(grep "Team API Key:" "$SCRIPT_DIR/user.txt" | awk -F': ' '{print $2}')

        cat > /root/.e2b/config.json <<EOF
{
    "teamId": "$team_id",
    "accessToken": "$token",
    "teamApiKey": "$api_key"
}
EOF
        info "config.json 写入完成"

        info "Setting sandbox timeout to 10000 hours"
        $DOCKER_CMD exec "$pg_container" psql -U "$pg_user" -d "$pg_db" -c "UPDATE tiers SET max_length_hours = 10000 WHERE id = 'base_v1';"
        info "Setting sandbox timeout to 10000 hours done!"

        info "Setting sandbox concurrent instances to 10000"
        $DOCKER_CMD exec "$pg_container" psql -U "$pg_user" -d "$pg_db" -c "UPDATE tiers SET concurrent_instances = 10000 WHERE id = 'base_v1';"
        info "Setting sandbox concurrent instances to 10000 done!"

        info "Setting sandbox max vcpu to 32, max ram to 32G"
        $DOCKER_CMD exec "$pg_container" psql -U "$pg_user" -d "$pg_db" -c "UPDATE tiers SET max_vcpu = 32, max_ram_mb = 32768 WHERE id = 'base_v1';"
        info "Setting sandbox max vcpu to 32, max ram to 32G done!"

    fi
}

# K8S Pod 模式：通过 kubectl exec + port-forward 初始化
init_database_k8s() {
    NAMESPACE="e2b"
    PG_USER="postgres"
    PG_DB="mydatabase"
    SCRIPT_DIR="/root/.e2b"
    SEED_DB="/opt/e2b-infra/bin/seed-db"
    POSTGRES_PASSWORD="local"

    # 获取 postgres pod
    PG_POD=$(kubectl get pod -n "$NAMESPACE" -l app=postgres -o jsonpath='{.items[0].metadata.name}' 2>/dev/null || true)
    if [ -z "$PG_POD" ]; then
        echo "ERROR: No postgres pod found in namespace $NAMESPACE"
        exit 1
    fi
    info "Postgres pod: $PG_POD"

    # 1. 创建数据库
    info "Creating database if not exists..."
    kubectl exec -n "$NAMESPACE" "$PG_POD" -- psql -U "$PG_USER" -d postgres -c "CREATE DATABASE $PG_DB;" 2>/dev/null || true

    # 2. 等待迁移完成，再检查是否已初始化
    local -a pg_command=(kubectl exec -n "$NAMESPACE" "$PG_POD" -- psql -U "$PG_USER" -d "$PG_DB")
    wait_for_database_migrations 180 "${pg_command[@]}"
    local query="SELECT EXISTS (SELECT 1 FROM public.teams WHERE name = 'E2B');" result
    if ! result=$(query_database_before_deadline "$((SECONDS + 10))" "$query" "${pg_command[@]}" 2>&1); then
        printf '%s\n' "$result" >&2
        error "查询 E2B 团队失败，未执行 seed-db"
    fi
    case "$result" in
        t|f) ;;
        *) error "查询 E2B 团队返回异常结果：$result，未执行 seed-db" ;;
    esac

    if [ "$result" == "t" ]; then
        info "E2B team already exists, skipping."
        exit 0
    fi

    # 3. 找一个能运行 seed-db 的 pod（api pod 即可）
    API_POD=$(kubectl get pod -n "$NAMESPACE" -l app=api -o jsonpath='{.items[0].metadata.name}' 2>/dev/null || true)
    if [ -z "$API_POD" ]; then
        echo "ERROR: No api pod found. Make sure e2b is deployed."
        exit 1
    fi
    info "API pod: $API_POD"

    # 4. 复制 seed-db 到 pod
    info "Copying seed-db to api pod..."
    kubectl cp "$SEED_DB" "$NAMESPACE/$API_POD:/tmp/seed-db"
    kubectl exec -n "$NAMESPACE" "$API_POD" -- chmod +x /tmp/seed-db

    # 5. 在 pod 内运行 seed-db（使用 K8s 内部 DNS，无需 port-forward）
    info "Running seed-db inside api pod..."
    mkdir -p "$SCRIPT_DIR"

    # 关键：用 here-string <<< 传递交互输入，避免管道子 shell 污染
    kubectl exec -i -n "$NAMESPACE" "$API_POD" -- \
        bash -c "POSTGRES_CONNECTION_STRING='postgresql://${PG_USER}:${POSTGRES_PASSWORD}@postgres.${NAMESPACE}.svc.cluster.local:5432/${PG_DB}?sslmode=disable' /tmp/seed-db" \
        > "$SCRIPT_DIR/user.txt" 2>&1 <<< "admin@e2b.dev" || {
            echo "ERROR: seed-db failed, output:"
            cat "$SCRIPT_DIR/user.txt"
            exit 1
        }

    # 6. 提取变量（|| true 防止 grep 失败触发 set -e）
    team_id=$(grep "Team ID:" "$SCRIPT_DIR/user.txt" | awk -F': ' '{print $2}' || true)
    token=$(grep "Access Token:" "$SCRIPT_DIR/user.txt" | awk -F': ' '{print $2}' || true)
    api_key=$(grep "Team API Key:" "$SCRIPT_DIR/user.txt" | awk -F': ' '{print $2}' || true)

    # 2026.30 的 seed-db 只生成 API key，不生成 access token，这里不再强制要求
    if [ -z "$team_id" ] || [ -z "$api_key" ]; then
        echo "ERROR: Failed to extract credentials from seed-db output:"
        cat "$SCRIPT_DIR/user.txt"
        exit 1
    fi

    cat > /root/.e2b/config.json <<EOF
{
    "teamId": "$team_id",
    "accessToken": "$token",
    "teamApiKey": "$api_key"
}
EOF
    info "config.json written successfully"
    info "Access Token: $token"
    info "Team API Key: $api_key"

    # 7. 更新 tiers
    info "Updating tiers..."
    kubectl exec -n "$NAMESPACE" "$PG_POD" -- \
        psql -U "$PG_USER" -d "$PG_DB" -c "UPDATE tiers SET max_length_hours = 10000 WHERE id = 'base_v1';"
    kubectl exec -n "$NAMESPACE" "$PG_POD" -- \
        psql -U "$PG_USER" -d "$PG_DB" -c "UPDATE tiers SET concurrent_instances = 10000 WHERE id = 'base_v1';"
    kubectl exec -n "$NAMESPACE" "$PG_POD" -- \
        psql -U "$PG_USER" -d "$PG_DB" -c "UPDATE tiers SET max_vcpu = 32, max_ram_mb = 32768 WHERE id = 'base_v1';"

    info "Initialization complete!"
}

# 根据 DEPLOY_TYPE 或 --db-mode 参数选择初始化方式
init_database() {
    # ENABLE_POSTGRES=false 时使用外部 PostgreSQL，内置初始化（seed-db/tiers 调整）不适用，跳过
    if [ "$ENABLE_POSTGRES" != "true" ]; then
        warn "ENABLE_POSTGRES=false，跳过内置数据库初始化（请确保外部 PostgreSQL 已完成 seed-db 导入与 tiers 配置）"
        return 0
    fi
    case "$DB_MODE" in
        container)
            init_database_container
            ;;
        k8s)
            init_database_k8s
            ;;
        "")
            # 未显式指定时，根据部署类型自动选择
            case "$DEPLOY_TYPE" in
                k8s)   init_database_k8s ;;
                nomad) init_database_container ;;
                *)     init_database_container ;;
            esac
            ;;
        *)
            echo "Unknown db mode: $DB_MODE (supported: container, k8s)"
            exit 1
            ;;
    esac
}

# ===================== 主流程 =====================
main() {
    parse_args "$@"
    load_env
    # 构建镜像、初始化数据库和独立 webhook 部署不消费 Orchestrator 配置。
    if [ "$DEPLOY_WEBHOOK_MODE" != true ] && [ "$BUILD_ONLY_MODE" != true ] && \
       [ "$CREATE_API_KEY_MODE" != true ]; then
        configure_orchestrator_type "$DEPLOY_TYPE"
        validate_orchestrator_static_nodes "$DEPLOY_TYPE"
    fi
    set_container_runtime "$CONTAINER_RUNTIME"

    if [ "$DEPLOY_WEBHOOK_MODE" = true ]; then
        deploy_webhook
        return
    fi

    if [ "$BUILD_ONLY_MODE" = true ]; then
        info "build mode: only build images, skip push/deploy/init"
        build_and_push_dockerfiles false "$BUILD_IMAGES"
        push_prebuilt_images false "$BUILD_IMAGES"
        info "images build complete"
        return
    fi

    if [ "$CREATE_API_KEY_MODE" = true ]; then
        info "createapikey mode: skipping build/push/deploy"
        init_database
    else
        if [ "$DEPLOY_TYPE" = "k8s" ]; then
            check_k8s_helm
        fi
        build_and_push_dockerfiles true "$BUILD_IMAGES"
        push_prebuilt_images true "$BUILD_IMAGES"

        case "$DEPLOY_TYPE" in
            k8s)   deploy_k8s ;;
            nomad) deploy_nomad ;;
            *)
                echo "Unknown deploy type: $DEPLOY_TYPE"
                exit 1
                ;;
        esac

        init_database
    fi

    # init_database 生成了 teamApiKey → 更新 Secret 并重启 webhook 使其生效
    if [ "$DEPLOY_TYPE" = "k8s" ] && [ "${ENABLE_WEBHOOK:-false}" = "true" ]; then
        info "updating e2b-api-key secret and restarting webhook ..."
        local api_key
        api_key=$(python3 -c "import json; print(json.load(open('/root/.e2b/config.json')).get('teamApiKey',''))" 2>/dev/null || true)
        if [ -n "$api_key" ]; then
            kubectl -n e2b delete secret e2b-api-key --ignore-not-found=true >/dev/null 2>&1 || true
            kubectl -n e2b create secret generic e2b-api-key \
                --from-literal=api-key="$api_key" >/dev/null
            kubectl -n e2b rollout restart deployment e2b-webhook >/dev/null
            # 部署后的自检要求 e2b 命名空间的 Pod 全部就绪
            kubectl -n e2b rollout status deployment e2b-webhook --timeout=120s >/dev/null || warn "e2b-webhook 重启后 120s 内未就绪"
            info "webhook restarted with new API key"
        fi
    fi

    info "E2B Local deploy complete!"
}

main "$@"
