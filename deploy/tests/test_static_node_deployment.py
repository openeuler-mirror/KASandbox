"""Exercise issue #42 deployment validation and the wrapper without host changes."""

import json
import os
from pathlib import Path
import shlex
import shutil
import subprocess
import tempfile
import unittest


DEPLOY = Path(__file__).resolve().parents[1]


class StaticNodeDeploymentTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="issue42-deploy-")
        self.addCleanup(self.temp.cleanup)
        self.work = Path(self.temp.name)
        self.calls = self.work / "calls"
        self.calls.touch()
        self.env = dict(os.environ, COMMAND_LOG=str(self.calls))
        shutil.copy2(DEPLOY / "common.sh", self.work / "common.sh")
        script = (DEPLOY / "deploy.sh").read_text()
        # Keep real CLI parsing, env loading and validation. Replace deployment
        # handlers so a regression cannot contact services or change the host.
        stubs = "\n".join(
            f'{name}() {{ printf "%s %s nodes=%s\\n" "{name}" "$*" "$ORCHESTRATOR_STATIC_NODES" >> "$COMMAND_LOG"; }}'
            for name in ("set_container_runtime", "build_and_push_dockerfiles",
                         "push_prebuilt_images", "deploy_webhook", "init_database",
                         "deploy_k8s", "deploy_nomad")
        )
        self.script = self.work / "deploy.sh"
        self.script.write_text(script.replace('\nmain "$@"', '\n' + stubs + '\nmain "$@"'))

    def configure(self, mode="systemd", nodes="", enable_api=True):
        config = (
            "export SERVER_IP=192.0.2.1 HARBOR_HTTPS_PORT=30443 REGISTRY_PROJECT=e2b\n"
            "export ENABLE_POSTGRES=false ENABLE_REDIS=false ENABLE_EDGE=false ENABLE_WEBHOOK=false\n"
            f"export ORCHESTRATOR_TYPE={mode} ENABLE_API={str(enable_api).lower()}\n"
            "unset ORCHESTRATOR_STATIC_NODES\n"
        )
        if nodes is not None:
            config += f"export ORCHESTRATOR_STATIC_NODES={shlex.quote(nodes)}\n"
        (self.work / ".env").write_text(config)
        self.calls.write_text("")

    def run_deploy(self, mode, *args):
        return subprocess.run(["bash", str(self.script), "--type", mode, *args],
                              env=self.env, text=True, capture_output=True, timeout=10)

    def test_empty_static_nodes_fail_before_deployment_or_runtime_calls(self):
        for nodes in (None, "", " \t\n "):
            with self.subTest(nodes=nodes):
                self.configure(nodes=nodes)
                result = self.run_deploy("k8s")
                self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertIn("ORCHESTRATOR_STATIC_NODES", result.stdout)
                self.assertIn("node1=192.0.2.1", result.stdout)
                self.assertEqual(self.calls.read_text(), "")
                self.assertNotIn("E2B Local deploy complete", result.stdout)

    def test_nomad_without_static_nodes_uses_this_host(self):
        short = subprocess.run(["hostname", "-s"], text=True, capture_output=True).stdout.strip()
        for nodes in (None, "", " \t\n "):
            for node_id in ("", "node-a"):
                with self.subTest(nodes=nodes, node_id=node_id):
                    self.configure(nodes=nodes)
                    self.env["NODE_ID"] = node_id
                    result = self.run_deploy("nomad")
                    self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                    self.assertIn("ORCHESTRATOR_STATIC_NODES", result.stdout)
                    self.assertRegex(self.calls.read_text(),
                                     rf"deploy_nomad .*nodes={node_id or short}=192\.0\.2\.1\n")

    def test_configured_systemd_nodes_allow_deployment(self):
        for mode in ("nomad", "k8s"):
            with self.subTest(mode=mode):
                self.configure(nodes="nomad-node1=192.0.2.1,node2=192.0.2.2")
                result = self.run_deploy(mode)
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertIn(f"deploy_{mode}", self.calls.read_text())

    def test_nomad_dynamic_discovery_does_not_require_static_nodes(self):
        self.configure(mode="nomad")
        result = self.run_deploy("nomad")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn("deploy_nomad", self.calls.read_text())

    def test_removed_k8s_container_mode_fails_before_deployment(self):
        self.configure(mode="k8s")
        result = self.run_deploy("k8s")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("不支持容器化 orchestrator", result.stdout)
        self.assertEqual(self.calls.read_text(), "")

    def test_unrelated_actions_do_not_require_static_nodes(self):
        for mode in ("nomad", "k8s"):
            for args, handler in (
                (("--build-image", "api"), "build_and_push_dockerfiles false api"),
                (("createapikey",), "init_database"),
                (("deploy-webhook",), "deploy_webhook"),
            ):
                with self.subTest(mode=mode, args=args):
                    self.configure()
                    result = self.run_deploy(mode, *args)
                    self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                    self.assertIn(handler, self.calls.read_text())

    def test_disabled_k8s_api_does_not_require_static_nodes(self):
        self.configure(enable_api=False)
        result = self.run_deploy("k8s")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn("deploy_k8s", self.calls.read_text())

    def test_nomad_fills_in_nodes_even_when_enable_api_is_false(self):
        # ENABLE_API only gates the K8s chart; Nomad always submits the API job.
        self.configure(enable_api=False)
        result = self.run_deploy("nomad")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertRegex(self.calls.read_text(), r"deploy_nomad .*nodes=\S+=192\.0\.2\.1\n")


class OrchestratorNodeIdentityTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="issue42-wrapper-")
        self.addCleanup(self.temp.cleanup)
        self.work = Path(self.temp.name)
        self.bin = self.work / "bin"
        self.bin.mkdir()
        self.calls = self.work / "curl-args"
        self.env = dict(os.environ, PATH=f"{self.bin}:{os.environ['PATH']}",
                        CURL_ARGS=str(self.calls), NOMAD_RESPONSE='{"config":{"NodeName":"nomad-node1"}}')
        for name in ("NODE_ID", "NOMAD_ADDR", "NOMAD_ACL_TOKEN"):
            self.env.pop(name, None)
        self.stub("curl", 'printf "%s\\n" "$@" > "$CURL_ARGS"\nprintf "%s" "$NOMAD_RESPONSE"\n')
        self.stub("hostname", 'if [ "${1:-}" = -s ]; then echo host-short; else echo host.example; fi\n')
        self.stub("orchestrator", 'printf "NODE_ID=%s\\nHOST_IP=%s\\n" "$NODE_ID" "$HOST_IP"\n')
        self.script = self.work / "orchestrator-run.sh"
        self.script.write_text((DEPLOY / "orchestrator-run.sh").read_text().replace(
            'E2B_DIR="/opt/e2b-infra"', f'E2B_DIR={shlex.quote(str(self.work))}'))

    def stub(self, name, body):
        path = self.bin / name
        path.write_text("#!/bin/bash\n" + body)
        path.chmod(0o755)

    def run_wrapper(self, mode="nomad", node_id="", extra_config=""):
        (self.work / ".env").write_text(
            f"export DEPLOY_MODE={mode} ENABLE_REDIS=false NODE_LOCAL_IP=192.0.2.1\n"
            f"export NODE_ID={shlex.quote(node_id)}\n" + extra_config)
        return subprocess.run(["bash", str(self.script)], env=self.env,
                              text=True, capture_output=True, timeout=10)

    def assert_node(self, result, expected):
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(result.stdout.splitlines(), [f"NODE_ID={expected}", "HOST_IP=192.0.2.1"])

    def test_nomad_uses_config_node_name_instead_of_hostname_or_config_name(self):
        self.env["NOMAD_RESPONSE"] = json.dumps({"config": {"NodeName": "nomad-node1", "Name": "wrong-name"}})
        result = self.run_wrapper()
        self.assert_node(result, "nomad-node1")
        self.assertEqual(result.stderr, "")

    def test_nomad_acl_token_and_address_are_preserved(self):
        result = self.run_wrapper(extra_config=(
            "export NOMAD_ADDR=http://192.0.2.2:4646 NOMAD_ACL_TOKEN=test-token\n"))
        self.assert_node(result, "nomad-node1")
        args = self.calls.read_text().splitlines()
        self.assertIn("X-Nomad-Token: test-token", args)
        self.assertIn("http://192.0.2.2:4646/v1/agent/self", args)

    def test_explicit_node_id_wins_without_querying_nomad(self):
        for mode in ("nomad", "k8s"):
            with self.subTest(mode=mode):
                self.assert_node(self.run_wrapper(mode=mode, node_id="explicit-node"), "explicit-node")
                self.assertFalse(self.calls.exists())

    def test_k8s_keeps_full_hostname_without_querying_nomad(self):
        self.assert_node(self.run_wrapper(mode="k8s"), "host.example")
        self.assertFalse(self.calls.exists())

    def test_nomad_missing_or_invalid_node_name_warns_and_uses_short_hostname(self):
        for response in ('{"config":{}}', '{"config":{"NodeName":""}}', 'invalid-json'):
            with self.subTest(response=response):
                self.env["NOMAD_RESPONSE"] = response
                result = self.run_wrapper()
                self.assert_node(result, "host-short")
                self.assertIn("host-short", result.stderr)
                self.assertIn("ORCHESTRATOR_STATIC_NODES", result.stderr)

    def test_nomad_request_failure_warns_and_keeps_hostname_fallback(self):
        self.stub("curl", 'exit 22\n')
        result = self.run_wrapper()
        self.assert_node(result, "host-short")
        self.assertIn("ORCHESTRATOR_STATIC_NODES", result.stderr)


if __name__ == "__main__":
    unittest.main()
