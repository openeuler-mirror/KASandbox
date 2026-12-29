from __future__ import annotations

import json
import unittest
from subprocess import CompletedProcess
from unittest.mock import MagicMock

from kasandbox_deploy.core.errors import CliError
from kasandbox_deploy.engine.ingress_admission import relocate_ingress_admission_port


class _FakeRunner:
    def __init__(self, deployment: dict | None, service: dict | None):
        self.deployment = deployment
        self.service = service
        self.calls: list[list[str]] = []

    def run(self, args, **kwargs):
        self.calls.append(list(args))
        if args[:3] == ["kubectl", "get", "deployment"]:
            if self.deployment is None:
                return CompletedProcess(
                    args,
                    1,
                    'Error from server (NotFound): deployments.apps "ingress-nginx-controller" not found',
                    "",
                )
            return CompletedProcess(args, 0, json.dumps(self.deployment), "")
        if args[:3] == ["kubectl", "get", "service"]:
            if self.service is None:
                return CompletedProcess(
                    args,
                    1,
                    'Error from server (NotFound): services "ingress-nginx-controller-admission" not found',
                    "",
                )
            return CompletedProcess(args, 0, json.dumps(self.service), "")
        if args[:3] == ["kubectl", "patch", "deployment"]:
            return CompletedProcess(args, 0, "deployment.apps/ingress-nginx-controller patched", "")
        if args[:3] == ["kubectl", "patch", "service"]:
            return CompletedProcess(args, 0, "service patched", "")
        if args[:3] == ["kubectl", "rollout", "status"]:
            return CompletedProcess(args, 0, "successfully rolled out", "")
        return CompletedProcess(args, 0, "", "")


def _deployment(port: int = 8443) -> dict:
    return {
        "spec": {
            "template": {
                "spec": {
                    "containers": [
                        {
                            "args": [
                                "/nginx-ingress-controller",
                                f"--validating-webhook=:{port}",
                            ],
                            "ports": [
                                {"name": "http", "containerPort": 80},
                                {"name": "https", "containerPort": 443},
                                {"name": "webhook", "containerPort": port},
                            ],
                        }
                    ]
                }
            }
        }
    }


def _service(target_port="webhook") -> dict:
    return {"spec": {"ports": [{"name": "https-webhook", "port": 443, "targetPort": target_port}]}}


class IngressAdmissionTests(unittest.TestCase):
    def test_moves_admission_port_and_waits_for_rollout(self) -> None:
        runner = _FakeRunner(_deployment(), _service())
        note = relocate_ingress_admission_port(runner)
        self.assertEqual(note, "admission 8443 → 9443")
        patches = [call for call in runner.calls if call[:3] == ["kubectl", "patch", "deployment"]]
        self.assertEqual(len(patches), 1)
        ops = json.loads(patches[0][patches[0].index("-p") + 1])
        self.assertIn(
            {"op": "replace", "path": "/spec/template/spec/containers/0/args/1", "value": "--validating-webhook=:9443"},
            ops,
        )
        self.assertIn(
            {"op": "replace", "path": "/spec/template/spec/containers/0/ports/2/containerPort", "value": 9443},
            ops,
        )
        self.assertTrue(any(call[:3] == ["kubectl", "rollout", "status"] for call in runner.calls))

    def test_already_on_target_port_is_noop(self) -> None:
        runner = _FakeRunner(_deployment(9443), _service())
        self.assertIsNone(relocate_ingress_admission_port(runner))
        self.assertFalse(any(call[:2] == ["kubectl", "patch"] for call in runner.calls))

    def test_missing_ingress_is_noop(self) -> None:
        runner = _FakeRunner(None, None)
        self.assertIsNone(relocate_ingress_admission_port(runner))

    def test_numeric_service_target_port_is_patched(self) -> None:
        runner = _FakeRunner(_deployment(), _service(8443))
        relocate_ingress_admission_port(runner)
        patches = [call for call in runner.calls if call[:3] == ["kubectl", "patch", "service"]]
        self.assertEqual(len(patches), 1)
        ops = json.loads(patches[0][patches[0].index("-p") + 1])
        self.assertEqual(ops, [{"op": "replace", "path": "/spec/ports/0/targetPort", "value": 9443}])

    def test_reentrant_service_target_port_is_patched_after_deployment(self) -> None:
        runner = _FakeRunner(_deployment(9443), _service(8443))
        note = relocate_ingress_admission_port(runner)
        self.assertEqual(note, "admission 9443 → 9443")
        self.assertFalse(
            any(call[:3] == ["kubectl", "patch", "deployment"] for call in runner.calls)
        )
        patches = [call for call in runner.calls if call[:3] == ["kubectl", "patch", "service"]]
        self.assertEqual(len(patches), 1)
        ops = json.loads(patches[0][patches[0].index("-p") + 1])
        self.assertEqual(
            ops, [{"op": "replace", "path": "/spec/ports/0/targetPort", "value": 9443}]
        )

    def test_query_failure_is_not_treated_as_missing(self) -> None:
        runner = _FakeRunner(_deployment(), _service())
        original = runner.run

        def failing(args, **kwargs):
            if args[:3] == ["kubectl", "get", "deployment"]:
                return CompletedProcess(args, 1, "connection refused", "")
            return original(args, **kwargs)

        runner.run = failing
        with self.assertRaisesRegex(CliError, "查询 ingress-nginx deployment"):
            relocate_ingress_admission_port(runner)

    def test_rollout_failure_is_reported(self) -> None:
        runner = _FakeRunner(_deployment(), _service())
        original = runner.run

        def fake_run(args, **kwargs):
            if args[:3] == ["kubectl", "rollout", "status"]:
                return CompletedProcess(args, 1, "timed out", "")
            return original(args, **kwargs)

        runner.run = fake_run
        with self.assertRaisesRegex(Exception, "未在 admission 端口调整后就绪"):
            relocate_ingress_admission_port(runner)


if __name__ == "__main__":
    unittest.main()
