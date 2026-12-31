#!/usr/bin/env bash
# Shared worker package validation. Safe to source on the controller or worker.
validate_worker_rpms() {
    local directory="$1" expected_arch="${2:-}" file name arch
    local kasandbox=0 infra=0 infra_file="" fc_file=""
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
            e2b-infra|e2b-infra-android) infra=$((infra + 1)); WORKER_INFRA_VARIANT="$name"; infra_file="$file" ;;
            firecracker-1.14) fc_file="$file" ;;
        esac
        WORKER_RPMS+=("$file")
    done
    if [ "$kasandbox" -ne 1 ] || [ "$infra" -ne 1 ]; then
        echo "须提供且仅提供一个 KASandbox RPM 和一个 e2b-infra RPM（或 android 变体）: $directory" >&2
        return 1
    fi
    # Since 2026.30-79 e2b-infra requires this package instead of shipping Firecracker, and rpm -Uvh downloads nothing.
    if rpm -qp --requires "$infra_file" | grep -E '^(firecracker-1\.14|/fc-versions/)' >/dev/null; then
        if [ -z "$fc_file" ]; then
            echo "e2b-infra 不再自带 Firecracker，还须提供 firecracker-1.14 RPM: $directory" >&2
            return 1
        fi
        # Up to 2026.30-80 the dependency is the bare package name, later the file under /fc-versions.
        # Builds before 1.14.4-7 install elsewhere and no sandbox would start.
        if ! rpm -qp --list "$fc_file" | grep '^/fc-versions/' >/dev/null; then
            echo "firecracker-1.14 版本过旧，未安装到 /fc-versions，须为 1.14.4-7 或更新: $fc_file" >&2
            return 1
        fi
    fi
}
