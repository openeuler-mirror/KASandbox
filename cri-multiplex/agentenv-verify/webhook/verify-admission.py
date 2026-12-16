#!/usr/bin/env python3
"""用 Kubernetes 服务端 dry-run 验证统一 Webhook 的 AgentENV Pod 准入。"""
import argparse
import json
import subprocess
import uuid


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--namespace", required=True)
    parser.add_argument("--alias", required=True)
    parser.add_argument("--template-id", required=True)
    args = parser.parse_args()

    prefix = "agentenv-admission-" + uuid.uuid4().hex[:10]
    for case, template, error in (
        ("alias", args.alias, None),
        ("native-id", args.template_id, None),
        ("missing-template", None, "sandbox.cri/template"),
        ("unknown-template", prefix, "template API returned HTTP 404"),
    ):
        annotations = {"sandbox.cri/template": template} if template is not None else {}
        pod = {
            "apiVersion": "v1",
            "kind": "Pod",
            "metadata": {
                "namespace": args.namespace,
                "name": f"{prefix}-{case}",
                "annotations": annotations,
            },
            "spec": {
                "runtimeClassName": "agentenv",
                "containers": [{"name": "test", "image": "agentenv.dev/app:v1"}],
            },
        }
        result = subprocess.run(
            ["kubectl", "create", "--dry-run=server", "-f", "-", "-o", "json"],
            input=json.dumps(pod), text=True, capture_output=True, timeout=30,
        )
        if error:
            if result.returncode == 0 or "denied the request" not in result.stderr or error not in result.stderr:
                raise RuntimeError(f"{case}: 预期准入拒绝，实际退出码 {result.returncode}: {result.stderr.strip()}")
            print(f"PASS {case}: 准入拒绝")
            continue
        if result.returncode:
            raise RuntimeError(f"{case}: 准入失败: {result.stderr.strip()}")
        admitted = json.loads(result.stdout)
        if admitted["spec"]["runtimeClassName"] != "agentenv":
            raise RuntimeError(f"{case}: runtimeClassName 发生变化")
        actual = admitted["metadata"].get("annotations", {})
        if actual.get("sandbox.cri/template") != template:
            raise RuntimeError(f"{case}: 模板注解发生变化")
        resources = admitted["spec"]["containers"][0].get("resources", {})
        if not all(resources.get(group, {}).get(key) for group in ("requests", "limits") for key in ("cpu", "memory")):
            raise RuntimeError(f"{case}: Webhook 未补齐 CPU 和内存")
        print(f"PASS {case}")


if __name__ == "__main__":
    main()
