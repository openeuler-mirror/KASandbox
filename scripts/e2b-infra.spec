%define debug_package %{nil}
# 版本号默认为 git<8位commit>，由 scripts/build-rpm.sh 构建时注入；
# 直接 rpmbuild 时使用下方占位值
%global pkg_version git0

# rpmbuild --with mooncake 时 %build 走 ./build.sh -m（CGo 链接 Mooncake 库，
# 需构建机已安装 /usr/lib64 下的 mooncake/urma 等依赖）；默认关闭
%bcond_with mooncake

Name:           e2b-infra
Version:        %{pkg_version}
Release:        1
Summary:        E2B Infra sandbox runtime services (e2b-runtime build)
License:        Apache-2.0
URL:            https://gitcode.com/src-openeuler/KASandbox
Source0:        %{name}-%{version}.tar.gz

BuildRequires:  gcc
BuildRequires:  golang
BuildRequires:  make

%description
The e2b-infra sandbox runtime built from the KASandbox e2b-runtime branch:
the sandbox services (api, client-proxy, envd, orchestrator), the database
tools (migrator, seed-db), vmm-netns-exec and the Helm chart used to run
E2B workloads on Kubernetes. Binaries install to /opt/e2b-infra/bin, the
layout the Helm templates reference.

This in-repo packaging shares its package name and install layout with the
src-openeuler/e2b-infra package (e2b-dev/infra release tag + backport patch
series); building from the branch head picks up unreleased work, and unlike
the src-openeuler package it does not bundle Firecracker binaries, kernels
or busybox.

%prep
%autosetup -n %{name}-%{version}

%build
# Build the Go services using the project's build entry point.
# The e2b-runtime build.sh has no -c flag (unlike the android line).
export GOPROXY=https://mirrors.huaweicloud.com/repository/goproxy/,direct
export GONOSUMDB=*

%if %{with mooncake}
./build.sh -m
%else
./build.sh
%endif

%install
install -d %{buildroot}/opt/e2b-infra/bin
install -d %{buildroot}/opt/e2b-infra/helm

# Install architecture-specific service binaries into the flat layout used
# by the Helm chart (helm/templates/orchestrator.yaml and template-manager.yaml
# reference /opt/e2b-infra/bin/vmm-netns-exec).
case "%{_target_cpu}" in
    aarch64) binary_arch=arm64 ;;
    x86_64)  binary_arch=amd64 ;;
    *)        echo "Unsupported architecture: %{_target_cpu}" >&2; exit 1 ;;
esac
for binary in api client-proxy envd orchestrator migrator seed-db vmm-netns-exec; do
    binary_path="bin/${binary_arch}/${binary}"
    [ -x "$binary_path" ] || {
        echo "Missing built binary: $binary_path" >&2
        exit 1
    }
    install -D -m 0755 "$binary_path" \
        "%{buildroot}/opt/e2b-infra/bin/${binary}"
done

# Dockerfiles for the service images, kept beside the binaries so images can
# be built from the installed tree if needed.
install -D -m 0644 packages/api/Dockerfile \
    %{buildroot}/opt/e2b-infra/bin/api.Dockerfile
install -D -m 0644 packages/orchestrator/Dockerfile \
    %{buildroot}/opt/e2b-infra/bin/orchestrator.Dockerfile
install -D -m 0644 packages/client-proxy/Dockerfile \
    %{buildroot}/opt/e2b-infra/bin/client-proxy.Dockerfile
install -D -m 0644 packages/db/Dockerfile \
    %{buildroot}/opt/e2b-infra/bin/db-migrator.Dockerfile

# The Helm chart is the deployment material on this branch; ship it whole.
cp -a helm/. %{buildroot}/opt/e2b-infra/helm/
chmod -R a+rX %{buildroot}/opt/e2b-infra/helm

# Keep both migration sets available to the runtime.
install -d %{buildroot}/opt/e2b-infra/bin/migrations
cp -a packages/db/migrations/. %{buildroot}/opt/e2b-infra/bin/migrations/
install -d %{buildroot}/opt/e2b-infra/bin/migrations-clickhouse
cp -a packages/clickhouse/migrations/. %{buildroot}/opt/e2b-infra/bin/migrations-clickhouse/

%files
/opt/e2b-infra

%changelog
* Mon Dec 21 2026 fly_1997 <flylove7@outlook.com> - git-1
- Add the e2b-infra RPM packaging on the e2b-runtime branch: build the
  seven Go artifacts produced by ./build.sh (api, client-proxy, envd,
  orchestrator, migrator, seed-db, vmm-netns-exec) and install them to
  /opt/e2b-infra/bin - the layout the Helm templates reference - together
  with the service Dockerfiles, the full Helm chart and both migration sets.
  The package version is the git commit only (git<short-sha>), no semantic
  prefix. It takes the e2b-infra name, matching the name and layout of the
  src-openeuler/e2b-infra packaging (e2b-dev/infra release tag + backport
  patch series), which additionally bundles Firecracker binaries, kernels
  and busybox - this build does not. Unlike the android-line KASandbox
  packaging it ships no deploy/ scripts, Nomad jobs, e2b-webhook or
  cri-multiplex, and it does not invoke the nonexistent ./build.sh -c.
