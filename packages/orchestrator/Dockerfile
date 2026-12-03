FROM ubuntu:24.04
RUN apt-get update && apt-get install -y iptables iproute2 rsync && rm -rf /var/lib/apt/lists/*
COPY orchestrator /usr/bin/orchestrator
COPY vmm-netns-exec /opt/e2b-infra/bin/vmm-netns-exec
RUN chmod +x /usr/bin/orchestrator /opt/e2b-infra/bin/vmm-netns-exec

ENTRYPOINT [ "/usr/bin/orchestrator"]

