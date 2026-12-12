#!/usr/bin/env bash
# Shared worker package validation. Safe to source on the controller or worker.
validate_worker_rpms() {
    local directory="$1" expected_arch="${2:-}" file name arch
    local kasandbox=0
    WORKER_RPMS=()
    WORKER_INFRA_VARIANT=""
    for file in "$directory"/*.rpm; do
        [ -f "$file" ] || continue
        name=$(rpm -qp --qf '%{NAME}' "$file") || return 1
        arch=$(rpm -qp --qf '%{ARCH}' "$file") || return 1
        if [ -n "$expected_arch" ] && [ "$arch" != "$expected_arch" ] && [ "$arch" != noarch ]; then
            echo "RPM 架构不匹配: $file ($arch != $expected_arch)" >&2
            return 1
        fi
        case "$name" in
            KASandbox) kasandbox=$((kasandbox + 1)) ;;
            # e2b-infra RPM 已不再需要（KASandbox RPM 自包含 bin/ 与部署脚本）；
            # 仅为兼容仍残留旧包的目录保留识别，android 变体的 bin/ 同步依赖此标记
            e2b-infra|e2b-infra-android) WORKER_INFRA_VARIANT="$name" ;;
        esac
        WORKER_RPMS+=("$file")
    done
    if [ "$kasandbox" -ne 1 ]; then
        echo "须提供且仅提供一个 KASandbox RPM（worker 部署不再需要 e2b-infra RPM）: $directory" >&2
        return 1
    fi
}
