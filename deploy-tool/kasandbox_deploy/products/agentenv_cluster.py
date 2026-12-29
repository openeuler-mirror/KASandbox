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
from .agentenv_support import (
    NAMESPACE,
    NODE_LABEL,
    POD_CREATE,
    POD_WEBHOOK,
    PROBE_CLEANUP_POLL,
    PROBE_CLEANUP_TIMEOUT,
    RUNTIME,
    RUNTIME_MATCH,
    SECRET,
    WEBHOOK,
    ChangeLedger,
    api_is_loopback,
    redacted_tail,
)
from .agentenv_probe import PodProbe
from .agentenv_webhook import WebhookRelease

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


class AgentEnvCluster:
    def __init__(
        self,
        flow=None,
        *,
        ledger: ChangeLedger | None = None,
        runner=None,
        config=None,
        command=None,
        bundle=None,
        record=None,
        host=None,
        compat=None,
    ):
        if flow is not None:
            ledger = ledger or ChangeLedger(
                flow.changes,
                getattr(flow, "save", None),
                on_remember=getattr(flow, "remember", None),
                on_forget=getattr(flow, "forget", None),
            )
            runner = runner or getattr(flow, "runner", None)
            config = config if config is not None else getattr(flow, "config", None)
            command = command or getattr(flow, "command", None)
            bundle = bundle if bundle is not None else getattr(flow, "bundle", None)
            record = record if record is not None else getattr(flow, "record", None)
            host = host if host is not None else getattr(flow, "host", None)
            compat = compat if compat is not None else getattr(flow, "compat", None)
        self.ledger = ledger if ledger is not None else ChangeLedger({})
        self.changes = self.ledger.data
        self.command = command
        self.config = config
        self.runner = runner
        self.bundle = bundle
        self.record = record if record is not None else {}
        self.host = host
        if compat is not None:
            self.compat = compat
        self.pod_probe = PodProbe(
            self,
            runtime=RUNTIME,
            namespace=NAMESPACE,
            cleanup_timeout=PROBE_CLEANUP_TIMEOUT,
            cleanup_poll=PROBE_CLEANUP_POLL,
        )
        self.webhooks = WebhookRelease(self)

    def __getattr__(self, name: str):
        """Expose service helpers (webhooks/pod_probe) without wrapper boilerplate."""

        if name.startswith("__"):
            raise AttributeError(name)
        for key in ("webhooks", "pod_probe"):
            service = self.__dict__.get(key)
            if service is not None and hasattr(service, name):
                return getattr(service, name)
        raise AttributeError(name)

    def run(self, *args, **kwargs):
        """Module-level run helper kept as a method for existing test patches."""

        return run(*args, **kwargs)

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
            self.ledger.remember("node_label", True)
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
            self.ledger.remember("runtimeclass_uid", created["metadata"]["uid"])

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
            raise CliError(
                f"无法检查统一 Webhook 的 AgentENV Secret: {redacted_tail(result)}"
            )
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
            raise CliError(
                f"AgentENV Webhook Helm 预演失败: {redacted_tail(preview)}"
            )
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
            raise CliError(
                f"无法解析 Helm 预演生成的 Kubernetes 资源: {redacted_tail(parsed)}"
            )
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
                raise CliError(
                    f"创建 AgentENV Webhook Secret 失败: {redacted_tail(result, (encoded,))}"
                )
            self.ledger.remember("secret_uid", result.stdout.strip())



    def prepare_webhook_image(self, chart: Path, deployment: dict) -> None:
        webhook_tar = bundle_compat_for(self).agentenv_webhook_image_tar
        flow_bundle = self.bundle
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
            self.host.load_webhook_image(archive, image)
            return
        # Missing tar: auto-tag from an existing webhook image; fail fast to avoid ImagePullBackOff.
        images = self.host.containerd_images()
        if image in images:
            return
        candidates = self.host.webhook_image_candidates(images, image)
        if not candidates:
            raise CliError(
                f"缺少 Webhook 镜像归档 {archive}，且 containerd 中没有可补 tag 的 "
                f"webhook 镜像（需要 {image}）；请重新获取离线包或先导入镜像"
            )
        if len(candidates) != 1:
            raise CliError(
                f"缺少 Webhook 镜像归档 {archive}，containerd 中有多个同名候选无法确定来源: "
                + ", ".join(candidates)
            )
        if not self.host.containerd_image_is_arm64(candidates[0]):
            raise CliError(
                f"Webhook 镜像候选 {candidates[0]} 缺少 linux/arm64 平台，无法补 tag: {image}"
            )
        self.host.tag_containerd_image(candidates[0], image)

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
        # Only uninstalls created by this installer are removed by restore_webhook()
        # after verifying installerOwner; never uninstall a same-named user release here.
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







    @staticmethod





    def restore_runtime_class(self) -> None:
        if self.changes.get("runtimeclass_uid"):
            existing = self.get("runtimeclass", RUNTIME)
            if (
                existing.get("metadata", {}).get("uid")
                == self.changes["runtimeclass_uid"]
            ):
                self.command(self.kubectl("delete", "runtimeclass", RUNTIME))
            self.ledger.forget("runtimeclass_uid")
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
            self.ledger.forget("node_label")
