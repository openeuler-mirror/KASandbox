#!/usr/bin/env bash
# Shared by k8s-deploy.sh and deploy-worker.sh. No host changes when sourced.
E2B_CNI_DEFAULT_SUBNET=10.240.0.0/22

# Print the inclusive IPv4 address range; reject host bits and malformed CIDRs.
e2b_cni_subnet_range() {
    local cidr="$1" prefix address mask octet
    local -a octets
    if [[ ! "$cidr" =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}/[0-9]{1,2}$ ]]; then
        echo "无效的 CNI IPv4 子网: $cidr" >&2
        return 1
    fi
    prefix="${cidr#*/}"
    if [[ "$prefix" != "$((10#$prefix))" ]]; then
        echo "无效的 CNI IPv4 子网: $cidr" >&2
        return 1
    fi
    prefix=$((10#$prefix))
    if ((prefix < 1 || prefix > 30)); then
        echo "CNI 子网前缀须为 1–30: $cidr" >&2
        return 1
    fi
    IFS=. read -r -a octets <<< "${cidr%/*}"
    address=0
    for octet in "${octets[@]}"; do
        if ((10#$octet > 255)) || [[ "$octet" != "$((10#$octet))" ]]; then
            echo "无效的 CNI IPv4 子网: $cidr" >&2
            return 1
        fi
        address=$(((address << 8) | 10#$octet))
    done
    mask=$(((0xffffffff << (32 - prefix)) & 0xffffffff))
    if (((address & mask) != address)); then
        echo "CNI 子网须填写网络地址（不能包含主机位）: $cidr" >&2
        return 1
    fi
    printf '%s %s\n' "$address" "$((address | (0xffffffff ^ mask)))"
}

# Check all planned node subnets against one another and E2B native networks.
# Pod/Service CIDRs and the host network still need to be checked by the operator.
e2b_cni_validate_subnets() {
    local subnet reserved range start end other_start other_end i
    local -a starts=() ends=() names=()
    local -a native=("${SANDBOXES_HOST_NETWORK_CIDR:-10.11.0.0/16}"
                     "${SANDBOXES_VRT_NETWORK_CIDR:-10.12.0.0/16}")
    for reserved in "${native[@]}"; do
        range=$(e2b_cni_subnet_range "$reserved") || return 1
        read -r start end <<< "$range"
        starts+=("$start"); ends+=("$end"); names+=("$reserved")
    done
    for subnet in "$@"; do
        range=$(e2b_cni_subnet_range "$subnet") || return 1
        read -r start end <<< "$range"
        for i in "${!starts[@]}"; do
            other_start="${starts[$i]}"; other_end="${ends[$i]}"
            if ((start <= other_end && other_start <= end)); then
                echo "CNI 子网 $subnet 与 ${names[$i]} 重叠，请重新规划" >&2
                return 1
            fi
        done
        starts+=("$start"); ends+=("$end"); names+=("$subnet")
    done
}

configure_e2b_cni() {
    local conf_dir="$1" file tmp
    local subnet="${E2B_CNI_SUBNET:-$E2B_CNI_DEFAULT_SUBNET}"
    # Preserve any user-supplied network, including non-default filenames.
    for file in "$conf_dir"/*.conflist "$conf_dir"/*.conf "$conf_dir"/*.json; do
        if [ -f "$file" ]; then
            # 空文件多为写入中断的残留（历史非原子写入或误建），cri-multiplex 加载会失败：
            # 显式报错而非静默保留，避免部署"成功"后沙箱创建持续失败
            if [ ! -s "$file" ]; then
                echo "CNI 配置为空文件（疑似写入中断残留）: $file，请删除后重跑以重新生成" >&2
                return 1
            fi
            echo "CNI 配置已存在，保留: $file（E2B_CNI_SUBNET 仅首次生成时生效）"
            return 0
        fi
    done
    if [ -z "${E2B_CNI_SUBNET:-}" ]; then
        # 回落默认子网仅适合单节点；多节点逐机部署时各节点必须显式指定不同子网，
        # 否则 e2b0 网关与 host-local 地址池跨节点冲突（issue #20）
        echo "警告: 未设置 E2B_CNI_SUBNET，回落默认子网 $E2B_CNI_DEFAULT_SUBNET（多节点逐机部署时各节点须显式指定互不重叠的子网）" >&2
    fi
    e2b_cni_validate_subnets "$subnet" || return 1
    mkdir -p "$conf_dir" || return 1
    # 清理历史运行中断可能遗留的隐藏临时文件
    rm -f "$conf_dir"/.e2b-bridge.?????? 2>/dev/null || true
    # 原子写入：先写隐藏临时文件再 mv 覆盖，避免写入中断（Ctrl-C/断连/掉电/磁盘满）留下半截 conflist
    tmp="$(mktemp "$conf_dir/.e2b-bridge.XXXXXX")" || return 1
    cat > "$tmp" <<EOF || { rm -f "$tmp"; return 1; }
{
  "cniVersion": "1.0.0",
  "name": "e2b-bridge",
  "plugins": [
    {
      "type": "bridge",
      "bridge": "e2b0",
      "isGateway": true,
      "ipMasq": true,
      "hairpinMode": true,
      "ipam": {
        "type": "host-local",
        "ranges": [[{ "subnet": "$subnet" }]],
        "routes": [{ "dst": "0.0.0.0/0" }],
        "dataDir": "/var/lib/e2b/cni/networks"
      }
    }
  ]
}
EOF
    mv -f "$tmp" "$conf_dir/e2b-bridge.conflist" || { rm -f "$tmp"; return 1; }
    chmod 644 "$conf_dir/e2b-bridge.conflist" || true
    echo "已生成 CNI 配置: $conf_dir/e2b-bridge.conflist (subnet=$subnet)"
}
