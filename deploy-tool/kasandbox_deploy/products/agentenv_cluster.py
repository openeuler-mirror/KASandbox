"""AgentENV RuntimeClass, unified admission, and Pod verification."""

from __future__ import annotations

import base64
import ipaddress
import json
import os
import re
import subprocess
import sys
import tempfile
import time
import uuid
from pathlib import Path
from urllib.parse import urlsplit

from ..core.bundle_compat import bundle_compat_for
from ..core.env import listener_pids, tcp_listener_rows
from ..core.errors import CliError
from ..core.exec import run
from ..core.k8s import registers_e2b_admission
from ..core.paths import AGENTENV_WEBHOOK_NAME as DEDICATED_WEBHOOK
from ..core.paths import E2B_WEBHOOK_RELEASE

NODE_LABEL = "sandbox.cri/agentenv"
RUNTIME = "agentenv"
WEBHOOK = "e2b-webhook"
SECRET = "agentenv-api-key"
NAMESPACE = "e2b"
POD_WEBHOOK = "pod.e2b-webhook.e2b.dev"
RUNTIME_MATCH = (
    "has(object.spec.runtimeClassName) && object.spec.runtimeClassName == 'agentenv'"
)
POD_CREATE = {
    "apiGroups": [""],
    "apiVersions": ["v1"],
    "resources": ["pods"],
    "operations": ["CREATE"],
}
# Covers kubelet's 60s GC plus the mux 120s grace and 60s scan cycle.
PROBE_CLEANUP_TIMEOUT = 210
PROBE_CLEANUP_POLL = 5


def tcp_host_ports(pod_spec: dict) -> set[tuple[str, int]]:
    ports = set()
    for container in pod_spec.get("containers", []) + pod_spec.get(
        "initContainers", []
    ):
        for port in container.get("ports", []):
            if port.get("protocol", "TCP") != "TCP":
                continue
            host_port = port.get("hostPort")
            if not host_port and pod_spec.get("hostNetwork"):
                host_port = port["containerPort"]
            if host_port:
                address = port.get("hostIP") or "*"
                ports.add(("*" if address in ("0.0.0.0", "::") else address, host_port))
    return ports


def controller_uid(obj: dict, kind: str) -> str:
    for owner in obj["metadata"].get("ownerReferences", []):
        if owner["kind"] == kind and owner.get("controller"):
            return owner["uid"]
    return ""


def pid_in_pods(pid: str, pod_uids: set[str]) -> bool:
    try:
        cgroup = Path(f"/proc/{pid}/cgroup").read_text()
    except OSError:
        return False
    return any(
        f"/pod{uid}/" in cgroup or f"-pod{uid.replace('-', '_')}.slice/" in cgroup
        for uid in pod_uids
    )


def api_is_loopback(url: str) -> bool:
    hostname = urlsplit(url).hostname
    try:
        return ipaddress.ip_address(hostname).is_loopback
    except ValueError:
        return hostname == "localhost"


class AgentEnvCluster:
    def __init__(self, flow):
        self.flow = flow
        self.command = flow.command
        self.config = flow.config
        self.changes = flow.changes

    def kubectl(self, *args: str) -> list[str]:
        return ["kubectl", "--context", self.config.context, *args]

    def get(self, *args: str) -> dict:
        result = self.command(
            self.kubectl("get", *args, "--ignore-not-found", "-o", "json")
        )
        return json.loads(result) if result else {}

    def helm(self, *args: str) -> list[str]:
        return [
            "helm",
            "--kube-context",
            self.config.context,
            "--namespace",
            NAMESPACE,
            *args,
        ]

    def helm_history(self) -> list[dict]:
        history = self.command(self.helm("history", self.config.release, "-o", "json"))
        return json.loads(history)

    def revision(self) -> int:
        return max(int(row["revision"]) for row in self.helm_history())

    @property
    def webhook_name(self) -> str:
        return DEDICATED_WEBHOOK if self.changes.get("helm_created") else WEBHOOK

    @property
    def secret_name(self) -> str:
        return (
            f"{DEDICATED_WEBHOOK}-api-key"
            if self.changes.get("helm_created")
            else SECRET
        )

    def webhook_release(self) -> dict:
        releases = json.loads(
            self.command(
                self.helm(
                    "list",
                    "--all",
                    "--filter",
                    f"^{re.escape(self.config.release)}$",
                    "-o",
                    "json",
                )
            )
        )
        return releases[0] if releases else {}

    def check_webhook_ownership(self, name: str, *, existing_release: bool) -> dict:
        resources = {}
        for kind in ("deployment", "service", "mutatingwebhookconfiguration"):
            args = [] if kind == "mutatingwebhookconfiguration" else ["-n", NAMESPACE]
            resource = self.get(kind, name, *args)
            if resource:
                owner = resource["metadata"].get("annotations", {})
                if not existing_release or (
                    owner.get("meta.helm.sh/release-name"),
                    owner.get("meta.helm.sh/release-namespace"),
                ) != (self.config.release, NAMESPACE):
                    raise CliError(f"{kind}/{name} 已由其他部署管理")
            resources[kind] = resource
        return resources

    def check_webhook_release(self, release: dict) -> tuple[dict, bool]:
        if not release:
            if self.config.release in ("e2b-api", E2B_WEBHOOK_RELEASE):
                raise CliError("AgentENV 需要使用独立的 Helm release 名称")
            resources = self.check_webhook_ownership(
                DEDICATED_WEBHOOK, existing_release=False
            )
            return resources, False
        if release.get("status") != "deployed":
            raise CliError("AgentENV Webhook Helm release 当前不是 deployed")
        if self.config.release == E2B_WEBHOOK_RELEASE:
            raise CliError("AgentENV 需要使用独立的 Helm release 名称")
        resources = self.check_webhook_ownership(
            self.webhook_name, existing_release=True
        )
        if self.config.release == "e2b-api" and (
            not all(resources.values()) or not self.changes.get("runtime_activation")
        ):
            raise CliError(
                "请为 AgentENV 配置独立的 Helm release，保留 e2b-api 供 E2B 使用"
            )
        if resources["deployment"]:
            self.check_api_route(resources["deployment"])
        registration = resources["mutatingwebhookconfiguration"]
        enabled = bool(registration)
        if enabled and self.config.release != "e2b-api":
            # Rollback may keep a release with admission disabled; install enables the dedicated rules.
            enabled = self.check_agentenv_registration(
                registration, allow_disabled=True
            )
        if enabled:
            self.check_webhook_separation(registration)
        return resources, enabled

    def ensure_namespace(self) -> str:
        """Create the verification namespace if missing and record it for uninstall cleanup."""

        if self.get("namespace", self.config.namespace):
            return "已存在"
        self.command(
            self.kubectl("create", "namespace", self.config.namespace),
            timeout=120,
        )
        if not self.get("namespace", self.config.namespace):
            raise CliError(f"创建验收命名空间失败: {self.config.namespace}")
        self.changes["namespace_created"] = self.config.namespace
        return "已创建"

    def preflight(self) -> list[str]:
        version = json.loads(self.command(self.kubectl("version", "-o", "json"))).get(
            "serverVersion", {}
        )
        minor = re.match(r"\d+", version.get("minor", ""))
        if version.get("major") != "1" or minor is None or int(minor[0]) < 30:
            raise CliError(
                "统一 AgentENV Webhook 需要 Kubernetes 1.30 或更高的 1.x 版本"
            )
        node = self.get("node", self.config.node)
        if not any(
            c.get("type") == "Ready" and c.get("status") == "True"
            for c in node.get("status", {}).get("conditions", [])
        ):
            raise CliError("目标 Kubernetes 节点不是 Ready")
        self.ensure_namespace()
        self.check_webhook_release(self.webhook_release())
        self.check_runtime_class()
        self.require_drained()
        system = self.get("namespace", "kube-system")
        identity = [
            system.get("metadata", {}).get("uid"),
            node.get("metadata", {}).get("uid"),
        ]
        if not all(identity):
            raise CliError("无法确认 Kubernetes 集群和节点身份")
        return identity

    def network_allocations(self) -> list[tuple[str, str]]:
        networks = []
        resources = self.command(
            self.kubectl("api-resources", "--api-group=networking.k8s.io", "-o", "name")
        )
        if "servicecidrs.networking.k8s.io" in resources.splitlines():
            for service_range in self.get("servicecidrs.networking.k8s.io").get(
                "items", []
            ):
                name = service_range["metadata"]["name"]
                networks.extend(
                    (cidr, f"Kubernetes ServiceCIDR {name} ({cidr})")
                    for cidr in service_range["spec"].get("cidrs", [])
                )
        for node in self.get("nodes").get("items", []):
            spec = node["spec"]
            cidrs = spec.get("podCIDRs") or [spec.get("podCIDR")]
            name = node["metadata"]["name"]
            networks.extend(
                (cidr, f"Kubernetes 节点 {name} 的 Pod CIDR {cidr}")
                for cidr in cidrs
                if cidr
            )
        for service in self.get("services", "-A").get("items", []):
            spec = service["spec"]
            addresses = spec.get("clusterIPs") or [spec.get("clusterIP")]
            name = f"{service['metadata']['namespace']}/{service['metadata']['name']}"
            networks.extend(
                (address, f"Kubernetes Service {name} 的 ClusterIP {address}")
                for address in addresses
                if address and address != "None"
            )
        return networks

    def check_api_route(self, deployment: dict) -> None:
        if api_is_loopback(self.config.api_url):
            spec = deployment.get("spec", {}).get("template", {}).get("spec", {})
            if (
                spec.get("hostNetwork") is not True
                or spec.get("nodeName") != self.config.node
            ):
                raise CliError(
                    "AgentENV API 使用回环地址时，Webhook 必须采用 hostNetwork 并固定在目标节点"
                )

    def require_drained(self) -> None:
        identity = self.changes.get("cluster_identity")
        if identity:
            system = self.get("namespace", "kube-system")
            node = self.get("node", self.config.node)
            if identity != [
                system.get("metadata", {}).get("uid"),
                node.get("metadata", {}).get("uid"),
            ]:
                raise CliError("当前 Kubernetes 集群或节点与 AgentENV 部署记录不一致")
        pods = self.get(
            "pods", "-A", "--field-selector", f"spec.nodeName={self.config.node}"
        )
        if any(
            pod.get("spec", {}).get("runtimeClassName") == RUNTIME
            for pod in pods.get("items", [])
        ):
            raise CliError("目标节点仍有 AgentENV Pod，请先按原方式排空")

    def wait_node(self) -> None:
        self.command(
            self.kubectl(
                "wait",
                f"node/{self.config.node}",
                "--for=condition=Ready",
                "--timeout=120s",
            ),
            timeout=130,
        )

    def check_runtime_class(self) -> dict:
        existing = self.get("runtimeclass", RUNTIME)
        if existing and existing.get("handler") != RUNTIME:
            raise CliError("现有 RuntimeClass/agentenv 的 handler 不匹配")
        return existing

    def submit(self, manifest: dict, *options: str) -> dict:
        with tempfile.TemporaryDirectory(prefix="kasandbox-agentenv-") as directory:
            path = Path(directory) / "resource.json"
            path.write_text(json.dumps(manifest), encoding="utf-8")
            return json.loads(
                self.command(
                    self.kubectl("create", "-f", str(path), "-o", "json", *options)
                )
            )

    def runtime_class(self) -> None:
        existing = self.check_runtime_class()
        node = self.get("node", self.config.node)
        labels = node["metadata"].get("labels", {})
        selector = existing.get("scheduling", {}).get(
            "nodeSelector", {NODE_LABEL: "true"}
        )
        if any(
            labels.get(name) != value
            for name, value in selector.items()
            if name != NODE_LABEL
        ):
            raise CliError("节点不满足现有 RuntimeClass 的 nodeSelector")
        if NODE_LABEL in selector and selector[NODE_LABEL] != "true":
            raise CliError("现有 RuntimeClass 的 AgentENV 节点标签值不匹配")
        if selector.get(NODE_LABEL) == "true" and labels.get(NODE_LABEL) != "true":
            if NODE_LABEL in labels:
                raise CliError("现有 AgentENV 节点标签有不同值，请先人工确认")
            self.flow.remember("node_label", True)
            self.command(
                self.kubectl(
                    "label",
                    "node",
                    self.config.node,
                    f"{NODE_LABEL}=true",
                    "--resource-version",
                    node["metadata"]["resourceVersion"],
                )
            )
        if not existing:
            created = self.submit(
                {
                    "apiVersion": "node.k8s.io/v1",
                    "kind": "RuntimeClass",
                    "metadata": {"name": RUNTIME},
                    "handler": RUNTIME,
                    "scheduling": {"nodeSelector": {NODE_LABEL: "true"}},
                }
            )
            self.flow.remember("runtimeclass_uid", created["metadata"]["uid"])

    def existing_secret(self) -> dict:
        # Bypass the logging executor: Secret responses contain credentials.
        result = run(
            self.kubectl(
                "get",
                "secret",
                self.secret_name,
                "-n",
                NAMESPACE,
                "--ignore-not-found",
                "-o",
                "json",
            ),
            timeout=30,
        )
        if result.returncode:
            raise CliError("无法检查统一 Webhook 的 AgentENV Secret")
        return json.loads(result.stdout) if result.stdout.strip() else {}

    def rendered_webhook(
        self, args: list[str], *, creating: bool = False
    ) -> tuple[dict, dict]:
        # Helm render may contain Secrets; extract the Deployment in memory only.
        preview = subprocess.run(
            args if creating else [*args, "--dry-run", "-o", "json"],
            capture_output=True,
            text=True,
            timeout=90,
            check=False,
        )
        if preview.returncode:
            raise CliError("AgentENV Webhook Helm 预演失败")
        manifest = (
            preview.stdout if creating else json.loads(preview.stdout).get("manifest")
        )
        if not manifest:
            raise CliError("Helm 预演未生成资源")
        parsed = subprocess.run(
            self.kubectl(
                "-n",
                NAMESPACE,
                "create",
                "--dry-run=client",
                "--validate=false",
                "-f",
                "-",
                "-o",
                "json",
            ),
            input=manifest,
            capture_output=True,
            text=True,
            timeout=30,
            check=False,
        )
        if parsed.returncode:
            raise CliError("无法解析 Helm 预演生成的 Kubernetes 资源")
        decoder = json.JSONDecoder()
        stream = parsed.stdout.lstrip()
        deployments = []
        registrations = []
        while stream:
            obj, end = decoder.raw_decode(stream)
            for resource in obj.get("items", [obj]):
                metadata = resource.get("metadata", {})
                if (
                    resource.get("kind") == "Deployment"
                    and metadata.get("name") == WEBHOOK
                    and metadata.get("namespace", NAMESPACE) == NAMESPACE
                ):
                    deployments.append(resource)
                if (
                    resource.get("kind") == "MutatingWebhookConfiguration"
                    and metadata.get("name") == WEBHOOK
                ):
                    registrations.append(resource)
            stream = stream[end:].lstrip()
        if len(deployments) != 1 or len(registrations) != 1:
            raise CliError("Helm 预演需要生成唯一的 Webhook Deployment 和准入注册")
        return deployments[0], registrations[0]

    def check_webhook_separation(self, registration: dict) -> None:
        if registers_e2b_admission(registration) and self.get(
            "mutatingwebhookconfiguration", E2B_WEBHOOK_RELEASE
        ):
            raise CliError(
                "独立 E2B Webhook 已部署，AgentENV Webhook 需要限定到 AgentENV Pod"
            )

    @staticmethod
    def check_agentenv_registration(
        registration: dict, *, allow_disabled: bool = False
    ) -> bool:
        webhooks = registration.get("webhooks", [])
        if len(webhooks) == 1:
            webhook = webhooks[0]
            rules = [
                {k: v for k, v in rule.items() if k != "scope"}
                for rule in webhook.get("rules", [])
            ]
            expected = re.sub(r"[\s()]", "", RUNTIME_MATCH)
            expressions = [
                c.get("expression", "").strip()
                for c in webhook.get("matchConditions", [])
            ]
            if rules == [POD_CREATE]:
                disabled = "false" in expressions
                if disabled and allow_disabled:
                    return False
                if not disabled and any(
                    re.sub(r"[\s()]", "", expression).replace('"', "'") == expected
                    for expression in expressions
                ):
                    return True
        raise CliError("AgentENV 专用 Webhook 的准入规则必须限定到 AgentENV Pod")

    def check_webhook_ports(self, rendered: dict, name: str = WEBHOOK) -> None:
        self.check_api_route(rendered)
        deployment_spec = rendered["spec"]
        pod_spec = deployment_spec["template"]["spec"]
        ports = tcp_host_ports(pod_spec)
        if not ports or pod_spec.get("nodeName") != self.config.node:
            return
        if deployment_spec.get("replicas", 1) > 1:
            raise CliError("固定在同一节点并使用宿主机端口的 Webhook 只能部署一个副本")

        live = self.get("deployment", name, "-n", NAMESPACE)
        owner = live.get("metadata", {})
        if live and (
            owner.get("annotations", {}).get("meta.helm.sh/release-name")
            != self.config.release
        ):
            raise CliError("统一 Webhook 的 Helm 归属与配置不一致")
        sets = self.get("replicasets", "-n", NAMESPACE)
        owned_sets = {
            rs["metadata"]["uid"]
            for rs in sets.get("items", [])
            if live and controller_uid(rs, "Deployment") == owner["uid"]
        }
        result = run(
            self.kubectl(
                "get",
                "pods",
                "-A",
                "--field-selector",
                f"spec.nodeName={self.config.node}",
                "-o",
                "json",
            ),
            timeout=30,
        )
        if result.returncode:
            raise CliError("无法查询目标节点的 Pod 宿主机端口")
        pods = [
            pod
            for pod in json.loads(result.stdout).get("items", [])
            if pod.get("status", {}).get("phase") not in ("Succeeded", "Failed")
        ]
        strategy = deployment_spec.get("strategy", {})
        for address, port in sorted(ports):
            own_pods = set()
            for pod in pods:
                if not any(
                    other_port == port
                    and (address == other_addr or "*" in (address, other_addr))
                    for other_addr, other_port in tcp_host_ports(pod["spec"])
                ):
                    continue
                metadata = pod["metadata"]
                if (
                    metadata["namespace"] != NAMESPACE
                    or controller_uid(pod, "ReplicaSet") not in owned_sets
                ):
                    raise CliError(
                        f"Webhook 宿主机端口 {address}:{port}/TCP 已由 "
                        f"Pod {metadata['namespace']}/{metadata['name']} 占用"
                    )
                own_pods.add(metadata["uid"])
            for row in tcp_listener_rows(port, address):
                pids = listener_pids(row)
                if not pids or not all(pid_in_pods(pid, own_pods) for pid in pids):
                    raise CliError(
                        f"Webhook 宿主机端口 {address}:{port}/TCP 已被占用: {row}"
                    )
            if (
                own_pods
                and strategy.get("type") != "Recreate"
                and strategy.get("rollingUpdate", {}).get("maxSurge") not in (0, "0%")
            ):
                raise CliError(
                    f"统一 Webhook 新旧 Pod 将争用 {address}:{port}/TCP，"
                    "请为 Deployment 配置 Recreate 或 maxSurge: 0"
                )

    def check_api_health(self) -> None:
        self.command(
            [
                "curl",
                "-fsS",
                "--max-time",
                "10",
                "--noproxy",
                "*",
                "-o",
                "/dev/null",
                "-w",
                "%{http_code}",
                f"{self.config.api_url}/health",
            ],
            timeout=15,
            expected="204",
        )

    def webhook(self, chart: Path, key: bytes) -> None:
        self.check_api_health()
        release = self.webhook_release()
        resources, admission_enabled = self.check_webhook_release(release)
        if not release:
            self.create_webhook(chart, key)
            self.verify_webhook()
            return
        if self.changes.get("helm_created"):
            self.verify_webhook()
            return
        values = run(
            self.helm("get", "values", self.config.release, "-o", "json"), timeout=60
        )
        if values.returncode:
            raise CliError("无法查询现有 Helm release 的 Webhook 配置")
        webhook = (json.loads(values.stdout) or {}).get("webhook", {})
        if webhook.get("agentenvApiURL") not in (None, "", self.config.api_url):
            raise CliError("统一 Webhook 已使用不同的 AgentENV API URL，请先协调")
        needs_upgrade = (
            webhook.get("agentenvApiURL") != self.config.api_url
            or webhook.get("enabled") is not True
            or not all(resources.values())
            or not admission_enabled
            or not self.webhook_ca().get(POD_WEBHOOK)
        )
        upgrade = self.helm(
            "upgrade",
            self.config.release,
            str(chart),
            "--reuse-values",
            "--set",
            "webhook.enabled=true",
            "--set-string",
            f"webhook.agentenvApiURL={self.config.api_url}",
        )
        previous_ca = {}
        target_ca = {}
        if needs_upgrade:
            deployment, registration = self.rendered_webhook(upgrade)
            self.check_webhook_separation(registration)
            if self.config.release != "e2b-api":
                self.check_agentenv_registration(registration)
            self.check_webhook_ports(deployment)
            previous_ca = self.webhook_ca()
            target_ca = self.registration_ca(registration) | {
                name: ca for name, ca in previous_ca.items() if ca
            }
            if not target_ca.get(POD_WEBHOOK):
                target_ca[POD_WEBHOOK] = self.webhook_tls_ca(deployment)
            self.prepare_webhook_image(chart, deployment)
        self.ensure_webhook_secret(key)
        if needs_upgrade:
            previous = self.revision()
            if previous != int(release["revision"]):
                raise CliError("AgentENV Webhook Helm release 已有其他变更，请重试")
            self.flow.remember("webhook_ca", previous_ca)
            self.flow.remember("helm_revision", previous)
            self.command(
                [*upgrade, "--wait", "--timeout", "5m"],
                timeout=330,
            )
            self.apply_webhook_ca(target_ca)
        self.verify_webhook()

    def ensure_webhook_secret(self, key: bytes) -> None:
        secret = self.existing_secret()
        encoded = base64.b64encode(key).decode("ascii")
        if secret:
            if secret.get("data", {}).get("api-key") != encoded:
                raise CliError("统一 Webhook 的 AgentENV Secret 与目标 API Key 不一致")
        else:
            manifest = {
                "apiVersion": "v1",
                "kind": "Secret",
                "metadata": {"name": self.secret_name, "namespace": NAMESPACE},
                "type": "Opaque",
                "data": {"api-key": encoded},
            }
            result = subprocess.run(
                self.kubectl("create", "-f", "-", "-o", "jsonpath={.metadata.uid}"),
                input=json.dumps(manifest),
                capture_output=True,
                text=True,
                timeout=30,
                check=False,
            )
            if result.returncode or not result.stdout.strip():
                raise CliError("创建 AgentENV Webhook Secret 失败")
            self.flow.remember("secret_uid", result.stdout.strip())

    def create_webhook(self, chart: Path, key: bytes) -> None:
        args = self.helm(
            "template",
            self.config.release,
            str(chart),
            "--set",
            "webhook.enabled=true",
            "--set-string",
            f"webhook.agentenvApiURL={self.config.api_url}",
        )
        deployment, _ = self.rendered_webhook(args, creating=True)
        name = DEDICATED_WEBHOOK
        spec = deployment["spec"]
        pod = spec["template"]
        pod_spec = pod["spec"]
        labels = {"app.kubernetes.io/name": name}
        deployment["metadata"] = {
            "name": name,
            "namespace": NAMESPACE,
            "labels": labels,
        }
        spec.update(
            replicas=1, selector={"matchLabels": labels}, strategy={"type": "Recreate"}
        )
        pod.setdefault("metadata", {})["labels"] = labels
        pod_spec["nodeName"] = self.config.node
        pod_spec.pop("serviceAccountName", None)
        pod_spec["automountServiceAccountToken"] = False
        if api_is_loopback(self.config.api_url):
            pod_spec.update(hostNetwork=True, dnsPolicy="ClusterFirstWithHostNet")
        tls_name = f"{name}-tls"
        volumes = [v for v in pod_spec.get("volumes", []) if v.get("name") == "tls"]
        agents = [
            c
            for c in pod_spec.get("containers", [])
            if any(env.get("name") == "AGENTENV_API_URL" for env in c.get("env", []))
        ]
        if (
            len(volumes) != 1
            or len(agents) != 1
            or not any(p.get("name") == "webhook" for p in agents[0].get("ports", []))
        ):
            raise CliError(
                "离线 Helm chart 缺少支持 AgentENV 的 Webhook 容器、端口或 TLS 卷"
            )
        volumes[0]["secret"] = {"secretName": tls_name}
        api_refs = [
            env for env in agents[0]["env"] if env.get("name") == "AGENTENV_API_KEY"
        ]
        if len(api_refs) != 1:
            raise CliError("离线 Helm chart 缺少 AgentENV API Key 的 Secret 引用")
        api_refs[0]["valueFrom"] = {
            "secretKeyRef": {"name": f"{name}-api-key", "key": "api-key"}
        }
        api_refs[0].pop("value", None)
        agents[0]["imagePullPolicy"] = "IfNotPresent"
        self.check_webhook_ports(deployment, name)
        self.prepare_webhook_image(chart, deployment)

        with tempfile.TemporaryDirectory(prefix="agentenv-webhook-") as directory:
            work = Path(directory)
            cert, private_key = work / "tls.crt", work / "tls.key"
            fqdn = f"{name}.{NAMESPACE}.svc"
            self.command(
                [
                    "openssl",
                    "req",
                    "-x509",
                    "-newkey",
                    "rsa:2048",
                    "-nodes",
                    "-days",
                    "365",
                    "-keyout",
                    str(private_key),
                    "-out",
                    str(cert),
                    "-subj",
                    f"/CN={fqdn}",
                    "-addext",
                    f"subjectAltName=DNS:{fqdn},DNS:{fqdn}.cluster.local",
                ],
                timeout=30,
            )
            ca = base64.b64encode(cert.read_bytes()).decode("ascii")
            metadata = {"name": name, "namespace": NAMESPACE}
            manifests = (
                deployment,
                {
                    "apiVersion": "v1",
                    "kind": "Service",
                    "metadata": metadata,
                    "spec": {
                        "selector": labels,
                        "ports": [
                            {"name": "webhook", "port": 443, "targetPort": "webhook"}
                        ],
                    },
                },
                {
                    "apiVersion": "admissionregistration.k8s.io/v1",
                    "kind": "MutatingWebhookConfiguration",
                    "metadata": {"name": name},
                    "webhooks": [
                        {
                            "name": f"pod.{name}.e2b.dev",
                            "admissionReviewVersions": ["v1"],
                            "sideEffects": "None",
                            "failurePolicy": "Fail",
                            "timeoutSeconds": 5,
                            "rules": [POD_CREATE],
                            "matchConditions": [
                                {
                                    "name": "agentenv-runtime",
                                    "expression": RUNTIME_MATCH,
                                }
                            ],
                            "clientConfig": {
                                "service": {**metadata, "path": "/mutate", "port": 443},
                                "caBundle": ca,
                            },
                        }
                    ],
                },
                {
                    "apiVersion": "v1",
                    "kind": "Secret",
                    "metadata": {**metadata, "name": tls_name},
                    "type": "kubernetes.io/tls",
                    "data": {
                        "tls.crt": ca,
                        "tls.key": base64.b64encode(private_key.read_bytes()).decode(
                            "ascii"
                        ),
                    },
                },
            )
            chart_version = bundle_compat_for(self.flow).agentenv_cluster_chart_version
            (work / "Chart.yaml").write_text(
                f"apiVersion: v2\nname: {name}\nversion: {chart_version}\n",
                encoding="utf-8",
            )
            (work / "templates").mkdir()
            (work / "templates/webhook.yaml").write_text(
                '{{ .Files.Get "resources.yaml" }}\n', encoding="utf-8"
            )
            (work / "resources.yaml").write_text(
                "\n---\n".join(map(json.dumps, manifests)), encoding="utf-8"
            )
            if not self.get("namespace", NAMESPACE):
                self.submit(
                    {
                        "apiVersion": "v1",
                        "kind": "Namespace",
                        "metadata": {"name": NAMESPACE},
                    }
                )
            marker = uuid.uuid4().hex
            self.flow.remember("helm_created", marker)
            self.ensure_webhook_secret(key)
            self.command(
                self.helm(
                    "install",
                    self.config.release,
                    str(work),
                    "--set-string",
                    f"installerOwner={marker}",
                    "--atomic",
                    "--timeout",
                    "5m",
                ),
                timeout=330,
            )

    def prepare_webhook_image(self, chart: Path, deployment: dict) -> None:
        webhook_tar = bundle_compat_for(self.flow).agentenv_webhook_image_tar
        flow_bundle = getattr(self.flow, "bundle", None)
        bundle = Path(flow_bundle) if isinstance(flow_bundle, (str, Path)) else chart.parent
        archive = bundle / webhook_tar
        pod_spec = deployment["spec"]["template"]["spec"]
        agents = [
            container
            for container in pod_spec.get("containers", [])
            if any(env.get("name") == "AGENTENV_API_URL" for env in container.get("env", []))
        ]
        if (
            self.config.release == "e2b-api"
            or len(agents) != 1
            or not agents[0].get("image")
            or agents[0].get("imagePullPolicy") not in ("IfNotPresent", "Never")
        ):
            raise CliError("随包导入 Webhook 镜像需要固定到目标节点的专用 Webhook 和本地镜像拉取策略")
        image = agents[0]["image"]
        if archive.is_file():
            if pod_spec.get("nodeName") != self.config.node:
                raise CliError("随包导入 Webhook 镜像需要固定到目标节点的专用 Webhook 和本地镜像拉取策略")
            self.flow.host.load_webhook_image(archive, image)
            return
        # Missing tar: auto-tag from an existing webhook image; fail fast to avoid ImagePullBackOff.
        images = self.flow.host.containerd_images()
        if image in images:
            return
        candidates = self.flow.host.webhook_image_candidates(images, image)
        if not candidates:
            raise CliError(
                f"缺少 Webhook 镜像归档 {archive}，且 containerd 中没有可补 tag 的 "
                f"webhook 镜像（需要 {image}）；请重新获取离线包或先导入镜像"
            )
        self.flow.host.tag_containerd_image(candidates[0], image)

    def webhook_ca(self) -> dict[str, str]:
        return self.registration_ca(
            self.get("mutatingwebhookconfiguration", self.webhook_name)
        )

    @staticmethod
    def registration_ca(registration: dict) -> dict[str, str]:
        return {
            w["name"]: w["clientConfig"].get("caBundle", "")
            for w in registration.get("webhooks", [])
        }

    def webhook_tls_ca(self, deployment: dict) -> str:
        volumes = deployment["spec"]["template"]["spec"].get("volumes", [])
        names = [
            volume["secret"]["secretName"]
            for volume in volumes
            if volume.get("name") == "tls"
            and volume.get("secret", {}).get("secretName")
        ]
        if len(names) == 1:
            result = run(
                self.kubectl("get", "secret", names[0], "-n", NAMESPACE, "-o", "json"),
                timeout=30,
            )
            if result.returncode == 0:
                data = json.loads(result.stdout).get("data", {})
                if ca := data.get("ca.crt") or data.get("tls.crt"):
                    return ca
        raise CliError("已有 Webhook 的 CA 缺失，无法从部署引用的 TLS Secret 恢复")

    def cleanup_webhook_leftovers(self) -> list[tuple[str, str]]:
        """Clean up unified Webhooks left by failed or unrecorded installs."""

        notes: list[tuple[str, str]] = []
        releases = run(self.helm("list", "-A", "-o", "json"), timeout=30)
        try:
            items = json.loads(releases.stdout or "[]")
        except json.JSONDecodeError:
            items = []
        for item in items if isinstance(items, list) else []:
            if not isinstance(item, dict) or item.get("name") != self.config.release:
                continue
            namespace = item.get("namespace") or NAMESPACE
            self.command(self.helm("uninstall", self.config.release, "-n", namespace), timeout=300)
            notes.append(("Helm 发布", f"{self.config.release}，已清理"))

        registrations = self.get("mutatingwebhookconfigurations")
        for registration in registrations.get("items", []):
            name = registration.get("metadata", {}).get("name", "")
            if not name.startswith("e2b-webhook"):
                continue
            services = [
                webhook.get("clientConfig", {}).get("service")
                for webhook in registration.get("webhooks", [])
            ]
            if any(
                service
                and service.get("name")
                and self.get("service", service["name"], "-n", service.get("namespace", NAMESPACE))
                for service in services
            ):
                continue  # backend Service remains: registration belongs to another product
            self.command(
                self.kubectl("delete", "mutatingwebhookconfiguration", name),
                timeout=120,
            )
            notes.append(("Webhook 注册", f"{name}，无后端，已清理"))
        return notes

    def restore_webhook_ca(self) -> None:
        self.apply_webhook_ca(self.changes["webhook_ca"])

    def apply_webhook_ca(self, ca: dict[str, str]) -> None:
        if not any(ca.values()):
            return
        registration = self.get("mutatingwebhookconfiguration", self.webhook_name)
        if not registration:
            raise CliError("统一 Webhook 注册项已消失")
        changes = [
            {
                "op": "test",
                "path": "/metadata/resourceVersion",
                "value": registration["metadata"]["resourceVersion"],
            }
        ]
        for i, rule in enumerate(registration.get("webhooks", [])):
            old = ca.get(rule["name"])
            if old and not rule["clientConfig"].get("caBundle"):
                changes.append(
                    {
                        "op": "add",
                        "path": f"/webhooks/{i}/clientConfig/caBundle",
                        "value": old,
                    }
                )
        if len(changes) > 1:
            self.command(
                self.kubectl(
                    "patch",
                    "mutatingwebhookconfiguration",
                    self.webhook_name,
                    "--type=json",
                    "-p",
                    json.dumps(changes),
                )
            )

    def verify_webhook(self) -> None:
        resources = self.check_webhook_ownership(
            self.webhook_name, existing_release=True
        )
        self.check_api_route(resources["deployment"])
        self.command(
            self.kubectl(
                "rollout",
                "status",
                f"deployment/{self.webhook_name}",
                "-n",
                NAMESPACE,
                "--timeout=180s",
            ),
            timeout=190,
        )
        if not resources["service"]:
            raise CliError("统一 Webhook Service 不存在")
        registration = resources["mutatingwebhookconfiguration"]
        if self.config.release != "e2b-api":
            self.check_agentenv_registration(registration)
        hook_name = (
            f"pod.{DEDICATED_WEBHOOK}.e2b.dev"
            if self.changes.get("helm_created")
            else POD_WEBHOOK
        )
        rules = [w for w in registration.get("webhooks", []) if w["name"] == hook_name]
        if not any(
            w["clientConfig"].get("caBundle")
            and any(
                "agentenv" in c.get("expression", "")
                for c in w.get("matchConditions", [])
            )
            for w in rules
        ):
            raise CliError("统一 Webhook 缺少 AgentENV 准入规则或 CA")

    def probe(self, template: str, endpoint: str, state_file: Path, key: bytes) -> None:
        pod_name = f"agentenv-probe-{uuid.uuid4().hex[:12]}"
        manifest = {
            "apiVersion": "v1",
            "kind": "Pod",
            "metadata": {
                "name": pod_name,
                "namespace": self.config.namespace,
                "annotations": {"sandbox.cri/template": template},
            },
            "spec": {
                "nodeName": self.config.node,
                "runtimeClassName": RUNTIME,
                "restartPolicy": "Never",
                "terminationGracePeriodSeconds": 5,
                "containers": [
                    {
                        "name": "app",
                        "image": "agentenv.dev/app:v1",
                        "imagePullPolicy": "Never",
                    }
                ],
            },
        }
        dry = self.submit(manifest, "--dry-run=server")
        if dry["metadata"]["annotations"].get("sandbox.cri/template") != template:
            raise CliError("准入改写了现有 AgentENV 模板注解")
        # Use a separate Pod name to prove the missing template reaches the AgentENV Provider.
        missing_pod = f"agentenv-miss-{uuid.uuid4().hex[:12]}"
        manifest["metadata"]["name"] = missing_pod
        manifest["metadata"]["annotations"]["sandbox.cri/template"] = (
            f"missing-{uuid.uuid4().hex}"
        )
        failed = subprocess.run(
            self.kubectl("create", "--dry-run=server", "-f", "-"),
            input=json.dumps(manifest),
            capture_output=True,
            text=True,
            timeout=30,
            check=False,
        )
        if failed.returncode == 0:
            if not self.template_miss_logged(missing_pod):
                raise CliError("未找到 AgentENV Webhook 查询无效模板的日志")
        elif not all(
            text in failed.stderr.lower()
            for text in ("webhook", "denied the request", "agentenv", "template")
        ):
            raise CliError("无效模板 dry-run 未得到 AgentENV Webhook 的预期结果")
        manifest["metadata"]["name"] = pod_name
        manifest["metadata"]["annotations"]["sandbox.cri/template"] = template
        uid = None
        failure = None
        try:
            pod = self.submit(manifest)
            uid = pod["metadata"]["uid"]
            self.command(
                self.kubectl(
                    "wait",
                    "-n",
                    self.config.namespace,
                    f"pod/{pod_name}",
                    "--for=condition=Ready",
                    "--timeout=180s",
                ),
                timeout=190,
            )
            cri = ["crictl", "--runtime-endpoint", endpoint]
            status = json.loads(self.command([*cri, "inspectp", "-o", "json", uid]))
            if status.get("status", {}).get("state") != "SANDBOX_READY":
                raise CliError("CRI Sandbox 未进入 READY")
            pod_status = self.get("pod", pod_name, "-n", self.config.namespace)[
                "status"
            ]
            cid = pod_status["containerStatuses"][0]["containerID"].split("://", 1)[-1]
            container = json.loads(self.command([*cri, "inspect", "-o", "json", cid]))
            log_path = Path(container.get("status", {}).get("logPath") or "")
            if log_path.parent != Path(
                "/var/log/agentenv/containers"
            ) or not log_path.name.endswith(".log"):
                raise CliError("AgentENV 容器没有返回预期的绝对日志路径")
            state = json.loads(state_file.read_text(encoding="utf-8"))
            pods = state.get("agentenv", {}).get("pods", {}).get("pods", [])
            native = next(
                (
                    p["native_sandbox_id"]
                    for p in pods
                    if p.get("cri_sandbox_id") == uid
                ),
                "",
            )
            if not native:
                raise CliError("无法通过 Pod UID 查到 AgentENV 原生 Sandbox ID")
            self.sdk_probe(
                native, key, self.flow.record.get("sdk_python", sys.executable)
            )
        except (Exception, KeyboardInterrupt) as exc:
            failure = exc
            if isinstance(exc, Exception):
                diagnostic = self.probe_failure(pod_name, uid, endpoint)
                if diagnostic:
                    failure = CliError(f"{exc}\n{diagnostic}")
                    raise failure from exc
            raise
        finally:
            try:
                # A timed-out create may still have created this uniquely named Pod.
                if not uid:
                    orphan = self.get("pod", pod_name, "-n", self.config.namespace)
                    uid = orphan.get("metadata", {}).get("uid")
                if uid:
                    self.command(
                        self.kubectl(
                            "delete",
                            "pod",
                            pod_name,
                            "-n",
                            self.config.namespace,
                            "--ignore-not-found",
                            "--wait=true",
                            "--timeout=120s",
                        ),
                        timeout=130,
                    )
                    self.wait_removed(endpoint, uid)
            except Exception as exc:
                if failure is None:
                    raise
                self.flow.runner.log(f"清理测试 Pod {pod_name}", str(exc))

    def probe_failure(self, pod_name: str, uid: str | None, endpoint: str) -> str:
        """Preserve this verification Pod's warning events and Sandbox state before deleting it."""
        latest = ""
        selector = (
            f"involvedObject.uid={uid}" if uid else f"involvedObject.name={pod_name}"
        )
        try:
            events = self.get(
                "events",
                "-n",
                self.config.namespace,
                "--field-selector",
                f"{selector},type=Warning",
            )
            for event in sorted(
                events.get("items", []),
                key=lambda e: (
                    e.get("lastTimestamp")
                    or e.get("eventTime")
                    or e.get("metadata", {}).get("creationTimestamp", "")
                ),
            )[-5:]:
                latest = f"{event.get('reason', 'Warning')}: {event.get('message', '')}"
                self.flow.runner.log(f"测试 Pod {pod_name}", latest)
        except (CliError, OSError, ValueError, subprocess.TimeoutExpired) as exc:
            self.flow.runner.log(f"查询测试 Pod {pod_name} 事件", str(exc))
        if uid:
            try:
                result = run(
                    [
                        "crictl",
                        "--runtime-endpoint",
                        endpoint,
                        "inspectp",
                        "-o",
                        "json",
                        uid,
                    ],
                    timeout=8,
                )
                detail = (
                    result.stdout.strip()
                    if result.returncode
                    else json.loads(result.stdout)
                    .get("status", {})
                    .get("state", "状态未知")
                )
                self.flow.runner.log(f"测试 CRI Sandbox {uid}", detail)
            except (OSError, ValueError, subprocess.TimeoutExpired) as exc:
                self.flow.runner.log(f"查询测试 CRI Sandbox {uid}", str(exc))
        return latest

    def template_miss_logged(self, pod_name: str) -> bool:
        deployment = self.get("deployment", self.webhook_name, "-n", NAMESPACE)
        labels = deployment.get("spec", {}).get("selector", {}).get("matchLabels", {})
        if not labels:
            return False
        selector = ",".join(f"{key}={value}" for key, value in sorted(labels.items()))
        # Match only this probe's 404 so unrelated logs stay out of the install log.
        logs = run(
            self.kubectl(
                "logs", "-n", NAMESPACE, "-l", selector, "--since=90s", "--tail=200"
            ),
            timeout=25,
        )
        marker = f"provider agentenv failed to resolve Pod {self.config.namespace}/{pod_name}: template API returned HTTP 404"
        return logs.returncode == 0 and any(
            marker in line for line in logs.stdout.splitlines()
        )

    def wait_removed(self, endpoint: str, uid: str) -> None:
        deadline = time.monotonic() + PROBE_CLEANUP_TIMEOUT
        while True:
            cri_present = bool(
                self.command(
                    [
                        "crictl",
                        "--runtime-endpoint",
                        endpoint,
                        "pods",
                        "-q",
                        "--id",
                        uid,
                    ],
                    timeout=15,
                )
            )
            if not cri_present:
                remaining = json.loads(
                    self.flow.host.with_credentials(
                        ["aenv", "list", "--output", "json"], timeout=15
                    )
                )
                if isinstance(remaining, list) and not remaining:
                    self.flow.host.health(runtime=True)
                    return
            budget = deadline - time.monotonic()
            if budget <= 0:
                break
            time.sleep(min(PROBE_CLEANUP_POLL, budget))
        if cri_present:
            raise CliError(
                f"测试 Pod 已删除，{PROBE_CLEANUP_TIMEOUT} 秒内 kubelet/mux "
                f"未移除 CRI Sandbox 记录 {uid}"
            )
        raise CliError(
            f"CRI Sandbox 记录 {uid} 已移除，"
            f"{PROBE_CLEANUP_TIMEOUT} 秒内未确认 AgentENV 原生 Sandbox 已排空"
        )

    @staticmethod
    def sdk_probe(native: str, key: bytes, python: str) -> None:
        script = """import sys
from e2b import Sandbox

value = sys.stdin.read()
sandbox = Sandbox.connect(sys.argv[1], api_key=value,
    api_url='http://127.0.0.1:8000', sandbox_url='http://127.0.0.1:8000/proxy',
    headers={'E2b-Sandbox-Id': sys.argv[1], 'E2b-Sandbox-Port': '49983'}, request_timeout=30)
assert sandbox.commands.run('printf agentenv-ok', timeout=30).stdout == 'agentenv-ok'
"""
        env = {
            k: v
            for k, v in os.environ.items()
            if k.lower() not in ("http_proxy", "https_proxy", "all_proxy")
        }
        result = subprocess.run(
            [python, "-c", script, native],
            input=key.decode("ascii"),
            capture_output=True,
            text=True,
            env=env,
            timeout=70,
            check=False,
        )
        if result.returncode:
            raise CliError(
                "SDK 验收命令执行失败，请检查 AgentENV proxy 和 Sandbox 日志"
            )

    def restore_webhook(self) -> None:
        created = self.changes.get("helm_created")
        if created and (release := self.webhook_release()):
            values = run(
                self.helm("get", "values", self.config.release, "-o", "json"),
                timeout=60,
            )
            if (
                values.returncode
                or (json.loads(values.stdout) or {}).get("installerOwner") != created
                or int(release["revision"]) != 1
            ):
                raise CliError(
                    "AgentENV Webhook Helm release 已有其他变更，请人工核对后再回退"
                )
            self.check_webhook_ownership(self.webhook_name, existing_release=True)
            self.command(
                self.helm(
                    "uninstall", self.config.release, "--wait", "--timeout", "5m"
                ),
                timeout=330,
            )
        previous = self.changes.get("helm_revision")
        if previous is not None:
            latest = max(self.helm_history(), key=lambda row: int(row["revision"]))
            revision = int(latest["revision"])
            if revision == previous + 1:
                self.command(
                    self.helm(
                        "rollback",
                        self.config.release,
                        str(previous),
                        "--wait",
                        "--timeout",
                        "5m",
                    ),
                    timeout=330,
                )
                self.restore_webhook_ca()
            elif (
                revision == previous + 2
                and latest.get("status") == "deployed"
                and latest.get("description") == f"Rollback to {previous}"
            ):
                # Helm already rolled back and the record may be unpersisted; still check CA and Secret.
                self.restore_webhook_ca()
            elif revision != previous:
                raise CliError("Helm release 已有其他变更，请人工核对 AgentENV 配置")
            self.flow.forget("helm_revision")
            self.flow.forget("webhook_ca")
        secret = self.existing_secret() if self.changes.get("secret_uid") else {}
        if (
            secret.get("metadata", {}).get("uid") == self.changes.get("secret_uid")
            and secret
        ):
            self.command(
                self.kubectl("delete", "secret", self.secret_name, "-n", NAMESPACE)
            )
        self.flow.forget("secret_uid")
        if created:
            self.flow.forget("helm_created")

    def check_restore(self) -> None:
        if (
            self.changes.get("runtimeclass_uid")
            or self.changes.get("helm_revision") is not None
            or self.changes.get("helm_created")
        ):
            other_nodes = self.get("nodes", "-l", f"{NODE_LABEL}=true").get("items", [])
            if any(n["metadata"]["name"] != self.config.node for n in other_nodes):
                raise CliError("其他节点仍在使用共享 AgentENV 配置，请先协调")
            pods = self.get("pods", "-A").get("items", [])
            if any(p.get("spec", {}).get("runtimeClassName") == RUNTIME for p in pods):
                raise CliError("集群仍有 AgentENV Pod，请先排空再移除 RuntimeClass")

    def restore_runtime_class(self) -> None:
        if self.changes.get("runtimeclass_uid"):
            existing = self.get("runtimeclass", RUNTIME)
            if (
                existing.get("metadata", {}).get("uid")
                == self.changes["runtimeclass_uid"]
            ):
                self.command(self.kubectl("delete", "runtimeclass", RUNTIME))
            self.flow.forget("runtimeclass_uid")
        if self.changes.get("node_label"):
            node = self.get("node", self.config.node)
            if node.get("metadata", {}).get("labels", {}).get(NODE_LABEL) == "true":
                self.command(
                    self.kubectl(
                        "label",
                        "node",
                        self.config.node,
                        f"{NODE_LABEL}-",
                        "--resource-version",
                        node["metadata"]["resourceVersion"],
                    )
                )
            self.flow.forget("node_label")
