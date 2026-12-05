ARG oe_arch=aarch64
ARG umdk_version=25.12.0-B106.oe2403sp3
FROM openeuler-24.03-lts-sp3 AS builder

ARG oe_arch=aarch64
ARG umdk_version=25.12.0-B106.oe2403sp3

RUN echo "sslverify=false" >> /etc/yum.conf

RUN yum update -y
RUN yum install -y iptables iproute iptables-nft rsync numactl-libs liburing glog jsoncpp libibverbs yaml-cpp xxhash-libs util-linux wget

RUN yum install -y umdk-urma-lib-${umdk_version}.${oe_arch} umdk-urma-bin-${umdk_version}.${oe_arch} umdk-urma-devel-${umdk_version}.${oe_arch} \
umdk-urma-tools-${umdk_version}.${oe_arch} umdk-urma-example-${umdk_version}.${oe_arch}

# 下载 grpc_health_probe（helm 模板 livenessProbe 依赖 /bin/grpc_health_probe，GitHub 直连不可达走 ghfast.top 代理）
ARG probe_arch=arm64
ARG grpc_health_probe_version=v0.4.36
RUN wget -qO /bin/grpc_health_probe "https://ghfast.top/https://github.com/grpc-ecosystem/grpc-health-probe/releases/download/${grpc_health_probe_version}/grpc_health_probe-linux-${probe_arch}" \
    && chmod +x /bin/grpc_health_probe

RUN update-alternatives --set iptables /usr/sbin/iptables-nft || true
COPY orchestrator /usr/bin/orchestrator
RUN chmod +x /usr/bin/orchestrator
RUN mkdir -p /opt/e2b-infra/bin/
COPY vmm-netns-exec /opt/e2b-infra/bin/
RUN chmod +x /opt/e2b-infra/bin/vmm-netns-exec

#将/opt/e2b-infra/bin下mooncake相关安装到系统路径下
# vmm-netns-exec is listed so that the source list is never empty: the legacy builder rejects an empty
# wildcard with "no source files were specified", which does not say what is missing.
COPY vmm-netns-exec *.rpm /opt/e2b-infra/bin/

RUN if ! ls /opt/e2b-infra/bin/*.rpm >/dev/null 2>&1; then \
        echo "错误：未在 /opt/e2b-infra/bin 中找到 Mooncake 与 spdiag 的 RPM 包。orchestrator 依赖其中的 libmooncake_store.so、libspdiag.so.1 等动态库，请参考《E2B 使用文档》将 RPM 包复制到 /opt/e2b-infra/bin/ 后重新执行部署。" >&2; \
        exit 1; \
    fi; \
    rpm -ivh /opt/e2b-infra/bin/*.rpm


RUN ldconfig

ENTRYPOINT ["/usr/bin/orchestrator"]