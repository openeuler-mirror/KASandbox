"""Exercise installer CLI parsing without running deployment actions."""

import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest


DEPLOY_DIR = Path(__file__).resolve().parents[1]


class BuildCliTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="issue43-cli-")
        self.addCleanup(self.temp.cleanup)
        self.base = Path(self.temp.name)
        self.install = self.base / "install with spaces"
        self.install.mkdir()
        self.record = self.base / "actions"
        self.env = dict(os.environ, CLI_ACTIONS=str(self.record), LC_ALL="C")
        shutil.copy2(DEPLOY_DIR / "common.sh", self.install / "common.sh")
        (self.install / ".env").write_text("SERVER_IPS=192.0.2.1\nDEPLOY_MODE=nomad\n")
        script = (DEPLOY_DIR / "build.sh").read_text()
        # Keep the real parser and dispatch. Stub the runtime and actions so
        # these tests are also safe against the old CLI that accepted --make.
        stubs = '''
set_container_runtime() { printf 'runtime\\n' >> "$CLI_ACTIONS"; }
start() { printf 'start\\n' >> "$CLI_ACTIONS"; }
make_images() { printf 'make\\n' >> "$CLI_ACTIONS"; }
'''
        marker = "PARSED_ARGUMENTS=$(getopt"
        self.assertEqual(script.count(marker), 1)
        self.script = self.install / "build.sh"
        self.script.write_text(script.replace(marker, stubs + marker, 1))

    def run_cli(self, *args):
        return subprocess.run(["bash", str(self.script), *args], cwd=self.base,
                              env=self.env, capture_output=True, text=True, timeout=10)

    def test_removed_make_option_fails_before_any_action(self):
        for args in [("--make", "ubuntu:22.04"),
                     ("--make=ubuntu:22.04",),
                     ("--start", "--make", "ubuntu:22.04"),
                     ("--help", "--make", "ubuntu:22.04")]:
            with self.subTest(args=args):
                result = self.run_cli(*args)
                self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertIn("unrecognized option", result.stderr)
                self.assertIn("--make", result.stderr)
                self.assertFalse(self.record.exists(), "An action ran before argument rejection")

    def test_help_and_no_arguments_do_not_require_runtime(self):
        for args in [(), ("--help",), ("-h",)]:
            with self.subTest(args=args):
                result = self.run_cli(*args)
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertIn("--install", result.stdout)
                self.assertIn("--deploy", result.stdout)
                self.assertNotIn("--make", result.stdout)
                self.assertFalse(self.record.exists())

    def test_start_still_initializes_runtime_and_dispatches(self):
        result = self.run_cli("--start")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(self.record.read_text().splitlines(), ["runtime", "start"])

    def test_install_without_container_runtime(self):
        # Hide docker and nerdctl from the real set_container_runtime. Nomad
        # installs docker itself; K8s and the other actions still need one.
        # kubectl and helm, which K8s checks for first, are there.
        stubs = '''
command() { case "${2:-}" in docker|nerdctl) return 1 ;; kubectl|helm) return 0 ;; esac; builtin command "$@"; }
install() { printf 'install %s\\n' "$DOCKER_CMD" >> "$CLI_ACTIONS"; }
start() { printf 'start\\n' >> "$CLI_ACTIONS"; }
'''
        script = (DEPLOY_DIR / "build.sh").read_text()
        marker = "PARSED_ARGUMENTS=$(getopt"
        self.script.write_text(script.replace(marker, stubs + marker, 1))
        for mode, action, expected in (("nomad", "--install", "install docker\n"),
                                       ("k8s", "--install", None),
                                       ("nomad", "--start", None)):
            with self.subTest(mode=mode, action=action):
                self.record.unlink(missing_ok=True)
                (self.install / ".env").write_text(f"SERVER_IPS=192.0.2.1\nDEPLOY_MODE={mode}\n")
                result = self.run_cli(action)
                if expected:
                    self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                    self.assertEqual(self.record.read_text(), expected)
                else:
                    self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
                    self.assertIn("未检测到可用的容器运行时", result.stdout + result.stderr)
                    self.assertFalse(self.record.exists())


if __name__ == "__main__":
    unittest.main()
