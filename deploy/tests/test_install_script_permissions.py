"""Run the actual installer functions with 0644 helpers and no host changes.

python3 -m unittest discover -s deploy/tests -p 'test_install_script_permissions.py' -v
"""

import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest


DEPLOY_DIR = Path(__file__).resolve().parents[1]


class InstallScriptPermissionsTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="issue38-test-")
        self.addCleanup(self.temp.cleanup)
        self.base = Path(self.temp.name)
        self.install = self.base / "install with spaces"
        self.install.mkdir()
        self.caller = self.base / "unrelated caller"
        self.caller.mkdir()
        self.record = self.base / "installer-args"
        self.env = dict(os.environ, INSTALL_ARGS=str(self.record), STUB_EXIT_CODE="0")
        # Load real functions/initialization, omitting CLI action dispatch so the
        # test cannot install packages or touch host services.
        script = (DEPLOY_DIR / "build.sh").read_text()
        self.library = script[:script.index("PARSED_ARGUMENTS=$(getopt")]
        shutil.copy2(DEPLOY_DIR / "common.sh", self.install / "common.sh")
        (self.install / ".env").write_text(
            "SERVER_IPS=192.0.2.1\nCONSUL_VERSION=1.21.4\nNOMAD_VERSION=1.10.4\n")
        self.runner = self.install / "build-test.sh"

    def helper(self, service):
        path = self.install / f"install-{service}.sh"
        # Bash-specific syntax ensures the explicit interpreter supports these
        # scripts, while 0644 reproduces the old RPM's missing execution bits.
        path.write_text('#!/bin/bash\nargs=("$@")\n'
                        'printf "%s\\n" "${args[@]}" > "$INSTALL_ARGS"\n'
                        'exit "$STUB_EXIT_CODE"\n')
        path.chmod(0o644)
        return path

    def run_installer(self, service):
        self.runner.write_text(self.library + f"\ninstall_{service}\n"
                               'printf "INSTALL-COMPLETE\\n"\n')
        return subprocess.run(["bash", str(self.runner)], cwd=self.caller,
                              env=self.env, capture_output=True, text=True, timeout=10)

    def test_0644_helpers_run_from_another_directory(self):
        for service, version in (("consul", "1.21.4"), ("nomad", "1.10.4")):
            with self.subTest(service=service):
                path = self.helper(service)
                self.assertEqual(path.stat().st_mode & 0o777, 0o644)
                # A same-name file in CWD must not shadow the packaged helper.
                decoy = self.caller / path.name
                decoy.write_text("#!/bin/bash\nexit 99\n")
                decoy.chmod(0o755)
                result = self.run_installer(service)
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertEqual(self.record.read_text().splitlines(), ["--version", version])
                self.assertIn("INSTALL-COMPLETE", result.stdout)

    def test_installer_failure_stops_the_deployment(self):
        for service in ("consul", "nomad"):
            with self.subTest(service=service):
                self.helper(service)
                self.env["STUB_EXIT_CODE"] = "7"
                result = self.run_installer(service)
                self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
                self.assertIn(f"{service.capitalize()} 安装失败", result.stdout)
                self.assertNotIn("INSTALL-COMPLETE", result.stdout)

    def test_missing_installer_is_reported_as_failure(self):
        for service in ("consul", "nomad"):
            with self.subTest(service=service):
                result = self.run_installer(service)
                self.assertEqual(result.returncode, 1)
                self.assertIn(f"install-{service}.sh", result.stderr)
                self.assertNotIn("INSTALL-COMPLETE", result.stdout)


if __name__ == "__main__":
    unittest.main()
