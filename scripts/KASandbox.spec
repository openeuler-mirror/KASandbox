%define debug_package %{nil}
%global pkg_version 1.1.0

Name:           KASandbox
Version:        %{pkg_version}
Release:        %{?pkg_release}%{!?pkg_release:1}
Summary:        KASandbox sandbox orchestration and deployment tools
License:        Apache-2.0
URL:            https://gitcode.com/src-openeuler/KASandbox
Source0:        %{name}-%{version}.tar.gz

BuildRequires:  gcc
# 最低 Go 版本与各 go.mod 的 `go` 指令（1.25.4）、scripts/build-rpm.sh 的
# REQUIRED_GO 兜底值保持一致；低于该版本时 %build 的 ./build.sh 编译会失败。
BuildRequires:  golang >= 1.25.4
BuildRequires:  make

%description
KASandbox provides the CRI multiplexing shim, admission webhook, Firecracker
integration, and deployment tools used to run E2B workloads on Nomad or
Kubernetes.

The e2b orchestration services (api/orchestrator/envd/client-proxy/...) are
removed from this repository and shipped separately in the e2b-infra package;
this RPM packages only the KASandbox-owned modules (cri-multiplex and
e2b-webhook) together with their deployment assets.

%prep
%autosetup -n %{name}-%{version}

%build
# Build the KASandbox-owned Go modules through the project's build entry point.
export GOPROXY=https://mirrors.huaweicloud.com/repository/goproxy/,direct
export GONOSUMDB=*
# Standard build: e2b-webhook
./build.sh
# CRI multiplexer
./build.sh -c

%install
install -d %{buildroot}/opt/e2b-infra/bin
install -d %{buildroot}/opt/e2b-infra/helm

# Deployment scripts and assets live at /opt/e2b-infra (deploy/ is the runtime
# root; deploy/build.sh expects ./build.sh, ./.env, ./dep and its scripts as
# siblings under the runtime root).
cp -a deploy/. %{buildroot}/opt/e2b-infra/
chmod -R a+rX %{buildroot}/opt/e2b-infra

# Install architecture-specific binaries built by ./build.sh and ./build.sh -c.
case "%{_target_cpu}" in
    aarch64) binary_arch=arm64 ;;
    x86_64)  binary_arch=amd64 ;;
    *)        echo "Unsupported architecture: %{_target_cpu}" >&2; exit 1 ;;
esac
for binary in e2b-webhook cri-multiplex; do
    binary_path="bin/${binary_arch}/${binary}"
    [ -x "$binary_path" ] || {
        echo "Missing built binary: $binary_path" >&2
        exit 1
    }
    install -D -m 0755 "$binary_path" \
        "%{buildroot}/opt/e2b-infra/bin/${binary}"
done

# Webhook Dockerfile used by the deployment scripts.
install -D -m 0644 e2b-webhook/webhook.Dockerfile \
    %{buildroot}/opt/e2b-infra/bin/e2b-webhook.Dockerfile

# Helm chart required by the Kubernetes deployment.
install -D -m 0644 helm/Chart.yaml \
    %{buildroot}/opt/e2b-infra/helm/Chart.yaml
install -D -m 0644 helm/values-template.yaml \
    %{buildroot}/opt/e2b-infra/helm/values-template.yaml
install -d %{buildroot}/opt/e2b-infra/helm/templates
for template in api clickhouse e2b-webhook edge logs-collector loki otel-collector postgres redis; do
    install -D -m 0644 "helm/templates/${template}.yaml" \
        %{buildroot}/opt/e2b-infra/helm/templates/${template}.yaml
done
chmod -R a+rX %{buildroot}/opt/e2b-infra/helm

%files
/opt/e2b-infra

%changelog
* Thu Dec 10 2026 fly_1997 <flylove7@outlook.com> - 1.1.0-1
- feat: package KASandbox-owned modules (cri-multiplex, e2b-webhook) as RPM
