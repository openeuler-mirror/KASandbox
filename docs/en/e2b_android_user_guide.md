# E2B with StratoVirt for Android Sandbox User Guide

This guide shows how to deploy Android 14, 15, and 16 sandboxes with StratoVirt and Cuttlefish, then build and verify templates for each version. It assumes that KASandbox is already running on **openEuler 24.03 LTS SP3 (aarch64)** with systemd managing `e2b-orchestrator`.

> All dependencies come from public sources, including `openeuler/KASandbox`, `boostkit/Kbox-patches`, the official openEuler repositories, and GitHub Releases. The instructions use the default KASandbox directories (`/cvd-host-packages`, `/firmware`, and `/stratovirt-versions`). **You can leave `/opt/e2b-infra/.env` unchanged.**

## Contents

- [1. Versions and prerequisites](#1-versions-and-prerequisites)
- [2. Quick start with the deployment scripts (recommended)](#2-quick-start-with-the-deployment-scripts-recommended)
- [3. Manual setup of dependencies and the host environment](#3-manual-setup-of-dependencies-and-the-host-environment)
- [4. Build, copy, and extract Android images manually](#4-build-copy-and-extract-android-images-manually)
- [5. Create temporary TAP interfaces manually](#5-create-temporary-tap-interfaces-manually)
- [6. Initialize and verify images manually with QEMU and StratoVirt](#6-initialize-and-verify-images-manually-with-qemu-and-stratovirt)
- [7. Archive firmware, upload images to Harbor, and sync nodes manually](#7-archive-firmware-upload-images-to-harbor-and-sync-nodes-manually)
- [8. Build and verify Android templates and sandboxes manually](#8-build-and-verify-android-templates-and-sandboxes-manually)
- [9. Optional tuning](#9-optional-tuning)

---

## 1. Versions and prerequisites

| Component | Version and public source |
| --- | --- |
| Host OS | openEuler 24.03 LTS SP3 (aarch64) with KVM enabled. Allow at least **150 GB of free disk space** on the primary node and keep root partition usage below 85%. If space is limited, mount a data disk at `/cvd-host-packages` or symlink that directory to the data disk. |
| StratoVirt | [stratovirt-2.4.0-15.oe2403sp3.aarch64.rpm](https://dl-cdn.openeuler.openatom.cn/openEuler-24.03-LTS-SP3/update/aarch64/Packages/stratovirt-2.4.0-15.oe2403sp3.aarch64.rpm) |
| slirp4netns | [slirp4netns-1.2.3-1.oe2403sp3.aarch64.rpm](https://dl-cdn.openeuler.openatom.cn/openEuler-24.03-LTS-SP3/EPOL/main/aarch64/Packages/slirp4netns-1.2.3-1.oe2403sp3.aarch64.rpm) |
| Android patches and packaging tools | [`dev_Cuttlefish` branch of `boostkit/Kbox-patches`](https://gitcode.com/boostkit/Kbox-patches/tree/dev_Cuttlefish) |
| ORAS | [v1.3.3](https://github.com/oras-project/oras/releases/tag/v1.3.3) |

**Before you start**
- Verify that the local Harbor registry on the control plane is available on port `30443` and contains the `e2b-orchestration` project.
- Check that `/root/.e2b/config.json` on the primary node contains `teamApiKey`.
- To deploy only one version, such as Android 14, replace `14 15 16` with `14` throughout the commands below.

---

## 2. Quick start with the deployment scripts (recommended)

> Use [`deploy/android/android-deploy.sh`](https://gitcode.com/openeuler/KASandbox/blob/android/deploy/android/android-deploy.sh) and [`deploy/android/create_android_template.py`](https://gitcode.com/openeuler/KASandbox/blob/android/deploy/android/create_android_template.py) from the `android` branch of KASandbox. **After completing this section, skip the manual steps in sections 3–8.** Run all commands on the primary node except where section 2.5 specifies a worker node.

### 2.1 Install dependencies and StratoVirt

The KASandbox RPM installs the Android deployment scripts in `/opt/e2b-infra/android/` by default.

```bash
cd /opt/e2b-infra/android
./android-deploy.sh --download --install
```

> If you work offline or downloads from GitHub are slow, use `--oras-tarball`, `--stratovirt-rpm`, and `--slirp4netns-rpm` to supply local packages. The `--install` step still needs an accessible DNF repository for system packages. Run `./android-deploy.sh --help` for all options.

### 2.2 Set up Cuttlefish

Follow the [packaging instructions](https://gitcode.com/boostkit/Kbox-patches/blob/dev_Cuttlefish/packaging/README.md) to build and install the `cuttlefish-base` RPM.

```bash
git clone --depth 1 -b dev_Cuttlefish https://gitcode.com/boostkit/Kbox-patches.git /opt/e2b-infra/android/Kbox-patches
cd /opt/e2b-infra/android/Kbox-patches/packaging
./build-rpm.sh
dnf install -y ./.build/rpmbuild/RPMS/noarch/cuttlefish-base-*.noarch.rpm
```

Open a new terminal or run `sudo -i`. Verify that the current session belongs to the `kvm`, `cvdnetwork`, and `cuttlefish` groups.

```bash
id -Gn
# Expected groups include root kvm cvdnetwork cuttlefish
```

### 2.3 Prepare the Android images

Follow the [build guide](https://gitcode.com/boostkit/Kbox-patches/blob/dev_Cuttlefish/docs/zh/compile_guide.md) to build the host and device image packages for Android 14, 15, and 16. Use the `dev_Cuttlefish` branch and the `--damon` option, and include `envd-android-arm64` as described in the guide. Run `mkdir -p /cvd-host-packages/android-{14,15,16}` and copy each pair of packages to the matching directory.

```text
/cvd-host-packages
├── android-14
│   ├── aosp_cf_arm64_only_phone-img-eng.android-build.zip
│   └── cvd-host_package.tar.gz
├── android-15
│   ├── aosp_cf_arm64_only_phone-img-android-build.zip
│   └── cvd-host_package.tar.gz
└── android-16
    ├── aosp_cf_arm64_only_phone-img-android-build.zip
    └── cvd-host_package.tar.gz
```

### 2.4 Initialize and verify the images and archive the firmware

```bash
cd /opt/e2b-infra/android
./android-deploy.sh --init-images --versions "14 15 16" --status
```

For all three versions, check that `firmware`, `cvd-host-packages`, and `os_composite` show `就绪` (ready). The line `活动 StratoVirt 进程: 0` confirms that no StratoVirt processes are running.

### 2.5 Deploy to multiple nodes (optional)

Skip this step for a single node. For a cluster, make sure the primary node can connect to each worker over SSH. Passwordless SSH is recommended. Complete these three steps for **every worker** before proceeding to sections 2.6 and 2.7.

1. **Install dependencies and StratoVirt on each worker** with `--role worker`.
   ```bash
   cd /opt/e2b-infra/android
   ./android-deploy.sh --download --install --role worker
   ```
2. **Install the `cuttlefish-base` RPM on each worker.** Copy `/opt/e2b-infra/android/Kbox-patches/packaging/.build/rpmbuild/RPMS/noarch/cuttlefish-base-*.noarch.rpm` from the primary node to `/opt/e2b-infra/android/` on the worker. Run the commands below, then open a new session and check that `id -Gn` includes `root kvm cvdnetwork cuttlefish`.
   ```bash
   cd /opt/e2b-infra/android
   dnf install -y ./cuttlefish-base-*.noarch.rpm
   ```
3. **On the primary node, copy the firmware and required host runtime files to the workers.** Replace the example addresses with your worker IPs.
   ```bash
   for host in '<WORKER_1_IP>' '<WORKER_2_IP>'; do
     for v in 14 15 16; do
       ssh "root@${host}" "mkdir -p /firmware/android-${v} /cvd-host-packages/android-${v}/cuttlefish/assembly"
       rsync -az "/firmware/android-${v}/" "root@${host}:/firmware/android-${v}/"
       rsync -az /cvd-host-packages/android-${v}/{bin,lib64,etc,usr} "root@${host}:/cvd-host-packages/android-${v}/"
       rsync -az "/cvd-host-packages/android-${v}/cuttlefish/assembly/cuttlefish_config.json" \
         "root@${host}:/cvd-host-packages/android-${v}/cuttlefish/assembly/"
     done
   done
   ```
   On each worker, check that `RPM cuttlefish-base` is installed and the status shows `firmware=就绪`, `cvd-host-packages=就绪` (both ready), and `e2b-orchestrator: active`.
   ```bash
   cd /opt/e2b-infra/android
   ./android-deploy.sh --status --role worker
   ```

### 2.6 Push Android OS images to the local Harbor registry

```bash
cd /opt/e2b-infra/android
./android-deploy.sh --push-images --versions "14 15 16"
```

> The script reads Harbor settings from `/opt/e2b-infra/.env`. If the project is private and `HARBOR_PASSWORD` is missing from `.env`, set `HARBOR_PASS` or pass `--harbor-user` and `--harbor-pass`. Run `./android-deploy.sh --help` for all options.

### 2.7 Build and verify Android templates and sandboxes

```bash
git clone --depth 1 -b android https://gitcode.com/openeuler/KASandbox.git /opt/e2b-infra/android/KASandbox
cd /opt/e2b-infra/android/KASandbox/py-sdk
python3 -m venv .venv
.venv/bin/pip install -e .
.venv/bin/python /opt/e2b-infra/android/create_android_template.py --versions 14 15 16
```

> The script reads the control plane IP and Harbor credentials from `/opt/e2b-infra/.env` and `teamApiKey` from `/root/.e2b/config.json`. Common options include `--action build|verify`, `--template-prefix <prefix>`, and `--skip-cache`. Run `.venv/bin/python /opt/e2b-infra/android/create_android_template.py --help` for the full list. On a restricted network, add `-i <PyPI_mirror_URL>` to `pip install` when installing `py-sdk`.
>
> **Clusters without `edge` (`ENABLE_EDGE=false`)**. The script detects this setting in `.env`, bypasses `*.e2b.app`, and probes the orchestrator proxy on port `5007` on compute nodes for verification. You can also specify `--no-edge` and `--orchestrator-nodes`. In your own E2B SDK code, set `E2B_SANDBOX_URL` before calling `sbx.commands.run()`. Use `http://<POD_IP>:49983` for a Pod or `flux-sandbox`, or `http://<NODE_IP>:5007` for a standalone sandbox through the node proxy (requires `ENVIRONMENT=local`). If you use a corporate proxy, add the target IP to `no_proxy`.

### 2.8 Check status and uninstall Android support

```bash
cd /opt/e2b-infra/android

# On workers, add --role worker. For a single version, add e.g. --versions "14".
./android-deploy.sh --status

# Destroy all active sandboxes before uninstalling. --purge-data removes Android artifacts
# and caches, preserving cuttlefish-base and .env. Add --keep-rpms to retain stratovirt
# if Linux or Windows sandboxes use it. Run on each node, adding --role worker on workers.
./android-deploy.sh --uninstall --purge-data --status
```

---

## 3. Manual setup of dependencies and the host environment

> Sections 3–8 cover deployment without `android-deploy.sh`. Use these steps for troubleshooting or to customize individual steps.

### 3.1 Install system tools, QEMU, `slirp4netns`, and ORAS

```bash
mkdir -p /tmp/android-deps && cd /tmp/android-deps

# Use the primary node for disk assembly with launch_cvd, RPM builds, and Python SDK installation. All nodes need rsync.
dnf install -y qemu unzip tar iproute iptables git rpm-build rsync python3-pip
[ -e /usr/bin/qemu-system-aarch64 ] || ln -sf /usr/bin/qemu-kvm /usr/bin/qemu-system-aarch64

# Install slirp4netns on every node. The cuttlefish-base RPM requires it.
curl -fLO https://dl-cdn.openeuler.openatom.cn/openEuler-24.03-LTS-SP3/EPOL/main/aarch64/Packages/slirp4netns-1.2.3-1.oe2403sp3.aarch64.rpm
dnf install -y ./slirp4netns-1.2.3-1.oe2403sp3.aarch64.rpm

# Install ORAS on the primary node to push images to Harbor.
curl -fLO https://github.com/oras-project/oras/releases/download/v1.3.3/oras_1.3.3_linux_arm64.tar.gz
tar -xzf oras_1.3.3_linux_arm64.tar.gz oras
install -m 755 oras /usr/local/bin/oras
```

### 3.2 Set up Cuttlefish

Follow the [packaging instructions](https://gitcode.com/boostkit/Kbox-patches/blob/dev_Cuttlefish/packaging/README.md) to build and install the `cuttlefish-base` RPM. In a cluster, copy the built RPM to the workers and install it with `dnf install`.

```bash
git clone --depth 1 -b dev_Cuttlefish https://gitcode.com/boostkit/Kbox-patches.git /opt/e2b-infra/android/Kbox-patches
cd /opt/e2b-infra/android/Kbox-patches/packaging
./build-rpm.sh
dnf install -y ./.build/rpmbuild/RPMS/noarch/cuttlefish-base-*.noarch.rpm
```

Open a new terminal or run `sudo -i`. Verify that the current session belongs to the `kvm`, `cvdnetwork`, and `cuttlefish` groups.

```bash
id -Gn
# Expected groups include root kvm cvdnetwork cuttlefish
```

### 3.3 Install StratoVirt on every node

```bash
mkdir -p /tmp/android-deps && cd /tmp/android-deps
curl -fLO https://dl-cdn.openeuler.openatom.cn/openEuler-24.03-LTS-SP3/update/aarch64/Packages/stratovirt-2.4.0-15.oe2403sp3.aarch64.rpm
dnf install -y ./stratovirt-2.4.0-15.oe2403sp3.aarch64.rpm

# The orchestrator looks for /stratovirt-versions/v1.13.1/stratovirt by default. Keep the directory name v1.13.1.
mkdir -p /stratovirt-versions/v1.13.1
cp -f /usr/bin/stratovirt /stratovirt-versions/v1.13.1/stratovirt
chmod 755 /stratovirt-versions/v1.13.1/stratovirt
ldd /stratovirt-versions/v1.13.1/stratovirt
```

---

## 4. Build, copy, and extract Android images manually

Follow the [build guide](https://gitcode.com/boostkit/Kbox-patches/blob/dev_Cuttlefish/docs/zh/compile_guide.md) on an x86_64 build machine.

1. Cross-compile the `envd-android-arm64` guest daemon from the `android` branch of `openeuler/KASandbox`. Copy it to `Kbox-patches/patchForCuttlefish/envd-android-arm64`.
2. Run `./build_cf.sh <AOSP_ROOT> a14 --damon` and repeat with `a15` and `a16`. The resulting `cvd-host_package.tar.gz` includes `etc/bootloader_aarch64/bootloader.stratovirt`.
3. On the primary node, run `mkdir -p /cvd-host-packages/android-{14,15,16}` and place the packages in the directories shown in section 2.3.

Extract the archives first so they cannot overwrite the startup scripts. Then copy the scripts for each version from [`deploy/android/scripts/android{14,15,16}/`](https://gitcode.com/openeuler/KASandbox/tree/android/deploy/android/scripts/). **Keep the Android 14 scripts separate from the Android 15 and 16 scripts.**

```bash
for v in 14 15 16; do
  pushd "/cvd-host-packages/android-${v}"
  unzip -oq aosp_cf_arm64_only_phone-img-*.zip
  tar -xf cvd-host_package.tar.gz
  if [ ! -f etc/bootloader_aarch64/bootloader.stratovirt ]; then
    echo "android-${v} is missing bootloader.stratovirt" >&2
    popd >/dev/null
    break
  fi
  popd
  cp -f "/opt/e2b-infra/android/scripts/android${v}/run_qemu.sh" "/cvd-host-packages/android-${v}/"
  cp -f "/opt/e2b-infra/android/scripts/android${v}/run_stratovirt2.sh" "/cvd-host-packages/android-${v}/"
  chmod 755 "/cvd-host-packages/android-${v}/run_qemu.sh" "/cvd-host-packages/android-${v}/run_stratovirt2.sh"
done
```

---

## 5. Create temporary TAP interfaces manually

Starting Android manually with StratoVirt requires one TAP interface for the mobile network and two additional TAP interfaces.

```bash
N="${INSTANCE:-01}"
getent group cvdnetwork >/dev/null || groupadd cvdnetwork
ip tuntap add dev "cvd-mtap-${N}" mode tap group cvdnetwork vnet_hdr
ip link set "cvd-mtap-${N}" up
ip addr add 192.168.97.1/30 broadcast + dev "cvd-mtap-${N}"
iptables -w 10 -t nat -C POSTROUTING -s 192.168.97.0/30 -j MASQUERADE 2>/dev/null || \
  iptables -w 10 -t nat -A POSTROUTING -s 192.168.97.0/30 -j MASQUERADE
ip tuntap add dev "cvd-etap-${N}" mode tap group cvdnetwork vnet_hdr
ip link set "cvd-etap-${N}" up
ip tuntap add dev "cvd-wtap-${N}" mode tap group cvdnetwork vnet_hdr
ip link set "cvd-wtap-${N}" up
```

After verifying all three versions in section 6, remove the temporary TAP interfaces and NAT rule.

```bash
N="${INSTANCE:-01}"
iptables -w 10 -t nat -D POSTROUTING -s 192.168.97.0/30 -j MASQUERADE 2>/dev/null || true
ip addr del 192.168.97.1/30 dev "cvd-mtap-${N}" 2>/dev/null || true
for dev in "cvd-mtap-${N}" "cvd-etap-${N}" "cvd-wtap-${N}"; do
  ip link set "$dev" down 2>/dev/null || true
  ip tuntap del dev "$dev" mode tap 2>/dev/null || true
done
```

---

## 6. Initialize and verify images manually with QEMU and StratoVirt

> Make sure no Android sandboxes are running on this node. If `e2b-orchestrator` still holds vsock ports `6800`, `9600`, `7000`, or `7100` from a previous sandbox, run `systemctl restart e2b-orchestrator` to release them before continuing.

For each version, generate `cuttlefish/instances/cvd-1/os_composite.img`, `cuttlefish/instances/cvd-1/persistent_composite.img`, `cuttlefish/instances/cvd-1/sdcard.img`, and `cuttlefish/assembly/cuttlefish_config.json`. Then boot the image with StratoVirt and verify it over ADB. The example uses Android 14. Repeat the steps for Android 15 and then Android 16, adjusting the directory names.

1. **In terminal 1, run `run_qemu.sh` to assemble the disks and start the host simulation services.**
   ```bash
   cd /cvd-host-packages/android-14
   echo n | LD_LIBRARY_PATH= bash run_qemu.sh
   ```
   > On Android 16, QEMU may exit as soon as `launch_cvd` starts it (`Subprocess ... exited with exit code 1`). You can proceed if the disk files and host simulation services are ready.

2. **In terminal 2, check the files and services, stop QEMU, and start StratoVirt.**
   ```bash
   cd /cvd-host-packages/android-14
   ls -lh cuttlefish/instances/cvd-1/{os_composite.img,persistent_composite.img,sdcard.img} cuttlefish/assembly/cuttlefish_config.json
   pgrep -fa "simulator|vsock_proxy|secure_env"

   pkill -9 -f "[q]emu-system-aarch64.*/cvd-host-packages/android-14" || true
   sleep 2
   rm -f /tmp/stratovirt.sock
   LD_LIBRARY_PATH= bash run_stratovirt2.sh
   ```
   > **Version differences**. Android 14 omits `secure_env` and sets `hvc3/4/10/11` to `null`. **Android 15 and 16 require `secure_env`.** Keep these channels set to `pipe` on both versions. If a FIFO such as `keymaster_fifo_vm` is missing, check that `secure_env` is running. Do not switch these channels to `null`.

3. **In terminal 3, wait one to two minutes for Android to boot, then connect over ADB.**
   ```bash
   cd /cvd-host-packages/android-14
   LD_LIBRARY_PATH= ./bin/adb connect 127.0.0.1:6520
   LD_LIBRARY_PATH= ./bin/adb devices
   LD_LIBRARY_PATH= ./bin/adb -s 127.0.0.1:6520 shell
   ```
   Run these checks in the Android shell.
   ```bash
   ip -br addr                 # Expect 192.168.97.2 on buried_eth0 and 169.254.0.21 on eth1.
   ss -lntp | grep ':49983'    # Expect envd to listen on port 49983.
   getprop ro.build.version.release
   getprop sys.boot_completed  # Expect 1.
   exit
   ```
   If the device stays `offline`, check the kernel boot log at `./cuttlefish/instances/cvd-1/internal/kernel-log-file`.

4. **Clean up after each version.** Complete this step before switching versions to prevent port, TAP, and CID conflicts.
   ```bash
   # Press Ctrl+C in terminal 2 to stop StratoVirt, then stop Cuttlefish services and the ADB server.
   cd /cvd-host-packages/android-14
   HOME="$PWD" LD_LIBRARY_PATH= ./bin/stop_cvd || true
   LD_LIBRARY_PATH= ./bin/adb kill-server || true
   rm -f /tmp/stratovirt.sock
   pgrep -fa "stratovirt|simulator|vsock_proxy|secure_env" || echo "All processes stopped"
   # If pgrep still lists processes from this directory, run: pkill -9 -f "/cvd-host-packages/android-14/[b]in/" || true
   ```

After verifying all three versions, run the cleanup commands at the end of section 5.

---

## 7. Archive firmware, upload images to Harbor, and sync nodes manually

> You can complete sections 7.2 and 7.3 in either order.

### 7.1 Archive the firmware

Copy the extracted `bootloader.stratovirt` and the `persistent_composite.img` generated by `launch_cvd` to `/firmware/android-<v>/`.

```bash
for v in 14 15 16; do
  mkdir -p "/firmware/android-${v}"
  cp -f "/cvd-host-packages/android-${v}/etc/bootloader_aarch64/bootloader.stratovirt" "/firmware/android-${v}/bootloader.stratovirt"
  cp -f "/cvd-host-packages/android-${v}/cuttlefish/instances/cvd-1/persistent_composite.img" "/firmware/android-${v}/persistent.img"
done
```

### 7.2 Push Android OS images to the local Harbor registry

> Push `cuttlefish/instances/cvd-1/os_composite.img` directly with the media type `application/vnd.e2b.raw.image` to avoid making an extra copy.

```bash
export REGISTRY='<E2B_CONTROL_PLANE_IP>:30443'
oras login "$REGISTRY" -u '<HARBOR_USERNAME>' --insecure
for v in 14 15 16; do
  (
    cd "/cvd-host-packages/android-${v}/cuttlefish/instances/cvd-1"
    oras push --insecure "${REGISTRY}/e2b-orchestration/android-os-${v}:latest" \
      --disable-path-validation "os_composite.img:application/vnd.e2b.raw.image"
  )
done
oras repo ls "${REGISTRY}/e2b-orchestration" --insecure
```

### 7.3 Sync a cluster (skip for a single node)

Complete these prerequisites on **each worker**. You can reuse the RPM from the primary node without cloning `Kbox-patches` or rebuilding it.
1. Run `dnf install -y rsync` and install `slirp4netns-1.2.3-1.oe2403sp3.aarch64.rpm` as described in section 3.1.
2. Copy `/opt/e2b-infra/android/Kbox-patches/packaging/.build/rpmbuild/RPMS/noarch/cuttlefish-base-*.noarch.rpm` from the primary node and run `dnf install -y ./cuttlefish-base-*.noarch.rpm`. Open a new terminal and check that `id -Gn` includes `kvm cvdnetwork cuttlefish`.
3. Install StratoVirt as described in section 3.3, including the binary at `/stratovirt-versions/v1.13.1/stratovirt`.

On the **primary node**, use the `rsync` commands in step 3 of section 2.5 to copy `/firmware/android-<v>/` and the required files from `/cvd-host-packages/android-<v>/`. On every worker, verify that `/stratovirt-versions/v1.13.1/stratovirt`, `/firmware/android-<v>/`, and `/cvd-host-packages/android-<v>/cuttlefish/assembly/cuttlefish_config.json` are in place.

---

## 8. Build and verify Android templates and sandboxes manually

```bash
git clone --depth 1 -b android https://gitcode.com/openeuler/KASandbox.git /opt/e2b-infra/android/KASandbox
cd /opt/e2b-infra/android/KASandbox/py-sdk
python3 -m venv .venv
.venv/bin/pip install -e .
.venv/bin/python /opt/e2b-infra/android/create_android_template.py --versions 14 15 16
```

- The script reads the control plane IP and Harbor settings from `/opt/e2b-infra/.env` and `teamApiKey` from `/root/.e2b/config.json`. If you used a different registry in section 7.2, specify `--harbor-ip`, `--harbor-project`, `--harbor-user`, and `--harbor-pass` as needed. Use `--help` to see all options.
- On a restricted network, add `-i <PyPI_mirror_URL>` to `pip install` when installing `py-sdk`.
- Use `--action build` to build templates only or `--action verify` to verify existing templates only.
- Use `--template-prefix test-android --skip-cache` to set a custom template name prefix and bypass the build cache. This is useful for testing.
- By default, the script destroys the sandbox after checking `ro.build.version.release`, `sys.boot_completed`, and the address of `eth1` (`169.254.0.21`). Add `--keep-sandbox` to retain it for debugging.
- **Clusters without `edge` (`ENABLE_EDGE=false`)**. The script probes the proxies on port `5007` on compute nodes. You can also pass `--no-edge` and `--orchestrator-nodes`. Without `*.e2b.app` routing, set `E2B_SANDBOX_URL` to `http://<POD_IP>:49983` or the node proxy at `http://<NODE_IP>:5007` before calling `sbx.commands.run()` in your own SDK code. Add the target IP to `no_proxy`.

---

## 9. Optional tuning

The default settings work without changes to `/opt/e2b-infra/.env`. If you need to tune the deployment, edit the following variables in that file and restart `e2b-orchestrator`. In a cluster, apply the changes and restart the service on **every node**.

- `ANDROID_BOOT_TIMEOUT` (default `300s`) sets the cold boot timeout for template builds. Increase it to `600s` if boots time out on slow disks, on machines with limited resources, or under heavy load.
- `READY_CHECK_TIMEOUT` (default `30s`) limits how long readiness checks wait for host simulation services and for the RIL restart after a warm resume.
- `ANDROID_FINAL_SNAPSHOT_WAIT` (default `60s`) sets the fixed delay that lets the guest stabilize before the final snapshot during `finalize`.
- `ANDROID_TEMPLATE_BUILD_BALLOON_ENABLED` (default `false`) controls virtio-balloon free page reporting only for new templates built from raw images.
- `ADB_VSOCK_PORT` (default `5555`) should change only if you change the `adbd` port in the guest.
