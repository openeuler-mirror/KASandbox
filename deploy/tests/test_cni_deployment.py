"""Exercise CNI generation and worker forwarding without host changes."""

import json
import os
from pathlib import Path
import shlex
import shutil
import socket
import subprocess
import tempfile
import unittest


DEPLOY_DIR = Path(__file__).resolve().parents[1]


class CNIDeploymentTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="cni-deploy-")
        self.addCleanup(self.temp.cleanup)
        self.base = Path(self.temp.name)
        self.bin = self.base / "bin"
        self.bin.mkdir()
        self.conf = self.base / "cni"
        self.unit = self.base / "cri-multiplex.service"
        self.calls = self.base / "service-calls"
        self.sock = socket.socket(socket.AF_UNIX)
        self.addCleanup(self.sock.close)
        self.sock.bind(str(self.base / "cri.sock"))
        self.env = dict(os.environ, PATH=f"{self.bin}:{os.environ['PATH']}",
                        SERVER_IP="192.0.2.10", ORCHESTRATOR_TYPE="systemd", BUILD_NODE_POOL="build",
                        CALLS=str(self.calls), RUNTIME_CLASSES=str(self.base / "classes"))
        for key in ("E2B_CNI_SUBNET", "E2B_CNI_SUBNETS",
                    "SANDBOXES_HOST_NETWORK_CIDR", "SANDBOXES_VRT_NETWORK_CIDR"):
            self.env.pop(key, None)
        (self.base / ".env").write_text("export SERVER_IP=192.0.2.10\nexport DEPLOY_MODE=k8s\n")
        shutil.copy2(DEPLOY_DIR / "common.sh", self.base / "common.sh")
        shutil.copy2(DEPLOY_DIR / "cni-config.sh", self.base / "cni-config.sh")
        shutil.copy2(DEPLOY_DIR / "worker-common.sh", self.base / "worker-common.sh")
        self.plugins = self.base / "plugins"
        self.plugins.mkdir()
        for plugin in ("bridge", "host-local"):
            path = self.plugins / plugin
            path.write_text("#!/bin/sh\nexit 0\n")
            path.chmod(0o755)
        shutil.copy2(DEPLOY_DIR / "remote-worker-setup.sh", self.base / "remote-worker-setup.sh")
        script = (DEPLOY_DIR / "k8s-deploy.sh").read_text()
        for old, new in {
            "/etc/cni/net-e2b.d": str(self.conf),
            "/etc/systemd/system/cri-multiplex.service": str(self.unit),
            "/run/cri-multiplex.sock": str(self.base / "cri.sock"),
            "/opt/cni/bin": str(self.plugins),
        }.items():
            script = script.replace(old, new)
        (self.base / "k8s-deploy.sh").write_text(script)
        self.stub("cri-multiplex", "exit 0\n")
        self.env["CRI_MULTIPLEX_BIN"] = str(self.bin / "cri-multiplex")
        self.stub("systemctl", 'printf "%s\\n" "$*" >> "$CALLS"\n')
        self.stub("kubectl", 'if [[ "$1" == apply ]]; then cat > "$RUNTIME_CLASSES"; fi\n')

    def stub(self, name, body):
        path = self.bin / name
        path.write_text("#!/bin/bash\n" + body)
        path.chmod(0o755)

    def run_script(self, script, *args):
        return subprocess.run(["bash", str(script), *args], env=self.env,
                              cwd=self.base, text=True, capture_output=True, timeout=10)

    def deploy(self):
        return self.run_script(self.base / "k8s-deploy.sh", "cri-multiplex")

    def read_subnet(self):
        config = json.loads((self.conf / "e2b-bridge.conflist").read_text())
        self.assertEqual(config["plugins"][0]["type"], "bridge")
        self.assertEqual(config["plugins"][0]["ipam"]["type"], "host-local")
        return config["plugins"][0]["ipam"]["ranges"][0][0]["subnet"]

    def test_fresh_deployment_generates_default_before_starting_service(self):
        self.stub("systemctl", f'test -s {shlex.quote(str(self.conf / "e2b-bridge.conflist"))} || exit 9\n'
                  'printf "%s\\n" "$*" >> "$CALLS"\n')
        result = self.deploy()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(self.read_subnet(), "10.240.0.0/22")
        self.assertEqual(self.calls.read_text().splitlines(),
                         ["daemon-reload", "enable cri-multiplex", "restart cri-multiplex"])
        self.assertIn(f"-cni-conf-dir {self.conf}", self.unit.read_text())
        for handler in ("android", "e2b", "cube"):
            self.assertIn(f"handler: {handler}", (self.base / "classes").read_text())

    def test_custom_subnet_and_repeat_deployment_preserve_existing_config(self):
        self.env["E2B_CNI_SUBNET"] = "10.240.4.0/22"
        result = self.deploy()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(self.read_subnet(), "10.240.4.0/22")
        before = (self.conf / "e2b-bridge.conflist").read_bytes()
        self.env["E2B_CNI_SUBNET"] = "10.240.8.0/22"
        result = self.deploy()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual((self.conf / "e2b-bridge.conflist").read_bytes(), before)
        self.assertIn("仅首次生成", result.stdout)

    def test_custom_filenames_are_not_shadowed(self):
        self.conf.mkdir()
        for extension in ("conflist", "conf", "json"):
            with self.subTest(extension=extension):
                path = self.conf / f"custom.{extension}"
                path.write_text('{"name":"operator-network"}\n')
                result = self.deploy()
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertEqual(list(self.conf.iterdir()), [path])
                self.assertEqual(path.read_text(), '{"name":"operator-network"}\n')
                path.unlink()

    def test_invalid_or_native_overlapping_subnets_fail_before_service_changes(self):
        for subnet in ("10.12.0.0/22", "10.11.128.0/17", "10.240.1.0/22",
                       "10.240.0.0/33", "10.256.0.0/22", "010.240.0.0/22",
                       '10.240.0.0/22"', "$(touch should-not-exist)"):
            with self.subTest(subnet=subnet):
                self.env["E2B_CNI_SUBNET"] = subnet
                result = self.deploy()
                self.assertNotEqual(result.returncode, 0)
                self.assertFalse(self.conf.exists())
                self.assertFalse(self.unit.exists())
                self.assertFalse(self.calls.exists())
        self.assertFalse((self.base / "should-not-exist").exists())

    def test_custom_native_network_is_checked(self):
        self.env["SANDBOXES_VRT_NETWORK_CIDR"] = "10.240.0.0/16"
        result = self.deploy()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("重叠", result.stderr)
        self.assertFalse(self.unit.exists())

    def worker_runner(self, code):
        source = (DEPLOY_DIR / "deploy-worker.sh").read_text().rsplit('\nmain "$@"', 1)[0]
        path = self.base / "worker-check.sh"
        path.write_text(source + '\nparse_args --env-file ' + shlex.quote(str(self.base / ".env")) +
                        ' "$@"\nload_worker_config\n' + code)
        return path

    def test_single_worker_cni_is_disabled_unless_subnet_is_given(self):
        script = self.worker_runner('prepare_cni_subnets worker1\nprintf "%s\\n" "$WORKER_CNI_ENABLED" "${WORKER_CNI_SUBNETS[worker1]:-}"\n')
        result = self.run_script(script)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(result.stdout.strip(), "false")
        result = self.run_script(script, "--cni-subnet", "10.240.4.0/22")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(result.stdout.strip(), "true\n10.240.4.0/22")

    def test_worker_cni_enabled_allows_manual_config_without_subnets(self):
        # 手工配置 CNI 的节点：--cni-enabled true 启用而不生成/改写配置
        script = self.worker_runner('prepare_cni_subnets worker1\nprintf "%s\\n" "$WORKER_CNI_ENABLED" "${#WORKER_CNI_SUBNETS[@]}"\n')
        result = self.run_script(script, "--cni-enabled", "true")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(result.stdout.strip(), "true\n0")

    def test_worker_cni_enabled_validates_value_and_conflicts(self):
        script = self.worker_runner("prepare_cni_subnets worker1\n")
        result = self.run_script(script, "--cni-enabled", "yes")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("--cni-enabled", result.stderr)
        result = self.run_script(script, "--cni-enabled", "false", "--cni-subnet", "10.240.4.0/22")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("同时使用", result.stderr)

    def test_worker_registry_key_matches_build_normalization(self):
        # 与 build.sh harbor_registry_key() 一致：HARBOR_HOST 无端口时补 HTTPS 端口
        script = self.worker_runner('printf "%s\\n" "$CERT_SRC"\n')
        result = self.run_script(script)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(result.stdout.strip(), "/etc/containerd/certs.d/192.0.2.10:30443")
        self.env["HARBOR_HOST"] = "harbor.example.com"
        result = self.run_script(script)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(result.stdout.strip(),
                         "/etc/containerd/certs.d/harbor.example.com:30443")
        self.env["HARBOR_HOST"] = "harbor.example.com:3443"
        result = self.run_script(script)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(result.stdout.strip(),
                         "/etc/containerd/certs.d/harbor.example.com:3443")

    def test_batch_without_cni_parameters_skips_subnet_checks(self):
        self.env["SANDBOXES_HOST_NETWORK_CIDR"] = "not-needed-when-disabled"
        script = self.worker_runner('prepare_cni_subnets worker1 worker2\nprintf "%s\\n" "$WORKER_CNI_ENABLED" "${#WORKER_CNI_SUBNETS[@]}"\n')
        result = self.run_script(script)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(result.stdout.strip(), "false\n0")

    def test_disabled_cni_needs_no_plugins_and_creates_no_config(self):
        self.env["CRI_MULTIPLEX_CNI_ENABLED"] = "false"
        self.env["E2B_CNI_SUBNET"] = "must-not-be-validated"
        shutil.rmtree(self.plugins)
        result = self.deploy()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertFalse(self.conf.exists())
        self.assertIn("-cni-enabled=false", self.unit.read_text())

    def test_disabled_cni_preserves_existing_config_without_enabling_it(self):
        self.env["CRI_MULTIPLEX_CNI_ENABLED"] = "false"
        self.conf.mkdir()
        path = self.conf / "existing.conflist"
        original = '{"name":"operator-network"}\n'
        path.write_text(original)
        result = self.deploy()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(path.read_text(), original)
        self.assertEqual(list(self.conf.iterdir()), [path])
        self.assertIn("-cni-enabled=false", self.unit.read_text())

    def test_batch_rejects_missing_duplicate_or_overlapping_mapping(self):
        script = self.worker_runner("prepare_cni_subnets worker1 worker2\n")
        for mapping in ("", "worker1=10.240.4.0/22",
                        "worker1=10.240.4.0/22,", "worker1=10.240.4.0/22\nignored",
                        "worker1=10.240.4.0/22,worker1=10.240.8.0/22",
                        "worker1=10.240.0.0/20,worker2=10.240.4.0/22",
                        "worker1=10.240.4.0/22,worker2=10.240.4.0/22",
                        "worker1=10.12.4.0/22,worker2=10.240.8.0/22"):
            with self.subTest(mapping=mapping):
                result = self.run_script(script, "--cni-subnets", mapping)
                self.assertNotEqual(result.returncode, 0, result.stdout)

    def test_missing_cni_plugin_fails_before_service_install(self):
        (self.plugins / "host-local").unlink()
        result = self.deploy()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("缺少 CNI 插件", result.stderr)
        # 插件缺失时不得落盘任何 CNI 配置：重跑（含换 E2B_CNI_SUBNET）须重新生效
        self.assertFalse(self.conf.exists())
        self.assertFalse(self.unit.exists())
        self.assertFalse(self.calls.exists())

    def test_plugin_failure_rerun_uses_requested_subnet(self):
        (self.plugins / "host-local").unlink()
        self.env["E2B_CNI_SUBNET"] = "10.240.4.0/22"
        result = self.deploy()
        self.assertNotEqual(result.returncode, 0)
        self.assertFalse(self.conf.exists())
        # 装好插件后重跑：规划的子网必须生效，而不是沿用失败前残留的配置
        plugin = self.plugins / "host-local"
        plugin.write_text("#!/bin/sh\nexit 0\n")
        plugin.chmod(0o755)
        result = self.deploy()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(self.read_subnet(), "10.240.4.0/22")

    def test_default_subnet_fallback_warns_about_multi_node(self):
        result = self.deploy()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(self.read_subnet(), "10.240.0.0/22")
        # 回落默认子网时必须显式告警，提示多节点逐机部署须各节点指定不同子网
        self.assertIn("E2B_CNI_SUBNET", result.stderr)
        self.assertIn("10.240.0.0/22", result.stderr)

    def test_explicit_subnet_generation_does_not_warn(self):
        self.env["E2B_CNI_SUBNET"] = "10.240.4.0/22"
        result = self.deploy()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertNotIn("回落默认子网", result.stderr)

    def test_empty_existing_config_fails_instead_of_silent_keep(self):
        # 写入中断留下的 0 字节 conflist 不能被"配置已存在"分支静默保留
        self.conf.mkdir()
        (self.conf / "e2b-bridge.conflist").write_text("")
        result = self.deploy()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("为空文件", result.stderr)
        self.assertFalse(self.unit.exists())
        self.assertFalse(self.calls.exists())

    def test_generation_is_atomic_and_leaves_no_temp_files(self):
        result = self.deploy()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        # 仅生成最终 conflist：不残留隐藏临时文件，写入通过临时文件+mv 完成
        self.assertEqual(sorted(p.name for p in self.conf.iterdir()),
                         ["e2b-bridge.conflist"])
        self.assertEqual(self.read_subnet(), "10.240.0.0/22")

    def test_node_only_deployment_does_not_call_kubectl(self):
        self.env["CRI_MULTIPLEX_CREATE_RUNTIMECLASSES"] = "false"
        self.stub("kubectl", "exit 99\n")
        result = self.deploy()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertFalse((self.base / "classes").exists())

    def test_runtimeclasses_can_be_applied_without_node_installation(self):
        (self.bin / "cri-multiplex").unlink()
        result = self.run_script(self.base / "k8s-deploy.sh", "runtimeclasses")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn("handler: e2b", (self.base / "classes").read_text())
        self.assertFalse(self.unit.exists())

    def test_endpoint_switch_requires_a_responsive_mux(self):
        flags = self.base / "flags"
        original = 'KUBELET_KUBEADM_ARGS="--container-runtime-endpoint=unix:///run/containerd/containerd.sock"\n'
        flags.write_text(original)
        self.env["KUBELET_FLAGS_FILE"] = str(flags)
        self.stub("crictl", "exit 1\n")
        result = self.run_script(self.base / "k8s-deploy.sh", "kubelet-endpoint")
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(flags.read_text(), original)
        self.assertFalse(self.calls.exists())

    def test_endpoint_switch_reloads_kubelet_on_repeat_deployment(self):
        flags = self.base / "flags"
        flags.write_text('KUBELET_KUBEADM_ARGS="--container-runtime-endpoint=unix:///run/containerd/containerd.sock"\n')
        self.env["KUBELET_FLAGS_FILE"] = str(flags)
        self.stub("crictl", "exit 0\n")
        self.stub("sleep", "exit 0\n")
        for _ in range(2):
            result = self.run_script(self.base / "k8s-deploy.sh", "kubelet-endpoint")
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn(f"unix://{self.base}/cri.sock", flags.read_text())
        self.assertEqual(self.calls.read_text().count("restart kubelet"), 2)


if __name__ == "__main__":
    unittest.main()
