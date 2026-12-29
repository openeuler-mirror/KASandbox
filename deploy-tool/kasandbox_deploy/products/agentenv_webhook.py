"""Helm Webhook release lifecycle for AgentENV."""

from __future__ import annotations

import base64
import json
import tempfile
import uuid
from pathlib import Path

from ..core.bundle_compat import bundle_compat_for
from ..core.errors import CliError
from ..core.exec import run
from ..core.paths import AGENTENV_WEBHOOK_NAME as DEDICATED_WEBHOOK
from .agentenv_support import (
    NAMESPACE,
    NODE_LABEL,
    POD_CREATE,
    POD_WEBHOOK,
    RUNTIME,
    RUNTIME_MATCH,
    api_is_loopback,
)


class WebhookRelease:
    """Owns the Helm release workflow; cluster supplies kubectl/Helm helpers."""

    def __init__(self, cluster):
        self.cluster = cluster

    def webhook(self, chart: Path, key: bytes) -> None:
        self.cluster.check_api_health()
        release = self.cluster.webhook_release()
        resources, admission_enabled = self.cluster.check_webhook_release(release)
        if not release:
            self.cluster.create_webhook(chart, key)
            self.cluster.verify_webhook()
            return
        if self.cluster.changes.get("helm_created"):
            self.cluster.verify_webhook()
            return
        values = self.cluster.run(
            self.cluster.helm("get", "values", self.cluster.config.release, "-o", "json"), timeout=60
        )
        if values.returncode:
            raise CliError("无法查询现有 Helm release 的 Webhook 配置")
        webhook = (json.loads(values.stdout) or {}).get("webhook", {})
        if webhook.get("agentenvApiURL") not in (None, "", self.cluster.config.api_url):
            raise CliError("统一 Webhook 已使用不同的 AgentENV API URL，请先协调")
        needs_upgrade = (
            webhook.get("agentenvApiURL") != self.cluster.config.api_url
            or webhook.get("enabled") is not True
            or not all(resources.values())
            or not admission_enabled
            or not self.cluster.webhook_ca().get(POD_WEBHOOK)
        )
        upgrade = self.cluster.helm(
            "upgrade",
            self.cluster.config.release,
            str(chart),
            "--reuse-values",
            "--set",
            "webhook.enabled=true",
            "--set-string",
            f"webhook.agentenvApiURL={self.cluster.config.api_url}",
        )
        previous_ca = {}
        target_ca = {}
        if needs_upgrade:
            deployment, registration = self.cluster.rendered_webhook(upgrade)
            self.cluster.check_webhook_separation(registration)
            if self.cluster.config.release != "e2b-api":
                self.cluster.check_agentenv_registration(registration)
            self.cluster.check_webhook_ports(deployment)
            previous_ca = self.cluster.webhook_ca()
            target_ca = self.cluster.registration_ca(registration) | {
                name: ca for name, ca in previous_ca.items() if ca
            }
            if not target_ca.get(POD_WEBHOOK):
                target_ca[POD_WEBHOOK] = self.cluster.webhook_tls_ca(deployment)
            self.cluster.prepare_webhook_image(chart, deployment)
        self.cluster.ensure_webhook_secret(key)
        if needs_upgrade:
            previous = self.cluster.revision()
            if previous != int(release["revision"]):
                raise CliError("AgentENV Webhook Helm release 已有其他变更，请重试")
            self.cluster.ledger.remember("webhook_ca", previous_ca)
            self.cluster.ledger.remember("helm_revision", previous)
            self.cluster.command(
                [*upgrade, "--wait", "--timeout", "5m"],
                timeout=330,
            )
            self.cluster.apply_webhook_ca(target_ca)
        self.cluster.verify_webhook()

    def _dedicated_deployment(self, chart: Path):
        args = self.cluster.helm(
            "template",
            self.cluster.config.release,
            str(chart),
            "--set",
            "webhook.enabled=true",
            "--set-string",
            f"webhook.agentenvApiURL={self.cluster.config.api_url}",
        )
        deployment, _ = self.cluster.rendered_webhook(args, creating=True)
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
        pod_spec["nodeName"] = self.cluster.config.node
        pod_spec.pop("serviceAccountName", None)
        pod_spec["automountServiceAccountToken"] = False
        if api_is_loopback(self.cluster.config.api_url):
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
        self.cluster.check_webhook_ports(deployment, name)
        self.cluster.prepare_webhook_image(chart, deployment)
        return deployment, name, labels, tls_name

    def _create_webhook_cert(self, work: Path, name: str):
        cert, private_key = work / "tls.crt", work / "tls.key"
        fqdn = f"{name}.{NAMESPACE}.svc"
        self.cluster.command(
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
        return private_key, ca

    def _webhook_manifests(
        self,
        deployment: dict,
        name: str,
        labels: dict,
        tls_name: str,
        ca: str,
        private_key: Path,
    ) -> tuple:
        metadata = {"name": name, "namespace": NAMESPACE}
        return (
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
                    "tls.key": base64.b64encode(private_key.read_bytes()).decode("ascii"),
                },
            },
        )

    def _write_webhook_chart(self, work: Path, name: str, manifests: tuple) -> None:
        chart_version = bundle_compat_for(self.cluster).agentenv_cluster_chart_version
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

    def _install_created_release(self, work: Path, key: bytes) -> None:
        if not self.cluster.get("namespace", NAMESPACE):
            self.cluster.submit(
                {
                    "apiVersion": "v1",
                    "kind": "Namespace",
                    "metadata": {"name": NAMESPACE},
                }
            )
        marker = uuid.uuid4().hex
        self.cluster.ledger.remember("helm_created", marker)
        self.cluster.ensure_webhook_secret(key)
        self.cluster.command(
            self.cluster.helm(
                "install",
                self.cluster.config.release,
                str(work),
                "--set-string",
                f"installerOwner={marker}",
                "--atomic",
                "--timeout",
                "5m",
            ),
            timeout=330,
        )

    def create_webhook(self, chart: Path, key: bytes) -> None:
        deployment, name, labels, tls_name = self._dedicated_deployment(chart)
        with tempfile.TemporaryDirectory(prefix="agentenv-webhook-") as directory:
            work = Path(directory)
            private_key, ca = self._create_webhook_cert(work, name)
            manifests = self._webhook_manifests(
                deployment, name, labels, tls_name, ca, private_key
            )
            self._write_webhook_chart(work, name, manifests)
            self._install_created_release(work, key)

    def verify_webhook(self) -> None:
        resources = self.cluster.check_webhook_ownership(
            self.cluster.webhook_name, existing_release=True
        )
        self.cluster.check_api_route(resources["deployment"])
        self.cluster.command(
            self.cluster.kubectl(
                "rollout",
                "status",
                f"deployment/{self.cluster.webhook_name}",
                "-n",
                NAMESPACE,
                "--timeout=180s",
            ),
            timeout=190,
        )
        if not resources["service"]:
            raise CliError("统一 Webhook Service 不存在")
        registration = resources["mutatingwebhookconfiguration"]
        if self.cluster.config.release != "e2b-api":
            self.cluster.check_agentenv_registration(registration)
        hook_name = (
            f"pod.{DEDICATED_WEBHOOK}.e2b.dev"
            if self.cluster.changes.get("helm_created")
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

    def restore_webhook(self) -> None:
        created = self.cluster.changes.get("helm_created")
        if created and (release := self.cluster.webhook_release()):
            values = self.cluster.run(
                self.cluster.helm("get", "values", self.cluster.config.release, "-o", "json"),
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
            self.cluster.check_webhook_ownership(self.cluster.webhook_name, existing_release=True)
            self.cluster.command(
                self.cluster.helm(
                    "uninstall", self.cluster.config.release, "--wait", "--timeout", "5m"
                ),
                timeout=330,
            )
        previous = self.cluster.changes.get("helm_revision")
        if previous is not None:
            latest = max(self.cluster.helm_history(), key=lambda row: int(row["revision"]))
            revision = int(latest["revision"])
            if revision == previous + 1:
                self.cluster.command(
                    self.cluster.helm(
                        "rollback",
                        self.cluster.config.release,
                        str(previous),
                        "--wait",
                        "--timeout",
                        "5m",
                    ),
                    timeout=330,
                )
                self.cluster.restore_webhook_ca()
            elif (
                revision == previous + 2
                and latest.get("status") == "deployed"
                and latest.get("description") == f"Rollback to {previous}"
            ):
                # Helm already rolled back and the record may be unpersisted; still check CA and Secret.
                self.cluster.restore_webhook_ca()
            elif revision != previous:
                raise CliError("Helm release 已有其他变更，请人工核对 AgentENV 配置")
            self.cluster.ledger.forget("helm_revision")
            self.cluster.ledger.forget("webhook_ca")
        secret = self.cluster.existing_secret() if self.cluster.changes.get("secret_uid") else {}
        if (
            secret.get("metadata", {}).get("uid") == self.cluster.changes.get("secret_uid")
            and secret
        ):
            self.cluster.command(
                self.cluster.kubectl("delete", "secret", self.cluster.secret_name, "-n", NAMESPACE)
            )
        self.cluster.ledger.forget("secret_uid")
        if created:
            self.cluster.ledger.forget("helm_created")

    def check_restore(self) -> None:
        if (
            self.cluster.changes.get("runtimeclass_uid")
            or self.cluster.changes.get("helm_revision") is not None
            or self.cluster.changes.get("helm_created")
        ):
            other_nodes = self.cluster.get("nodes", "-l", f"{NODE_LABEL}=true").get("items", [])
            if any(n["metadata"]["name"] != self.cluster.config.node for n in other_nodes):
                raise CliError("其他节点仍在使用共享 AgentENV 配置，请先协调")
            pods = self.cluster.get("pods", "-A").get("items", [])
            if any(p.get("spec", {}).get("runtimeClassName") == RUNTIME for p in pods):
                raise CliError("集群仍有 AgentENV Pod，请先排空再移除 RuntimeClass")
