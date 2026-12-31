"""Regression tests for K8s deploy checks, nerdctl build flags, and Redis Recreate."""

import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile
import unittest


ROOT = Path(__file__).resolve().parents[2]
DEPLOY = ROOT / "deploy"


class Deploy419SafeguardsTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="deploy-419-")
        self.addCleanup(self.temp.cleanup)
        self.work = Path(self.temp.name)
        self.deploy = self.work / "deploy"
        self.deploy.mkdir()
        for name in ("deploy.sh", "common.sh", ".env"):
            shutil.copy2(DEPLOY / name, self.deploy / name)
        shutil.copytree(DEPLOY / "nomad", self.deploy / "nomad")
        self.bin = self.deploy / "bin"
        self.bin.mkdir()
        (self.bin / "api.Dockerfile").write_text("FROM scratch\n")
        self.calls = self.work / "calls"
        self.calls.touch()

    def make_runtime_mock(self, mocks_dir, name):
        mock = mocks_dir / name
        mock.write_text(
            '#!/bin/bash\n'
            'printf "%s %s\\n" "${0##*/}" "$*" >> "$COMMAND_LOG"\n'
            'if [[ "$1 $2" == "image inspect" ]]; then exit 1; fi\n'
        )
        mock.chmod(0o755)

    def test_redis_manifest_uses_recreate_strategy(self):
        redis_yaml = (ROOT / "helm/templates/redis.yaml").read_text()
        self.assertRegex(redis_yaml, r"(?m)^  strategy:\n    type: Recreate$")

    def test_nerdctl_build_omits_pull_false_while_docker_keeps_it(self):
        for runtime, expect_pull_false in (("docker", True), ("nerdctl", False)):
            with self.subTest(runtime=runtime):
                mocks = self.work / f"mocks-{runtime}"
                mocks.mkdir()
                self.make_runtime_mock(mocks, runtime)
                self.calls.write_text("")
                env = dict(os.environ, PATH=f"{mocks}:{os.environ['PATH']}",
                           COMMAND_LOG=str(self.calls))
                result = subprocess.run(
                    ["bash", str(self.deploy / "deploy.sh"),
                     "--type", "k8s", "--runtime", runtime, "--build-image", "api"],
                    env=env, capture_output=True, text=True, timeout=30,
                )
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                build_lines = [line for line in self.calls.read_text().splitlines()
                               if line.startswith(f"{runtime} build ")]
                self.assertEqual(len(build_lines), 1, build_lines)
                self.assertEqual("--pull=false" in build_lines[0], expect_pull_false, build_lines[0])

    def test_k8s_deploy_requires_helm_before_building_images(self):
        mocks = self.work / "mocks-no-helm"
        mocks.mkdir()
        self.make_runtime_mock(mocks, "docker")
        # Build a restricted PATH without helm while keeping standard POSIX utilities.
        filtered_dirs = [str(mocks)]
        for entry in os.environ["PATH"].split(os.pathsep):
            if entry and not (Path(entry) / "helm").exists():
                filtered_dirs.append(entry)
        env = dict(os.environ, PATH=os.pathsep.join(filtered_dirs), COMMAND_LOG=str(self.calls))
        with (self.deploy / ".env").open("a") as cfg:
            cfg.write('\nexport ORCHESTRATOR_STATIC_NODES="node1=192.0.2.1"\nexport ENABLE_WEBHOOK=true\n')

        script = self.deploy / "deploy.sh"
        original = script.read_text()
        stubs = '\nbuild_and_push_dockerfiles() { printf "build\\n" >> "$COMMAND_LOG"; }\n'
        script.write_text(original.replace('\nmain "$@"', stubs + '\nmain "$@"'))

        for args in (("--type", "k8s"), ("--type", "k8s", "deploy-webhook")):
            with self.subTest(args=args):
                self.calls.write_text("")
                result = subprocess.run(["bash", str(script), *args],
                                        env=env, capture_output=True, text=True, timeout=30)
                self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertIn("helm", result.stdout)
                self.assertEqual(self.calls.read_text(), "")

    def test_init_client_validates_huge_pages_switch(self):
        shutil.copy2(DEPLOY / "init-client.sh", self.deploy / "init-client.sh")
        (self.deploy / ".env").write_text("export E2B_USE_HUGE_PAGES=invalid\n")
        result = subprocess.run(["bash", str(self.deploy / "init-client.sh")],
                                capture_output=True, text=True, timeout=15)
        self.assertEqual(result.returncode, 2, result.stdout + result.stderr)
        self.assertIn("E2B_USE_HUGE_PAGES", result.stderr)

    def test_init_client_skips_huge_pages_when_disabled(self):
        script = (DEPLOY / "init-client.sh").read_text()
        self.assertIn('if [ "${E2B_USE_HUGE_PAGES:-}" = "false" ]; then', script)
        self.assertIn("[hugepages] E2B_USE_HUGE_PAGES=false，跳过大页预留", script)
        # Ensure the hugepages branch closes before dnsmasq setup.
        skip_pos = script.index('if [ "${E2B_USE_HUGE_PAGES:-}" = "false" ]; then')
        dnsmasq_pos = script.index("# dnsmasq配置")
        self.assertIn("systemctl enable e2b-hugepages.service 2>/dev/null || true\nfi",
                      script[skip_pos:dnsmasq_pos])

    def test_firecracker_no_seccomp_wiring_and_rendering(self):
        env_text = (DEPLOY / ".env").read_text()
        self.assertRegex(env_text, r"(?m)^export E2B_FC_NO_SECCOMP=false\b")
        self.assertNotIn("FIRECRACKER_SECCOMP", env_text)
        deploy_text = (DEPLOY / "deploy.sh").read_text()
        env_vars = re.search(r"local env_vars='(.*?)'", deploy_text, re.S).group(1).split()
        self.assertIn("$E2B_FC_NO_SECCOMP", env_vars)
        self.assertNotIn("$FIRECRACKER_SECCOMP", env_vars)
        hcl = (DEPLOY / "nomad/template-manager.hcl").read_text()
        self.assertRegex(hcl, r'(?m)^\s+E2B_FC_NO_SECCOMP\s+= "\$\{E2B_FC_NO_SECCOMP\}"$')
        self.assertNotIn("FIRECRACKER_SECCOMP", hcl)
        if shutil.which("envsubst"):
            render = re.search(r"(?ms)^render_hcl_files\(\) \{.*?^\}", deploy_text).group(0)
            env = dict(os.environ, SCRIPT_DIR=str(self.deploy), E2B_FC_NO_SECCOMP="true")
            subprocess.run(["bash", "-c", "set -eu; info() { :; }\n" + render + "\nrender_hcl_files"],
                           env=env, check=True)
            rendered = (self.deploy / "rendered/template-manager.hcl").read_text()
            self.assertRegex(rendered, r'(?m)^\s+E2B_FC_NO_SECCOMP\s+= "true"$')

    def test_systemd_unit_drains_before_signalling_the_sandboxes(self):
        unit = (DEPLOY / "e2b-orchestrator.service").read_text()
        # Only the orchestrator gets the first SIGTERM and has 10 minutes to drain. The cgroup gets SIGTERM after that:
        # KillMode=mixed would SIGKILL what is left, before the orchestrator can disconnect the NBD devices.
        self.assertRegex(unit, r"(?m)^ExecStop=-/bin/sh -c 'kill -TERM \$MAINPID && exec timeout 600 tail --pid=\$MAINPID ")
        self.assertNotRegex(unit, r"(?m)^KillMode=")
        self.assertRegex(unit, r"(?m)^KillSignal=SIGTERM$")

    def test_build_start_checks_kubectl_and_helm_before_mutating_host(self):
        build_text = (DEPLOY / "build.sh").read_text()
        start_fn = re.search(r"(?ms)^start\(\) \{.*?^\}", build_text).group(0)
        e2b_dir = self.work / "e2b-infra"
        e2b_dir.mkdir()
        (e2b_dir / "init-client.sh").write_text(
            '#!/bin/bash\nprintf "init-client\\n" >> "$COMMAND_LOG"\n'
        )
        for missing in ("helm", "kubectl"):
            with self.subTest(missing=missing):
                mocks = self.work / f"mocks-start-no-{missing}"
                mocks.mkdir()
                (mocks / "systemctl").write_text(
                    '#!/bin/bash\nprintf "systemctl %s\\n" "$*" >> "$COMMAND_LOG"\n'
                )
                (mocks / "systemctl").chmod(0o755)
                if missing != "kubectl":
                    (mocks / "kubectl").write_text("#!/bin/bash\nexit 0\n")
                    (mocks / "kubectl").chmod(0o755)
                if missing != "helm":
                    (mocks / "helm").write_text("#!/bin/bash\nexit 0\n")
                    (mocks / "helm").chmod(0o755)
                filtered_dirs = [str(mocks)]
                for entry in os.environ["PATH"].split(os.pathsep):
                    if entry and not (Path(entry) / "helm").exists() and not (Path(entry) / "kubectl").exists():
                        filtered_dirs.append(entry)
                self.calls.write_text("")
                env = dict(
                    os.environ,
                    PATH=os.pathsep.join(filtered_dirs),
                    COMMAND_LOG=str(self.calls),
                    E2B_DIR=str(e2b_dir),
                    HOST_IP="192.0.2.1",
                    DEPLOY_MODE="k8s",
                )
                runner = (
                    "set -eu\n"
                    'info() { :; }\n'
                    'error() { printf "ERROR: %s\\n" "$*" >&2; exit 1; }\n'
                    'deploy_harbor() { printf "deploy_harbor\\n" >> "$COMMAND_LOG"; }\n'
                    + re.search(r"(?ms)^require_k8s_tools\(\) \{.*?^\}", build_text).group(0)
                    + "\n"
                    + start_fn
                    + "\nstart\n"
                )
                result = subprocess.run(
                    ["bash", "-c", runner],
                    env=env, capture_output=True, text=True, timeout=15,
                )
                self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertIn(missing, result.stderr)
                self.assertEqual(self.calls.read_text(), "")

    def test_build_full_script_combined_k8s_actions_fail_fast_without_host_mutation(self):
        # Full-script regression for --stop --start and --install --start in K8s mode
        # when kubectl or helm is missing: must exit non-zero before stop/apt-get/
        # kubectl delete/helm uninstall/systemctl/mkdir dep, while standalone --stop,
        # Nomad mode, and --help keep working.
        def build_filtered_path(mocks_dir, exclude_cmds):
            dirs = [str(mocks_dir)]
            for entry in os.environ["PATH"].split(os.pathsep):
                if not entry:
                    continue
                if any((Path(entry) / cmd).exists() for cmd in exclude_cmds):
                    continue
                dirs.append(entry)
            return os.pathsep.join(dirs)

        def write_logger_mock(mocks_dir, name, exit_code=0):
            p = mocks_dir / name
            p.write_text(
                '#!/bin/bash\n'
                'printf "%s %s\\n" "${0##*/}" "$*" >> "$COMMAND_LOG"\n'
                f'exit {exit_code}\n'
            )
            p.chmod(0o755)

        def prepare_build_workspace(tag):
            ws = self.work / f"build-ws-{tag}"
            ws.mkdir()
            for name in ("build.sh", "common.sh", ".env"):
                shutil.copy2(DEPLOY / name, ws / name)
            with (ws / ".env").open("a") as cfg:
                cfg.write('\nexport ORCHESTRATOR_STATIC_NODES="node1=192.0.2.1"\n')
            return ws

        for missing in ("kubectl", "helm"):
            for cli_args in (
                ("--k8s", "--stop", "--start"),
                ("--k8s", "--install", "--start"),
                ("--k8s", "--install"),
                ("--k8s", "--start"),
            ):
                with self.subTest(missing=missing, cli_args=cli_args):
                    ws = prepare_build_workspace(f"{missing}-{'-'.join(a.strip('-') for a in cli_args)}")
                    mocks = self.work / f"mocks-full-{missing}-{'-'.join(a.strip('-') for a in cli_args)}"
                    mocks.mkdir()
                    for cmd in ("docker", "systemctl", "apt-get", "yum", "dnf"):
                        write_logger_mock(mocks, cmd)
                    if missing != "kubectl":
                        write_logger_mock(mocks, "kubectl")
                    if missing != "helm":
                        write_logger_mock(mocks, "helm")
                    calls = ws / "calls.log"
                    calls.touch()
                    env = dict(
                        os.environ,
                        PATH=build_filtered_path(mocks, ("kubectl", "helm")),
                        COMMAND_LOG=str(calls),
                    )
                    res = subprocess.run(
                        ["bash", str(ws / "build.sh"), *cli_args],
                        env=env, capture_output=True, text=True, timeout=20,
                    )
                    self.assertNotEqual(res.returncode, 0, res.stdout + res.stderr)
                    self.assertIn(missing, res.stdout + res.stderr)
                    self.assertEqual(calls.read_text(), "", f"unexpected host calls: {calls.read_text()}")
                    self.assertFalse((ws / "dep").exists(), "dep dir must not be created when preflight fails")

        # --help must succeed without kubectl/helm and without creating dep/.
        ws_help = prepare_build_workspace("help")
        mocks_help = self.work / "mocks-full-help"
        mocks_help.mkdir()
        res_help = subprocess.run(
            ["bash", str(ws_help / "build.sh"), "--help"],
            env=dict(os.environ, PATH=build_filtered_path(mocks_help, ("kubectl", "helm"))),
            capture_output=True, text=True, timeout=15,
        )
        self.assertEqual(res_help.returncode, 0, res_help.stdout + res_help.stderr)
        self.assertFalse((ws_help / "dep").exists())

        # Standalone --k8s --stop without helm/kubectl must still reach stop() (not blocked by start/install gate).
        ws_stop = prepare_build_workspace("k8s-stop")
        mocks_stop = self.work / "mocks-full-k8s-stop"
        mocks_stop.mkdir()
        for cmd in ("docker", "systemctl"):
            write_logger_mock(mocks_stop, cmd)
        calls_stop = ws_stop / "calls.log"
        calls_stop.touch()
        res_stop = subprocess.run(
            ["bash", str(ws_stop / "build.sh"), "--k8s", "--stop"],
            env=dict(os.environ, PATH=build_filtered_path(mocks_stop, ("kubectl", "helm")), COMMAND_LOG=str(calls_stop)),
            capture_output=True, text=True, timeout=20,
        )
        self.assertIn("[Action] 停止服务...", res_stop.stdout + res_stop.stderr)

        # Nomad mode --start without kubectl/helm must not fail on K8s tool check.
        ws_nomad = prepare_build_workspace("nomad-start")
        mocks_nomad = self.work / "mocks-full-nomad-start"
        mocks_nomad.mkdir()
        for cmd in ("docker", "systemctl"):
            write_logger_mock(mocks_nomad, cmd)
        res_nomad = subprocess.run(
            ["bash", str(ws_nomad / "build.sh"), "--start"],
            env=dict(os.environ, PATH=build_filtered_path(mocks_nomad, ("kubectl", "helm"))),
            capture_output=True, text=True, timeout=20,
        )
        self.assertIn("[Action] 启动服务...", res_nomad.stdout + res_nomad.stderr)
        self.assertNotIn("K8S 模式需要", res_nomad.stdout + res_nomad.stderr)


if __name__ == "__main__":
    unittest.main()
