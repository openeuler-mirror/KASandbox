#!/usr/bin/env bash

set -euo pipefail
cd "$(dirname "$(readlink -f "$0")")"  # 切到脚本所在目录，使 source .env 与 ./bin/* 不受调用方 cwd 影响
source .env
case "${E2B_USE_HUGE_PAGES:-}" in
    ""|true|false) ;;
    *) echo "E2B_USE_HUGE_PAGES 只能留空或设为 true/false，当前为 ${E2B_USE_HUGE_PAGES}" >&2; exit 2 ;;
esac
# Set timestamp format
PS4='[\D{%Y-%m-%d %H:%M:%S}] '
# Enable command tracing
set -x

# Add cache disk for orchestrator and swapfile
# Step 2: Create the mount point
sudo mkdir -p $ORCHESTRATOR_DIR/sandbox
sudo mkdir -p $ORCHESTRATOR_DIR/template
sudo mkdir -p $ORCHESTRATOR_DIR/build
if [ "$DEPLOY_MODE" = "nomad" ]; then

    # 定义swap文件路径（仅定义一次，避免冗余）
    SWAPFILE="/swapfile"
    SWAP_SIZE="1G"

    # 1. 检查swap文件是否已存在
    if [ ! -e "$SWAPFILE" ]; then
        echo "开始创建 $SWAP_SIZE 大小的swap文件：$SWAPFILE"
        
        # 创建swap文件（fallocate失败时，降级使用dd命令，兼容更多系统）
        if ! fallocate -l "$SWAP_SIZE" "$SWAPFILE"; then
            echo "fallocate命令失败"
        fi

        # 设置swap文件权限（必须600，否则mkswap会警告）
        chmod 600 "$SWAPFILE"
        
        # 格式化swap文件
        if !  mkswap "$SWAPFILE"; then
            echo "错误：格式化swap文件失败！"
            rm -f "$SWAPFILE"  # 清理失败的文件
            exit 1
        fi

        # 启用swap文件
        if ! swapon "$SWAPFILE"; then
            echo "错误：启用swap文件失败！"
            rm -f "$SWAPFILE"  # 清理失败的文件
            exit 1
        fi

        echo "✅ swap文件创建并启用成功！"
    else
        echo "ℹ️ Swapfile $SWAPFILE 已存在，跳过创建步骤。"
    fi

    # 2. 设置swap永久生效（避免重复写入fstab）
    echo "检查swap配置是否已写入/etc/fstab..."
    if ! grep -q "^$SWAPFILE\s\+none\s\+swap\s\+sw\s\+0\s\+0$" /etc/fstab; then
        echo "$SWAPFILE none swap sw 0 0" | tee -a /etc/fstab >/dev/null
        echo "✅ swap配置已写入/etc/fstab，重启后自动生效。"
    else
        echo "ℹ️ swap配置已存在于/etc/fstab，无需重复写入。"
    fi

    # 3. 验证swap状态（可选，输出当前swap信息）
    echo -e "\n当前swap状态："
    swapon --show
    echo -e "\n内存+swap总览："
    free -h

    # Set swap settings
    sudo sysctl vm.swappiness=10
    sudo sysctl vm.vfs_cache_pressure=50
fi


# Add tmpfs for snapshotting
# TODO: Parametrize this
sudo mkdir -p /mnt/snapshot-cache
mountpoint -q /mnt/snapshot-cache || sudo mount -t tmpfs -o size=65G tmpfs /mnt/snapshot-cache

ulimit -n 1048576
export GOMAXPROCS='nproc'

# Increase the maximum number of socket connections
sysctl -w net.core.somaxconn=65535

# Increase the maximum number of backlogged connections
sysctl -w net.core.netdev_max_backlog=65535

# Increase maximum number of TCP sockets
sysctl -w net.ipv4.tcp_max_syn_backlog=65535

# Increase the maximum number of memory map areas
sysctl -w vm.max_map_count=1048576

# Sandbox traffic is forwarded by the host (veth -> uplink with MASQUERADE),
# and new sandbox network namespaces copy the host's IPv4 forwarding value
# when they are created, so host forwarding must stay on. Docker or KubeKey
# usually turn it on, but a baseline /etc/sysctl.conf setting
# net.ipv4.ip_forward=0 is reapplied on reboot and by `sysctl -p` or
# `sysctl --system` (e.g. run by package scriptlets). Set the runtime value
# and warn about such a baseline; this does not survive a later replay, and
# the file belongs to the host's security baseline, so it is not edited.
sysctl -w net.ipv4.ip_forward=1
if grep -sE '^\s*net\.ipv4\.ip_forward\s*=' /etc/sysctl.conf | tail -n 1 | grep -qE '=\s*0'; then
    cat >&2 <<'EOW'
==================================================================
[E2B WARNING] /etc/sysctl.conf sets net.ipv4.ip_forward = 0
  Forwarding has been turned on for now, but a reboot, 'sysctl -p'
  or 'sysctl --system' turns it off again. Running sandboxes then
  lose outbound network, and sandboxes on network slots created
  after that fail to start (envd init timeout).
  Change that line to net.ipv4.ip_forward = 1, or accept this risk.
==================================================================
EOW
fi

echo "Disabling inotify for NBD devices"
# https://lore.kernel.org/lkml/20220422054224.19527-1-matthew.ruffell@canonical.com/
cat <<EOH >/etc/udev/rules.d/97-nbd-device.rules
# Disable inotify watching of change events for NBD devices
ACTION=="add|change", KERNEL=="nbd*", OPTIONS:="nowatch"
EOH

# Skip the blkid probe on NBD devices: nothing uses their /dev/disk/by-* links,
# and the extra reads slow down concurrent sandbox starts. The file must sort
# before 60-persistent-storage.rules.
cat <<EOH >/etc/udev/rules.d/59-e2b-nbd-noprobe.rules
SUBSYSTEM=="block", KERNEL=="nbd*", ENV{UDEV_DISABLE_PERSISTENT_STORAGE_RULES_FLAG}="1"
EOH

sudo udevadm control --reload-rules
sudo udevadm trigger

# ---- Linux 4.19 hosts (e.g. openEuler 20.03, Kylin V10) ----
case "$(uname -r)" in
4.19|4.19.*)
    # Neighbor (ARP/NDP) table limits. The table is shared by every network
    # namespace on the host and the kernel default gc_thresh3 is 1024; a
    # 1000-sandbox test hit "neighbor table overflow" at about 500 sandboxes,
    # seen as random network failures. These values leave headroom for that
    # scale; they are not derived from an exact per-sandbox entry count.
    cat <<'EOF' >/etc/sysctl.d/99-e2b-neigh.conf
# e2b: raise neighbor-table limits for thousands of sandbox veth/tap devices
net.ipv4.neigh.default.gc_thresh1 = 8192
net.ipv4.neigh.default.gc_thresh2 = 16384
net.ipv4.neigh.default.gc_thresh3 = 32768
net.ipv6.neigh.default.gc_thresh1 = 8192
net.ipv6.neigh.default.gc_thresh2 = 16384
net.ipv6.neigh.default.gc_thresh3 = 32768
EOF
    # -e: hosts booted with ipv6.disable=1 have no ipv6 keys.
    sysctl -e -p /etc/sysctl.d/99-e2b-neigh.conf
    # /etc/sysctl.conf is applied after /etc/sysctl.d both at boot and by
    # `sysctl --system`, so limits set there (KubeKey writes 512/2048/4096)
    # win again after a reboot. Warn when the last value set there for any of
    # them is lower than ours, instead of editing the host's baseline.
    if awk -F= '
        /^[ \t]*net\.ipv[46]\.neigh\.default\.gc_thresh[123][ \t]*=/ {
            key = $1; val = $2; gsub(/[ \t]/, "", key); gsub(/[ \t]/, "", val); last[key] = val
        }
        END {
            want[1] = 8192; want[2] = 16384; want[3] = 32768
            for (k in last) if (last[k] + 0 < want[substr(k, length(k))]) exit 0
            exit 1
        }' /etc/sysctl.conf 2>/dev/null; then
        cat >&2 <<'EOW'
[E2B WARNING] /etc/sysctl.conf sets neighbor-table gc_thresh values below
  8192/16384/32768. It is applied after /etc/sysctl.d, so after a reboot or
  'sysctl --system' its values replace /etc/sysctl.d/99-e2b-neigh.conf.
  Raise them in /etc/sysctl.conf, or accept the lower limits.
EOW
    fi

    # Keep NetworkManager away from the orchestrator's veth/tap devices.
    # NetworkManager (observed with 1.26.2) took over a veth the moment it was
    # moved into the host namespace, before it had an address, and flushed the
    # address and prefix route the orchestrator added next; at 1000 sandboxes
    # more than 85% of slot creations failed. "+=" appends to unmanaged-devices
    # set by other configuration files instead of replacing it. The file is
    # written whenever NetworkManager is installed, so it also applies when
    # NetworkManager is started after this script ran. Only a running
    # NetworkManager reloads its configuration; it is not restarted.
    if [ -d /etc/NetworkManager ]; then
        mkdir -p /etc/NetworkManager/conf.d
        cat <<'EOF' >/etc/NetworkManager/conf.d/99-e2b-unmanaged.conf
[keyfile]
unmanaged-devices+=interface-name:veth-*;interface-name:tap*
EOF
        if systemctl is-active --quiet NetworkManager 2>/dev/null; then
            nmcli general reload conf \
                || echo "WARN: nmcli reload failed; the configuration applies on the next NetworkManager reload"
        fi
    else
        echo "NetworkManager not installed, skip unmanaged-devices config"
    fi
    ;;
esac

# Load the nbd module with 4096 devices
sudo modprobe nbd nbds_max=4096 pre_defined_connections=4

# 配置 nbd 模块开机自动加载
echo "nbd" > /etc/modules-load.d/nbd.conf
echo "options nbd nbds_max=4096 pre_defined_connections=4" > /etc/modprobe.d/nbd.conf

# Create the directory for the fc mounts
mkdir -p /fc-vm

# Download envd buckets
envd_dir="/fc-envd"
mkdir -p $envd_dir

# 幂等拷贝：内容一致则跳过（避免覆盖运行中进程正在使用的二进制，也避免无意义写系统目录）
if [ -f "${envd_dir}/envd" ] && cmp -s ./bin/envd "${envd_dir}/envd"; then
    echo "envd 已存在且内容一致，跳过拷贝"
else
    cp ./bin/envd "${envd_dir}/."
    chmod -R 755 $envd_dir
fi
ls -lh $envd_dir
du -h "${envd_dir}/envd"



# Download kernels
kernels_dir="/fc-kernels"
mkdir -p ${kernels_dir}/vmlinux-6.1.158/
# 幂等拷贝：内容一致则跳过
if [ -f "${kernels_dir}/vmlinux-6.1.158/vmlinux.bin" ] && cmp -s ./bin/vmlinux.bin "${kernels_dir}/vmlinux-6.1.158/vmlinux.bin"; then
    echo "vmlinux.bin 已存在且内容一致，跳过拷贝"
else
    cp ./bin/vmlinux.bin "${kernels_dir}/vmlinux-6.1.158/"
    chmod -R 755 $kernels_dir
fi
ls -lh $kernels_dir

# StratoVirt Linux 沙箱使用 virt 机型和 PCI 设备，需要带 PCI/PL011 的内核（构建方式见 stratovirt/resources）。
# 它与上面 Firecracker 使用的原版 microvm 内核同名同版本，但放在独立目录，互不影响。
stratovirt_kernels_dir="/stratovirt-kernels"
if [ -f ./bin/vmlinux-stratovirt.bin ]; then
    mkdir -p ${stratovirt_kernels_dir}/vmlinux-6.1.158/
    # 幂等拷贝：内容一致则跳过
    if [ -f "${stratovirt_kernels_dir}/vmlinux-6.1.158/vmlinux.bin" ] && cmp -s ./bin/vmlinux-stratovirt.bin "${stratovirt_kernels_dir}/vmlinux-6.1.158/vmlinux.bin"; then
        echo "StratoVirt vmlinux.bin 已存在且内容一致，跳过拷贝"
    else
        cp ./bin/vmlinux-stratovirt.bin "${stratovirt_kernels_dir}/vmlinux-6.1.158/vmlinux.bin"
        chmod -R 755 $stratovirt_kernels_dir
    fi
    ls -lh $stratovirt_kernels_dir
else
    echo "未找到 ./bin/vmlinux-stratovirt.bin，跳过 StratoVirt Linux 内核安装"
fi

# Firecracker：orchestrator 默认版本在 /fc-versions/<版本>/<架构>/firecracker，由 firecracker-1.14 包安装
# （2026.30-79 以前的 e2b-infra 自带），bin/firecracker 是指向它的链接。
# 版本号取自 bin/firecracker 本身；包里已有该版本时不动，较旧的包没有时才补放到 /fc-versions/<版本>/。
fc_versions_dir="/fc-versions"
mkdir -p $fc_versions_dir
cd /opt/e2b-infra
fc_version=$(bin/firecracker --version 2>/dev/null | awk 'NR==1 && $1=="Firecracker" {print $2}')
case "$(uname -m)" in
    x86_64) fc_arch=amd64 ;;
    aarch64) fc_arch=arm64 ;;
    *) fc_arch=unknown ;;
esac
if [ -z "$fc_version" ]; then
    echo "WARNING: 无法读取 bin/firecracker 的版本，跳过 /fc-versions 安装"
elif [ -f "${fc_versions_dir}/${fc_version}/${fc_arch}/firecracker" ]; then
    echo "firecracker ${fc_version} 已由 RPM 包安装，跳过拷贝"
elif [ -f "${fc_versions_dir}/${fc_version}/firecracker" ] && cmp -s bin/firecracker "${fc_versions_dir}/${fc_version}/firecracker"; then
    echo "firecracker ${fc_version} 已存在且内容一致，跳过拷贝"
else
    mkdir -p "${fc_versions_dir}/${fc_version}"
    cp bin/firecracker "${fc_versions_dir}/${fc_version}/firecracker"
    chmod 755 "${fc_versions_dir}/${fc_version}" "${fc_versions_dir}/${fc_version}/firecracker"
fi
ls -lh $fc_versions_dir

# Install StratoVirt versions (align with /fc-versions layout)
STRATOVIRT_VERSION=1.13.1
stratovirt_versions_dir="/stratovirt-versions"
if [ -f /usr/bin/stratovirt ]; then
    mkdir -p "${stratovirt_versions_dir}/v${STRATOVIRT_VERSION}"
    # 幂等拷贝：内容一致则跳过
    if [ -f "${stratovirt_versions_dir}/v${STRATOVIRT_VERSION}/stratovirt" ] && cmp -s /usr/bin/stratovirt "${stratovirt_versions_dir}/v${STRATOVIRT_VERSION}/stratovirt"; then
        echo "stratovirt 已存在且内容一致，跳过拷贝"
    else
        cp /usr/bin/stratovirt "${stratovirt_versions_dir}/v${STRATOVIRT_VERSION}/stratovirt"
        chmod +x "${stratovirt_versions_dir}/v${STRATOVIRT_VERSION}/stratovirt"
        chmod -R 755 "${stratovirt_versions_dir}/v${STRATOVIRT_VERSION}"
    fi
    ls -lh "$stratovirt_versions_dir"
else
    echo "未找到 /usr/bin/stratovirt，跳过 StratoVirt 二进制安装"
fi

# E2B_USE_HUGE_PAGES=false 时沙箱不用大页，跳过下面整段大页配置。段内有 heredoc
# 结束标记必须顶格，所以没有缩进。
if [ "${E2B_USE_HUGE_PAGES:-}" = "false" ]; then
    echo "[hugepages] E2B_USE_HUGE_PAGES=false，跳过大页预留"
    if { [ -r /proc/sys/vm/nr_hugepages ] && [ "$(cat /proc/sys/vm/nr_hugepages)" != "0" ]; } || systemctl is-enabled --quiet e2b-hugepages.service 2>/dev/null; then
        echo "[hugepages] 本机还保留着之前的大页配置，脚本不会清理。确认没有其他程序使用大页后，可手动执行：" >&2
        echo "  systemctl disable e2b-hugepages.service; umount /mnt/hugepages; 删除 /etc/fstab 中的 hugetlbfs 行;" >&2
        echo "  echo 0 > /proc/sys/vm/nr_overcommit_hugepages; echo 0 > /proc/sys/vm/nr_hugepages" >&2
    fi
else

# Set up huge pages
# We are not enabling Transparent Huge Pages for now, as they are not swappable and may result in slowdowns + we are not using swap right now.
# The THP are by default set to madvise
# We are allocating the hugepages at the start when the memory is not fragmented yet
echo "[Setting up huge pages]"
sudo mkdir -p /mnt/hugepages
mountpoint -q /mnt/hugepages || mount -t hugetlbfs none /mnt/hugepages

# 配置 hugetlbfs 开机自动挂载
if ! grep -q "hugetlbfs" /etc/fstab; then
    echo "none /mnt/hugepages hugetlbfs defaults 0 0" >> /etc/fstab
fi
# Increase proactive compaction to reduce memory fragmentation for using overcomitted huge pages

available_ram=$(grep MemTotal /proc/meminfo | head -1  | awk '{print $2}') # in KiB
available_ram=$(($available_ram / 1024))                        # in MiB
echo "- Total memory: $available_ram MiB"

min_normal_ram=$((4 * 1024))                             # 4 GiB
min_normal_percentage_ram=$(($available_ram * 16 / 100)) # 16% of the total memory
max_normal_ram=$((42 * 1024))                            # 42 GiB

max() {
    if (($1 > $2)); then
        echo "$1"
    else
        echo "$2"
    fi
}

min() {
    if (($1 < $2)); then
        echo "$1"
    else
        echo "$2"
    fi
}

ensure_even() {
    if (($1 % 2 == 0)); then
        echo "$1"
    else
        echo $(($1 - 1))
    fi
}

remove_decimal() {
    echo "$(echo $1 | sed 's/\..*//')"
}

reserved_normal_ram=$(max $min_normal_ram $min_normal_percentage_ram)
reserved_normal_ram=$(min $reserved_normal_ram $max_normal_ram)
echo "- Reserved RAM: $reserved_normal_ram MiB"

# The huge pages RAM should still be usable for normal pages in most cases.
hugepages_ram=$(($available_ram - $reserved_normal_ram))
hugepages_ram=$(remove_decimal $hugepages_ram)
hugepages_ram=$(ensure_even $hugepages_ram)
echo "- RAM for hugepages: $hugepages_ram MiB"

hugepage_size_in_mib=$(grep -i "Hugepagesize" /proc/meminfo | awk '{print $2}')
if [ -z "$hugepage_size_in_mib" ]; then
    echo "无法从/proc/meminfo获取大页,使用默认大小2M"
    hugepage_size_in_mib=2
else
    hugepage_size_in_mib=$((hugepage_size_in_mib/1024))
fi
echo "- Huge page size: $hugepage_size_in_mib MiB"
hugepages=$(($hugepages_ram / $hugepage_size_in_mib))

# This percentage will be permanently allocated for huge pages and in monitoring it will be shown as used.
base_hugepages_percentage=20
base_hugepages=$(($hugepages * $base_hugepages_percentage / 100))
base_hugepages=$(remove_decimal $base_hugepages)
echo "- Allocating $base_hugepages huge pages ($base_hugepages_percentage%) for base usage"
echo $base_hugepages >/proc/sys/vm/nr_hugepages

overcommitment_hugepages_percentage=$((100 - $base_hugepages_percentage))
overcommitment_hugepages=$(($hugepages * $overcommitment_hugepages_percentage / 100))
overcommitment_hugepages=$(remove_decimal $overcommitment_hugepages)
echo "- Allocating $overcommitment_hugepages huge pages ($overcommitment_hugepages_percentage%) for overcommitment"
echo $overcommitment_hugepages >/proc/sys/vm/nr_overcommit_hugepages

# 生成大页开机自动配置脚本
cat > /opt/e2b-infra/setup-hugepages.sh <<'HUGEPAGES_EOF'
#!/usr/bin/env bash
# 开机自动配置大页（基于内存动态计算）
set -euo pipefail

mkdir -p /mnt/hugepages
mountpoint -q /mnt/hugepages || mount -t hugetlbfs none /mnt/hugepages

max() { if (($1 > $2)); then echo "$1"; else echo "$2"; fi; }
min() { if (($1 < $2)); then echo "$1"; else echo "$2"; fi; }
ensure_even() { if (($1 % 2 == 0)); then echo "$1"; else echo $(($1 - 1)); fi; }
remove_decimal() { echo "$(echo $1 | sed 's/\..*//')"; }

available_ram=$(grep MemTotal /proc/meminfo | head -1 | awk '{print $2}')
available_ram=$(($available_ram / 1024))

min_normal_ram=$((4 * 1024))
min_normal_percentage_ram=$(($available_ram * 16 / 100))
max_normal_ram=$((42 * 1024))

reserved_normal_ram=$(max $min_normal_ram $min_normal_percentage_ram)
reserved_normal_ram=$(min $reserved_normal_ram $max_normal_ram)

hugepages_ram=$(($available_ram - $reserved_normal_ram))
hugepages_ram=$(remove_decimal $hugepages_ram)
hugepages_ram=$(ensure_even $hugepages_ram)

hugepage_size_in_mib=$(grep -i "Hugepagesize" /proc/meminfo | awk '{print $2}')
if [ -z "$hugepage_size_in_mib" ]; then
    hugepage_size_in_mib=2
else
    hugepage_size_in_mib=$((hugepage_size_in_mib/1024))
fi

hugepages=$(($hugepages_ram / $hugepage_size_in_mib))
base_hugepages_percentage=20
base_hugepages=$(($hugepages * $base_hugepages_percentage / 100))
base_hugepages=$(remove_decimal $base_hugepages)
echo $base_hugepages > /proc/sys/vm/nr_hugepages

overcommitment_hugepages_percentage=$((100 - $base_hugepages_percentage))
overcommitment_hugepages=$(($hugepages * $overcommitment_hugepages_percentage / 100))
overcommitment_hugepages=$(remove_decimal $overcommitment_hugepages)
echo $overcommitment_hugepages > /proc/sys/vm/nr_overcommit_hugepages

echo "[hugepages] base=$base_hugepages overcommit=$overcommitment_hugepages"
HUGEPAGES_EOF
chmod +x /opt/e2b-infra/setup-hugepages.sh

# 创建 systemd 服务，开机自动执行大页配置
cat > /etc/systemd/system/e2b-hugepages.service <<'SERVICE_EOF'
[Unit]
Description=E2B Hugepages Setup
After=local-fs.target
Before=kubelet.service containerd.service

[Service]
Type=oneshot
ExecStart=/opt/e2b-infra/setup-hugepages.sh
RemainAfterExit=yes

[Install]
WantedBy=multi-user.target
SERVICE_EOF
systemctl daemon-reload
systemctl enable e2b-hugepages.service 2>/dev/null || true
fi

# dnsmasq配置
mkdir -p /etc/dnsmasq.d

if [ "$DEPLOY_MODE" = "nomad" ]; then
    # --- 处理 /etc/resolv.conf ---
    TARGET_LINE="nameserver 127.0.0.1"
    RESOLV_FILE="/etc/resolv.conf"

    # 确保文件存在（防止极少数精简系统没有该文件）
    [ ! -f "$RESOLV_FILE" ] && touch "$RESOLV_FILE"

    # 检查 TARGET_LINE 是否存在且在第一行
    FIRST_LINE=$(head -n 1 "$RESOLV_FILE")
    if [ "$FIRST_LINE" = "$TARGET_LINE" ]; then
        echo "✅ $TARGET_LINE 已在 $RESOLV_FILE 第一行"
    else
        # 先删除所有已存在的 TARGET_LINE，再将其插入第一行
        sed -i "\|^$TARGET_LINE\$|d" "$RESOLV_FILE"
        sed -i "1i$TARGET_LINE" "$RESOLV_FILE"
        # GNU sed 对空文件执行 1i 不会插入，需兜底
        [ ! -s "$RESOLV_FILE" ] && echo "$TARGET_LINE" > "$RESOLV_FILE"
        echo "✅ 已在 $RESOLV_FILE 第一行插入：$TARGET_LINE"
    fi

    # --- 处理 /etc/dnsmasq.d/consul.conf ---
    CONF_FILE="/etc/dnsmasq.d/consul.conf"
    CON_LINE="server=/consul/127.0.0.1#8600"
    DNS_IP="127.0.0.1"
    # 核心逻辑：如果文件不存在，直接创建并写入；如果存在，则检查后追加
    if [ ! -f "$CONF_FILE" ]; then
        echo "$CON_LINE" > "$CONF_FILE"
        echo "新建并添加配置到 $CONF_FILE"
    elif ! grep -qxF "$CON_LINE" "$CONF_FILE"; then
        echo "$CON_LINE" >> "$CONF_FILE"
        echo "已追加配置到 $CONF_FILE"
    else
        echo "配置已存在于 $CONF_FILE，无需重复添加"
    fi
else
    # k8s 模式：DNS 指向 ingress-nginx-controller 的 ClusterIP
    # 未安装 ingress-nginx-controller 时，DNS_IP 为空，跳过域名解析配置
    DNS_IP=$(kubectl get svc ingress-nginx-controller -n ingress-nginx -o jsonpath='{.spec.clusterIP}' 2>/dev/null || true)
fi

if [ -n "$DNS_IP" ]; then
    CONF_FILE="/etc/dnsmasq.conf"
    if [ ! -f "$CONF_FILE" ]; then
        echo "address=/.e2b.app/$DNS_IP" > "$CONF_FILE"
    elif ! grep -qxF "address=/.e2b.app/$DNS_IP" "$CONF_FILE"; then
        echo "address=/.e2b.app/$DNS_IP" >> "$CONF_FILE"
    fi

    systemctl restart dnsmasq
else
    echo "⚠️ 未检测到 ingress-nginx-controller，跳过 dnsmasq 域名解析配置"
fi
