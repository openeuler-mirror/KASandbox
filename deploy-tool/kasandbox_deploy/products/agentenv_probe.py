"""Pod lifecycle verification for AgentENV."""

from __future__ import annotations

import json
import os
import subprocess
import sys
import time
import uuid
from pathlib import Path

from ..core.errors import CliError
from ..core.exec import run
from .agentenv_support import redacted_tail


class PodProbe:
    """Creates, inspects and removes the verification Pod; never touches install state."""

    def __init__(
        self,
        cluster,
        *,
        runtime: str,
        namespace: str,
        cleanup_timeout: int,
        cleanup_poll: int,
    ):
        self.cluster = cluster
        self.runtime = runtime
        self.namespace = namespace
        self.cleanup_timeout = cleanup_timeout
        self.cleanup_poll = cleanup_poll

    def _probe_manifest(self, pod_name: str, template: str) -> dict:
        return {
            "apiVersion": "v1",
            "kind": "Pod",
            "metadata": {
                "name": pod_name,
                "namespace": self.cluster.config.namespace,
                "annotations": {"sandbox.cri/template": template},
            },
            "spec": {
                "nodeName": self.cluster.config.node,
                "runtimeClassName": self.runtime,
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

    def _check_missing_template(self, manifest: dict, template: str) -> None:
        # Use a separate Pod name to prove the missing template reaches the AgentENV Provider.
        missing_pod = f"agentenv-miss-{uuid.uuid4().hex[:12]}"
        manifest["metadata"]["name"] = missing_pod
        manifest["metadata"]["annotations"]["sandbox.cri/template"] = (
            f"missing-{uuid.uuid4().hex}"
        )
        failed = subprocess.run(
            self.cluster.kubectl("create", "--dry-run=server", "-f", "-"),
            input=json.dumps(manifest),
            capture_output=True,
            text=True,
            timeout=30,
            check=False,
        )
        if failed.returncode == 0:
            if not self.cluster.template_miss_logged(missing_pod):
                raise CliError("未找到 AgentENV Webhook 查询无效模板的日志")
        elif not all(
            text in failed.stderr.lower()
            for text in ("webhook", "denied the request", "agentenv", "template")
        ):
            raise CliError("无效模板 dry-run 未得到 AgentENV Webhook 的预期结果")

    def _wait_for_probe_pod(
        self, pod_name: str, uid: str, endpoint: str, state_file: Path, key: bytes
    ) -> None:
        self.cluster.command(
            self.cluster.kubectl(
                "wait",
                "-n",
                self.cluster.config.namespace,
                f"pod/{pod_name}",
                "--for=condition=Ready",
                "--timeout=180s",
            ),
            timeout=190,
        )
        cri = ["crictl", "--runtime-endpoint", endpoint]
        status = json.loads(
            self.cluster.command([*cri, "inspectp", "-o", "json", uid])
        )
        if status.get("status", {}).get("state") != "SANDBOX_READY":
            raise CliError("CRI Sandbox 未进入 READY")
        pod_status = self.cluster.get(
            "pod", pod_name, "-n", self.cluster.config.namespace
        )["status"]
        cid = pod_status["containerStatuses"][0]["containerID"].split("://", 1)[-1]
        container = json.loads(
            self.cluster.command([*cri, "inspect", "-o", "json", cid])
        )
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
        self.cluster.sdk_probe(
            native, key, self.cluster.record.get("sdk_python", sys.executable)
        )

    def _cleanup_probe_pod(
        self, pod_name: str, uid: str | None, endpoint: str, failure: BaseException | None
    ) -> None:
        try:
            # A timed-out create may still have created this uniquely named Pod.
            if not uid:
                orphan = self.cluster.get(
                    "pod", pod_name, "-n", self.cluster.config.namespace
                )
                uid = orphan.get("metadata", {}).get("uid")
            if uid:
                self.cluster.command(
                    self.cluster.kubectl(
                        "delete",
                        "pod",
                        pod_name,
                        "-n",
                        self.cluster.config.namespace,
                        "--ignore-not-found",
                        "--wait=true",
                        "--timeout=120s",
                    ),
                    timeout=130,
                )
                self.cluster.wait_removed(endpoint, uid)
        except Exception as exc:
            if failure is None:
                raise
            self.cluster.runner.log(f"清理测试 Pod {pod_name}", str(exc))

    def probe(self, template: str, endpoint: str, state_file: Path, key: bytes) -> None:
        pod_name = f"agentenv-probe-{uuid.uuid4().hex[:12]}"
        manifest = self._probe_manifest(pod_name, template)
        dry = self.cluster.submit(manifest, "--dry-run=server")
        if dry["metadata"]["annotations"].get("sandbox.cri/template") != template:
            raise CliError("准入改写了现有 AgentENV 模板注解")
        self._check_missing_template(manifest, template)
        manifest["metadata"]["name"] = pod_name
        manifest["metadata"]["annotations"]["sandbox.cri/template"] = template
        uid = None
        failure = None
        try:
            pod = self.cluster.submit(manifest)
            uid = pod["metadata"]["uid"]
            self._wait_for_probe_pod(pod_name, uid, endpoint, state_file, key)
        except (Exception, KeyboardInterrupt) as exc:
            failure = exc
            if isinstance(exc, Exception):
                diagnostic = self.cluster.probe_failure(pod_name, uid, endpoint)
                if diagnostic:
                    failure = CliError(f"{exc}\n{diagnostic}")
                    raise failure from exc
            raise
        finally:
            self._cleanup_probe_pod(pod_name, uid, endpoint, failure)

    def probe_failure(self, pod_name: str, uid: str | None, endpoint: str) -> str:
        """Preserve this verification Pod's warning events and Sandbox state before deleting it."""
        latest = ""
        selector = (
            f"involvedObject.uid={uid}" if uid else f"involvedObject.name={pod_name}"
        )
        try:
            events = self.cluster.get(
                "events",
                "-n",
                self.cluster.config.namespace,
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
                self.cluster.runner.log(f"测试 Pod {pod_name}", latest)
        except (CliError, OSError, ValueError, subprocess.TimeoutExpired) as exc:
            self.cluster.runner.log(f"查询测试 Pod {pod_name} 事件", str(exc))
        if uid:
            try:
                result = self.cluster.run(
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
                self.cluster.runner.log(f"测试 CRI Sandbox {uid}", detail)
            except (OSError, ValueError, subprocess.TimeoutExpired) as exc:
                self.cluster.runner.log(f"查询测试 CRI Sandbox {uid}", str(exc))
        return latest

    def template_miss_logged(self, pod_name: str) -> bool:
        deployment = self.cluster.get("deployment", self.cluster.webhook_name, "-n", self.namespace)
        labels = deployment.get("spec", {}).get("selector", {}).get("matchLabels", {})
        if not labels:
            return False
        selector = ",".join(f"{key}={value}" for key, value in sorted(labels.items()))
        # Match only this probe's 404 so unrelated logs stay out of the install log.
        logs = self.cluster.run(
            self.cluster.kubectl(
                "logs", "-n", self.namespace, "-l", selector, "--since=90s", "--tail=200"
            ),
            timeout=25,
        )
        marker = f"provider agentenv failed to resolve Pod {self.cluster.config.namespace}/{pod_name}: template API returned HTTP 404"
        return logs.returncode == 0 and any(
            marker in line for line in logs.stdout.splitlines()
        )

    def wait_removed(self, endpoint: str, uid: str) -> None:
        deadline = time.monotonic() + self.cleanup_timeout
        while True:
            cri_present = bool(
                self.cluster.command(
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
                    self.cluster.host.with_credentials(
                        ["aenv", "list", "--output", "json"], timeout=15
                    )
                )
                if isinstance(remaining, list) and not remaining:
                    self.cluster.host.health(runtime=True)
                    return
            budget = deadline - time.monotonic()
            if budget <= 0:
                break
            time.sleep(min(self.cleanup_poll, budget))
        if cri_present:
            raise CliError(
                f"测试 Pod 已删除，{self.cleanup_timeout} 秒内 kubelet/mux "
                f"未移除 CRI Sandbox 记录 {uid}"
            )
        raise CliError(
            f"CRI Sandbox 记录 {uid} 已移除，"
            f"{self.cleanup_timeout} 秒内未确认 AgentENV 原生 Sandbox 已排空"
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
                "SDK 验收命令执行失败，请检查 AgentENV proxy 和 Sandbox 日志: "
                + redacted_tail(result, (key.decode("ascii", "ignore"),))
            )
