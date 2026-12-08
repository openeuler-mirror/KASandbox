#!/usr/bin/env bash
set -euo pipefail

# 用法:
#   ./deploy.sh --type k8s              # K8S 部署，自动使用 k8s pod 模式初始化数据库
#   ./deploy.sh --type nomad            # Nomad 部署，自动使用容器模式初始化数据库
#   ./deploy.sh --type k8s --db-mode container  # K8S 部署但使用容器模式初始化数据库
#   ./deploy.sh --type nomad --db-mode k8s      # Nomad 部署但使用 k8s pod 模式初始化数据库
#   ./deploy.sh createapikey --type k8s # 仅执行数据库初始化（跳过 build/push/deploy）
#   ./deploy.sh deploy-webhook          # 仅部署 e2b-webhook（构建镜像 + 渲染模板 + kubectl apply，不经 helm）
#   ./deploy.sh --build-image api,orchestrator  # 仅构建指定镜像（默认 nomad，可加 --type k8s）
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
  ./deploy.sh --build-image api,orchestrator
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
    # orchestrator 启动方式：默认容器化（nomad 模式=nomad job / k8s 模式=DaemonSet）
    # 显式置 systemd 时由节点 e2b-orchestrator.service 承载
    if [ -z "${ORCHESTRATOR_TYPE:-}" ]; then
        if [ "$DEPLOY_TYPE" = "k8s" ]; then
            ORCHESTRATOR_TYPE="k8s"
        else
            ORCHESTRATOR_TYPE="nomad"
        fi
    fi
    export ORCHESTRATOR_TYPE
    # launcher 值域校验：非法值会让 API 发现实现落入 nomad 兜底（client=nil），
    # 运行时 GetNodes 必 panic——提前在部署期报错
    case "$ORCHESTRATOR_TYPE" in
        systemd|k8s|nomad) ;;
        *) error "未知 ORCHESTRATOR_TYPE：${ORCHESTRATOR_TYPE}（支持 systemd/k8s/nomad）" ;;
    esac
    # 组合校验：k8s 部署下 nomad 发现会让 API 落入 nil Nomad 客户端且 template-manager 不渲染；
    # nomad 部署下 k8s 发现无 in-cluster 环境（systemd 则由 api job 注入 ORCHESTRATOR_STATIC_NODES，合法）
    case "$DEPLOY_TYPE:$ORCHESTRATOR_TYPE" in
        k8s:systemd|k8s:k8s|nomad:nomad|nomad:systemd) ;;
        *) error "DEPLOY_TYPE=${DEPLOY_TYPE} 与 ORCHESTRATOR_TYPE=${ORCHESTRATOR_TYPE} 组合无效（k8s 部署支持 systemd/k8s，nomad 部署支持 nomad/systemd）" ;;
    esac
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
    # systemd 模式静态清单：k8s 注入 helm 静态 Endpoints，nomad 注入 api job ORCHESTRATOR_STATIC_NODES；
    # 空清单部署会静默成功但 API 无节点可调度——提前告警
    if [ "$ORCHESTRATOR_TYPE" = "systemd" ]; then
        export ORCHESTRATOR_STATIC_NODES=${ORCHESTRATOR_STATIC_NODES:-}
        if [ -z "$ORCHESTRATOR_STATIC_NODES" ]; then
            warn "ORCHESTRATOR_STATIC_NODES 未配置：API 静态发现按空清单运行，请在 .env 配置后重跑 deploy"
        fi
    fi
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
# 构建 bin 目录下的 *.Dockerfile 并推送到 Harbor
build_and_push_dockerfiles() {
    local push_images="${1:-true}"
    local filter="${2:-}"
    cd "$BIN_DIR"
    local dockerfile name tag
    for dockerfile in *.Dockerfile; do
        # 无 Dockerfile 时 glob 返回字面量，跳过
        [ -e "$dockerfile" ] || continue
        name="${dockerfile%.Dockerfile}"
        # 如果指定了镜像过滤，只构建匹配的镜像
        if [ -n "$filter" ] && [[ ",${filter}," != *,${name},* ]]; then
            continue
        fi
        # K8S 模式下 orchestrator 由节点 systemd 服务承载，不再需要容器镜像
        if [ "$DEPLOY_TYPE" = "k8s" ] && [ "${ORCHESTRATOR_TYPE:-k8s}" = "systemd" ] && [ "$name" = "orchestrator" ]; then
            step "orchestrator 由 systemd 承载，跳过镜像构建"
            continue
        fi
        tag="${REGISTRY_URL}/${name,,}"
        step "检查镜像 $tag 是否存在"
        if $DOCKER_CMD image inspect "$name" >/dev/null 2>&1; then
            $DOCKER_CMD tag "$name" "$tag"
            step "镜像 $name 已存在，跳过构建"
        elif $DOCKER_CMD image inspect "$tag" >/dev/null 2>&1; then
            step "镜像 $tag 已存在，跳过构建"
        else
            step "构建镜像 $tag"
            $DOCKER_CMD build --pull=false -t "$tag" -f "$dockerfile" .
        fi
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
render_helm_values() {
    info "rendering helm values.yaml ..."
    envsubst < "$SCRIPT_DIR/helm/values-template.yaml" > "$SCRIPT_DIR/helm/values.yaml"
    # 删除未启用的可选组件模板
    rm -f "$SCRIPT_DIR/helm/templates/clickhouse.yaml" \
          "$SCRIPT_DIR/helm/templates/logs-collector.yaml" \
          "$SCRIPT_DIR/helm/templates/otel-collector.yaml" \
          "$SCRIPT_DIR/helm/templates/loki.yaml"
}

install_helm_chart() {
    info "installing with helm ..."
    if helm status e2b-api -n e2b >/dev/null 2>&1; then
        info "release e2b-api 已存在，执行 helm upgrade ..."
        helm upgrade e2b-api "$SCRIPT_DIR/helm" -n e2b
    else
        helm install e2b-api "$SCRIPT_DIR/helm" --create-namespace -n e2b
    fi
}

# webhook 的 Deployment/Service/MutatingWebhookConfiguration 已由 helm 模板安装（受 .Values.webhook.enabled 控制）
# 此函数仅当 ENABLE_WEBHOOK=true 时负责:
#   1) 生成自签 TLS 证书并创建 Secret
#   2) 注入 caBundle 到 MutatingWebhookConfiguration
#   3) 创建 API Key Secret
setup_webhook_certificates() {
    if [ "${ENABLE_WEBHOOK:-false}" != "true" ]; then
        info "ENABLE_WEBHOOK=false, 跳过 e2b-webhook 证书配置"
        # 开关关闭时清理可能遗留的 webhook 资源
        kubectl -n e2b delete secret e2b-webhook-tls --ignore-not-found=true >/dev/null 2>&1 || true
        kubectl -n e2b delete secret e2b-api-key --ignore-not-found=true >/dev/null 2>&1 || true
        kubectl delete mutatingwebhookconfiguration e2b-webhook --ignore-not-found=true >/dev/null 2>&1 || true
        return
    fi

    info "ENABLE_WEBHOOK=true, 开始配置 e2b-webhook 证书 ..."

    local tls_dir webhook_svc webhook_svc_fqdn
    tls_dir="$(mktemp -d)"
    webhook_svc="e2b-webhook.e2b"
    webhook_svc_fqdn="e2b-webhook.e2b.svc"

    # 1. 生成自签 TLS 证书（用于 webhook 服务 HTTPS）
    openssl req -x509 -newkey rsa:2048 -nodes -days 3650 \
        -keyout "$tls_dir/tls.key" \
        -out "$tls_dir/tls.crt" \
        -subj "/CN=${webhook_svc}" \
        -addext "subjectAltName=DNS:${webhook_svc},DNS:${webhook_svc_fqdn},DNS:${webhook_svc_fqdn}.cluster.local" \
        >/dev/null 2>&1

    # 2. 创建 TLS Secret（幂等：先删后建）
    kubectl -n e2b delete secret e2b-webhook-tls --ignore-not-found=true >/dev/null 2>&1 || true
    kubectl -n e2b create secret tls e2b-webhook-tls \
        --cert="$tls_dir/tls.crt" \
        --key="$tls_dir/tls.key" >/dev/null

    # 3. 创建 E2B_API_KEY Secret（如 config.json 存在则注入）
    local api_key=""
    if [ -f /root/.e2b/config.json ]; then
        api_key=$(python3 -c "import json; print(json.load(open('/root/.e2b/config.json')).get('teamApiKey',''))" 2>/dev/null || true)
    fi
    kubectl -n e2b delete secret e2b-api-key --ignore-not-found=true >/dev/null 2>&1 || true
    if [ -n "$api_key" ]; then
        kubectl -n e2b create secret generic e2b-api-key \
            --from-literal=api-key="$api_key" >/dev/null
    fi

    # 4. 注入 caBundle 到 MutatingWebhookConfiguration（从 Secret 读取 tls.crt）
    local ca_bundle
    ca_bundle=$(kubectl -n e2b get secret e2b-webhook-tls -o jsonpath='{.data.tls\.crt}' 2>/dev/null || true)
    if [ -n "$ca_bundle" ]; then
        kubectl patch mutatingwebhookconfiguration e2b-webhook \
            --type='json' \
            -p="[{\"op\":\"replace\",\"path\":\"/webhooks/0/clientConfig/caBundle\",\"value\":\"${ca_bundle}\"},{\"op\":\"replace\",\"path\":\"/webhooks/1/clientConfig/caBundle\",\"value\":\"${ca_bundle}\"}]" \
            >/dev/null
        info "caBundle injected into e2b-webhook"
    else
        warn "failed to read caBundle from secret e2b-webhook-tls"
    fi
    rm -rf "$tls_dir"
}

# 等待所有 Pod 就绪，超时 5 分钟
wait_for_pods() {
    info "waiting for all pods to be running (timeout: 5min)..."
    local timeout=300 start_time current_time elapsed pod_status not_ready
    start_time=$(date +%s)

    while true; do
        current_time=$(date +%s)
        elapsed=$((current_time - start_time))
        if [ "$elapsed" -gt "$timeout" ]; then
            echo "==> ERROR: timeout waiting for pods to be running"
            echo "==> current pod status:"
            kubectl get pods -n e2b || true
            exit 1
        fi

        pod_status=$(kubectl get pods -n e2b --no-headers 2>/dev/null || true)
        if [ -z "$pod_status" ]; then
            echo "----> no pods found yet, waiting..."
            sleep 5
            continue
        fi

        # 统计未就绪 Pod 数量（ready 列 x/y 不相等）
        not_ready=$(echo "$pod_status" | awk '
            NF {
                split($2, ready, "/")
                if (ready[1] != ready[2]) { count++ }
            }
            END { print count+0 }
        ')

        if [ "$not_ready" -eq 0 ]; then
            info "all pods are running!"
            kubectl get pods -n e2b || true
            break
        fi
        echo "----> waiting for pods... ($not_ready not ready, elapsed: ${elapsed}s)"
        sleep 5
    done
}

deploy_k8s() {
    render_helm_values
    # 组件全部关闭（ENABLE_API/ENABLE_EDGE/ENABLE_REDIS/ENABLE_POSTGRES/ENABLE_WEBHOOK 均 false
    # 且 orchestrator 非 DaemonSet 承载）时 helm 不渲染任何工作负载，整步跳过：
    # 不安装 release、不配置 webhook 证书、不等待 pod，避免无谓资源与等待
    if ! helm template e2b-api "$SCRIPT_DIR/helm" 2>/dev/null | grep -qE '^kind: (Deployment|DaemonSet|StatefulSet)$'; then
        info "no workload resources rendered (all components disabled), skipping k8s deploy"
        return 0
    fi
    install_helm_chart
    setup_webhook_certificates
    wait_for_pods
}

# 单独部署 e2b-webhook（不影响其它组件）
# 流程：构建推送镜像 → 仅渲染 e2b-webhook.yaml 模板并 kubectl apply（不执行 helm install/upgrade）
#      → 生成证书并注入 caBundle → 更新 API Key Secret → 等待就绪
deploy_webhook() {
    if [ "${ENABLE_WEBHOOK:-false}" != "true" ]; then
        warn "ENABLE_WEBHOOK=false，跳过 e2b-webhook 部署（请在 .env 中设置 ENABLE_WEBHOOK=true）"
        exit 1
    fi

    info "deploy-webhook mode: 仅部署 e2b-webhook（不通过 helm，避免影响其它 Pod）"

    # 1. 构建并推送 e2b-webhook 镜像
    build_and_push_dockerfiles true "e2b-webhook"

    # 2. 渲染 helm values（供 helm template 渲染模板使用）
    render_helm_values

    # 3. 仅渲染 e2b-webhook.yaml 模板并直接应用，不执行 helm install/upgrade
    local manifest="$SCRIPT_DIR/rendered-e2b-webhook.yaml"
    helm template e2b-api "$SCRIPT_DIR/helm" \
        --show-only templates/e2b-webhook.yaml \
        > "$manifest"
    info "applying e2b-webhook manifest ..."
    kubectl apply -f "$manifest"
    rm -f "$manifest"

    # 4. 生成 TLS 证书、创建 Secret、注入 caBundle 到 MutatingWebhookConfiguration
    setup_webhook_certificates

    # 5. 用当前 config.json 中的 teamApiKey 更新 Secret，并重启 webhook 使其生效
    local api_key
    api_key=$(python3 -c "import json; print(json.load(open('/root/.e2b/config.json')).get('teamApiKey',''))" 2>/dev/null || true)
    if [ -n "$api_key" ]; then
        kubectl -n e2b delete secret e2b-api-key --ignore-not-found=true >/dev/null 2>&1 || true
        kubectl -n e2b create secret generic e2b-api-key \
            --from-literal=api-key="$api_key" >/dev/null
        info "e2b-api-key secret updated"
    fi

    # 6. 等待 webhook 部署就绪
    info "waiting for e2b-webhook deployment to be ready (timeout: 5min)..."
    kubectl rollout status deployment/e2b-webhook -n e2b --timeout=300s || exit 1
    info "e2b-webhook deploy complete!"
}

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
$HARBOR_CERTS_DIR $NODE_ID $GLOG_logtostderr $MOONCAKE_MASTER_ADDR $MOONCAKE_METADATA_SERVER $MOONCAKE_LOCAL_BUFFER_SIZE $MOONCAKE_GLOBAL_SEGMENT_SIZE $MOONCAKE_REPLICA_NUM $MOONCAKE_PROTOCOL $MC_URMA_TRANS_MODE $MOONCAKE_DEVICE_NAME $MC_LOG_ENABLE $MC_LOG_DIR $MC_LOG_LEVEL $MC_STORE_LOCAL_HOT_CACHE_USE_SHM $MC_STORE_LOCAL_HOT_BLOCK_SIZE $MC_STORE_LOCAL_HOT_ADMISSION_THRESHOLD $MC_SLICE_SIZE $MC_WORKERS_PER_CTX $MC_MAX_WR $MC_URMA_BONDING_MULTIPATH_ENABLE $MC_UB_NUMA_AFFINITY_ENABLE
$MOONCAKE_UPLOAD_SIGNING_SECRET $MOONCAKE_UPLOAD_MAX_BYTES
$E2B_VMM_NETNS_EXEC_HELPER
$API_RESOURCES_CPU_COUNT $API_RESOURCES_MEMORY_MB $API_LIMITS_CPU_COUNT $API_LIMITS_MEMORY_MB
$TEMPLATE_MANAGER_RESOURCES_CPU_COUNT $TEMPLATE_MANAGER_RESOURCES_MEMORY_MB $TEMPLATE_MANAGER_LIMITS_CPU_COUNT $TEMPLATE_MANAGER_LIMITS_MEMORY_MB
$COMPRESS_ENABLED $COMPRESS_TYPE $COMPRESS_LEVEL'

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
# 检查 E2B 团队是否已初始化，未初始化则导入默认用户并调整 sandbox 配额
# 容器模式：直接 $DOCKER_CMD exec 进 postgres 容器执行
init_database_container() {
    local pg_container="postgres"
    local pg_user="postgres"
    local pg_db="mydatabase"
    local query="SELECT EXISTS (SELECT 1 FROM teams WHERE name = 'E2B');"

    # --tuples-only 只输出数据行；-q 静默模式；xargs 清理首尾空格
    local result
    result=$($DOCKER_CMD exec "$pg_container" psql -U "$pg_user" -d "$pg_db" -q --tuples-only -c "$query" 2>/dev/null | xargs)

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

# kubelet 重启后，API Server 中的 Ready 状态可能仍是旧值；必须实际探测 exec。
# 只重试无副作用的探测命令，返回可用 Pod 名；日志走 stderr，避免污染返回值。
wait_for_pod_exec() {
    local namespace="$1" selector="$2" container="$3"
    shift 3
    local deadline=$((SECONDS + 300)) remaining request_timeout pod_rows pod=""
    local last_error="No non-terminating Running pod found"

    info "waiting for $selector container $container exec readiness (timeout: 5min)..." >&2
    while [ "$SECONDS" -lt "$deadline" ]; do
        remaining=$((deadline - SECONDS))
        [ "$remaining" -gt 0 ] || break
        request_timeout=$((remaining < 10 ? remaining : 10))
        if pod_rows=$(timeout --kill-after=1s "${request_timeout}s" kubectl --request-timeout="${request_timeout}s" \
            get pods -n "$namespace" -l "$selector" --field-selector=status.phase=Running \
            -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.metadata.deletionTimestamp}{"\n"}{end}' 2>&1); then
            # 每次重新选择，跳过 Terminating Pod；保留所有行供 awk 消费，避免管道 SIGPIPE。
            pod=$(printf '%s\n' "$pod_rows" | awk -F '\t' 'NF == 2 && $2 == "" && !found { print $1; found=1 }')
            if [ -n "$pod" ]; then
                remaining=$((deadline - SECONDS))
                [ "$remaining" -gt 0 ] || break
                request_timeout=$((remaining < 10 ? remaining : 10))
                if last_error=$(timeout --kill-after=1s "${request_timeout}s" kubectl --request-timeout="${request_timeout}s" \
                    exec -n "$namespace" "$pod" -c "$container" -- "$@" 2>&1); then
                    printf '%s\n' "$pod"
                    return 0
                fi
                last_error="${last_error:-Exec probe failed or timed out for pod $pod}"
            else
                last_error="No non-terminating Running pod found for $selector"
            fi
        else
            last_error="${pod_rows:-Pod listing failed or timed out}"
        fi

        # 权限错误不会随 kubelet 恢复而消失，直接保留原因并失败。
        case "$last_error" in
            *Forbidden*|*Unauthorized*|*"You must be logged in"*)
                echo "ERROR: Cannot probe $selector container $container: $last_error" >&2
                return 1
                ;;
        esac
        remaining=$((deadline - SECONDS))
        [ "$remaining" -gt 0 ] || break
        sleep "$((remaining < 2 ? remaining : 2))"
    done

    echo "ERROR: Timed out waiting for $selector container $container exec readiness in namespace $namespace (last pod: ${pod:-none}): $last_error" >&2
    return 1
}

# K8S Pod 模式：通过 kubectl exec 初始化
init_database_k8s() {
    local NAMESPACE="e2b"
    local PG_USER="postgres"
    local PG_DB="mydatabase"
    local SCRIPT_DIR="/root/.e2b"
    local SEED_DB="/opt/e2b-infra/bin/seed-db"
    local POSTGRES_PASSWORD="local"
    local PG_POD API_POD query result database_exists teams_table_exists team_id token api_key

    # 实际验证 kubelet exec 通道和 PostgreSQL 服务，不能只依赖 Pod Ready。
    PG_POD=$(wait_for_pod_exec "$NAMESPACE" app=postgres postgres \
        pg_isready -U "$PG_USER" -d postgres -t 2) || return 1
    info "Postgres pod: $PG_POD"

    # 1. 先检查数据库是否存在，避免用忽略所有错误的 CREATE 掩盖连接/权限失败。
    if ! database_exists=$(kubectl exec -n "$NAMESPACE" "$PG_POD" -c postgres -- \
        psql -X -v ON_ERROR_STOP=1 -U "$PG_USER" -d postgres -qAt \
        -c "SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = '$PG_DB');"); then
        echo "ERROR: Failed to check database $PG_DB" >&2
        return 1
    fi
    case "$database_exists" in
        t) ;;
        f)
            info "Creating database $PG_DB..."
            kubectl exec -n "$NAMESPACE" "$PG_POD" -c postgres -- \
                psql -X -v ON_ERROR_STOP=1 -U "$PG_USER" -d postgres -c "CREATE DATABASE $PG_DB;" || return 1
            ;;
        *) echo "ERROR: Unexpected database existence result: $database_exists" >&2; return 1 ;;
    esac

    # 2. 表尚未创建也属于未初始化；先检查表，避免空库查询直接失败。
    if ! teams_table_exists=$(kubectl exec -n "$NAMESPACE" "$PG_POD" -c postgres -- \
        psql -X -v ON_ERROR_STOP=1 -U "$PG_USER" -d "$PG_DB" -qAt \
        -c "SELECT to_regclass('public.teams') IS NOT NULL;"); then
        echo "ERROR: Failed to check E2B database schema" >&2
        return 1
    fi
    result=f
    case "$teams_table_exists" in
        t)
            query="SELECT EXISTS (SELECT 1 FROM public.teams WHERE name = 'E2B');"
            if ! result=$(kubectl exec -n "$NAMESPACE" "$PG_POD" -c postgres -- \
                psql -X -v ON_ERROR_STOP=1 -U "$PG_USER" -d "$PG_DB" -qAt -c "$query"); then
                echo "ERROR: Failed to check E2B database initialization" >&2
                return 1
            fi
            ;;
        f) info "E2B database schema is not initialized; continuing after API migrations." ;;
        *) echo "ERROR: Unexpected teams table existence result: $teams_table_exists" >&2; return 1 ;;
    esac
    case "$result" in
        t) info "E2B team already exists, skipping."; return 0 ;;
        f) ;;
        *) echo "ERROR: Unexpected E2B initialization result: $result" >&2; return 1 ;;
    esac

    # 3. API 的 db-migrator init 容器先完成迁移；复制前单独验证业务容器的 exec 通道。
    API_POD=$(wait_for_pod_exec "$NAMESPACE" app=api api /bin/sh -c ':') || return 1
    info "API pod: $API_POD"

    # 4. 复制 seed-db 到 pod
    info "Copying seed-db to api pod..."
    kubectl cp "$SEED_DB" "$NAMESPACE/$API_POD:/tmp/seed-db" -c api
    kubectl exec -n "$NAMESPACE" "$API_POD" -c api -- chmod +x /tmp/seed-db

    # 5. 在 pod 内运行 seed-db（使用 K8s 内部 DNS，无需 port-forward）
    info "Running seed-db inside api pod..."
    mkdir -p "$SCRIPT_DIR"

    # 关键：用 here-string <<< 传递交互输入，避免管道子 shell 污染
    kubectl exec -i -n "$NAMESPACE" "$API_POD" -c api -- \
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

    cat > "$SCRIPT_DIR/config.json" <<EOF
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
    kubectl exec -n "$NAMESPACE" "$PG_POD" -c postgres -- \
        psql -U "$PG_USER" -d "$PG_DB" -c "UPDATE tiers SET max_length_hours = 10000 WHERE id = 'base_v1';"
    kubectl exec -n "$NAMESPACE" "$PG_POD" -c postgres -- \
        psql -U "$PG_USER" -d "$PG_DB" -c "UPDATE tiers SET concurrent_instances = 10000 WHERE id = 'base_v1';"
    kubectl exec -n "$NAMESPACE" "$PG_POD" -c postgres -- \
        psql -U "$PG_USER" -d "$PG_DB" -c "UPDATE tiers SET max_vcpu = 32, max_ram_mb = 32768 WHERE id = 'base_v1';"

    info "Initialization complete!"
}

# 根据 DEPLOY_TYPE 或 --db-mode 参数选择初始化方式
init_database() {
    # k8s 模式下 api 组件关闭（ENABLE_API=false）时没有 api pod 消费 api key/tiers，无需初始化
    if [ "$DEPLOY_TYPE" = "k8s" ] && [ "${ENABLE_API:-true}" != "true" ]; then
        warn "ENABLE_API=false，不部署 api pod，跳过数据库初始化"
        return 0
    fi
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
            info "webhook restarted with new API key"
        fi
    fi

    info "E2B Local deploy complete!"
}

main "$@"
