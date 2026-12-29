"""Run worker deployment paths with isolated files and fake host/cluster tools."""

import os
from pathlib import Path
import shlex
import shutil
import subprocess
import tempfile
import unittest

DEPLOY = Path(__file__).resolve().parents[1]


class WorkerDeploymentTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="worker-deploy-")
        self.addCleanup(self.temp.cleanup)
        self.base = Path(self.temp.name)
        self.bin = self.base / "tools"
        self.bin.mkdir()
        self.install = self.base / "install"
        self.install.mkdir()
        self.payload = self.base / "payload"
        self.payload.mkdir()
        self.calls = self.base / "calls"
        self.env = dict(os.environ, PATH=f"{self.bin}:{os.environ['PATH']}",
                        CALLS=str(self.calls), DEPLOY_DIR=str(self.install),
                        WORKER_PAYLOAD_DIR=str(self.payload),
                        HTTP_PROXY="", WORKER_READY_TIMEOUT="1")
        for path in DEPLOY.glob("*.sh"):
            shutil.copy2(path, self.payload / path.name)
        shutil.copy2(DEPLOY / "e2b-orchestrator.service", self.payload / "e2b-orchestrator.service")
        self.master = self.base / "master.env"
        self.master.write_text(
            "export SERVER_IP=192.0.2.10\nexport SERVER_IPS=$SERVER_IP\n"
            "export HARBOR_HOST=$SERVER_IP:30443\nexport ORCHESTRATOR_TYPE=systemd\n"
            "export STORAGE_PROVIDER=MooncakeBucket\nexport ENABLE_REDIS=true\n"
            "export REDIS_URL=192.0.2.20:6379\n"
            "export MOONCAKE_MASTER_ADDR=192.0.2.30:50055\n"
            "export MOONCAKE_DEVICE_NAME=worker-device\nexport WORKER_READY_TIMEOUT=1\n")
        self.controller = (DEPLOY / "deploy-worker.sh").read_text().rsplit('\nmain "$@"', 1)[0]
        self.stub("rpm", '''
if [[ "$1" == -qp ]]; then
    if [[ "$3" == '%{ARCH}' ]]; then echo "${RPM_ARCH:-$(uname -m)}"; exit; fi
    case "${@: -1}" in
        *KASandbox*) echo KASandbox ;;
        *e2b-infra*) [[ "$2" == --requires ]] && echo "${INFRA_REQUIRES:-/bin/sh}" || echo e2b-infra ;;
        *firecracker*) [[ "$2" == --list ]] && echo "${FIRECRACKER_FILE:-/fc-versions/v1.14.4/arm64/firecracker}" || echo firecracker-1.14 ;;
    esac
else
    echo rpm-install >> "$CALLS"
fi
''')
        for name in ("KASandbox-1.rpm", "e2b-infra-1.rpm"):
            (self.payload / name).touch()
        self.stub("dnf", "echo dependencies >> \"$CALLS\"\n")
        self.stub("systemctl", 'echo "systemctl $*" >> "$CALLS"\n')
        self.stub("curl", 'echo \'{"status":"healthy"}\'\n')
        self.stub("crictl", '''
echo "crictl $*" >> "$CALLS"
case "$*" in
    *runp*) echo smoke-id ;;
    *inspectp*) echo '{"status":{"state":"SANDBOX_READY"}}' ;;
esac
''')
        self.stub("kubectl", '''
echo "kubectl $*" >> "$CALLS"
case "$*" in
    *'get deployment api'*) echo '{"spec":{"template":{"spec":{"containers":[{"name":"api","env":[{"name":"ORCHESTRATOR_STATIC_NODES","value":"existing=192.0.2.5"}]}]}}}}' ;;
    *'get endpoints redis'*) echo 192.0.2.20 ;;
    *'get pods'*) echo template-manager-worker ;;
esac
''')

    def stub(self, name, source):
        path = self.bin / name
        path.write_text("#!/bin/bash\n" + source)
        path.chmod(0o755)

    def run_shell(self, source, *args, directory=None):
        directory = directory or self.base
        runner = directory / "runner.sh"
        runner.write_text(source)
        return subprocess.run(["bash", str(runner), *args], env=self.env,
                              cwd=self.base, text=True, capture_output=True, timeout=10)

    def run_controller(self, source, *args):
        return self.run_shell(self.controller + '\nparse_args "$@"\nload_worker_config\n' + source,
                              "--env-file", str(self.master), *args, directory=self.payload)

    def assert_ok(self, result):
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)

    def test_help_does_not_load_runtime_configuration(self):
        result = subprocess.run(
            ["bash", str(DEPLOY / "deploy-worker.sh"), "--env-file", "/missing/config", "--help"],
            env=self.env, text=True, capture_output=True, timeout=10)
        self.assert_ok(result)
        self.assertIn("--switch-kubelet", result.stdout)
        self.assertIn("--local-storage-dirs", result.stdout)
        self.assertNotIn("配置不存在", result.stderr)
        self.assertFalse(self.calls.exists())

    def test_invalid_arguments_fail_before_configuration_or_ssh(self):
        for args in (("--unknown",), ("--ready-timeout",), ("--env-file", "--parallel"),
                     ("--ready-timeout", "0"), ("--ssh-timeout", "-1"),
                     ("--wait-timeout", "abc"), ("--kubectl-timeout", "1.5"),
                     ("--cni-subnet", "10.240.0.0/22", "--cni-subnets", "worker1=10.240.4.0/22")):
            with self.subTest(args=args):
                result = subprocess.run(["bash", str(DEPLOY / "deploy-worker.sh"), *args, "worker1"],
                                        env=self.env, text=True, capture_output=True, timeout=10)
                self.assertNotEqual(result.returncode, 0)
                self.assertNotIn("配置不存在", result.stderr)
                self.assertFalse(self.calls.exists())

    def test_cli_options_override_legacy_environment_controls(self):
        with self.master.open("a") as file:
            file.write('export WORKER_READY_TIMEOUT=99\nexport E2B_CNI_SUBNET=10.240.24.0/22\n')
        self.env.update(WORKER_SWITCH_KUBELET="true", WORKER_LOCAL_STORAGE_DIRS="/unwanted",
                        WORKER_SMOKE_POD_CONFIG="/unwanted.json", SSH_CMD_TIMEOUT="99")
        result = self.run_controller('''
printf '%s\n' "$WORKER_SWITCH_KUBELET" "$WORKER_READY_TIMEOUT" "$E2B_CNI_SUBNET" \
    "sync=$WORKER_LOCAL_STORAGE_DIRS" "smoke=$WORKER_SMOKE_POD_CONFIG" "$SSH_CMD_TIMEOUT"
''')
        self.assert_ok(result)
        self.assertEqual(result.stdout.splitlines(), ["false", "180", "", "sync=", "smoke=", "1800"])

    def test_cli_controls_are_forwarded_to_worker_configuration(self):
        result = self.run_controller('''
resolve_worker_endpoints
prepare_cni_subnets worker1
write_worker_env worker1 192.0.2.11 "$WORKER_PAYLOAD_DIR/worker.env"
source "$WORKER_PAYLOAD_DIR/worker.env"
printf '%s\n' "$WORKER_SWITCH_KUBELET" "$WORKER_READY_TIMEOUT" "$E2B_CNI_SUBNET" \
    "$WORKER_SMOKE_POD_CONFIG" "$CRI_MULTIPLEX_ORCHESTRATOR"
''', "--switch-kubelet", "--ready-timeout", "45", "--cni-subnet", "10.240.8.0/22",
             "--smoke-pod-config", str(self.base / "smoke.json"), "--orchestrator-address", "localhost:6008")
        self.assert_ok(result)
        self.assertEqual(result.stdout.splitlines(), ["true", "45", "10.240.8.0/22",
                                                     "/opt/e2b-infra/worker-smoke-pod.json", "localhost:6008"])

    def test_cli_batch_mapping_and_options_among_node_names(self):
        result = self.run_controller('''
prepare_cni_subnets "${NODES[@]}"
printf '%s\n' "${NODES[*]}" "$PARALLEL" "$WORKER_NAMESPACE" "$INFRA_SRC" \
    "${WORKER_CNI_SUBNETS[worker1]}" "${WORKER_CNI_SUBNETS[worker2]}"
''', "worker1", "--parallel", "--namespace", "custom", "worker2", "--infra-src", str(self.payload),
             "--cni-subnets", "worker1=10.240.4.0/22,worker2=10.240.8.0/22")
        self.assert_ok(result)
        self.assertEqual(result.stdout.splitlines(), ["worker1 worker2", "0", "custom", str(self.payload),
                                                     "10.240.4.0/22", "10.240.8.0/22"])

    def prepare_remote(self):
        (self.install / "bin").mkdir()
        for name in ("cri-multiplex", "envd", "firecracker", "orchestrator"):
            path = self.install / "bin" / name
            path.write_text("#!/bin/sh\nexit 0\n")
            path.chmod(0o755)
        (self.install / "bin/vmlinux.bin").write_text("kernel")
        worker_env = self.master.read_text() + (
            f'export CRI_MULTIPLEX_BIN={shlex.quote(str(self.install / "bin/cri-multiplex"))}\n'
            'export CRI_MULTIPLEX_ORCHESTRATOR=localhost:5008\n'
            'export KUBELET_FLAGS_FILE=/unused\nexport E2B_CNI_SUBNET=10.240.4.0/22\n'
            'export CRI_MULTIPLEX_CNI_ENABLED=true\n')
        (self.payload / "worker.env").write_text(worker_env)
        (self.payload / "build.sh").write_text('echo init-once >> "$CALLS"\necho oc-restart >> "$CALLS"\n')
        (self.payload / "init-client.sh").write_text('echo unexpected-second-init >> "$CALLS"\nexit 99\n')
        (self.payload / "k8s-deploy.sh").write_text('''
echo "node $1 runtimeclasses=$CRI_MULTIPLEX_CREATE_RUNTIMECLASSES" >> "$CALLS"
if [[ "$1" == download-cni ]]; then :; fi
'''.replace('runtimeclasses=$CRI_MULTIPLEX_CREATE_RUNTIMECLASSES', 'runtimeclasses=${CRI_MULTIPLEX_CREATE_RUNTIMECLASSES:-unset}'))

    def run_remote(self):
        return self.run_shell((DEPLOY / "remote-worker-setup.sh").read_text())

    def test_worker_env_keeps_control_addresses_and_storage(self):
        result = self.run_controller('''
resolve_worker_endpoints
prepare_cni_subnets worker1
write_worker_env worker1 192.0.2.11 "$WORKER_PAYLOAD_DIR/worker.env"
source "$WORKER_PAYLOAD_DIR/worker.env"
printf '%s\n' "$SERVER_IP" "$HARBOR_HOST" "$NODE_ID" "$NODE_LOCAL_IP" \
    "$ORCHESTRATOR_TYPE" "$STORAGE_PROVIDER" "$MOONCAKE_MASTER_ADDR" "$REDIS_URL"
''')
        self.assert_ok(result)
        self.assertEqual(result.stdout.splitlines(), [
            "192.0.2.10", "192.0.2.10:30443", "worker1", "192.0.2.11",
            "systemd", "MooncakeBucket", "192.0.2.30:50055", "192.0.2.20:6379"])

    def test_redis_endpoint_is_resolved_on_master(self):
        with self.master.open("a") as file:
            file.write('export REDIS_URL=redis.service.consul\n')
        result = self.run_controller('resolve_worker_endpoints\necho "$WORKER_REDIS_URL"\n')
        self.assert_ok(result)
        self.assertIn("192.0.2.20:6379", result.stdout)

    def test_packages_are_required_and_architecture_checked(self):
        source = 'source "$WORKER_PAYLOAD_DIR/worker-common.sh"\nvalidate_worker_rpms "$WORKER_PAYLOAD_DIR" "$(uname -m)"\n'
        self.assert_ok(self.run_shell(source))
        self.env["RPM_ARCH"] = "invalid-architecture"
        result = self.run_shell(source)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("架构不匹配", result.stderr)
        self.env.pop("RPM_ARCH")
        (self.payload / "e2b-infra-1.rpm").unlink()
        result = self.run_shell(source)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("e2b-infra RPM", result.stderr)

    def test_firecracker_package_is_required_with_e2b_infra_that_ships_none(self):
        source = 'set -euo pipefail\nsource "$WORKER_PAYLOAD_DIR/worker-common.sh"\nvalidate_worker_rpms "$WORKER_PAYLOAD_DIR"\n'
        self.assert_ok(self.run_shell(source))
        package = self.payload / "firecracker-1.14-1.14.4-7.rpm"
        for requires in ("firecracker-1.14", "/fc-versions/v1.14.4/arm64/firecracker"):
            with self.subTest(requires=requires):
                self.env["INFRA_REQUIRES"] = requires
                self.env.pop("FIRECRACKER_FILE", None)
                package.unlink(missing_ok=True)
                result = self.run_shell(source)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("firecracker-1.14 RPM", result.stderr)
                package.touch()
                self.assert_ok(self.run_shell(source + 'printf "%s\\n" "${WORKER_RPMS[@]##*/}" | grep firecracker\n'))
                self.env["FIRECRACKER_FILE"] = "/opt/e2b-infra/fc-versions/v1.14.4_621718e/firecracker"
                result = self.run_shell(source)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("1.14.4-7", result.stderr)

    def test_remote_missing_mux_is_failure_before_init(self):
        self.prepare_remote()
        (self.install / "bin/cri-multiplex").unlink()
        result = self.run_remote()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("缺少可执行文件", result.stderr)
        self.assertNotIn("init-once", self.calls.read_text())

    def test_remote_has_one_init_and_no_worker_kubectl(self):
        self.prepare_remote()
        self.stub("kubectl", "exit 99\n")
        result = self.run_remote()
        self.assert_ok(result)
        calls = self.calls.read_text()
        self.assertEqual(calls.count("init-once"), 1)
        self.assertNotIn("unexpected-second-init", calls)
        self.assertIn("node cri-multiplex runtimeclasses=false", calls)
        self.assertLess(calls.index("rpm-install"), calls.index("init-once"))
        self.assertIn("CRI 检查通过", result.stdout)
        self.assertIn("node download-cni", calls)

    def test_installed_worker_helper_can_be_executed_directly(self):
        self.prepare_remote()
        self.assert_ok(self.run_remote())
        result = subprocess.run(
            [str(self.install / "remote-worker-setup.sh"), "--verify"],
            env=self.env, text=True, capture_output=True, timeout=10)
        self.assert_ok(result)
        self.assertIn("CRI 检查通过", result.stdout)
        self.assertTrue(os.access(self.install / "k8s-deploy.sh", os.X_OK))
        self.assertEqual((self.install / "e2b-orchestrator.service").stat().st_mode & 0o777, 0o644)
        self.assertEqual((self.install / ".env").stat().st_mode & 0o777, 0o600)

    def test_no_cni_cli_options_preserve_master_settings(self):
        # 未指定 CNI 命令行选项时不得强制写入 CRI_MULTIPLEX_CNI_ENABLED=false：
        # worker 沿用 Master .env 的 CNI 设置（覆盖 .env 是检视问题）
        with self.master.open("a") as file:
            file.write('export E2B_CNI_SUBNET=10.240.24.0/22\nexport CRI_MULTIPLEX_CNI_ENABLED=true\n')
        result = self.run_controller('''
resolve_worker_endpoints
prepare_cni_subnets worker1 worker2
write_worker_env worker1 192.0.2.11 "$WORKER_PAYLOAD_DIR/worker.env"
source "$WORKER_PAYLOAD_DIR/worker.env"
printf '%s\n' "$CRI_MULTIPLEX_CNI_ENABLED" "subnet=$E2B_CNI_SUBNET"
''')
        self.assert_ok(result)
        self.assertEqual(result.stdout.splitlines(), ["true", "subnet=10.240.24.0/22"])

    def test_no_cni_cli_options_write_no_cni_override(self):
        # .env 未设置 CNI 变量且无命令行选项时，worker.env 不写 CNI 覆盖行，
        # 由 worker 侧默认（false）决定，而非强制写入 false
        result = self.run_controller('''
resolve_worker_endpoints
prepare_cni_subnets worker1
write_worker_env worker1 192.0.2.11 "$WORKER_PAYLOAD_DIR/worker.env"
''')
        self.assert_ok(result)
        env_text = (self.payload / "worker.env").read_text()
        self.assertNotIn("CRI_MULTIPLEX_CNI_ENABLED", env_text)
        self.assertNotIn("E2B_CNI_SUBNET", env_text)

    def test_cni_enabled_cli_override_is_written_to_worker_env(self):
        result = self.run_controller('''
resolve_worker_endpoints
prepare_cni_subnets worker1
write_worker_env worker1 192.0.2.11 "$WORKER_PAYLOAD_DIR/worker.env"
source "$WORKER_PAYLOAD_DIR/worker.env"
printf '%s\n' "$CRI_MULTIPLEX_CNI_ENABLED"
''', "--cni-enabled", "true")
        self.assert_ok(result)
        self.assertEqual(result.stdout.strip(), "true")

    def test_remote_does_not_download_plugins_when_cni_is_disabled(self):
        self.prepare_remote()
        with (self.payload / "worker.env").open("a") as file:
            file.write('export CRI_MULTIPLEX_CNI_ENABLED=false\nexport E2B_CNI_SUBNET=""\n')
        with (self.payload / "k8s-deploy.sh").open("a") as file:
            file.write('echo "cni=$CRI_MULTIPLEX_CNI_ENABLED" >> "$CALLS"\n')
        result = self.run_remote()
        self.assert_ok(result)
        calls = self.calls.read_text()
        self.assertNotIn("node download-cni", calls)
        self.assertIn("node cri-multiplex", calls)
        self.assertIn("cni=false", calls)

    def test_worker_configuration_is_backed_up_before_rpm_overwrites_it(self):
        self.prepare_remote()
        (self.install / ".env").write_text("OLD_WORKER_CONFIGURATION=yes\n")
        self.stub("rpm", (self.bin / "rpm").read_text().removeprefix("#!/bin/bash\n").replace(
            'echo rpm-install >> "$CALLS"',
            'echo rpm-install >> "$CALLS"\necho PACKAGE_DEFAULTS > "$DEPLOY_DIR/.env"'))
        result = self.run_remote()
        self.assert_ok(result)
        backup, = self.install.glob(".env.bak.*")
        self.assertEqual(backup.read_text(), "OLD_WORKER_CONFIGURATION=yes\n")
        self.assertIn("192.0.2.10", (self.install / ".env").read_text())

    def test_unhealthy_oc_does_not_report_success(self):
        self.prepare_remote()
        self.stub("curl", 'echo \'{"status":"unhealthy"}\'\n')
        result = self.run_remote()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("未就绪", result.stderr)

    def test_smoke_sandbox_is_removed_even_if_inspection_fails(self):
        self.prepare_remote()
        config = self.payload / "worker-smoke-pod.json"
        config.write_text('{"metadata":{"name":"smoke"},"annotations":{"e2b.dev/template-id":"test"}}')
        with (self.payload / "worker.env").open("a") as file:
            file.write(f'export WORKER_SMOKE_POD_CONFIG={self.install}/worker-smoke-pod.json\n')
        self.stub("crictl", '''
echo "crictl $*" >> "$CALLS"
case "$*" in
    *runp*) echo smoke-id ;;
    *inspectp*) exit 31 ;;
esac
''')
        result = self.run_remote()
        self.assertNotEqual(result.returncode, 0)
        calls = self.calls.read_text()
        self.assertIn("stopp smoke-id", calls)
        self.assertIn("rmp smoke-id", calls)

    def controller_node_stubs(self):
        return '''
get_node_ip() { echo 192.0.2.11; }
ssh() { :; }
ssh_open() { :; }
ssh_close() { :; }
ssh_run() {
    printf '%s\n' "$2" >> "$CALLS"
    if [[ "$2" == *mktemp* ]]; then echo /tmp/e2b-worker.Mock1234; fi
}
scp_to() {
    for argument in "$@"; do
        if [[ "$argument" == */worker.env ]]; then cp "$argument" "$WORKER_PAYLOAD_DIR/sent.env"; fi
    done
}
WORKER_REDIS_URL=192.0.2.20:6379
WORKER_API_GRPC_ADDRESS=192.0.2.10:5009
INFRA_SRC="$WORKER_PAYLOAD_DIR"
prepare_cni_subnets worker1
'''

    def test_node_readiness_failure_propagates_from_conditional_function_call(self):
        self.stub("kubectl", 'if [[ "$1" == wait ]]; then exit 23; fi\n')
        result = self.run_controller(self.controller_node_stubs() + '''
if deploy_node worker1; then echo UNEXPECTED-SUCCESS; else exit 7; fi
''')
        self.assertEqual(result.returncode, 7, result.stdout + result.stderr)
        self.assertNotIn("UNEXPECTED-SUCCESS", result.stdout)

    def test_each_node_env_contains_assigned_subnet(self):
        result = self.run_controller(self.controller_node_stubs() + '''
WORKER_CNI_SUBNETS[worker1]=10.240.12.0/22
deploy_node worker1
source "$WORKER_PAYLOAD_DIR/sent.env"
echo "$E2B_CNI_SUBNET"
''')
        self.assert_ok(result)
        self.assertIn("10.240.12.0/22", result.stdout)

    def test_static_discovery_warns_without_changing_master_or_api(self):
        with self.master.open("a") as file:
            file.write('export ORCHESTRATOR_STATIC_NODES="existing=192.0.2.5"\n')
        before = self.master.read_bytes()
        result = self.run_controller('warn_worker_static_nodes worker1\n')
        self.assert_ok(result)
        self.assertIn("worker1 未登记到 ORCHESTRATOR_STATIC_NODES", result.stdout)
        self.assertIn("./build.sh --deploy", result.stdout)
        self.assertEqual(self.master.read_bytes(), before)
        self.assertFalse(self.calls.exists())

    def test_removed_k8s_mode_fails_before_worker_deployment(self):
        with self.master.open("a") as file:
            file.write('export ORCHESTRATOR_TYPE=k8s\n')
        result = self.run_controller('deploy_node worker1\n')
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("不支持", result.stdout)
        self.assertFalse(self.calls.exists())

    def test_systemd_worker_needs_no_template_manager_pod(self):
        result = self.run_controller(self.controller_node_stubs() + 'deploy_node worker1\n')
        self.assert_ok(result)
        calls = self.calls.read_text()
        self.assertIn("--verify", calls)
        self.assertIn("node/worker1", calls)
        self.assertNotIn("get pods", calls)
        self.assertNotIn("daemonset", calls)
        self.assertNotIn("label node", calls)

    def test_local_storage_sync_happens_after_install_before_smoke(self):
        self.stub("rsync", 'echo "rsync $*" >> "$CALLS"\n')
        result = self.run_controller(self.controller_node_stubs() + '''
WORKER_LOCAL_STORAGE_DIRS="$WORKER_PAYLOAD_DIR"
deploy_node worker1
''')
        self.assert_ok(result)
        calls = self.calls.read_text()
        self.assertLess(calls.index("WORKER_PAYLOAD_DIR="), calls.index("rsync -a"))
        self.assertLess(calls.index("rsync -a"), calls.index("--verify"))
        self.assertNotIn("--delete", calls)

    def test_full_installer_cli_propagates_client_initialization_failure(self):
        script = (DEPLOY / "build.sh").read_text()
        split = script.index("PARSED_ARGUMENTS=$(getopt")
        script = script[:split] + '\ninstall_base_packages() { return 27; }\n' + script[split:]
        (self.payload / ".env").write_text('SERVER_IPS=192.0.2.10\nORCHESTRATOR_TYPE=systemd\nDEPLOY_MODE=k8s\n')
        result = self.run_shell(script, "--install-client", directory=self.payload)
        self.assertEqual(result.returncode, 27, result.stdout + result.stderr)
        self.assertNotIn("所有客户端组件安装完成", result.stdout)

    def test_full_installer_continues_when_selinux_is_disabled(self):
        script = (DEPLOY / "build.sh").read_text()
        script = script.replace('E2B_DIR="/opt/e2b-infra"', f'E2B_DIR={shlex.quote(str(self.payload))}')
        split = script.index("PARSED_ARGUMENTS=$(getopt")
        overrides = '''
install_base_packages() { return 0; }
configure_harbor_cert_trust() { echo harbor-configured >> "$CALLS"; }
install_orchestrator_systemd() { echo oc-installed >> "$CALLS"; }
start_orchestrator_systemd() { echo oc-started >> "$CALLS"; }
'''
        script = script[:split] + overrides + script[split:]
        self.stub("setenforce", 'echo "setenforce: SELinux is disabled" >&2\nexit 1\n')
        (self.payload / ".env").write_text('SERVER_IPS=192.0.2.10\nORCHESTRATOR_TYPE=systemd\nDEPLOY_MODE=k8s\n')
        (self.payload / "init-client.sh").write_text('echo client-initialized >> "$CALLS"\n')
        result = self.run_shell(script, "--install-client", directory=self.payload)
        self.assert_ok(result)
        self.assertEqual(self.calls.read_text().splitlines(),
                         ["harbor-configured", "client-initialized", "oc-installed", "oc-started"])
        self.assertIn("所有客户端组件安装完成", result.stdout)

    def test_existing_mounts_are_preserved(self):
        script = (DEPLOY / "init-client.sh").read_text()
        lines = [line for line in script.splitlines() if line.startswith("mountpoint -q /mnt/")]
        self.assertEqual(len(lines), 3)  # snapshot-cache, hugepages, generated boot helper
        result = self.run_shell('mountpoint() { return 0; }\nmount() { exit 99; }\nsudo() { exit 99; }\n' + "\n".join(lines))
        self.assert_ok(result)

    def test_oc_upgrade_restarts_service_and_installs_same_version_wrapper(self):
        library = (DEPLOY / "build.sh").read_text().split("PARSED_ARGUMENTS=$(getopt", 1)[0]
        # Redirect installer output and fixed install path into the isolated tree.
        library = library.replace('E2B_DIR="/opt/e2b-infra"', f'E2B_DIR={shlex.quote(str(self.install))}')
        library = library.replace('/etc/systemd/system/e2b-orchestrator.service', str(self.base / "oc.service"))
        shutil.copy2(DEPLOY / "common.sh", self.payload / "common.sh")
        (self.payload / ".env").write_text('SERVER_IPS=192.0.2.10\nORCHESTRATOR_TYPE=systemd\nDEPLOY_MODE=k8s\n')
        (self.payload / "orchestrator-run.sh").write_text("# new wrapper\n")
        (self.install / "bin").mkdir()
        (self.install / "bin/orchestrator-run.sh").write_text("# old wrapper\n")
        result = self.run_shell(library + '\ninstall_orchestrator_systemd\nstart_orchestrator_systemd\n', directory=self.payload)
        self.assert_ok(result)
        self.assertEqual((self.install / "bin/orchestrator-run.sh").read_text(), "# new wrapper\n")
        self.assertIn("systemctl restart e2b-orchestrator", self.calls.read_text())

    def test_certificate_trust_uses_harbor_host_instead_of_worker_ip(self):
        library = (DEPLOY / "build.sh").read_text().split("PARSED_ARGUMENTS=$(getopt", 1)[0]
        library = library.replace("/etc/containerd", str(self.base / "containerd"))
        certs = self.base / "certs"
        certs.mkdir()
        (certs / "harbor.crt").write_text("test CA")
        (self.base / "containerd").mkdir()
        (self.base / "containerd/config.toml").write_text(
            f'config_path = "{self.base}/containerd/certs.d"\n')
        (self.payload / ".env").write_text(
            f'SERVER_IPS=192.0.2.11\nDEPLOY_MODE=k8s\nHARBOR_HOST=registry.example:3443\n'
            f'HARBOR_HTTPS_PORT=3443\nHARBOR_CERTS_DIR={certs}\n')
        result = self.run_shell(library + '\nconfigure_harbor_cert_trust\n', directory=self.payload)
        self.assert_ok(result)
        hosts = self.base / "containerd/certs.d/registry.example:3443/hosts.toml"
        self.assertIn('server = "https://registry.example:3443"', hosts.read_text())
        self.assertFalse((self.base / "containerd/certs.d/192.0.2.11:3443").exists())


if __name__ == "__main__":
    unittest.main()
