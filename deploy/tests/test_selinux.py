"""Isolated deployment checks; no host SELinux commands or config writes."""

import os
from pathlib import Path
import re
import shlex
import subprocess
import tempfile
import unittest
from unittest.mock import patch


DEPLOY = Path(__file__).resolve().parents[1]


def function_source(filename, name):
    path = DEPLOY / filename
    source = path.read_text()
    match = re.search(r"^" + re.escape(name) + r"\(\) \{\n.*?^\}", source, re.M | re.S)
    if match is None:
        raise ValueError(f"Function {name!r} not found in {path}")
    return match.group()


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
        if name == "check_selinux":
            source = function_source(filename, "check") + "\n" + source
        # Replace only the fixed config path in the extracted function. All real
        # file operations stay inside the temporary directory, including backup.
        source = source.replace('"/etc/selinux/config"', shlex.quote(str(self.config)))
        self.assertNotIn(
            "/etc/selinux/config", source,
            "config path substitution failed; refusing to touch host config",
        )
        script = """
set -u
info() { echo "INFO $*"; }
ok() { echo "OK $*"; }
warn() { echo "WARN $*"; }
fail() { echo "FAIL $*"; }
error() { echo "ERROR $*"; exit 1; }
getenforce() { echo "$MOCK_STATE"; }
setenforce() { echo "$*" >> "$MOCK_CALLS"; return 0; }
WARN_COUNT=0
FAIL_COUNT=0
RED= NC=
""" + source + "\n" + extra + "\n" + name + '''
printf "warnings=%s\\nfailures=%s\\n" "$WARN_COUNT" "$FAIL_COUNT"
exit "$FAIL_COUNT"
'''
        return subprocess.run(
            ["bash", "-c", script], capture_output=True, text=True,
            env={**os.environ, "MOCK_STATE": state, "MOCK_CALLS": str(self.calls)},
            timeout=10,
        )

    def assert_ok(self, result):
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)

    def test_missing_function_has_clear_error(self):
        with self.assertRaisesRegex(ValueError, r"Function 'missing_function' not found in .*build\.sh"):
            function_source("build.sh", "missing_function")

    def test_unsubstituted_host_path_refuses_to_execute(self):
        source = function_source("build.sh", "configure_selinux")
        for replacement in ("'/etc/selinux/config'", "/etc/selinux/config"):
            with self.subTest(replacement=replacement):
                unsafe_source = source.replace('"/etc/selinux/config"', replacement)
                with patch(__name__ + ".function_source", return_value=unsafe_source), \
                        patch(__name__ + ".subprocess.run") as run:
                    with self.assertRaisesRegex(AssertionError, "refusing to touch host config"):
                        self.run_function()
                    run.assert_not_called()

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
        for state in ("Enforcing", "Permissive"):
            with self.subTest(state=state):
                result = self.run_function(state=state)
                self.assertNotEqual(result.returncode, 0)
        self.assertFalse(self.calls.exists())

    def test_missing_config_when_disabled_is_allowed(self):
        self.config.unlink()
        for name in ("configure_selinux", "check_selinux"):
            with self.subTest(name=name):
                result = self.run_function(name, "Disabled")
                self.assert_ok(result)
                self.assertIn("warnings=0", result.stdout)
                self.assertIn("failures=0", result.stdout)
        self.assertFalse(self.config.exists())
        self.assertFalse(self.calls.exists())

    def test_config_read_failure_aborts(self):
        # Mock the reader because root can still read a file with mode 000.
        for name in ("configure_selinux", "check_selinux"):
            for state in ("Permissive", "Disabled"):
                with self.subTest(name=name, state=state):
                    result = self.run_function(name, state, extra="awk() { return 1; }")
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn("无法读取", result.stdout)
        self.assertEqual(self.config.read_text(), self.original)
        self.assertFalse(self.backup.exists())
        self.assertFalse(self.calls.exists())

    def test_getenforce_failure_aborts(self):
        for name in ("configure_selinux", "check_selinux"):
            with self.subTest(name=name):
                result = self.run_function(name, extra="getenforce() { return 1; }")
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("无法读取 SELinux 运行状态", result.stdout)
        self.assertEqual(self.config.read_text(), self.original)
        self.assertFalse(self.calls.exists())

    def test_unknown_runtime_state_aborts(self):
        for name in ("configure_selinux", "check_selinux"):
            with self.subTest(name=name):
                result = self.run_function(name, state="unknown")
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("无法识别 SELinux 运行状态: unknown", result.stdout)
        self.assertEqual(self.config.read_text(), self.original)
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

    def test_check_fails_for_missing_config_when_enabled(self):
        self.config.unlink()
        for state in ("Enforcing", "Permissive"):
            with self.subTest(state=state):
                result = self.run_function("check_selinux", state)
                self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
                self.assertIn("failures=1", result.stdout)
                self.assertIn("缺少", result.stdout)
                self.assertIn("安装将中止", result.stdout)
                self.assertNotIn("安装时会备份", result.stdout)
        self.assertFalse(self.calls.exists())

    def test_check_warns_for_missing_or_empty_assignment(self):
        for original in ("# SELINUX=enforcing\nSELINUXTYPE=targeted\n", "SELINUX=\n"):
            with self.subTest(original=original):
                self.config.write_text(original)
                result = self.run_function("check_selinux", "Permissive")
                self.assert_ok(result)
                self.assertIn("warnings=1", result.stdout)
                self.assertIn("开机配置: 未配置", result.stdout)
                self.assertIn("写入 SELINUX=permissive", result.stdout)
                self.assertEqual(self.config.read_text(), original)
        self.assertFalse(self.backup.exists())


if __name__ == "__main__":
    unittest.main()
