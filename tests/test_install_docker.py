"""Exercise Docker installation with all system writes redirected to a temporary tree.

Run with: python3 tests/test_install_docker.py
"""

import io
import os
from pathlib import Path
import pty
import re
import subprocess
import tarfile
import tempfile
import unittest


REPO = Path(__file__).resolve().parents[1]
BINARIES = (
    "docker", "dockerd", "docker-init", "docker-proxy", "containerd",
    "containerd-shim", "containerd-shim-runc-v2", "ctr", "runc", "docker-extra-test",
)


class InstallDockerTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="kas-docker-install-")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.bin_dir = self.root / "usr/bin"
        self.compose = self.root / "usr/local/bin/docker-compose"
        self.unit = self.root / "etc/systemd/system/docker.service"
        self.dep = self.root / "dep"
        self.mock_bin = self.root / "mock-bin"
        self.log = self.root / "calls.log"
        self.service_state = "not-found"
        self.daemon_version = ""
        for directory in (
            self.bin_dir, self.compose.parent, self.unit.parent,
            self.root / "usr/lib/systemd/system", self.dep, self.mock_bin,
        ):
            directory.mkdir(parents=True, exist_ok=True)

        # Keep the real CLI parser and installer; redirect only installation targets.
        source = (REPO / "deploy/build.sh").read_text()
        match = re.search(r"^install_docker\(\) \{\n.*?^\}", source, re.M | re.S)
        installer = match.group()
        for original, redirected in (
            ("/usr/bin/", f"{self.bin_dir}/"),
            ("/usr/local/bin/docker-compose", str(self.compose)),
            ("/etc/systemd/system/docker.service", str(self.unit)),
            ("/usr/lib/systemd/system/docker.service", str(self.root / "usr/lib/systemd/system/docker.service")),
        ):
            installer = installer.replace(original, redirected)
        self.script = self.root / "build.sh"
        self.script.write_text(source[:match.start()] + installer + source[match.end():])
        (self.root / "common.sh").write_text((REPO / "deploy/common.sh").read_text())
        (self.root / ".env").write_text("export SERVER_IPS=192.0.2.1\nexport DEPLOY_MODE=nomad\n")

        self.binary_content = b"#!/bin/sh\nprintf 'Docker version 25.0.5, build test\\n'\n"
        with tarfile.open(self.dep / "docker-25.0.5.tgz", "w:gz") as archive:
            for binary in BINARIES:
                member = tarfile.TarInfo(f"docker/{binary}")
                member.mode = 0o755
                member.size = len(self.binary_content)
                archive.addfile(member, io.BytesIO(self.binary_content))
        for arch in ("x86_64", "aarch64"):
            (self.dep / f"docker-compose-linux-{arch}").write_text(
                "#!/bin/sh\nprintf 'Docker Compose version v2.40.2\\n'\n"
            )
        for command in ("apt-get", "yum"):
            path = self.mock_bin / command
            path.write_text(f'#!/bin/sh\nprintf "%s\\n" "{command} $*" >> "$INSTALL_TEST_LOG"\n')
            path.chmod(0o755)
        systemctl = self.mock_bin / "systemctl"
        systemctl.write_text('''#!/bin/sh
printf '%s\\n' "systemctl $*" >> "$INSTALL_TEST_LOG"
if [ "$1" = show ]; then
    printf '%s\\n' "$INSTALL_TEST_SERVICE_STATE"
fi
''')
        systemctl.chmod(0o755)
        dockerd = self.mock_bin / "dockerd"
        dockerd.write_text('''#!/bin/sh
if [ -z "$INSTALL_TEST_DAEMON_VERSION" ]; then exit 1; fi
printf 'Docker version %s, build test\\n' "$INSTALL_TEST_DAEMON_VERSION"
''')
        dockerd.chmod(0o755)

    def invoke(self, *args, reply=None):
        env = dict(os.environ, PATH=f"{self.mock_bin}:/usr/bin:/bin",
                   DOCKER_CMD=str(self.bin_dir / "docker"),
                   DOCKER_COMPOSE_CMD=str(self.compose), INSTALL_TEST_LOG=str(self.log),
                   INSTALL_TEST_SERVICE_STATE=self.service_state,
                   INSTALL_TEST_DAEMON_VERSION=self.daemon_version)
        self.unit_before = self.unit.read_bytes() if self.unit.exists() else None
        command = ["bash", "--noprofile", "--norc", str(self.script), *args]
        if reply is None:
            return subprocess.run(command, env=env, stdin=subprocess.DEVNULL,
                                  capture_output=True, text=True, timeout=15)
        master, slave = pty.openpty()
        try:
            process = subprocess.Popen(command, env=env, stdin=slave,
                                       stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
            try:
                os.write(master, reply)
                output, _ = process.communicate(timeout=15)
            finally:
                if process.poll() is None:
                    process.kill()
                    process.communicate()
            return subprocess.CompletedProcess(command, process.returncode, output, "")
        finally:
            os.close(master)
            os.close(slave)

    def assert_no_installation(self):
        calls = self.log.read_text().splitlines() if self.log.exists() else []
        mutations = [call for call in calls if call != "systemctl show --property=LoadState --value docker.service"]
        self.assertEqual(mutations, [], "package installation or service mutation occurred")
        self.assertEqual(self.unit.read_bytes() if self.unit.exists() else None, self.unit_before)
        self.assertFalse((self.dep / "docker").exists())

    def assert_installed(self, result):
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        for binary in BINARIES:
            self.assertEqual((self.bin_dir / binary).read_bytes(), self.binary_content)
        self.assertTrue(os.access(self.compose, os.X_OK))
        self.assertIn("systemctl restart docker", self.log.read_text())

    def test_fresh_installation(self):
        result = self.invoke("--deploy", "docker", reply=b"y\n")
        self.assertIn("是否安装 Docker 和 Docker Compose", result.stdout)
        self.assert_installed(result)

    def test_matching_service_skips_without_prompt_or_installation_packages(self):
        self.service_state = "loaded"
        self.daemon_version = "25.0.5"
        self.unit.write_text("existing Docker unit")
        (self.bin_dir / "docker").write_text("existing Docker client")
        self.compose.write_text("existing Compose")
        for path in self.dep.iterdir():
            path.unlink()
        result = self.invoke("--deploy", "docker", reply=b"y\n")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn("版本 25.0.5 满足最低版本 20.10.10", result.stdout)
        self.assertNotIn("是否安装", result.stdout)
        self.assertNotIn("手动升级", result.stdout)
        self.assertEqual((self.bin_dir / "docker").read_text(), "existing Docker client")
        self.assertEqual(self.compose.read_text(), "existing Compose")
        self.assert_no_installation()

    def test_minimum_and_newer_versions_skip_installation(self):
        self.service_state = "loaded"
        for version in ("20.10.10", "20.10.11", "20.10.100", "20.11.0", "24.0.9", "25.0.50", "26.1.0"):
            with self.subTest(version=version):
                self.daemon_version = version
                result = self.invoke("--deploy", "docker", reply=b"y\n")
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertIn(f"版本 {version} 满足最低版本 20.10.10", result.stdout)
                self.assertNotIn("是否安装", result.stdout)
                self.assert_no_installation()

    def test_existing_service_with_older_version_prompts_and_can_skip(self):
        self.service_state = "loaded"
        for version in ("20.10.9", "20.9.99", "19.03.15", "9.99.99"):
            with self.subTest(version=version):
                self.daemon_version = version
                result = self.invoke("--deploy", "docker", reply=b"n\n")
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertIn(f"当前版本：{version}", result.stdout)
                self.assertIn("是否安装", result.stdout)
                self.assertIn("手动升级", result.stdout)
                self.assert_no_installation()

    def test_version_mismatch_can_be_confirmed_for_installation(self):
        self.service_state = "loaded"
        self.daemon_version = "20.10.9"
        self.unit.write_text("existing Docker unit")
        result = self.invoke("--deploy", "docker", reply=b"yes\n")
        self.assert_installed(result)
        self.assertEqual(self.unit.read_text(), "existing Docker unit")

    def test_matching_version_without_service_still_prompts(self):
        self.daemon_version = "25.0.5"
        result = self.invoke("--deploy", "docker", reply=b"n\n")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn("是否安装", result.stdout)
        self.assert_no_installation()

    def test_unreadable_daemon_version_still_prompts(self):
        self.service_state = "loaded"
        result = self.invoke("--deploy", "docker", reply=b"n\n")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn("当前版本：无法读取", result.stdout)
        self.assertIn("是否安装", result.stdout)
        self.assert_no_installation()

    def test_existing_runtime_files_are_skipped_without_input(self):
        for binary in BINARIES:
            with self.subTest(binary=binary):
                path = self.bin_dir / binary
                path.write_text("existing runtime")
                result = self.invoke("--deploy", "docker")
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertIn("已跳过 Docker 和 Docker Compose 安装", result.stdout)
                self.assertIn("手动升级", result.stdout)
                self.assertEqual(path.read_text(), "existing runtime")
                self.assertFalse(self.compose.exists())
                self.assert_no_installation()
                path.unlink()

    def test_existing_compose_is_not_overwritten(self):
        self.compose.write_text("existing compose")
        result = self.invoke("--deploy", "docker")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(self.compose.read_text(), "existing compose")
        self.assert_no_installation()

    def test_dangling_runtime_symlink_is_not_overwritten(self):
        path = self.bin_dir / "containerd"
        path.symlink_to(self.root / "missing-containerd")
        result = self.invoke("--deploy", "docker")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertTrue(path.is_symlink())
        self.assert_no_installation()

    def test_enter_no_and_eof_skip_installation_with_upgrade_instructions(self):
        path = self.bin_dir / "containerd"
        path.write_text("existing containerd")
        for reply in (b"\n", b"n\n", b"\x04"):
            with self.subTest(reply=reply):
                result = self.invoke("--deploy", "docker", reply=reply)
                self.assertEqual(result.returncode, 0, result.stdout)
                self.assertIn("已跳过 Docker 和 Docker Compose 安装", result.stdout)
                self.assertIn("手动升级", result.stdout)
                self.assertIn("docker info", result.stdout)
                self.assertIn("docker-compose --version", result.stdout)
                self.assertNotIn("部署完成", result.stdout)
                self.assertEqual(path.read_text(), "existing containerd")
                self.assert_no_installation()

    def test_explicit_interactive_confirmation_allows_overwrite(self):
        for reply in (b"y\n", b"yes\n", b"Y\n", b"YES\n"):
            with self.subTest(reply=reply):
                (self.bin_dir / "containerd").write_text("existing containerd")
                result = self.invoke("--deploy", "docker", reply=reply)
                self.assertIn("是否安装 Docker 和 Docker Compose", result.stdout)
                self.assert_installed(result)

    def test_skip_does_not_require_installation_packages(self):
        for path in self.dep.iterdir():
            path.unlink()
        result = self.invoke("--deploy", "docker", reply=b"n\n")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn("手动升级", result.stdout)
        self.assert_no_installation()

    def test_fresh_machine_without_input_also_skips_installation(self):
        result = self.invoke("--deploy", "docker")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn("已跳过 Docker 和 Docker Compose 安装", result.stdout)
        self.assertFalse((self.bin_dir / "docker").exists())
        self.assert_no_installation()

    def test_overwrite_flag_is_removed(self):
        result = self.invoke("--help")
        self.assertEqual(result.returncode, 0)
        self.assertNotIn("--docker-overwrite", result.stdout)
        result = self.invoke("--deploy", "docker", "--docker-overwrite")
        self.assertNotEqual(result.returncode, 0)
        self.assert_no_installation()


if __name__ == "__main__":
    unittest.main()
