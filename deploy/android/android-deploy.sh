#!/bin/bash
# KASandbox Android (StratoVirt + Cuttlefish) 统一使能、镜像初始化与卸载脚本
# 适用系统：openEuler 24.03 LTS SP3 (aarch64) + 已部署 KASandbox (e2b-orchestrator systemd 模式)
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# ── 默认配置（对齐 KASandbox 代码默认目录与 deploy/build.sh 的 dep/ 约定）──
ROLE="master"
VERSIONS="14 15 16"
VERSION_LIST=()
CVD_ROOT="/cvd-host-packages"
FIRMWARE_ROOT="/firmware"
STRATOVIRT_DIR="/stratovirt-versions"
STRATOVIRT_VER="v1.13.1"
CACHE_DIR="${SCRIPT_DIR}/dep"
ENV_FILE="/opt/e2b-infra/.env"
ENV_FILE_EXPLICIT="false"

STRATOVIRT_RPM_URL="https://dl-cdn.openeuler.openatom.cn/openEuler-24.03-LTS-SP3/update/aarch64/Packages/stratovirt-2.4.0-15.oe2403sp3.aarch64.rpm"
SLIRP4NETNS_RPM_URL="https://dl-cdn.openeuler.openatom.cn/openEuler-24.03-LTS-SP3/EPOL/main/aarch64/Packages/slirp4netns-1.2.3-1.oe2403sp3.aarch64.rpm"
ORAS_VERSION="1.3.3"
ORAS_TARBALL_URL="https://github.com/oras-project/oras/releases/download/v${ORAS_VERSION}/oras_${ORAS_VERSION}_linux_arm64.tar.gz"
KBOX_PACKAGING_DOC="https://gitcode.com/boostkit/Kbox-patches/blob/dev_Cuttlefish/packaging/README.md"

STRATOVIRT_RPM=""
SLIRP4NETNS_RPM=""
ORAS_TARBALL=""

REGISTRY="${REGISTRY:-${HARBOR_HOST:-}}"
HARBOR_PROJECT="${HARBOR_PROJECT:-${REGISTRY_PROJECT:-}}"
HARBOR_USER="${HARBOR_USER:-${HARBOR_USERNAME:-}}"
HARBOR_PASS="${HARBOR_PASS:-${HARBOR_PASSWORD:-}}"
IMAGE_TAG="latest"

INSTANCE="${INSTANCE:-01}"
BOOT_TIMEOUT="240"
SKIP_VERIFY="false"
FORCE_UNPACK="false"
PURGE_DATA="false"
KEEP_RPMS="false"
FORCE="false"

# 执行动作列表
DO_DOWNLOAD="false"
DO_INSTALL="false"
DO_INIT_IMAGES="false"
DO_PUSH_IMAGES="false"
DO_STATUS="false"
DO_UNINSTALL="false"

# 中断清理状态
CREATED_TAPS=()
NAT_RULE_ADDED_BY_US="false"
ACTIVE_CF_DIR=""
ACTIVE_SV_PID=""
ACTIVE_QEMU_PID=""
ACTIVE_LOG_DIR=""

# ── 日志辅助 ─────────────────────────────────────────────────
info()    { echo -e "\033[34m[INFO]\033[0m $*"; }
success() { echo -e "\033[32m[OK]\033[0m $*"; }
warn()    { echo -e "\033[33m[WARN]\033[0m $*" >&2; }
error()   { echo -e "\033[31m[ERROR]\033[0m $*" >&2; exit 1; }

require_root() {
  [ "$(id -u)" -eq 0 ] || error "请使用 root 权限执行本脚本"
}

require_arm64() {
  local arch
  arch="$(uname -m)"
  [ "$arch" = "aarch64" ] || error "当前仅支持 aarch64 宿主机，检测到: $arch"
}

normalize_path_nosymlink() {
  local p="$1"
  [ -n "$p" ] || { printf '%s' ""; return 0; }
  if command -v realpath >/dev/null 2>&1; then
    realpath -ms -- "$p"
  else
    [[ "$p" == /* ]] || p="${PWD}/${p}"
    while [ "$p" != "/" ] && [[ "$p" == */ ]]; do p="${p%/}"; done
    printf '%s' "$p"
  fi
}

normalize_path_resolved() {
  local p="$1"
  [ -n "$p" ] || { printf '%s' ""; return 0; }
  if command -v realpath >/dev/null 2>&1; then
    realpath -m -- "$p"
  else
    normalize_path_nosymlink "$p"
  fi
}

is_dangerous_dir() {
  local d="$1"
  case "$d" in
    ""|"/"|"/bin"|"/boot"|"/data"|"/dev"|"/etc"|"/home"|"/lib"|"/lib64"|"/opt"|"/proc"|"/root"|"/run"|"/sbin"|"/srv"|"/sys"|"/tmp"|"/usr"|"/var"|"/var/lib")
      return 0
      ;;
  esac
  return 1
}

assert_safe_dir() {
  local raw="$1" label="$2"
  local norm resolved
  norm="$(normalize_path_nosymlink "$raw")"
  resolved="$(normalize_path_resolved "$raw")"
  if is_dangerous_dir "$norm" || is_dangerous_dir "$resolved"; then
    error "拒绝操作危险目录 (${label}): '${raw}' (解析为 '${resolved}')"
  fi
}

validate_args() {
  case "$ROLE" in
    master|worker) ;;
    *) error "不支持的 --role 值: ${ROLE}（仅支持 master 或 worker）" ;;
  esac

  if [ "$DO_DOWNLOAD" = "false" ] && [ "$DO_INSTALL" = "false" ] && \
     [ "$DO_INIT_IMAGES" = "false" ] && [ "$DO_PUSH_IMAGES" = "false" ] && \
     [ "$DO_STATUS" = "false" ] && [ "$DO_UNINSTALL" = "false" ]; then
    error "请至少指定一个动作（例如 --download --install / --init-images / --push-images / --status / --uninstall，使用 --help 查看用法）"
  fi

  if [ "$ROLE" = "worker" ] && { [ "$DO_INIT_IMAGES" = "true" ] || [ "$DO_PUSH_IMAGES" = "true" ]; }; then
    error "--init-images 与 --push-images 仅在主节点执行（请勿与 --role worker 组合）"
  fi

  [[ "$BOOT_TIMEOUT" =~ ^[1-9][0-9]*$ ]] || error "--boot-timeout 必须为正整数，当前: ${BOOT_TIMEOUT}"
  [ "$INSTANCE" = "01" ] || error "当前仅支持默认 INSTANCE=01（Cuttlefish cvd-1 / adb :6520），当前: ${INSTANCE}"
  [[ -n "$IMAGE_TAG" && ! "$IMAGE_TAG" =~ [[:space:]] ]] || error "--image-tag 不能为空且不能包含空白字符"

  # 规范化目录与文件路径（避免尾斜杠、相对路径与 '..' 导致匹配或校验异常）
  CVD_ROOT="$(normalize_path_nosymlink "$CVD_ROOT")"
  FIRMWARE_ROOT="$(normalize_path_nosymlink "$FIRMWARE_ROOT")"
  STRATOVIRT_DIR="$(normalize_path_nosymlink "$STRATOVIRT_DIR")"
  CACHE_DIR="$(normalize_path_nosymlink "$CACHE_DIR")"
  ENV_FILE="$(normalize_path_nosymlink "$ENV_FILE")"
  [ -z "$STRATOVIRT_RPM" ] || STRATOVIRT_RPM="$(normalize_path_nosymlink "$STRATOVIRT_RPM")"
  [ -z "$SLIRP4NETNS_RPM" ] || SLIRP4NETNS_RPM="$(normalize_path_nosymlink "$SLIRP4NETNS_RPM")"
  [ -z "$ORAS_TARBALL" ] || ORAS_TARBALL="$(normalize_path_nosymlink "$ORAS_TARBALL")"

  # 禁用通配符展开并解析、校验、去重版本列表（支持空格或逗号分隔）
  VERSION_LIST=()
  local raw_tokens=() normalized_vers v existing seen
  normalized_vers="${VERSIONS//,/ }"
  read -r -a raw_tokens <<<"$normalized_vers"
  [ "${#raw_tokens[@]}" -gt 0 ] || error "--versions 不能为空（支持 14 15 16，例如 \"14 15 16\"）"
  for v in "${raw_tokens[@]}"; do
    case "$v" in
      14|15|16) ;;
      *) error "不支持的 Android 版本: '${v}'（--versions 须为空格或逗号分隔的 14 15 16，例如 \"14 15 16\"）" ;;
    esac
    seen="false"
    for existing in "${VERSION_LIST[@]+"${VERSION_LIST[@]}"}"; do
      if [ "$existing" = "$v" ]; then
        seen="true"
        break
      fi
    done
    [ "$seen" = "true" ] || VERSION_LIST+=("$v")
  done
  VERSIONS="${VERSION_LIST[*]}"

  if [ "$DO_UNINSTALL" = "true" ] && { [ "$DO_DOWNLOAD" = "true" ] || [ "$DO_INSTALL" = "true" ] || [ "$DO_INIT_IMAGES" = "true" ] || [ "$DO_PUSH_IMAGES" = "true" ]; }; then
    error "--uninstall 不可与 --download/--install/--init-images/--push-images 组合使用，请分步执行"
  fi

  if [ "$DO_UNINSTALL" = "true" ] && [ "$PURGE_DATA" = "true" ]; then
    assert_safe_dir "$CVD_ROOT" "CVD_ROOT"
    assert_safe_dir "$FIRMWARE_ROOT" "FIRMWARE_ROOT"
    assert_safe_dir "$CACHE_DIR" "CACHE_DIR"
    local script_dir_resolved cache_dir_resolved
    script_dir_resolved="$(normalize_path_resolved "$SCRIPT_DIR")"
    cache_dir_resolved="$(normalize_path_resolved "$CACHE_DIR")"
    if [ "$cache_dir_resolved" = "$script_dir_resolved" ]; then
      error "拒绝清理与脚本所在目录相同的 CACHE_DIR: ${CACHE_DIR}"
    fi
  fi
}

show_usage() {
  cat <<'EOF'
KASandbox Android (StratoVirt) 节点使能、镜像初始化与卸载工具

用法:
  android-deploy.sh <动作...> [选项]

前置条件:
  --init-images 依赖已安装的 cuttlefish-base RPM（请按公开文档制作安装：
  https://gitcode.com/boostkit/Kbox-patches/blob/dev_Cuttlefish/packaging/README.md）。

动作（可单独执行，也可按顺序组合；--uninstall 需单独执行）:
  --download             下载依赖到缓存目录（默认: <脚本目录>/dep；master 含 ORAS，worker 自动跳过 ORAS）
  --install              安装依赖与 StratoVirt（默认 --role master 含 QEMU/ORAS/构建工具；--role worker 仅装 StratoVirt/rsync/slirp4netns）
  --init-images          校验 cuttlefish-base，解压并自动执行 TAP+QEMU+StratoVirt+ADB 校验，归档 /firmware
  --push-images          通过 ORAS 直接推送各版本 os_composite.img 到 Harbor（不重复拷贝）
  --status               只读检查当前节点 Android 使能与产物就绪状态
  --uninstall            卸载本节点 Android 使能（仅移除 StratoVirt 等本脚本安装项，不动 cuttlefish-base 与 .env）

常用选项:
  --role master|worker   节点角色（默认: master；在其他节点执行时传 --role worker 即可）
  --versions "14 15 16"  目标 Android 版本列表（默认: "14 15 16"，支持空格或逗号分隔）
  --cvd-root DIR         cvd-host-packages 根目录（默认: /cvd-host-packages）
  --firmware-root DIR    firmware 根目录（默认: /firmware）
  --stratovirt-dir DIR   StratoVirt 版本根目录（默认: /stratovirt-versions）
  --cache-dir DIR        RPM 与工具下载缓存目录（默认: <脚本目录>/dep）
  --env-file PATH        KASandbox .env 路径（默认: /opt/e2b-infra/.env，仅 --push-images 只读解析 Harbor 配置）
  --stratovirt-rpm PATH  指定本地 stratovirt RPM（不指定则自动从缓存/官方 URL 获取）
  --slirp4netns-rpm PATH 指定本地 slirp4netns RPM
  --oras-tarball PATH    指定本地 oras arm64 tar.gz（仅 master 需要）
  --registry HOST:PORT   Harbor 仓库地址（默认自动读取 .env 的 HARBOR_HOST / SERVER_IP:HARBOR_HTTPS_PORT）
  --harbor-project NAME  Harbor 项目名（默认自动读取 .env 的 HARBOR_PROJECT/REGISTRY_PROJECT，回退 e2b-orchestration）
  --harbor-user USER     Harbor 用户名（默认自动读取 .env 的 HARBOR_USERNAME，回退 admin）
  --harbor-pass PASS     Harbor 密码（推荐通过 .env 或环境变量 HARBOR_PASS/HARBOR_PASSWORD 传入）
  --image-tag TAG        推送到 Harbor 的镜像 tag（默认: latest）
  --boot-timeout SEC     --init-images 等待 Android 开机就绪超时秒数（默认: 240）
  --skip-verify          --init-images 仅做 launch_cvd 组装，跳过 StratoVirt+ADB 校验（不推荐）
  --force-unpack         --init-images 强制重新解压压缩包
  --purge-data           配合 --uninstall 使用：同时清理对应版本的 Android 产物目录（android-<ver>）与缓存目录
  --keep-rpms            配合 --uninstall 使用：保留 stratovirt RPM（同节点跑 Linux/Windows StratoVirt 时建议开启）
  --force                配合 --init-images / --uninstall 使用：忽略活动 stratovirt 检查
  -h, --help             显示本帮助

示例:
  # 1. 主节点（默认 --role master）：下载依赖并安装环境
  ./android-deploy.sh --download --install

  # 2. 装好 cuttlefish-base 并放入 14/15/16 压缩包到 /cvd-host-packages/android-{14,15,16}/ 后一键初始化并校验
  ./android-deploy.sh --init-images --versions "14 15 16" --status

  # 3. 其他节点（多节点集群可选）：命令不变，仅追加 --role worker
  ./android-deploy.sh --download --install --role worker

  # 4. 主节点：推送镜像到 Harbor（自动读取 /opt/e2b-infra/.env 中的 Harbor 地址与凭证）
  ./android-deploy.sh --push-images --versions "14 15 16"

  # 5. 卸载 Android 使能（恢复干净 KASandbox，不动 cuttlefish-base 与 .env；同机混部 Linux/Windows StratoVirt 时请加 --keep-rpms）
  ./android-deploy.sh --uninstall --purge-data
EOF
}

# ── 参数解析 ─────────────────────────────────────────────────
need_arg() {
  [ "$1" -ge 2 ] || error "参数 $2 缺少取值（使用 --help 查看用法）"
}

parse_args() {
  [ $# -gt 0 ] || { show_usage; exit 1; }
  while [ $# -gt 0 ]; do
    case "$1" in
      --download)          DO_DOWNLOAD="true"; shift ;;
      --install)           DO_INSTALL="true"; shift ;;
      --init-images)       DO_INIT_IMAGES="true"; shift ;;
      --push-images)       DO_PUSH_IMAGES="true"; shift ;;
      --status)            DO_STATUS="true"; shift ;;
      --uninstall)         DO_UNINSTALL="true"; shift ;;
      --role)              need_arg $# "$1"; ROLE="$2"; shift 2 ;;
      --versions)          need_arg $# "$1"; VERSIONS="$2"; shift 2 ;;
      --cvd-root)          need_arg $# "$1"; CVD_ROOT="$2"; shift 2 ;;
      --firmware-root)     need_arg $# "$1"; FIRMWARE_ROOT="$2"; shift 2 ;;
      --stratovirt-dir)    need_arg $# "$1"; STRATOVIRT_DIR="$2"; shift 2 ;;
      --cache-dir)         need_arg $# "$1"; CACHE_DIR="$2"; shift 2 ;;
      --env-file)          need_arg $# "$1"; ENV_FILE="$2"; ENV_FILE_EXPLICIT="true"; shift 2 ;;
      --stratovirt-rpm)    need_arg $# "$1"; STRATOVIRT_RPM="$2"; shift 2 ;;
      --slirp4netns-rpm)   need_arg $# "$1"; SLIRP4NETNS_RPM="$2"; shift 2 ;;
      --oras-tarball)      need_arg $# "$1"; ORAS_TARBALL="$2"; shift 2 ;;
      --registry)          need_arg $# "$1"; REGISTRY="$2"; shift 2 ;;
      --harbor-project)    need_arg $# "$1"; HARBOR_PROJECT="$2"; shift 2 ;;
      --harbor-user)       need_arg $# "$1"; HARBOR_USER="$2"; shift 2 ;;
      --harbor-pass)       need_arg $# "$1"; HARBOR_PASS="$2"; shift 2 ;;
      --image-tag)         need_arg $# "$1"; IMAGE_TAG="$2"; shift 2 ;;
      --boot-timeout)      need_arg $# "$1"; BOOT_TIMEOUT="$2"; shift 2 ;;
      --skip-verify)       SKIP_VERIFY="true"; shift ;;
      --force-unpack)      FORCE_UNPACK="true"; shift ;;
      --purge-data)        PURGE_DATA="true"; shift ;;
      --keep-rpms)         KEEP_RPMS="true"; shift ;;
      --force)             FORCE="true"; shift ;;
      -h|--help)           show_usage; exit 0 ;;
      *)                   error "未知参数: $1（使用 --help 查看用法）" ;;
    esac
  done
  validate_args
}

# ── 内部工具函数 ─────────────────────────────────────────────
pick_latest_match() {
  local dir="$1" glob="$2"
  [ -d "$dir" ] || return 0
  local prev_nullglob=0
  shopt -q nullglob && prev_nullglob=1
  shopt -s nullglob
  # shellcheck disable=SC2206
  local matches=( "$dir"/$glob )
  [ "$prev_nullglob" -eq 1 ] || shopt -u nullglob
  local valid=() f
  for f in "${matches[@]}"; do
    [ -f "$f" ] && valid+=("$f")
  done
  [ "${#valid[@]}" -gt 0 ] || return 0
  local latest
  latest="$(printf '%s\n' "${valid[@]}" | sort -V | tail -n 1)"
  if [ "${#valid[@]}" -gt 1 ]; then
    warn "匹配到多个候选文件 (${#valid[@]} 个)，选用最新版本: ${latest}"
  fi
  printf '%s\n' "$latest"
}

atomic_copy_file() {
  local src="$1" dst="$2" mode="${3:-}"
  local tmp="${dst}.tmp.$$"
  mkdir -p "$(dirname "$dst")"
  cp -f "$src" "$tmp"
  if [ -n "$mode" ]; then
    chmod "$mode" "$tmp"
  fi
  mv -f "$tmp" "$dst"
}

get_oras_version() {
  local bin="${1:-oras}" out
  out="$("$bin" version 2>/dev/null || true)"
  printf '%s' "${out%%$'\n'*}"
}

download_if_missing() {
  local url="$1" dest="$2"
  if [ -s "$dest" ]; then
    info "复用缓存文件: $dest"
    return 0
  fi
  mkdir -p "$(dirname "$dest")"
  info "下载: $url -> $dest"
  if ! curl -fL --retry 3 --connect-timeout 15 --speed-time 20 --speed-limit 1024 -o "${dest}.tmp" "$url"; then
    rm -f "${dest}.tmp"
    error "下载失败或速度过慢: $url（可提前手动下载后通过 --oras-tarball / --stratovirt-rpm / --slirp4netns-rpm 指定本地文件）"
  fi
  mv -f "${dest}.tmp" "$dest"
}

install_missing_pkgs() {
  local missing=() pkg
  for pkg in "$@"; do
    if ! rpm -q "$pkg" >/dev/null 2>&1; then
      missing+=("$pkg")
    fi
  done
  if [ "${#missing[@]}" -gt 0 ]; then
    info "安装缺失系统包: ${missing[*]}"
    dnf install -y "${missing[@]}"
  fi
}

compare_rpm_evr() {
  # 输出 1 表示 installed > target，0 表示相等，-1 表示 installed < target
  local inst="$1" tgt="$2"
  if [ "$inst" = "$tgt" ]; then
    printf '0'
    return 0
  fi
  if command -v python3 >/dev/null 2>&1; then
    local py_cmp
    if py_cmp="$(python3 -c '
import sys
try:
    import rpm
except ImportError:
    sys.exit(2)
def split_evr(s):
    e, rest = s.split(":", 1)
    v, r = rest.split("-", 1)
    return (e, v, r)
print(rpm.labelCompare(split_evr(sys.argv[1]), split_evr(sys.argv[2])))
' "$inst" "$tgt" 2>/dev/null)"; then
      printf '%s' "$py_cmp"
      return 0
    fi
  fi
  if [ "$(printf '%s\n%s\n' "$inst" "$tgt" | sort -V | tail -n 1)" = "$inst" ]; then
    printf '1'
  else
    printf '-1'
  fi
}

install_local_rpm_if_needed() {
  local rpm_file="$1"
  [ -f "$rpm_file" ] || error "RPM 文件不存在: $rpm_file"
  local pkg_name target_evr installed_evr cmp_res
  pkg_name="$(rpm -qp --qf '%{NAME}' "$rpm_file" 2>/dev/null || true)"
  target_evr="$(rpm -qp --qf '%{EPOCHNUM}:%{VERSION}-%{RELEASE}' "$rpm_file" 2>/dev/null || true)"
  if [ -n "$pkg_name" ] && rpm -q "$pkg_name" >/dev/null 2>&1; then
    installed_evr="$(rpm -q --qf '%{EPOCHNUM}:%{VERSION}-%{RELEASE}' "$pkg_name" 2>/dev/null || true)"
    cmp_res="$(compare_rpm_evr "$installed_evr" "$target_evr")"
    if [ "$cmp_res" = "0" ]; then
      info "${pkg_name} (${installed_evr}) 已安装，跳过重复安装"
      return 0
    fi
    if [ "$cmp_res" = "1" ]; then
      info "${pkg_name} 已安装更新版本 (${installed_evr} > ${target_evr})，跳过降级"
      return 0
    fi
  fi
  dnf install -y "$rpm_file"
}

ensure_stratovirt_rpm() {
  if [ -n "$STRATOVIRT_RPM" ]; then
    [ -f "$STRATOVIRT_RPM" ] || error "指定的 StratoVirt RPM 不存在: $STRATOVIRT_RPM"
    info "使用指定的 StratoVirt RPM: $STRATOVIRT_RPM"
    return 0
  fi
  local cached
  cached="$(pick_latest_match "$CACHE_DIR" "stratovirt-*.aarch64.rpm")"
  if [ -n "$cached" ]; then
    STRATOVIRT_RPM="$cached"
    return 0
  fi
  STRATOVIRT_RPM="$CACHE_DIR/$(basename "$STRATOVIRT_RPM_URL")"
  download_if_missing "$STRATOVIRT_RPM_URL" "$STRATOVIRT_RPM"
}

ensure_slirp4netns_rpm() {
  if [ -n "$SLIRP4NETNS_RPM" ]; then
    [ -f "$SLIRP4NETNS_RPM" ] || error "指定的 slirp4netns RPM 不存在: $SLIRP4NETNS_RPM"
    info "使用指定的 slirp4netns RPM: $SLIRP4NETNS_RPM"
    return 0
  fi
  local cached
  cached="$(pick_latest_match "$CACHE_DIR" "slirp4netns-*.aarch64.rpm")"
  if [ -n "$cached" ]; then
    SLIRP4NETNS_RPM="$cached"
    return 0
  fi
  SLIRP4NETNS_RPM="$CACHE_DIR/$(basename "$SLIRP4NETNS_RPM_URL")"
  download_if_missing "$SLIRP4NETNS_RPM_URL" "$SLIRP4NETNS_RPM"
}

ensure_oras_installed() {
  if command -v oras >/dev/null 2>&1; then
    info "oras 已安装: $(get_oras_version oras)"
    return 0
  fi
  if [ -z "$ORAS_TARBALL" ]; then
    local cached
    cached="$(pick_latest_match "$CACHE_DIR" "oras_*_linux_arm64.tar.gz")"
    if [ -n "$cached" ]; then
      ORAS_TARBALL="$cached"
    else
      ORAS_TARBALL="$CACHE_DIR/oras_${ORAS_VERSION}_linux_arm64.tar.gz"
      download_if_missing "$ORAS_TARBALL_URL" "$ORAS_TARBALL"
    fi
  fi
  [ -f "$ORAS_TARBALL" ] || error "ORAS 压缩包不存在: $ORAS_TARBALL"
  local tmpd
  tmpd="$(mktemp -d)"
  if ! tar -xzf "$ORAS_TARBALL" -C "$tmpd" oras; then
    rm -rf "$tmpd"
    error "解压 ORAS 压缩包失败: $ORAS_TARBALL"
  fi
  atomic_copy_file "$tmpd/oras" /usr/local/bin/oras 755
  rm -rf "$tmpd"
  success "oras 安装完成: $(get_oras_version /usr/local/bin/oras)"
}

check_cuttlefish_prereqs() {
  if ! rpm -q cuttlefish-base >/dev/null 2>&1; then
    error "未检测到已安装的 cuttlefish-base RPM。请先参考公开文档制作并安装后再继续:\n  ${KBOX_PACKAGING_DOC}"
  fi
  local root_groups session_groups missing_session="" g
  root_groups="$(id -Gn root)"
  session_groups="$(id -Gn)"
  info "cuttlefish-base 已安装: $(rpm -q cuttlefish-base) | 当前会话用户组: ${session_groups}"
  for g in kvm cvdnetwork cuttlefish; do
    if ! grep -qw "$g" <<<"$root_groups"; then
      if getent group "$g" >/dev/null 2>&1; then
        warn "root 未加入 ${g} 组，自动补充..."
        usermod -aG "$g" root
      else
        warn "系统缺少用户组 ${g}，请确认 cuttlefish-base RPM 安装完整"
      fi
    fi
    if ! grep -qw "$g" <<<"$session_groups"; then
      missing_session="${missing_session} ${g}"
    fi
  done
  if [ -n "$missing_session" ]; then
    warn "当前终端会话尚未生效用户组:${missing_session}；如遇权限问题请先执行 sudo -i 或重开终端后重试"
  fi
}

# ── 动作 1: --download ───────────────────────────────────────
action_download() {
  mkdir -p "$CACHE_DIR"
  ensure_stratovirt_rpm
  ensure_slirp4netns_rpm
  if [ "$ROLE" = "master" ]; then
    if [ -n "$ORAS_TARBALL" ]; then
      [ -f "$ORAS_TARBALL" ] || error "指定的 ORAS 压缩包不存在: $ORAS_TARBALL"
      info "使用指定的 ORAS 压缩包: $ORAS_TARBALL"
    else
      local cached_oras
      cached_oras="$(pick_latest_match "$CACHE_DIR" "oras_*_linux_arm64.tar.gz")"
      if [ -n "$cached_oras" ]; then
        info "复用缓存文件: $cached_oras"
      else
        download_if_missing "$ORAS_TARBALL_URL" "$CACHE_DIR/oras_${ORAS_VERSION}_linux_arm64.tar.gz"
      fi
    fi
  else
    info "当前角色为 worker，跳过 ORAS 下载"
  fi
  success "依赖包已就绪（缓存目录: $CACHE_DIR，角色: ${ROLE}）"
  ls -lh "$CACHE_DIR"/*.rpm "$CACHE_DIR"/oras_*.tar.gz 2>/dev/null || true
}

# ── 动作 2: --install（按 --role master|worker 区分）─────────
action_install() {
  if [ "$ROLE" = "master" ]; then
    info "=== [master] 安装镜像制作与打包依赖（QEMU / ORAS / 基础工具） ==="
    install_missing_pkgs qemu unzip tar iproute iptables git rpm-build python3-pip
    if [ -x /usr/bin/qemu-kvm ] && [ ! -e /usr/bin/qemu-system-aarch64 ]; then
      ln -sf /usr/bin/qemu-kvm /usr/bin/qemu-system-aarch64
    fi
    [ -x /usr/bin/qemu-system-aarch64 ] || error "未找到 /usr/bin/qemu-system-aarch64"
    ensure_oras_installed
  else
    info "=== [worker] 跳过 QEMU 与 ORAS 安装 ==="
  fi

  info "=== [${ROLE}] 安装 rsync、slirp4netns 与 StratoVirt ==="
  if [ -L "$CVD_ROOT" ] && [ ! -d "$CVD_ROOT" ]; then
    error "${CVD_ROOT} 是悬空软链，请先创建或挂载其目标目录后重试"
  fi
  if [ -L "$FIRMWARE_ROOT" ] && [ ! -d "$FIRMWARE_ROOT" ]; then
    error "${FIRMWARE_ROOT} 是悬空软链，请先创建或挂载其目标目录后重试"
  fi
  mkdir -p "$CACHE_DIR" "$CVD_ROOT" "$FIRMWARE_ROOT"
  install_missing_pkgs rsync

  # 1. slirp4netns（cuttlefish-base 的安装依赖）
  ensure_slirp4netns_rpm
  install_local_rpm_if_needed "$SLIRP4NETNS_RPM"

  # 2. 若 cuttlefish-base 已安装，顺带校验 root 用户组（未安装时不报错、不告警）
  if rpm -q cuttlefish-base >/dev/null 2>&1; then
    check_cuttlefish_prereqs
  fi

  # 3. StratoVirt + /stratovirt-versions/v1.13.1/stratovirt（原子替换避免运行中 ETXTBSY）
  ensure_stratovirt_rpm
  install_local_rpm_if_needed "$STRATOVIRT_RPM"
  local sv_dst="${STRATOVIRT_DIR}/${STRATOVIRT_VER}/stratovirt"
  atomic_copy_file /usr/bin/stratovirt "$sv_dst" 755
  success "StratoVirt 就绪: ${sv_dst}"

  # 检查动态库依赖（先捕获再 grep，避免 pipefail 下 SIGPIPE 漏检）
  local ldd_out
  ldd_out="$(ldd "$sv_dst" 2>&1 || true)"
  if grep -q "not found" <<<"$ldd_out"; then
    error "StratoVirt 缺少动态库依赖:\n${ldd_out}"
  fi

  # 4. 确认 e2b-orchestrator 运行状态（默认路径与代码一致，无需修改 .env）
  if systemctl cat e2b-orchestrator.service >/dev/null 2>&1; then
    if ! systemctl is-active --quiet e2b-orchestrator; then
      info "启动 e2b-orchestrator..."
      systemctl start e2b-orchestrator
      sleep 2
    fi
    systemctl is-active --quiet e2b-orchestrator || error "e2b-orchestrator 未处于 active 状态，请检查 journalctl -u e2b-orchestrator"
    success "e2b-orchestrator 运行正常（使用默认目录: ${CVD_ROOT}, ${FIRMWARE_ROOT}, ${STRATOVIRT_DIR}）"
  else
    warn "未检测到 e2b-orchestrator.service，跳过服务检查"
  fi
  success "节点 Android 环境安装完成（角色: ${ROLE}）"
}

# ── TAP 生命周期管理（仅 --init-images 使用）─────────────────
setup_temp_taps() {
  local n="$INSTANCE" dev
  getent group cvdnetwork >/dev/null 2>&1 || groupadd cvdnetwork

  # 若存在历史残留 TAP，仅在确认无 QEMU/StratoVirt 占用时清理，避免误伤现场
  local existing_taps=()
  for dev in "cvd-mtap-${n}" "cvd-etap-${n}" "cvd-wtap-${n}"; do
    if ip link show dev "$dev" >/dev/null 2>&1; then
      existing_taps+=("$dev")
    fi
  done
  if [ "${#existing_taps[@]}" -gt 0 ]; then
    local busy_vm
    busy_vm="$(( $(pgrep -xc stratovirt 2>/dev/null || true) + $(pgrep -xc qemu-system-aarch64 2>/dev/null || true) ))"
    if [ "$busy_vm" -gt 0 ] && [ "$FORCE" != "true" ]; then
      error "检测到已有 TAP (${existing_taps[*]}) 且存在 ${busy_vm} 个运行中 VM，拒绝覆盖（请先停止或加 --force）"
    fi
    warn "清理残留临时 TAP: ${existing_taps[*]}"
    for dev in "${existing_taps[@]}"; do
      ip addr del 192.168.97.1/30 dev "$dev" 2>/dev/null || true
      ip link set "$dev" down 2>/dev/null || true
      ip tuntap del dev "$dev" mode tap 2>/dev/null || true
    done
  fi

  CREATED_TAPS=()
  NAT_RULE_ADDED_BY_US="false"

  CREATED_TAPS+=("cvd-mtap-${n}")
  ip tuntap add dev "cvd-mtap-${n}" mode tap group cvdnetwork vnet_hdr
  ip link set "cvd-mtap-${n}" up
  ip addr add 192.168.97.1/30 broadcast + dev "cvd-mtap-${n}"
  if ! iptables -w 10 -t nat -C POSTROUTING -s 192.168.97.0/30 -j MASQUERADE 2>/dev/null; then
    iptables -w 10 -t nat -A POSTROUTING -s 192.168.97.0/30 -j MASQUERADE
    NAT_RULE_ADDED_BY_US="true"
  fi

  CREATED_TAPS+=("cvd-etap-${n}")
  ip tuntap add dev "cvd-etap-${n}" mode tap group cvdnetwork vnet_hdr
  ip link set "cvd-etap-${n}" up
  CREATED_TAPS+=("cvd-wtap-${n}")
  ip tuntap add dev "cvd-wtap-${n}" mode tap group cvdnetwork vnet_hdr
  ip link set "cvd-wtap-${n}" up
  info "临时 TAP 接口已创建: cvd-mtap-${n} (192.168.97.1/30), cvd-etap-${n}, cvd-wtap-${n}"
}

cleanup_temp_taps() {
  local n="$INSTANCE" dev
  if [ "$NAT_RULE_ADDED_BY_US" = "true" ]; then
    iptables -w 10 -t nat -D POSTROUTING -s 192.168.97.0/30 -j MASQUERADE 2>/dev/null || true
    NAT_RULE_ADDED_BY_US="false"
  fi
  for dev in "${CREATED_TAPS[@]+"${CREATED_TAPS[@]}"}"; do
    if [ "$dev" = "cvd-mtap-${n}" ]; then
      ip addr del 192.168.97.1/30 dev "$dev" 2>/dev/null || true
    fi
    ip link set "$dev" down 2>/dev/null || true
    ip tuntap del dev "$dev" mode tap 2>/dev/null || true
  done
  CREATED_TAPS=()
}

cleanup_stale_taps_on_uninstall() {
  local n="$INSTANCE" dev removed_mtap="false"
  for dev in "cvd-mtap-${n}" "cvd-etap-${n}" "cvd-wtap-${n}"; do
    if ip link show dev "$dev" >/dev/null 2>&1; then
      if [ "$dev" = "cvd-mtap-${n}" ]; then
        ip addr del 192.168.97.1/30 dev "$dev" 2>/dev/null || true
        removed_mtap="true"
      fi
      ip link set "$dev" down 2>/dev/null || true
      ip tuntap del dev "$dev" mode tap 2>/dev/null || true
    fi
  done
  if [ "$removed_mtap" = "true" ]; then
    iptables -w 10 -t nat -D POSTROUTING -s 192.168.97.0/30 -j MASQUERADE 2>/dev/null || true
  fi
}

cleanup_on_init_exit() {
  if [ -n "$ACTIVE_CF_DIR" ]; then
    stop_manual_cvd_instance "$ACTIVE_CF_DIR" "$ACTIVE_SV_PID" "$ACTIVE_QEMU_PID" >/dev/null 2>&1 || true
    ACTIVE_CF_DIR=""
    ACTIVE_SV_PID=""
    ACTIVE_QEMU_PID=""
  fi
  if [ -n "$ACTIVE_LOG_DIR" ] && [ -d "$ACTIVE_LOG_DIR" ]; then
    rm -rf "$ACTIVE_LOG_DIR" 2>/dev/null || true
    ACTIVE_LOG_DIR=""
  fi
  if [ "${#CREATED_TAPS[@]}" -gt 0 ] || [ "$NAT_RULE_ADDED_BY_US" = "true" ]; then
    cleanup_temp_taps >/dev/null 2>&1 || true
  fi
}

on_init_signal() {
  local code="$1"
  trap - EXIT INT TERM
  warn "收到中断信号，正在清理临时进程与 TAP..."
  cleanup_on_init_exit
  exit "$code"
}

# ── 生成/安装每版本 run_qemu.sh 与 run_stratovirt2.sh ────────
install_version_scripts() {
  local ver="$1" target_dir="$2"
  local src_dir="$SCRIPT_DIR/scripts/android${ver}"
  local sv_default="${STRATOVIRT_DIR}/${STRATOVIRT_VER}/stratovirt"
  if [ -f "$src_dir/run_qemu.sh" ] && [ -f "$src_dir/run_stratovirt2.sh" ]; then
    cp -f "$src_dir/run_qemu.sh" "$target_dir/run_qemu.sh"
    cp -f "$src_dir/run_stratovirt2.sh" "$target_dir/run_stratovirt2.sh"
    if [ "$sv_default" != "/stratovirt-versions/v1.13.1/stratovirt" ]; then
      sed -i "s|/stratovirt-versions/v1.13.1/stratovirt|${sv_default}|g" "$target_dir/run_stratovirt2.sh"
    fi
    chmod 755 "$target_dir/run_qemu.sh" "$target_dir/run_stratovirt2.sh"
    return 0
  fi

  # 独立运行（无同级 scripts/ 目录）时，内置生成对应版本脚本
  local extra_cmdline="" extra_flag_line=""
  case "$ver" in
    14)
      extra_cmdline="arm64.nompam console=hvc0 androidboot.selinux=permissive damon_reclaim.enabled=Y damon_reclaim.min_age=60000000 damon_reclaim.quota_ms=100 damon_reclaim.quota_sz=1073741824 damon_reclaim.quota_reset_interval_ms=1000 damon_reclaim.wmarks_high=900 damon_reclaim.wmarks_mid=700 damon_reclaim.wmarks_low=200 damon_reclaim.wmarks_interval=5000000 page_reporting.page_reporting_order=5"
      ;;
    15)
      extra_cmdline="arm64.nompam console=hvc0 androidboot.selinux=permissive damon_reclaim.enabled=Y damon_reclaim.min_age=60000000 damon_reclaim.quota_ms=100 damon_reclaim.quota_sz=1073741824 damon_reclaim.quota_reset_interval_ms=1000 damon_reclaim.wmarks_high=900 damon_reclaim.wmarks_mid=700 damon_reclaim.wmarks_low=200 damon_reclaim.skip_anon=Y damon_reclaim.wmarks_interval=5000000 page_reporting.page_reporting_order=5"
      extra_flag_line=$'  --enable_host_nfc=false \\\n'
      ;;
    16)
      extra_cmdline="arm64.nompam console=hvc0 androidboot.selinux=permissive binder.impl=c damon_reclaim.enabled=Y damon_reclaim.min_age=60000000 damon_reclaim.quota_ms=100 damon_reclaim.quota_sz=1073741824 damon_reclaim.quota_reset_interval_ms=1000 damon_reclaim.wmarks_high=900 damon_reclaim.wmarks_mid=700 damon_reclaim.wmarks_low=200 damon_reclaim.skip_anon=Y damon_reclaim.wmarks_interval=5000000 page_reporting.page_reporting_order=5"
      ;;
    *)
      error "不支持的 Android 版本: $ver（支持 14/15/16）"
      ;;
  esac

  cat > "$target_dir/run_qemu.sh" <<EOF
#!/bin/bash
set -euo pipefail
HOME="\$PWD" ./bin/launch_cvd \\
  --gpu_mode=guest_swiftshader \\
  --extra_kernel_cmdline="${extra_cmdline}" \\
  --extra_bootconfig_args="androidboot.boot_devices=7fc0000000.pcie" \\
  --start_webrtc=true \\
  --start_gnss_proxy=false \\
  --enable_host_bluetooth=false \\
${extra_flag_line}  --report_anonymous_usage_stats=false \\
  --enable_host_uwb=false \\
  --netsim=false \\
  --netsim_bt=false \\
  --proxy_fastboot=false \\
  --resume=false \\
  --vm_manager=qemu_cli \\
  --use_allocd=false \\
  --cpus=4
EOF

  local hvc_args="" p
  for p in $(seq 1 30); do
    if [ "$ver" != "14" ] && [ "$p" -eq 3 ]; then
      hvc_args+=" -chardev pipe,id=hvc3,path=./cuttlefish/instances/cvd-1/internal/keymaster_fifo_vm -device virtconsole,id=hvc3,chardev=hvc3,nr=3"
    elif [ "$ver" != "14" ] && [ "$p" -eq 4 ]; then
      hvc_args+=" -chardev pipe,id=hvc4,path=./cuttlefish/instances/cvd-1/internal/gatekeeper_fifo_vm -device virtconsole,id=hvc4,chardev=hvc4,nr=4"
    elif [ "$ver" != "14" ] && [ "$p" -eq 10 ]; then
      hvc_args+=" -chardev pipe,id=hvc10,path=./cuttlefish/instances/cvd-1/internal/oemlock_fifo_vm -device virtconsole,id=hvc10,chardev=hvc10,nr=10"
    elif [ "$ver" != "14" ] && [ "$p" -eq 11 ]; then
      hvc_args+=" -chardev pipe,id=hvc11,path=./cuttlefish/instances/cvd-1/internal/keymint_fifo_vm -device virtconsole,id=hvc11,chardev=hvc11,nr=11"
    else
      hvc_args+=" -chardev null,id=hvc${p} -device virtconsole,id=hvc${p},chardev=hvc${p},nr=${p}"
    fi
  done

  cat > "$target_dir/run_stratovirt2.sh" <<EOF
#!/bin/bash
set -euo pipefail
STRATOVIRT_BIN="\${STRATOVIRT_BIN:-${sv_default}}"
[ -x "\$STRATOVIRT_BIN" ] || STRATOVIRT_BIN="/usr/bin/stratovirt"
rm -f /tmp/stratovirt.sock
exec "\$STRATOVIRT_BIN" \\
  -disable-seccomp \\
  -machine virt,gic-version=3,dump-guest-core=off,mem-share=on \\
  -accel kvm -m size=4096M,maxmem=4100M -smp 4,cores=4,threads=1 \\
  -uuid 699acfc4-c8c4-11e7-882b-5065f31dc101 \\
  -drive file=./etc/bootloader_aarch64/bootloader.stratovirt,if=pflash,unit=0,readonly=true \\
  -rtc base=utc -qmp unix:/tmp/stratovirt.sock,server,nowait -cpu host \\
  -drive file=./cuttlefish/instances/cvd-1/os_composite.img,if=none,format=raw,id=drive-virtio-disk0,aio=threads \\
  -device virtio-blk-pci,drive=drive-virtio-disk0,id=virtio-disk0,bus=pcie.0,addr=0x2,bootindex=1 \\
  -drive file=./cuttlefish/instances/cvd-1/persistent_composite.img,if=none,format=raw,id=drive-virtio-disk1,aio=threads \\
  -device virtio-blk-pci,drive=drive-virtio-disk1,id=virtio-disk1,bus=pcie.0,addr=0x3 \\
  -drive file=./cuttlefish/instances/cvd-1/sdcard.img,if=none,format=raw,id=drive-virtio-disk2,aio=threads \\
  -device virtio-blk-pci,drive=drive-virtio-disk2,id=virtio-disk2,bus=pcie.0,addr=0x4 \\
  -boot strict=on -msg timestamp=on \\
  -serial file,path=./cuttlefish/instances/cvd-1/internal/serial-log-file \\
  -device virtio-serial-pci,id=virtio-serial0,bus=pcie.0,addr=0x11,max-ports=31 \\
  -chardev file,id=hvc0,path=./cuttlefish/instances/cvd-1/internal/kernel-log-file \\
  -device virtconsole,id=hvc0,chardev=hvc0,nr=0 ${hvc_args} \\
  -device vhost-vsock-pci,id=vsock0,guest-cid=3,bus=pcie.0,addr=0x6 \\
  -netdev tap,id=hostnet0,ifname=cvd-mtap-\${INSTANCE:-01} -device virtio-net-pci,id=net0,netdev=hostnet0,bus=pcie.0,addr=0x8,mac=00:1a:11:e0:cf:00 \\
  -netdev tap,id=hostnet1,ifname=cvd-etap-\${INSTANCE:-01} -device virtio-net-pci,id=net1,netdev=hostnet1,bus=pcie.0,addr=0x9,mac=00:1a:11:e1:cf:00 \\
  -object rng-random,id=objrng0,filename=/dev/urandom -device virtio-rng-pci,id=rng0,rng=objrng0,bus=pcie.0,addr=0x5,max-bytes=1024,period=2000 \\
  -device virtio-gpu-pci,id=gpu0,bus=pcie.0,addr=0x10,xres=720,yres=1280
EOF
  chmod 755 "$target_dir/run_qemu.sh" "$target_dir/run_stratovirt2.sh"
}

pgrep_cf_proc() {
  local cf_dir="$1" cf_real="$2" proc_name="$3"
  pgrep -f -- "${cf_dir}/bin/${proc_name}" >/dev/null 2>&1 || \
    { [ "$cf_real" != "$cf_dir" ] && pgrep -f -- "${cf_real}/bin/${proc_name}" >/dev/null 2>&1; }
}

kill_cf_qemu() {
  local cf_dir="$1" cf_real="$2"
  pkill -9 -f -- "[q]emu-system-aarch64.*${cf_dir}" 2>/dev/null || true
  if [ "$cf_real" != "$cf_dir" ]; then
    pkill -9 -f -- "[q]emu-system-aarch64.*${cf_real}" 2>/dev/null || true
  fi
  local i=0
  while [ "$i" -lt 10 ]; do
    if ! pgrep -f -- "[q]emu-system-aarch64.*${cf_dir}" >/dev/null 2>&1 && \
       { [ "$cf_real" = "$cf_dir" ] || ! pgrep -f -- "[q]emu-system-aarch64.*${cf_real}" >/dev/null 2>&1; }; then
      break
    fi
    sleep 0.5
    i=$((i + 1))
  done
}

stop_manual_cvd_instance() {
  local cf_dir="$1" sv_pid="${2:-}" qemu_wrapper_pid="${3:-}"
  local cf_real
  cf_real="$(readlink -f "$cf_dir" 2>/dev/null || printf '%s' "$cf_dir")"

  if [ -n "$sv_pid" ] && kill -0 "$sv_pid" 2>/dev/null; then
    kill "$sv_pid" 2>/dev/null || true
    sleep 1
    kill -9 "$sv_pid" 2>/dev/null || true
  fi
  if [ -x "$cf_dir/bin/stop_cvd" ]; then
    (cd "$cf_real" && HOME="$PWD" LD_LIBRARY_PATH="" timeout 15 ./bin/stop_cvd >/dev/null 2>&1 || true)
  fi
  if [ -n "$qemu_wrapper_pid" ] && kill -0 "$qemu_wrapper_pid" 2>/dev/null; then
    kill "$qemu_wrapper_pid" 2>/dev/null || true
    sleep 1
    kill -9 "$qemu_wrapper_pid" 2>/dev/null || true
  fi
  if [ -x "$cf_dir/bin/adb" ]; then
    (cd "$cf_real" && LD_LIBRARY_PATH="" timeout 10 ./bin/adb disconnect 127.0.0.1:6520 >/dev/null 2>&1 || true)
    (cd "$cf_real" && LD_LIBRARY_PATH="" timeout 10 ./bin/adb kill-server >/dev/null 2>&1 || true)
  fi
  # 精确清理手动实例残留（同时兼容软链逻辑路径与物理路径，不影响 orchestrator 管理的沙箱进程）
  pkill -9 -f -- "[q]mp unix:/tmp/stratovirt.sock" 2>/dev/null || true
  pkill -9 -f -- "${cf_dir}/[b]in/" 2>/dev/null || true
  if [ "$cf_real" != "$cf_dir" ]; then
    pkill -9 -f -- "${cf_real}/[b]in/" 2>/dev/null || true
  fi
  kill_cf_qemu "$cf_dir" "$cf_real"
  rm -f /tmp/stratovirt.sock
  sleep 2
}

init_single_android_version() {
  local ver="$1"
  local cf_dir="${CVD_ROOT}/android-${ver}"
  info "=== 初始化 Android ${ver}（目录: ${cf_dir}） ==="
  [ -d "$cf_dir" ] || error "目录不存在: $cf_dir（请先将 Android ${ver} 镜像 zip 与 cvd-host_package.tar.gz 放入该目录）"
  local cf_real
  cf_real="$(readlink -f "$cf_dir")"

  # 开始前清理该目录可能残留的旧手动实例与完整 cuttlefish 运行时目录，避免重跑时旧 FIFO/配置污染
  stop_manual_cvd_instance "$cf_dir"
  rm -rf "$cf_dir/cuttlefish"

  # 1. 解压压缩包（先解压并写入 .unpacked.ok 标记，再安装脚本）
  local img_zip=""
  img_zip="$(pick_latest_match "$cf_dir" "aosp_cf_arm64_only_phone-img-*.zip")"
  if [ "$FORCE_UNPACK" = "true" ] || [ ! -f "$cf_dir/.unpacked.ok" ]; then
    if [ -n "$img_zip" ] && [ -f "$cf_dir/cvd-host_package.tar.gz" ]; then
      rm -f "$cf_dir/.unpacked.ok"
      info "解压 $(basename "$img_zip") 与 cvd-host_package.tar.gz ..."
      (
        cd "$cf_real"
        unzip -oq "$(basename "$img_zip")"
        tar -xf cvd-host_package.tar.gz
      )
      touch "$cf_dir/.unpacked.ok"
    elif [ "$FORCE_UNPACK" = "false" ] && [ -x "$cf_dir/bin/launch_cvd" ] && [ -f "$cf_dir/super.img" ]; then
      warn "未找到完整原始压缩包，但检测到已手动解压文件，继续使用现有目录"
    else
      [ -n "$img_zip" ] || error "未在 $cf_dir 找到 aosp_cf_arm64_only_phone-img-*.zip"
      error "未在 $cf_dir 找到 cvd-host_package.tar.gz"
    fi
  else
    info "检测到已完成解压（.unpacked.ok），跳过解压（如需重解请传 --force-unpack）"
  fi

  [ -x "$cf_dir/bin/launch_cvd" ] || error "缺少 $cf_dir/bin/launch_cvd"
  [ -f "$cf_dir/etc/bootloader_aarch64/bootloader.stratovirt" ] || \
    error "缺少 $cf_dir/etc/bootloader_aarch64/bootloader.stratovirt（请确认使用 boostkit/Kbox-patches dev_Cuttlefish 编译产出）"

  install_version_scripts "$ver" "$cf_dir"

  # 2. 启动 launch_cvd (QEMU) 生成 os_composite.img / persistent_composite.img / sdcard.img / cuttlefish_config.json 与宿主机服务
  local log_dir qemu_log sv_log
  log_dir="$(mktemp -d /tmp/android-init-XXXXXX)"
  chmod 700 "$log_dir"
  ACTIVE_LOG_DIR="$log_dir"
  qemu_log="${log_dir}/qemu-${ver}.log"
  sv_log="${log_dir}/sv-${ver}.log"
  local qemu_pid="" sv_pid=""

  ACTIVE_CF_DIR="$cf_dir"
  ACTIVE_SV_PID=""
  ACTIVE_QEMU_PID=""

  rm -f /tmp/stratovirt.sock
  info "[android-${ver}] 启动 launch_cvd 组装运行时磁盘与宿主机服务..."
  (
    cd "$cf_real"
    echo n | LD_LIBRARY_PATH="" bash ./run_qemu.sh >"$qemu_log" 2>&1
  ) &
  qemu_pid=$!
  ACTIVE_QEMU_PID="$qemu_pid"

  local assemble_start_ts elapsed=0 ready_assemble="false"
  assemble_start_ts="$(date +%s)"
  while [ "$elapsed" -lt 180 ]; do
    if ! kill -0 "$qemu_pid" 2>/dev/null; then
      warn "launch_cvd 进程提前退出，日志尾部 ($qemu_log):"
      tail -n 30 "$qemu_log" >&2 || true
      stop_manual_cvd_instance "$cf_dir" "" "$qemu_pid"
      ACTIVE_CF_DIR=""; ACTIVE_QEMU_PID=""
      error "[android-${ver}] launch_cvd 异常退出（若本节点此前运行过 Android 沙箱导致 vsock 端口被 e2b-orchestrator 占用，可先 systemctl restart e2b-orchestrator 后重试）"
    fi
    if [ -s "$cf_dir/cuttlefish/instances/cvd-1/os_composite.img" ] && \
       [ -s "$cf_dir/cuttlefish/instances/cvd-1/persistent_composite.img" ] && \
       [ -s "$cf_dir/cuttlefish/instances/cvd-1/sdcard.img" ] && \
       [ -s "$cf_dir/cuttlefish/assembly/cuttlefish_config.json" ] && \
       pgrep_cf_proc "$cf_dir" "$cf_real" "socket_vsock_proxy" && \
       pgrep_cf_proc "$cf_dir" "$cf_real" "modem_simulator"; then
      if [ "$ver" = "14" ] || {
         [ -p "$cf_dir/cuttlefish/instances/cvd-1/internal/keymaster_fifo_vm.in" ] && \
         [ -p "$cf_dir/cuttlefish/instances/cvd-1/internal/keymint_fifo_vm.in" ] && \
         pgrep_cf_proc "$cf_dir" "$cf_real" "secure_env";
      }; then
        ready_assemble="true"
        break
      fi
    fi
    sleep 2
    elapsed=$(( $(date +%s) - assemble_start_ts ))
  done

  if [ "$ready_assemble" != "true" ]; then
    warn "launch_cvd 日志尾部 ($qemu_log):"
    tail -n 30 "$qemu_log" >&2 || true
    stop_manual_cvd_instance "$cf_dir" "" "$qemu_pid"
    ACTIVE_CF_DIR=""; ACTIVE_QEMU_PID=""
    error "[android-${ver}] launch_cvd 在 180s 内未就绪（磁盘或宿主机模拟服务未拉起；若此前运行过 Android 沙箱，请先确认 vsock 端口未被占用）"
  fi
  elapsed=$(( $(date +%s) - assemble_start_ts ))
  success "[android-${ver}] launch_cvd 镜像组装与宿主机服务就绪（耗时 ${elapsed}s）"

  # 精确停止本目录关联的 QEMU 进程并确认退出（保留宿主机模拟服务供 StratoVirt 使用）
  kill_cf_qemu "$cf_dir" "$cf_real"
  sleep 2

  # 3. 启动 StratoVirt 并通过 ADB 实机校验（使用真实墙钟耗时）
  if [ "$SKIP_VERIFY" != "true" ]; then
    info "[android-${ver}] 启动 StratoVirt 并等待 ADB/envd/网络/开机就绪（超时 ${BOOT_TIMEOUT}s）..."
    (
      cd "$cf_real"
      exec env LD_LIBRARY_PATH="" INSTANCE="$INSTANCE" STRATOVIRT_BIN="${STRATOVIRT_DIR}/${STRATOVIRT_VER}/stratovirt" bash ./run_stratovirt2.sh >"$sv_log" 2>&1
    ) &
    sv_pid=$!
    ACTIVE_SV_PID="$sv_pid"

    local boot_start_ts boot_elapsed=0 verified="false"
    local last_state="none" last_rel="" last_boot="" last_eth1="" last_buried="" last_listen49983=""
    boot_start_ts="$(date +%s)"
    while [ "$boot_elapsed" -lt "$BOOT_TIMEOUT" ]; do
      if ! kill -0 "$sv_pid" 2>/dev/null; then
        warn "StratoVirt 异常退出，日志尾部 ($sv_log):"
        tail -n 40 "$sv_log" >&2 || true
        stop_manual_cvd_instance "$cf_dir" "$sv_pid" "$qemu_pid"
        ACTIVE_CF_DIR=""; ACTIVE_SV_PID=""; ACTIVE_QEMU_PID=""
        error "[android-${ver}] StratoVirt 启动失败"
      fi
      (cd "$cf_real" && LD_LIBRARY_PATH="" timeout 10 ./bin/adb connect 127.0.0.1:6520 >/dev/null 2>&1 || true)
      last_state="$(cd "$cf_real" && LD_LIBRARY_PATH="" timeout 10 ./bin/adb -s 127.0.0.1:6520 get-state 2>/dev/null | tr -d '\r\n' || true)"
      if [ "$last_state" = "device" ]; then
        last_rel="$(cd "$cf_real" && LD_LIBRARY_PATH="" timeout 10 ./bin/adb -s 127.0.0.1:6520 shell "getprop ro.build.version.release" 2>/dev/null | tr -d '\r\n' || true)"
        last_boot="$(cd "$cf_real" && LD_LIBRARY_PATH="" timeout 10 ./bin/adb -s 127.0.0.1:6520 shell "getprop sys.boot_completed" 2>/dev/null | tr -d '\r\n' || true)"
        last_eth1="$(cd "$cf_real" && LD_LIBRARY_PATH="" timeout 10 ./bin/adb -s 127.0.0.1:6520 shell "ip -br addr show eth1" 2>/dev/null | tr -d '\r' || true)"
        last_buried="$(cd "$cf_real" && LD_LIBRARY_PATH="" timeout 10 ./bin/adb -s 127.0.0.1:6520 shell "ip -br addr show buried_eth0" 2>/dev/null | tr -d '\r' || true)"
        last_listen49983="$(cd "$cf_real" && LD_LIBRARY_PATH="" timeout 10 ./bin/adb -s 127.0.0.1:6520 shell "ss -lntp 2>/dev/null | grep ':49983'" 2>/dev/null | tr -d '\r' || true)"
        if { [ "$last_rel" = "$ver" ] || [[ "$last_rel" == "${ver}."* ]]; } && \
           [ "$last_boot" = "1" ] && \
           grep -Eq '(^|[^0-9])169\.254\.0\.21([^0-9]|$)' <<<"$last_eth1" && \
           grep -Eq '(^|[^0-9])192\.168\.97\.2([^0-9]|$)' <<<"$last_buried" && \
           [ -n "$last_listen49983" ]; then
          boot_elapsed=$(( $(date +%s) - boot_start_ts ))
          success "[android-${ver}] StratoVirt 校验通过（${boot_elapsed}s）: release=${last_rel}, boot_completed=1, eth1=169.254.0.21, buried_eth0=192.168.97.2, envd=:49983"
          verified="true"
          break
        fi
      fi
      sleep 5
      boot_elapsed=$(( $(date +%s) - boot_start_ts ))
    done

    if [ "$verified" != "true" ]; then
      warn "最后一次 ADB 探针状态: state=${last_state:-none} | release=${last_rel:-empty} | boot_completed=${last_boot:-empty} | eth1=${last_eth1:-empty} | buried_eth0=${last_buried:-empty} | envd49983=${last_listen49983:-empty}"
      warn "Android ${ver} kernel log tail:"
      tail -n 30 "$cf_dir/cuttlefish/instances/cvd-1/internal/kernel-log-file" >&2 2>/dev/null || true
      stop_manual_cvd_instance "$cf_dir" "$sv_pid" "$qemu_pid"
      ACTIVE_CF_DIR=""; ACTIVE_SV_PID=""; ACTIVE_QEMU_PID=""
      error "[android-${ver}] StratoVirt 启动校验超时（${BOOT_TIMEOUT}s）"
    fi
  else
    warn "[android-${ver}] 已跳过 StratoVirt+ADB 校验（--skip-verify）"
  fi

  # 4. 干净停机清场
  stop_manual_cvd_instance "$cf_dir" "$sv_pid" "$qemu_pid"
  ACTIVE_CF_DIR=""; ACTIVE_SV_PID=""; ACTIVE_QEMU_PID=""
  rm -rf "$log_dir"
  ACTIVE_LOG_DIR=""

  # 5. 原子归档 firmware（bootloader.stratovirt 来自 cvd-host_package.tar.gz；persistent.img 来自 launch_cvd）
  mkdir -p "${FIRMWARE_ROOT}/android-${ver}"
  atomic_copy_file "$cf_dir/etc/bootloader_aarch64/bootloader.stratovirt" "${FIRMWARE_ROOT}/android-${ver}/bootloader.stratovirt"
  atomic_copy_file "$cf_dir/cuttlefish/instances/cvd-1/persistent_composite.img" "${FIRMWARE_ROOT}/android-${ver}/persistent.img"

  success "[android-${ver}] 产物已就绪:"
  ls -lh \
    "${FIRMWARE_ROOT}/android-${ver}/bootloader.stratovirt" \
    "${FIRMWARE_ROOT}/android-${ver}/persistent.img" \
    "$cf_dir/cuttlefish/instances/cvd-1/os_composite.img" \
    "$cf_dir/cuttlefish/assembly/cuttlefish_config.json"
}

action_init_images() {
  [ "$ROLE" = "master" ] || error "--init-images 仅在主节点执行（不要传 --role worker）"
  local active_sv
  active_sv="$(pgrep -xc stratovirt 2>/dev/null || true)"
  if [ "${active_sv:-0}" -gt 0 ] && [ "$FORCE" != "true" ]; then
    error "检测到 ${active_sv} 个运行中的 stratovirt 进程，请先销毁活动沙箱再执行 --init-images（避免影响在线沙箱；如确认安全可加 --force）"
  fi

  info "=== [master] 开始批量初始化 Android 镜像（版本: ${VERSIONS}） ==="
  check_cuttlefish_prereqs
  [ -x /usr/bin/qemu-system-aarch64 ] || error "缺少 /usr/bin/qemu-system-aarch64，请先在主节点执行 --install"
  trap 'cleanup_on_init_exit' EXIT
  trap 'on_init_signal 130' INT
  trap 'on_init_signal 143' TERM
  setup_temp_taps
  local ver
  for ver in "${VERSION_LIST[@]}"; do
    init_single_android_version "$ver"
  done
  cleanup_on_init_exit
  trap - EXIT INT TERM
  success "全部版本（${VERSIONS}）镜像初始化与校验完成，临时 TAP 已清理"
}

# ── 从 .env 纯文本只读解析 Harbor 默认配置（不执行 shell 代码、保留密码中的 $/#；优先级：CLI > 环境变量 > .env > 内置默认）──
load_defaults_from_env_file() {
  local env_registry="" env_project="" env_user="" env_pass="" parsed_out=""
  if [ ! -f "$ENV_FILE" ]; then
    if [ "$ENV_FILE_EXPLICIT" = "true" ]; then
      error "指定的 .env 文件不存在: ${ENV_FILE}"
    fi
  else
    command -v python3 >/dev/null 2>&1 || error "解析 ${ENV_FILE} 需要 python3"
    if parsed_out="$(python3 - "$ENV_FILE" <<'PYEOF'
import ipaddress
import re
import shlex
import sys
from pathlib import Path
from urllib.parse import urlsplit

env_path = Path(sys.argv[1])
try:
    text = env_path.read_text(encoding="utf-8", errors="replace")
except OSError as exc:
    print(f"读取 .env 失败: {exc}", file=sys.stderr)
    sys.exit(1)

line_re = re.compile(r"^\s*(?:export\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(.*)$")
raw_map = {}

for raw_line in text.splitlines():
    line = raw_line.rstrip("\r").strip()
    if not line or line.startswith("#"):
        continue
    m = line_re.match(line)
    if not m:
        continue
    key, rhs = m.group(1), m.group(2).strip()
    if not rhs:
        val = ""
    elif rhs[0] == "'":
        end = rhs.find("'", 1)
        val = rhs[1:end] if end != -1 else rhs[1:]
    elif rhs[0] == '"':
        buf = []
        i = 1
        while i < len(rhs):
            ch = rhs[i]
            if ch == "\\" and i + 1 < len(rhs) and rhs[i + 1] in ('"', "\\"):
                buf.append(rhs[i + 1])
                i += 2
                continue
            if ch == '"':
                break
            buf.append(ch)
            i += 1
        val = "".join(buf)
    else:
        val = re.sub(r"\s+#.*$", "", rhs).strip()
    raw_map[key] = val

secret_keys = {"HARBOR_PASSWORD", "HARBOR_PASS"}
var_ref_re = re.compile(r"\$\{([A-Za-z_][A-Za-z0-9_]*)\}|\$([A-Za-z_][A-Za-z0-9_]*)")

def expand_safe(key: str) -> str:
    val = raw_map.get(key, "")
    if key in secret_keys or "$" not in val:
        return val.strip()
    for _ in range(3):
        def repl(m):
            ref = m.group(1) or m.group(2)
            return raw_map.get(ref, m.group(0))
        new_val = var_ref_re.sub(repl, val)
        if new_val == val:
            break
        val = new_val
    return val.strip()

def clean_endpoint(raw: str, default_port: int) -> str:
    val = (raw or "").strip()
    if not val:
        return ""
    if "://" not in val:
        try:
            ipaddress.ip_address(val)
            if ":" in val:
                val = f"[{val}]"
        except ValueError:
            pass
        probe = f"https://{val}"
    else:
        probe = val
    try:
        parsed = urlsplit(probe)
    except ValueError:
        return ""
    host = parsed.hostname
    if not host:
        return ""
    try:
        port = parsed.port
    except ValueError:
        return ""
    if port is None:
        port = default_port
    if ":" in host and not host.startswith("["):
        host = f"[{host}]"
    return f"{host}:{port}"

raw_port = expand_safe("HARBOR_HTTPS_PORT")
port = int(raw_port) if raw_port.isdigit() and 1 <= int(raw_port) <= 65535 else 30443
server_ips = expand_safe("SERVER_IPS")
first_ip = re.split(r"[\s,]+", server_ips)[0].strip() if server_ips else ""

reg = ""
for cand in (
    expand_safe("HARBOR_HOST"),
    expand_safe("SERVER_IP"),
    first_ip,
    expand_safe("HOST_IP"),
    expand_safe("NODE_LOCAL_IP"),
    expand_safe("LOCAL_IP"),
    expand_safe("GCP_DOCKER_REPOSITORY_NAME"),
):
    reg = clean_endpoint(cand, port)
    if reg:
        break

proj = expand_safe("HARBOR_PROJECT") or expand_safe("REGISTRY_PROJECT")
user = expand_safe("HARBOR_USERNAME") or expand_safe("HARBOR_USER")
pwd = raw_map.get("HARBOR_PASSWORD") or raw_map.get("HARBOR_PASS") or ""

print(f"env_registry={shlex.quote(reg)}")
print(f"env_project={shlex.quote(proj)}")
print(f"env_user={shlex.quote(user)}")
print(f"env_pass={shlex.quote(pwd)}")
PYEOF
    )"; then
      eval "$parsed_out"
    else
      if [ "$ENV_FILE_EXPLICIT" = "true" ]; then
        error "解析指定的 .env 文件失败: ${ENV_FILE}"
      fi
      warn "解析 ${ENV_FILE} 失败，将改用命令行参数或环境变量"
    fi
  fi

  REGISTRY="${REGISTRY:-$env_registry}"
  HARBOR_PROJECT="${HARBOR_PROJECT:-${env_project:-e2b-orchestration}}"
  HARBOR_USER="${HARBOR_USER:-${env_user:-admin}}"
  HARBOR_PASS="${HARBOR_PASS:-$env_pass}"
}

# ── 动作 4: --push-images ────────────────────────────────────
action_push_images() {
  [ "$ROLE" = "master" ] || error "--push-images 仅在主节点执行（不要传 --role worker）"
  load_defaults_from_env_file
  [ -n "$REGISTRY" ] || error "--push-images 无法从 ${ENV_FILE} 解析 Harbor 地址，请显式传入 --registry <Harbor_IP>:30443"
  [ -n "$HARBOR_PROJECT" ] || error "--push-images Harbor 项目名不能为空，请显式传入 --harbor-project"
  [ -n "$HARBOR_USER" ] || error "--push-images Harbor 用户名不能为空，请显式传入 --harbor-user"
  ensure_oras_installed
  if [ -n "$HARBOR_PASS" ]; then
    info "登录 Harbor: $REGISTRY (user=$HARBOR_USER)"
    printf '%s\n' "$HARBOR_PASS" | oras login "$REGISTRY" -u "$HARBOR_USER" --password-stdin --insecure
  else
    warn "未在参数、环境变量或 ${ENV_FILE} 中检测到 Harbor 密码，将尝试复用已登录凭证或匿名推送"
  fi

  local ver
  for ver in "${VERSION_LIST[@]}"; do
    local img_dir="${CVD_ROOT}/android-${ver}/cuttlefish/instances/cvd-1"
    local img="${img_dir}/os_composite.img"
    [ -s "$img" ] || error "待推送镜像不存在: $img（请先执行 --init-images）"
    local ref="${REGISTRY}/${HARBOR_PROJECT}/android-os-${ver}:${IMAGE_TAG}"
    info "推送 Android ${ver} 镜像 -> ${ref}"
    (
      cd "$img_dir"
      oras push --insecure "$ref" --disable-path-validation \
        "os_composite.img:application/vnd.e2b.raw.image"
    )
    success "已推送: $ref"
  done
  info "Harbor 仓库列表（${REGISTRY}/${HARBOR_PROJECT}）:"
  local repo_list
  if repo_list="$(oras repo ls "${REGISTRY}/${HARBOR_PROJECT}" --insecure 2>&1)"; then
    grep "android-os" <<<"$repo_list" || true
  else
    warn "查询 Harbor 仓库列表失败: ${repo_list}"
  fi
}

# ── 动作 5: --status（只读巡检）──────────────────────────────
action_status() {
  local active_sv
  active_sv="$(pgrep -xc stratovirt 2>/dev/null || true)"
  echo "=== KASandbox Android 节点状态（角色: ${ROLE}） ==="
  echo "RPM stratovirt      : $(rpm -q stratovirt >/dev/null 2>&1 && rpm -q stratovirt || echo '未安装')"
  echo "RPM cuttlefish-base : $(rpm -q cuttlefish-base >/dev/null 2>&1 && rpm -q cuttlefish-base || echo '未安装')"
  echo "RPM KASandbox       : $(rpm -q KASandbox >/dev/null 2>&1 && rpm -q KASandbox || echo '未安装')"
  echo "StratoVirt 二进制   : $(ls -l "${STRATOVIRT_DIR}/${STRATOVIRT_VER}/stratovirt" 2>/dev/null || echo '缺失')"
  if [ "$ROLE" = "master" ]; then
    echo "QEMU (主节点)       : $([ -x /usr/bin/qemu-system-aarch64 ] && echo '/usr/bin/qemu-system-aarch64' || echo '未安装')"
    echo "ORAS (主节点)       : $(command -v oras >/dev/null 2>&1 && get_oras_version oras || echo '未安装')"
  fi
  echo "当前会话用户组      : $(id -Gn)"
  echo "e2b-orchestrator    : $(systemctl is-active e2b-orchestrator 2>/dev/null || echo '未运行')"
  echo "活动 StratoVirt 进程: ${active_sv:-0}"

  local existing_dirs=() d disk_summary="(空)"
  for d in "$CVD_ROOT" "$FIRMWARE_ROOT" "$CACHE_DIR"; do
    if [ -L "$d" ] && [ -d "$d" ]; then
      existing_dirs+=("${d}/.")
    elif [ -e "$d" ]; then
      existing_dirs+=("$d")
    fi
  done
  if [ "${#existing_dirs[@]}" -gt 0 ]; then
    disk_summary="$(du -sh "${existing_dirs[@]}" 2>/dev/null | tr '\n' ' ' || true)"
    [ -n "$disk_summary" ] || disk_summary="(空)"
  fi
  echo "数据目录磁盘占用    : ${disk_summary}"

  echo "各版本产物检查 (${VERSIONS}):"
  local ver
  for ver in "${VERSION_LIST[@]}"; do
    local ok_fw="缺失" ok_cfg="缺失" ok_img="缺失"
    [ -s "${FIRMWARE_ROOT}/android-${ver}/bootloader.stratovirt" ] && [ -s "${FIRMWARE_ROOT}/android-${ver}/persistent.img" ] && ok_fw="就绪"
    [ -s "${CVD_ROOT}/android-${ver}/cuttlefish/assembly/cuttlefish_config.json" ] && [ -x "${CVD_ROOT}/android-${ver}/bin/socket_vsock_proxy" ] && ok_cfg="就绪"
    if [ "$ROLE" = "master" ]; then
      [ -s "${CVD_ROOT}/android-${ver}/cuttlefish/instances/cvd-1/os_composite.img" ] && ok_img="就绪"
      printf "  android-%-2s | firmware=%s | cvd-host-packages=%s | os_composite=%s\n" "$ver" "$ok_fw" "$ok_cfg" "$ok_img"
    else
      printf "  android-%-2s | firmware=%s | cvd-host-packages=%s\n" "$ver" "$ok_fw" "$ok_cfg"
    fi
  done
}

# ── 动作 6: --uninstall（干净移除本脚本安装的 Android 使能）───
action_uninstall() {
  info "=== 卸载本节点 KASandbox Android 使能 ==="
  local active_sv active_fc
  active_sv="$(pgrep -xc stratovirt 2>/dev/null || true)"
  if [ "${active_sv:-0}" -gt 0 ] && [ "$FORCE" != "true" ]; then
    error "检测到 ${active_sv} 个运行中的 stratovirt 进程，请先销毁活动沙箱（或加 --force 强制卸载）"
  fi

  cleanup_stale_taps_on_uninstall || true
  rm -f /tmp/stratovirt.sock /tmp/android-init-qemu-*.log /tmp/android-init-sv-*.log

  if [ "$KEEP_RPMS" != "true" ]; then
    rm -f "${STRATOVIRT_DIR}/${STRATOVIRT_VER}/stratovirt"
    rmdir "${STRATOVIRT_DIR}/${STRATOVIRT_VER}" "${STRATOVIRT_DIR}" 2>/dev/null || true
    if rpm -q stratovirt >/dev/null 2>&1; then
      dnf remove -y stratovirt
    fi
  else
    info "已开启 --keep-rpms，保留 stratovirt RPM 与 ${STRATOVIRT_DIR}/${STRATOVIRT_VER}/stratovirt"
  fi
  info "保留外部前置包 cuttlefish-base、工具（oras/qemu/slirp4netns、/usr/bin/qemu-system-aarch64）与 ${ENV_FILE} 未修改（如需移除 cuttlefish-base 请手动执行 dnf remove -y cuttlefish-base）"

  if [ "$PURGE_DATA" = "true" ]; then
    assert_safe_dir "$CVD_ROOT" "CVD_ROOT"
    assert_safe_dir "$FIRMWARE_ROOT" "FIRMWARE_ROOT"
    assert_safe_dir "$CACHE_DIR" "CACHE_DIR"

    local script_dir_resolved cache_dir_resolved
    script_dir_resolved="$(normalize_path_resolved "$SCRIPT_DIR")"
    cache_dir_resolved="$(normalize_path_resolved "$CACHE_DIR")"
    if [ "$cache_dir_resolved" = "$script_dir_resolved" ]; then
      error "拒绝清理与脚本所在目录相同的 CACHE_DIR: ${CACHE_DIR}"
    fi

    info "清理指定版本 Android 产物目录（版本: ${VERSIONS}）与缓存目录（${CACHE_DIR}）"
    local ver d
    for ver in "${VERSION_LIST[@]}"; do
      rm -rf "${CVD_ROOT}/android-${ver}" "${FIRMWARE_ROOT}/android-${ver}"
    done
    if mountpoint -q "$CACHE_DIR" 2>/dev/null; then
      warn "缓存目录 ${CACHE_DIR} 是挂载点，仅清理其中的缓存安装包"
      rm -f "${CACHE_DIR}"/*.rpm "${CACHE_DIR}"/oras_*.tar.gz
    else
      rm -rf "$CACHE_DIR"
    fi
    # 仅在非软链、非挂载点且为空时删除父目录（保护独立挂载盘、软链及共享 /firmware 中的非 Android 固件）
    for d in "$CVD_ROOT" "$FIRMWARE_ROOT"; do
      if [ -d "$d" ] && [ ! -L "$d" ] && ! mountpoint -q "$d" 2>/dev/null; then
        rmdir "$d" 2>/dev/null || true
      fi
    done
  else
    info "保留数据目录（如需彻底删除请加 --purge-data）"
  fi

  if systemctl cat e2b-orchestrator.service >/dev/null 2>&1 && systemctl is-active --quiet e2b-orchestrator; then
    active_fc="$(pgrep -xc firecracker 2>/dev/null || true)"
    active_sv="$(pgrep -xc stratovirt 2>/dev/null || true)"
    if [ "${active_fc:-0}" -gt 0 ] || [ "${active_sv:-0}" -gt 0 ]; then
      warn "检测到运行中沙箱进程（firecracker=${active_fc:-0}, stratovirt=${active_sv:-0}），跳过重启 e2b-orchestrator 以避免影响在线沙箱"
    else
      systemctl restart e2b-orchestrator
      sleep 2
      systemctl is-active --quiet e2b-orchestrator || error "卸载后 e2b-orchestrator 启动异常，请检查日志"
      success "e2b-orchestrator 运行正常"
    fi
  fi
  success "Android 使能卸载完成"
}

# ── 主入口 ───────────────────────────────────────────────────
main() {
  parse_args "$@"

  if [ "$DO_STATUS" = "true" ] && [ "$DO_DOWNLOAD" = "false" ] && [ "$DO_INSTALL" = "false" ] && \
     [ "$DO_INIT_IMAGES" = "false" ] && [ "$DO_PUSH_IMAGES" = "false" ] && [ "$DO_UNINSTALL" = "false" ]; then
    action_status
    exit 0
  fi

  require_root
  [ "$DO_UNINSTALL" = "true" ] || require_arm64

  if [ "$DO_DOWNLOAD" = "true" ]; then action_download; fi
  if [ "$DO_INSTALL" = "true" ]; then action_install; fi
  if [ "$DO_INIT_IMAGES" = "true" ]; then action_init_images; fi
  if [ "$DO_PUSH_IMAGES" = "true" ]; then action_push_images; fi
  if [ "$DO_UNINSTALL" = "true" ]; then action_uninstall; fi
  if [ "$DO_STATUS" = "true" ]; then action_status; fi
}

main "$@"
