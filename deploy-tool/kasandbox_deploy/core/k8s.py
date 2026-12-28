"""Kubernetes queries used by preflight, products and the dashboard."""

from __future__ import annotations

import shutil
import socket
from typing import Sequence

from .env import local_addresses
from .errors import CliError
from .exec import run_json
from .paths import AGENTENV_WEBHOOK_NAME

# False = not queried yet, None = cluster unavailable, tuple = cached snapshot.
K8S_DATA_CACHE: tuple[list[dict[str, str]], list[dict[str, str]]] | None | bool = False


def k8s_json(args: Sequence[str], timeout: float = 15, *, check: bool = False) -> dict:
    """Run ``kubectl ... -o json`` and return the decoded object.

    stderr is kept separate so a warning line cannot corrupt the payload; an
    unparsable payload raises :class:`CliError` (with the raw output) instead of
    being silently treated as "not installed".  Callers that need a failed
    status to be fatal pass ``check=True``; optional lookups keep treating an
    empty response as ``{}``.
    """

    try:
        payload = run_json(["kubectl", *args, "-o", "json"], timeout=timeout, check=check)
    except OSError as exc:
        raise CliError(f"无法运行 kubectl: {exc}") from exc
    return payload if isinstance(payload, dict) else {}


def foreign_e2b_webhook(name: str = "e2b-webhook") -> tuple[str, list[dict]]:
    """Look up same-named webhook objects and tell Helm releases from legacy resources."""

    objects = []
    for kind in ("service", "deployment", "mutatingwebhookconfiguration"):
        args = ["kubectl", "get", kind, name, "--ignore-not-found", "-o", "json"]
        if kind != "mutatingwebhookconfiguration":
            args.extend(["-n", "e2b"])
        try:
            payload = run_json(args, timeout=15, check=True)
        except CliError as exc:
            raise CliError(f"无法核对 {name} 的 {kind} 归属\n{exc}") from exc
        objects.append(payload if isinstance(payload, dict) else {})
    annotations = [obj.get("metadata", {}).get("annotations", {}) for obj in objects]
    owners = [metadata.get("meta.helm.sh/release-name", "") for metadata in annotations]
    if name == AGENTENV_WEBHOOK_NAME:
        return (next((owner for owner in owners if owner), name) if any(objects) else ""), objects
    foreign = {owner for owner in owners if owner and owner != "e2b-api"}
    if not foreign:
        return "", objects
    if (
        len(foreign) != 1
        or any(owner not in foreign for owner in owners)
        or any(metadata.get("meta.helm.sh/release-namespace") != "e2b" for metadata in annotations)
    ):
        raise CliError("e2b-webhook 的 Service、Deployment 和准入注册归属不一致")
    return owners[0], objects


def registers_e2b_admission(registration: dict) -> bool:
    pod_index = "batch-sandbox.sandbox.opensandbox.io/pod-index"
    for webhook in registration.get("webhooks", []):
        if any("batchsandboxes" in rule.get("resources", []) for rule in webhook.get("rules", [])):
            return True
        if any(pod_index in rule.get("expression", "") for rule in webhook.get("matchConditions", [])):
            return True
        if any(
            selector.get("key") == pod_index
            for selector in webhook.get("objectSelector", {}).get("matchExpressions", [])
        ):
            return True
    return False


def local_k8s_node() -> dict[str, str]:
    payload = k8s_json(["get", "nodes"], check=True)
    candidates: list[dict[str, str]] = []
    addresses = local_addresses()
    hostname = socket.gethostname()
    for item in payload.get("items", []):
        metadata = item.get("metadata", {})
        status = item.get("status", {})
        ready = "Unknown"
        for condition in status.get("conditions", []):
            if condition.get("type") == "Ready":
                ready = "Ready" if condition.get("status") == "True" else "NotReady"
        address = ""
        for item_address in status.get("addresses", []):
            if item_address.get("type") == "InternalIP":
                address = item_address.get("address", "")
        node = {
            "name": metadata.get("name", ""),
            "address": address,
            "ready": ready,
        }
        if not node["name"]:
            continue
        if node["name"] == hostname or node["address"] in addresses:
            return node
        candidates.append(node)
    if len(candidates) == 1:
        return candidates[0]
    raise CliError("无法从 Kubernetes 集群确定当前节点，请检查 hostname 与节点 InternalIP")


def k8s_data() -> tuple[list[dict[str, str]], list[dict[str, str]]] | None:
    global K8S_DATA_CACHE
    if K8S_DATA_CACHE is not False:
        return K8S_DATA_CACHE
    if not shutil.which("kubectl"):
        K8S_DATA_CACHE = None
        return None
    try:
        payload = k8s_json(["get", "nodes"], timeout=6, check=True)
    except CliError:
        K8S_DATA_CACHE = None
        return None
    if not payload:
        K8S_DATA_CACHE = None
        return None

    nodes: list[dict[str, str]] = []
    for item in payload.get("items", []):
        metadata = item.get("metadata", {})
        status = item.get("status", {})
        ready = "Unknown"
        for condition in status.get("conditions", []):
            if condition.get("type") == "Ready":
                ready = "Ready" if condition.get("status") == "True" else "NotReady"
        address = "?"
        for item_address in status.get("addresses", []):
            if item_address.get("type") == "InternalIP":
                address = item_address.get("address", "?")
        version = status.get("nodeInfo", {}).get("kubeletVersion", "?")
        spec = item.get("spec", {})
        nodes.append(
            {
                "name": metadata.get("name", "unknown"),
                "version": version,
                "ready": ready,
                "address": address,
                "os": status.get("nodeInfo", {}).get("osImage", "unknown"),
                "kernel": status.get("nodeInfo", {}).get("kernelVersion", "unknown"),
                "arch": status.get("nodeInfo", {}).get("architecture", "unknown"),
                "runtime": status.get("nodeInfo", {}).get("containerRuntimeVersion", "unknown"),
                "unschedulable": "true" if spec.get("unschedulable", False) else "false",
            }
        )

    pods: list[dict[str, str]] = []
    try:
        pod_payload = k8s_json(["get", "pods", "-A"], timeout=8)
    except CliError:
        pod_payload = {"items": []}
    if pod_payload:
        for item in pod_payload.get("items", []):
            metadata = item.get("metadata", {})
            spec = item.get("spec", {})
            status = item.get("status", {})
            labels = metadata.get("labels", {}) or {}
            owners = metadata.get("ownerReferences", []) or []
            container_statuses = status.get("containerStatuses", [])
            total = len(container_statuses)
            ready_count = sum(1 for container in container_statuses if container.get("ready"))
            restarts = sum(int(container.get("restartCount", 0)) for container in container_statuses)
            waiting_reasons = [
                container.get("state", {}).get("waiting", {}).get("reason", "")
                for container in container_statuses
                if container.get("state", {}).get("waiting")
            ]
            pods.append(
                {
                    "namespace": metadata.get("namespace", "default"),
                    "name": metadata.get("name", "unknown"),
                    "group": (
                        labels.get("app.kubernetes.io/name")
                        or labels.get("app")
                        or labels.get("k8s-app")
                        or labels.get("component")
                        or (owners[0].get("name") if owners else "")
                        or metadata.get("name", "unknown")
                    ),
                    "node": spec.get("nodeName", ""),
                    "ready": f"{ready_count}/{total}",
                    "status": status.get("phase", "Unknown"),
                    "reason": status.get("reason", "") or next((reason for reason in waiting_reasons if reason), ""),
                    "ip": status.get("podIP", "-"),
                    "restarts": str(restarts),
                }
            )
    pods.sort(key=lambda item: (item["namespace"], item["name"]))
    K8S_DATA_CACHE = (nodes, pods)
    return K8S_DATA_CACHE


def reset_k8s_cache() -> None:
    global K8S_DATA_CACHE
    K8S_DATA_CACHE = False
