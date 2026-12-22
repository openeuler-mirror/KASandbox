# E2B with StratoVirt for Android Sandbox User Guide

This document explains how to prepare an E2B Android template runtime environment on an arm64 node using a customized Cuttlefish Android image (Android 14/15/16) and `cvd-host_package`, and how to verify the template and sandbox with the E2B SDK.

## 1. Prerequisites

Prepare the following files, software, and directories:

| **Item** | **Description** |
|----|----|
| Android image | aosp_cf_arm64_only_phone-img-eng.android-build.zip |
| Cuttlefish host package | cvd-host_package.tar.gz |
| StratoVirt | Installed via RPM, then copied to /stratovirt-versions/v1.13.1/stratovirt |
| QEMU | Used by launch_cvd to initialize runtime files |
| Container image tool | oras installed and Harbor reachable |

Obtain multi-version images and Cuttlefish host packages from the following path. Different branches correspond to different Android versions. Note that the clone requires LFS. See the README in the code repository.

[cvd-host-packages-and-images - AtomGit](https://atomgit.com/h3288824963/cvd-host-packages-and-images)

```bash
git clone https://atomgit.com/h3288824963/cvd-host-packages-and-images.git
cd cvd-host-packages-and-images

## One-time download of all LFS files referenced by remote branches (does not switch the working tree).
yum install git-lfs
git lfs fetch --all

## You can then switch to any branch freely; the LFS files are already in place.
git checkout android14  ## The same applies to android15/android16.
```

Create the /cvd-host-packages directory and place the code cloned from the three branches into separate subdirectories under it:

```bash
mkdir /cvd-host-packages
cd /cvd-host-packages
mkdir android-{14,15,16}

## Environment variables set with the export command are valid only in the current terminal (shell) session.
export ANDROID_VERSION=14  # Set to 15 or 16 for other versions.
export CF_DIR="/cvd-host-packages/android-${ANDROID_VERSION}"
export INSTANCE=01
export LD_LIBRARY_PATH=   ## You must do this before running Cuttlefish commands on the host; otherwise system libraries from the environment variables pollute the path and the internal lib64 is not used.
```

### Installing QEMU

```bash
dnf install -y qemu
cp /usr/bin/qemu-kvm /usr/bin/qemu-system-aarch64
```

### Preparing the Cuttlefish environment

Obtain cuttlefish-base.zip from the following link:

[u_boot_product - AtomGit](https://atomgit.com/super55/u_boot_product)

```bash
unzip -q cuttlefish-base.zip

cd cuttlefish-base

./setup_cuttlefish_env.sh

newgrp cuttlefish

groups

usermod -aG kvm,render,cuttlefish root
```

After the script finishes, run `groups` in a new session to confirm that the kvm, cuttlefish, and cvdnetwork groups are present.

### Preparing StratoVirt

1\. Obtain the StratoVirt RPM from the latest daily build everything directory at [121.36.84.172/dailybuild/EBS-openEuler-24.03-LTS-SP3/](http://121.36.84.172/dailybuild/EBS-openEuler-24.03-LTS-SP3/) and install it.

```bash
# Install the RPM package with dnf and let it resolve dependencies automatically.
dnf install -y ./stratovirt-2.4.0-13.oe2403sp3.aarch64.rpm
```

2\. Create the /stratovirt-versions/v1.13.1/ directory, copy the /usr/bin/stratovirt binary into it, and change the permission to 755.

```bash
mkdir -p /stratovirt-versions/v1.13.1/
cd /stratovirt-versions/v1.13.1/
cp /usr/bin/stratovirt ./
chmod 755 /stratovirt-versions/v1.13.1/stratovirt
```

## 2. Creating TAP Network Interfaces

Android boot requires one mobile network TAP interface and two additional TAP interfaces. The following script creates the interfaces for instance 01.

```bash
#!/bin/bash

N="${INSTANCE:-01}"
groupadd cvdnetwork
# Mobile network TAP: config_server uses the IP address of this interface.
ip tuntap add dev "cvd-mtap-${N}" mode tap group cvdnetwork vnet_hdr
ip link set "cvd-mtap-${N}" up
ip addr add 192.168.97.1/30 broadcast + dev "cvd-mtap-${N}"

if ! iptables -t nat -C POSTROUTING -s 192.168.97.0/30 -j MASQUERADE 2>/dev/null; then
  iptables -t nat -A POSTROUTING -s 192.168.97.0/30 -j MASQUERADE
fi

# Additional network TAP: used by QEMU/StratoVirt and requires no IP configuration.
ip tuntap add dev "cvd-etap-${N}" mode tap group cvdnetwork vnet_hdr
ip link set "cvd-etap-${N}" up
ip tuntap add dev "cvd-wtap-${N}" mode tap group cvdnetwork vnet_hdr
ip link set "cvd-wtap-${N}" up

# Verification.
ip addr show "cvd-mtap-${N}" | grep 'inet '
ip tuntap show | grep "cvd-mtap-${N}"
ip tuntap show | grep "cvd-etap-${N}"
ip tuntap show | grep "cvd-wtap-${N}"
```

If the interfaces already exist, or you need to clean up interfaces left by a previous failed attempt, run the following script first and then run the creation script again.

```bash
#!/bin/bash

N="${INSTANCE:-01}"

iptables -t nat -D POSTROUTING -s 192.168.97.0/30 -j MASQUERADE 2>/dev/null

ip addr del 192.168.97.1/30 dev "cvd-mtap-${N}"
ip link set "cvd-mtap-${N}" down
ip tuntap del dev "cvd-mtap-${N}" mode tap

ip link set "cvd-etap-${N}" down
ip tuntap del dev "cvd-etap-${N}" mode tap

ip link set "cvd-wtap-${N}" down
ip tuntap del dev "cvd-wtap-${N}" mode tap

ip tuntap show | grep "cvd-mtap-${N}" || echo "cvd-mtap-${N} has been deleted."
ip tuntap show | grep "cvd-etap-${N}" || echo "cvd-etap-${N} has been deleted."
ip tuntap show | grep "cvd-wtap-${N}" || echo "cvd-wtap-${N} has been deleted."
```

## 3. Extracting Cuttlefish Files

Create a working directory, place both archives in it, and extract them:

```bash
mkdir -p "$CF_DIR"
cd "$CF_DIR"

unzip aosp_cf_arm64_only_phone-img-eng.android-build.zip
tar -xzvf cvd-host_package.tar.gz
```

After extraction, the directory should contain Cuttlefish files such as bin/launch_cvd, bin/adb, and etc/bootloader_aarch64/bootloader.qemu.

Note that you need to obtain bootloader.stratovirt for the corresponding Android version from [u_boot_product - AtomGit](https://atomgit.com/super55/u_boot_product) and place it in the `/$CF_DIR/etc/bootloader_aarch64/` directory.

## 4. Initializing and Verifying Android with Cuttlefish, QEMU, and StratoVirt

Start Cuttlefish in `$CF_DIR`. This step boots Android with the QEMU backend and also generates the runtime disk files required for the subsequent StratoVirt boot.

**Note:**

When starting different Android versions here, use the corresponding version of run_qemu.sh and run_stratovirt2.sh. Obtain the latest script versions from [cvd-host-packages-and-images - AtomGit](https://atomgit.com/h3288824963/cvd-host-packages-and-images).

```bash
bash run_qemu.sh
#Open another terminal to check whether QEMU and the host-side emulation services started successfully.
ps aux|grep "$CF_DIR"
#Confirm that the host emulation services are up. After trimming, versions 15 and 16 currently keep only modem, vsock_proxy, and secure_env. For versions 14 and 15, run_qemu.sh can start the QEMU process normally; open another terminal, kill the QEMU process, and run run_stratovirt2.sh.
#For version 16, the sensor_fifo_vm (hvc13) pipe has no control switch such as --start_gnss_proxy=false, so the QEMU process fails to start. This does not affect the result; open another terminal and start the StratoVirt process for verification.
bash run_stratovirt2.sh
```

Open a new terminal, connect to the device, and check the Android state:

```bash
cd "$CF_DIR"

./bin/adb connect 127.0.0.1:6520
./bin/adb devices
./bin/adb shell
```

If `devices` shows the device as offline, check the kernel state with `cat ${CF_DIR}/cuttlefish/instances/cvd-1/internal/kernel-log-file`.

In the Android shell, check the network and envd:

```bash
ifconfig
ss -lntp | grep ':49983'
```

Expect `buried_eth0` to have the address 192.168.97.2 (Android 14) \| 255.255.255.255 (Android 15 and 16), `eth1` to have the address 169.254.0.21, and envd to listen on port 49983.

## 5. Preparing E2B Node Files

### 5.1 Preparing the Firmware Directory

Create /firmware and copy the persistent disk from `$CF_DIR`. In the firmware directory, persistent_composite.img uses persistent.img as its file name.

Also download bootloader.stratovirt for the corresponding Android version from [u_boot_product - AtomGit](https://atomgit.com/super55/u_boot_product) and place it in the /firmware/android-\<version\>/ directory.

```bash
mkdir -p /firmware/android-{14,15,16}/
cp "$CF_DIR/cuttlefish/instances/cvd-1/persistent_composite.img" "/firmware/android-${ANDROID_VERSION}/persistent.img"
```

### 5.2 Preparing and Uploading the Android OS Image

Prepare a raw image directory and copy os_composite.img:

```bash
mkdir -p "/opt/android_image/android-${ANDROID_VERSION}"
cp "$CF_DIR/cuttlefish/instances/cvd-1/os_composite.img" "/opt/android_image/android-${ANDROID_VERSION}/os_composite.img"
```

After setting the Harbor address and credentials, push the image with ORAS:

```bash
export REGISTRY='<Harbor_IP>:30443'
export PROJECT='e2b-orchestration'
export HARBOR_USER='<Harbor_username>'
export HARBOR_PASS='<Harbor_password>'
export IMG_DIR="/opt/android_image/android-${ANDROID_VERSION}"
export MEDIA_TYPE='application/vnd.e2b.raw.image'

oras login "$REGISTRY" -u "$HARBOR_USER" -p "$HARBOR_PASS" --insecure

oras push --insecure "$REGISTRY/$PROJECT/android-os:${ANDROID_VERSION}" --disable-path-validation \
  "$IMG_DIR/os_composite.img:$MEDIA_TYPE"
```

## 6. Configuring template-manager

In Kubernetes mode, Template Manager and Orchestrator are managed by systemd on the host. On each node that runs this service, modify `/opt/e2b-infra/.env`:

```bash
export ENVD_TIMEOUT=300s
export CVD_HOST_PACKAGE_DIR=/cvd-host-packages
export FIRMWARE_DIR=/firmware
```

Write the preceding configuration to `.env`, and confirm that `/stratovirt-versions`, `/cvd-host-packages`, `/firmware`, and the libpixman runtime library on the host have been installed as described earlier. The processes access host paths directly, so no Pod volume mounts are required.

```bash
systemctl restart e2b-orchestrator
systemctl status e2b-orchestrator --no-pager
journalctl -u e2b-orchestrator -f
```

Before restarting, confirm that the sandboxes on the node have been drained. The configuration is reloaded when the wrapper starts.

## 7. Building and Verifying the Android Template with the E2B SDK

Save the following script as `test_e2b_sdk.py`. `E2B_CLUSTER_IP`, the Harbor username, and the Harbor password are all read from environment variables, and `E2B_CONFIG_PATH` defaults to `/root/.e2b/config.json`. For multi-version Android, set the android_version="14" field. The same applies to 15 and 16.

```python
"""Build and verify a single-disk Android raw image template."""

"""
Usage:
    python /home/xwk/test_e2b_sdk.py
"""
import json
import os
import sys
from pathlib import Path
from e2b import Template, default_build_logger
from e2b import Sandbox
from e2b.connection_config import ConnectionConfig
import time

CLUSTER_IP = os.getenv("E2B_CLUSTER_IP", "<local_IP>")
CONFIG_PATH = os.getenv("E2B_CONFIG_PATH", "/root/.e2b/config.json")
HARBOR_REGISTRY = f"{CLUSTER_IP}:30443"
HARBOR_PROJECT = "e2b-orchestration"
HARBOR_USER = os.getenv("HARBOR_USER", "admin")
HARBOR_PASS = os.getenv("HARBOR_PASS", "Harbor12345")
ANDROID_OS_URL = f"{HARBOR_REGISTRY}/{HARBOR_PROJECT}/android-os:14"

def _get_sandbox_url_http(self, sandbox_id, sandbox_domain):
    return f"http://{self.get_host(sandbox_id, sandbox_domain, ConnectionConfig.envd_port)}"
ConnectionConfig.get_sandbox_url = _get_sandbox_url_http

def load_and_set_env() -> None:
    if not Path(CONFIG_PATH).exists():
        print(f"[ERROR] Configuration file does not exist: {CONFIG_PATH}")
        sys.exit(1)

    with open(CONFIG_PATH, "r", encoding="utf-8") as f:
        data = json.load(f)

    access_token = data.get("accessToken")
    team_api_key = data.get("teamApiKey")

    if not access_token or not team_api_key:
        print("[ERROR] The accessToken or teamApiKey field was not found in the configuration file.")
        sys.exit(1)

    os.environ["E2B_ACCESS_TOKEN"] = access_token
    os.environ["E2B_API_KEY"] = team_api_key
    os.environ["E2B_API_URL"] = f"http://{CLUSTER_IP}:3000"
    os.environ["E2B_DOMAIN"] = "e2b.app"


def build_android_template() -> None:
    """Build the Android template from the image in Harbor using from_image_raw."""
    template = (
        Template()
        .from_image_raw(
            url=ANDROID_OS_URL,
            username=HARBOR_USER,
            password=HARBOR_PASS,
            os_type="android",
            android_version="14",
        )
    )
    Template.build(
        template,
        name="android",
        cpu_count=2,
        memory_mb=4096,
        on_build_logs=default_build_logger(),
        skip_cache=False,
    )

def create_android_sandbox() -> None:
    """Create an Android sandbox and run verification commands."""
    sbx = Sandbox.create("android", timeout=300)
    try:
        print("[android] sandbox id:", sbx.sandbox_id)
        print(sbx.commands.run("getprop ro.build.version.release"))
        print(sbx.commands.run("getprop ro.product.model"))
        print(sbx.commands.run("whoami"))
        print(sbx.commands.run("getprop  | grep -ai boot | grep sys.boot_completed"))
        print(sbx.commands.run("ifconfig"))
        print(sbx.commands.run("getenforce"))
    finally:
        sbx.kill()

def main() -> None:
    load_and_set_env()
    build_android_template()
    create_android_sandbox()

if __name__ == "__main__":
    main()
```

The script builds a template named android, creates a sandbox with a 300-second timeout, and prints the Android version, device model, boot state, network information, and SELinux state. The sandbox is terminated automatically after verification.
