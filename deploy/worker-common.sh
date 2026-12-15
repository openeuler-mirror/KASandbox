#!/usr/bin/env bash
# Shared worker package validation. Safe to source on the controller or worker.
validate_worker_rpms() {
    local directory="$1" expected_arch="${2:-}" file name arch
    local kasandbox=0 infra=0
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
            e2b-infra|e2b-infra-android) infra=$((infra + 1)); WORKER_INFRA_VARIANT="$name" ;;
        esac
        WORKER_RPMS+=("$file")
    done
    if [ "$kasandbox" -ne 1 ] || [ "$infra" -ne 1 ]; then
        echo "须提供且仅提供一个 KASandbox RPM 和一个 e2b-infra RPM（或 android 变体）: $directory" >&2
        return 1
    fi
}
