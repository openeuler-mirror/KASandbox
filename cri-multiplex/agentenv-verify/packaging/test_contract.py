"""九接口契约检查器回归：拒绝漂移和新增用户字段，保留 team_id。"""
import copy
import tempfile
import unittest
from pathlib import Path

import yaml

from check_agentenv_contract import check
from agentenv_contract import DEFAULT_TEAM_QUERIES, SNAPSHOT_POSTS, check_user_fields, expand


def e2b_contract():
    sandbox = "/internal/sandboxes/{sandboxID}"
    routes = {
        sandbox + "/pause-snapshot": {"post": {}},
        sandbox + "/snapshot-templates": {"post": {}},
        sandbox + "/last-snapshot": {"get": {}},
        sandbox + "/snapshot-state": {"get": {}},
        sandbox + "/snapshot": {"delete": {}},
        "/internal/builds/{buildID}/status": {"post": {}},
        "/internal/snapshot-templates/{snapshotID}": {"delete": {}},
        "/internal/snapshots/{snapshotID}/resolve": {"get": {}},
        "/internal/templates/{templateID}": {"delete": {}},
    }
    snapshot_body = {
        "required": True,
        "content": {"application/json": {"schema": {
            "type": "object",
            "required": ["operation_id", "team_id", "base_template_id"],
            "properties": {
                "operation_id": {"type": "string"},
                "team_id": {"type": "string", "format": "uuid"},
                "base_template_id": {"type": "string"},
            },
        }}},
    }
    for path in (sandbox + "/pause-snapshot", sandbox + "/snapshot-templates"):
        routes[path]["post"] = {
            "parameters": [{"name": "sandboxID", "in": "path", "required": True}],
            "requestBody": copy.deepcopy(snapshot_body),
        }
    for method, path in (("delete", "/internal/snapshot-templates/{snapshotID}"),
                         ("get", "/internal/snapshots/{snapshotID}/resolve"),
                         ("delete", "/internal/templates/{templateID}")):
        routes[path][method]["parameters"] = [{"name": "team_id", "in": "query", "required": True}]
    return {"paths": routes}


class ContractTests(unittest.TestCase):
    def test_user_fields_rejected(self):
        for name in ("user", "user_id", "userId", "username", "user_name"):
            with self.subTest(name=name), self.assertRaises(ValueError):
                check_user_fields({"properties": {"nested": {"properties": {name: {"type": "string"}}}}})
            with self.subTest(parameter=name), self.assertRaises(ValueError):
                check_user_fields({"in": "query", "name": name})

    def test_team_and_metadata_allowed(self):
        check_user_fields({"properties": {"team_id": {"type": "string"}, "metadata": {"type": "object"}}})

    def test_required_drift_detected(self):
        document = e2b_contract()
        changed = copy.deepcopy(document)
        operation = changed["paths"]["/internal/templates/{templateID}"]["delete"]
        next(p for p in operation["parameters"] if p.get("name") == "team_id")["required"] = False
        with tempfile.TemporaryDirectory() as directory:
            first, second = Path(directory) / "a.yaml", Path(directory) / "b.yaml"
            first.write_text(yaml.safe_dump(document), encoding="utf-8")
            second.write_text(yaml.safe_dump(document), encoding="utf-8")
            self.assertEqual(len(check(first, second, legacy=True)["routes"]), 9)
            second.write_text(yaml.safe_dump(changed), encoding="utf-8")
            with self.assertRaisesRegex(ValueError, "请求契约不一致"):
                check(first, second, legacy=True)

    def test_snapshot_contract_accepts_agentenv_metadata_and_rejects_drift(self):
        e2b = e2b_contract()
        agent = copy.deepcopy(e2b)
        fields = ("operation_id", "team_id")
        for method, path in SNAPSHOT_POSTS:
            operation = agent["paths"][path][method]
            body = expand(agent, operation["requestBody"])
            schema = body["content"]["application/json"]["schema"]
            schema["required"] = list(fields)
            schema["properties"] = {field: schema["properties"][field] for field in fields}
            operation["requestBody"] = body
        for method, path in DEFAULT_TEAM_QUERIES:
            parameters = agent["paths"][path][method]["parameters"]
            next(param for param in parameters if param.get("name") == "team_id")["required"] = False

        with tempfile.TemporaryDirectory() as directory:
            first = Path(directory) / "agentenv.yaml"
            spec = Path(directory) / "e2b.yaml"
            spec.write_text(yaml.safe_dump(e2b), encoding="utf-8")
            first.write_text(yaml.safe_dump(agent), encoding="utf-8")
            self.assertEqual(len(check(first, spec)["routes"]), 9)
            path = "/internal/sandboxes/{sandboxID}/pause-snapshot"
            schema = agent["paths"][path]["post"]["requestBody"]["content"]["application/json"]["schema"]
            schema["required"].remove("team_id")
            first.write_text(yaml.safe_dump(agent), encoding="utf-8")
            with self.assertRaisesRegex(ValueError, "pause-snapshot requestBody"):
                check(first, spec)


if __name__ == "__main__":
    unittest.main()
