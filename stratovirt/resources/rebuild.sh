#!/bin/bash
# Build the Linux guest kernel used by StratoVirt Linux sandboxes.
#
# Firecracker keeps using the stock E2B microVM kernel in /fc-kernels.
# StratoVirt boots Linux on aarch64 virt (PL011 console) and x86_64 q35
# (8250 console) with PCI devices, so it needs the same kernel source and E2B
# config with the corresponding PCI/console fragment applied on top.

set -eu -o pipefail

PS4='+\t '

cd "$(dirname "$0")"
RESOURCES_DIR=$PWD
HOST_ARCH=$(uname -m)
ARCH=${TARGET_ARCH:-$HOST_ARCH}
OUTPUT_DIR=$RESOURCES_DIR/$ARCH
LINUX_SRC=$RESOURCES_DIR/linux

KERNEL_REPO=${KERNEL_REPO:-https://github.com/amazonlinux/linux.git}

function die {
    echo "[ERROR] $*" >&2
    exit 1
}

function say {
    echo "[INFO] $*"
}

# Kernel source tag and commit for each supported kernel version. They are the
# same source the stock /fc-kernels/vmlinux-<version>/vmlinux.bin was built from.
function kernel_tag {
    case $1 in
        6.1.158) echo "microvm-kernel-6.1.158-15.288.amzn2023" ;;
        *) die "Unsupported kernel version: '$1'. Please use \`$0 help\` for help." ;;
    esac
}

function kernel_commit {
    case $1 in
        6.1.158) echo "c2b7f640ec01cb093c6ba9e08b7ebcb400741bb4" ;;
    esac
}

function check_dependencies {
    local missing=()
    local cmd
    for cmd in bc bison flex gcc git make perl; do
        command -v "$cmd" >/dev/null 2>&1 || missing+=("$cmd")
    done
    [ ${#missing[@]} -eq 0 ] || die "Missing build tools: ${missing[*]} (also need the openssl and libelf development headers)"
}

# Clone the pinned tag into ./linux when the directory does not exist.
function prepare_source {
    local version=$1
    local tag commit head
    tag=$(kernel_tag "$version")
    commit=$(kernel_commit "$version")

    if [ ! -d "$LINUX_SRC" ]; then
        say "Cloning $KERNEL_REPO $tag into $LINUX_SRC"
        git clone --depth 1 --branch "$tag" "$KERNEL_REPO" "$LINUX_SRC"
    fi

    head=$(git -C "$LINUX_SRC" rev-parse HEAD)
    [ "$head" = "$commit" ] || die "$LINUX_SRC is at $head, expected $tag ($commit)"
    [ -z "$(git -C "$LINUX_SRC" status --porcelain)" ] || die "$LINUX_SRC has local changes"
}

# olddefconfig drops options whose dependencies are missing without an error,
# so check that every option of the fragment made it into the final config.
function check_config {
    local fragment=$1
    local config=$2
    local line name
    while IFS= read -r line; do
        case $line in
            CONFIG_*=*)
                grep -qx "$line" "$config" || die "$line is not set in $config"
                ;;
            "# CONFIG_"*" is not set")
                name=${line#"# "}
                name=${name%" is not set"}
                if grep -q "^$name=" "$config"; then
                    die "$name must be disabled in $config"
                fi
                ;;
        esac
    done <"$fragment"
}

function build_kernel {
    local version=$1
    local kernel_arch base fragment make_target boot_image
    case $ARCH in
        aarch64)
            kernel_arch=arm64
            base="$RESOURCES_DIR/guest_configs/e2b-aarch64-$version.config"
            fragment="$RESOURCES_DIR/guest_configs/stratovirt-virt-aarch64.config"
            make_target=Image
            boot_image=arch/arm64/boot/Image
            ;;
        x86_64)
            kernel_arch=x86_64
            base="$RESOURCES_DIR/guest_configs/e2b-x86_64-$version.config"
            fragment="$RESOURCES_DIR/guest_configs/stratovirt-q35-x86_64.config"
            make_target=bzImage
            boot_image=arch/x86/boot/bzImage
            ;;
        *)
            die "Unsupported target architecture: '$ARCH' (expected aarch64 or x86_64)."
            ;;
    esac

    local build_dir="$OUTPUT_DIR/build-$version"
    local out_dir="$OUTPUT_DIR/vmlinux-$version"
    local make_args=(-C "$LINUX_SRC" O="$build_dir" ARCH="$kernel_arch")

    [ -f "$base" ] || die "Missing base config $base"
    if [ "$ARCH" != "$HOST_ARCH" ] && [ -z "${CROSS_COMPILE:-}" ]; then
        die "Cross-building $ARCH on $HOST_ARCH requires CROSS_COMPILE."
    fi
    [ -z "${CROSS_COMPILE:-}" ] || make_args+=(CROSS_COMPILE="$CROSS_COMPILE")

    # Keep the embedded build banner stable between builds of the same source.
    export KBUILD_BUILD_USER=kasandbox
    export KBUILD_BUILD_HOST=stratovirt
    KBUILD_BUILD_TIMESTAMP=$(git -C "$LINUX_SRC" log -1 --format=%cd --date=rfc2822)
    export KBUILD_BUILD_TIMESTAMP

    mkdir -p "$build_dir" "$out_dir"
    # Later values override earlier ones; olddefconfig resolves the rest.
    cat "$base" "$fragment" >"$build_dir/.config"
    make "${make_args[@]}" olddefconfig
    check_config "$fragment" "$build_dir/.config"
    make "${make_args[@]}" -j "$(nproc)" "$make_target"

    cp -v "$build_dir/$boot_image" "$out_dir/vmlinux.bin"
    cp -v "$build_dir/.config" "$out_dir/vmlinux.bin.config"
    (cd "$out_dir" && sha256sum vmlinux.bin | tee vmlinux.bin.sha256)
}

function print_help {
    cat <<EOF
StratoVirt Linux guest kernel build script

Usage: $(basename "$0") [<command>] [<command args>]

Available commands:

    kernels [version] (default)
        Build the StratoVirt Linux guest kernel. The only supported version
        is 6.1.158, which is also the default.

        The output is $OUTPUT_DIR/vmlinux-<version>/vmlinux.bin. Install it as
        /stratovirt-kernels/vmlinux-<version>/vmlinux.bin on the host, or ship
        it as bin/vmlinux-stratovirt.bin in the deployment package so that
        deploy/init-client.sh installs it.

    help
        Displays the help message and exits.

Environment:

    KERNEL_REPO    Kernel git repository (default: $KERNEL_REPO).
    TARGET_ARCH    Target architecture: aarch64 or x86_64 (default: host arch).
    CROSS_COMPILE  Cross compiler prefix when TARGET_ARCH differs from host arch.
EOF
}

function main {
    local version=6.1.158

    if [ $# -gt 0 ]; then
        case $1 in
            kernels)
                shift
                [ $# -le 1 ] || die "Too many arguments in '$(basename "$0") kernels' command. Please use \`$0 help\` for help."
                [ $# -eq 0 ] || version=$1
                ;;
            help)
                print_help
                exit 0
                ;;
            *)
                die "Unknown command: '$1'. Please use \`$0 help\` for help."
                ;;
        esac
    fi

    kernel_tag "$version" >/dev/null
    check_dependencies
    set -x
    prepare_source "$version"
    build_kernel "$version"
}

main "$@"
