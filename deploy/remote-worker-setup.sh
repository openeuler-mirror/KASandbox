#!/bin/bash
# 在 worker 节点上远程执行的部署脚本（由 deploy-worker.sh 通过 ssh + bash -s 调用）
# 所需配置通过环境变量注入：
#   HTTP_PROXY SERVER_IP DEPLOY_DIR REMOTE_INFRA_DIR
#   CRI_MULTIPLEX_BIN CRI_MULTIPLEX_ORCHESTRATOR KUBELET_FLAGS_FILE REGISTRY IMAGE
#   ORCHESTRATOR_TYPE（可选，默认 k8s 容器化；置 systemd 时由节点 e2b-orchestrator.service 承载）
set -euo pipefail
: "${SERVER_IP:?SERVER_IP 未设置}"
: "${DEPLOY_DIR:?DEPLOY_DIR 未设置}"
: "${REMOTE_INFRA_DIR:?REMOTE_INFRA_DIR 未设置}"

echo "[$(date '+%H:%M:%S')] 开始远程配置"
export http_proxy="${HTTP_PROXY}"
export https_proxy="${HTTP_PROXY}"
mkdir -p ${DEPLOY_DIR}

# 安装 rpm 包依赖的 glog / gflags 运行时库，避免 rpm -ivh 因缺少 so 失败
echo "[$(date '+%H:%M:%S')] 安装 rpm 依赖 (glog + gflags)"
if command -v dnf >/dev/null 2>&1; then
    dnf install -y glog gflags
elif command -v yum >/dev/null 2>&1; then
    yum install -y glog gflags
else
    echo "  错误: 找不到 dnf/yum，无法安装 glog/gflags" >&2
    exit 1
fi

if ls /home/e2b/*.rpm >/dev/null 2>&1; then
    rpm -ivh /home/e2b/*.rpm --force
else
    echo "  无 rpm 包需要安装"
fi

cd ${DEPLOY_DIR}
cp .env ".env.bak.$(date +%Y%m%d%H%M%S)"
sed -i "s/^export SERVER_IP=.*/export SERVER_IP=${SERVER_IP}/" .env
sed -i 's/^export DEPLOY_MODE=.*/export DEPLOY_MODE=k8s/' .env
echo "  .env 已更新:"
grep -E "^export SERVER_IP|^export DEPLOY_MODE" .env

echo "  执行 build.sh --install-client ..."
bash build.sh --install-client

echo "  执行 init-client.sh ..."
bash init-client.sh || echo "  init-client.sh 执行失败（可能已初始化）"
unset http_proxy
unset https_proxy
mkdir -p /fc-versions/v1.13.1/
cp /home/e2b/firecracker /fc-versions/v1.13.1/ 2>/dev/null || echo "  firecracker 复制失败或不存在"


echo "  重启 kubelet ..."
systemctl restart kubelet



# 部署 cri-multiplex（多 runtime 复用器）
echo "  部署 cri-multiplex ..."
if [ -x "${CRI_MULTIPLEX_BIN}" ]; then
    export CRI_MULTIPLEX_BIN CRI_MULTIPLEX_ORCHESTRATOR KUBELET_FLAGS_FILE
    bash "${DEPLOY_DIR}/k8s-deploy.sh" cri-multiplex
else
    echo "  WARN: 未找到 cri-multiplex 可执行文件: ${CRI_MULTIPLEX_BIN}，跳过部署"
fi

if [ "${ORCHESTRATOR_TYPE:-k8s}" != "systemd" ]; then
    echo "  测试镜像拉取 ${REGISTRY}/${IMAGE} ..."
    crictl pull ${REGISTRY}/${IMAGE}
    echo "  镜像拉取成功"
else
    echo "  ORCHESTRATOR_TYPE=systemd，跳过镜像拉取测试"
fi

exit 0
