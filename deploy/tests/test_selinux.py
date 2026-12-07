"""Isolated deployment checks; no host SELinux commands or config writes."""

import os
from pathlib import Path
import re
import shlex
import subprocess
import tempfile
import unittest


DEPLOY = Path(__file__).resolve().parents[1]


def function_source(filename, name):
    source = (DEPLOY / filename).read_text()
    return re.search(r"^" + name + r"\(\) \{\n.*?^\}", source, re.M | re.S).group()


class SELinuxDeploymentTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="selinux deploy test-")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.config = self.root / "config"
        self.backup = self.root / "config.e2b.bak"
        self.calls = self.root / "calls"
        self.original = "# SELINUX=disabled\nSELINUX=enforcing\nSELINUXTYPE=targeted\n"
        self.config.write_text(self.original)
        self.config.chmod(0o640)

    def run_function(self, name="configure_selinux", state="Enforcing", extra=""):
        filename = "build.sh" if name == "configure_selinux" else "check-env.sh"
        source = function_source(filename, name)
        # Replace only the fixed config path in the extracted function. All real
        # file operations stay inside the temporary directory, including backup.
        source = source.replace('"/etc/selinux/config"', shlex.quote(str(self.config)))
        source = source.replace("' /etc/selinux/config", "' " + shlex.quote(str(self.config)))
        script = """
set -u
info() { echo "INFO $*"; }
ok() { echo "OK $*"; }
warn() { echo "WARN $*"; }
error() { echo "ERROR $*"; exit 1; }
getenforce() { echo "$MOCK_STATE"; }
setenforce() { echo "$*" >> "$MOCK_CALLS"; return 0; }
WARN_COUNT=0
""" + source + "\n" + extra + "\n" + name + '\nprintf "warnings=%s\\n" "$WARN_COUNT"\n'
        return subprocess.run(
            ["bash", "-c", script], capture_output=True, text=True,
            env={**os.environ, "MOCK_STATE": state, "MOCK_CALLS": str(self.calls)},
            timeout=10,
        )

    def assert_ok(self, result):
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)

    def test_enforcing_persists_and_preserves_original(self):
        self.assert_ok(self.run_function())
        self.assertEqual(self.config.read_text(), self.original.replace("SELINUX=enforcing", "SELINUX=permissive"))
        self.assertEqual(self.backup.read_text(), self.original)
        self.assertEqual(self.config.stat().st_mode & 0o777, 0o640)
        self.assertEqual(self.calls.read_text(), "0\n")

    def test_reinstall_keeps_first_backup(self):
        self.assert_ok(self.run_function())
        original_stat = self.config.stat()
        self.assert_ok(self.run_function(state="Permissive"))
        self.assertEqual(self.backup.read_text(), self.original)
        self.assertEqual(self.config.stat().st_mtime_ns, original_stat.st_mtime_ns)
        self.assertEqual(self.calls.read_text(), "0\n")

    def test_existing_backup_is_not_overwritten(self):
        self.backup.write_text("first backup\n")
        self.assert_ok(self.run_function())
        self.assertEqual(self.backup.read_text(), "first backup\n")
        self.assertIn("SELINUX=permissive\n", self.config.read_text())

    def test_disabled_boot_config_is_preserved(self):
        original = self.original.replace("SELINUX=enforcing", "SELINUX=disabled")
        self.config.write_text(original)
        self.assert_ok(self.run_function(state="Disabled"))
        self.assertEqual(self.config.read_text(), original)
        self.assertFalse(self.backup.exists())
        self.assertFalse(self.calls.exists())

    def test_permissive_runtime_with_enforcing_boot_is_persisted(self):
        self.assert_ok(self.run_function(state="Permissive"))
        self.assertIn("SELINUX=permissive\n", self.config.read_text())
        self.assertFalse(self.calls.exists())

    def test_disabled_runtime_does_not_call_setenforce(self):
        self.assert_ok(self.run_function(state="Disabled"))
        self.assertIn("SELINUX=permissive\n", self.config.read_text())
        self.assertFalse(self.calls.exists())

    def test_missing_assignment_is_added(self):
        original = "# SELINUX=enforcing\nSELINUXTYPE=targeted"
        self.config.write_text(original)
        self.assert_ok(self.run_function())
        self.assertEqual(self.config.read_text(), original + "\nSELINUX=permissive\n")
        self.assertEqual(self.backup.read_text(), original)

    def test_symlink_is_preserved(self):
        target = self.root / "actual config"
        self.config.rename(target)
        self.config.symlink_to(target)
        self.assert_ok(self.run_function())
        self.assertTrue(self.config.is_symlink())
        self.assertIn("SELINUX=permissive\n", target.read_text())
        self.assertEqual(self.backup.read_text(), self.original)

    def test_quoted_modes_and_comments(self):
        for mode in ("permissive", "disabled"):
            with self.subTest(mode=mode):
                original = "  SELINUX = '" + mode + "' # keep this\nSELINUXTYPE=targeted\n"
                self.config.write_text(original)
                self.assert_ok(self.run_function(state="Permissive"))
                self.assertEqual(self.config.read_text(), original)
                self.assertFalse(self.backup.exists())

    def test_backup_failure_aborts_without_changing_config(self):
        result = self.run_function(extra="cp() { return 1; }")
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(self.config.read_text(), self.original)
        self.assertFalse(self.calls.exists())

    def test_config_write_failure_aborts(self):
        result = self.run_function(extra="sed() { return 1; }")
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(self.config.read_text(), self.original)
        self.assertEqual(self.backup.read_text(), self.original)
        self.assertFalse(self.calls.exists())

    def test_runtime_failure_aborts(self):
        result = self.run_function(extra="setenforce() { return 1; }")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("切换 SELinux", result.stdout)

    def test_missing_config_when_enabled_aborts(self):
        self.config.unlink()
        result = self.run_function()
        self.assertNotEqual(result.returncode, 0)
        self.assertFalse(self.calls.exists())

    def test_missing_tools_skips_config(self):
        result = self.run_function(extra="""
command() {
    if [ "$*" = '-v getenforce' ]; then return 1; fi
    builtin command "$@"
}
""")
        self.assert_ok(result)
        self.assertEqual(self.config.read_text(), self.original)
        self.assertFalse(self.calls.exists())

    def test_check_accepts_permissive_and_disabled(self):
        for state, mode in (("Permissive", "permissive"), ("Disabled", "disabled")):
            with self.subTest(state=state):
                self.config.write_text("SELINUX=" + mode + "\n")
                result = self.run_function("check_selinux", state)
                self.assert_ok(result)
                self.assertIn("warnings=0", result.stdout)
                self.assertFalse(self.calls.exists())

    def test_check_warns_for_reboot_to_enforcing(self):
        result = self.run_function("check_selinux", "Permissive")
        self.assert_ok(result)
        self.assertIn("开机配置: enforcing", result.stdout)
        self.assertIn("warnings=1", result.stdout)
        self.assertEqual(self.config.read_text(), self.original)


if __name__ == "__main__":
    unittest.main()
