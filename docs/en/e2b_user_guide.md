# E2B User Guide

> E2B is a sandbox execution platform built on Firecracker microVMs that runs user code safely in isolated environments. This document covers the complete workflow from environment preparation and the two deployment modes (Nomad / Kubernetes) through template management, sandbox creation, and plugin integration to operations and troubleshooting.

## Table of Contents

- [1. Building from Source](#1-building-from-source)
  - [1.1 Preparing the Build Environment](#11-preparing-the-build-environment)
  - [1.2 Obtaining the Source Code](#12-obtaining-the-source-code)
  - [1.3 Building Component Binaries](#13-building-component-binaries)
    - [1.4 Mooncake Support (Moved to the Packaging Layer)](#14-mooncake-support-moved-to-the-packaging-layer)
    - [1.5 Building an RPM Package](#15-building-an-rpm-package)
  - [1.6 Building Docker Images (Optional)](#16-building-docker-images-optional)
  - [1.7 Packaging the Source for Distribution (Optional)](#17-packaging-the-source-for-distribution-optional)
- [2. Quick Start](#2-quick-start)
  - [2.1 Choosing a Deployment Mode](#21-choosing-a-deployment-mode)
  - [2.2 Quick Start with Nomad Mode](#22-quick-start-with-nomad-mode)
  - [2.3 Quick Start with Kubernetes Mode](#23-quick-start-with-kubernetes-mode)
    - [2.4 Installing the e2b-infra-android Variant (Android and StratoVirt Scenarios)](#24-installing-the-e2b-infra-android-variant-android-and-stratovirt-scenarios)
- [3. Overview](#3-overview)
  - [3.1 Core Concepts](#31-core-concepts)
  - [3.2 Architecture and Port Summary](#32-architecture-and-port-summary)
  - [3.3 Directory Structure](#33-directory-structure)
- [4. Environment Preparation](#4-environment-preparation)
  - [4.1 System Requirements](#41-system-requirements)
  - [4.2 Modifying the Configuration File](#42-modifying-the-configuration-file)
  - [4.3 Disabling SELinux](#43-disabling-selinux)
  - [4.4 Downloading Components](#44-downloading-components)
      - [4.4.5 Installing the Python SDK from Source](#445-installing-the-python-sdk-from-source)
  - [4.5 Mooncake Configuration (Optional)](#45-mooncake-configuration-optional)
  - [4.6 Component Switches (Optional)](#46-component-switches-optional)
  - [4.7 Orchestrator Hosting Modes (Optional)](#47-orchestrator-hosting-modes-optional)
    - [4.8 Template Storage Compression Configuration (Optional)](#48-template-storage-compression-configuration-optional)
    - [4.9 Disabling Huge Pages (Optional)](#49-disabling-huge-pages-optional)
- [5. Deployment: Nomad Mode (Single-Node)](#5-deployment-nomad-mode-single-node)
  - [5.1 Downloading Components](#51-downloading-components)
  - [5.2 Installation](#52-installation)
  - [5.3 Starting Services](#53-starting-services)
  - [5.4 Harbor Protocol Configuration](#54-harbor-protocol-configuration)
  - [5.5 Verification](#55-verification)
- [6. Deployment: Kubernetes Mode (Production)](#6-deployment-kubernetes-mode-production)
  - [6.1 Prerequisites](#61-prerequisites)
    - [6.2 Existing Cluster Checks](#62-existing-cluster-checks)
  - [6.3 Master Node Deployment](#63-master-node-deployment)
  - [6.4 Worker Node Deployment](#64-worker-node-deployment)
  - [6.5 Configuring Domain Access](#65-configuring-domain-access)
  - [6.6 Verification](#66-verification)
  - [6.7 Optional Component: cri-multiplex](#67-optional-component-cri-multiplex)
  - [6.8 Optional Component: e2b-webhook](#68-optional-component-e2b-webhook)
- [7. Template Management](#7-template-management)
  - [7.1 Creating a Sandbox Image](#71-creating-a-sandbox-image)
  - [7.2 Uploading the Image to Harbor](#72-uploading-the-image-to-harbor)
  - [7.3 Building a Template](#73-building-a-template)
- [8. Creating Sandboxes](#8-creating-sandboxes)
  - [8.1 Method 1: Creating a Sandbox with the SDK](#81-method-1-creating-a-sandbox-with-the-sdk)
      - [8.1.5 Common SDK Interfaces](#815-common-sdk-interfaces)
  - [8.2 Method 2: Creating a Kubernetes Sandbox Pod](#82-method-2-creating-a-kubernetes-sandbox-pod)
  - [8.3 Environment Variables](#83-environment-variables)
  - [8.4 Authentication Information](#84-authentication-information)
    - [8.5 Checkpoint Creation and Restoration](#85-checkpoint-creation-and-restoration)
- [9. Deploying the E2B Plugin](#9-deploying-the-e2b-plugin)
  - [9.1 Deploying the Plugin](#91-deploying-the-plugin)
  - [9.2 Plugin Deployment Workflow](#92-plugin-deployment-workflow)
  - [9.3 Plugin Configuration Parameters](#93-plugin-configuration-parameters)
- [10. Operations](#10-operations)
  - [10.1 Service Management](#101-service-management)
  - [10.2 Deploying Individual Components](#102-deploying-individual-components)
  - [10.3 Uninstalling Individual Components](#103-uninstalling-individual-components)
  - [10.4 Harbor Project Management](#104-harbor-project-management)
  - [10.5 Nomad Job Management](#105-nomad-job-management)
  - [10.6 Modifying Sandbox Configuration](#106-modifying-sandbox-configuration)
  - [10.7 Downloading Offline Packages](#107-downloading-offline-packages)
  - [10.8 Full Uninstall](#108-full-uninstall)
    - [10.9 Component Updates](#109-component-updates)
- [11. FAQs](#11-faqs)
  - [11.1 Deployment Script Failure (Nomad 403 Error)](#111-deployment-script-failure-nomad-403-error)
  - [11.2 Template Build Failure (Connection Refused)](#112-template-build-failure-connection-refused)
  - [11.3 Consul Startup Failure](#113-consul-startup-failure)
  - [11.4 API Deployment Failure](#114-api-deployment-failure)
  - [11.5 Template Startup Failure](#115-template-startup-failure)
  - [11.6 Harbor Image Pull Failure](#116-harbor-image-pull-failure)
  - [11.7 Kubernetes Domain Resolution Failure](#117-kubernetes-domain-resolution-failure)
- [12. Command Reference](#12-command-reference)
- [Appendix A: Environment Variable Reference](#appendix-a-environment-variable-reference)
- [Appendix B: Component Ports and Addresses](#appendix-b-component-ports-and-addresses)
- [Appendix C: Directory Structure](#appendix-c-directory-structure)

---

## 1. Building from Source

> Users who deploy with the RPM package from the Releases page can skip this chapter. This chapter describes how to build the component binaries from source, build an RPM package, and create a source distribution package.

### 1.1 Preparing the Build Environment

| Dependency | Requirement | Purpose |
|---|---|---|
| Go | ≥ 1.25.4 (as specified in go.mod) | Building cri-multiplex / e2b-webhook |
| gcc / make / git | Installed from the system package manager | Source packaging |
| rpm-build | Required only when building an RPM | Building the RPM package (performed in the packaging repository, see 1.5) |
| Docker | Required only for the `-i` / `-f` options | Building the e2b-webhook image / Firecracker |

```bash
# In mainland China, configure a Go module proxy first. The RPM build spec already includes this setting.
export GOPROXY=https://mirrors.huaweicloud.com/repository/goproxy/,direct
export GONOSUMDB=*
```

### 1.2 Obtaining the Source Code

```bash
git clone https://atomgit.com/openeuler/KASandbox.git
cd KASandbox
```

### 1.3 Building Component Binaries

```bash
# Standard build: resolve the dependencies of e2b-webhook and build it.
./build.sh

# Also build cri-multiplex (an optional component for Kubernetes mode).
./build.sh -c
```

This repository maintains only the two Go modules owned by KASandbox. The orchestration stack (api / orchestrator / envd /
client-proxy / migrator / seed-db / fc-netns-exec) has moved to the e2b-infra package and is not built in this repository:

| Artifact | Source module | Description |
|---|---|---|
| `e2b-webhook` | `e2b-webhook/` | Kubernetes admission controller (optional in Kubernetes mode) |
| `cri-multiplex` | `cri-multiplex/` | CRI multiplexer (optional in Kubernetes mode, built only with `-c`) |

Artifacts are written to `bin/<architecture>/` (`amd64` or `arm64`).

The build-related options of `build.sh` are listed below:

| Option | Description |
|---|---|
| `-c, --cri-multiplex` | Build cri-multiplex |
| `-i, --images` | Build the e2b-webhook Docker image (see 1.6) |
| `-f, --firecracker` | Build Firecracker (requires Docker) |
| `-p, --package` / `--package-slim` | Package the source for distribution (see 1.7) |
| `-n, --package-name` | Specify the output file name of the package |
| `-m, --mooncake` | Deprecated. Retained for compatibility only (see 1.4). |

### 1.4 Mooncake Support (Moved to the Packaging Layer)

Mooncake is no longer built in this repository:

- The runtime libraries (`mooncake`, `spdiag`, `spdiag-devel`, and so on) are provided by separate subpackages of the KASandbox RPM. Their source code and prebuilt artifacts are distributed with the packaging repository.
- The `orchestrator` with the Mooncake storage backend is rebuilt by the e2b-infra package on aarch64 with `-tags mooncake` and runs directly on the host.

Therefore, `./build.sh -m` in this repository is retained only for backward compatibility and **no longer affects the artifacts** (the script prints a notice). When using Mooncake, install the runtime dependencies on each orchestrator node as described in [4.5.1](#451-orchestrator-host-runtime-dependencies).

### 1.5 Building an RPM Package

The RPM is built from `KASandbox.spec` in the packaging repository [src-openeuler/KASandbox](https://atomgit.com/src-openeuler/KASandbox) (this repository does not provide `scripts/build-rpm.sh`):

```bash
# 1. Fetch the packaging repository. For openEuler 24.03 LTS, use the openEuler-24.03-LTS-Next branch.
git clone https://atomgit.com/src-openeuler/KASandbox.git
cd KASandbox
git checkout openEuler-24.03-LTS-Next

# 2. Build (requires rpm-build / gcc / make / golang, and the Mooncake build dependencies declared in the spec).
rpmbuild -ba KASandbox.spec
```

> [!NOTE]Note
>
> - Starting with **1.1.0**, KASandbox no longer distinguishes between Android and non-Android builds, and RPM names no longer carry the `.android` suffix (for example, `KASandbox-1.1.0-1.aarch64.rpm`).
> - The spec reads Source files such as `KASandbox-<src_version>.tar.gz` (generated by `git archive` in this repository), Mooncake components, and `tools-*.tar.gz` from the same directory. After modifying the source code, regenerate the source package and update `%global src_version` accordingly.
> - Artifacts are written to `~/rpmbuild/RPMS/<architecture>/` and can be installed directly with `rpm -ivh`.

```bash
# After installing the RPMs, return to Quick Start and continue with "Modifying the Configuration File" and the following steps.
# The orchestration stack binaries are in the e2b-infra package, which must be installed after KASandbox (see 2.2 / 2.3 / 4.1).
rpm -ivh ~/rpmbuild/RPMS/$(uname -m)/KASandbox-*.rpm
rpm -ivh e2b-infra-*.aarch64.rpm
```

### 1.6 Building Docker Images (Optional)

This repository produces only the e2b-webhook image. The images for api / client-proxy / db-migrator are provided by `bin/*.Dockerfile` in the e2b-infra package and are built and pushed to Harbor by `deploy.sh` during deployment. Orchestrator runs directly as a host binary. No container image is built or pushed for it.

```bash
./build.sh -i            # Build only the e2b-webhook image.
./build.sh -i webhook    # Same as above (webhook is an alias for e2b-webhook).
```

> Note: During deployment, `--deploy services` builds the required images itself. This option is useful for pre-building the webhook image separately or for cases that require custom image contents.

### 1.7 Packaging the Source for Distribution (Optional)

Use this option to copy the source package to an offline environment for compilation:

```bash
./build.sh -p                             # Full source package (excludes vendor / bin / firecracker / doc, etc.).
./build.sh --package-slim                 # Minimal build package (only the files required for building and deployment, < 5MB).
./build.sh --package-slim -n my-release   # Specify the output name my-release.tar.xz.
```

After extracting the package on the target machine, prepare the build environment as described in 1.1, and then run `./build.sh`. To build an RPM, follow section 1.5 in the packaging repository.

---

## 2. Quick Start

### 2.1 Choosing a Deployment Mode

| Scenario | Recommended path | Description |
|------|----------|------|
| Single-node / small-scale / quick evaluation | [5. Deployment: Nomad Mode (Single-Node)](#5-deployment-nomad-mode-single-node) | Docker + Nomad + Consul, one-click deployment with a script |
| Multi-node / production / native Kubernetes scheduling required | [6. Deployment: Kubernetes Mode (Production)](#6-deployment-kubernetes-mode-production) | Kubernetes + containerd + nerdctl, with optional cri-multiplex and e2b-webhook |

### 2.2 Quick Start with Nomad Mode

```bash
# 1. Install the RPM packages (both KASandbox and e2b-infra, in this order; or build from source as described in Chapter 1, "Building from Source").
#    KASandbox: deployment scripts, .env, helm, nomad, cri-multiplex, e2b-webhook
#    e2b-infra: orchestration binaries such as api/orchestrator/envd/client-proxy, image recipes, DB migrations, /fc-* assets
#    Both are installed to /opt/e2b-infra/. Run all the following commands in that directory.
rpm -ivh KASandbox-*.aarch64.rpm        # On x86_64 machines, choose the matching x86_64 package.
rpm -ivh e2b-infra-*.aarch64.rpm        # For Android / StratoVirt scenarios, install e2b-infra-android-*.aarch64.rpm instead (see 2.4).

# (Optional) To run Linux sandboxes with StratoVirt, install the matching e2b-infra-android variant (see 2.4) and install the latest stratovirt RPM from the openEuler 24.03-LTS-SP3 update repository before running the deployment scripts.
ARCH=$(uname -m)
BASE_URL="https://dl-cdn.openeuler.openatom.cn/openEuler-24.03-LTS-SP3/update/${ARCH}/Packages"
PKG=$(curl -fsSL "${BASE_URL}/" | grep -oE "stratovirt-[0-9][^\"']*\.${ARCH}\.rpm" | sort -V | tail -n 1)
dnf install -y "${BASE_URL}/${PKG}"

cd /opt/e2b-infra

# 2. Change SERVER_IP in .env to the local IP address.
vi .env

# 3. (Optional but recommended) Run the pre-deployment environment check and fix any FAIL items as prompted.
./check-env.sh

# 4. Download the components.
./build.sh --download

# 5. Install.
./build.sh --install

# 6. Start.
./build.sh --start

# 7. Manually prepare ubuntu:22.04-custom as described in 7.1, then upload it to Harbor (see 7.2 for details).
docker login <SERVER_IP>:2900 -u admin
docker tag ubuntu:22.04-custom <SERVER_IP>:2900/e2b-orchestration/ubuntu:22.04-custom
docker push <SERVER_IP>:2900/e2b-orchestration/ubuntu:22.04-custom

# 8. Build a template (--server-ip / --harbor-ip must match SERVER_IP in .env;
#    the default base image is ubuntu:22.04-custom, and the resulting template alias is ubuntu-22-04-custom-1).
python3 create_template.py --server-ip <SERVER_IP> --harbor-ip <SERVER_IP>

# 9. Create a sandbox (the default template is ubuntu-22-04-custom-1 from the previous step; use --template to specify another alias).
python3 create_sandbox.py --server-ip <SERVER_IP>
```

> [!NOTE]Note 
>
> Template aliases are derived automatically by `create_template.py` from the image name (see [7.3.1 Quick Build](#731-quick-build-create_templatepy)), and the default result is `ubuntu-22-04-custom-1`. `create_sandbox.py` uses the template with the same name by default. When you build other images, specify the template with `--template`.

### 2.3 Quick Start with Kubernetes Mode

**Prerequisites**: You must install and configure the Kubernetes cluster, containerd, and the cluster CNI yourself so that the target nodes are in the `Ready` state, and install `kubectl` and configure a working kubeconfig on the deployment machine. This document starts from the KASandbox deployment on an existing cluster. For cluster checks, see [6.2](#62-existing-cluster-checks).

```bash
# 1. Install the RPM packages (both KASandbox and e2b-infra, in this order; or build from source as described in Chapter 1, "Building from Source").
#    KASandbox: deployment scripts, .env, helm, nomad, cri-multiplex, e2b-webhook
#    e2b-infra: orchestration binaries such as api/orchestrator/envd/client-proxy, image recipes, DB migrations, /fc-* assets
#    Both are installed to /opt/e2b-infra/. Run all the following commands in that directory.
rpm -ivh KASandbox-*.aarch64.rpm        # On x86_64 machines, choose the matching x86_64 package.
rpm -ivh e2b-infra-*.aarch64.rpm        # For Android / StratoVirt scenarios, install e2b-infra-android-*.aarch64.rpm instead (see 2.4).

# (Optional) To run Linux sandboxes with StratoVirt, install the matching e2b-infra-android variant (see 2.4) and install the latest stratovirt RPM from the openEuler 24.03-LTS-SP3 update repository before running the deployment scripts.
ARCH=$(uname -m)
BASE_URL="https://dl-cdn.openeuler.openatom.cn/openEuler-24.03-LTS-SP3/update/${ARCH}/Packages"
PKG=$(curl -fsSL "${BASE_URL}/" | grep -oE "stratovirt-[0-9][^\"']*\.${ARCH}\.rpm" | sort -V | tail -n 1)
dnf install -y "${BASE_URL}/${PKG}"

cd /opt/e2b-infra

# 2. In .env, set SERVER_IP to the local IP address and DEPLOY_MODE=k8s.
vi .env

# 3. Download the components, then install and start the KASandbox Master node components.
./build.sh --download
./build.sh --k8s <node_name> --install --start

# 4. Deploy the KASandbox components on Worker nodes that have joined the cluster (multiple nodes allowed).
#    If no CNI option is specified, the CNI settings from the Master .env are used; add --cni-subnets as described in 6.4 if needed.
./deploy-worker.sh worker1 worker2

# 5. Manually install and verify the Ingress Controller as described in 6.5, then configure access through the *.e2b.app domain.
./k8s-deploy.sh configure-domain

# 6. Manually prepare ubuntu:22.04-custom as described in 7.1, then upload it to Harbor (see 7.2 for details).
docker login <SERVER_IP>:30443 -u admin
docker tag ubuntu:22.04-custom <SERVER_IP>:30443/e2b-orchestration/ubuntu:22.04-custom
docker push <SERVER_IP>:30443/e2b-orchestration/ubuntu:22.04-custom

# 7. Build a template (--server-ip / --harbor-ip must match SERVER_IP in .env;
#    the default base image is ubuntu:22.04-custom, and the resulting template alias is ubuntu-22-04-custom-1).
python3 create_template.py --server-ip <SERVER_IP> --harbor-ip <SERVER_IP>

# 8. Create a sandbox (the default template is ubuntu-22-04-custom-1 from the previous step; use --template to specify another alias).
python3 create_sandbox.py --server-ip <SERVER_IP>
```

> [!NOTE]Note 
>
>These two quick paths omit many optional items (Harbor protocol, Mooncake, cri-multiplex, e2b-webhook, and so on). See the corresponding chapters for the complete steps. You can run `./check-env.sh` before `--install` to check the prerequisites.

### 2.4 Installing the e2b-infra-android Variant (Android and StratoVirt Scenarios)

Building e2b-infra from source produces two variant RPMs. The file structure inside the two packages is identical. The only difference is whether the runtime stack binaries include the Android/Windows and StratoVirt orchestration patches (both the current Android sandbox and Linux sandboxes run with StratoVirt require the `e2b-infra-android` variant):

| Variant | Description |
|------|------|
| `e2b-infra-<version>.<arch>.rpm` | Standard variant, without Android-related patches |
| `e2b-infra-android-<version>.<arch>.rpm` | Android variant, with additional patches for VMM abstraction / StratoVirt backend, hostservice, Android template build, and so on |

Install only one of the two variants on a node, depending on the scenario. **Do not treat both variants as the active runtime stack at the same time**. The Android variant is installed to `/opt/e2b-infra-android/`.

The KASandbox RPM provides the deployment scripts and cri-multiplex / e2b-webhook, which are shared by both variants. The difference lies only in the e2b-infra package. Installation procedure:

```bash
# 1. Install KASandbox (provides deployment assets and cri-multiplex / e2b-webhook).
rpm -ivh KASandbox-*.aarch64.rpm
cd /opt/e2b-infra

# 2. Install the e2b-infra-android variant (replaces the standard e2b-infra package; if the standard package is installed, run rpm -e e2b-infra first).
rpm -ivh e2b-infra-android-*.aarch64.rpm

# 3. rsync bridge: deployment assets (deploy scripts, systemd units, helm, nomad) always reference /opt/e2b-infra,
#    so the Android variant runtime stack must be synced to /opt/e2b-infra/bin/ to take effect.
rsync -a /opt/e2b-infra-android/bin/ /opt/e2b-infra/bin/
chmod +x /opt/e2b-infra/bin/*.sh

# 4. Restart the runtime stack so the new binaries take effect.
systemctl restart e2b-orchestrator cri-multiplex
```

> [!NOTE]Note
>
> - Starting with 1.1.0, KASandbox is merged into a single package and no longer distinguishes between Android and non-Android builds, and RPM names no longer carry the `.android` suffix. Android capability differences are determined solely by the e2b-infra variant and are unrelated to this package.
> - Starting with Release 43, the `/fc-*` assets are installed with both e2b-infra variant packages, so the firecracker kernel image does not need separate handling during bridging.
> - Reinstalling or upgrading the KASandbox RPM overwrites `/opt/e2b-infra/.env` with the configuration bundled in the package. After upgrading, recheck the key configuration items (`SERVER_IP`, `DEPLOY_MODE`, `ENABLE_WEBHOOK`, `ORCHESTRATOR_TYPE`, `ORCHESTRATOR_STATIC_NODES`, Mooncake-related addresses, and so on) before running the deployment or restarting the services.
> - To switch back to the standard variant: run `rpm -e e2b-infra-android`, install the standard `e2b-infra-*.rpm` (the standard package installs directly to `/opt/e2b-infra/`), and then run `systemctl restart e2b-orchestrator cri-multiplex`.

---
---

## 3. Overview

### 3.1 Core Concepts

| Concept | Description |
|------|------|
| **Sandbox** | An isolated microVM based on Firecracker, used to run code |
| **Template** | The image definition of a sandbox, built from a Dockerfile |
| **API Service** | Entry point of the sandbox management API (port 3000) |
| **Client Proxy (edge)** | Sandbox connection proxy (port 3002). In Kubernetes mode, the corresponding Service name is `edge-api` |
| **Template Manager / Orchestrator** | Template build and sandbox lifecycle management (port 5008). The two names refer to the same service |
| **Harbor** | Local image registry that stores sandbox images |
| **PostgreSQL** | Metadata store (teams, users, templates, sandbox quotas) |
| **e2b-webhook** | Kubernetes admission controller that intercepts sandbox Pod creation (optional) |
| **cri-multiplex** | CRI multiplexer that enables native Kubernetes scheduling of E2B sandbox Pods (optional) |

### 3.2 Architecture and Port Summary

```txt
┌────────────────────────────────────────────────────────────┐
│ API Service (3000) ─ Client Proxy / edge (3002)             │
│        │                                                     │
│  Template Manager / Orchestrator (5008)                     │
│        │                                                     │
│  Nomad (4646) + Consul         ── Nomad mode                 │
│  Kubernetes + containerd       ── Kubernetes mode            │
│        │                                                     │
│  Firecracker microVM ── envd (49983)  ── in-sandbox proxy    │
└────────────────────────────────────────────────────────────┘
```

See [Appendix B: Component Ports and Addresses](#appendix-b-component-ports-and-addresses) for the complete list of ports and addresses. Only the core services are listed here:

| Component | Port / Address | Description |
|------|-------------|------|
| API Service | 3000 | Entry point of the sandbox management API |
| Client Proxy (edge) | 3002 | Sandbox connection proxy, used with the `*.e2b.app` domain |
| Template Manager / Orchestrator | 5008 | Template build and sandbox lifecycle management |
| Nomad | 4646 | Scheduler (Nomad mode), Web UI |
| Harbor | 2900 (HTTP) / 30443 (HTTPS) | Image registry. The protocol is controlled by `HARBOR_PROTOCOL` |
| cri-multiplex | `/run/cri-multiplex.sock` | CRI gRPC multiplexing (optional in Kubernetes mode) |
| envd | 49983 (in-sandbox) | In-sandbox daemon that allows the SDK to operate the sandbox |
| Checkpoint API | 49984 (logical routing port) | Handled by the host orchestrator and accessed through the sandbox domain (see [8.5](#85-checkpoint-creation-and-restoration)) |

### 3.3 Directory Structure

See [Appendix C: Directory Structure](#appendix-c-directory-structure) for the complete source directory tree and deployment target directory tree. The key points are as follows:

- The `deploy/` directory in the source repository contains the build / deployment scripts (`build.sh`, `k8s-deploy.sh`, `deploy-worker.sh`, and so on), the configuration template (`.env`), and the Nomad job definitions (`nomad/`).
- After installation with the two RPM packages (KASandbox first, then e2b-infra), everything is deployed to `/opt/e2b-infra/`: the scripts, `.env`, `helm/`, `nomad/`, and `dep/` come from KASandbox, and the orchestration binaries and Dockerfiles under `bin/` come from e2b-infra.
- All environment variables are configured in `.env`. See [4.2 Modifying the Configuration File](#42-modifying-the-configuration-file) and [Appendix A: Environment Variable Reference](#appendix-a-environment-variable-reference) for details.

---

## 4. Environment Preparation

### 4.1 System Requirements

| Item | Requirement |
|------|------|
| Operating system | openEuler2403sp3/openEuler2403sp5 |
| Architecture | x86_64 / arm64 |
| Memory | ≥ 16 GB (32 GB recommended) |
| Disk | ≥ 100 GB (mechanical drives are not supported) |
| Network | External network access (for downloading dependency packages) |
| Network backend | Must use `iptables-nft` (the nf_tables backend). `iptables-legacy` is not supported |

> **⚠️ Network backend requirement (iptables-nft)**: Firecracker microVMs and cri-multiplex use `iptables` to install forwarding rules such as DNAT / MASQUERADE / FORWARD. cri-multiplex cleans up orphaned rules by reading and deleting them with `nft list ruleset`. If the host `iptables` uses the legacy (xtables) backend, these rules do not interoperate with the Kubernetes network stack / nftables, causing HostPort forwarding and sandbox external network access to fail. Therefore, **`iptables` must use the nf_tables backend (iptables-nft)**.
>
> Check the current backend:
>
> ```bash
> iptables -V                 # Should show ... (nf_tables). If (legacy) is shown, the legacy backend is in use.
> alternatives --display iptables
> ```
>
> Switch to the nft backend (openEuler / RHEL family):
>
> ```bash
> alternatives --set iptables  /usr/sbin/iptables-nft
> alternatives --set ip6tables /usr/sbin/ip6tables-nft
> # Also make sure iptables-save / iptables-restore / ip6tables-save / ip6tables-restore point to the -nft variants.
> ```
>
> **Tip**: Before installation, run `./check-env.sh` to check the prerequisites (it supports separate checks for `--install` and `--start`). Every FAIL item comes with a fix suggestion.

**Installing the RPM Package (First Step)**

Before deploying any component, you must install **two** RPM packages, which together populate `/opt/e2b-infra/`:

| Package | Contents | Install order |
|---|---|---|
| `KASandbox-*.rpm` | Deployment scripts (`build.sh` / `deploy.sh` / `k8s-deploy.sh`, and so on), `.env` template, `helm/`, `nomad/`, `dep/`, `cri-multiplex`, `e2b-webhook` | First |
| `e2b-infra-*.rpm` | Orchestration binaries such as `api` / `orchestrator` / `envd` / `client-proxy` / `migrator` / `seed-db` / `fc-netns-exec`, `bin/*.Dockerfile`, PostgreSQL and ClickHouse migrations, `/fc-versions`, `/fc-kernels`, `/fc-busybox` | Second |

```bash
# Both packages are downloaded from their release pages for your architecture:
#   https://atomgit.com/src-openeuler/KASandbox/releases
#   https://atomgit.com/src-openeuler/e2b-infra/releases
rpm -ivh KASandbox-*.rpm
rpm -ivh e2b-infra-*.rpm

# Run all subsequent commands in /opt/e2b-infra/.
cd /opt/e2b-infra
```

> **Why the order matters**: KASandbox provides only the scripts and `cri-multiplex` / `e2b-webhook`. The orchestration binaries in `bin/` are supplied by e2b-infra. In addition, the `%pre` script of e2b-infra first removes duplicate migrations left in `/opt/e2b-infra/bin/migrations` by older KASandbox versions (they conflict with the `volumes` and `env deleted_at` migrations bundled since 2026.30 and cause db-migrator to fail). If you install e2b-infra before KASandbox, this cleanup does not happen.
>
> **What happens if only KASandbox is installed**: `bin/` has no `orchestrator` / `api` / `envd`, so `./build.sh --install` fails when copying `/usr/bin/orchestrator`, and `deploy.sh` has no `bin/*.Dockerfile` to build. The cluster cannot start.
>
> In Android / StratoVirt scenarios, replace the second package with `e2b-infra-android-*.rpm` and perform the rsync bridge as described in [2.4](#24-installing-the-e2b-infra-android-variant-android-and-stratovirt-scenarios).

### 4.2 Modifying the Configuration File

Open `.env` and change `SERVER_IP` to the local IP address:

```bash
vi .env
```

```bash
# Required
export SERVER_IP="10.10.10.10"    # Change this to the local IP address.

# Deployment mode
export DEPLOY_MODE=nomad          # nomad or k8s
```

> Resource quotas take effect in both Nomad and Kubernetes modes (as Nomad job resource limits and Kubernetes Deployment `resources` respectively).

Optional: adjust the resource quotas of the API and Template Manager according to the machine specifications (`RESOURCES` is the initial allocation and `LIMITS` is the upper bound. The defaults are designed for machines with 32 GB of memory and a high core count):

```bash
# API service (CPU unit: millicores (m) in Kubernetes, MHz in Nomad; 20000m = 20 cores)
export API_RESOURCES_CPU_COUNT=20000           # Initial CPU: 20 cores.
export API_RESOURCES_MEMORY_MB=20480           # Initial memory: 20GB.
export API_LIMITS_CPU_COUNT=20000              # CPU upper bound: 20 cores.
export API_LIMITS_MEMORY_MB=40960              # Memory upper bound: 40GB.

# Template Manager (2048m ≈ 2 cores)
export TEMPLATE_MANAGER_RESOURCES_CPU_COUNT=2048        # Initial CPU: ≈2 cores.
export TEMPLATE_MANAGER_RESOURCES_MEMORY_MB=8192        # Initial memory: 8GB.
export TEMPLATE_MANAGER_LIMITS_CPU_COUNT=2048           # CPU upper bound: ≈2 cores.
export TEMPLATE_MANAGER_LIMITS_MEMORY_MB=8192           # Memory upper bound: 8GB.
```

### 4.3 Disabling SELinux

```bash
setenforce 0
```

### 4.4 Downloading Components

> **Important**: You **must** download all component packages before installation. Otherwise, `--install` fails.

#### 4.4.1 Automatic Download (Recommended)

```bash
./build.sh --download
```

This downloads all required components to the `dep/` directory, including binary packages, Docker images, and Python dependencies.

#### 4.4.2 Manual Download (Binary Components)

If the network is restricted, you can download the following components to the `dep/` directory manually.

**Nomad Mode Components**

| Component | Version | x86_64 download URL | arm64 download URL |
|------|------|----------------|---------------|
| Docker | 25.0.5 | <https://download.docker.com/linux/static/stable/x86_64/docker-25.0.5.tgz> | <https://download.docker.com/linux/static/stable/aarch64/docker-25.0.5.tgz> |
| Docker Compose | 2.40.2 | <https://github.com/docker/compose/releases/download/v2.40.2/docker-compose-linux-x86_64> | <https://github.com/docker/compose/releases/download/v2.40.2/docker-compose-linux-aarch64> |
| Nomad | 1.10.4 | <https://releases.hashicorp.com/nomad/1.10.4/nomad_1.10.4_linux_amd64.zip> | <https://releases.hashicorp.com/nomad/1.10.4/nomad_1.10.4_linux_arm64.zip> |
| Consul | 1.21.4 | <https://releases.hashicorp.com/consul/1.21.4/consul_1.21.4_linux_amd64.zip> | <https://releases.hashicorp.com/consul/1.21.4/consul_1.21.4_linux_arm64.zip> |
| Harbor | 2.13.0 | <https://github.com/goharbor/harbor/releases/download/v2.13.0/harbor-offline-installer-v2.13.0.tgz> | <https://github.com/wise2c-devops/build-harbor-aarch64/releases/download/v2.13.0/harbor-offline-installer-aarch64-v2.13.0.tgz> |

**Additional Components for Kubernetes Mode**

Kubernetes mode includes all components of Nomad mode (except Docker and Docker Compose) and additionally requires:

| Component | Description | Installation |
|------|------|----------|
| Kubernetes | A ready cluster, node kubelet, and kubectl on the deployment machine | Installed and configured by the user. This document does not provide cluster installation steps. |
| Nginx Ingress Controller | Ingress routing controller | Installed and verified as ready manually by the user. The deployment scripts do not install it (see [6.5 Configuring Domain Access](#65-configuring-domain-access)) |
| containerd | Container runtime | Prepared and configured by the user when installing Kubernetes |
| nerdctl | containerd CLI | Replaces Docker commands |
| helm | Kubernetes package manager | Used to uninstall e2b-api |

> [!NOTE]Note 
>
> Kubernetes, containerd, the cluster CNI, and kubectl must be installed and configured by the user before running the KASandbox deployment scripts. Before using domain access, the Ingress Controller must also be installed and verified as ready manually by the user. See [6.5 Configuring Domain Access](#65-configuring-domain-access).

#### 4.4.3 Container Images

The following images are pulled from the Huawei Cloud SWR image registry and are handled automatically during deployment:

| Architecture | Image | Local tag | Mode | Download URL |
|------|------|----------|------|----------|
| x86_64 | Redis | redis:7.4.4-alpine | Common | swr.cn-north-4.myhuaweicloud.com/ddn-k8s/docker.io/redis:7.4.4-alpine |
| x86_64 | Debian | debian:bookworm-slim | Common | swr.cn-north-4.myhuaweicloud.com/ddn-k8s/docker.io/library/debian:bookworm-slim |
| x86_64 | PostgreSQL | postgres:latest | Common | swr.cn-north-4.myhuaweicloud.com/ddn-k8s/docker.io/postgres:latest |
| arm64 | Redis | redis:7.4.4-alpine | Common | swr.cn-north-4.myhuaweicloud.com/ddn-k8s/docker.io/redis:7.4.4-alpine-linuxarm64 |
| arm64 | Debian | debian:bookworm-slim | Common | swr.cn-north-4.myhuaweicloud.com/ddn-k8s/docker.io/library/debian:bookworm-slim-linuxarm64 |
| arm64 | PostgreSQL | postgres:latest | Common | swr.cn-north-4.myhuaweicloud.com/ddn-k8s/docker.io/postgres:latest-linuxarm64 |
| arm64 | BusyBox | busybox:latest | Kubernetes | swr.cn-north-4.myhuaweicloud.com/ddn-k8s/docker.io/library/busybox:latest-linuxarm64 |
| arm64 | Ubuntu | ubuntu:24.04 | Kubernetes | swr.cn-north-4.myhuaweicloud.com/ddn-k8s/docker.io/ubuntu:24.04-linuxarm64 |

**e2b-webhook Image (Optional in Kubernetes Mode)**

This image is required only when the webhook is enabled in Kubernetes mode (`ENABLE_WEBHOOK=true`). The e2b-webhook image is **no longer downloaded separately**. Instead, `./build.sh -i` builds it from the local source (`e2b-webhook/` directory) together with the other component images:

```bash
./build.sh       # Build bin/e2b-webhook (along with the other component binaries).
./build.sh -i    # Build the e2b-webhook image.
```

> [!NOTE]Note
>
> - The image is built inside the source tree, so no external registry access is needed.
> - `deploy.sh` pushes it to Harbor during deployment. See [6.8 Optional Component: e2b-webhook](#68-optional-component-e2b-webhook) for details.

#### 4.4.4 Python and System Dependencies

**Python dependencies**

| Package | Version | Installation command | Purpose |
|-----|------|----------|------|
| e2b | `py-sdk/` in this repository (source) | Install from source as described in [4.4.5](#445-installing-the-python-sdk-from-source) | Standard sandbox operations |

Install e2b from the source in this repository as described in [4.4.5](#445-installing-the-python-sdk-from-source).

**System dependencies**

| Package | Purpose | Installation command |
|----|------|----------|
| curl | HTTP requests | `yum install -y curl` |
| unzip | Extracting zip archives | `yum install -y unzip` |
| jq | JSON processing | `yum install -y jq` |
| tar | Extracting tar archives | `yum install -y tar` |
| rsync | File synchronization | `yum install -y rsync` |
| dnsmasq | DNS service | `yum install -y dnsmasq` |
| openssl | SSL certificates | `yum install -y openssl` |
| python3 / pip | E2B SDK | `yum install -y python3 python3-pip` |
| socat | Port forwarding | `yum install -y socat` |
| websocat | WebSocket proxy (for SSH connections inside sandboxes) | Not provided for download. Obtain a static executable (musl build) matching your architecture yourself. See 7.1 Creating Sandbox Images |

#### 4.4.5 Installing the Python SDK from Source

The `py-sdk/` directory in this repository provides the synchronous `Sandbox`, asynchronous `AsyncSandbox`, and template building interfaces. It requires Python 3.10 or later and lower than 4.0 (`pyproject.toml` declares `^3.10`). Run the following commands from the repository root.

**Virtual environment installation (recommended)** — changes to the `py-sdk/` source take effect immediately:

```bash
python3 -m venv ~/.venvs/kasandbox-sdk
source ~/.venvs/kasandbox-sdk/bin/activate
python -m pip install -e ./py-sdk
python -m pip check
```

**Global installation** — no venv needed, shared by multiple users / scripts / systemd services (requires `sudo`):

```bash
sudo python3 -m pip install ./py-sdk
# If `externally-managed-environment` (PEP 668) is reported, use:
sudo python3 -m pip install --break-system-packages ./py-sdk
```

A global installation occupies the system site-packages and may conflict with `python3-*` RPM packages or other pip installations. Use a venv for multi-version or isolated scenarios.

**Verification** (no server connection):

```bash
python -c "import e2b; print(e2b.__file__)"   # A development install should point to py-sdk/e2b/__init__.py.
```

**Offline distribution**: build a wheel and install it on the target machine:

```bash
bash py-sdk/scripts/build-wheel.sh            # Output goes to py-sdk/dist/.
python -m pip install py-sdk/dist/e2b-*.whl  # Runtime dependencies must still be satisfied.
```

During installation, pip fetches runtime dependencies according to `pyproject.toml` and installs `poetry-core` in an isolated environment, so Poetry does not need to be preinstalled. For offline use, prepare the dependencies yourself. After installation, configure authentication information and proceed as described in [8.1 Creating a Sandbox with the SDK](#81-method-1-creating-a-sandbox-with-the-sdk).

### 4.5 Mooncake Configuration (Optional)

Mooncake is a distributed memory-semantic layer component that accelerates cross-node memory sharing. **Configure it only when `STORAGE_PROVIDER=MooncakeBucket`**. Skip this section for other storage backends.

```bash
export STORAGE_PROVIDER=MooncakeBucket
```

**Required settings**

| Variable | Description | Example |
|------|------|------|
| `MOONCAKE_MASTER_ADDR` | Cluster master address (fixed node) | `141.61.17.196:50055` |
| `MOONCAKE_METADATA_SERVER` | Metadata service address (fixed node) | `http://141.61.17.196:8015` |

> For the complete configuration, verification, and troubleshooting procedure for direct uploads from external clients, see the related document.
> The layer file (`COPY`) upload endpoint is constructed automatically from `MOONCAKE_LOCAL_HOSTNAME` (node IP) and `GRPC_PORT` (the template-manager port). Clients connect directly to the HTTP channel of template-manager (the same port as gRPC), so no separate configuration is required.

**Automatically obtained (no manual configuration)**

The following variables obtain the node IP automatically. In systemd multi-NIC scenarios, you can specify the address with `NODE_LOCAL_IP` in `.env`:

| Variable | Nomad raw_exec | systemd (Kubernetes / Nomad) |
|------|-----------|----------|
| `MOONCAKE_LOCAL_HOSTNAME` | `$${attr.unique.network.ip-address}` | Resolved by `orchestrator-run.sh` |
| `MC_TCP_BIND_ADDRESS` | `$${attr.unique.network.ip-address}` | Resolved by `orchestrator-run.sh` |

**Optional settings**

| Variable | Description | Default |
|------|------|--------|
| `GLOG_logtostderr` | Write logs to stderr | `1` |
| `MOONCAKE_LOCAL_BUFFER_SIZE` | Local buffer size | `536870912` (512 MB) |
| `MOONCAKE_GLOBAL_SEGMENT_SIZE` | Global segment size | `0` |
| `MOONCAKE_PROTOCOL` | Transport protocol | `ub` |
| `MC_URMA_TRANS_MODE` | URMA transport mode | `RM` |
| `MOONCAKE_DEVICE_NAME` | Device name | `bonding_dev_0` |
| `MC_LOG_ENABLE` | Enable logging | `1` |
| `MC_LOG_DIR` | Log directory | `/var/log/mooncake` |
| `MC_LOG_LEVEL` | Log level | `TRACE` |
| `MC_STORE_LOCAL_HOT_CACHE_USE_SHM` | Use shared memory for the hot cache | `0` |
| `MC_STORE_LOCAL_HOT_BLOCK_SIZE` | Hot cache block size | `67108864` (64 MB) |
| `MC_STORE_LOCAL_HOT_ADMISSION_THRESHOLD` | Hot cache admission threshold | `1` |
| `MC_SLICE_SIZE` | Slice size | `1048576` (1 MB) |
| `MC_WORKERS_PER_CTX` | Worker threads per context | `8` |
| `MC_MAX_WR` | Maximum number of concurrent writes | `4` |
| `MC_URMA_BONDING_MULTIPATH_ENABLE` | Enable URMA bonding multipath transport | `on` |
| `MC_UB_NUMA_AFFINITY_ENABLE` | Enable UB NUMA affinity | `on` |
| `MOONCAKE_UPLOAD_SIGNING_SECRET` | HMAC key for upload URLs. Randomly generated in-process by default. When multiple replicas share the same entry point, this must be set explicitly and be identical on all nodes | Empty (randomly generated) |
| `MOONCAKE_UPLOAD_MAX_BYTES` | Maximum size of a single upload (bytes) | `10737418240` (10 GiB) |

**Configuration example**

```bash
# Open .env and change the master address and the metadata service address.
vi .env

# --- Mooncake ---
export MOONCAKE_MASTER_ADDR="10.10.10.10:50055"             # Change this to the master node IP.
export MOONCAKE_METADATA_SERVER="http://10.10.10.10:8015"   # Change this to the metadata service address.
export MOONCAKE_UPLOAD_PUBLIC_ENDPOINT="http://$SERVER_IP:5008"  # Must be a template-manager address reachable by clients; the port is the same as TEMPLATE_MANAGER_PORT.
```

> [!NOTE]
> Note In Nomad raw_exec mode, `MOONCAKE_LOCAL_HOSTNAME` and `MC_TCP_BIND_ADDRESS` obtain the node IP from Nomad attributes. In systemd mode, the wrapper obtains the local IP, and the value can be explicitly overridden in `.env`.
> Note The layer file upload URL is assembled from `MOONCAKE_LOCAL_HOSTNAME` (node IP) and `GRPC_PORT` (the template-manager port) and then returned to the `e2b` CLI, which requests it directly. Therefore, the node address must be reachable from the machine running the CLI. When the build node pool contains multiple nodes, each node signs out an address reachable from itself, so no additional configuration is needed. You only need to explicitly configure an identical `MOONCAKE_UPLOAD_SIGNING_SECRET` on all nodes when multiple nodes share the same entry point.

#### 4.5.1 Orchestrator Host Runtime Dependencies

Orchestrator runs only on the host. When Mooncake is enabled, each node that runs orchestrator must have the Mooncake, spdiag, and UMDK/URMA dependencies installed matching the orchestration binaries. You cannot merely copy the RPMs to the `bin/` directory.

```bash
# RPM package download URLs (KASandbox and the mooncake / spdiag dependency packages are all published on the Releases page).
#   https://atomgit.com/src-openeuler/KASandbox/releases

# Example: The actual package names and versions prevail (aarch64 / x86_64 must match the deployment architecture).
dnf install ./mooncake-*.rpm ./spdiag-*.rpm
ldconfig
ldd /opt/e2b-infra/bin/orchestrator | grep 'not found' # No output is expected.

```

> [!NOTE]Note
>
> - The RPM architecture, OS version, and library versions must match the Mooncake/spdiag libraries linked when the e2b-infra orchestration binaries were compiled. UMDK/URMA versions follow the dependencies of the corresponding release package. Missing libraries or version mismatches cause orchestrator to fail to start on the host.
> - Before starting the service, confirm that `ldd` reports no missing libraries, especially `libmooncake_store.so` and `libspdiag.so`. Systemd logs can be viewed with `journalctl -u e2b-orchestrator`.

### 4.6 Component Switches (Optional)

The PostgreSQL, Redis, and edge (Client Proxy) components can be trimmed as needed through switches in `.env`:

| Variable | Default | Behavior when disabled |
|------|--------|--------------|
| `ENABLE_POSTGRES` | `true` | The built-in PostgreSQL is not deployed, and an external instance is used instead (`POSTGRES_CONNECTION_STRING` points to the external address. In Kubernetes mode, also change `POSTGRES_URL` to the external instance address) |
| `ENABLE_REDIS` | `true` | The built-in Redis is not deployed: `REDIS_ENDPOINT` is automatically set to empty, the API falls back to in-memory mode, and `SANDBOX_STORAGE_BACKEND` is forced to `memory` |
| `ENABLE_EDGE` | `true` | edge (Client Proxy) is not deployed: sandbox domain routing (`*.e2b.app`) is unavailable and SDK connections to sandboxes through the domain are affected. Direct API access (creating and managing sandboxes) is unaffected |
| `ENABLE_API` | `true` | The built-in api is not deployed (Kubernetes mode only): the API is hosted externally. Note that edge (the `api.e2b.svc` upstream) and e2b-webhook depend on the built-in api Service, so disabling api requires disabling edge as well or handling the dependency yourself |

```bash
# .env example
export ENABLE_POSTGRES=true
export ENABLE_REDIS=true
export ENABLE_EDGE=true
export ENABLE_API=true
```

> [!NOTE]Note 
>
> All three switches use fixed assignments. To disable a component, change the value to `false` directly (sourcing `.env` overrides external environment variables).

After a component is disabled, the deployment script applies the coordinated trimming automatically:

| Switch | Nomad mode | Kubernetes mode |
|------|-----------|----------|
| `ENABLE_POSTGRES=false` | The postgres container is not started | Helm does not render the postgres resources, does not inject postgresUrl, does not create the wait-postgres initContainer, and does not label postgres nodes |
| `ENABLE_REDIS=false` | The redis job is not submitted, and redis image pull/push is skipped | Helm does not render the redis resources, does not inject `REDIS_URL`, and does not create the wait-redis initContainer |
| `ENABLE_EDGE=false` | The edge job is not submitted | Helm does not render the edge Deployment or the edge-api Service. `./k8s-deploy.sh configure-domain` is skipped entirely (both the CoreDNS rewrite and the wildcard Ingress point to edge-api) |
| `ENABLE_API=false` | — (effective in Kubernetes mode only) | Helm does not render the api Deployment or the api Service |

### 4.7 Orchestrator Hosting Modes (Optional)

Orchestrator (the same binary as Template Manager) runs only as a host process, and its management method is selected with `ORCHESTRATOR_TYPE` in `.env`. Kubernetes mode supports only systemd. Nomad mode can also use a raw_exec job:

| Value | Hosting mode | API node discovery |
|------|----------|--------------|
| `nomad` (default in Nomad mode) | Nomad system job (raw_exec) | Nomad Nodes API |
| `systemd` | The node runs `e2b-orchestrator.service` directly against the binary | StaticDiscovery (static list + gRPC health checks) |

```bash
# .env example: enable systemd hosting.
export ORCHESTRATOR_TYPE=systemd
# Static discovery list for the API (required in systemd mode):
# Format "nodeName1=InternalIP1,nodeName2=InternalIP2"; the key must match the orchestrator's NODE_ID.
export ORCHESTRATOR_STATIC_NODES="node1=10.0.0.11,node2=10.0.0.12"
```

A node list is also required for single-node deployments, for example `export ORCHESTRATOR_STATIC_NODES="nomad-node1=$SERVER_IP"`. Set the actual `SERVER_IP` first, and replace `nomad-node1` with the `NODE_ID` of that node:

- Nomad mode: If `NODE_ID` is not explicitly set, the wrapper queries `.config.NodeName` (not `.config.Name`) from the local Nomad agent's `/v1/agent/self` using the configured `NOMAD_ACL_TOKEN`. Use the following command to confirm the node name. If the query fails, the wrapper falls back to `hostname -s` and logs a warning in the service log. In that case the list key must also match the fallback value.
- Kubernetes mode: Use the Kubernetes Node name. The wrapper uses `hostname` by default. If kubelet is configured with `--hostname-override` or similar so that the two differ, set `NODE_ID` explicitly in `.env` on that node.
- In both modes, a `NODE_ID` explicitly set in the node's `.env` takes the highest priority, and the static node list key should use that value.

```bash
curl -fsS -H "X-Nomad-Token: ${NOMAD_ACL_TOKEN:-}" \
  "${NOMAD_ADDR:-http://127.0.0.1:4646}/v1/agent/self" | jq -r '.config.NodeName'
```

Key points:

- The repository `.env` presets `systemd`. If this variable is not set, Kubernetes defaults to `systemd` and Nomad defaults to `nomad` (raw_exec). The old value `k8s` has been removed and is rejected with an error during deployment startup validation.
- The only supported `DEPLOY_MODE` and `ORCHESTRATOR_TYPE` combinations are `k8s:systemd`, `nomad:nomad`, and `nomad:systemd`.
- In systemd mode, `build.sh` installs and starts `e2b-orchestrator.service` on the node (automatic restart on crash, sandbox draining within 10 minutes after SIGTERM, logs written to journald). Nomad does not submit a template-manager job. The Kubernetes chart no longer includes orchestrator workloads.
- In systemd mode, `ORCHESTRATOR_STATIC_NODES` must be configured before deploying the API. An empty or whitespace-only value causes an error exit before building images, pushing images, or submitting deployment resources. Building images only, generating an API key, or deploying the webhook independently does not require the list. With `ENABLE_API=false` in Kubernetes, the built-in API is not deployed and the list is not required (the Nomad API is not controlled by this switch). The list is the source of truth for nodes. After adding or removing a node, update it manually and rerun `./build.sh --deploy`. StaticDiscovery performs periodic gRPC health checks by default: a node is removed after 2 consecutive failures and added back after 1 success. The interval is adjusted by `E2B_STATIC_DISCOVERY_INTERVAL` on the API side. When `E2B_STATIC_DISCOVERY_HEALTHCHECK=false`, it degrades to pure static mode without health checks.

### 4.8 Template Storage Compression Configuration (Optional)

The platform supports frame-based compression (2 MiB frames) of templates and sandbox snapshots (`memfile` and `rootfs.ext4`) uploaded to the storage backend, and transparently decompresses them into the node's local cache on demand when read. This applies to all storage backends supported by the platform (such as `MinioBucket`, `MooncakeBucket`, and `Local`). Compression is controlled by the following three variables in `.env`:

| Variable | Description | Allowed values | Default |
|------|------|--------|--------|
| `COMPRESS_ENABLED` | Whether to enable template and snapshot storage compression | `true` / `false` (strict boolean. Values such as `yes` or `on` cause `orchestrator` to fail parsing at startup and exit) | `false` |
| `COMPRESS_TYPE` | Compression algorithm | `lz4` (recommended: high throughput and low latency overhead for builds and snapshots, and typical image sizes shrink to about 40%–50%) or `zstd` (higher compression ratio, down to about 30%, but higher CPU and memory overhead when persisting snapshots). **Case-sensitive**. Any other value or an empty value silently falls back to no compression | `lz4` |
| `COMPRESS_LEVEL` | Compression level (integer that applies only to `zstd` and is ignored by `lz4`, but a non-integer value causes `orchestrator` to fail parsing at startup and exit) | `1`–`4` (recommended: `2` or `3`). In `zstd` mode it **must be set explicitly** to `1`–`4`. An empty or unset value (the process default is `0`), a value `≤ 0`, or a value `> 4` causes all uploads to fail | `2` (preset in `.env`) |

```bash
# .env example: enable lz4 compression (recommended).
export COMPRESS_ENABLED=true
export COMPRESS_TYPE=lz4
export COMPRESS_LEVEL=2

# Switch to zstd for a higher compression ratio (levels 1-4).
# export COMPRESS_TYPE=zstd
# export COMPRESS_LEVEL=3
```

**Enabling or switching compression after deployment**:

1. Before changing the configuration, make sure there are no running sandboxes on **all nodes that run `orchestrator` / `template-manager`** (paused sandboxes may remain). If you have just performed a bulk pause, wait for background snapshot uploads to finish before restarting:

   ```bash
   pgrep -c firecracker        # The output should be 0.
   ```

2. Modify the `COMPRESS_*` variables in `/opt/e2b-infra/.env`, then apply the configuration according to the current hosting method:

   | Deployment and hosting method | Command to apply (run under `/opt/e2b-infra`) |
   |----------------|----------------------------------------|
   | `ORCHESTRATOR_TYPE=systemd` (both Kubernetes and Nomad) | `systemctl restart e2b-orchestrator` (`orchestrator-run.sh` reloads the local `.env` at startup, so there is no need to rerun the deployment scripts. For multi-node deployments, modify `.env` and restart on each node that runs this service) |
   | Nomad (`ORCHESTRATOR_TYPE=nomad`) | `bash deploy.sh --type nomad` |

3. After the service restarts and becomes ready (about 1–2 minutes for the API to rediscover the nodes), confirm on the nodes running `orchestrator` / `template-manager` that the process has loaded the new configuration:

   ```bash
   pid=$(pgrep -x orchestrator | head -1)
   [ -n "$pid" ] || pid=$(pgrep -x template-manage | head -1)
   tr '\0' '\n' < "/proc/${pid}/environ" | grep '^COMPRESS_'
   ```

After it is enabled, new template builds or paused sandboxes produce objects with a compression suffix in the corresponding build directory of the storage backend (such as `memfile.lz4`, `rootfs.ext4.lz4`, or `.zstd`).

Key points:

- The compression configuration applies only to templates and snapshots **uploaded** after it is enabled or switched. Historical objects are not recompressed. A single template or snapshot chain can mix layers in different compression formats (uncompressed, `lz4`, `zstd`), which are transparently decompressed on read.
- After compression is enabled and compressed objects have been written, do not roll the service back to an older version that does not support compression.
- All-zero regions occupy no storage space in the raw format, and random or already compressed data compresses poorly. Evaluate compression effectiveness using typical system or workload images.
- In multi-node deployments, the compression configuration must be consistent between `template-manager` and all `orchestrator` nodes.

### 4.9 Disabling Huge Pages (Optional)

If the host has not reserved HugeTLB huge pages, or you want to build templates and run sandboxes with regular memory pages, disable huge pages before building templates. In this section, huge pages refer to Firecracker's 2 MiB HugeTLB memory, not transparent huge pages (THP). Disabling THP cannot replace the configuration in this section.

Both the API and the build-side orchestration binaries must support `E2B_USE_HUGE_PAGES`.

#### 4.9.1 Configuration Locations and Precedence

| Configuration location | Role | What to do when disabling huge pages |
|----------|------|----------------|
| `/opt/e2b-infra/.env` | Source of deployment configuration | Explicitly set `E2B_USE_HUGE_PAGES` to `false` |
| API process environment | Determines the huge page parameters for template build requests, sandbox creation requests, and `/sandboxes/transform` responses | Ensure `E2B_USE_HUGE_PAGES=false` is actually injected, then redeploy the API |
| Template Manager build process environment | Determines the page size for build VMs and template memory files | Inject `E2B_USE_HUGE_PAGES=false` on all build nodes, then restart or redeploy according to the hosting method |
| Host huge page pool | Reserves physical memory and is configured separately from whether VMs use huge pages | Can be retained when only VM huge pages are disabled. To release the reserved memory, handle it separately as described in [4.9.4](#494-optionally-releasing-host-reserved-huge-pages) |

Precedence and scope:

- **A valid boolean value in the process environment takes precedence over the Firecracker version check**: `false` forces huge pages off and `true` forces them on. When the variable is unset, empty, or invalid, the decision falls back to the version check, and versions that support huge pages (usually 1.7 and later) may still enable them. Use the literal `false` to disable. Do not write `off`, `no`, or leave it empty.
- Values in `.env` are fixed assignments. When the deployment scripts or the systemd wrapper load it, they override external environment variables with the same name, so modify the existing configuration line in `.env` directly instead of only running `export` in the current terminal.
- Modifying the file does not change the environment of already running processes. The API and the build side must each have the configuration applied. **Modifying only the API or only the build side is not enough to keep template and sandbox configurations consistent.**
- Running sandboxes, existing templates, and memory snapshots are not automatically converted to regular pages. After switching, rebuild templates. You cannot convert old templates by only changing request parameters, and clients that call the orchestrator/CRI interfaces directly must also use huge page parameters consistent with the new templates.

#### 4.9.2 Modifying the Configuration and Applying It to Services

For an existing deployment, stop submitting new builds, wait for current builds, running sandboxes, and background snapshot uploads to finish, then restart the relevant services. Modify the existing configuration line in `/opt/e2b-infra/.env` on the deployment machine and on each build node:

```bash
export E2B_USE_HUGE_PAGES=false
```

**Deploying the API with Kubernetes**: The bundled `helm/values-template.yaml` passes `useHugePages` to the API Pod. After modifying `.env`, redeploy and wait for the API to become ready:

```bash
cd /opt/e2b-infra
bash deploy.sh --type k8s
kubectl -n e2b rollout status deployment/api
```

If you manage the chart with Helm directly, you can also set `useHugePages: "false"` in the persisted values file and upgrade the same release. When the deployment scripts regenerate values later, `.env` still takes precedence. For deployments where the built-in API is disabled (`ENABLE_API=false`), set the same environment variable in the external API's startup configuration.

**Build side hosted by systemd (both Kubernetes and Nomad)**: `orchestrator-run.sh` reads the local `.env` at startup. Run the following on each build node:

```bash
systemctl restart e2b-orchestrator
systemctl is-active e2b-orchestrator
```

Restarting only the API does not restart this host service, and restarting only the host service does not update the environment of the API container.

**Nomad deployment of the API or raw_exec build side**: The list of variables rendered by `deploy.sh` already includes `E2B_USE_HUGE_PAGES`, and `nomad/api.hcl` and `nomad/template-manager.hcl` inject it into their respective `task "start"`. After modifying `.env`, render again and submit the jobs:

```bash
cd /opt/e2b-infra
bash deploy.sh --type nomad
nomad job status api
# Check this job only when ORCHESTRATOR_TYPE=nomad.
nomad job status template-manager
```

When `ORCHESTRATOR_TYPE=nomad`, the build side is hosted by a raw_exec job, and resubmitting the job updates its environment. When `ORCHESTRATOR_TYPE=systemd`, this job is not submitted, and the build side still requires modifying the local `.env` and restarting the service as described above.

In `rendered/api.hcl` and, when applicable, `rendered/template-manager.hcl`, confirm that the final value is `E2B_USE_HUGE_PAGES = "false"` rather than the unsubstituted `${E2B_USE_HUGE_PAGES}`. Do not edit only the files in `rendered/`. The next deployment overwrites them.

#### 4.9.3 Rebuilding Templates

After confirming that both the API and the build side have taken effect, rebuild templates from the original images as described in [7.3 Building a Template](#73-building-a-template) and create sandboxes with the new build. Do not use old huge page templates as parent templates, and do not verify regular page mode by restoring from old memory snapshots. The memory page layout in old templates and snapshots is not rewritten by environment variables.

API sandbox creation and transform requests issued after the configuration change recalculate the huge page parameters, so do not continue mixing old huge page templates during the switchover. Environments that must keep running old templates should retain the original configuration and switch the entry point only after template migration is complete.

#### 4.9.4 Optionally Releasing Host-Reserved Huge Pages

`E2B_USE_HUGE_PAGES=false` controls only the page mode used by VMs and **does not release an already reserved HugeTLB huge page pool**. `init-client.sh` also allocates huge pages, generates `setup-hugepages.sh`, and enables `e2b-hugepages.service`. `start-client.sh` also contains independent huge page allocation logic.

Only when all workloads on a node that use huge pages have exited and the huge page pool is no longer needed, handle each node as follows:

1. Disable the boot-time configuration service, and remove or skip the huge page allocation and service generation sections in `init-client.sh` and, when applicable, `start-client.sh` from the actual initialization flow, keeping the other initialization steps. These sections currently do not read `E2B_USE_HUGE_PAGES`. `build.sh --start` calls `init-client.sh`, so rerunning it may reserve huge pages or enable the service again.

   ```bash
   systemctl disable --now e2b-hugepages.service
   ```

2. Check `/etc/sysctl.conf`, `/etc/sysctl.d/`, kernel boot parameters, and node initialization configuration, and remove non-zero huge page reservations set for E2B. If multiple page sizes or NUMA node pools are configured, check each of them. After modifying reservations in kernel boot parameters, also update the bootloader configuration and reboot the node during a maintenance window, then verify the actual values. Do not change configurations required by other workloads.
3. For the huge page pool of the default page size, first disable overcommit, then release free reserved pages:

   ```bash
   sysctl -w vm.nr_overcommit_hugepages=0
   sysctl -w vm.nr_hugepages=0
   grep -E 'HugePages_(Total|Free|Rsvd|Surp)|Hugepagesize|Hugetlb' /proc/meminfo
   ```

   The `sysctl -w` commands above change only the current runtime values. Persistence depends on the first two steps. Huge pages in use are not forcibly released. If `HugePages_Total` is still non-zero, check what is occupying them first. If a hugetlbfs mount was added to `/etc/fstab` for E2B and is no longer used, you can remove the mount separately. A hugetlbfs mount itself does not mean huge pages are reserved.

#### 4.9.5 Verification

**Check the process environment**. Do not check only `.env`:

```bash
# Kubernetes API: should output false.
kubectl -n e2b exec deployment/api -c api -- printenv E2B_USE_HUGE_PAGES

# systemd build side: should output E2B_USE_HUGE_PAGES=false; check every build node.
builder_pid=$(systemctl show -p MainPID --value e2b-orchestrator)
tr '\0' '\n' < "/proc/${builder_pid}/environ" | grep '^E2B_USE_HUGE_PAGES='
```

For the Nomad API, check with `nomad alloc exec -task start API_ALLOC_ID printenv E2B_USE_HUGE_PAGES`, replacing `API_ALLOC_ID` with the allocation ID of the running API. For the raw_exec build side, check `/proc/PID/environ` of the actual process on the corresponding node.

**Verify new templates**: When tracing is enabled, the build span's `env.huge_pages` should be `false`. For an API that supports `/sandboxes/transform`, call the interface with the new template and confirm that the returned `sandbox.hugePages` is `false`. This interface reflects only the parameters calculated by the API, so you must also actually create a sandbox from the new template and confirm that it succeeds without huge page allocation errors.

If the host huge page pool has not been released, a non-zero `HugePages_Total` does not mean VMs still use huge pages. Conversely, an empty pool does not mean the API or the build side has disabled huge pages. Confirm jointly from the process configuration, the new template build result, and the actual creation result.

---

## 5. Deployment: Nomad Mode (Single-Node)

Suitable for single-node or small-scale environments. It uses Docker + Nomad + Consul for scheduling.

### 5.1 Downloading Components

```bash
./build.sh --download
```

### 5.2 Installation

```bash
./build.sh --install
```

The installation process includes:

- Installing system dependencies (curl, jq, dnsmasq, and so on)
- Deploying the E2B SDK and configuration files
- Installing Docker / Consul / Nomad
- Pulling base images (Redis, PostgreSQL, Debian, and so on)
- Starting the PostgreSQL container
- Installing the Harbor image registry
- Generating Harbor SSL certificates (/etc/harbor/certs/)

### 5.3 Starting Services

```bash
./build.sh --start
```

The startup process includes:

- Initializing the client
- Starting PostgreSQL (skipped when `ENABLE_POSTGRES=false`)
- Starting Harbor and waiting for its health check
- Logging in to Harbor and creating the project
- Starting the Nomad server
- Appending the Nomad client configuration
- Deploying the E2B services (API, Template Manager, Redis, and so on, trimmed according to [4.6 Component Switches](#46-component-switches-optional), with the corresponding jobs not submitted when redis/edge is disabled)
- When `ORCHESTRATOR_TYPE=systemd`: the template-manager job is not submitted. Instead, `e2b-orchestrator.service` is installed and started (see [4.7 Orchestrator Hosting Modes](#47-orchestrator-hosting-modes-optional))

**Database initialization**: In container and Kubernetes modes, before running `seed-db`, `deploy.sh` waits up to 180 seconds and confirms that `public.teams` exists and that all migrations corresponding to `bin/migrations/*.sql` have been applied. Creating only the `teams` table does not let it proceed early. The migration files are provided by the e2b-infra package. On timeout, it prints the last database check result and stops initialization. After checking the database connection and the `db-migrator` logs and completing the migrations, you can rerun the deployment or run `./deploy.sh createapikey --db-mode container` (use `--db-mode k8s` for Kubernetes). When `ENABLE_POSTGRES=false`, built-in database initialization is still skipped.

### 5.4 Harbor Protocol Configuration

Harbor supports HTTP, HTTPS, and both protocols simultaneously. Control this with the `HARBOR_PROTOCOL` environment variable:

| Value | HTTP (2900) | HTTPS (30443) | Description |
|----|-------------|---------------|------|
| `http` | Enabled | Disabled | HTTP only. Requires configuring Docker insecure-registries |
| `https` | Disabled | Enabled | HTTPS only. Requires configuring containerd certificates in Kubernetes mode |
| `both` | Enabled | Enabled | Both protocols (default) |

```bash
# Use the default value both (HTTP and HTTPS both enabled).
./build.sh --start

# HTTP only.
HARBOR_PROTOCOL=http ./build.sh --start

# HTTPS only.
HARBOR_PROTOCOL=https ./build.sh --start
```

In HTTP mode, Docker trust must be configured (the script does this automatically):

```json
// /etc/docker/daemon.json
{
    "insecure-registries": ["<SERVER_IP>:2900"]
}
```

### 5.5 Verification

```bash
# Check the Nomad status.
ss -tlnp | grep 4646
```

Example output:

```bash
LISTEN 0      4096         0.0.0.0:4646       0.0.0.0:*   users:(("nomad",pid=1234,fd=11))
```

```bash
# Check the Harbor status.
curl -sk http://<SERVER_IP>:2900/api/v2.0/health | jq .
```

Example output:

```json
{
  "status": "healthy",
  "components": [
    { "name": "core", "status": "healthy" },
    { "name": "portal", "status": "healthy" }
  ]
}
```

Access the Nomad Web UI at `http://<SERVER_IP>:4646`. The token is in the `NOMAD_ACL_TOKEN` field of `/opt/e2b-infra/.env`.

---

## 6. Deployment: Kubernetes Mode (Production)

Suitable for multi-node and production environments. It deploys KASandbox on an existing Kubernetes cluster using containerd + nerdctl. **The Kubernetes cluster is installed, scaled, and maintained by the user. This document does not include cluster installation steps.**

> **Optional components**: ingress-nginx (for `*.e2b.app` domain access, required when running sandbox commands through the E2B SDK, see [6.5 Configuring Domain Access](#65-configuring-domain-access)), cri-multiplex, and e2b-webhook are all optional components in Kubernetes mode. See [6.7 Optional Component: cri-multiplex](#67-optional-component-cri-multiplex) and [6.8 Optional Component: e2b-webhook](#68-optional-component-e2b-webhook) respectively. If you do not need native Kubernetes scheduling of sandbox Pods, you can skip them entirely.

### 6.1 Prerequisites

- You have installed the Kubernetes cluster yourself, and the target nodes have joined the cluster and are in the `Ready` state
- containerd, the cluster CNI, and DNS on the nodes are configured and running properly
- kubectl is installed on the deployment machine, kubeconfig is configured with the current context pointing to the target cluster, and you have the permissions required for deployment
- Configure `ORCHESTRATOR_TYPE=systemd` and `ORCHESTRATOR_STATIC_NODES` (see [4.7](#47-orchestrator-hosting-modes-optional)). When Mooncake is enabled, install the [host runtime dependencies](#451-orchestrator-host-runtime-dependencies) on each orchestrator node.

### 6.2 Existing Cluster Checks

Before running the KASandbox deployment scripts, confirm the current kubectl context and cluster status:

```bash
kubectl config current-context
kubectl cluster-info
kubectl get nodes -o wide
kubectl get pods -n kube-system -o wide
```

Confirm that the target nodes are `Ready` and that the cluster network and DNS components are running properly. If these conditions are not met, complete the installation or repair according to the documentation of your Kubernetes distribution first, then continue with [6.3 Master Node Deployment](#63-master-node-deployment).

### 6.3 Master Node Deployment

On the existing cluster, perform the three steps of KASandbox component download, installation, and startup in order.

**Step 1: Download components**

```bash
./build.sh --download
```

**Step 2: Install the master node**

```bash
./build.sh --k8s <node_name> --install
```

If no node name is specified, the first node is selected automatically:

```bash
./build.sh --k8s --install
```

**Step 3: Start the master node**

```bash
./build.sh --k8s <node_name> --start
```

Additional steps in the startup process (compared with Nomad mode):

- Harbor configures the protocol according to `HARBOR_PROTOCOL` (default both)
- When HTTPS is enabled, configure the containerd certificates and registry
- Kubelet is restarted to apply the huge page configuration
- Node scheduling labels are set for the API and the built-in PostgreSQL (`ENABLE_POSTGRES=false` leaves out the postgres label). Orchestrator nodes are discovered through the static list
- Kubernetes Deployments are deployed
- Install and start the host `e2b-orchestrator.service` (see [4.7 Orchestrator Hosting Modes](#47-orchestrator-hosting-modes-optional))

### 6.4 Worker Node Deployment

**Confirming the prerequisites**

Run `deploy-worker.sh` on the master. The target nodes must be joined to the Kubernetes cluster by the user in advance and be in the `Ready` state, with containerd, kubelet, crictl, and a working RPM software source available. The script deploys orchestrator and cri-multiplex on existing nodes and does not join nodes to the cluster. The `curl` and `jq` tools on the worker are used for post-deployment health and CRI checks (`verify_worker`). The script installs them automatically through dnf/yum during dependency installation. The master requires kubectl cluster administration permissions and root SSH access. Workers do not need an administrator kubeconfig.

To run Linux sandboxes with StratoVirt on worker nodes, use the `e2b-infra-android` variant RPM in the installation package directory (`/home/e2b`), and before running `deploy-worker.sh`, download and install the latest `stratovirt` RPM on the target worker from `https://dl-cdn.openeuler.openatom.cn/openEuler-24.03-LTS-SP3/update/$(uname -m)/Packages` (the commands are the same as step 1 in 2.3). Without it, only the default Firecracker is used and nothing is affected.

Deployment behavior is controlled by command-line arguments and does not read legacy deployment environment variables. The master `.env` provides only service runtime configuration such as storage, Harbor, and Redis. Run `bash ./deploy-worker.sh --help` to view all options. Before running it, confirm that the following packages, certificates, and tools are ready. The script runs a preflight check (`preflight_check`) at startup and exits with an error if anything is missing:

| Item | Default path | Description |
|------|----------|------|
| Master runtime configuration | `/opt/e2b-infra/.env` (can be overridden with `--env-file`) | `SERVER_IP` must be configured. It inherits storage, Harbor, Mooncake, component switches, and other settings |
| Installation packages | `/home/e2b` (can be overridden with `--infra-src`) | Keep only one `KASandbox` RPM and one `e2b-infra` RPM (or the android variant). Dependency RPMs may be placed there as well. The two runtime stack variants cannot be provided at the same time, and the entire batch of nodes must match the package architecture |
| containerd registry certificate | `/etc/containerd/certs.d/<HARBOR_HOST>` | Can be overridden with `--cert-src`. The default Harbor address is `<SERVER_IP>:30443` |
| Harbor CA | `/etc/harbor/certs/harbor.crt` | Can be overridden with `--harbor-cert` |
| E2B API Token | `/root/.e2b/config.json` | Can be overridden with `--api-token` |
| Local tools | `kubectl`, `ssh`, `scp`, `rpm`, `timeout`, `jq` | `rsync` is additionally required when syncing Local templates |

```bash
# Without CNI arguments: the worker inherits the CNI settings from the master .env (disabled by default if not set in .env).
bash ./deploy-worker.sh worker1
bash ./deploy-worker.sh --parallel worker1 worker2

# Explicitly enable CNI for a single node; the kubelet's current endpoint is kept by default.
bash ./deploy-worker.sh --cni-subnet 10.240.4.0/22 worker1

# Also switch kubelet to cri-multiplex.
bash ./deploy-worker.sh --switch-kubelet --cni-subnet 10.240.4.0/22 worker1

# Deploy multiple nodes in parallel.
bash ./deploy-worker.sh --parallel \
  --cni-subnets 'worker1=10.240.4.0/22,worker2=10.240.8.0/22' worker1 worker2

# CNI is already configured manually on the node (see 6.7): existing configuration is preserved; if the configuration directory is empty, the script falls back to the default subnet and logs a warning.
bash ./deploy-worker.sh --cni-enabled true worker1
```

The script checks `ORCHESTRATOR_STATIC_NODES` in the master `.env` and logs a warning if the target node is missing, but still allows node installation to complete. Add the new node to the master list as `nodeName=InternalIP` (keeping existing nodes), confirm that the key matches the node's actual `NODE_ID`, and then run `./build.sh --deploy` to update the API configuration. Starting the services on the worker alone does not let the API discover the new node automatically. See [4.7 Orchestrator Hosting Modes](#47-orchestrator-hosting-modes-optional) for details.

`--cni-subnet` and `--cni-subnets` are both optional and mutually exclusive. When no CNI option is specified on the command line, the worker inherits `CRI_MULTIPLEX_CNI_ENABLED` / `E2B_CNI_SUBNET` from the master `.env`. If neither is set in `.env`, the worker does not enable cri-multiplex CNI by default (CNI plugins are not installed and no configuration is generated. Existing configuration is preserved but not enabled). When CNI is needed, use `--cni-subnet` or a mapping for a single node, and `--cni-subnets` to assign different subnets to all target nodes in a multi-node deployment. When parameters are provided explicitly, the script checks mapping completeness, CIDR format, and overlaps between node subnets and with E2B native network segments, and still reports errors. The mapping is used only to generate the configuration for the first time, and existing configuration is preserved. Changing the subnet of an existing node requires manual migration, see [6.7](#67-optional-component-cri-multiplex). The Pod/Service CIDRs and host network segments still need to be planned according to the actual cluster.

When CNI is already configured manually on the node (see [6.7](#67-optional-component-cri-multiplex)), use `--cni-enabled true` to enable it without specifying subnets: the existing conflist is preserved as is (neither generated nor rewritten), only CNI plugins are installed/verified, and cri-multiplex is started with `-cni-enabled=true`. If the node's CNI configuration directory is empty, the script falls back to generating the default subnet `10.240.0.0/22` and logs a warning. For multiple nodes, use `--cni-subnets` instead to explicitly plan non-overlapping subnets for each node. `--cni-enabled false` forces CNI to be disabled (it cannot be used together with subnet parameters).

Deployment is performed in the following order:

1. The master validates the packages and configuration, resolves the Redis Endpoints, and creates the RuntimeClasses.
2. RPMs, the current deployment scripts, certificates, and dedicated configuration are transferred through a node-specific staging directory. `SERVER_IP` remains the control plane address, `NODE_ID` uses the Kubernetes node name, and `NODE_LOCAL_IP` and the Mooncake local address use the node's InternalIP.
3. The worker backs up the original `.env`, installs the RPMs, and then writes the current scripts and dedicated configuration so that the RPMs do not overwrite them. The android variant bridges the runtime stack directories automatically. Missing required binaries, kernels, or OC shared libraries cause an error exit.
4. Initialization runs once, preserving mounted snapshot-cache/hugepages. In systemd mode, OC is installed and restarted to ensure the upgrade takes effect. When CNI is enabled (enabled in `.env`, subnets specified explicitly, or `--cni-enabled true`), plugins are installed and missing configuration is generated, while existing configuration is preserved. When CNI is not enabled, it is skipped, and cri-multiplex is then started.
5. The kubelet endpoint is switched as needed, and then OC `/health`, the cri-multiplex CRI interface, and node `Ready` status are checked. If any step fails, the node is counted as failed.

`--ready-timeout` controls the wait for each readiness check (default: 180 seconds). Kubernetes workers support only host systemd hosting for OC, and the legacy `ORCHESTRATOR_TYPE=k8s` configuration is rejected. The worker script does not create a full control plane or build OC images.

**Local Storage and Sandbox Verification**

Local template data must be accessible on the target worker. You can either mount a shared directory in advance or explicitly specify the template and build cache directories on the master to sync them once:

```bash
# Use your actual storage configuration; the default directories are usually /tmp/templates and /tmp/build-cache.
# The sync runs after the worker installs dependencies and before the sandbox smoke check, and does not delete remote files.
bash ./deploy-worker.sh --cni-subnet 10.240.4.0/22 \
  --local-storage-dirs '/tmp/templates,/tmp/build-cache' \
  --smoke-pod-config /root/e2b-pod.json worker1
```

`--smoke-pod-config` specifies a PodSandbox JSON that can be used with `crictl runp --runtime e2b`, and must include annotations such as the actual template and build ID. The script generates a unique UID for each worker, creates a sandbox, checks that it is ready, and then stops and deletes it. Cleanup also runs if the check fails. If the file is not provided, only service and node readiness are checked, with an explicit notice that the sandbox creation test was not performed. Local sync creates a copy of the data at deployment time. Templates built later still need to be synced again or stored on shared storage.

### 6.5 Configuring Domain Access

When running sandbox commands through the E2B SDK, you must configure three layers of domain resolution so that both the host and the Pods inside the cluster can reach sandboxes through `*.e2b.app`. You can use automatic or manual configuration.

> **Prerequisite**: This section depends on the edge (Client Proxy) component. If `ENABLE_EDGE=false` in `.env`, `configure-domain` is skipped entirely and `*.e2b.app` domain routing is unavailable (see [4.6 Component Switches (Optional)](#46-component-switches-optional)).

**Preliminary step: Manually install the Nginx Ingress Controller**

Traffic for the `*.e2b.app` domain is forwarded to Client Proxy (edge-api:3002) through Ingress. The Ingress Controller is installed, upgraded, and maintained by the user. KASandbox deployment scripts (including `k8s-deploy.sh create/all`) do not install this component.

Select a compatible version based on your Kubernetes version and node architecture (amd64/arm64), install it manually following the [ingress-nginx installation guide](https://kubernetes.github.io/ingress-nginx/deploy/), and use an image source accessible from the cluster nodes. If a Controller already exists, also confirm that it is ready. The presence of the Namespace or Deployment alone does not prove a successful installation.

The [dep/ingress-nginx.yaml](../../deploy/dep/ingress-nginx.yaml) in the project is provided for manual installation reference only. It contains Controller v1.15.1 and the certificate tool kube-webhook-certgen v1.6.9, with the image source `k8s.m.daocloud.io`. This YAML does not contain image files and is not an image package that can be installed offline directly. The resource names in this manifest are used as examples below. When using another installation method, replace them with the actual names.

Before applying the reference manifest manually:

- Modify the three `image:` entries according to your network environment: one for the Controller and one each for the admission-create and admission-patch certificate Jobs. For offline environments, first sync the two types of images to an internal registry accessible from the nodes, or import them into the containerd image store actually used by each node.
- Images must include the target node architecture. When using `@sha256:`, it must match the actual manifest digest in the target registry. Identical tags do not guarantee identical digests.
- The Service type in the reference manifest is `LoadBalancer`. In bare-metal environments without an external LB, you can use `NodePort` or MetalLB as needed, and confirm that HTTP port 80, required for subsequent domain access, is reachable.

```bash
# Run in the deployment directory; first edit the image addresses and Service settings in the copy.
cp dep/ingress-nginx.yaml /tmp/ingress-nginx.yaml
vi /tmp/ingress-nginx.yaml
kubectl apply -f /tmp/ingress-nginx.yaml

# Confirm that the certificate Jobs have completed and the Controller is ready.
kubectl wait --namespace ingress-nginx \
  --for=condition=complete \
  job/ingress-nginx-admission-create job/ingress-nginx-admission-patch \
  --timeout=180s
kubectl rollout status deployment/ingress-nginx-controller \
  --namespace ingress-nginx --timeout=180s

kubectl get pods,jobs -n ingress-nginx
kubectl get secret ingress-nginx-admission -n ingress-nginx
kubectl get svc ingress-nginx-controller -n ingress-nginx
kubectl get ingressclass nginx
```

If any readiness check fails, troubleshoot and fix it first, then continue with domain configuration:

```bash
kubectl get events -n ingress-nginx --sort-by=.lastTimestamp
kubectl describe pods -n ingress-nginx
kubectl logs -n ingress-nginx job/ingress-nginx-admission-create
kubectl logs -n ingress-nginx job/ingress-nginx-admission-patch
```

For `ImagePullBackOff` or pull timeouts, check the image source, node network, registry credentials, and image architecture first. `secret "ingress-nginx-admission" not found` is usually a consequence of the certificate Job not having succeeded yet. Check the corresponding Job first.

**Option 1: Automatic domain access configuration (recommended)**

```bash
./k8s-deploy.sh configure-domain
```

The script completes all three layers of configuration in one step:

| Step | Operation |
|------|------|
| 1 | Check the Ingress Controller: verify whether `ingress-nginx-controller` exposes port 80, and print a warning if it does not |
| 2 | Configure the CoreDNS rewrite: automatically add `rewrite name regex .*\.e2b\.app\.$ edge-api.e2b.svc.cluster.local` to the Corefile and restart coredns (idempotent) |
| 3 | Create the wildcard Ingress: `kubectl apply -f dep/wildcard-ingress.yaml` to forward `*.e2b.app` to `edge-api:3002` (requires the `e2b` namespace, skipped if it has not been deployed) |

> If the `e2b` namespace has not been created yet, step 3 is skipped with a prompt. After the e2b deployment completes, run `./k8s-deploy.sh configure-domain` again to create it.

**Option 2: Manual domain access configuration (three steps)**

**Step 1: Make the Ingress Controller listen on port 80**

```bash
kubectl edit svc -n ingress-nginx ingress-nginx-controller
# Add an HTTP port 80 mapping to ports.
```

**Step 2: Deploy the wildcard Ingress**

Create a `*.e2b.app` wildcard Ingress that forwards requests to `edge-api:3002`:

```bash
# Change the namespace (the namespace where edge-api resides) and the service name in dep/wildcard-ingress.yaml to match your environment, and then apply it.
kubectl apply -f dep/wildcard-ingress.yaml
```

**Step 3: Configure the CoreDNS rewrite rule**

```bash
kubectl edit configmap coredns -n kube-system
# Add: rewrite name regex .*\.e2b\.app\.$ edge-api.e2b.svc.cluster.local

kubectl rollout restart deployment coredns -n kube-system
```

### 6.6 Verification

Verify that KASandbox is deployed successfully in the existing Kubernetes cluster by checking whether the following components are running properly.

**Core components (must be running, in the `e2b` namespace)**

```bash
kubectl get pods -n e2b -o wide
```

Expect all the following Pods to be `Running` with `READY 1/1`:

| Pod | Description |
|-----|------|
| `postgres-*` | Metadata store (teams / users / templates / sandbox quotas). Not deployed when `ENABLE_POSTGRES=false` |
| `redis-*` | Cache / session store. Not deployed when `ENABLE_REDIS=false`, see [4.6 Component Switches (Optional)](#46-component-switches-optional) |
| `api-*` | API service (port 3000), running in the control node pool |
| `edge-*` | Client proxy (port 3002), running in the control node pool. Not deployed when `ENABLE_EDGE=false` |

> Template Manager / Orchestrator is hosted by systemd on each sandbox node. Verification commands: `systemctl status e2b-orchestrator`, `journalctl -u e2b-orchestrator -f` (see [4.7 Orchestrator Hosting Modes (Optional)](#47-orchestrator-hosting-modes-optional)).

**Optional components (enabled/deployed as needed)**

| Component | Namespace | Check command | Expected |
|------|---------|----------|------|
| e2b-webhook | `e2b` | `kubectl get pods -n e2b -l app.kubernetes.io/name=e2b-webhook` | Running (when `ENABLE_WEBHOOK=true`) |
| ingress-nginx | `ingress-nginx` | `kubectl get pods -n ingress-nginx` | Running |
| coredns | `kube-system` | `kubectl get pods -n kube-system \| grep coredns` | Running |
| wildcard-e2b-app | `e2b` (Ingress) | `kubectl get ingress -n e2b` | `wildcard-e2b-app` exists (after domain access is configured) |

### 6.7 Optional Component: cri-multiplex

cri-multiplex is a CRI gRPC multiplexer that lets kubelet schedule both **containerd** (regular Pods) and the **E2B orchestrator** (sandbox Pods) through a single Unix socket.

```txt
Kubelet ──Unix socket──▶ cri-multiplex
                           ├── RuntimeHandler != "e2b" ──▶ ContainerEngine ──▶ containerd
                           └── RuntimeHandler == "e2b" ──▶ E2BEngine ──▶ orchestrator:5008
```

**Prerequisites**: The Kubernetes cluster is ready, kubelet was initialized by kubeadm, containerd is running, orchestrator is reachable (default `localhost:5008`), and the binary was installed to `/opt/e2b-infra/bin/cri-multiplex` with the RPM.

**Deployment workflow** (split into three steps, run them on each node in order):

**Step 1: Install CNI plugins and plan subnets**: Run `./k8s-deploy.sh download-cni` (skip if already installed through `prep`), and plan non-overlapping subnets and cross-node routes per node. Missing CNI configuration is generated automatically during deployment. You do not need to create configuration files manually.

**Step 2: Deploy the cri-multiplex service** (check the binary, create the systemd service, create the RuntimeClass):

```bash
./k8s-deploy.sh cri-multiplex
# For multiple nodes, specify a separate subnet for each node, for example:
# E2B_CNI_SUBNET=10.240.4.0/22 ./k8s-deploy.sh cri-multiplex
```

| Step | Operation |
|------|------|
| 1 | Check the binary `/opt/e2b-infra/bin/cri-multiplex` and the CNI plugins. Report an error if either is missing |
| 2 | If CNI configuration is missing, atomically generate `e2b-bridge.conflist` (written to a temporary file and then `mv`ed, so an interruption never leaves a partial file). The default is `10.240.0.0/22`, which can be overridden with `E2B_CNI_SUBNET`. A warning is printed if no subnet is specified: in per-node multi-node deployments, each node must explicitly specify a non-overlapping subnet. Existing non-empty `.conflist` / `.conf` / `.json` configurations are preserved. An empty file is treated as the residue of an interrupted write, and an error asks you to delete it and rerun |
| 3 | Create the systemd service: start on boot and restart automatically on crash, then wait for `/run/cri-multiplex.sock` to become ready |
| 4 | Create the RuntimeClasses `android`, `e2b`, and `cube`. Pods select the backend through `runtimeClassName` |

**Step 3: Switch the kubelet endpoint** (after confirming that the service and socket are ready, switch kubelet from `containerd.sock` to `cri-multiplex.sock` and restart it so that scheduling goes through cri-multiplex):

```bash
./k8s-deploy.sh kubelet-endpoint
```

| Step | Operation |
|------|------|
| 1 | Change the kubelet startup parameter: switch runtime-endpoint to `unix:///run/cri-multiplex.sock` (idempotent, with automatic backup of the original file). By default this changes `/var/lib/kubelet/kubeadm-flags.env`. **The actual path depends on how kubelet is started**. See the note below |
| 2 | Restart kubelet: apply the new endpoint and confirm that kubelet is running |

> [!NOTE]Note
>
> 1. The configuration location and parameter format may differ depending on how kubelet is started. When kubelet is initialized by kubeadm, the file is generally `/var/lib/kubelet/kubeadm-flags.env` (the default path). If kubelet is started by a custom systemd unit or another method, runtime-endpoint may be set in the startup parameters or in a separate configuration file. The script handles the kubeadm method by default. For other scenarios, adjust it according to the actual startup method, or use `KUBELET_FLAGS_FILE` to specify the configuration file path.
> 2. `cri-multiplex` only deploys the service and does not switch the endpoint. `kubelet-endpoint` is idempotent and skips the change if the endpoint already points to `cri-multiplex.sock`. Using both together completes the cri-multiplex integration. You can also distribute `kubelet-endpoint` separately over SSH to run on other nodes.

**cri-multiplex command-line parameters**

The deployment scripts write commonly used parameters into the systemd unit (such as `-cni-enabled` and `-cni-conf-dir`). The following is a complete description of all `cri-multiplex` startup parameters (also available through `cri-multiplex -h`), for reference when running it manually or adjusting the systemd unit.

**Basics and sockets**

| Parameter | Default | Description |
|------|--------|------|
| `-socket` | `/run/cri-multiplex.sock` | CRI gRPC Unix socket that kubelet connects to |
| `-containerd-socket` | `/run/containerd/containerd.sock` | containerd socket used to proxy regular Pods |
| `-admin-socket` | `/run/cri-multiplex/admin.sock` | Node-local admin gRPC service socket (Pause/Checkpoint/GetSandboxRuntime) |
| `-state-dir` | `/var/lib/cri-multiplex/state` | Persistent state directory (JSON state store) |
| `-runtime-name` | `e2b-cri-shim` | Runtime name reported by the CRI Version API |

**Orchestrator connection**

| Parameter | Default | Description |
|------|--------|------|
| `-orchestrator-address` | `localhost:5008` | E2B orchestrator gRPC address (SandboxService) |
| `-orchestrator-proxy-address` | `localhost:5007` | E2B orchestrator HTTP proxy address (envd interaction) |

**Node identity**

| Parameter | Default | Description |
|------|--------|------|
| `-node-ip` | Empty (auto-detected) | Node IP in host network mode. When left empty, the IPv4 address of the first non-virtual NIC is selected automatically |
| `-node-name` | `$NODE_NAME` environment variable | Kubernetes node name |

**CNI networking**

| Parameter | Default | Description |
|------|--------|------|
| `-cni-enabled` | `false` | Enable CNI networking for E2B pod sandboxes |
| `-cni-conf-dir` | `/etc/cni/net-e2b.d` | e2b-dedicated CNI configuration directory (isolated from the cluster's `/etc/cni/net.d`) |
| `-cni-bin-dir` | `/opt/cni/bin` | CNI plugin binary directory |
| `-cni-ifname` | `eth0` | CNI interface name inside the pod netns |
| `-cni-netns-dir` | `/var/run/netns` | Named CNI network namespace directory |
| `-cni-pool-enabled` | `false` | Enable the CNI netns/veth warm pool (takes effect only together with `-cni-pool-size > 0`) |
| `-cni-pool-size` | `0` | Warm pool size (0 disables it. RunPodSandbox reuses pooled entries to skip serialized CNI ADD under concurrency) |

**Other backends (AgentENV / Cube)**

| Parameter | Default | Description |
|------|--------|------|
| `-agentenv-enabled` | `false` | Enable the AgentENV runtime backend |
| `-agentenv-runtime-address` | Empty | AgentENV Runtime gRPC target (for example, `unix:///run/agentenv/agentenv-runtime.sock`) |
| `-cube-enabled` | `false` | Enable the Cube runtime (Cubelet CubeboxMgr) |
| `-cubelet-address` | `127.0.0.1:9999` | Local Cubelet CubeboxMgr gRPC address |

**Orphan resource cleanup**

| Parameter | Default | Description |
|------|--------|------|
| `-orphan-reconcile-enabled` | `true` | Enable orphan resource reconciliation |
| `-orphan-reconcile-interval` | `60s` | Orphan reconciliation interval |
| `-orphan-grace-period` | `120s` | Grace period before reclaiming orphan resources |
| `-cleanup-max-retries` | `10` | Maximum cleanup retries |
| `-cleanup-dry-run` | `false` | Only log orphan cleanup actions without actually deleting resources |

**Behavior control**

| Parameter | Default | Description |
|------|--------|------|
| `-hide-sandbox-label` | Empty | Hides direct E2B/Cube/AgentENV sandboxes carrying this label (`key=value`, for example `flux-sandbox.io/direct=true`) from `ListPodSandbox`/`ListContainers`, so kubelet does not reclaim them as orphans. When empty, all sandboxes are visible |
| `-unknown-handler-policy` | `passthrough` | Policy for unregistered runtime handlers: `passthrough` (fall back to the default backend) or `reject` (reject directly) |

**CNI network configuration (bridge, auto-generated)**

Running `k8s-deploy.sh cri-multiplex` alone enables `-cni-enabled=true` by default. `deploy-worker.sh` inherits the CNI settings from the master `.env` by default (the worker keeps CNI disabled if it is not set in `.env`), and enables CNI when CNI subnet parameters are specified explicitly or `--cni-enabled true` is passed (for nodes where CNI has already been configured manually). When enabled, sandbox Pod networking is configured by the CNI plugin chain and is independent of the cluster CNI (such as calico):

- At startup, the CNI configuration is loaded from `-cni-conf-dir`, taking the **first file in filename order** (`.conflist` preferred, falling back to `.conf`/`.json`). The configuration is loaded only once at startup. After modifying it, run `systemctl restart cri-multiplex` for the change to take effect.
- The configuration directory uses the e2b-dedicated path `/etc/cni/net-e2b.d` (built into the systemd unit), isolated from the cluster CNI's `/etc/cni/net.d` (calico, and so on). The deployment scripts create the directory and generate `e2b-bridge.conflist` only when the directory contains no `.conflist` / `.conf` / `.json` configuration. Files with custom names are also preserved.
- When a sandbox is created, the plugin chain in the configuration is executed. The verified combination is `bridge` + `host-local` (IPAM). Plugin binaries are installed to `/opt/cni/bin` by `./k8s-deploy.sh download-cni` (the version is controlled by `CNI_PLUGINS_VERSION`, default v1.9.1).

Run the following on each node as root. The default subnet is `10.240.0.0/22`, and the example below uses a subnet for another node:

```bash
./k8s-deploy.sh download-cni
E2B_CNI_SUBNET=10.240.4.0/22 ./k8s-deploy.sh cri-multiplex
```

The default generated configuration is as follows. Before generating it, the script validates the IPv4 CIDR and rejects subnets that overlap with E2B native networks. The native networks occupy `10.11.0.0/16` (Host) and `10.12.0.0/16` (VRT) by default. If orchestrator has been configured with different `SANDBOXES_HOST_NETWORK_CIDR` or `SANDBOXES_VRT_NETWORK_CIDR` values, pass the actual values when running the deployment scripts. Pod/Service CIDRs and host network segments must be planned according to your actual network to avoid conflicts, and multi-node subnets must not overlap (see below).

**Upgrading existing nodes**: The `10.12.0.0/22` configuration generated by older versions is preserved as is. Upgrading the scripts or setting `E2B_CNI_SUBNET` does not fix it automatically. Before migrating, stop and delete sandboxes that use the old CNI network, confirm that the corresponding netns/IPAM allocations have been released, then back up and edit the conflist subnet, adjust the old `e2b0` bridge address and cross-node routes as appropriate, and finally restart cri-multiplex and recreate the sandboxes. Do not replace the subnet directly while sandboxes are still using the bridge.

```json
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
        "ranges": [
          [ { "subnet": "10.240.0.0/22" } ]
        ],
        "routes": [
          { "dst": "0.0.0.0/0" }
        ],
        "dataDir": "/var/lib/e2b/cni/networks"
      }
    }
  ]
}
```

| Field | Description |
|------|------|
| `bridge` | Host bridge name (for example `e2b0`), created automatically on the first CNI ADD |
| `isGateway` | Assigns the subnet gateway IP to the bridge, used as the sandbox default gateway |
| `ipMasq` | SNATs sandbox egress traffic to the node IP (required for accessing networks outside the node) |
| `hairpinMode` | Allows a sandbox to reach ports/services mapped to itself through the bridge hairpin |
| `ipam.ranges` | Sandbox IP pool. **Must not overlap with E2B native networks (by default `10.11.0.0/16` and `10.12.0.0/16`), the Pod CIDR / Service CIDR actually used by the existing cluster, or host network segments**. host-local allocates locally on each node, so in multi-node deployments each node must be assigned a non-overlapping subrange (see the multi-node configuration below) |
| `ipam.routes` | Routes injected into the sandbox network namespace. The default route points to the bridge gateway |
| `ipam.dataDir` | host-local allocation record directory (one directory per network name). The example explicitly uses an e2b-dedicated path, isolated from the cluster CNI default `/var/lib/cni/networks` |

**Multi-node configuration**

`bridge + host-local` has no cross-node coordination mechanism: each node has its own conflist, **differing only in the `ipam.ranges` subnet**, and the subnets of different nodes must not overlap. When running on each node, specify the subnet with `E2B_CNI_SUBNET`. When batch-deploying with `deploy-worker.sh`, specify the per-node mapping with `--cni-subnets` (see 6.4). Take three nodes (host network segment 192.168.1.0/24) as an example:

| Node | Node IP | e2b subnet (ranges) | Bridge gateway IP |
|------|---------|--------------------|-------------|
| node1 | 192.168.1.11 | `10.240.0.0/22` | 10.240.0.1 |
| node2 | 192.168.1.12 | `10.240.4.0/22` | 10.240.4.1 |
| node3 | 192.168.1.13 | `10.240.8.0/22` | 10.240.8.1 |

Each node's conflist is the same as the single-node example above, with only the ranges replaced (using node2 as an example):

```json
        "ranges": [
          [ { "subnet": "10.240.4.0/22" } ]
        ],
```

Notes on cross-node access:

- **Egress only** (sandboxes accessing external networks): `ipMasq: true` on each node is sufficient (traffic is SNATed to the node IP when leaving the node), and no extra configuration is needed.
- **Accessing sandbox IPs across nodes** (for example, client-proxy on the master and sandboxes on a worker): the bridge network has no overlay, so you must add static routes to **the e2b subnets of other nodes** on each node and persist them (`/etc/sysconfig/network-scripts/route-*` or `nmcli`):

```bash
# On node1 (routes to the node2 / node3 subnets, with the peer node IP as the gateway).
ip route add 10.240.4.0/22 via 192.168.1.12
ip route add 10.240.8.0/22 via 192.168.1.13
# Do the same on node2 / node3, pointing to the subnets of the other two nodes.
```

- Each node must enable forwarding (usually already enabled after calico is deployed):

```bash
sysctl net.ipv4.ip_forward          # Should be 1; otherwise run the following:
sysctl -w net.ipv4.ip_forward=1
```

> **Tip**: Cross-node traffic is SNATed to the local node IP by `ipMasq` when leaving the node, so the peer sandbox sees the intermediate node's IP as the source address rather than the real sandbox IP. Keep this limitation in mind for scenarios that rely on source IP identification.

**Per-node sandbox capacity limit**

The number of sandboxes that can be allocated per node is the minimum of the following three values:

| Limiting layer | Value | Behavior when exceeded |
|--------|------|----------|
| orchestrator feature flag `max-sandboxes-per-node` | Default **10000** | Creation fails with `ResourceExhausted: max number of running sandboxes on node reached` |
| Available CNI subnet IPs | ≈ 2^(32-prefix) − 3 (minus network address, broadcast address, and bridge gateway). `/22` = 1021, `/20` = 4093, `/18` = 16381 | Creation fails with CNI ADD `no IP addresses available` |
| Node CPU / memory | Measured according to sandbox template specifications | Sandbox startup fails or node resource alarms occur |

With the `/22` plan in the example above, the IP capacity (1021) is reached first, meaning **at most about 1021 sandboxes per node**. Enlarge the subnet if you need more (`/20` = 4093, `/18` = 16381). Once the subnet capacity exceeds 10000, the software limit becomes the bottleneck again. Note that `max-sandboxes-per-node` comes from a LaunchDarkly feature flag and is fixed at its default value in offline deployments, with no environment variable to adjust it. To exceed 10000, modify the fallback in the source file `packages/shared/pkg/feature-flags/flags.go` and recompile. In addition, `MAX_STARTING_INSTANCES_PER_NODE` (default 30, adjustable via environment variable) limits only the number of sandboxes **starting at the same time**, not the total capacity.

To check the number of allocated IPs, inspect the host-local records: `ls /var/lib/e2b/cni/networks/e2b-bridge/ | wc -l`.

**CNI verification**:

```bash
ls /opt/cni/bin/{bridge,host-local}      # Plugins are installed.
ip -d link show e2b0                      # The bridge appears after the first sandbox is created.
ip netns list | grep ^e2b-                # One named netns per sandbox (prefix e2b-).
ls /var/lib/e2b/cni/networks/e2b-bridge/  # IP allocation records from host-local.
journalctl -u cri-multiplex | grep -i cni # Configuration loading and plugin execution logs.
```

> [!NOTE]Note 
>
> The service and socket being ready does not mean CNI is available. In the master, a failed E2B CNI initialization only logs a warning, and creating an E2B sandbox reports `cni manager is not initialized`. Android loads CNI at creation time, so missing or invalid configuration causes creation to fail. Custom configurations must be valid. Restart cri-multiplex after modifying them. Cube's TAP network is managed by Cubelet and does not depend on E2B CNI.

**Verification**:

```bash
systemctl status cri-multiplex
ls -l /run/cri-multiplex.sock
grep "cri-multiplex" /var/lib/kubelet/kubeadm-flags.env
kubectl get runtimeclass
```

**Failure recovery**:

```bash
# Emergency rollback to containerd.
sed -i 's#unix:///run/cri-multiplex.sock#unix:///run/containerd/containerd.sock#g' \
    /var/lib/kubelet/kubeadm-flags.env
systemctl restart kubelet
```

> [!NOTE]Note 
>
> Switching the kubelet endpoint briefly affects all Pods on the node, so perform it during a maintenance window. To roll back, simply change the endpoint back to `containerd.sock` and restart kubelet.

### 6.8 Optional Component: e2b-webhook

e2b-webhook is an optional admission controller in Kubernetes mode. It intercepts requests to create sandbox Pods (and BatchSandbox custom resources, or CRs) and automatically injects sandbox configuration annotations. It is disabled by default and controlled by `ENABLE_WEBHOOK`.

**Prerequisites**

- Deploy after e2b is deployed: [6.3 Master Node Deployment](#63-master-node-deployment) through [6.6 Verification](#66-verification) are complete, and the cluster and e2b components are running properly
- The E2B API Token has been obtained (`/root/.e2b/config.json`, used to create the `e2b-api-key` Secret)

Set the following in `.env`:

```bash
export ENABLE_WEBHOOK=true
# Multi-node deployment where the webhook should run only on the API pool: export WEBHOOK_REQUIRE_API_POOL=true
# Single node / no API pool label: keep false (default), otherwise the Pod stays Pending.
# For the Cube path, see cube_user_guide §8.4: CUBE_API_URL / CUBE_TEAM_ID
```

Once enabled, the deployment script automatically:

| Step | Operation |
|------|------|
| 1 | Push the image: push the local `e2b-webhook` image to Harbor |
| 2 | Automatically create the `e2b` namespace, generate a self-signed TLS certificate (valid for 10 years), and create/update the `e2b-webhook-tls` Secret |
| 3 | API Key: if `/root/.e2b/config.json` contains `teamApiKey`, create/update the `e2b-api-key` Secret. If it is missing, keep the existing Secret |
| 4 | Helm installation: Deployment (2 replicas), Service (443→8443), and MutatingWebhookConfiguration (pod + batchsandbox) with a non-empty caBundle |

The Pod webhook matches with `matchConditions`: the `pod-index` label of E2B spotboxes, or `runtimeClassName: cube` (and `agentenv` when AgentENV is configured). Regular Pods do not enter the webhook.

**Verification**:

```bash
kubectl get pods -n e2b -l app.kubernetes.io/name=e2b-webhook
kubectl get mutatingwebhookconfiguration e2b-webhook -o jsonpath='{.webhooks[0].clientConfig.caBundle}' | base64 -d | openssl x509 -text -noout
kubectl -n e2b get secret e2b-webhook-tls e2b-api-key
```

> [!NOTE]Note 
>
> When it is disabled (`ENABLE_WEBHOOK=false`), the deployment script automatically cleans up the Secret and the MutatingWebhookConfiguration. Helm resources are controlled in sync by `.Values.webhook.enabled`.

**What if I forgot to deploy it**: If e2b-webhook was not enabled or did not deploy successfully during the main deployment flow, you can deploy it separately later without affecting the other components:

```bash
# 1. Make sure ENABLE_WEBHOOK=true in .env.
# 2. Deploy e2b-webhook separately (build and push the image, render e2b-webhook.yaml, then kubectl apply;
#    helm install/upgrade is not used, to avoid affecting other Pods).
bash ./deploy.sh deploy-webhook
```

Internally, the command automatically builds and pushes the image, creates the `e2b` namespace, prepares the TLS/API Key Secrets, deploys and waits for the Deployment to become ready, and only then creates the admission configuration carrying the caBundle. The certificate digest is written into the Pod template, so rerunning rolls the Pods to make the new certificate and API Key take effect. Templates and values are rendered in a temporary directory and cleaned up on exit, without modifying the Helm files in the installation directory. Invoking through `bash` also works with older RPM installations whose files lack the executable bit.

During the update, the existing admission registration is temporarily removed. If deployment fails, the registration is cleaned up automatically, while the Deployment, Service, and Secrets are kept for troubleshooting and rerunning without deleting the namespace. If the cluster is unreachable and automatic cleanup fails, restore connectivity as prompted by the script and run:

```bash
kubectl delete mutatingwebhookconfiguration e2b-webhook --ignore-not-found=true
kubectl -n e2b get pods -l app.kubernetes.io/name=e2b-webhook
kubectl -n e2b describe deployment e2b-webhook
bash ./deploy.sh deploy-webhook
```

---

## 7. Template Management

A template is the image definition of a sandbox. You must build a template before creating sandboxes.

### 7.1 Creating a Sandbox Image

A sandbox image must be pushed to the Harbor registry before it can be used for template builds. The workflow consists of two parts: **optional image creation** and the **required Harbor upload**.

**Prerequisites**

- Harbor is running and reachable (port 2900/30443 in Nomad mode, port 30443 in Kubernetes mode)
- `docker login` has been executed, or containerd is configured with the Harbor certificates
- A base image (such as `ubuntu:22.04`) is available locally or in the registry

If you already have an image with the required components installed, go directly to [7.2 Uploading the Image to Harbor](#72-uploading-the-image-to-harbor). To customize an image, prepare it following the manual procedure below.

#### 7.1.1 Method 1: Create Manually

A sandbox image must include systemd, openssh-server, websocat, socat, curl, and other components. Prepare a websocat static executable (musl build) matching the image architecture yourself. Examples for Ubuntu and openEuler are given below.

**Ubuntu example**

```bash
# 1. Save the Entrypoint and Cmd of the original image (join outputs a space-separated argument string for docker import).
ORIG_ENTRY=$(docker inspect ubuntu:22.04 --format='{{join .Config.Entrypoint " "}}')
ORIG_CMD=$(docker inspect ubuntu:22.04 --format='{{join .Config.Cmd " "}}')
echo "Original ENTRYPOINT: $ORIG_ENTRY"
echo "Original CMD: $ORIG_CMD"
```

```bash
# 2. Start a temporary container.
docker rm -f temp-images 2>/dev/null
docker run -d --name temp-images --privileged --entrypoint tail \
    ubuntu:22.04 -f /dev/null
```

```bash
# 3. Install the required components.
docker exec temp-images bash -c " \
    apt-get update && \
    DEBIAN_FRONTEND=noninteractive apt-get install -y systemd systemd-sysv openssh-server sudo chrony \
    linuxptp socat curl wget iputils-ping bind9-utils iproute2 netcat-openbsd tcpdump passwd && \
    apt-get clean && rm -rf /var/lib/apt/lists/* /var/tmp/* /tmp/*"
```

```bash
# 4. Install websocat (used to connect to sandboxes over SSH).
# websocat must be a static executable (musl build) matching the image architecture; here it is assumed to be ./websocat in the current directory.
docker cp ./websocat temp-images:/usr/local/bin/websocat
docker exec temp-images bash -c 'chmod a+x /usr/local/bin/websocat && websocat --version'
```

```bash
# 5. Export the container and restore the original ENTRYPOINT/CMD (skip the corresponding --change if the original image has no such setting).
docker stop temp-images
CHANGE_ARGS=()
[ -n "$ORIG_ENTRY" ] && [ "$ORIG_ENTRY" != "<no value>" ] && CHANGE_ARGS+=(--change "ENTRYPOINT $ORIG_ENTRY")
[ -n "$ORIG_CMD" ] && [ "$ORIG_CMD" != "<no value>" ] && CHANGE_ARGS+=(--change "CMD $ORIG_CMD")
docker export temp-images | docker import "${CHANGE_ARGS[@]}" - ubuntu:22.04-custom
```

```bash
# 6. Clean up the temporary container.
docker rm -f temp-images
```

**openEuler example**

```bash
# 1. Save the Entrypoint and Cmd of the original image (join outputs a space-separated argument string for docker import).
ORIG_ENTRY=$(docker inspect openeuler/openeuler:24.03 --format='{{join .Config.Entrypoint " "}}')
ORIG_CMD=$(docker inspect openeuler/openeuler:24.03 --format='{{join .Config.Cmd " "}}')
echo "Original ENTRYPOINT: $ORIG_ENTRY"
echo "Original CMD: $ORIG_CMD"
```

```bash
# 2. Start a temporary container.
docker rm -f temp-images 2>/dev/null
docker run -d --name temp-images --privileged --entrypoint tail \
    openeuler/openeuler:24.03 -f /dev/null
```

```bash
# 3. Install the required components.
docker exec temp-images bash -c " \
    yum install -y systemd systemd-sysv openssh-server sudo chrony \
    linuxptp socat curl wget iputils bind-utils iproute nc tcpdump passwd && \
    yum clean all && rm -rf /var/cache/yum /var/tmp/* /tmp/*"
```

```bash
# 4. Install websocat (used to connect to sandboxes over SSH).
# websocat must be a static executable (musl build) matching the image architecture; here it is assumed to be ./websocat in the current directory.
docker cp ./websocat temp-images:/usr/local/bin/websocat
docker exec temp-images bash -c 'chmod a+x /usr/local/bin/websocat && websocat --version'
```

```bash
# 5. Export the container and restore the original ENTRYPOINT/CMD (skip the corresponding --change if the original image has no such setting).
docker stop temp-images
CHANGE_ARGS=()
[ -n "$ORIG_ENTRY" ] && [ "$ORIG_ENTRY" != "<no value>" ] && CHANGE_ARGS+=(--change "ENTRYPOINT $ORIG_ENTRY")
[ -n "$ORIG_CMD" ] && [ "$ORIG_CMD" != "<no value>" ] && CHANGE_ARGS+=(--change "CMD $ORIG_CMD")
docker export temp-images | docker import "${CHANGE_ARGS[@]}" - openeuler:24.03-custom
```

```bash
# 6. Clean up the temporary container.
docker rm -f temp-images
```

> **Tip**: Except for the installation commands, the two examples use identical steps. Only the base image name and the final image tag need to be replaced.

#### 7.1.2 Method 2: Use a Test Image Directly

If the image is only for testing, you can use a base image directly and skip the creation step. `ubuntu:22.04` has already been pulled during `--download`, so you can upload it to Harbor directly:

```bash
# Use the existing base image as the sandbox image.
docker tag ubuntu:22.04 <SERVER_IP>:30443/e2b-orchestration/ubuntu:22.04
docker push <SERVER_IP>:30443/e2b-orchestration/ubuntu:22.04
```

> [!NOTE]Note
>
> - A base image lacks components such as systemd, sshd, and websocat, so sandbox functionality is limited (SSH connections and the websocat proxy are unavailable). Use this method for testing only.
> - The resulting image is named `ubuntu:22.04` (without the `-custom` suffix). For it, pass `--image ubuntu:22.04` to `create_template.py`, and the template alias is `ubuntu-22-04-1` see [7.3.1 Quick Build](#731-quick-build-create_templatepy) for the alias derivation rule.

### 7.2 Uploading the Image to Harbor

Whether the image was created by yourself or is a test image used directly, it must be uploaded to the `e2b-orchestration` project in Harbor.

**Log in to Harbor**

```bash
# Nomad mode (HTTP port 2900).
docker login <SERVER_IP>:2900 -u admin -p "${HARBOR_PASSWORD}"

# Kubernetes mode (HTTPS port 30443).
docker login <SERVER_IP>:30443 -u admin -p "${HARBOR_PASSWORD}"
```

**Tag and push**

```bash
# Using the created ubuntu:22.04-custom as an example.
docker tag ubuntu:22.04-custom <SERVER_IP>:30443/e2b-orchestration/ubuntu:22.04-custom
docker push <SERVER_IP>:30443/e2b-orchestration/ubuntu:22.04-custom
```

> Nomad mode uses HTTP port 2900:

```bash
docker tag ubuntu:22.04-custom <SERVER_IP>:2900/e2b-orchestration/ubuntu:22.04-custom
docker push <SERVER_IP>:2900/e2b-orchestration/ubuntu:22.04-custom
```

**Verify that the image was uploaded**

```bash
# List the repositories in Harbor.
curl -sk https://<SERVER_IP>:30443/api/v2.0/projects/e2b-orchestration/repositories \
    -u admin:"${HARBOR_PASSWORD}" -H "accept: application/json" | jq '.[].name'
```

Example output:

```txt
e2b-orchestration/ubuntu:22.04-custom
e2b-orchestration/ubuntu:22.04
```

```bash
# Or verify with docker pull.
docker pull <SERVER_IP>:30443/e2b-orchestration/ubuntu:22.04-custom
```

### 7.3 Building a Template

#### 7.3.1 Quick Build (create_template.py)

`create_template.py` supports building templates in batches. By default it builds one template from the `<HARBOR_IP>:30443/e2b-orchestration/ubuntu:22.04-custom` image (prepare that image as described in [7.1 Creating a Sandbox Image](#71-creating-a-sandbox-image) / [7.2 Uploading the Image to Harbor](#72-uploading-the-image-to-harbor) first).

**Template alias derivation rule**: Alias = The last segment of the image name (characters other than lowercase letters and digits are replaced with `-`, truncated to 30 characters) + A sequence number. The default image `ubuntu:22.04-custom` yields the template alias **`ubuntu-22-04-custom-1`**. For batch builds, the sequence number increases (`-1`, `-2`, ...).

```bash
# Use the default image ubuntu:22.04-custom (yields the alias ubuntu-22-04-custom-1).
python3 create_template.py --server-ip <SERVER_IP> --harbor-ip <SERVER_IP>

# Specify another image (for example, the test image ubuntu:22.04 from 6.1.3, which yields the alias ubuntu-22-04-1).
python3 create_template.py --image ubuntu:22.04 --server-ip <SERVER_IP> --harbor-ip <SERVER_IP>
```

**Common parameters**:

| Parameter | Default | Description |
|------|--------|------|
| `--image` | `ubuntu:22.04-custom` | Base image (when the registry address is omitted, the `<HARBOR_IP>:30443/e2b-orchestration/` prefix is added automatically) |
| `--template-count` | `1` | Number of templates to create |
| `--concurrency` | `1` | Number of concurrent creations |
| `--image-count` | `1` | Number of image variants derived from the base image |
| `--server-ip` | `10.10.10.10` | E2B API address (must match `SERVER_IP` in `.env`) |
| `--harbor-ip` | `10.10.10.10` | Harbor address |

The script works as follows:

1. Read the API token from `/root/.e2b/config.json`.
2. Set environment variables such as `E2B_API_URL` and `E2B_API_KEY`.
3. Call `Template.build()` to build templates from the Harbor images (default 2 vCPUs / 2,048 MB memory).
4. Print the list of all successfully created template aliases.

To change the resource settings, edit `CPU_COUNT` / `MEMORY_MB` in [create_template.py](../../deploy/create_template.py).

#### 7.3.2 Custom Template Builds

**Basic example**:

```python
from e2b import Template, default_build_logger, wait_for_port

Template.build(
    Template().from_dockerfile(
        'FROM <SERVER_IP>:2900/e2b-orchestration/ubuntu:22.04-custom'
    ),
    alias="my-template",
    cpu_count=2,
    memory_mb=2048,
    on_build_logs=default_build_logger(),
    skip_cache=True
)
```

**Template with a startup command**:

```python
Template.build(
    Template().from_dockerfile(
        'FROM harbor:443/e2b-orchestration/openclaw-openviking:custom'
    ).set_start_cmd(
        'sudo websocat -b --exit-on-eof ws-l:0.0.0.0:8081 tcp:127.0.0.1:22',
        wait_for_port(8081)
    ),
    alias="openclaw",
    cpu_count=2,
    memory_mb=2048,
    on_build_logs=default_build_logger(),
    skip_cache=True
)
```

---

## 8. Creating Sandboxes

Sandboxes can be created in two ways:

| Method | Entry point | Applicable mode | Description |
|------|------|----------|------|
| **SDK creation** | E2B Python SDK / `create_sandbox.py` | Nomad / Kubernetes | Creates sandboxes through the API service and returns a sandbox ID, and can be called from scripts or programs |
| **Kubernetes sandbox Pod** | `kubectl apply` of a sandbox Pod | Kubernetes only | Scheduled natively by Kubernetes as a Pod, with webhook automatically injecting the sandbox configuration |

### 8.1 Method 1: Creating a Sandbox with the SDK

#### 8.1.1 Prerequisites

- The API service is running (see [5. Deployment: Nomad Mode (Single-Node)](#5-deployment-nomad-mode-single-node) / [6. Deployment: Kubernetes Mode (Production)](#6-deployment-kubernetes-mode-production))
- The Python SDK is installed: install this repository's SDK from source as described in [4.4.5 Install from Source](#445-installing-the-python-sdk-from-source)
- The authentication information has been written to `/root/.e2b/config.json` (generated automatically during deployment, see [8.4 Authentication Information](#84-authentication-information))

#### 8.1.2 One-Click Script

`create_sandbox.py` specifies the template alias with `--template`. The default is `ubuntu-22-04-custom-1` (the output of `create_template.py` with the default image, see [7.3.1 Quick Build](#731-quick-build-create_templatepy)):

```bash
# Create a sandbox (--server-ip must match SERVER_IP in .env).
python3 create_sandbox.py --server-ip <SERVER_IP>

# Specify another template alias.
python3 create_sandbox.py --server-ip <SERVER_IP> --template <template_alias>
```

**Common parameters**:

| Parameter | Default | Description |
|------|--------|------|
| `--server-ip` | `10.10.10.10` | E2B API address (must match `SERVER_IP` in `.env`) |
| `--template` | `ubuntu-22-04-custom-1` | Template alias. It must be a template that has been built |

The script works as follows:

1. Read the authentication information from `/root/.e2b/config.json`.
2. Set environment variables (`E2B_API_URL`, `E2B_HTTP_SSL`, `E2B_DOMAIN`, `E2B_ACCESS_TOKEN`, `E2B_API_KEY`).
3. Call `Sandbox.create(<template_alias>)` to create a sandbox.
4. Print the sandbox ID and run `whoami` for verification.

#### 8.1.3 Complete Python SDK Example

```python
import os
import json
from e2b import Sandbox

# 1. Set environment variables.
os.environ["E2B_API_URL"] = "http://<SERVER_IP>:3000"
os.environ["E2B_HTTP_SSL"] = "false"
os.environ["E2B_DOMAIN"] = "e2b.app"

# 2. Read the authentication information.
with open("/root/.e2b/config.json") as f:
    data = json.load(f)
if data.get("accessToken"):
    os.environ["E2B_ACCESS_TOKEN"] = data["accessToken"]
os.environ["E2B_API_KEY"] = data["teamApiKey"]

# 3. Create a sandbox (replace the template name with an alias that has actually been built; the default image build yields ubuntu-22-04-custom-1).
sbx = Sandbox.create("ubuntu-22-04-custom-1")
print(f"Sandbox ID: {sbx.sandbox_id}")

# 4. Kill the sandbox.
sbx.kill()
```

#### 8.1.4 Connecting to a Sandbox over SSH

Connect to the SSH service of a sandbox through a websocat proxy.

**Prerequisites**: The sandbox image contains openssh-server, and a user password has been set in the image (the example in [7.1.1 Creating Manually](#711-method-1-create-manually) installs openssh-server and passwd. Set the password with `passwd <user>` when building the image). Sandboxes created from the [7.1.2 test image](#712-method-2-use-a-test-image-directly) cannot be accessed over SSH.

```bash
# Set the sandbox ID.
export SANDBOX_ID=<sandbox_id>

# Add a domain resolution entry (if dnsmasq is not configured).
echo "127.0.0.1 8081-${SANDBOX_ID}.e2b.app" | sudo tee -a /etc/hosts

# Connect over SSH.
ssh -o "ProxyCommand=websocat --binary -B 65536 ws://8081-${SANDBOX_ID}.e2b.app" \
    -o "StrictHostKeyChecking=no" \
    -o "UserKnownHostsFile=/dev/null" \
    user@8081-${SANDBOX_ID}.e2b.app
```

#### 8.1.5 Common SDK Interfaces

The following are common forms of the synchronous interfaces, with optional parameters omitted. `sbx` is the object returned by `Sandbox.create()` or `Sandbox.connect()`.

| Interface | Return value | Description |
|------|--------|------|
| `Sandbox.create(template, timeout=..., request_timeout=...)` | `Sandbox` | Create a sandbox from a built template. `timeout` is the lifetime and `request_timeout` is the client request timeout, both in seconds |
| `Sandbox.connect(sandbox_id)` | `Sandbox` | Connect to an existing sandbox. It takes a sandbox ID. |
| `sbx.get_info()` | `SandboxInfo` | Query information such as the sandbox template and lifetime |
| `sbx.set_timeout(timeout)` | `None` | Reset the remaining lifetime of the sandbox in seconds, starting from now |
| `sbx.commands.run(cmd)` | `CommandResult` | Run a command in the foreground. The result contains `stdout`, `stderr`, and `exit_code` |
| `sbx.files.write(path, data)` | `WriteInfo` | Write a single file. `data` can be text or bytes |
| `sbx.files.read(path)` | `str` | Read text. For binary data use `format="bytes"`, which returns `bytearray` |
| `sbx.files.list(path)` | `List[EntryInfo]` | List directory contents |
| `sbx.kill()` | `bool` | Destroy the sandbox and release its resources |

Asynchronous calls use `AsyncSandbox`, and the corresponding network operations need `await`, for example
`sbx = await AsyncSandbox.create(template)`, `await sbx.commands.run("whoami")`, and `await sbx.kill()`.
For authentication configuration, see [8.3](#83-environment-variables) and [8.4](#84-authentication-information). For template building, see [7.3](#73-building-a-template).
For state save and rollback interfaces, see [8.5](#85-checkpoint-creation-and-restoration). Interface errors raise exceptions. Example programs should use `try/finally` to release the sandbox.

### 8.2 Method 2: Creating a Kubernetes Sandbox Pod

Create a sandbox through a Kubernetes custom resource or directly as a sandbox Pod. The sandbox runs as a Pod scheduled natively by Kubernetes.

#### 8.2.1 Prerequisites

- Kubernetes mode is deployed, and `cri-multiplex` is deployed with the RuntimeClass `e2b` created (see [6.7 Optional Component: cri-multiplex](#67-optional-component-cri-multiplex))
- `ENABLE_WEBHOOK=true` and e2b-webhook is deployed (see [6.8 Optional Component: e2b-webhook](#68-optional-component-e2b-webhook))
- The target template exists (for example, `ubuntu-22-04-custom-1`, the default output of [7.3.1 Quick Build](#731-quick-build-create_templatepy))

#### 8.2.2 Creating a Sandbox Pod

The webhook identifies sandbox Pods by `generateName: spotbox-*` and the `batch-sandbox.sandbox.opensandbox.io/pod-index` label (the BatchSandbox CR is an optional higher-level wrapper that also ends up as Pods with the same markers). The following is an example sandbox Pod:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: spotbox-example-0
  namespace: test
  generateName: spotbox-abc123-          # spotbox Pod identifier.
  labels:
    batch-sandbox.sandbox.opensandbox.io/pod-index: "0"   # Required: the webhook objectSelector depends on this label.
spec:
  restartPolicy: Never
  containers:
    - name: sandbox
      image: e2b.dev/k9tscfp28i8tjmm97c9b:6858033e-db33-40df-87ca-7734c94031d9
      env:
        - name: TEMPLATE_NAME            # Required: the webhook calls the transform API based on this value.
          value: "ubuntu-22-04-custom-1"  # Replace with an alias that has actually been built.
```

```bash
kubectl apply -f sandbox-demo.yaml
```

Creation workflow:

1. `kubectl` submits the sandbox Pod, and e2b-webhook intercepts the CREATE request.
2. The webhook reads `TEMPLATE_NAME` from `containers[0].env` and calls the `POST /sandboxes/transform` API to obtain the sandbox configuration.
3. The webhook injects the configuration as `e2b.dev/*` annotations and sets `runtimeClassName: e2b`.
4. cri-multiplex schedules the Pod with `runtimeClassName: e2b` to the E2B orchestrator, which starts the sandbox as a Firecracker microVM.

#### 8.2.3 Verification

```bash
# View the sandbox Pods.
kubectl get pods -l batch-sandbox.sandbox.opensandbox.io/pod-index

# View the injected sandbox configuration annotations.
kubectl get pod -l batch-sandbox.sandbox.opensandbox.io/pod-index \
    -o jsonpath='{.items[0].metadata.annotations}'
```

> Note: When you create sandboxes through the BatchSandbox CR, use `kubectl get batchsandbox` to view the CR status.

### 8.3 Environment Variables

| Variable | Description | Example |
|------|------|------|
| `E2B_API_URL` | E2B API address | `http://<IP>:3000` |
| `E2B_HTTP_SSL` | Whether to enable SSL | `false` (local deployment) |
| `E2B_DOMAIN` | E2B domain | `e2b.app` |
| `E2B_ACCESS_TOKEN` | Optional access token. Do not set when the deployment provides only an API Key | Obtained from a non-empty `accessToken` in `/root/.e2b/config.json` |
| `E2B_API_KEY` | Team API key | Obtained from `/root/.e2b/config.json` |

### 8.4 Authentication Information

The authentication information is stored in `/root/.e2b/config.json`:

```json
{
    "accessToken": "<E2B_ACCESS_TOKEN>",
    "teamApiKey": "e2b_xxxxx"
}
```

Some e2b-infra versions provide only `teamApiKey`, with an empty or absent `accessToken`. In that case, set `E2B_API_KEY` only, and do not write empty values or `None` into `os.environ`.

### 8.5 Checkpoint Creation and Restoration

`sandbox.checkpoint` saves the memory, vCPU, devices, and sandbox disk state of a running sandbox, and rolls back **within the same sandbox**. The VM is briefly paused during creation and continues running afterwards. Restoration discards in-sandbox changes made after the target checkpoint.

#### 8.5.1 Prerequisites and Request Path

- Install this repository's SDK as described in [4.4.5](#445-installing-the-python-sdk-from-source), and prepare a built template, the API address, and a team API key.
  you can first check whether the current SDK provides the interface with `hasattr(Sandbox, "checkpoint")` and `hasattr(AsyncSandbox, "checkpoint")`.
- The e2b-infra orchestrator and Firecracker on the host must support checkpoint / in-place restore. Installing only the SDK does not add this capability to an older server.
- The machine running the SDK must be able to reach the API service and the sandbox proxy entry corresponding to `*.e2b.app`. For Kubernetes mode, see [6.5 Configuring Domain Access](#65-configuring-domain-access). When running the SDK on a remote machine, configure resolution and access routes on that machine as well.

The SDK uses an address of the form `http://49984-<sandbox_id>.e2b.app` by default. The actual domain is whichever the deployment returns. The request reaches the host orchestrator through the proxy, which performs the checkpoint. **No checkpointd process needs to be started inside the sandbox**. The envd inside the sandbox is still used for command execution and file operations, with a default port of 49983.

The 49984 here is a logical routing port in the sandbox address and does not mean that the server listens on `SERVER_IP:49984` externally. The SDK automatically carries the routing header and sandbox traffic token. `is_available()` returning `True` only means that the host checkpoint interface responds. Full functionality still needs to be confirmed by creation, restoration, and state verification.

#### 8.5.2 Creation, Restoration, and Cleanup Example

Activate the source SDK virtual environment, save the following code as `checkpoint_example.py`, replace `SERVER_IP` and `TEMPLATE`, and run `python checkpoint_example.py`. The authentication file path can also be changed to match your actual deployment. The example creates a sandbox and destroys it at the end or on error.

```python
import json
import os
from time import perf_counter

from e2b import Sandbox

SERVER_IP = "<SERVER_IP>"
TEMPLATE = "ubuntu-22-04-custom-1"
CONFIG_PATH = "/root/.e2b/config.json"

os.environ["E2B_API_URL"] = f"http://{SERVER_IP}:3000"
os.environ["E2B_HTTP_SSL"] = "false"
os.environ["E2B_DOMAIN"] = "e2b.app"
with open(CONFIG_PATH, encoding="utf-8") as f:
    config = json.load(f)
os.environ["E2B_API_KEY"] = config["teamApiKey"]
if config.get("accessToken"):
    os.environ["E2B_ACCESS_TOKEN"] = config["accessToken"]

# timeout is the sandbox lifetime; request_timeout is the client request timeout, both in seconds.
sbx = Sandbox.create(TEMPLATE, timeout=3600, request_timeout=120)
try:
    sandbox_id = sbx.sandbox_id
    print("sandbox_id:", sandbox_id)
    if not sbx.checkpoint.is_available(request_timeout=10):
        raise RuntimeError("checkpoint interface is not ready; check the server and proxy")

    # 1. Create a baseline so that later checkpoints can build an incremental chain.
    root = sbx.checkpoint.create(name="root", request_timeout=120)
    print("root:", root.checkpoint_id, "mem_mode:", root.mem_mode)

    # 2. Write and retain 8 MiB of data in tmpfs, and prepare a file marker.
    # /dev/shm must have enough space; this example is for functional verification, not for precisely measuring dirty pages.
    payload = b"A" * (8 * 1024 * 1024)
    sbx.files.write("/dev/shm/checkpoint-payload.bin", payload)
    sbx.files.write("/tmp/checkpoint-state.txt", "snapshot-1")
    sbx.commands.run("sync")

    start = perf_counter()
    target = sbx.checkpoint.create(name="snapshot-1", request_timeout=120)
    print("create wall ms:", (perf_counter() - start) * 1000)
    print("target:", target.checkpoint_id, "mem_mode:", target.mem_mode)

    # 3. Modify the state, then roll back to snapshot-1. restore takes an ID, not a name.
    sbx.files.write("/dev/shm/checkpoint-payload.bin", b"B" * len(payload))
    sbx.files.write("/tmp/checkpoint-state.txt", "after-snapshot")
    sbx.commands.run("sync")

    start = perf_counter()
    restored = sbx.checkpoint.restore(target.checkpoint_id, request_timeout=120)
    print("restore wall ms:", (perf_counter() - start) * 1000)
    if not restored:
        raise RuntimeError("the server did not confirm a successful restore")

    # 4. Verify that it is still the original sandbox and that both the memory file and the file marker are back to the target state.
    assert sbx.sandbox_id == sandbox_id
    assert sbx.files.read("/tmp/checkpoint-state.txt") == "snapshot-1"
    assert bytes(sbx.files.read("/dev/shm/checkpoint-payload.bin", format="bytes")) == payload
    print("restore verified")

    for item in sbx.checkpoint.list(request_timeout=30):
        print(item.checkpoint_id, item.name, item.created_at, item.mem_mode)

    # 5. Delete checkpoints by ID: delete the target first, then the baseline.
    if not sbx.checkpoint.delete(target.checkpoint_id, request_timeout=30):
        raise RuntimeError("failed to delete the target checkpoint")
    if not sbx.checkpoint.delete(root.checkpoint_id, request_timeout=30):
        raise RuntimeError("failed to delete the baseline checkpoint")
finally:
    sbx.kill()
```

The flow is: create a sandbox → create root → write 8 MiB and the file marker → create snapshot-1 → modify the state → restore snapshot-1 → verify → delete the checkpoints → destroy the sandbox.

`create wall ms` and `restore wall ms` wrap only their respective SDK calls and do not include the preceding writes, `sync`, sandbox creation, or the following verification and deletion. They include network round trips, the proxy, server-side processing, and readiness waits of the restore interface, and cannot be equated directly with Firecracker's underlying snapshot or rollback time. Writing 8 MiB also does not mean that the actual dirty pages are exactly 8 MiB. The guest's file services and background processes also modify memory.

#### 8.5.3 API and Return Information

The synchronous interfaces are called through `sbx.checkpoint`:

| Method | Return value | Description |
|------|--------|------|
| `create(name=None, request_timeout=None)` | `CheckpointInfo` | Save the current state. `name` is an optional label |
| `restore(checkpoint_id, request_timeout=None)` | `bool` | Roll the current sandbox back to the specified ID. May also raise an exception on failure |
| `list(request_timeout=None)` | `List[CheckpointInfo]` | List the checkpoints visible to the current sandbox |
| `delete(checkpoint_id, request_timeout=None)` | `bool` | Delete the specified ID. May also raise an exception on failure |
| `is_available(request_timeout=None)` | `bool` | Check whether the host checkpoint interface responds |
| `is_running(request_timeout=None)` | `bool` | Compatibility alias of `is_available()` |

`CheckpointInfo` contains `checkpoint_id`, an optional `name`, `created_at`, and `mem_mode`. The current SDK's `create()` does not populate `created_at`. You can obtain the server-side creation timestamp (in seconds) through `list()`. For the meaning of `mem_mode`, see [8.5.5](#855-incrementality-and-lifecycle).

The health check returns `False` on HTTP 502. A request timeout raises `httpx.TimeoutException`, and authentication errors or other server errors also raise exceptions rather than being uniformly converted to `False`.

#### 8.5.4 Asynchronous Calls

Reuse the environment variables and authentication configuration from the example above, and replace the sandbox operations with `AsyncSandbox`. The checkpoint methods need `await`:

```python
import asyncio
from e2b import AsyncSandbox


async def main():
    sbx = await AsyncSandbox.create(
        "ubuntu-22-04-custom-1", timeout=3600, request_timeout=120
    )
    try:
        if not await sbx.checkpoint.is_available(request_timeout=10):
            raise RuntimeError("checkpoint interface is not ready")
        await sbx.files.write("/tmp/checkpoint-async.txt", "before")
        await sbx.commands.run("sync")
        target = await sbx.checkpoint.create(name="async-demo", request_timeout=120)
        await sbx.files.write("/tmp/checkpoint-async.txt", "after")
        if not await sbx.checkpoint.restore(target.checkpoint_id, request_timeout=120):
            raise RuntimeError("the server did not confirm a successful restore")
        assert await sbx.files.read("/tmp/checkpoint-async.txt") == "before"
        for item in await sbx.checkpoint.list(request_timeout=30):
            print(item.checkpoint_id, item.mem_mode)
        if not await sbx.checkpoint.delete(target.checkpoint_id, request_timeout=30):
            raise RuntimeError("failed to delete the checkpoint")
    finally:
        await sbx.kill()


asyncio.run(main())
```

#### 8.5.5 Incrementality and Lifecycle

- `mem_mode="incremental"` means the memory image is saved by dirty pages. `"full"` means the complete guest memory is saved. `None` means the server did not report the field. It describes the memory saving method only and cannot be used to infer the disk saving method.
- The first checkpoint usually requires a full baseline, depending on the server's root snapshot policy. If subsequent checkpoints remain `full`, check the Firecracker dirty page tracking configuration and the server logs. A baseline or incremental chain rebuild may also be involved. A single field cannot determine the sole cause.
- A checkpoint belongs to the current sandbox and is stored locally on the host. Destroying the sandbox cleans up its checkpoints. Do not use it as a persistent backup for cross-node migration or after a host reboot, and do not pass `checkpoint_id` to `Sandbox.create()`.
- Deletion may involve handling incremental chain dependencies. Rely on the visible results of `list()` rather than assuming that a success return immediately releases all associated disk space.
- Before rolling back, stop concurrent writes and parallel checkpoint / restore operations, and flush buffers as required by the application. External databases, object storage, mounted external volumes, and remote services do not roll back with the sandbox. Network connections and client streams may need to be re-established.

This repository also provides another persistent snapshot API, whose IDs and restoration method differ:

| Scenario | Save interface | Restoration method | Lifecycle |
|------|----------|----------|----------|
| Roll back within the current sandbox | `sbx.checkpoint.create()` | `sbx.checkpoint.restore(checkpoint_id)`. The sandbox ID remains unchanged | Cleaned up with the current sandbox |
| Save as a persistent snapshot and create a new sandbox | `sbx.create_snapshot()` | `Sandbox.create(snapshot.snapshot_id)` | Retained independently of the source sandbox after successful persistence. The snapshot must be deleted separately |

#### 8.5.6 Timeouts and Troubleshooting

The SDK default request timeout is 60 seconds. Override it for a single request with `request_timeout=120`, or set the default for the returned object in `Sandbox.create(..., request_timeout=120)`. `request_timeout=0` means the client sets no timeout, but the proxy and server may still have their own timeouts. `Sandbox.create(timeout=3600)` sets the sandbox lifetime and does not change the checkpoint request timeout to one hour.

| Symptom | Checks and handling |
|------|------------|
| `Sandbox` has no `checkpoint` attribute | Check the current interpreter and `e2b.__file__`, reinstall the source in the same environment as described in 4.4.5, and make sure later package installations did not replace it |
| Health check times out, returns 502, or the domain cannot be resolved | Check that the sandbox is still alive, the domain resolution on the SDK machine, the proxy entry, and the orchestrator. Reachability of API port 3000 alone is not enough for checkpoint calls |
| Health check succeeds, but create / restore fails | Check the host orchestrator and Firecracker logs for the same sandbox ID to confirm server capabilities, storage space, and the snapshot chain. The health check does not verify these conditions |
| restore does not return for a long time and the log shows `rollback succeeded but the guest's envd never answered` | The underlying rollback has succeeded, but the subsequent envd readiness check failed. Check whether the guest is running, the envd status, and network and proxy reachability separately |
| The log shows `syncing took too long` | Judge together with the surrounding envd retry and timeout logs. This message may come from waiting for envd to time out and does not mean the shell `sync` command in the example took too long |
| A long `request_timeout` is set, but the call still fails early | Check the server readiness wait and proxy timeout. Client parameters cannot extend the server's internal deadline |

After a restore error or client timeout, the sandbox may have completed the rollback already. Do not conclude from the error that it is still in the state before the call. Save the logs and check the sandbox status first, and avoid automatically retrying restore repeatedly. Distinguishing underlying rollback time from the envd readiness wait is necessary to identify the performance bottleneck.

---

## 9. Deploying the E2B Plugin

Integrate E2B sandbox capabilities into an OpenClaw container.

### 9.1 Deploying the Plugin

```bash
# Nomad mode (Docker container).
./build.sh --deploy-plugin

# Kubernetes mode.
./build.sh --deploy-plugin <pod_name> <template_name> <selector> <namespace>
```

### 9.2 Plugin Deployment Workflow

```txt
[1/7] Clone the plugin source (openclaw-sandbox-exec)
    │
    ▼
[2/7] Build the plugin (npm install && npm run build)
    │
    ▼
[3/7] Install the plugin into OpenClaw (openclaw plugins install)
    │
    ▼
[4/7] Change the E2B SDK API address (point it to the local E2B service)
    │
    ▼
[5/7] Inject the local-exec configuration into openclaw.json
    │
    ▼
[6/7] Install network tools (dnsmasq + socat)
    │
    ▼
[7/7] Configure DNS hijacking and port forwarding
```

### 9.3 Plugin Configuration Parameters

| Parameter | Description | Default |
|------|------|--------|
| `target` | Container/Pod name | Detected automatically |
| `template` | E2B template name | `base` (Nomad) / `openclaw` (Kubernetes) |
| `selector` | Kubernetes label selector | `app=openclaw-deploy-for-local-exec` |
| `namespace` | Kubernetes namespace | `default` |

> [!NOTE]Note 
>
> The `template` parameter must match an alias that has actually been built (the default image build yields `ubuntu-22-04-custom-1`, see [7.3.1 Quick Build](#731-quick-build-create_templatepy)). Otherwise, the plugin reports `Sandbox not found` when creating sandboxes.

---

## 10. Operations

### 10.1 Service Management

```bash
# Start the services.
./build.sh --start

# Stop the services.
./build.sh --stop

# Restart the services.
./build.sh --stop && ./build.sh --start

# Redeploy (without restarting the infrastructure).
./build.sh --deploy
```

### 10.2 Deploying Individual Components

```bash
./build.sh --deploy docker      # Install Docker & Docker Compose (run --download first; the version comes from the downloaded component package).
./build.sh --deploy nomad       # Redeploy Nomad.
./build.sh --deploy consul      # Redeploy Consul.
./build.sh --deploy postgres    # Redeploy PostgreSQL.
./build.sh --deploy harbor      # Redeploy Harbor.
./build.sh --deploy services    # Build the images and deploy the E2B services (Nomad/Kubernetes jobs + token generation).
```

### 10.3 Uninstalling Individual Components

```bash
./build.sh --remove nomad       # Uninstall Nomad.
./build.sh --remove consul      # Uninstall Consul.
./build.sh --remove harbor      # Uninstall Harbor.
./build.sh --remove postgres    # Uninstall PostgreSQL.
```

### 10.4 Harbor Project Management

Create a Harbor project separately without redeploying Harbor:

```bash
# Create the default project e2b-orchestration.
./build.sh --create-harbor-project ''

# Create a specified project.
./build.sh --create-harbor-project my-project
```

The script waits for Harbor to become ready, logs in, and then creates the project.

### 10.5 Nomad Job Management

Operate on Nomad jobs independently without affecting the infrastructure:

```bash
# List all jobs.
./build.sh --nomad-job list

# Deploy a specified job.
./build.sh --nomad-job deploy redis
./build.sh --nomad-job deploy api
./build.sh --nomad-job deploy all      # Deploy all jobs (build images + deploy + generate tokens).

# Stop a job (keep the job record).
./build.sh --nomad-job stop api

# Start a stopped job.
./build.sh --nomad-job start api

# Delete a job (remove it completely).
./build.sh --nomad-job delete api
```

| Operation | Description | Underlying command |
|------|------|----------|
| `deploy` | Deploy a job | `nomad job run` |
| `stop` | Stop a job (keep the record) | `nomad job stop` |
| `start` | Start a stopped job | `nomad job run` |
| `delete` | Delete a job (remove it completely) | `nomad job stop -purge` |
| `list` | List all jobs | `nomad job status` |

Supported job names: `redis`, `template-manager`, `edge`, `api`, `all` (default)

> [!NOTE]Note 
>
> `all` is trimmed dynamically according to the component switches. It excludes redis when `ENABLE_REDIS=false`, edge when `ENABLE_EDGE=false`, and template-manager when `ORCHESTRATOR_TYPE=systemd` (hosted by `e2b-orchestrator.service`, see [4.6](#46-component-switches-optional) / [4.7](#47-orchestrator-hosting-modes-optional)).

### 10.6 Modifying Sandbox Configuration

The following example modifies the `tiers` table. Choose the command for your deployment mode.

**Modifying the default timeout**:

```bash
# Nomad mode (default 24 hours).
docker exec postgres psql -U postgres -d mydatabase \
    -c "UPDATE tiers SET max_length_hours = 24 WHERE id = 'base_v1';"

# Kubernetes mode.
kubectl exec -n e2b deploy/postgres -- psql -U postgres -d mydatabase \
    -c "UPDATE tiers SET max_length_hours = 24 WHERE id = 'base_v1';"
```

**Modifying the maximum concurrency**:

```bash
# Nomad mode (default 50).
docker exec postgres psql -U postgres -d mydatabase \
    -c "UPDATE tiers SET concurrent_instances = 50 WHERE id = 'base_v1';"

# Kubernetes mode.
kubectl exec -n e2b deploy/postgres -- psql -U postgres -d mydatabase \
    -c "UPDATE tiers SET concurrent_instances = 50 WHERE id = 'base_v1';"
```

### 10.7 Downloading Offline Packages

```bash
# x86_64.
ARCH=x86 ./build.sh --download

# arm64.
ARCH=arm64 ./build.sh --download
```

### 10.8 Full Uninstall

```bash
./build.sh --uninstall
```

### 10.9 Component Updates

This section lists the steps for upgrading components from source or from new RPMs. General prerequisites:

```bash
# 1. Source upgrade: pull the latest code and build (for an RPM upgrade, skip to step 2 and install the package directly).
cd /path/to/KASandbox
git pull
./build.sh            # Or run ./build.sh -i to build only the e2b-webhook image.
# To build an RPM, run rpmbuild -ba KASandbox.spec in the packaging repository as described in 1.5.

# 2. After installing the RPM, run all commands in /opt/e2b-infra/.
cd /opt/e2b-infra
```

#### 10.9.1 Nomad Mode

**Updating api / edge / template-manager / redis**

```bash
# Hot-update a single job (no downtime, rolling replacement).
./build.sh --nomad-job deploy api
./build.sh --nomad-job deploy edge
./build.sh --nomad-job deploy template-manager
./build.sh --nomad-job deploy redis

# Update all jobs together (including image rebuild and token regeneration).
./build.sh --deploy services
```

> Note: `--nomad-job deploy` directly re-runs `rendered/<job>.hcl` without rebuilding images. To use a new image, first run `./build.sh -i <name>` to build it (or run `./build.sh --deploy services` to build and deploy in one go).

**Updating infrastructure (docker / nomad / consul / postgres / harbor)**

```bash
./build.sh --deploy docker        # Upgrade docker and compose.
./build.sh --deploy nomad         # Upgrade nomad.
./build.sh --deploy consul        # Upgrade consul.
./build.sh --deploy postgres      # Upgrade postgres (rebuilds containers; back up first).
./build.sh --deploy harbor        # Upgrade harbor (including nginx configuration).
```

#### 10.9.2 Kubernetes Mode

**Updating E2B services (Helm-managed components such as api / edge / postgres / harbor)**

```bash
# Build new images and run helm upgrade (Deployments are rolled automatically).
./build.sh --deploy services

# Reuse and push existing local images, then update the Kubernetes services.
cd /opt/e2b-infra
bash ./deploy.sh --type k8s     # Reuse existing images, render the chart to a temporary directory, and run a full Kubernetes deployment.
# values and caBundle are prepared by the deployment scripts and are no longer written back to ./helm; do not run helm upgrade directly against the installation directory.

# Roll-restart a specific Deployment (restarts Pods only when the image is unchanged).
kubectl rollout restart deployment api -n e2b
kubectl rollout restart deployment postgres -n e2b
kubectl rollout restart deployment harbor -n e2b
```

**Updating e2b-webhook (Kubernetes only)**

```bash
./deploy.sh deploy-webhook      # Rebuild the image and kubectl apply the webhook manifest only; other Pods are not affected.
```

**Updating cri-multiplex (Kubernetes only)**

```bash
# Recommended: upgrade directly with the new package (the ExecStart of the systemd unit points to /opt/e2b-infra/bin/cri-multiplex).
rpm -Uvh KASandbox-*.aarch64.rpm
systemctl daemon-reload
systemctl restart cri-multiplex

# Or replace manually (also place the binary in /opt/e2b-infra/bin/, not /usr/local/bin).
install -m 0755 /path/to/new/cri-multiplex /opt/e2b-infra/bin/cri-multiplex
systemctl restart cri-multiplex

# Verify.
systemctl status cri-multiplex
curl --unix-socket /run/cri-multiplex.sock http://localhost/version
```

**Updating Orchestrator (systemd hosting mode only, `ORCHESTRATOR_TYPE=systemd`)**

```bash
# Recommended: upgrade directly with the new package (e2b-infra provides bin/orchestrator).
rpm -Uvh e2b-infra-*.aarch64.rpm
systemctl daemon-reload
systemctl restart e2b-orchestrator.service

# Or replace manually: the unit's ExecStart is bin/orchestrator-run.sh, which execs bin/orchestrator.
install -m 0755 /path/to/new/orchestrator /opt/e2b-infra/bin/orchestrator
install -m 0755 /path/to/new/orchestrator /opt/e2b-infra/bin/template-manager   # Same binary under two names.
install -m 0755 /path/to/new/orchestrator-run.sh /opt/e2b-infra/bin/orchestrator-run.sh
systemctl daemon-reload
systemctl restart e2b-orchestrator.service
systemctl status e2b-orchestrator.service
journalctl -u e2b-orchestrator.service -f              # View logs.
```

#### 10.9.3 Templates and Sandbox Images

Template and sandbox image updates are done through Harbor + create_template.py and do not affect control plane components:

```bash
# 1. Manually prepare a new sandbox image as described in 7.1, then upload it to Harbor as described in 7.2.
#    The following is for Kubernetes mode; use port 2900 in Nomad mode.
docker login <SERVER_IP>:30443 -u admin
docker tag ubuntu:22.04-custom <SERVER_IP>:30443/e2b-orchestration/ubuntu:22.04-custom
docker push <SERVER_IP>:30443/e2b-orchestration/ubuntu:22.04-custom

# 2. Build a new template (the template alias increments without overwriting old templates).
python3 create_template.py --server-ip <SERVER_IP> --harbor-ip <SERVER_IP>

# 3. Running sandboxes are unaffected; new sandboxes automatically use the new template.
python3 create_sandbox.py --server-ip <SERVER_IP> --template <new_template_alias>
```

#### 10.9.4 Update Strategy Comparison

| Component | Nomad mode | Kubernetes mode | Downtime required |
|------|-----------|----------|-----------|
| api | `--nomad-job deploy api` | `--deploy services` (helm upgrade) | No (rolling) |
| edge | `--nomad-job deploy edge` | Same as above | No (rolling) |
| template-manager | `--nomad-job deploy template-manager` | In `systemd` mode, see 10.9.2. In Kubernetes mode, Helm manages it | No |
| orchestrator (systemd) | Same as template-manager | `systemctl restart e2b-orchestrator.service` | Brief interruption |
| e2b-webhook | Not supported | `./deploy.sh deploy-webhook` | No |
| cri-multiplex | Not supported | `systemctl restart cri-multiplex` | Brief interruption |
| postgres / harbor / consul / nomad | `--deploy <name>` | `kubectl rollout restart` or helm upgrade | Brief for postgres/harbor |
| Sandbox images / templates | `create_template.py` | Same as the Nomad column | No |

> **Recommendation**: Before upgrading in production, back up the postgres data first (`docker exec postgres pg_dump -U postgres mydatabase > backup.sql` or `kubectl exec -n e2b deploy/postgres -- pg_dump ...`), then upgrade components one by one in the order of the table above, verifying that sandbox creation and connection work after each upgrade.

---

## 11. FAQs

### 11.1 Deployment Script Failure (Nomad 403 Error)

**Symptom**:

```bash
Error submitting job: Unexpected response code: 403 (Permission denied)
```

**Cause**: Nomad has not fully started.

**Resolution**:

```bash
# Check the Nomad port.
ss -tlnp | grep 4646

# Wait a moment and retry.
./build.sh --deploy

# If it still fails, restart.
./build.sh --stop && ./build.sh --start
```

### 11.2 Template Build Failure (Connection Refused)

**Symptom**:

```txt
BuildException: dial tcp xxx:5008: connect: connection refused
```

**Cause**: Template Manager has insufficient memory.

**Resolution**: Increase the Template Manager resources (match the actual node specifications, for example, on a machine with 32 GB of memory, set 16384):

- Method 1 (recommended): change `TEMPLATE_MANAGER_RESOURCES_MEMORY_MB` / `TEMPLATE_MANAGER_LIMITS_MEMORY_MB` in `.env` (for example, to 16384), and then redeploy with `./build.sh --deploy services`.
- Method 2: edit the job resources in the Nomad Web UI:

```hcl
resources {
    memory = 16384
    cpu    = 4096
}
```

### 11.3 Consul Startup Failure

**Cause**: Proxy interference.

**Resolution**: Disable the system proxy and restart.

### 11.4 API Deployment Failure

**Cause**: The PostgreSQL connection is abnormal.

**Resolution** (for Nomad mode, see [5.3 Starting Services](#53-starting-services), and for Kubernetes mode, see [6.3 Master Node Deployment](#63-master-node-deployment) (step 3)):

```bash
# Check the PostgreSQL status.
docker exec -it postgres psql -U postgres -d mydatabase -c "\q"

# Restart PostgreSQL.
docker restart postgres
```

In Kubernetes mode:

```bash
# Check the PostgreSQL Pod.
kubectl get pods -n e2b -l app=postgres

# Check the persistent directory.
ls -ld /data/postgres

# Restart the Pod.
kubectl delete pod -n e2b -l app=postgres
```

### 11.5 Template Startup Failure

**Cause**: A missing `.env` setting.

**Resolution**: Make sure `.env` contains:

```bash
export API_NODE_POOL=api
```

### 11.6 Harbor Image Pull Failure

Check the corresponding protocol according to the `HARBOR_PROTOCOL` setting.

**HTTP mode (default port 2900)**:

```bash
# Check the Docker trust configuration.
cat /etc/docker/daemon.json | jq .

# Check /etc/hosts.
grep harbor /etc/hosts

# Log in manually.
docker login <SERVER_IP>:2900 -u admin -p "${HARBOR_PASSWORD}"
```

**HTTPS mode (default port 30443, Kubernetes mode)**:

```bash
# Check the containerd certificates.
ls /etc/containerd/certs.d/<IP>:30443/

# Check the containerd configuration.
grep -A5 "<IP>:30443" /etc/containerd/config.toml

# Log in manually.
nerdctl login <SERVER_IP>:30443 -u admin -p "${HARBOR_PASSWORD}"
```

> Tip: `HARBOR_PROTOCOL=both` supports both protocols at the same time, which makes troubleshooting easier.

### 11.7 Kubernetes Domain Resolution Failure

```bash
# Check dnsmasq.
dig *.e2b.app @127.0.0.1

# Check CoreDNS.
kubectl get configmap coredns -n kube-system -o yaml | grep rewrite

# Check the Ingress.
kubectl get ingress -n e2b
kubectl describe ingress wildcard-e2b-app -n e2b

# Check the Ingress Controller ports.
kubectl get svc ingress-nginx-controller -n ingress-nginx
```

---

## 12. Command Reference

| Operation | Nomad mode | Kubernetes mode |
|------|-----------|----------|
| Download components | `./build.sh --download` | `./build.sh --download` |
| Install | `./build.sh --install` | `./build.sh --k8s <node> --install` |
| Start | `./build.sh --start` | `./build.sh --k8s <node> --start` |
| Stop | `./build.sh --stop` | `./build.sh --stop` |
| Deploy worker nodes | - | `./deploy-worker.sh worker1` |
| Upload the image to Harbor | `docker push <IP>:2900/...` | `docker push <IP>:30443/...` |
| Build a template | `python3 create_template.py` | `python3 create_template.py` |
| Create a sandbox (SDK) | `python3 create_sandbox.py --server-ip <IP>` | `python3 create_sandbox.py --server-ip <IP>` |
| Create a sandbox (Kubernetes Pod) | - | `kubectl apply -f sandbox-demo.yaml` |
| Deploy the E2B plugin | `./build.sh --deploy-plugin` | `./build.sh --deploy-plugin <pod> <template> <selector> <ns>` |
| Redeploy services | `./build.sh --deploy` | `./build.sh --deploy` |
| Deploy individual components | `./build.sh --deploy <comp>` | `./build.sh --deploy <comp>` |
| Uninstall individual components | `./build.sh --remove <comp>` | `./build.sh --remove <comp>` |
| Nomad job management | `./build.sh --nomad-job <op> <job>` | - |
| Modify sandbox configuration | `docker exec postgres psql ...` | `kubectl exec ...` |
| Download offline packages | `ARCH=arm64 ./build.sh --download` | `ARCH=arm64 ./build.sh --download` |
| Full uninstall | `./build.sh --uninstall` | `./build.sh --uninstall` |

---

## Appendix A: Environment Variable Reference

This appendix groups all the configuration items that appear in this document by purpose. Set them all in `.env`.

**Deployment basics**

| Variable | Description | Default |
|------|------|--------|
| `SERVER_IP` | Local IP address. Must be changed | None (required) |
| `DEPLOY_MODE` | Deployment mode | `nomad` (`nomad` or `k8s`) |
| `ARCH` | Architecture (for downloading offline packages) | Detected automatically (`x86` / `arm64`) |

**Harbor**

| Variable | Description | Default |
|------|------|--------|
| `HARBOR_PROTOCOL` | Harbor protocol mode | `both` (`http` / `https` / `both`) |
| `HARBOR_HTTP_PORT` | Harbor HTTP port | `2900` |
| `HARBOR_HTTPS_PORT` | Harbor HTTPS port | `30443` |
| `HARBOR_USERNAME` | Harbor login user name | `admin` |
| `HARBOR_PASSWORD` | Harbor admin password | None (required) |
| `REGISTRY_PROJECT` | Image registry project name | `e2b-orchestration` |

**PostgreSQL**

| Variable | Description | Default |
|------|------|--------|
| `POSTGRES_PORT` | PostgreSQL port | `5432` |
| `POSTGRES_USER` | Database user | `postgres` |
| `POSTGRES_PASSWORD` | Database password | `local` |
| `POSTGRES_DOCKER_IMAGE` | Image name | `postgres` |
| `POSTGRES_CONNECTION_STRING` | Connection string | `postgresql://postgres:local@<IP>:5432/mydatabase?sslmode=disable` |
| `POSTGRES_URL` | Address that the API/migrator uses to access postgres in Kubernetes mode (change it to the external instance address when `ENABLE_POSTGRES=false`) | `postgres.e2b.svc.cluster.local` |

**Storage backend**

| Variable | Description | Default |
|------|------|--------|
| `STORAGE_PROVIDER` | Storage backend (Mooncake must be configured when this is `MooncakeBucket`, see [4.5 Mooncake Configuration (Optional)](#45-mooncake-configuration-optional)) | `Local` |
| `SANDBOX_STORAGE_BACKEND` | Sandbox metadata storage backend (`redis` / `memory`). Forced to `memory` when `ENABLE_REDIS=false` | `redis` |

**Template storage compression** (see [4.8 Template Storage Compression Configuration (Optional)](#48-template-storage-compression-configuration-optional))

| Variable | Description | Default |
|------|------|--------|
| `COMPRESS_ENABLED` | Whether to enable template and snapshot storage compression (`true` / `false`) | `false` |
| `COMPRESS_TYPE` | Compression algorithm (`lz4` / `zstd`, case-sensitive) | `lz4` |
| `COMPRESS_LEVEL` | Compression level (integer that applies only to `zstd` and must be set explicitly to `1`–`4`) | `2` (preset in `.env`) |

**Huge pages** (see [4.9 Disabling Huge Pages (Optional)](#49-disabling-huge-pages-optional))

| Variable | Description | Default |
|------|------|--------|
| `E2B_USE_HUGE_PAGES` | A valid boolean overrides the Firecracker version check. To disable, set `false` in both the API and build processes, and old templates must be rebuilt | Empty (determined by version) |

**Component switches** (see [4.6 Component Switches (Optional)](#46-component-switches-optional))

| Variable | Description | Default |
|------|------|--------|
| `ENABLE_POSTGRES` | Whether to deploy the built-in PostgreSQL (when `false`, an external instance is used) | `true` |
| `ENABLE_REDIS` | Whether to deploy the built-in Redis (when `false`, components run in degraded mode) | `true` |
| `ENABLE_EDGE` | Whether to deploy edge / Client Proxy (when `false`, `*.e2b.app` domain routing is unavailable) | `true` |
| `ENABLE_API` | Whether to deploy the built-in api (Kubernetes mode only. When `false`, the API is hosted externally) | `true` |

**Orchestrator hosting** (see [4.7 Orchestrator Hosting Modes (Optional)](#47-orchestrator-hosting-modes-optional))

| Variable | Description | Default |
|------|------|--------|
| `ORCHESTRATOR_TYPE` | Management method of the host Orchestrator (`systemd` / `nomad` raw_exec). Kubernetes supports only `systemd` | `.env` presets `systemd`. When unset, Kubernetes uses `systemd` and Nomad uses `nomad` |
| `ORCHESTRATOR_STATIC_NODES` | Static discovery list for systemd mode, in the format `node1=ip1,node2=ip2` | Empty (required in systemd mode) |

**Mooncake (required only when `STORAGE_PROVIDER=MooncakeBucket`)**

| Variable | Description | Default |
|------|------|--------|
| `MOONCAKE_MASTER_ADDR` | Cluster master address (fixed node) | None (required) |
| `MOONCAKE_METADATA_SERVER` | Metadata service address (fixed node) | None (required) |
| `MOONCAKE_LOCAL_HOSTNAME` | Local node IP (obtained automatically, can be overridden explicitly) | Nomad raw_exec: `$${attr.unique.network.ip-address}`. In systemd mode, resolved to the local IP by the wrapper |
| `MC_TCP_BIND_ADDRESS` | Local bind address (obtained automatically, no setting needed) | Same as above |
| `MOONCAKE_LOCAL_BUFFER_SIZE` | Local buffer size | `536870912` (512 MB) |
| `MOONCAKE_GLOBAL_SEGMENT_SIZE` | Global segment size | `0` |
| `MOONCAKE_PROTOCOL` | Transport protocol | `ub` |
| `MC_URMA_TRANS_MODE` | URMA transport mode | `RM` |
| `MOONCAKE_DEVICE_NAME` | Device name | `bonding_dev_0` |
| `MC_LOG_ENABLE` | Enable logging | `1` |
| `MC_LOG_DIR` | Log directory | `/var/log/mooncake` |
| `MC_LOG_LEVEL` | Log level | `TRACE` |
| `MC_STORE_LOCAL_HOT_CACHE_USE_SHM` | Use shared memory for the hot cache | `0` |
| `MC_STORE_LOCAL_HOT_BLOCK_SIZE` | Hot cache block size | `67108864` (64 MB) |
| `MC_STORE_LOCAL_HOT_ADMISSION_THRESHOLD` | Hot cache admission threshold | `1` |
| `MC_SLICE_SIZE` | Slice size | `1048576` (1 MB) |
| `MC_WORKERS_PER_CTX` | Worker threads per context | `8` |
| `MC_MAX_WR` | Maximum number of concurrent writes | `4` |
| `MOONCAKE_UPLOAD_SIGNING_SECRET` | HMAC key for upload URLs (required when multiple replicas share the same entry point) | Empty (randomly generated in-process) |
| `MOONCAKE_UPLOAD_MAX_BYTES` | Maximum size of a single upload (bytes) | `10737418240` (10 GiB) |

**KASandbox Component Configuration on an Existing Kubernetes Cluster**

| Variable | Description | Default |
|------|------|--------|
| `CNI_PLUGINS_VERSION` | CNI plugin version used by cri-multiplex sandboxes (`k8s-deploy.sh download-cni`) | `v1.9.1` |
| `KUBELET_FLAGS_FILE` | kubelet configuration file path (used by cri-multiplex) | `/var/lib/kubelet/kubeadm-flags.env` |
| `ENABLE_WEBHOOK` | Whether to enable e2b-webhook | `false` |
| `WEBHOOK_REQUIRE_API_POOL` | Whether the webhook Deployment requires `node-role.kubernetes.io/<API_NODE_POOL>` | `false` |
| `CUBE_API_URL` / `CUBE_TEAM_ID` | CubeProvider (see the cube guide §8.4) | Empty |
| `API_NODE_POOL` | API node pool name (must be configured for Template startup) | - |

**E2B client environment variables** (set in the SDK / scripts, see [8.3 Environment Variables](#83-environment-variables))

| Variable | Description | Example |
|------|------|------|
| `E2B_API_URL` | E2B API address | `http://<IP>:3000` |
| `E2B_HTTP_SSL` | Whether to enable SSL | `false` |
| `E2B_DOMAIN` | E2B domain | `e2b.app` |
| `E2B_ACCESS_TOKEN` | Access token | From `/root/.e2b/config.json` |
| `E2B_API_KEY` | Team API key | From `/root/.e2b/config.json` |

---

## Appendix B: Component Ports and Addresses

> All default port values can be changed in `.env`. The values here are the defaults.

| Component | Port / Address | Mode | Description |
|------|-------------|------|------|
| API Service | `3000` | Common | Entry point of the sandbox management API (`API_PORT`) |
| Client Proxy (edge/session) | `3002` | Common | Sandbox connection proxy, used with the `*.e2b.app` domain (`EDGE_PROXY_PORT`) |
| Edge API | `3001` | Common | Internal cluster endpoint (`EDGE_API_PORT`, Kubernetes Service name `edge-api`) |
| Template Manager / Orchestrator | `5008` | Common | Template build and sandbox lifecycle management (`TEMPLATE_MANAGER_PORT` / `ORCHESTRATOR_PORT`) |
| API gRPC | `5009` | Common | API gRPC port (`API_GRPC_PORT`) |
| Nomad | `4646` | Nomad | Scheduler, Web UI (`NOMAD_PORT`) |
| Consul HTTP | `8500` | Nomad | Consul service discovery (`CONSUL_HTTP_PORT`) |
| Consul DNS | `8600` | Nomad | dnsmasq resolves the consul domain through `server=/consul/127.0.0.1#8600` |
| Harbor HTTP | `2900` | Common | Enabled when `HARBOR_PROTOCOL=http` (`HARBOR_HTTP_PORT`) |
| Harbor HTTPS | `30443` | Common | Enabled when `HARBOR_PROTOCOL=https` (`HARBOR_HTTPS_PORT`) |
| PostgreSQL | `5432` | Common | Metadata store (`POSTGRES_PORT`) |
| Redis | `6379` | Common | Cache / session store (`REDIS_PORT`) |
| docker-reverse-proxy | `5000` | Common | Harbor image proxy (`DOCKER_REVERSE_PROXY_PORT`) |
| Loki | `3100` | Common | Log aggregation (`LOKI_SERVICE_PORT`) |
| OTEL Collector gRPC | `4317` | Common | Telemetry collection (`OTEL_COLLECTOR_GRPC_PORT`) |
| ClickHouse | `9010` | Optional | Analytics store (`CLICKHOUSE_SERVER_PORT`) |
| cri-multiplex | `/run/cri-multiplex.sock` | Optional in Kubernetes | CRI gRPC multiplexer socket |
| e2b-webhook Service | `443 → 8443` | Optional in Kubernetes | Admission controller Service |
| envd | `49983` (in-sandbox) | Common | In-sandbox daemon that allows the SDK to operate the sandbox |
| Checkpoint API | `49984` (logical routing port) | All modes | Proxied through the sandbox domain and answered by the host orchestrator. No listener is needed in the guest |
| Mooncake Master | `50055` | Optional | Distributed memory-semantic layer master (`MOONCAKE_MASTER_ADDR`) |
| Mooncake Metadata | `8015` | Optional | Metadata service (`MOONCAKE_METADATA_SERVER`) |
| dnsmasq | `5353` | Common | Local DNS (`DNS_PORT`) |

---

## Appendix C: Directory Structure

### C.1 Source repository `deploy/`

```txt
deploy/
├── .env                      # Environment variable configuration (SERVER_IP must be changed)
├── build.sh                  # Main deployment script (install/start/stop/uninstall/deploy)
├── k8s-deploy.sh             # Helper configuration on an existing cluster (cri-multiplex / domain, etc.)
├── deploy-worker.sh          # Kubernetes worker node deployment script
├── remote-worker-setup.sh    # Remote worker initialization script (called by deploy-worker.sh)
├── check-env.sh              # Pre-deployment environment check script
├── create_sandbox.py         # Sandbox creation script
├── create_template.py        # Template creation script
├── patch_e2b.py              # E2B SDK compatibility patch
├── README.md                 # Project description
├── DEPLOY_DESIGN.md          # Deployment design document
├── e2b-orchestrator.service  # Orchestrator systemd unit (installed when ORCHESTRATOR_TYPE=systemd)
├── orchestrator-run.sh       # Orchestrator systemd wrapper script
├── common.sh                 # Common functions (log output, etc.)
├── dep/                      # Deployment dependency resources
│   ├── harbor.cnf            # Harbor SSL certificate configuration template
│   ├── ingress-nginx.yaml    # Reference manifest for manual Ingress Controller installation
│   ├── wildcard-ingress.yaml # Kubernetes Ingress rules (*.e2b.app domain)
│   └── openclaw.yaml         # OpenClaw configuration
└── nomad/                    # Nomad job definitions
    ├── api.hcl               # API service job
    ├── edge.hcl              # Edge/Client Proxy job
    ├── redis.hcl             # Redis job
    └── template-manager.hcl  # Template Manager job
```

### C.2 Deployment target directory `/opt/e2b-infra/`

After installation with the two RPM packages (first `rpm -ivh KASandbox-*.aarch64.rpm`, then `rpm -ivh e2b-infra-*.aarch64.rpm`), the layout is as follows: the scripts are basically the same as the source `deploy/` structure, and the orchestration binaries, `*.Dockerfile`, and migrations under `bin/` come from e2b-infra:

```txt
/opt/e2b-infra/
├── .env                      # Environment variable configuration (SERVER_IP must be changed)
├── build.sh                  # Main deployment script
├── k8s-deploy.sh             # Helper configuration on an existing cluster (cri-multiplex / domain, etc.)
├── deploy.sh                 # Kubernetes deployment execution script
├── deploy-worker.sh          # Worker node deployment script
├── deploy-e2b-plugin.sh      # E2B plugin deployment script
├── remote-worker-setup.sh    # Remote worker initialization script
├── check-env.sh              # Environment check script
├── create_sandbox.py         # Sandbox creation script
├── create_template.py        # Template creation script
├── patch_e2b.py              # E2B SDK patch
├── init-client.sh            # Client initialization script
├── install-nomad.sh          # Nomad installation script
├── install-consul.sh         # Consul installation script
├── uninstall-nomad.sh        # Nomad uninstall script
├── uninstall-consul.sh       # Consul uninstall script
├── start-server.sh           # Nomad server startup script
├── start-client.sh           # Nomad client startup script
├── run-nomad.sh              # Nomad run script
├── run-consul.sh             # Consul run script
├── e2b-orchestrator.service  # Orchestrator systemd unit (installed when ORCHESTRATOR_TYPE=systemd)
├── orchestrator-run.sh       # Orchestrator wrapper (copied to bin/ after installation)
├── harbor.cnf                # Harbor SSL certificate configuration template (copy in dep/)
├── openclaw.yaml             # OpenClaw configuration (copy in dep/)
├── ingress-nginx.yaml        # Reference manifest for manual Ingress Controller installation (copy in dep/)
├── wildcard-ingress.yaml     # Ingress rules (copy in dep/)
├── README.md / DEPLOY_DESIGN.md
├── bin/                      # Binaries and Dockerfiles (packaged by the root build.sh)
│   ├── api.Dockerfile        # API service image build file
│   ├── client-proxy.Dockerfile
│   ├── e2b-webhook.Dockerfile
│   ├── db-migrator.Dockerfile
│   ├── migrations/           # PostgreSQL migration SQL files
│   ├── migrations-clickhouse/ # ClickHouse migration SQL files
│   ├── api                   # API service binary
│   ├── orchestrator          # Orchestrator binary
│   ├── client-proxy          # Client Proxy binary
│   ├── envd                  # envd binary
│   ├── e2b-webhook           # Webhook binary
│   ├── migrator              # Database migration tool
│   ├── seed-db               # Database seeding tool
│   ├── fc-netns-exec         # Network namespace tool
│   └── cri-multiplex         # CRI multiplexer binary
├── dep/                      # Deployment dependency scripts (original copies referenced by build.sh)
│   ├── deploy.sh / main.py / nginx.conf / init-client.sh
│   ├── install-nomad.sh / install-consul.sh
│   ├── uninstall-nomad.sh / uninstall-consul.sh
│   ├── start-server.sh / start-client.sh / run-nomad.sh / run-consul.sh
│   ├── deploy-e2b-plugin.sh / harbor.cnf / openclaw.yaml
│   └── ingress-nginx.yaml / wildcard-ingress.yaml
├── helm/                     # Helm deployment templates
│   ├── Chart.yaml            # Helm Chart definition
│   ├── values-template.yaml  # Helm values template
│   └── templates/
│       ├── api.yaml          # API service Deployment
│       ├── edge.yaml         # Edge/Client-Proxy Deployment
│       ├── postgres.yaml     # PostgreSQL Deployment
│       └── redis.yaml        # Redis Deployment
└── nomad/                    # Nomad job definitions
    ├── api.hcl / edge.hcl / redis.hcl / template-manager.hcl
```

> [!NOTE]Note 
>
> `dep/` keeps the original copies referenced by `build.sh --install`. `bin/` and `helm/` are packaged into `/opt/e2b-infra/` by the RPM and are not part of the source `deploy/` directory.
