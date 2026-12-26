"""Relocate ingress-nginx's admission webhook port away from Cube egress."""

from __future__ import annotations

import json
import subprocess

from ..core.errors import CliError
from ..core.exec import CommandRunner, run

INGRESS_NAMESPACE = "ingress-nginx"
INGRESS_DEPLOYMENT = "ingress-nginx-controller"
INGRESS_ADMISSION_SERVICE = "ingress-nginx-controller-admission"
#: Default admission port; avoids Cube egress on 8443.
INGRESS_ADMISSION_PORT = 9443


def _kubectl(
    runner: CommandRunner | None,
    args: list[str],
    *,
    timeout: int = 30,
    check: bool = False,
):
    if runner is not None:
        return runner.run(["kubectl", *args], timeout=timeout, check=check)
    return run(["kubectl", *args], timeout=timeout, check=check)


def _patch_json(
    runner: CommandRunner | None,
    resource: str,
    name: str,
    ops: list[dict],
) -> None:
    result = _kubectl(
        runner,
        [
            "patch",
            resource,
            name,
            "-n",
            INGRESS_NAMESPACE,
            "--type=json",
            "-p",
            json.dumps(ops),
        ],
        timeout=60,
    )
    if result.returncode != 0:
        detail = (result.stdout or "").strip().splitlines()
        tail = detail[-1] if detail else "无输出"
        raise CliError(
            f"调整 ingress-nginx admission 端口失败（{resource}/{name}）: {tail[:200]}"
        )


def relocate_ingress_admission_port(
    runner: CommandRunner | None = None,
    *,
    port: int = INGRESS_ADMISSION_PORT,
) -> str | None:
    """Move ingress-nginx admission to ``port``, waiting for the rollout; return a note or ``None``."""

    try:
        fetched = _kubectl(
            runner,
            ["get", "deployment", INGRESS_DEPLOYMENT, "-n", INGRESS_NAMESPACE, "-o", "json"],
            timeout=20,
        )
    except (OSError, subprocess.TimeoutExpired):
        return None
    if fetched.returncode != 0 or not (fetched.stdout or "").strip():
        return None
    try:
        deployment = json.loads(fetched.stdout)
    except (json.JSONDecodeError, TypeError):
        return None
    containers = (
        deployment.get("spec", {})
        .get("template", {})
        .get("spec", {})
        .get("containers", [])
        or []
    )
    deployment_ops: list[dict] = []
    current_ports: set[int] = set()
    for ci, container in enumerate(containers):
        args = container.get("args") or []
        for ai, value in enumerate(args):
            if not isinstance(value, str) or not value.startswith("--validating-webhook="):
                continue
            address = value.split("=", 1)[1]
            raw_port = address.rsplit(":", 1)[-1]
            try:
                current_ports.add(int(raw_port))
            except ValueError:
                continue
            if raw_port != str(port):
                deployment_ops.append(
                    {
                        "op": "replace",
                        "path": f"/spec/template/spec/containers/{ci}/args/{ai}",
                        "value": f"--validating-webhook=:{port}",
                    }
                )
        for pi, item in enumerate(container.get("ports") or []):
            container_port = item.get("containerPort")
            if item.get("name") != "webhook" and container_port not in current_ports:
                continue
            if container_port != port:
                deployment_ops.append(
                    {
                        "op": "replace",
                        "path": (
                            f"/spec/template/spec/containers/{ci}/ports/{pi}/containerPort"
                        ),
                        "value": port,
                    }
                )
    if not current_ports:
        # No admission webhook configured.
        return None
    if not deployment_ops:
        return None

    service_ops: list[dict] = []
    try:
        service = _kubectl(
            runner,
            [
                "get",
                "service",
                INGRESS_ADMISSION_SERVICE,
                "-n",
                INGRESS_NAMESPACE,
                "-o",
                "json",
            ],
            timeout=20,
        )
    except (OSError, subprocess.TimeoutExpired):
        service = None
    if service is not None and service.returncode == 0 and (service.stdout or "").strip():
        try:
            service_payload = json.loads(service.stdout)
        except (json.JSONDecodeError, TypeError):
            service_payload = {}
        for pi, item in enumerate(
            service_payload.get("spec", {}).get("ports", []) or []
        ):
            target = item.get("targetPort")
            if isinstance(target, int) and target in current_ports and target != port:
                service_ops.append(
                    {"op": "replace", "path": f"/spec/ports/{pi}/targetPort", "value": port}
                )

    _patch_json(runner, "deployment", INGRESS_DEPLOYMENT, deployment_ops)
    if service_ops:
        _patch_json(runner, "service", INGRESS_ADMISSION_SERVICE, service_ops)
    rollout = _kubectl(
        runner,
        [
            "rollout",
            "status",
            f"deployment/{INGRESS_DEPLOYMENT}",
            "-n",
            INGRESS_NAMESPACE,
            "--timeout=180s",
        ],
        timeout=200,
    )
    if rollout.returncode != 0:
        detail = (rollout.stdout or "").strip().splitlines()
        tail = detail[-1] if detail else "无输出"
        raise CliError(f"ingress-nginx 控制器未在 admission 端口调整后就绪: {tail[:200]}")
    old = ", ".join(str(item) for item in sorted(current_ports))
    return f"admission {old} → {port}"
