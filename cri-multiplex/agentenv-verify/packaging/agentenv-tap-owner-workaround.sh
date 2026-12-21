#!/bin/bash
set -euo pipefail

unit=aenv.service
shim=/usr/local/libexec/agentenv-tap-owner-workaround
unit_dir=/etc/systemd/system/aenv.service.d
dropin=$unit_dir/99-agentenv-tap-owner-workaround.conf
marker='# agentenv-tap-owner-workaround'

die() {
    printf '%s\n' "$*" >&2
    exit 1
}

service_pid() {
    local pid
    pid=$(systemctl show -p MainPID --value "$unit")
    [[ $pid =~ ^[1-9][0-9]*$ && -r /proc/$pid/environ ]] || return 1
    printf '%s\n' "$pid"
}

service_path() {
    local entry
    while IFS= read -r -d '' entry; do
        case "$entry" in
            PATH=*) printf '%s\n' "${entry#PATH=}"; return ;;
        esac
    done < "/proc/$1/environ"
    return 1
}

assert_drained() {
    # 使用与 RPM 安装助手相同的 root CLI 凭据检查业务实例。
    /usr/local/bin/aenv list --output json | jq -e 'type == "array" and length == 0' >/dev/null ||
        die '无法确认业务 Sandbox 已排空，请检查 root 的 aenv 凭据和 Sandbox 列表。'
}

[[ $EUID == 0 ]] || die '请使用 sudo 执行。'
[[ $# == 2 && $2 == --drained ]] || die "用法 $0 {apply|remove} --drained"
exec 9>/run/lock/agentenv-tap-owner-workaround.lock
flock -n 9 || die '另一次临时配置操作仍在进行。'

case "$1" in
    apply)
        [[ ! -e $shim && ! -L $shim && ! -e $dropin && ! -L $dropin ]] ||
            die '临时文件已存在，请先核实当前配置。'
        [[ $(systemctl show -p User --value "$unit") == aenv ]] || die '本脚本适用于以 aenv 用户运行的默认服务。'
        [[ $(systemctl show -p NoNewPrivileges --value "$unit") == yes ]] || die '请先恢复 NoNewPrivileges=yes。'
        for property in AmbientCapabilities CapabilityBoundingSet; do
            caps=$(systemctl show -p "$property" --value "$unit")
            [[ $caps == 'cap_net_admin cap_sys_admin' || $caps == 'cap_sys_admin cap_net_admin' ]] ||
                die "请先确认 $property 只包含默认的 CAP_NET_ADMIN 和 CAP_SYS_ADMIN。"
        done
        pid=$(service_pid) || die 'aenv.service 应处于运行状态。'
        assert_drained
        original_path=$(service_path "$pid") || die '无法取得 AgentENV 进程使用的 PATH。'
        [[ $original_path =~ ^(/[a-zA-Z0-9_./+-]+)(:/[a-zA-Z0-9_./+-]+)*$ ]] ||
            die '服务 PATH 含自定义格式，请由管理员核对。'
        original_ip=$(env -i PATH="$original_path" /bin/sh -c 'command -v ip') || die '在服务 PATH 中找不到 ip。'
        [[ -x /usr/sbin/ip && $(realpath -e "$original_ip") == "$(realpath -e /usr/sbin/ip)" ]] ||
            die '服务已使用自定义 ip，请先核对现有配置。'

        made_shim=0
        made_dropin=0
        restarted=0
        rollback_on_error() {
            local rc=$?
            (( rc != 0 )) || return 0
            if (( made_dropin )); then
                rm -- "$dropin"
                systemctl daemon-reload || true
            fi
            if (( restarted )); then
                systemctl restart "$unit" || printf '%s\n' '原服务未能启动，请检查 aenv.service 日志。' >&2
            fi
            if (( made_shim )); then
                rm -f -- "$shim/ip" "$shim/path.env"
                rmdir -- "$shim" || true
            fi
        }
        trap rollback_on_error EXIT

        mkdir -p /usr/local/libexec "$unit_dir"
        [[ $(realpath -e /usr/local/libexec) == /usr/local/libexec && $(realpath -e "$unit_dir") == "$unit_dir" ]] ||
            die '部署路径经过符号链接，请由管理员核对。'
        for directory in /usr/local /usr/local/libexec /etc/systemd/system "$unit_dir"; do
            read -r owner mode < <(stat -c '%u %a' -- "$directory")
            [[ $owner == 0 ]] && (( (8#$mode & 8#22) == 0 )) || die "部署目录 $directory 必须由 root 管理。"
        done
        mkdir -m 0755 -- "$shim"
        made_shim=1
        cat > "$shim/ip" <<'WRAPPER'
#!/bin/bash -p
# agentenv-tap-owner-workaround
# 仅补充旧 Runtime 的建 TAP 参数，其他 ip 调用直接交给系统程序。
if [[ $# == 5 && $1 == tuntap && $2 == add && $3 == tap0 && $4 == mode && $5 == tap ]]; then
    printf 'agentenv-tap-owner: tap0 owner uid=%s\n' "$EUID" >&2
    exec /usr/sbin/ip "$@" user "$EUID"
fi
exec /usr/sbin/ip "$@"
WRAPPER
        chmod 0755 -- "$shim/ip"
        new_path=$shim:$original_path
        printf 'PATH=%s\n' "$new_path" > "$shim/path.env"
        chmod 0644 -- "$shim/path.env"
        (set -o noclobber; printf '%s\n[Service]\nEnvironmentFile=%s/path.env\n' "$marker" "$shim" > "$dropin")
        made_dropin=1
        chmod 0644 -- "$dropin"

        systemctl daemon-reload
        restarted=1
        systemctl restart "$unit"
        for attempt in {1..20}; do
            if pid=$(service_pid) && [[ $(service_path "$pid") == "$new_path" ]]; then
                break
            fi
            sleep 0.25
        done
        pid=$(service_pid) || die '重启后未找到 AgentENV 服务进程。'
        [[ $(service_path "$pid") == "$new_path" ]] || die '包装器未进入运行时 PATH，请检查是否被其他配置覆盖。'
        [[ $(awk '/^NoNewPrivs:/ {print $2}' "/proc/$pid/status") == 1 ]] || die '服务进程的 NoNewPrivs 与预期不符。'
        printf '%s\n' '临时配置已启用，请等待服务健康后重跑 aenv pull。'
        ;;
    remove)
        [[ -f $dropin && ! -L $dropin && -d $shim && ! -L $shim ]] || die '未找到本方案的临时文件。'
        [[ $(head -n 1 -- "$dropin") == "$marker" && -f $shim/ip && ! -L $shim/ip ]] || die '临时文件与预期不符，请先核对。'
        grep -Fxq -- "$marker" "$shim/ip" || die '未识别到本方案的 ip 包装器。'
        if systemctl is-active --quiet "$unit"; then
            assert_drained
        fi
        rm -- "$dropin"
        systemctl daemon-reload
        systemctl restart "$unit"
        pid=$(service_pid) || die '恢复原配置后服务未启动，请检查 aenv.service 日志。'
        current_path=$(service_path "$pid") || die '恢复后未能读取 AgentENV 服务的 PATH。'
        [[ :$current_path: != *":$shim:"* ]] || die '仍有其他配置引用包装器，请先核对。'
        rm -- "$shim/ip" "$shim/path.env"
        rmdir -- "$shim"
        printf '%s\n' '临时配置已移除，请检查服务健康。'
        ;;
    *) die "用法 $0 {apply|remove} --drained" ;;
esac
