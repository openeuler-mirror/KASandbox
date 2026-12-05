"""Host-only orchestrator deployment contracts; never contacts a cluster or daemon.

Run: python3 -m unittest discover -s deploy/tests -v
Nomad rendering requires envsubst; Helm checks also require helm on PATH.
"""

import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile
import unittest


ROOT = Path(__file__).resolve().parents[2]


class HostOrchestratorDeploymentTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.work = Path(self.temp.name)
        self.deploy = self.work / "deploy"
        self.deploy.mkdir()
        for name in ("common.sh", "build.sh", "deploy.sh", "deploy-worker.sh", "remote-worker-setup.sh"):
            shutil.copy2(ROOT / "deploy" / name, self.deploy / name)
        shutil.copytree(ROOT / "deploy/nomad", self.deploy / "nomad")
        shutil.copytree(ROOT / "helm", self.deploy / "helm")
        self.bin = self.deploy / "bin"
        self.bin.mkdir()
        # Legacy e2b-infra RPMs can still carry the unsupported Dockerfile.
        for name in ("orchestrator", "api"):
            (self.bin / f"{name}.Dockerfile").write_text("FROM unused\n")
        self.commands = self.work / "commands"
        self.commands.touch()
        mocks = self.work / "mocks"
        mocks.mkdir()
        self.env = dict(os.environ, PATH=f"{mocks}:{os.environ['PATH']}",
                        COMMAND_LOG=str(self.commands))
        self.env.pop("ORCHESTRATOR_TYPE", None)
        for name in ("docker", "nomad"):
            mock = mocks / name
            mock.write_text(
                '#!/bin/bash\nprintf "%s %s\\n" "${0##*/}" "$*" >> "$COMMAND_LOG"\n'
                'if [[ "$1 $2" == "image inspect" ]]; then exit 1; fi\n'
            )
            mock.chmod(0o755)

    def configure_env(self, orchestrator_type=None):
        config = (ROOT / "deploy/.env").read_text()
        config = re.sub(r"^export ORCHESTRATOR_TYPE=.*\n", "", config, flags=re.M)
        config += '\nexport ENABLE_POSTGRES=false ENABLE_REDIS=false ENABLE_EDGE=false\n'
        config += 'export ORCHESTRATOR_STATIC_NODES="node1=192.0.2.1"\n'
        if orchestrator_type is not None:
            config += f"export ORCHESTRATOR_TYPE={orchestrator_type}\n"
        (self.deploy / ".env").write_text(config)

    def run_script(self, *args, check=True):
        result = subprocess.run(["bash", *map(str, args)], env=self.env,
                                capture_output=True, text=True, timeout=30)
        if check:
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        return result

    def test_supported_host_modes_and_rejected_container_modes(self):
        for mode, setting, expected in (
            ("k8s", "", "systemd"), ("k8s", "systemd", "systemd"),
            ("nomad", "", "nomad"), ("nomad", "nomad", "nomad"),
            ("nomad", "systemd", "systemd"),
            ("k8s", "k8s", None), ("nomad", "k8s", None),
            ("k8s", "nomad", None), ("nomad", "unknown", None),
        ):
            with self.subTest(mode=mode, setting=setting):
                result = self.run_script(
                    "-c", 'set -eu; source "$1"; ORCHESTRATOR_TYPE="$3"; '
                    'configure_orchestrator_type "$2"; printf "%s" "$ORCHESTRATOR_TYPE"',
                    "test", self.deploy / "common.sh", mode, setting, check=False)
                if expected:
                    self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                    self.assertEqual(result.stdout, expected)
                else:
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn("不支持", result.stdout)

    def test_no_legacy_orchestrator_image_build_or_push(self):
        for mode, setting in (("k8s", None), ("nomad", "systemd"), ("nomad", "nomad")):
            with self.subTest(mode=mode, setting=setting):
                self.configure_env(setting)
                self.commands.write_text("")
                if mode == "k8s":
                    self.run_script(self.deploy / "deploy.sh", "--type", mode, "--build-image", "")
                else:
                    # Exercise full Nomad deploy, including image push and Job submission.
                    self.run_script(self.deploy / "deploy.sh", "--type", mode)
                log = self.commands.read_text()
                self.assertIn("api.Dockerfile", log)
                self.assertNotIn("orchestrator", log)
                if mode == "nomad":
                    self.assertIn("docker push", log)
                    self.assertIn("rendered/api.hcl", log)
                    self.assertEqual("rendered/template-manager.hcl" in log, setting == "nomad")

    def test_removed_modes_fail_before_any_runtime_call(self):
        for mode, setting, images in (("k8s", "k8s", ""), ("nomad", "k8s", ""),
                                     ("k8s", "systemd", "api,orchestrator")):
            with self.subTest(mode=mode, setting=setting, images=images):
                self.configure_env(setting)
                result = self.run_script(self.deploy / "deploy.sh", "--type", mode,
                                         "--build-image", images, check=False)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("不支持", result.stdout)
                self.assertEqual(self.commands.read_text(), "")

    def test_install_and_worker_entries_reject_removed_mode(self):
        self.configure_env("k8s")
        self.env["E2B_ENV_FILE"] = str(self.deploy / ".env")
        for name, args in (("build.sh", ("--k8s", "node1", "--start")),
                           ("deploy-worker.sh", ("worker1",))):
            with self.subTest(name=name):
                result = self.run_script(self.deploy / name, *args, check=False)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("不支持", result.stdout)
                self.assertEqual(self.commands.read_text(), "")

    def test_worker_distributes_systemd_files_without_container_mode(self):
        self.configure_env()
        self.env["E2B_ENV_FILE"] = str(self.deploy / ".env")
        library = self.deploy / "worker-functions.sh"
        library.write_text((self.deploy / "deploy-worker.sh").read_text().rsplit('\nmain "$@"', 1)[0])
        for path in (self.bin / "orchestrator-run.sh", self.deploy / "e2b-orchestrator.service"):
            path.touch()
        self.run_script("-c", '''
            source "$1"
            DEPLOY_DIR="$2"
            INFRA_SRC="$2"
            get_node_ip() { echo 192.0.2.2; }
            ssh() { return 0; }
            ssh_open() { :; }
            ssh_close() { :; }
            ssh_run() { printf 'ssh %s\\n' "$*" >> "$COMMAND_LOG"; }
            scp_to() { printf 'scp %s\\n' "$*" >> "$COMMAND_LOG"; }
            configure_orchestrator_type k8s
            deploy_node worker1
        ''', "test", library, self.deploy)
        log = self.commands.read_text()
        self.assertIn("orchestrator-run.sh", log)
        self.assertIn("e2b-orchestrator.service", log)
        self.assertNotIn("label node", log)
        self.assertNotIn("IMAGE=", log)

    @unittest.skipUnless(shutil.which("helm") and shutil.which("envsubst"), "needs helm and envsubst")
    def test_chart_renders_only_host_discovery_even_with_legacy_override(self):
        self.configure_env("systemd")
        library = self.deploy / "deploy-functions.sh"
        library.write_text((self.deploy / "deploy.sh").read_text().rsplit('\nmain "$@"', 1)[0])
        # Simulate files left behind by a previous RPM; rendering must discard them.
        for name in ("orchestrator", "template-manager", "rbac-orchestrator"):
            (self.deploy / f"helm/templates/{name}.yaml").write_text("obsolete template\n")
        self.run_script("-c", 'source "$1"; load_env; render_helm_values', "test", library)
        lint = subprocess.run(["helm", "lint", str(self.deploy / "helm")],
                              capture_output=True, text=True, timeout=30)
        self.assertEqual(lint.returncode, 0, lint.stdout + lint.stderr)
        for overrides in ((), ("--set", "orchestratorType=k8s"),
                          ("--set", "redisEnabled=false,postgresEnabled=false,edgeEnabled=false")):
            with self.subTest(overrides=overrides):
                result = subprocess.run(
                    ["helm", "template", "e2b", str(self.deploy / "helm"), "--namespace", "e2b",
                     *overrides], capture_output=True, text=True, timeout=30)
                self.assertEqual(result.returncode, 0, result.stderr)
                manifest = result.stdout
                self.assertNotIn("kind: DaemonSet", manifest)
                self.assertNotIn("template-manager", manifest)
                self.assertNotIn("e2b-orchestrator", manifest)
                self.assertNotIn("SERVICE_DISCOVERY_ORCHESTRATOR", manifest)
                self.assertNotIn("K8S_ORCHESTRATOR", manifest)
                types = re.findall(r'name: ORCHESTRATOR_TYPE\s+value: "([^\"]+)"', manifest)
                self.assertTrue(types)
                self.assertEqual(set(types), {"systemd"})
                self.assertIn('value: "node1=192.0.2.1"', manifest)


if __name__ == "__main__":
    unittest.main()
