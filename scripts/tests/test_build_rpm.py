"""Run the RPM wrapper with real Git/rpmspec and isolated dependency stubs.

Run: PYTHONDONTWRITEBYTECODE=1 python3 -m unittest discover -s scripts/tests -v
No packages are installed and no network or system Go directories are accessed.
"""

from concurrent.futures import ThreadPoolExecutor
import hashlib
import io
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tarfile
import tempfile
import unittest


ROOT = Path(__file__).resolve().parents[2]


@unittest.skipUnless(shutil.which("rpmspec"), "needs rpmspec")
class BuildRPMTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="kasandbox-rpm-test-")
        self.addCleanup(self.temp.cleanup)
        self.work = Path(self.temp.name)
        self.project = self.work / "project"
        self.scripts = self.project / "scripts"
        self.scripts.mkdir(parents=True)
        for name in ("build-rpm.sh", "KASandbox.spec", "go-toolchains.sha256"):
            shutil.copy2(ROOT / "scripts" / name, self.scripts / name)
        self.script = self.scripts / "build-rpm.sh"
        (self.project / "go.mod").write_text("module test.invalid/rpm\n\ngo 1.25.4\n")
        for args in (("init", "-q"), ("add", "."),
                     ("-c", "user.name=Test", "-c", "user.email=test@example.invalid",
                      "commit", "-qm", "fixture")):
            subprocess.run(["git", *args], cwd=self.project, check=True, capture_output=True)

        self.mocks = self.work / "mocks"
        self.mocks.mkdir()
        self.scratch = self.work / "scratch"
        self.scratch.mkdir()
        self.output = self.work / "output"
        self.info = self.work / "build.json"
        self.downloads = self.work / "downloads"
        self.env = dict(os.environ, PATH=f"{self.mocks}:{os.environ['PATH']}",
                        TMPDIR=str(self.scratch), MOCK_INFO=str(self.info),
                        MOCK_DOWNLOADS=str(self.downloads), MOCK_ARCH="aarch64",
                        MOCK_GO_VERSION="1.25.4")
        for key in ("GOROOT", "GOARCH", "GOOS", "GOTOOLCHAIN"):
            self.env.pop(key, None)
        self.stub("go", 'echo "go version go${MOCK_GO_VERSION} linux/arm64"\n')
        self.stub("uname", 'echo "$MOCK_ARCH"\n')
        self.stub("rpm", 'if [ "${1:-}" = -qlp ]; then echo /opt/e2b-infra; fi\n')
        self.stub("dnf", 'echo "unexpected installation" >&2; exit 99\n')
        self.stub("gcc", "exit 0\n")
        self.stub("make", "exit 0\n")
        self.stub("curl", '''
printf '%s\\n' "$*" >> "$MOCK_DOWNLOADS"
if [ "${MOCK_DOWNLOAD_FAIL:-false}" = true ]; then exit 22; fi
if [ "${MOCK_MIRROR_FAIL:-false}" = true ] && [[ "$*" == *mirrors.aliyun.com* ]]; then exit 22; fi
while [ "$#" -gt 0 ]; do
    if [ "$1" = -o ]; then output="$2"; break; fi
    shift
done
cp "$MOCK_ARCHIVE" "$output"
''')
        # Query the real spec so a missing Release macro cannot be hidden by the stub.
        self.stub("rpmbuild", f'exec {sys.executable} "{self.work / "rpmbuild.py"}" "$@"\n')
        (self.work / "rpmbuild.py").write_text('''
import json, os
from pathlib import Path
import shutil, subprocess, sys, time
defines = []
args = sys.argv[1:]
for index, value in enumerate(args):
    if value == "--define": defines.extend([value, args[index + 1]])
top = Path(next(value.removeprefix("_topdir ") for value in defines if value.startswith("_topdir ")))
query = subprocess.check_output(["rpmspec", "-q", "--target", os.environ["MOCK_ARCH"],
    "--qf", "%{NAME} %{VERSION} %{RELEASE} %{ARCH}", *defines, args[-1]], text=True)
name, version, release, arch = query.split()
Path(os.environ["MOCK_INFO"]).write_text(json.dumps({
    "args": args, "workspace": str(top.parent), "mode": top.parent.stat().st_mode & 0o777,
    "go": shutil.which("go"), "goroot": os.environ.get("GOROOT"),
    "go_version": subprocess.check_output(["go", "version"], text=True).strip(),
    "gotoolchain": os.environ.get("GOTOOLCHAIN"),
}))
time.sleep(float(os.environ.get("MOCK_BUILD_DELAY", "0")))
if os.environ.get("MOCK_BUILD_FAIL") == "true": sys.exit(42)
rpm = top / "RPMS" / arch / f"{name}-{version}-{release}.{arch}.rpm"
rpm.parent.mkdir(parents=True, exist_ok=True)
rpm.write_text("test RPM")
if "-ba" in args and os.environ.get("MOCK_SKIP_SRPM") != "true":
    (top / "SRPMS" / f"{name}-{version}-{release}.src.rpm").write_text("test SRPM")
''')

    def stub(self, name, body):
        path = self.mocks / name
        path.write_text("#!/bin/bash\nset -eu\n" + body)
        path.chmod(0o755)

    def run_build(self, *args, default_output=False, **kwargs):
        command = ["bash", str(self.script), "-v", "1.1.0.test"]
        if not default_output:
            command.extend(["-o", str(self.output)])
        return subprocess.run(command + list(args), cwd=self.work,
                              env=kwargs.pop("env", self.env), capture_output=True,
                              text=True, timeout=15, **kwargs)

    def assert_ok(self, result):
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)

    def assert_clean(self):
        self.assertEqual(list(self.scratch.glob("kasandbox-rpmbuild.*")), [])

    def build_info(self):
        return json.loads(self.info.read_text())

    def prepare_download(self):
        self.env["MOCK_GO_VERSION"] = "1.21.0"
        archive = self.work / "go.tgz"
        body = b'#!/bin/bash\necho "go version go1.25.4 linux/arm64"\n'
        with tarfile.open(archive, "w:gz") as output:
            info = tarfile.TarInfo("go/bin/go")
            info.mode = 0o755
            info.size = len(body)
            output.addfile(info, io.BytesIO(body))
        digest = hashlib.sha256(archive.read_bytes()).hexdigest()
        (self.scripts / "go-toolchains.sha256").write_text("".join(
            f"{digest}  go1.25.4.linux-{arch}.tar.gz\n" for arch in ("arm64", "amd64")))
        self.env["MOCK_ARCHIVE"] = str(archive)
        return archive

    def test_default_and_custom_release_for_rpm_and_srpm(self):
        for args, release, mode in (((), "1", "-bb"), (("-r", "2"), "2", "-bb"),
                                    (("-r", "3", "--srpm"), "3", "-ba")):
            with self.subTest(args=args):
                self.assert_ok(self.run_build(*args))
                self.assertTrue((self.output / f"KASandbox-1.1.0.test-{release}.aarch64.rpm").is_file())
                self.assertIn(mode, self.build_info()["args"])
                if mode == "-ba":
                    self.assertTrue((self.output / f"KASandbox-1.1.0.test-{release}.src.rpm").is_file())
                self.assert_clean()

    def test_default_output_is_persistent_and_relative_output_uses_callers_directory(self):
        self.assert_ok(self.run_build(default_output=True))
        self.assertTrue((self.project / "bin/rpm/KASandbox-1.1.0.test-1.aarch64.rpm").is_file())
        self.assert_ok(self.run_build("-o", "relative-output"))
        self.assertTrue((self.work / "relative-output/KASandbox-1.1.0.test-1.aarch64.rpm").is_file())
        self.assert_clean()

    def test_preexisting_temp_links_and_builds_are_not_touched(self):
        target = self.work / "unrelated-file"
        target.write_text("preserve this")
        old_specs = self.scratch / "rpmbuild/SPECS"
        old_specs.mkdir(parents=True)
        for path in (self.scratch / "go.tgz", self.scratch / "KASandbox-1.1.0.test.tar.gz",
                     old_specs / "KASandbox.spec"):
            path.symlink_to(target)
        self.prepare_download()
        self.assert_ok(self.run_build())
        self.assertEqual(target.read_text(), "preserve this")
        self.assertTrue(old_specs.is_dir())
        info = self.build_info()
        self.assertEqual(info["mode"], 0o700)
        self.assertEqual(Path(info["workspace"]).parent, self.scratch)
        self.assert_clean()

    def test_concurrent_builds_use_different_workspaces(self):
        def build(index):
            env = dict(self.env, MOCK_INFO=str(self.work / f"build-{index}.json"), MOCK_BUILD_DELAY="0.2")
            return self.run_build("-r", str(index), env=env)
        with ThreadPoolExecutor(max_workers=2) as pool:
            results = list(pool.map(build, (1, 2)))
        for result in results:
            self.assert_ok(result)
        workspaces = [json.loads((self.work / f"build-{i}.json").read_text())["workspace"] for i in (1, 2)]
        self.assertEqual(len(set(workspaces)), 2)
        self.assert_clean()

    def test_failed_build_cleans_workspace_and_preserves_existing_output(self):
        self.env["MOCK_BUILD_FAIL"] = "true"
        self.output.mkdir()
        sentinel = self.output / "existing.rpm"
        sentinel.write_text("keep")
        result = self.run_build()
        self.assertEqual(result.returncode, 42, result.stdout + result.stderr)
        self.assertEqual(sentinel.read_text(), "keep")
        self.assert_clean()

    def test_missing_srpm_is_reported(self):
        self.env["MOCK_SKIP_SRPM"] = "true"
        result = self.run_build("--srpm")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("未找到 SRPM", result.stderr)
        self.assert_clean()

    def test_mooncake_options_are_rejected_before_dependency_checks(self):
        for option in ("-m", "--mooncake"):
            with self.subTest(option=option):
                result = self.run_build(option)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("未知选项", result.stdout)
                self.assertNotIn("检查构建依赖", result.stdout)
        result = self.run_build("--help")
        self.assert_ok(result)
        self.assertNotIn("mooncake", result.stdout.lower())
        self.assert_clean()

    def test_missing_or_invalid_option_values_fail_before_build(self):
        for args in (("-r",), ("-v",), ("-o",), ("-r", "%{macro}"), ("-v", "../bad")):
            with self.subTest(args=args):
                result = self.run_build(*args)
                self.assertNotEqual(result.returncode, 0)
                self.assertNotIn("检查构建依赖", result.stdout)
        self.assert_clean()

    def test_downloaded_go_is_private_verified_and_does_not_replace_installed_go(self):
        self.prepare_download()
        old_go = (self.mocks / "go").read_bytes()
        self.env["GOROOT"] = str(self.work / "previous-goroot")
        for arch in ("aarch64", "x86_64"):
            with self.subTest(arch=arch):
                self.env["MOCK_ARCH"] = arch
                self.assert_ok(self.run_build())
                info = self.build_info()
                self.assertEqual(info["go"], f'{info["workspace"]}/go/bin/go')
                self.assertEqual(info["goroot"], f'{info["workspace"]}/go')
                self.assertIn("go1.25.4", info["go_version"])
                self.assertEqual(info["gotoolchain"], "local")
                self.assertEqual((self.mocks / "go").read_bytes(), old_go)
                self.assert_clean()

    def test_checksum_failure_stops_before_build(self):
        archive = self.prepare_download()
        archive.write_bytes(b"corrupt archive")
        result = self.run_build()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("SHA-256 校验失败", result.stderr)
        self.assertFalse(self.info.exists())
        self.assert_clean()

    def test_missing_checksum_stops_before_download(self):
        self.prepare_download()
        (self.scripts / "go-toolchains.sha256").write_text("")
        result = self.run_build()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("缺少 go1.25.4", result.stderr)
        self.assertFalse(self.downloads.exists())
        self.assertFalse(self.info.exists())
        self.assert_clean()

    def test_failed_mirror_falls_back_to_official_download(self):
        self.prepare_download()
        self.env["MOCK_MIRROR_FAIL"] = "true"
        self.assert_ok(self.run_build())
        calls = self.downloads.read_text().splitlines()
        self.assertEqual(len(calls), 2)
        self.assertIn("mirrors.aliyun.com", calls[0])
        self.assertIn("https://go.dev/dl/", calls[1])
        self.assert_clean()

    def test_download_failure_cleans_workspace(self):
        self.prepare_download()
        self.env["MOCK_DOWNLOAD_FAIL"] = "true"
        result = self.run_build()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("无法下载", result.stderr)
        self.assertFalse(self.info.exists())
        self.assert_clean()

    def test_sufficient_installed_go_is_reused(self):
        self.env["MOCK_GO_VERSION"] = "1.26.0"
        self.assert_ok(self.run_build())
        self.assertEqual(self.build_info()["go"], str(self.mocks / "go"))
        self.assertFalse(self.downloads.exists())
        self.assert_clean()


if __name__ == "__main__":
    unittest.main()
