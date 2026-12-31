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


def _is_not_found(result) -> bool:
    text = (result.stdout or "").lower()
    return "notfound" in text or "not found" in text


def _result_tail(result) -> str:
    lines = (result.stdout or "").strip().splitlines()
    return (lines[-1] if lines else "无输出")[:200]


def _get_resource_json(
    runner: CommandRunner | None,
    resource: str,
    name: str,
) -> dict | None:
    """Return the resource object; return ``None`` only when kubectl says NotFound."""

    try:
        fetched = _kubectl(
            runner,
            ["get", resource, name, "-n", INGRESS_NAMESPACE, "-o", "json"],
            timeout=20,
        )
    except (OSError, subprocess.TimeoutExpired) as exc:
        raise CliError(f"查询 ingress-nginx {resource}/{name} 失败: {exc}") from exc
    if fetched.returncode != 0:
        if _is_not_found(fetched):
            return None
        raise CliError(
            f"查询 ingress-nginx {resource}/{name} 失败: {_result_tail(fetched)}"
        )
    text = (fetched.stdout or "").strip()
    if not text:
        raise CliError(f"查询 ingress-nginx {resource}/{name} 失败: 无输出")
    try:
        payload = json.loads(text)
    except (json.JSONDecodeError, TypeError) as exc:
        raise CliError(f"解析 ingress-nginx {resource}/{name} 失败: {exc}") from exc
    if not isinstance(payload, dict):
        raise CliError(f"解析 ingress-nginx {resource}/{name} 失败: 返回内容不是 JSON 对象")
    return payload


def _deployment_admission_ops(
    deployment: dict,
    port: int,
) -> tuple[list[dict], set[int]]:
    """Build JSON-patch ops that move the controller's admission port to ``port``."""

    containers = (
        deployment.get("spec", {})
        .get("template", {})
        .get("spec", {})
        .get("containers", [])
        or []
    )
    ops: list[dict] = []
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
                ops.append(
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
                ops.append(
                    {
                        "op": "replace",
                        "path": f"/spec/template/spec/containers/{ci}/ports/{pi}/containerPort",
                        "value": port,
                    }
                )
    return ops, current_ports


def _service_target_port_ops(service: dict, port: int) -> list[dict]:
    """Return ops for numeric ``targetPort`` values that still differ from ``port``."""

    ops: list[dict] = []
    for pi, item in enumerate(service.get("spec", {}).get("ports", []) or []):
        target = item.get("targetPort")
        # A named targetPort is resolved by Kubernetes; leave it alone.
        if isinstance(target, int) and target != port:
            ops.append({"op": "replace", "path": f"/spec/ports/{pi}/targetPort", "value": port})
    return ops


def relocate_ingress_admission_port(
    runner: CommandRunner | None = None,
    *,
    port: int = INGRESS_ADMISSION_PORT,
) -> str | None:
    """Move ingress-nginx admission to ``port``, waiting for the rollout; return a note or ``None``."""

    deployment = _get_resource_json(runner, "deployment", INGRESS_DEPLOYMENT)
    if deployment is None:
        return None
    deployment_ops, current_ports = _deployment_admission_ops(deployment, port)
    if not current_ports:
        # No admission webhook configured.
        return None

    service = _get_resource_json(runner, "service", INGRESS_ADMISSION_SERVICE)
    service_ops = _service_target_port_ops(service, port) if service is not None else []
    if not deployment_ops and not service_ops:
        return None

    if deployment_ops:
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
        raise CliError(
            f"ingress-nginx 控制器未在 admission 端口调整后就绪: {_result_tail(rollout)}"
        )
    old = ", ".join(str(item) for item in sorted(current_ports))
    return f"admission {old} → {port}"
