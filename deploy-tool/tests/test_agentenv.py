from __future__ import annotations

import json
import os
import subprocess
import tarfile
import tempfile
import ipaddress
import pathlib
import unittest
import unittest.mock
from unittest.mock import patch
from contextlib import chdir, contextmanager, nullcontext, redirect_stdout
from dataclasses import asdict, replace
from io import BytesIO, StringIO
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import Mock

from kasandbox_deploy.actions import command_install, command_uninstall
from kasandbox_deploy.core import env
from kasandbox_deploy.core.bundle import resolve_bundle
from kasandbox_deploy.core.bundle_compat import (
    DEFAULT_AGENTENV_DEMO_BASE_TAR,
    DEFAULT_AGENTENV_NATIVE_ASSETS,
)
from kasandbox_deploy.core.errors import CliError
from kasandbox_deploy.core.state import StateStore
from kasandbox_deploy.options import InstallOptions, UninstallOptions
from kasandbox_deploy.products import agentenv
from kasandbox_deploy.products import agentenv_cluster as cluster
from kasandbox_deploy.products import agentenv_host as host
from kasandbox_deploy.products.base import InstallRequest, UninstallRequest

CONFIG = agentenv.Config(
    "node1",
    "agentenv-e2e",
    "test-template",
    "registry.local/test/ubuntu:22.04",
    "https://aenv.cluster.local",
    "agentenv-tool-webhook",
    "test-cluster",
)


def _isolate_state_dirs(case: unittest.TestCase, root: Path) -> None:
    """把状态/日志/备份目录指到临时目录，避免读到宿主机上的真实安装记录。"""

    keys = ("KASANDBOX_STATE_DIR", "KASANDBOX_LOG_DIR", "KASANDBOX_BACKUP_DIR")
    previous = {key: os.environ.get(key) for key in keys}
    os.environ["KASANDBOX_STATE_DIR"] = str(root / "state")
    os.environ["KASANDBOX_LOG_DIR"] = str(root / "logs")
    os.environ["KASANDBOX_BACKUP_DIR"] = str(root / "backups")

    def restore() -> None:
        for key, value in previous.items():
            if value is None:
                os.environ.pop(key, None)
            else:
                os.environ[key] = value

    case.addCleanup(restore)


class AgentEnvBundleTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        env = patch.dict(os.environ, {"KASANDBOX_STATE_DIR": str(Path(directory.name) / "state")})
        env.start()
        self.addCleanup(env.stop)
        self.root = Path(directory.name).resolve() / "bundle"
        self.create("repo/repodata/repomd.xml")
        self.create("repo/agentenv-0.2.4-1.aarch64.rpm")
        self.create("repo/KASandbox-1.0.25-1.aarch64.rpm")
        self.create("helm/Chart.yaml")
        for name in DEFAULT_AGENTENV_NATIVE_ASSETS:
            self.create(f"native/{name}")
        self.checksums()

    def create(self, relative):
        path = self.root / relative
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes(relative.encode())
        return path

    def checksums(self):
        manifest = self.root / "SHA256SUMS"
        manifest.write_text(
            "".join(
                f"{agentenv.sha256(p)}  ./{p.relative_to(self.root).as_posix()}\n"
                for p in sorted(self.root.rglob("*"))
                if p.is_file() and p != manifest
            ),
            encoding="utf-8",
        )

    def test_directory_and_archive_use_agentenv_identity(self):
        self.assertEqual(
            resolve_bundle(self.root, product="agentenv"), self.root
        )
        archive = self.root.parent / "agentenv-offline.tar.gz"
        with tarfile.open(archive, "w:gz") as tar:
            tar.add(self.root, arcname="offline")
        extracted = resolve_bundle(archive, product="agentenv")
        self.assertEqual(
            agentenv.verified_bundle(extracted), agentenv.verified_bundle(self.root)
        )

    def test_install_uses_package_default_bundle_when_paths_are_omitted(self):
        bundle = self.root.rename(self.root.parent / "agentenv-offline")
        config = bundle / "agentenv.toml"
        config.write_text("", encoding="utf-8")
        with (
            chdir(bundle.parent),
            patch.dict("os.environ", {"KASANDBOX_BUNDLE": ""}),
            patch("kasandbox_deploy.core.paths.AGENTENV_DEFAULT_BUNDLE", str(bundle)),
            patch("kasandbox_deploy.core.bundle.AGENTENV_DEFAULT_BUNDLE", str(bundle)),
            patch("kasandbox_deploy.actions.require_root"),
            patch.object(agentenv.AgentEnvProduct, "install") as install,
            redirect_stdout(StringIO()),
        ):
            options = InstallOptions(product="agentenv", drained=True, yes=True)
            self.assertEqual(command_install(options), 0)
            request = install.call_args.args[0]
            self.assertEqual(request.bundle, bundle)
            self.assertEqual(request.config.name, "agentenv.toml")
            self.assertTrue(request.config.is_file())

    def test_missing_default_bundle_reports_the_package_path(self):
        missing = self.root / "kasandbox-package" / "agentenv"
        with (
            chdir(self.root.parent),
            patch.dict("os.environ", {"KASANDBOX_BUNDLE": ""}),
            patch(
                "kasandbox_deploy.core.bundle.AGENTENV_DEFAULT_BUNDLE", str(missing)
            ),
            self.assertRaisesRegex(CliError, r"kasandbox-package.agentenv.*--bundle"),
        ):
            resolve_bundle(None, product="agentenv")

    def test_explicit_sibling_config(self):
        bundle = self.root.rename(self.root.parent / "agentenv-offline")
        config = bundle.parent / "agentenv.toml"
        config.write_text(
            'image = "10.0.0.1:30443/e2b-orchestration/openeuler:24.03-custom"\n'
            'context = "k8s"\nnode = "n1"\nnamespace = "agentenv"\n'
            'template = "tpl"\napi_url = "http://127.0.0.1:8000"\n'
            'release = "rel"\n',
            encoding="utf-8",
        )
        with (
            chdir(bundle.parent),
            patch.dict("os.environ", {"KASANDBOX_BUNDLE": ""}),
            patch("kasandbox_deploy.core.paths.AGENTENV_DEFAULT_BUNDLE", str(bundle)),
            patch("kasandbox_deploy.core.bundle.AGENTENV_DEFAULT_BUNDLE", str(bundle)),
            patch("kasandbox_deploy.actions.require_root"),
            patch("kasandbox_deploy.core.paths.state_dir", return_value=self.root.parent),
            patch.object(agentenv.AgentEnvProduct, "install") as install,
            redirect_stdout(StringIO()),
        ):
            options = InstallOptions(product="agentenv", drained=True, yes=True, config=str(config))
            self.assertEqual(command_install(options), 0)
            request = install.call_args.args[0]
            self.assertEqual(request.config.name, "agentenv.toml")
            self.assertIn(
                "10.0.0.1:30443/e2b-orchestration/openeuler:24.03-custom",
                request.config.read_text(encoding="utf-8"),
            )

    def test_short_placeholder_image_is_replaced_with_a_harbor_reference(self):
        """占位符不止 registry.example.com：短名 openeuler/openeuler:24.03-lts
        会被 regctl 解析到 Docker Hub，此前原样保留后校验失败。"""

        bundle = self.root.rename(self.root.parent / "agentenv-offline")
        config = bundle / "agentenv.toml"
        config.write_text(
            'image = "openeuler/openeuler:24.03-lts"\ncontext = "k8s"\n'
            'node = "n1"\nnamespace = "agentenv"\ntemplate = "tpl"\n'
            'api_url = "http://127.0.0.1:8000"\nrelease = "rel"\n',
            encoding="utf-8",
        )
        harbor = "192.0.2.10:30443/e2b-orchestration/openeuler:24.03-custom"
        with (
            chdir(bundle.parent),
            patch.dict("os.environ", {"KASANDBOX_BUNDLE": ""}),
            patch("kasandbox_deploy.core.paths.AGENTENV_DEFAULT_BUNDLE", str(bundle)),
            patch("kasandbox_deploy.core.bundle.AGENTENV_DEFAULT_BUNDLE", str(bundle)),
            patch("kasandbox_deploy.actions.require_root"),
            patch("kasandbox_deploy.core.paths.state_dir", return_value=self.root.parent),
            patch(
                "kasandbox_deploy.engine.template_agentenv.default_pull_image",
                return_value=harbor,
            ),
            patch.object(agentenv.AgentEnvProduct, "install") as install,
            redirect_stdout(StringIO()),
        ):
            options = InstallOptions(product="agentenv", drained=True, yes=True)
            self.assertEqual(command_install(options), 0)
            request = install.call_args.args[0]
            self.assertIn(harbor, request.config.read_text(encoding="utf-8"))
            self.assertNotIn("openeuler/openeuler", request.config.read_text(encoding="utf-8"))

    def test_unresolvable_image_placeholder_fails_with_actionable_error(self):
        """Harbor 也解析不出可用镜像时，要给出可操作提示而不是
        让用户对着「部署配置无效」猜。"""

        bundle = self.root.rename(self.root.parent / "agentenv-offline")
        (bundle / "agentenv.toml").write_text(
            'image = "openeuler/openeuler:24.03-lts"\n'
            'context = "k8s"\nnode = "n1"\nnamespace = "agentenv"\n'
            'template = "tpl"\napi_url = "http://127.0.0.1:8000"\nrelease = "rel"\n',
            encoding="utf-8",
        )
        with (
            chdir(bundle.parent),
            patch.dict("os.environ", {"KASANDBOX_BUNDLE": ""}),
            patch("kasandbox_deploy.core.paths.AGENTENV_DEFAULT_BUNDLE", str(bundle)),
            patch("kasandbox_deploy.core.bundle.AGENTENV_DEFAULT_BUNDLE", str(bundle)),
            patch("kasandbox_deploy.actions.require_root"),
            patch(
                "kasandbox_deploy.engine.template_agentenv.default_pull_image",
                return_value="openeuler/openeuler:24.03-lts",
            ),
            self.assertRaisesRegex(CliError, "完整 OCI 引用"),
            redirect_stdout(StringIO()),
        ):
            command_install(InstallOptions(product="agentenv", drained=True, yes=True))

    def test_explicit_config_missing_path_is_reported_directly(self):
        bundle = self.root.rename(self.root.parent / "agentenv-offline")
        with (
            chdir(bundle.parent),
            patch.dict("os.environ", {"KASANDBOX_BUNDLE": ""}),
            patch("kasandbox_deploy.core.paths.AGENTENV_DEFAULT_BUNDLE", str(bundle)),
            patch("kasandbox_deploy.core.bundle.AGENTENV_DEFAULT_BUNDLE", str(bundle)),
            patch("kasandbox_deploy.actions.require_root"),
            self.assertRaisesRegex(CliError, "指定的路径不存在"),
            redirect_stdout(StringIO()),
        ):
            command_install(
                InstallOptions(
                    product="agentenv",
                    drained=True,
                    yes=True,
                    config=str(self.root.parent / "nope.toml"),
                )
            )

    def test_unlisted_dependency_cannot_be_installed(self):
        self.create("repo/unlisted.rpm")
        with self.assertRaisesRegex(CliError, "unlisted"):
            agentenv.verified_bundle(self.root)

    def test_offline_images_require_checksums(self):
        self.create("images/agentenv-webhook-arm64.tar")
        self.create("images/agentenv-demo-base-arm64.tar")
        with self.assertRaisesRegex(CliError, "images"):
            agentenv.verified_bundle(self.root)
        self.checksums()
        agentenv.verified_bundle(self.root)

    def test_checksum_failure(self):
        chart = self.root / "helm/Chart.yaml"
        chart.write_bytes(b"changed")
        with self.assertRaisesRegex(CliError, "Chart.yaml"):
            agentenv.verified_bundle(self.root)

    def test_unlisted_tool_cannot_be_used(self):
        self.create("tools/registry")
        with self.assertRaisesRegex(CliError, "tools"):
            agentenv.verified_bundle(self.root)

    def test_example_com_placeholder_image_is_replaced_with_bundled_openeuler(self):
        """离线包示例 TOML 的 registry.example.com 也是占位值，必须替换为本机 Harbor
        中承接 images/openeuler-24.03.tar 的完整引用。"""

        bundle = self.root.rename(self.root.parent / "agentenv-offline")
        config = bundle / "agentenv.toml"
        config.write_text(
            'image = "registry.example.com/sandbox/ubuntu:22.04"\n'
            'context = "k8s"\nnode = "n1"\nnamespace = "agentenv"\n'
            'template = "tpl"\napi_url = "http://127.0.0.1:8000"\nrelease = "rel"\n',
            encoding="utf-8",
        )
        harbor = "192.0.2.11:30443/e2b-orchestration/openeuler:24.03"
        with (
            chdir(bundle.parent),
            patch.dict("os.environ", {"KASANDBOX_BUNDLE": ""}),
            patch("kasandbox_deploy.core.paths.AGENTENV_DEFAULT_BUNDLE", str(bundle)),
            patch("kasandbox_deploy.core.bundle.AGENTENV_DEFAULT_BUNDLE", str(bundle)),
            patch("kasandbox_deploy.actions.require_root"),
            patch("kasandbox_deploy.core.paths.state_dir", return_value=self.root.parent),
            patch.object(
                agentenv, "bundled_template_image", return_value=harbor
            ) as bundled,
            patch.object(agentenv.AgentEnvProduct, "install") as install,
            redirect_stdout(StringIO()),
        ):
            options = InstallOptions(product="agentenv", drained=True, yes=True)
            self.assertEqual(command_install(options), 0)
            request = install.call_args.args[0]
            content = request.config.read_text(encoding="utf-8")
            self.assertIn(harbor, content)
            self.assertNotIn("registry.example.com", content)
            self.assertNotIn("ubuntu:22.04", content)
        bundled.assert_called_once()


class AgentEnvCommandTests(unittest.TestCase):
    def test_yes_does_not_confirm_maintenance(self):
        with patch("kasandbox_deploy.actions.require_root"):
            with self.assertRaisesRegex(CliError, "--drained"):
                command_install(
                    InstallOptions(product="agentenv", config="x.toml", yes=True)
                )
            with self.assertRaisesRegex(CliError, "--drained"):
                command_uninstall(UninstallOptions(product="agentenv", yes=True))

    def test_resume_cannot_skip_checks(self):
        with (
            patch("kasandbox_deploy.actions.require_root"),
            self.assertRaisesRegex(CliError, "复核"),
        ):
            command_install(
                InstallOptions(product="agentenv", resume_from="agentenv_runtime")
            )

    def test_rejects_credentials_in_webhook_url(self):
        with self.assertRaisesRegex(ValueError, "api_url"):
            replace(
                CONFIG, api_url="http://user:pass@aenv.cluster.local:8000"
            ).validate()
        CONFIG.validate()


class AgentEnvPlatformTests(unittest.TestCase):
    def test_accepts_open_euler_os_id_with_mixed_case(self):
        for os_id in ("openEuler", "openeuler"):
            with (
                self.subTest(os_id=os_id),
                patch.object(agentenv, "os_release", return_value={"ID": os_id}),
                patch.object(agentenv, "platform_machine", return_value="aarch64"),
                patch.object(agentenv.shutil, "which", return_value=None),
                self.assertRaisesRegex(CliError, "缺少节点前置命令: dnf"),
            ):
                agentenv.AgentEnvRun._check_host_prerequisites(Mock())

    def test_reports_unsupported_platform(self):
        with (
            patch.object(agentenv, "os_release", return_value={"ID": "openEuler"}),
            patch.object(agentenv, "platform_machine", return_value="x86_64"),
            self.assertRaisesRegex(CliError, "ID=openEuler，架构=x86_64"),
        ):
            agentenv.AgentEnvRun._check_host_prerequisites(Mock())


class AgentEnvBootstrapTests(unittest.TestCase):
    def test_bootstrap_verifies_before_installing_only_the_missing_rpms(self):
        flow = Mock()
        with (
            patch.object(agentenv, "check_platform"),
            patch.object(agentenv.shutil, "which", side_effect=lambda name: name if name not in {"jq", "ss"} else None),
        ):
            agentenv.AgentEnvRun.bootstrap(flow)
            self.assertEqual(
                [call[0] for call in flow.mock_calls], ["bundle_checksum", "dnf_local"]
            )
            flow.dnf_local.assert_called_once_with(["install", "jq", "iproute"])
            flow.dnf_local.reset_mock()
            flow.bundle_checksum.side_effect = CliError("checksum")
            with self.assertRaisesRegex(CliError, "checksum"):
                agentenv.AgentEnvRun.bootstrap(flow)
            flow.dnf_local.assert_not_called()

    def test_offline_tools_are_scoped_and_do_not_override_existing_commands(self):
        with tempfile.TemporaryDirectory() as directory:
            bundle = Path(directory)
            tools = bundle / "tools"
            tools.mkdir()
            (tools / "helm").write_bytes(b"bundled helm")
            (tools / "kubectl").write_bytes(b"bundled kubectl")
            (tools / "registry").write_bytes(b"bundled registry")
            flow = Mock(bundle=bundle)
            original = os.environ.get("PATH")
            with (
                patch.object(agentenv, "check_platform"),
                patch.object(agentenv.shutil, "which", side_effect=lambda name: name if name == "kubectl" else None),
                agentenv.AgentEnvRun.offline_tools(flow),
            ):
                stage = Path(os.environ["PATH"].split(os.pathsep)[-1])
                self.assertEqual([path.name for path in stage.iterdir()], ["helm"])
                self.assertEqual((stage / "helm").read_bytes(), b"bundled helm")
            flow.bundle_checksum.assert_called_once()
            self.assertEqual(os.environ.get("PATH"), original)
            self.assertFalse(stage.exists())


class AgentEnvTemplateTests(unittest.TestCase):
    def test_incomplete_template_is_not_reused(self):
        flow = Mock(config=CONFIG, bundle=Path("/nonexistent"))
        for status in ({"buildStatus": "error"}, {"buildStatus": "waiting"}, {}):
            with self.subTest(status=status):
                flow.host.with_credentials.return_value = json.dumps(
                    [{"names": [CONFIG.template], "templateID": "id", **status}]
                )
                with self.assertRaises(CliError):
                    agentenv.AgentEnvRun.template(flow)
                flow.host.with_credentials.assert_any_call(
                    ["aenv", "template", "delete", "id"]
                )
        flow.host.local_registry.assert_not_called()

    def test_missing_template_uses_published_image_and_existing_template_is_reused(self):
        with tempfile.TemporaryDirectory() as directory:
            bundle = Path(directory)
            archive = bundle / "images/agentenv-demo-base-arm64.tar"
            archive.parent.mkdir()
            archive.write_bytes(b"test image")
            image = f"registry.local:4991/test/ubuntu:agentenv-offline-{agentenv.sha256(archive)}"
            config = replace(CONFIG, image="registry.local:4991/test/ubuntu:22.04")
            flow = Mock(bundle=bundle, config=config)
            ready = json.dumps(
                [
                    {
                        "names": [CONFIG.template],
                        "templateID": "id",
                        "buildStatus": "ready",
                    }
                ]
            )
            flow.host.with_credentials.side_effect = ["[]", "", ready, ready]
            agentenv.AgentEnvRun.template(flow)
            agentenv.AgentEnvRun.template(flow)
            flow.host.publish_template_image.assert_called_once_with(
                archive, image, digest="", plain_http=False
            )
            self.assertEqual(
                flow.host.with_credentials.call_args_list[1].args[0],
                ["aenv", "pull", image, "--name", CONFIG.template],
            )
            self.assertEqual(flow.template_id, "id")

    def test_managed_registry_runs_only_during_import_and_pull(self):
        with tempfile.TemporaryDirectory() as directory:
            bundle = Path(directory)
            for name in (DEFAULT_AGENTENV_DEMO_BASE_TAR, host.REGISTRY_BINARY):
                path = bundle / name
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_bytes(b"fixture")
            config = replace(CONFIG, image=f"{host.LOCAL_REGISTRY}/sandbox/ubuntu:22.04")
            flow = Mock(bundle=bundle, config=config)
            events = []

            @contextmanager
            def registry(_bundle):
                events.append("start")
                try:
                    yield
                finally:
                    events.append("stop")

            ready = json.dumps(
                [
                    {
                        "names": [CONFIG.template],
                        "templateID": "id",
                        "buildStatus": "ready",
                    }
                ]
            )

            def credentials(args, **_kwargs):
                if args[1] == "pull":
                    events.append("pull")
                    return ""
                return ready if events else "[]"

            flow.host.local_registry.side_effect = registry
            flow.host.publish_template_image.side_effect = lambda *_args, **_kwargs: events.append("import")
            flow.host.with_credentials.side_effect = credentials
            agentenv.AgentEnvRun.template(flow)
            agentenv.AgentEnvRun.template(flow)
            self.assertEqual(events, ["start", "import", "pull", "stop"])
            self.assertTrue(flow.host.publish_template_image.call_args.kwargs["plain_http"])


class AgentEnvHostTests(unittest.TestCase):
    def test_registry_stops_its_own_unit_after_build_error(self):
        with tempfile.TemporaryDirectory() as directory:
            bundle = Path(directory)
            binary = bundle / host.REGISTRY_BINARY
            binary.parent.mkdir()
            binary.write_bytes(b"fixture")
            flow = Mock(record={"backup_dir": directory})
            flow.runner.run.return_value.returncode = 0
            target = host.AgentEnvHost(flow)
            listener = 'LISTEN 0 16 127.0.0.1:4991 0.0.0.0:* users:(("registry",pid=100,fd=5))'
            with (
                patch.object(host, "tcp_listener_rows", side_effect=[[], [listener]]),
                patch.object(host, "run", return_value=SimpleNamespace(returncode=0)),
                patch.object(target, "property", return_value="100"),
                self.assertRaisesRegex(CliError, "template failed"),
                target.local_registry(bundle),
            ):
                start = flow.command.call_args.args[0]
                config = json.loads(Path(start[-1]).read_text(encoding="utf-8"))
                self.assertEqual(config["http"]["addr"], host.LOCAL_REGISTRY)
                raise CliError("template failed")
            unit = next(arg.split("=", 1)[1] for arg in start if arg.startswith("--unit="))
            flow.runner.run.assert_called_once_with(
                ["systemctl", "stop", unit], timeout=20, check=False
            )
            self.assertFalse(Path(start[-1]).exists())

    def test_local_registry_refuses_an_occupied_port(self):
        flow = Mock()
        with (
            patch.object(host, "tcp_listener_rows", return_value=["existing"]),
            self.assertRaisesRegex(CliError, "4991 已被占用"),
            host.AgentEnvHost(flow).local_registry(Path("unused")),
        ):
            self.fail("启动了 Registry")
        flow.command.assert_not_called()

    def test_webhook_imports_only_the_requested_arm64_tag_and_reuses_cache(self):
        image = "registry.local/sandbox/webhook:v1"
        flow = Mock()
        target = host.AgentEnvHost(flow)
        with tempfile.TemporaryDirectory() as directory:
            archive = Path(directory) / "webhook.tar"
            with tarfile.open(archive, "w") as tar:
                for name, value in {
                    "manifest.json": [{"RepoTags": [image], "Config": "config.json"}],
                    "config.json": {"os": "linux", "architecture": "arm64"},
                }.items():
                    payload = json.dumps(value).encode()
                    entry = tarfile.TarInfo(name)
                    entry.size = len(payload)
                    tar.addfile(entry, BytesIO(payload))
            with patch.object(target, "command", side_effect=["", "", image]) as command:
                target.load_webhook_image(archive, image)
                self.assertEqual(
                    command.call_args_list[1].args[0][-5:],
                    ["images", "import", "--platform", "linux/arm64", str(archive)],
                )
            with patch.object(target, "command", return_value=image) as command:
                target.load_webhook_image(archive, image)
                command.assert_called_once()
            with (
                patch.object(target, "command", return_value="") as command,
                self.assertRaisesRegex(CliError, "归档应只包含"),
            ):
                target.load_webhook_image(archive, image + "-different")
                command.assert_called_once()

    def test_template_image_publishes_when_missing_and_reuses_arm64_tag(self):
        archive = Path("demo.tar")
        image = "registry.local/sandbox/demo:agentenv-offline-test"
        contents = "linux/arm64\n"
        flow = Mock()
        target = host.AgentEnvHost(flow)
        with patch.object(host.shutil, "which", return_value="regctl"):
            flow.runner.run.return_value = SimpleNamespace(returncode=1)
            with patch.object(target, "command", side_effect=["", contents]) as command:
                target.publish_template_image(archive, image)
                self.assertEqual(
                    command.call_args_list[0].args[0],
                    ["regctl", "image", "import", image, str(archive)],
                )
                self.assertEqual(command.call_args.args[0][-1], image)
            flow.runner.run.return_value = SimpleNamespace(returncode=0, stdout=contents)
            with patch.object(target, "command") as command:
                target.publish_template_image(archive, image)
                command.assert_not_called()

    def test_tcp_check_reuses_address_parser_and_preserves_owner(self):
        other = 'LISTEN 0 128 127.0.0.2:8000 0.0.0.0:* users:(("other",pid=66,fd=5))'
        wildcard = 'LISTEN 0 128 0.0.0.0:8000 0.0.0.0:* users:(("server",pid=42,fd=5))'
        result = subprocess.CompletedProcess([], 0, f"{other}\n{wildcard}\n")
        with patch.object(env, "run", return_value=result) as runner:
            self.assertEqual(env.tcp_listener_rows(8000, "127.0.0.1"), [wildcard])
            self.assertEqual(env.tcp_listener_rows(8000, "0.0.0.0"), [other, wildcard])
        self.assertEqual(
            runner.call_args.args[0], ["ss", "-Hltnp", "sport", "=", ":8000"]
        )
        self.assertEqual(env.listener_pids(wildcard), {"42"})

    def test_tcp_check_fails_closed_when_ss_fails(self):
        with (
            patch.object(
                env, "run", return_value=subprocess.CompletedProcess([], 1, "")
            ),
            self.assertRaisesRegex(CliError, "无法检查 TCP"),
        ):
            env.tcp_listener_rows(8000, "127.0.0.1")

    def test_existing_api_listener_must_belong_to_healthy_aenv(self):
        adapter = host.AgentEnvHost(Mock(config=CONFIG, changes={}))
        aenv = 'LISTEN 0 128 127.0.0.1:8000 0.0.0.0:* users:(("server",pid=42,fd=5))'
        other = aenv.replace("pid=42", "pid=99")
        with (
            patch.object(adapter, "active", return_value=True),
            patch.object(adapter, "property", return_value="42"),
            patch.object(adapter, "health") as health,
            patch.object(host, "tcp_listener_rows", return_value=[aenv]) as rows,
        ):
            adapter.check_api_port(fresh=False)
            health.assert_called_once()
            rows.return_value = [aenv, other]
            with self.assertRaisesRegex(CliError, "pid=99"):
                adapter.check_api_port(fresh=False)
            health.assert_called_once()

    def test_fresh_api_can_bind_a_free_port(self):
        adapter = host.AgentEnvHost(Mock(config=CONFIG, changes={}))
        with patch.object(host, "tcp_listener_rows", return_value=[]) as rows:
            adapter.check_api_port(fresh=True)
        rows.assert_called_once_with(8000, "127.0.0.1")

    def test_network_preflight_plans_relocation_for_e2b_route(self):
        flow = Mock(config=CONFIG)
        adapter = host.AgentEnvHost(flow)
        flow.command.side_effect = [
            json.dumps(
                [
                    {"dst": "default", "dev": "eth0"},
                    {"dst": "10.11.0.3", "gateway": "10.12.0.7", "dev": "veth-3"},
                ]
            ),
            "[]",
        ]
        with (
            patch.object(
                adapter,
                "runtime_network_config",
                return_value=({}, "/test/config.toml"),
            ),
            patch.object(adapter, "active", return_value=True),
        ):
            plan = adapter.check_network([])
        self.assertEqual(plan["host_interaction_cidr"], "10.21.0.0/16")
        self.assertEqual(plan["veth_cidr"], "10.22.0.0/16")

    def test_network_preflight_rechecks_custom_ranges_and_ignores_own_warm_links(self):
        flow = Mock(config=CONFIG)
        adapter = host.AgentEnvHost(flow)
        cfg = {
            "network": {
                "internal": {
                    "host_interaction_cidr": "10.211.0.0/16",
                    "veth_cidr": "10.212.0.0/16",
                }
            }
        }
        routes = json.dumps(
            [
                {"dst": "default", "dev": "eth0"},
                {"dst": "10.11.0.3", "dev": "veth-3"},
                {"dst": "10.211.0.2", "dev": "aenv-veth-2"},
            ]
        )
        flow.command.side_effect = [routes, "[]", routes, "[]"]
        with (
            patch.object(
                adapter,
                "runtime_network_config",
                return_value=(cfg, "/test/config.toml"),
            ),
            patch.object(adapter, "active", return_value=True),
        ):
            self.assertEqual(
                adapter.check_network([("10.244.0.0/16", "Kubernetes Pod CIDR")]),
                {},
            )
            plan = adapter.check_network(
                [("10.212.128.0/17", "Kubernetes ServiceCIDR")]
            )
        self.assertEqual(plan["host_interaction_cidr"], "10.21.0.0/16")
        self.assertEqual(plan["veth_cidr"], "10.22.0.0/16")

    def test_style_warning_is_imported_for_the_network_notice(self):
        """S2 的网段提示走 warning()；漏导入只会在运行期报 NameError。"""

        self.assertTrue(callable(getattr(agentenv, "warning", None)))

    def test_network_preflight_defers_bundle_default_conflicts_to_s4(self):
        """首次安装读的是包内 default.toml，改不了包，应只给出待写入的计划。"""

        flow = Mock(config=CONFIG)
        adapter = host.AgentEnvHost(flow)
        flow.command.side_effect = [
            json.dumps(
                [
                    {"dst": "default", "dev": "eth0"},
                    {"dst": "10.11.0.3", "gateway": "10.12.0.7", "dev": "veth-3"},
                ]
            ),
            "[]",
        ]
        with (
            patch.object(
                adapter,
                "runtime_network_config",
                return_value=({}, "/bundle/native/aenv-server.tar.gz:default.toml"),
            ),
            patch.object(adapter, "active", return_value=False),
        ):
            plan = adapter.check_network([])
        self.assertEqual(plan["host_interaction_cidr"], "10.21.0.0/16")
        self.assertEqual(plan["veth_cidr"], "10.22.0.0/16")

    def test_network_preflight_steps_over_taken_candidates(self):
        """10.21/10.22 也被占时按 10.31/10.32 继续往后找。"""

        flow = Mock(config=CONFIG)
        adapter = host.AgentEnvHost(flow)
        flow.command.side_effect = [
            json.dumps(
                [
                    {"dst": "default", "dev": "eth0"},
                    {"dst": "10.11.0.3", "dev": "veth-3"},
                    {"dst": "10.21.0.0/16", "dev": "br-x"},
                ]
            ),
            "[]",
        ]
        with (
            patch.object(
                adapter,
                "runtime_network_config",
                return_value=({}, "/bundle/native/aenv-server.tar.gz:default.toml"),
            ),
            patch.object(adapter, "active", return_value=False),
        ):
            plan = adapter.check_network([])
        self.assertEqual(plan["host_interaction_cidr"], "10.31.0.0/16")
        self.assertEqual(plan["veth_cidr"], "10.32.0.0/16")

    def test_apply_network_plan_waits_for_health_after_restart(self):
        """重启只是提交任务；不等 /health 204 就进 S5，会撞上 connection refused。"""

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            config = root / "config/config.toml"
            config.parent.mkdir(parents=True)
            config.write_text(
                '[network.internal]\nhost_interaction_cidr = "10.11.0.0/16"\n'
                'veth_cidr = "10.12.0.0/16"\n',
                encoding="utf-8",
            )
            adapter = host.AgentEnvHost(Mock(config=CONFIG))
            with (
                patch.object(host, "HOME", root),
                patch.object(adapter, "active", return_value=True),
                patch.object(adapter, "command") as command,
                patch.object(adapter, "health") as health,
            ):
                adapter.apply_network_plan(
                    {
                        "host_interaction_cidr": "10.21.0.0/16",
                        "veth_cidr": "10.22.0.0/16",
                    }
                )
        command.assert_called_once_with(["systemctl", "restart", "aenv"])
        health.assert_called_once_with()

    def test_apply_network_plan_does_not_wait_when_service_is_down(self):
        """首次安装时 aenv 还没起，既不用重启也不该空等 45 秒。"""

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            config = root / "config/config.toml"
            config.parent.mkdir(parents=True)
            config.write_text(
                '[network.internal]\nhost_interaction_cidr = "10.11.0.0/16"\n'
                'veth_cidr = "10.12.0.0/16"\n',
                encoding="utf-8",
            )
            adapter = host.AgentEnvHost(Mock(config=CONFIG))
            with (
                patch.object(host, "HOME", root),
                patch.object(adapter, "active", return_value=False),
                patch.object(adapter, "command") as command,
                patch.object(adapter, "health") as health,
            ):
                adapter.apply_network_plan(
                    {
                        "host_interaction_cidr": "10.21.0.0/16",
                        "veth_cidr": "10.22.0.0/16",
                    }
                )
        command.assert_not_called()
        health.assert_not_called()

    def test_apply_network_plan_rewrites_config_and_verifies(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            config = root / "config/config.toml"
            config.parent.mkdir(parents=True)
            config.write_text(
                '[network.internal]\nhost_interaction_cidr = "10.11.0.0/16"\n'
                'veth_cidr = "10.12.0.0/16"\n',
                encoding="utf-8",
            )
            adapter = host.AgentEnvHost(Mock(config=CONFIG))
            with (
                patch.object(host, "HOME", root),
                patch.object(adapter, "active", return_value=False),
            ):
                note = adapter.apply_network_plan(
                    {
                        "host_interaction_cidr": "10.21.0.0/16",
                        "veth_cidr": "10.22.0.0/16",
                    }
                )
                again = adapter.apply_network_plan(
                    {
                        "host_interaction_cidr": "10.21.0.0/16",
                        "veth_cidr": "10.22.0.0/16",
                    }
                )
            text = config.read_text(encoding="utf-8")
            self.assertIn('host_interaction_cidr = "10.21.0.0/16"', text)
            self.assertIn('veth_cidr = "10.22.0.0/16"', text)
            self.assertIn("10.11.0.0/16 → 10.21.0.0/16", note)
            self.assertEqual(again, "")
            self.assertTrue((root / "config/config.toml.bak-kasandbox").is_file())

    def test_runtime_network_config_reads_the_default_in_fresh_bundle(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            archive = root / "native" / DEFAULT_AGENTENV_NATIVE_ASSETS[1]
            archive.parent.mkdir()
            data = b'[network.internal]\nhost_interaction_cidr = "10.211.0.0/16"\n'
            member = tarfile.TarInfo("./default.toml")
            member.size = len(data)
            with tarfile.open(archive, "w:gz") as tar:
                tar.addfile(member, BytesIO(data))
            adapter = host.AgentEnvHost(Mock(config=CONFIG, bundle=root))
            with (
                patch.object(host, "HOME", root / "empty"),
                patch.object(adapter, "property", side_effect=["0", "not-found"]),
            ):
                config, source = adapter.runtime_network_config()
            self.assertEqual(
                config["network"]["internal"]["host_interaction_cidr"], "10.211.0.0/16"
            )
            self.assertTrue(source.endswith(":default.toml"))

    def test_failed_template_pull_reports_original_error_without_api_key(self):
        flow = Mock()
        adapter = host.AgentEnvHost(flow)
        with (
            patch.object(adapter, "key", return_value=b"secret-test-key"),
            patch.object(
                host,
                "run",
                return_value=subprocess.CompletedProcess(
                    [], 1, "key=secret-test-key\nError: RTNETLINK answers: File exists"
                ),
            ),
            self.assertRaisesRegex(CliError, "RTNETLINK answers: File exists"),
        ):
            adapter.with_credentials(["aenv", "pull", "registry.local/image"])
        flow.runner.log.assert_called_once_with(
            "aenv pull", "key=[已隐藏]\nError: RTNETLINK answers: File exists"
        )

    def test_mux_flags_alone_do_not_prove_logpath_compatibility(self):
        with tempfile.TemporaryDirectory() as tmp:
            binary = Path(tmp) / "cri-multiplex"
            binary.write_bytes(b"old build")
            flow = Mock()
            flow.command.return_value = "-agentenv-enabled -agentenv-runtime-address"
            adapter = host.AgentEnvHost(flow)
            with self.assertRaisesRegex(CliError, "日志路径修复"):
                adapter.check_mux_binary(str(binary))
            binary.write_bytes(b"new build /var/log/agentenv/containers/")
            adapter.check_mux_binary(str(binary))
            binary.write_bytes(b"new build /var/log/agentenv/containers")
            adapter.check_mux_binary(str(binary))

    def test_reuses_all_existing_mux_arguments(self):
        args = [
            "--cube-enabled=true",
            "--cni-conf-dir",
            "/etc/cni/custom",
            "--agentenv-enabled=false",
            "--state-dir=/var/lib/custom-state",
            "--agentenv-runtime-address",
            "unix:///old.sock",
        ]
        retained, found = host.split_flags(
            args, {"agentenv-enabled", "agentenv-runtime-address"}
        )
        self.assertEqual(retained, args[:2] + [args[2], args[4]])
        self.assertEqual(
            found,
            {
                "agentenv-enabled": "false",
                "agentenv-runtime-address": "unix:///old.sock",
            },
        )

    def test_modified_drop_in_is_not_removed(self):
        with tempfile.TemporaryDirectory() as tmp:
            flow = Mock()
            flow.changes = {}
            path = Path(tmp) / "agentenv.conf"
            adapter = host.AgentEnvHost(flow)
            adapter.managed_file(path, b"owned")
            adapter.managed_file(path, b"owned")
            path.write_bytes(b"operator update")
            with self.assertRaisesRegex(CliError, "其他操作修改"):
                adapter.remove_file(path)
            self.assertEqual(path.read_bytes(), b"operator update")

    def test_registry_host_mismatch_names_the_san(self):
        """镜像主机不在证书 SAN 内时，报错要给出可用地址。"""

        adapter = SimpleNamespace(config=CONFIG)
        with patch.object(
            host, "certificate_hosts", return_value={"192.0.2.11", "127.0.0.1"}
        ), self.assertRaisesRegex(CliError, "192.0.2.11"):
            agentenv.AgentEnvRun.check_registry_host(
                adapter, "10.0.0.9:30443/e2b-orchestration/openeuler:24.03"
            )

    def test_registry_host_match_passes(self):
        adapter = SimpleNamespace(config=CONFIG)
        with patch.object(host, "certificate_hosts", return_value={"192.0.2.11"}):
            agentenv.AgentEnvRun.check_registry_host(
                adapter, "192.0.2.11:30443/e2b-orchestration/openeuler:24.03"
            )

    def test_normalize_image_rewrites_host_and_toml(self):
        with tempfile.TemporaryDirectory() as tmp:
            cfg = Path(tmp) / "agentenv.toml"
            cfg.write_text(
                'image = "10.0.0.9:30443/e2b-orchestration/openeuler:24.03"\n',
                encoding="utf-8",
            )
            config = replace(
                CONFIG, image="10.0.0.9:30443/e2b-orchestration/openeuler:24.03"
            )
            with patch.object(
                host, "certificate_hosts", return_value={"192.0.2.11", "127.0.0.1"}
            ), patch.object(agentenv, "local_addresses", return_value=["10.0.0.9"]):
                fixed, note = agentenv.normalize_image_config(config, cfg)
            self.assertTrue(fixed.image.startswith("192.0.2.11:30443/"))
            self.assertIn("192.0.2.11", note)
            self.assertIn("192.0.2.11", cfg.read_text(encoding="utf-8"))
            self.assertTrue((Path(tmp) / "agentenv.toml.bak").is_file())

    def test_normalize_image_keeps_matching_host(self):
        config = replace(CONFIG, image="192.0.2.11:30443/x:y")
        with patch.object(host, "certificate_hosts", return_value={"192.0.2.11"}):
            fixed, note = agentenv.normalize_image_config(config, None)
        self.assertEqual(fixed.image, config.image)
        self.assertEqual(note, "")
    def test_template_image_skips_without_bundle_tar(self):
        with tempfile.TemporaryDirectory() as tmp:
            adapter = SimpleNamespace(config=CONFIG, bundle=Path(tmp), command=Mock())
            notes = agentenv.AgentEnvRun.ensure_template_image(adapter)
        self.assertIn("跳过", notes[0][1])
        adapter.command.assert_not_called()

    def test_template_image_imports_and_pushes_from_tar(self):
        config = replace(
            CONFIG, image="192.0.2.11:30443/e2b-orchestration/openeuler:24.03"
        )
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "images").mkdir()
            (root / "images" / "openeuler-24.03.tar").write_bytes(b"")
            adapter = SimpleNamespace(config=config, bundle=root, command=Mock())
            listed = "192.0.2.10:30443/e2b-orchestration/openeuler:24.03\n"
            with (
                patch.object(agentenv, "output", return_value=listed),
            ):
                notes = agentenv.AgentEnvRun.ensure_template_image(adapter)
        self.assertIn("openeuler:24.03", notes[0][1])
        self.assertEqual(adapter.command.call_count, 3)   # load / tag / push
        for call in adapter.command.call_args_list:
            self.assertNotIn("manifest", call.args[0])

    def test_template_image_aligns_to_tar_tag_and_rewrites_toml(self) -> None:
        import io
        import tarfile

        config = replace(
            CONFIG,
            image="192.0.2.11:30443/e2b-orchestration/openeuler:24.03-custom",
        )
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "images").mkdir()
            tar = root / "images" / "openeuler-24.03.tar"
            payload = json.dumps(
                [
                    {
                        "RepoTags": [
                            "192.0.2.10:30443/e2b-orchestration/openeuler:24.03"
                        ],
                        "Config": "config.json",
                    }
                ]
            ).encode()
            with tarfile.open(tar, "w") as handle:
                info = tarfile.TarInfo("manifest.json")
                info.size = len(payload)
                handle.addfile(info, io.BytesIO(payload))
            toml = root / "agentenv.toml"
            toml.write_text(f'image = "{config.image}"\n', encoding="utf-8")
            adapter = SimpleNamespace(
                config=config,
                bundle=root,
                command=Mock(),
                request=SimpleNamespace(config=toml),
                record={"config": {}},
                save=Mock(),
            )
            listed = "192.0.2.10:30443/e2b-orchestration/openeuler:24.03\n"
            with (
                patch.object(agentenv, "output", return_value=listed),
            ):
                notes = agentenv.AgentEnvRun.ensure_template_image(adapter)
            self.assertEqual(
                adapter.config.image,
                "192.0.2.11:30443/e2b-orchestration/openeuler:24.03",
            )
            self.assertIn("openeuler:24.03", toml.read_text(encoding="utf-8"))
            self.assertNotIn("custom", toml.read_text(encoding="utf-8"))
            self.assertTrue(any(name == "模板镜像配置" for name, _ in notes))
            self.assertEqual(adapter.command.call_count, 3)   # load / tag / push

    def test_template_image_placeholder_host_uses_local_harbor(self) -> None:
        import io
        import tarfile

        config = replace(CONFIG, image="registry.example.com/sandbox/ubuntu:22.04")
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "images").mkdir()
            tar = root / "images" / "openeuler-24.03.tar"
            payload = json.dumps(
                [
                    {
                        "RepoTags": [
                            "192.0.2.10:30443/e2b-orchestration/openeuler:24.03"
                        ],
                        "Config": "config.json",
                    }
                ]
            ).encode()
            with tarfile.open(tar, "w") as handle:
                info = tarfile.TarInfo("manifest.json")
                info.size = len(payload)
                handle.addfile(info, io.BytesIO(payload))
            toml = root / "agentenv.toml"
            toml.write_text(f'image = "{config.image}"\n', encoding="utf-8")
            adapter = SimpleNamespace(
                config=config,
                bundle=root,
                command=Mock(),
                request=SimpleNamespace(config=toml),
                record={"config": {}},
                save=Mock(),
            )
            listed = "192.0.2.10:30443/e2b-orchestration/openeuler:24.03\n"
            with (
                patch.object(agentenv, "output", return_value=listed),
                patch.object(
                    agentenv,
                    "local_harbor_host",
                    return_value="192.0.2.11:30443",
                ),
            ):
                agentenv.AgentEnvRun.ensure_template_image(adapter)
            self.assertEqual(
                adapter.config.image,
                "192.0.2.11:30443/e2b-orchestration/openeuler:24.03",
            )
            self.assertIn("192.0.2.11:30443", toml.read_text(encoding="utf-8"))

    def test_template_image_unreachable_host_falls_back_to_local_harbor(self) -> None:
        import io
        import tarfile

        config = replace(
            CONFIG,
            image="192.0.2.10:30443/e2b-orchestration/openeuler:24.03",
        )
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "images").mkdir()
            tar = root / "images" / "openeuler-24.03.tar"
            payload = json.dumps(
                [
                    {
                        "RepoTags": [
                            "192.0.2.10:30443/e2b-orchestration/openeuler:24.03"
                        ],
                        "Config": "config.json",
                    }
                ]
            ).encode()
            with tarfile.open(tar, "w") as handle:
                info = tarfile.TarInfo("manifest.json")
                info.size = len(payload)
                handle.addfile(info, io.BytesIO(payload))
            toml = root / "agentenv.toml"
            toml.write_text(f'image = "{config.image}"\n', encoding="utf-8")
            adapter = SimpleNamespace(
                config=config,
                bundle=root,
                command=Mock(),
                request=SimpleNamespace(config=toml),
                record={"config": {}},
                save=Mock(),
            )
            listed = "192.0.2.10:30443/e2b-orchestration/openeuler:24.03\n"
            with (
                patch.object(agentenv, "output", return_value=listed),
                patch.object(
                    agentenv,
                    "local_harbor_host",
                    return_value="192.0.2.11:30443",
                ),
                patch.object(agentenv.host, "certificate_hosts", return_value=set()),
            ):
                agentenv.AgentEnvRun.ensure_template_image(adapter)
            self.assertEqual(
                adapter.config.image,
                "192.0.2.11:30443/e2b-orchestration/openeuler:24.03",
            )
            self.assertIn("192.0.2.11:30443", toml.read_text(encoding="utf-8"))

    def test_native_leftovers_lists_each_existing_path(self):
        """aenv.service 未注册时要能点名残留文件，而不是只说“核对现场”。"""

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "server").write_text("", encoding="utf-8")
            adapter = host.AgentEnvHost(Mock(changes={}))
            with (
                patch.object(host, "BIN", root),
                patch.object(host, "AENV_ENV", root / "missing"),
                patch.object(host, "HOME", root / "home"),
            ):
                self.assertEqual(
                    adapter.native_leftovers(),
                    [str(root / "server")],
                )

    def test_missing_ublk_blocks_before_install(self):
        flow = Mock()
        flow.changes = {}
        with (
            patch.object(host, "device", side_effect=[True, False]),
            patch.object(host, "run", return_value=SimpleNamespace(returncode=1)),
            patch.object(
                host.os,
                "uname",
                return_value=SimpleNamespace(release="6.6.test"),
                create=True,
            ),
            self.assertRaisesRegex(CliError, "ublk_drv"),
        ):
            host.AgentEnvHost(flow).preflight()
        flow.command.assert_not_called()


    def test_template_image_mismatch_reports_bundled_image(self):
        config = replace(
            CONFIG, image="192.0.2.11:30443/e2b-orchestration/ubuntu:22.04"
        )
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "images").mkdir()
            (root / "images" / "openeuler-24.03.tar").write_bytes(b"")
            adapter = SimpleNamespace(config=config, bundle=root, command=Mock())
            listed = "192.0.2.10:30443/e2b-orchestration/openeuler:24.03\n"
            with (
                patch.object(agentenv, "output", return_value=listed),
            ):
                with self.assertRaises(CliError) as caught:
                    agentenv.AgentEnvRun.ensure_template_image(adapter)
        message = str(caught.exception)
        self.assertIn("ubuntu:22.04", message)
        self.assertIn("openeuler:24.03", message)
        self.assertIn("agentenv.toml", message)
        self.assertIn("images/", message)

    def test_bundled_template_image_uses_harbor_registry(self):
        endpoint = SimpleNamespace(
            registry="192.0.2.11:30443/e2b-orchestration"
        )
        with patch.object(agentenv, "load_harbor_endpoint", return_value=endpoint):
            self.assertEqual(
                agentenv.bundled_template_image(),
                "192.0.2.11:30443/e2b-orchestration/openeuler:24.03",
            )


class AgentEnvClusterTests(unittest.TestCase):
    def test_network_allocations_include_pod_and_service_ranges(self):
        self.flow.command.return_value = "servicecidrs.networking.k8s.io"
        with patch.object(
            self.adapter,
            "get",
            side_effect=[
                {
                    "items": [
                        {
                            "metadata": {"name": "kubernetes"},
                            "spec": {"cidrs": ["10.96.0.0/12"]},
                        }
                    ]
                },
                {
                    "items": [
                        {
                            "metadata": {"name": "node1"},
                            "spec": {"podCIDR": "10.244.0.0/24"},
                        }
                    ]
                },
                {
                    "items": [
                        {
                            "metadata": {"name": "kubernetes", "namespace": "default"},
                            "spec": {"clusterIP": "10.96.0.1"},
                        },
                        {
                            "metadata": {"name": "headless", "namespace": "default"},
                            "spec": {"clusterIP": "None"},
                        },
                    ]
                },
            ],
        ):
            ranges = self.adapter.network_allocations()
        self.assertEqual(
            [value for value, _ in ranges],
            ["10.96.0.0/12", "10.244.0.0/24", "10.96.0.1"],
        )

    @staticmethod
    def webhook_registration():
        return {
            "kind": "MutatingWebhookConfiguration",
            "metadata": {"name": cluster.WEBHOOK},
            "webhooks": [
                {
                    "name": cluster.POD_WEBHOOK,
                    "rules": [cluster.POD_CREATE],
                    "matchConditions": [{"expression": cluster.RUNTIME_MATCH}],
                    "clientConfig": {"caBundle": ""},
                }
            ],
        }

    @staticmethod
    def webhook_deployment(*, host_network: bool, strategy: dict | None = None):
        return {
            "kind": "Deployment",
            "metadata": {"name": cluster.WEBHOOK},
            "spec": {
                "strategy": strategy or {},
                "template": {
                    "spec": {
                        "nodeName": CONFIG.node,
                        "hostNetwork": host_network,
                        "containers": [{"ports": [{"containerPort": 18449}]}],
                    }
                },
            },
        }

    def test_webhook_preview_extracts_deployment_from_multiple_resources(self):
        target = self.webhook_deployment(host_network=True)
        registration = self.webhook_registration()
        with patch.object(
            cluster.subprocess,
            "run",
            side_effect=[
                subprocess.CompletedProcess(
                    [], 0, json.dumps({"manifest": "manifests"})
                ),
                subprocess.CompletedProcess(
                    [], 0, json.dumps({"kind": "List", "items": [target, registration]})
                ),
            ],
        ) as runner:
            self.assertEqual(
                self.adapter.rendered_webhook(["helm", "upgrade"]),
                (target, registration),
            )
        self.assertIn("--dry-run", runner.call_args_list[0].args[0])
        self.assertIn("--dry-run=client", runner.call_args.args[0])

    def test_pod_only_webhook_port_needs_no_host_check(self):
        self.adapter.check_webhook_ports(self.webhook_deployment(host_network=False))
        self.flow.command.assert_not_called()

    def test_fixed_webhook_port_rejects_other_pods_and_rollout_surge(self):
        live = {
            "metadata": {
                "uid": "deployment-1",
                "annotations": {"meta.helm.sh/release-name": CONFIG.release},
            }
        }
        sets = {
            "items": [
                {
                    "metadata": {
                        "uid": "replicaset-1",
                        "ownerReferences": [
                            {
                                "kind": "Deployment",
                                "uid": "deployment-1",
                                "controller": True,
                            }
                        ],
                    }
                }
            ]
        }
        target = self.webhook_deployment(host_network=True)
        pod = {
            "metadata": {
                "name": "old-webhook",
                "namespace": cluster.NAMESPACE,
                "uid": "pod-1",
            },
            "spec": target["spec"]["template"]["spec"],
        }

        def pods(*args, **kwargs):
            return subprocess.CompletedProcess([], 0, json.dumps({"items": [pod]}))

        with (
            patch.object(self.adapter, "get", side_effect=[live, sets] * 5),
            patch.object(cluster, "run", side_effect=pods),
            patch.object(cluster, "tcp_listener_rows", return_value=[]) as rows,
        ):
            with self.assertRaisesRegex(CliError, "Pod e2b/old-webhook"):
                self.adapter.check_webhook_ports(target)
            pod["metadata"]["ownerReferences"] = [
                {"kind": "ReplicaSet", "uid": "replicaset-1", "controller": True}
            ]
            with self.assertRaisesRegex(CliError, "争用.*18449"):
                self.adapter.check_webhook_ports(target)
            target["spec"]["strategy"] = {"type": "Recreate"}
            self.adapter.check_webhook_ports(target)
            rows.return_value = [
                'LISTEN 0 128 *:18449 *:* users:(("other",pid=1,fd=5))'
            ]
            with (
                patch.object(cluster, "pid_in_pods", return_value=False),
                self.assertRaisesRegex(CliError, "pid=1"),
            ):
                self.adapter.check_webhook_ports(target)
            with patch.object(cluster, "pid_in_pods", return_value=True) as owner:
                self.adapter.check_webhook_ports(target)
            owner.assert_called_once_with("1", {"pod-1"})

    def test_upgrade_port_conflict_stops_before_webhook_secret_or_helm_changes(self):
        target = self.webhook_deployment(host_network=True)
        values = subprocess.CompletedProcess([], 0, '{"webhook":{"enabled":true}}')
        with (
            patch.object(cluster, "run", return_value=values),
            patch.object(
                self.adapter, "webhook_release", return_value={"revision": 10}
            ),
            patch.object(
                self.adapter, "check_webhook_release", return_value=({}, False)
            ),
            patch.object(
                self.adapter,
                "rendered_webhook",
                return_value=(target, self.webhook_registration()),
            ),
            patch.object(
                self.adapter,
                "check_webhook_ports",
                side_effect=CliError("port conflict"),
            ),
            patch.object(self.adapter, "existing_secret") as secret,
            self.assertRaisesRegex(CliError, "port conflict"),
        ):
            self.adapter.webhook(Path("helm"), b"test-key")
        secret.assert_not_called()
        self.flow.command.assert_called_once()
        self.flow.remember.assert_not_called()

    def test_missing_owned_webhook_resources_trigger_upgrade_with_matching_values(self):
        registration = self.webhook_registration()
        deployment = self.webhook_deployment(host_network=False)
        values = {"webhook": {"enabled": True, "agentenvApiURL": CONFIG.api_url}}
        release = {"revision": "25", "status": "deployed"}
        with (
            patch.object(self.adapter, "get", return_value={}),
            patch.object(self.adapter, "webhook_release", return_value=release),
            patch.object(self.adapter, "revision", return_value=25),
            patch.object(
                cluster,
                "run",
                return_value=subprocess.CompletedProcess([], 0, json.dumps(values)),
            ),
            patch.object(
                self.adapter,
                "rendered_webhook",
                return_value=(deployment, registration),
            ),
            patch.object(self.adapter, "webhook_tls_ca", return_value="existing-cert"),
            patch.object(self.adapter, "apply_webhook_ca") as apply_ca,
            patch.object(self.adapter, "ensure_webhook_secret"),
            patch.object(self.adapter, "prepare_webhook_image"),
            patch.object(self.adapter, "verify_webhook") as verify,
        ):
            self.adapter.webhook(Path("helm"), b"test-key")
        self.assertIn("upgrade", self.flow.command.call_args.args[0])
        self.flow.remember.assert_any_call("helm_revision", 25)
        apply_ca.assert_called_once_with({cluster.POD_WEBHOOK: "existing-cert"})
        verify.assert_called_once_with()

    def test_foreign_webhook_blocks_adoption(self):
        foreign = {
            "metadata": {
                "annotations": {
                    "meta.helm.sh/release-name": "e2b-api",
                    "meta.helm.sh/release-namespace": "e2b",
                }
            }
        }
        with patch.object(self.adapter, "get", return_value=foreign):
            for release in ({}, {"revision": "25", "status": "deployed"}):
                with self.assertRaisesRegex(CliError, "已由其他部署管理"):
                    self.adapter.check_webhook_release(release)
        self.flow.command.assert_not_called()

    def test_rollback_disabled_registration_is_reenabled_with_e2b_present(self):
        active = self.webhook_registration()
        disabled = self.webhook_registration()
        disabled["webhooks"][0]["matchConditions"] = [{"expression": "false"}]
        disabled["webhooks"][0]["clientConfig"]["caBundle"] = "existing-cert"
        deployment = self.webhook_deployment(host_network=False)
        resources = {
            "deployment": deployment,
            "service": {"kind": "Service"},
            "mutatingwebhookconfiguration": disabled,
        }
        for resource in resources.values():
            resource.setdefault("metadata", {})["annotations"] = {
                "meta.helm.sh/release-name": CONFIG.release,
                "meta.helm.sh/release-namespace": cluster.NAMESPACE,
            }
        values = {"webhook": {"enabled": True, "agentenvApiURL": CONFIG.api_url}}
        release = {"revision": "27", "status": "deployed"}

        def get(kind, name, *args):
            return (
                {"kind": kind}
                if name == cluster.E2B_WEBHOOK_RELEASE
                else resources[kind]
            )

        with (
            patch.object(self.adapter, "get", side_effect=get),
            patch.object(self.adapter, "webhook_release", return_value=release),
            patch.object(self.adapter, "revision", return_value=27),
            patch.object(
                cluster,
                "run",
                return_value=subprocess.CompletedProcess([], 0, json.dumps(values)),
            ),
            patch.object(
                self.adapter, "rendered_webhook", return_value=(deployment, disabled)
            ) as render,
            patch.object(self.adapter, "apply_webhook_ca"),
            patch.object(self.adapter, "ensure_webhook_secret") as secret,
            patch.object(self.adapter, "prepare_webhook_image"),
            patch.object(self.adapter, "verify_webhook") as verify,
        ):
            self.assertEqual(
                self.adapter.check_webhook_release(release), (resources, False)
            )
            with self.assertRaisesRegex(CliError, "必须限定到 AgentENV Pod"):
                self.adapter.webhook(Path("helm"), b"test-key")
            secret.assert_not_called()
            render.return_value = deployment, active
            self.adapter.webhook(Path("helm"), b"test-key")
        self.assertIn("upgrade", self.flow.command.call_args.args[0])
        self.flow.remember.assert_any_call("helm_revision", 27)
        verify.assert_called_once_with()

    def test_preflight_exception_does_not_allow_unrestricted_registration(self):
        registration = self.webhook_registration()
        registration["webhooks"][0]["matchConditions"] = []
        with self.assertRaisesRegex(CliError, "必须限定到 AgentENV Pod"):
            self.adapter.check_agentenv_registration(registration, allow_disabled=True)

    def test_first_webhook_creates_only_agentenv_resources_even_with_e2b_present(self):
        self.flow.config = replace(CONFIG, api_url="http://127.0.0.1:8000")
        adapter = cluster.AgentEnvCluster(self.flow)
        target = self.webhook_deployment(host_network=False)
        spec = target["spec"]["template"]["spec"]
        spec["volumes"] = [{"name": "tls", "secret": {"secretName": "e2b-webhook-tls"}}]
        image = "registry.local/sandbox/webhook:v1"
        spec["containers"][0]["image"] = image
        spec["containers"][0]["ports"][0]["name"] = "webhook"
        spec["containers"][0]["env"] = [
            {"name": "AGENTENV_API_URL", "value": adapter.config.api_url},
            {
                "name": "AGENTENV_API_KEY",
                "valueFrom": {"secretKeyRef": {"name": "agentenv-api-key"}},
            },
        ]
        installed = []

        def command(args, **kwargs):
            if args[0] == "openssl":
                Path(args[args.index("-out") + 1]).write_bytes(b"certificate")
                Path(args[args.index("-keyout") + 1]).write_bytes(b"private-key")
            if "--atomic" in args:
                output = Path(args[args.index("install") + 2], "resources.yaml")
                installed.extend(map(json.loads, output.read_text().split("\n---\n")))

        self.flow.command.side_effect = command
        self.flow.remember.side_effect = self.flow.changes.__setitem__
        with (
            tempfile.TemporaryDirectory() as directory,
            patch.object(adapter, "webhook_release", return_value={}),
            patch.object(
                adapter,
                "get",
                side_effect=lambda kind, name, *args: (
                    {"metadata": {"name": name}}
                    if name in (cluster.WEBHOOK, cluster.NAMESPACE)
                    else {}
                ),
            ),
            patch.object(
                adapter,
                "rendered_webhook",
                return_value=(target, self.webhook_registration()),
            ),
            patch.object(adapter, "check_webhook_ports") as check_ports,
            patch.object(adapter, "ensure_webhook_secret") as secret,
            patch.object(adapter, "verify_webhook") as verify,
        ):
            archive = Path(directory) / "images/agentenv-webhook-arm64.tar"
            archive.parent.mkdir()
            archive.touch()
            adapter.webhook(Path(directory) / "helm", b"test-key")
            self.flow.host.load_webhook_image.assert_called_once_with(archive, image)
        name = cluster.DEDICATED_WEBHOOK
        self.assertEqual(adapter.secret_name, f"{name}-api-key")
        self.assertEqual(
            [obj["metadata"]["name"] for obj in installed],
            [name, name, name, f"{name}-tls"],
        )
        self.assertTrue(installed[0]["spec"]["template"]["spec"]["hostNetwork"])
        adapter.check_agentenv_registration(installed[2])
        self.assertEqual(
            installed[2]["webhooks"][0]["clientConfig"]["service"]["name"], name
        )
        self.assertEqual(
            installed[2]["webhooks"][0]["clientConfig"]["caBundle"], "Y2VydGlmaWNhdGU="
        )
        check_ports.assert_called_once_with(target, name)
        secret.assert_called_once_with(b"test-key")
        verify.assert_called_once_with()

    def _webhook_image_deployment(self, image: str) -> dict:
        target = self.webhook_deployment(host_network=False)
        spec = target["spec"]["template"]["spec"]
        spec["containers"][0].update(
            image=image,
            imagePullPolicy="IfNotPresent",
            env=[{"name": "AGENTENV_API_URL", "value": self.flow.config.api_url}],
        )
        return target

    def test_prepare_webhook_image_auto_tags_when_tar_missing(self) -> None:
        adapter = cluster.AgentEnvCluster(self.flow)
        image = "localhost/kasandbox/e2b-webhook:agentenv-0.2.4"
        target = self._webhook_image_deployment(image)
        source = "192.0.2.11:30443/e2b-orchestration/e2b-webhook:latest"
        self.flow.host.containerd_images.return_value = [source]
        self.flow.host.webhook_image_candidates.return_value = [source]
        with tempfile.TemporaryDirectory() as directory:
            adapter.prepare_webhook_image(Path(directory) / "helm", target)
        self.flow.host.load_webhook_image.assert_not_called()
        self.flow.host.tag_containerd_image.assert_called_once_with(source, image)

    def test_prepare_webhook_image_reuses_existing_target(self) -> None:
        adapter = cluster.AgentEnvCluster(self.flow)
        image = "localhost/kasandbox/e2b-webhook:agentenv-0.2.4"
        target = self._webhook_image_deployment(image)
        self.flow.host.containerd_images.return_value = [image]
        with tempfile.TemporaryDirectory() as directory:
            adapter.prepare_webhook_image(Path(directory) / "helm", target)
        self.flow.host.load_webhook_image.assert_not_called()
        self.flow.host.tag_containerd_image.assert_not_called()

    def test_prepare_webhook_image_accepts_placeholder_node_when_tar_missing(self) -> None:
        adapter = cluster.AgentEnvCluster(self.flow)
        image = "localhost/kasandbox/e2b-webhook:agentenv-0.2.4"
        target = self._webhook_image_deployment(image)
        target["spec"]["template"]["spec"]["nodeName"] = "node1"
        self.flow.host.containerd_images.return_value = [image]
        with tempfile.TemporaryDirectory() as directory:
            adapter.prepare_webhook_image(Path(directory) / "helm", target)
        self.flow.host.load_webhook_image.assert_not_called()
        self.flow.host.tag_containerd_image.assert_not_called()

    def test_prepare_webhook_image_fails_fast_without_source(self) -> None:
        adapter = cluster.AgentEnvCluster(self.flow)
        image = "localhost/kasandbox/e2b-webhook:agentenv-0.2.4"
        target = self._webhook_image_deployment(image)
        self.flow.host.containerd_images.return_value = []
        self.flow.host.webhook_image_candidates.return_value = []
        with tempfile.TemporaryDirectory() as directory:
            with self.assertRaisesRegex(CliError, "缺少 Webhook 镜像归档"):
                adapter.prepare_webhook_image(Path(directory) / "helm", target)
        self.flow.host.tag_containerd_image.assert_not_called()

    def test_uninstall_removes_only_release_created_by_this_installation(self):
        self.adapter.changes["helm_created"] = "own-marker"
        with (
            patch.object(
                self.adapter, "webhook_release", return_value={"revision": "1"}
            ),
            patch.object(self.adapter, "get", return_value={}),
            patch.object(
                cluster,
                "run",
                return_value=subprocess.CompletedProcess(
                    [], 0, '{"installerOwner":"other"}'
                ),
            ) as values,
        ):
            with self.assertRaisesRegex(CliError, "已有其他变更"):
                self.adapter.restore_webhook()
            self.flow.command.assert_not_called()
            values.return_value.stdout = '{"installerOwner":"own-marker"}'
            self.adapter.restore_webhook()
        self.assertIn("uninstall", self.flow.command.call_args.args[0])
        self.assertIn(CONFIG.release, self.flow.command.call_args.args[0])

    def test_template_miss_matches_only_its_own_webhook_log(self):
        deployment = {"spec": {"selector": {"matchLabels": {"app": "webhook"}}}}
        log = "provider agentenv failed to resolve Pod agentenv-e2e/agentenv-miss-test: template API returned HTTP 404"
        with (
            patch.object(self.adapter, "get", return_value=deployment),
            patch.object(
                cluster, "run", return_value=subprocess.CompletedProcess([], 0, log)
            ) as runner,
        ):
            self.assertTrue(self.adapter.template_miss_logged("agentenv-miss-test"))
            self.assertFalse(self.adapter.template_miss_logged("agentenv-miss-other"))
        self.assertIn("app=webhook", runner.call_args.args[0])

    def test_loopback_requires_webhook_on_the_local_host_network(self):
        self.flow.config = replace(CONFIG, api_url="http://127.0.0.1:8000")
        adapter = cluster.AgentEnvCluster(self.flow)
        with self.assertRaisesRegex(CliError, "hostNetwork"):
            adapter.check_api_route({})
        adapter.check_api_route(
            {
                "spec": {
                    "template": {"spec": {"hostNetwork": True, "nodeName": CONFIG.node}}
                }
            }
        )

    def setUp(self):
        self.flow = Mock(config=CONFIG, changes={})
        self.adapter = cluster.AgentEnvCluster(self.flow)

    def test_cleanup_webhook_leftovers(self):
        registration = {
            "items": [
                {
                    "metadata": {"name": "e2b-webhook"},
                    "webhooks": [
                        {"clientConfig": {"service": {"name": "e2b-webhook", "namespace": "e2b"}}}
                    ],
                }
            ]
        }
        with patch.object(self.adapter, "get", side_effect=[registration, {}]):
            notes = self.adapter.cleanup_webhook_leftovers()
        self.assertFalse(any("Helm 发布" in note[0] for note in notes))
        self.assertTrue(any("Webhook 注册" in note[0] for note in notes))
        self.assertEqual(self.flow.command.call_count, 1)
        args = self.flow.command.call_args.args[0]
        self.assertIn("delete", args)
        self.assertNotIn("uninstall", args)

    def test_ensure_namespace_creates_when_missing(self):
        with patch.object(
            self.adapter,
            "get",
            side_effect=[{}, {"metadata": {"name": CONFIG.namespace}}],
        ):
            self.assertEqual(self.adapter.ensure_namespace(), "已创建")
        self.assertEqual(self.flow.changes["namespace_created"], CONFIG.namespace)
        args = self.flow.command.call_args.args[0]
        self.assertIn("create", args)
        self.assertIn(CONFIG.namespace, args)

    def test_ensure_namespace_keeps_existing_namespace(self):
        with patch.object(
            self.adapter, "get", return_value={"metadata": {"name": CONFIG.namespace}}
        ):
            self.assertEqual(self.adapter.ensure_namespace(), "已存在")
        self.assertNotIn("namespace_created", self.flow.changes)
        self.flow.command.assert_not_called()

    def test_ensure_namespace_fails_when_creation_does_not_stick(self):
        with (
            patch.object(self.adapter, "get", return_value={}),
            self.assertRaisesRegex(CliError, "创建验收命名空间失败"),
        ):
            self.adapter.ensure_namespace()

    def test_cluster_pods_block_removal_of_shared_registration(self):
        self.adapter.changes["helm_revision"] = 5
        with (
            patch.object(
                self.adapter,
                "get",
                side_effect=[
                    {"items": []},
                    {
                        "items": [{"spec": {"runtimeClassName": "agentenv"}}],
                    },
                ],
            ),
            self.assertRaisesRegex(CliError, "仍有 AgentENV Pod"),
        ):
            self.adapter.check_restore()

    def test_no_rollback_over_newer_helm_change(self):
        self.adapter.changes["helm_revision"] = 7
        newer = [
            {"revision": 9, "status": "deployed", "description": "Upgrade complete"}
        ]
        with (
            patch.object(self.adapter, "helm_history", return_value=newer),
            self.assertRaisesRegex(CliError, "其他变更"),
        ):
            self.adapter.restore_webhook()
        self.flow.command.assert_not_called()

    def test_restore_continues_after_helm_already_rolled_back(self):
        self.adapter.changes.update(helm_revision=7, webhook_ca={})
        rolled_back = [
            {"revision": "9", "status": "deployed", "description": "Rollback to 7"}
        ]
        with (
            patch.object(self.adapter, "helm_history", return_value=rolled_back),
            patch.object(self.adapter, "restore_webhook_ca") as restore_ca,
        ):
            self.adapter.restore_webhook()
        restore_ca.assert_called_once_with()
        self.flow.command.assert_not_called()
        self.assertEqual(
            [call.args[0] for call in self.flow.forget.call_args_list],
            ["helm_revision", "webhook_ca", "secret_uid"],
        )

    def test_restore_runtime_class_is_bound_to_the_cluster_instance(self):
        self.adapter.changes["runtimeclass_uid"] = "uid-1"
        with patch.object(
            self.adapter,
            "get",
            return_value={"metadata": {"uid": "uid-1"}},
        ):
            self.adapter.restore_runtime_class()
        self.assertNotIn("runtimeclass_uid", self.flow.changes)
        command = self.flow.command.call_args.args[0]
        self.assertIn("delete", command)
        self.assertIn(cluster.RUNTIME, command)

    def test_helm_failure_can_restore_earlier_revision_without_old_secret(self):
        self.adapter.changes["helm_revision"] = 7
        with (
            patch.object(self.adapter, "helm_history", return_value=[{"revision": 8}]),
            patch.object(self.adapter, "restore_webhook_ca") as restore_ca,
        ):
            self.adapter.restore_webhook()
        args = self.flow.command.call_args.args[0]
        self.assertIn("rollback", args)
        self.assertIn("7", args)
        restore_ca.assert_called_once_with()
        self.assertNotIn("secret", args)

    def test_failed_probe_captures_warning_before_delete_and_keeps_primary_error(self):
        trace = []
        kubelet_error = "snapshot is not ready"

        def read_events(*args):
            trace.append("events")
            self.assertIn("involvedObject.uid=probe-uid,type=Warning", args)
            return {
                "items": [
                    {"reason": "FailedCreatePodSandBox", "message": kubelet_error}
                ]
            }

        def command(args, **kwargs):
            if "wait" in args:
                raise CliError("timeout waiting for Ready")
            self.assertIn("delete", args)
            trace.append("delete")
            return ""

        self.adapter.command = command
        with (
            patch.object(
                self.adapter,
                "submit",
                side_effect=[
                    {
                        "metadata": {
                            "annotations": {"sandbox.cri/template": "test-template"}
                        }
                    },
                    {"metadata": {"uid": "probe-uid"}},
                ],
            ),
            patch.object(
                cluster.subprocess,
                "run",
                return_value=subprocess.CompletedProcess(
                    [],
                    1,
                    "",
                    "admission webhook agentenv denied the request: invalid template",
                ),
            ),
            patch.object(self.adapter, "get", side_effect=read_events),
            patch.object(
                cluster,
                "run",
                return_value=subprocess.CompletedProcess(
                    [], 1, "CRI sandbox not found"
                ),
            ),
            patch.object(
                self.adapter, "wait_removed", side_effect=CliError("cleanup failed")
            ),
            self.assertRaisesRegex(
                CliError, "FailedCreatePodSandBox: snapshot is not ready"
            ),
        ):
            self.adapter.probe("test-template", host.MUX, Path("unused"), b"test-key")
        self.assertEqual(trace, ["events", "delete"])
        self.assertIn("cleanup failed", str(self.flow.runner.log.call_args))

    def test_probe_checks_admission_runs_sdk_and_cleans_up(self):
        with tempfile.TemporaryDirectory() as tmp:
            state = Path(tmp) / "state.json"
            state.write_text(
                json.dumps(
                    {
                        "agentenv": {
                            "pods": {
                                "pods": [
                                    {
                                        "cri_sandbox_id": "test-uid",
                                        "native_sandbox_id": "native-id",
                                    },
                                ]
                            }
                        }
                    }
                )
            )
            self.flow.record = {"sdk_python": "/venv/python"}
            self.adapter.record = self.flow.record
            self.flow.command.side_effect = [
                "",
                '{"status":{"state":"SANDBOX_READY"}}',
                '{"status":{"logPath":"/var/log/agentenv/containers/probe.log"}}',
                "",
            ]
            with (
                patch.object(
                    self.adapter,
                    "submit",
                    side_effect=[
                        {
                            "metadata": {
                                "annotations": {"sandbox.cri/template": "test-template"}
                            }
                        },
                        {"metadata": {"uid": "test-uid"}},
                    ],
                ) as submit,
                patch.object(
                    cluster.subprocess,
                    "run",
                    return_value=subprocess.CompletedProcess(
                        [],
                        1,
                        "",
                        "admission webhook agentenv denied the request: invalid template",
                    ),
                ),
                patch.object(
                    self.adapter,
                    "get",
                    return_value={
                        "status": {
                            "containerStatuses": [{"containerID": "cri://container-id"}]
                        },
                    },
                ),
                patch.object(self.adapter, "sdk_probe") as sdk,
                patch.object(self.adapter, "wait_removed") as removed,
            ):
                self.adapter.probe("test-template", host.MUX, state, b"test-key")
            self.assertEqual(submit.call_count, 2)
            sdk.assert_called_once_with("native-id", b"test-key", "/venv/python")
            removed.assert_called_once_with(host.MUX, "test-uid")
            self.assertIn("delete", self.flow.command.call_args.args[0])

    def test_wait_removed_allows_a_full_kubelet_gc_cycle(self):
        clock = 0

        def sleep(seconds):
            nonlocal clock
            clock += seconds

        def list_pods(args, **kwargs):
            self.assertEqual(args[-2:], ["--id", "test-uid"])
            return "test-uid" if clock < 60 else ""

        self.flow.command.side_effect = list_pods
        self.flow.host.with_credentials.return_value = "[]"
        with (
            patch.object(cluster.time, "monotonic", side_effect=lambda: clock),
            patch.object(cluster.time, "sleep", side_effect=sleep),
        ):
            self.adapter.wait_removed(host.MUX, "test-uid")
        self.assertEqual(clock, 60)
        self.flow.host.health.assert_called_once_with(runtime=True)

    def test_wait_removed_reports_which_record_is_still_present(self):
        for cri_status, expected in (
            ("test-uid", "未移除 CRI Sandbox 记录 test-uid"),
            ("", "未确认 AgentENV 原生 Sandbox 已排空"),
        ):
            with self.subTest(cri_status=cri_status):
                self.flow.command.return_value = cri_status
                self.flow.host.with_credentials.return_value = "[{}]"
                with (
                    patch.object(cluster.time, "monotonic", side_effect=[0, 211]),
                    self.assertRaisesRegex(CliError, expected),
                ):
                    self.adapter.wait_removed(host.MUX, "test-uid")
        self.flow.host.health.assert_not_called()


class AgentEnvUninstallRebuildTests(unittest.TestCase):
    """台账丢失时，卸载应能按基线 + 现场状态重建，而不是直接判死。"""

    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        _isolate_state_dirs(self, self.root)
        self.state = StateStore()
        self.record = self.state.product("agentenv")
        self.record.update(
            status="complete",
            bundle=str(self.root),
            package="agentenv-0.2.4-9.aarch64",
            backup_dir=str(self.root / "backup"),
            config=asdict(CONFIG),
        )
        (self.root / "backup").mkdir()
        (self.root / "backup" / "baseline.json").write_text(
            json.dumps(
                {
                    "kubelet_endpoint": host.CONTAINERD,
                    "helm_revision": None,
                    "packages": {"agentenv": "missing"},
                }
            ),
            encoding="utf-8",
        )
        self.run = agentenv.AgentEnvRun(
            InstallRequest(self.root, self.state), CONFIG
        )
        self.run.host = Mock()
        self.run.host.check_kubelet.return_value = host.MUX
        self.run.host.service_args.return_value = [
            "/opt/e2b-infra/bin/cri-multiplex",
            "--socket=/run/cri-multiplex.sock",
            "--state-dir",
            host.STATE_DIR,
        ]
        self.run.cluster = Mock()
        self.run.cluster.webhook_release.return_value = {"revision": "1"}
        self.run.cluster.helm.return_value = ["helm"]
        self.run.cluster.command.return_value = '{"installerOwner": "own-marker"}'
        self.run.cluster.get.return_value = {"metadata": {"name": CONFIG.namespace}}
        self.run.command = Mock(return_value="0.2.4-cri.23")
        self.run.runner = Mock()

    def _rebuild(self):
        with (
            patch.object(agentenv, "rpm_query", return_value="agentenv-0.2.4-9.aarch64"),
            patch.object(agentenv.host, "KUBELET_OVERRIDE", self.root / "nope.env"),
            patch.object(agentenv.host, "KUBELET_DROPIN", self.root / "nope.conf"),
            patch.object(agentenv.host, "MUX_DROPIN", self.root / "nope-mux.conf"),
        ):
            return self.run.rebuild_changes()

    def test_rebuild_collects_only_confirmed_footprint(self):
        notes = self._rebuild()
        changes = self.record["changes"]
        self.assertTrue(changes["rpm_added"])
        self.assertTrue(changes["runtime_activation"])
        self.assertEqual(changes["mux_endpoint"], host.MUX)
        self.assertEqual(changes["mux_state"], str(Path(host.STATE_DIR) / "state.json"))
        self.assertEqual(changes["helm_created"], "own-marker")
        self.assertEqual(changes["namespace_created"], CONFIG.namespace)
        # kubelet 覆盖文件不存在 → 不认领，避免在共享节点上乱删
        self.assertNotIn("files", changes)
        self.assertTrue(any("未纳入" in note for note, _ in notes))

    def test_rebuild_does_not_claim_shared_unit_or_runtimeclass(self):
        self.run.changes.clear()
        with (
            patch.object(agentenv, "rpm_query", return_value="missing"),
            patch.object(agentenv.host, "KUBELET_OVERRIDE", self.root / "nope.env"),
            patch.object(agentenv.host, "KUBELET_DROPIN", self.root / "nope.conf"),
            patch.object(agentenv.host, "MUX_DROPIN", self.root / "nope-mux.conf"),
        ):
            self.run.rebuild_changes()
        self.assertNotIn("files", self.record["changes"])
        self.assertNotIn("runtimeclass_uid", self.record["changes"])
        self.assertNotIn("node_label", self.record["changes"])

    def _restore_after_activation(self, *, rpm: str, native_started: bool = False):
        self.run.changes.clear()
        self.run.changes["runtime_activation"] = True
        if native_started:
            self.run.changes["native_started"] = True
        self.run.require_no_sandbox = Mock()
        self.run.release_vm_pool = Mock(return_value=None)
        self.run.host = Mock()
        self.run.host.active.return_value = False
        self.run.cluster = Mock()
        self.run.cluster.cleanup_webhook_leftovers.return_value = []
        self.run.command = Mock(side_effect=["0.2.4-cri.22", "native"])
        with patch.object(agentenv, "rpm_query", return_value=rpm):
            self.run.restore()
        return self.run.host

    def test_restore_restarts_native_service_after_deactivation(self):
        mock_host = self._restore_after_activation(
            rpm="agentenv-0.2.4-9.aarch64"
        )
        mock_host.stop_runtime_service.assert_called_once_with()
        mock_host.with_credentials.assert_called_once_with(
            [host.CONTROL, "deactivate", "--drained"]
        )
        mock_host.start_service.assert_called_once_with(restart=True)

    def test_restore_repairs_retry_after_rpm_removed(self):
        mock_host = self._restore_after_activation(rpm="missing")
        mock_host.stop_runtime_service.assert_not_called()
        mock_host.with_credentials.assert_not_called()
        mock_host.start_service.assert_called_once_with(restart=True)

    def test_restore_keeps_originally_stopped_service_stopped(self):
        mock_host = self._restore_after_activation(
            rpm="missing", native_started=True
        )
        mock_host.start_service.assert_not_called()

    def test_release_vm_pool_accepts_native_health_after_restart(self):
        from subprocess import CompletedProcess

        flow = object.__new__(agentenv.AgentEnvRun)
        flow.changes = {}
        flow.command = Mock()
        flow.host = Mock()
        flow.host.config_path.return_value = self.root / "missing.toml"
        flow.host.active.side_effect = [True, True, False]
        with patch.object(
            agentenv,
            "run",
            return_value=CompletedProcess([], 1, ""),
        ):
            note = flow.release_vm_pool()
        self.assertEqual(note, ("预热池", "已释放"))
        flow.host.health.assert_called_once_with()

    def _uninstall(self):
        self.state.save()
        request = UninstallRequest(
            self.state, drained=True, keep_harbor=True, progress=None
        )
        with (
            patch.object(agentenv, "rpm_query", return_value="agentenv-0.2.4-9.aarch64"),
            patch.object(agentenv, "installer_lock", side_effect=nullcontext),
            patch.object(agentenv, "AgentEnvRun", return_value=self.run),
            patch.object(agentenv, "StepRunner") as runner,
            patch.object(agentenv.host, "KUBELET_OVERRIDE", self.root / "nope.env"),
            patch.object(agentenv.host, "KUBELET_DROPIN", self.root / "nope.conf"),
            patch.object(agentenv.host, "MUX_DROPIN", self.root / "nope-mux.conf"),
            redirect_stdout(StringIO()),
        ):
            agentenv.AgentEnvProduct().uninstall(request)
        return runner

    def test_uninstall_proceeds_with_rebuilt_ledger(self):
        self.record["changes"] = {}
        runner = self._uninstall()
        runner.return_value.execute.assert_called_once()
        self.assertEqual(StateStore().run_status("agentenv"), "uninstalled")

    def test_uninstall_refuses_when_rpm_version_differs(self):
        self.record["changes"] = {}
        self.state.save()
        request = UninstallRequest(
            self.state, drained=True, keep_harbor=True, progress=None
        )
        with (
            patch.object(agentenv, "rpm_query", return_value="agentenv-0.2.5-1.aarch64"),
            patch.object(agentenv, "installer_lock", side_effect=nullcontext),
            patch.object(agentenv, "AgentEnvRun", return_value=self.run),
            self.assertRaisesRegex(CliError, "版本不一致"),
        ):
            agentenv.AgentEnvProduct().uninstall(request)


class AgentEnvWorkflowTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        _isolate_state_dirs(self, self.root)
        self.state = StateStore()
        self.request = InstallRequest(
            self.root, self.state, config=self.root / "node.toml", drained=True
        )
        self.product = agentenv.AgentEnvProduct()
        self.flow = Mock()
        self.flow.record = self.state.product("agentenv")
        self.flow.changes = {}
        self.flow.runner = Mock()
        self.flow.offline_tools.side_effect = nullcontext
        self.guard = []
        for name in (
            "bootstrap",
            "preflight",
            "install_packages",
            "native",
            "activate",
            "ensure_template_image",
            "template",
            "mux",
            "admission",
            "verify",
        ):
            getattr(self.flow, name).side_effect = self.success(name)

    def success(self, name):
        def done():
            self.guard.append(name)
            # 模拟真实步骤写入台账：回滚只看本次新增的键。
            if name == "install_packages":
                self.flow.changes["rpm_added"] = True
            elif name == "native":
                self.flow.changes["native_started"] = True
            elif name == "activate":
                self.flow.changes["runtime_activation"] = True
            elif name == "mux":
                self.flow.changes["mux_endpoint"] = "unix:///run/cri-multiplex.sock"
                self.flow.changes["mux_state"] = "/var/lib/cri-multiplex/state/state.json"
            elif name == "admission":
                self.flow.changes["helm_created"] = "owner"
            return []

        return done

    def run_install(self):
        with (
            patch.object(self.state, "reload"),
            patch.object(self.state, "save"),
            patch.object(agentenv.Config, "load", return_value=CONFIG),
            patch.object(agentenv, "installer_lock", side_effect=nullcontext),
            patch.object(agentenv, "backup_root", return_value=self.root),
            patch.object(agentenv, "AgentEnvRun", return_value=self.flow),
            patch(
                "kasandbox_deploy.engine.runner.log_dir",
                return_value=self.root / "logs",
            ),
            redirect_stdout(StringIO()),
        ):
            self.product.install(self.request)

    def test_fresh_node_runs_install_steps_in_order(self):
        self.run_install()
        self.assertEqual(
            self.guard,
            [
                "bootstrap",
                "preflight",
                "install_packages",
                "native",
                "activate",
                "ensure_template_image",
                "template",
                "mux",
                "admission",
                "verify",
            ],
        )
        self.assertEqual(self.flow.record["status"], "complete")
        self.flow.restore.assert_not_called()

    def test_reinstall_validates_without_replacing_services(self):
        self.flow.record["status"] = "complete"
        self.flow.record["config"] = {"node": "node1"}
        self.flow.changes["mux_endpoint"] = "unix:///run/cri-multiplex.sock"
        self.run_install()
        self.assertEqual(self.guard, ["preflight", "template", "verify"])
        self.flow.install_packages.assert_not_called()
        self.flow.mux.assert_not_called()

    def test_complete_record_without_ledger_runs_full_repair(self):
        """status=complete 但没有台账（旧版回滚清空过）不能短路，必须重跑。"""

        self.flow.record["status"] = "complete"
        self.flow.record["config"] = {"node": "node1"}
        self.run_install()
        self.assertEqual(self.guard, [
            "bootstrap",
            "preflight",
            "install_packages",
            "native",
            "activate",
            "ensure_template_image",
            "template",
            "mux",
            "admission",
            "verify",
        ])

    def test_failed_admission_rolls_back_and_removes_new_rpm(self):
        self.flow.admission.side_effect = CliError("webhook failed")
        with self.assertRaisesRegex(CliError, "webhook failed"):
            self.run_install()
        self.flow.restore.assert_called_once_with()
        self.flow.remove.assert_called_once_with()
        self.flow.verify.assert_not_called()
        self.assertEqual(self.flow.record["status"], "failed")
        # 本次新增的台账已回退，记录里不会残留 rpm_added。
        self.assertNotIn("rpm_added", self.flow.changes)

    def test_pending_previous_ledger_blocks_reinstall(self):
        """上次回退未完成的台账必须阻止重装，避免把遗留改动带入 inherited。"""

        previous = {
            "rpm_added": True,
            "native_started": True,
            "runtime_activation": True,
            "mux_endpoint": "unix:///run/cri-multiplex.sock",
            "mux_state": "/var/lib/cri-multiplex/state/state.json",
            "helm_created": "owner",
        }
        self.flow.changes.update(previous)
        self.flow.record["status"] = "failed"
        self.flow.record["config"] = {"node": "node1"}
        with self.assertRaisesRegex(CliError, "检测到未回退的 AgentENV 安装"):
            self.run_install()
        self.flow.admission.assert_not_called()
        self.flow.restore.assert_not_called()
        self.flow.remove.assert_not_called()
        self.assertEqual(self.flow.changes, previous)
        self.assertEqual(self.flow.record["status"], "failed")


class RestoreCriWithoutMuxTests(unittest.TestCase):
    """mux 不可用时，回退不能重启它、不能等 CRI，还要把 kubelet 拉回 containerd。"""

    def _host(self, root: pathlib.Path):
        from kasandbox_deploy.products import agentenv_host as module

        host = object.__new__(module.AgentEnvHost)
        host.changes = {"files": {str(module.MUX_DROPIN): "x"}, "mux_endpoint": "unix:///run/cri-multiplex.sock"}
        host.command = lambda args, **kw: ""
        host.remove_file = lambda path, **kw: True
        host.file_drifted = lambda path: False
        host.check_kubelet = lambda: "unix:///run/cri-multiplex.sock"
        host.kubelet_endpoint = lambda: "unix:///run/cri-multiplex.sock"
        host.force_kubelet_containerd = lambda: "containerd"
        host.wait_cri = lambda endpoint: (_ for _ in ()).throw(AssertionError("不应等待 CRI"))
        return host

    def test_skips_restart_and_wait_when_mux_is_gone(self) -> None:
        import tempfile

        from unittest.mock import patch

        from kasandbox_deploy.products import agentenv_host as module

        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            host = self._host(root)
            calls: list[list[str]] = []
            host.command = lambda args, **kw: calls.append(list(args))
            with patch.object(module, "MUX_UNIT", root / "missing.service"), patch.object(
                module, "E2B_DIR", root
            ), patch.object(module, "KUBELET_DROPIN", root / "missing-dropin"), patch.object(
                module, "KUBELET_OVERRIDE", root / "missing-override"
            ):
                host.restore_cri()
        self.assertFalse(any(c[:2] == ["systemctl", "restart"] and "cri-multiplex" in c for c in calls), calls)


class HealthStabilityTests(unittest.TestCase):
    """健康检查要连续成功，且 activation 后强制重启。"""

    def _host(self):
        from kasandbox_deploy.products import agentenv_host as module

        return object.__new__(module.AgentEnvHost)

    def test_requires_three_consecutive_successes(self) -> None:
        import tempfile
        from unittest.mock import patch

        from kasandbox_deploy.products import agentenv_host as module

        host = self._host()
        socket = pathlib.Path(tempfile.mkdtemp()) / "rt.sock"
        socket.write_text("")
        responses = ["204", "000", "204", "204", "204"]
        calls = {"n": 0}

        def fake_run(args, **kw):
            index = min(calls["n"], len(responses) - 1)
            calls["n"] += 1
            code = responses[index]
            return unittest.mock.Mock(returncode=0 if code == "204" else 7, stdout=code)

        with patch.object(module, "RUNTIME", f"unix://{socket}"), patch.object(
            module, "run", side_effect=fake_run
        ), patch.object(module.time, "sleep"):
            host.health(timeout=30)          # 中间夹一次失败也必须重来
        self.assertGreaterEqual(calls["n"], 5)

    def test_restart_action_is_used_after_activation(self) -> None:
        from unittest.mock import patch

        from kasandbox_deploy.products import agentenv_host as module

        host = self._host()
        calls: list[list[str]] = []
        with patch.object(module.AgentEnvHost, "is_active", return_value=True), patch.object(
            module, "run", side_effect=lambda args, **kw: (calls.append(list(args)), unittest.mock.Mock(returncode=0, stdout=""))[1]
        ):
            note = host.start_service(restart=True)
        self.assertIn("重启", note)
        self.assertEqual(calls, [["systemctl", "restart", "aenv"]])


class BenchSnapshotRestartTests(unittest.TestCase):
    """E2B 重装后预热池里的 firecracker socket 失效，压测要重启 aenv 再重试。"""

    def test_restarts_aenv_on_a_stale_pool_entry(self) -> None:
        from unittest.mock import patch

        from kasandbox_deploy.core.errors import CliError
        from kasandbox_deploy.engine import agentenv_bench as module

        job = object.__new__(module.AgentEnvBenchJob)
        job._stop = lambda: False
        calls = {"n": 0}
        commands: list[list[str]] = []

        def fake_create(path):
            calls["n"] += 1
            if calls["n"] == 1:
                raise CliError(
                    "Failed to load snapshot with file backend: Request failed: "
                    "client error (Connect): Connection refused (os error 111)"
                )
            return "sid-ok"

        def fake_run(args, **kw):
            commands.append(list(args))
            return unittest.mock.Mock(returncode=0, stdout="")

        with patch.object(module.AgentEnvBenchJob, "_create", side_effect=fake_create), patch.object(
            module, "run", side_effect=fake_run
        ), patch.object(module.time, "sleep"):
            self.assertEqual(job._create_with_retry("http"), "sid-ok")
        self.assertTrue(any(c[:2] == ["systemctl", "restart"] for c in commands), commands)


class BenchUblkRetryTests(unittest.TestCase):
    """ublk daemon 的 socket 消失时，重启 aenv 再重试。"""

    def test_restarts_aenv_before_retrying(self) -> None:
        from unittest.mock import patch

        from kasandbox_deploy.core.errors import CliError
        from kasandbox_deploy.engine import agentenv_bench as module

        job = object.__new__(module.AgentEnvBenchJob)
        job._stop = lambda: False
        calls = {"n": 0}
        commands: list[list[str]] = []

        def fake_create(path):
            calls["n"] += 1
            if calls["n"] == 1:
                raise CliError(
                    "create overlaybd runtime device via daemon: connect to ublk daemon "
                    "socket: /run/aenv/ublk-daemon.sock: No such file or directory"
                )
            return "sid-ok"

        def fake_run(args, **kw):
            commands.append(list(args))
            return unittest.mock.Mock(returncode=0, stdout="")

        with patch.object(module.AgentEnvBenchJob, "_create", side_effect=fake_create), patch.object(
            module, "run", side_effect=fake_run
        ), patch.object(module.time, "sleep"):
            self.assertEqual(job._create_with_retry("http"), "sid-ok")
        self.assertTrue(
            any(c[:2] == ["systemctl", "restart"] for c in commands), commands
        )


class BenchCreateRetryTests(unittest.TestCase):
    """重启 aenv 后快照后端可能还没就绪，这类错误要重试。"""

    def _job(self):
        from kasandbox_deploy.engine import agentenv_bench as module

        job = object.__new__(module.AgentEnvBenchJob)
        job._stop = lambda: False
        job.template_id = "tpl"
        job.timeout = 60
        return job

    def test_retries_a_transient_snapshot_error(self) -> None:
        from unittest.mock import patch

        from kasandbox_deploy.core.errors import CliError
        from kasandbox_deploy.engine import agentenv_bench as module

        job = self._job()
        calls = {"n": 0}

        def fake_create(path):
            calls["n"] += 1
            if calls["n"] < 3:
                raise CliError(
                    "Failed to load snapshot with file backend: Connection refused"
                )
            return "sid-1"

        with patch.object(module.AgentEnvBenchJob, "_create", side_effect=fake_create), patch.object(
            module.time, "sleep"
        ), patch.object(module, "run", return_value=unittest.mock.Mock(returncode=0, stdout="")):
            self.assertEqual(job._create_with_retry("http"), "sid-1")
        self.assertEqual(calls["n"], 3)

    def test_does_not_retry_other_errors(self) -> None:
        from unittest.mock import patch

        from kasandbox_deploy.core.errors import CliError
        from kasandbox_deploy.engine import agentenv_bench as module

        job = self._job()
        with patch.object(
            module.AgentEnvBenchJob, "_create", side_effect=CliError("template not found")
        ) as create, patch.object(module.time, "sleep"):
            with self.assertRaises(CliError):
                job._create_with_retry("http")
        self.assertEqual(create.call_count, 1)


class BenchSnapshotBackendTests(unittest.TestCase):
    """压测开始前要把重装后恢复的 p2p_enabled 再关掉。"""

    def _run(self, text: str):
        import tempfile
        from unittest.mock import patch

        from kasandbox_deploy.engine import agentenv_bench as bench

        config = pathlib.Path(tempfile.mkdtemp()) / "config.toml"
        config.write_text(text, encoding="utf-8")
        calls: list[list[str]] = []
        with patch.object(bench, "AENV_CONFIG", config), patch.object(
            bench, "run", side_effect=lambda args, **kw: calls.append(list(args))
        ):
            note = bench.ensure_local_snapshot_backend()
        return note, config, calls

    def test_turns_p2p_off_before_the_run(self) -> None:
        note, config, calls = self._run("[snapshot]\np2p_enabled = true\n")
        self.assertIn("已禁用", note)
        self.assertIn("p2p_enabled = false", config.read_text(encoding="utf-8"))
        self.assertTrue(any(c[:2] == ["systemctl", "restart"] for c in calls), calls)

    def test_leaves_an_explicit_cluster_alone(self) -> None:
        note, config, _calls = self._run(
            "[scheduler]\nscheduler_endpoint = \"http://x:9090\"\n[snapshot]\np2p_enabled = true\n"
        )
        self.assertEqual(note, "")
        self.assertIn("p2p_enabled = true", config.read_text(encoding="utf-8"))


class SnapshotP2PTests(unittest.TestCase):
    """单机部署不能保留 p2p_enabled=true，否则创建沙箱 500。"""

    def _host(self):
        from kasandbox_deploy.products import agentenv_host as module

        return object.__new__(module.AgentEnvHost)

    def _run(self, text: str, *, has_endpoint: bool = False):
        import tempfile
        from unittest.mock import patch

        from kasandbox_deploy.products import agentenv_host as module

        config = pathlib.Path(tempfile.mkdtemp()) / "config.toml"
        config.write_text(text, encoding="utf-8")
        host = self._host()
        host.health = lambda **kw: None
        calls: list[list[str]] = []

        def fake_run(args, **kw):
            calls.append(list(args))
            return unittest.mock.Mock(returncode=0, stdout="")

        host.config_path = lambda: config
        with patch.object(module, "run", side_effect=fake_run):
            note = host.disable_unavailable_p2p()
        return note, config, calls

    def test_disables_p2p_without_a_cluster(self) -> None:
        note, config, calls = self._run("[snapshot]\nrepository_backend = \"posix_fs\"\np2p_enabled = true\n")
        self.assertIn("已禁用", note)
        self.assertIn("p2p_enabled = false", config.read_text(encoding="utf-8"))
        self.assertTrue(any(c[:2] == ["systemctl", "restart"] for c in calls), calls)

    def test_keeps_p2p_when_a_scheduler_is_configured(self) -> None:
        note, config, calls = self._run(
            "[cluster]\nscheduler_endpoint = \"http://127.0.0.1:9090\"\n"
            "[snapshot]\np2p_enabled = true\n"
        )
        self.assertIn("保留启用", note)
        self.assertIn("p2p_enabled = true", config.read_text(encoding="utf-8"))
        self.assertEqual(calls, [])

    def test_noop_when_already_disabled(self) -> None:
        note, _config, _calls = self._run("[snapshot]\np2p_enabled = false\n")
        self.assertIn("未启用", note)


class ServiceStartTests(unittest.TestCase):
    """激活脚本不启动服务，必须显式 start 否则健康检查必然失败。"""

    def _host(self):
        from kasandbox_deploy.products import agentenv_host as module

        return object.__new__(module.AgentEnvHost)

    def test_skips_start_when_already_active(self) -> None:
        from unittest.mock import patch

        from kasandbox_deploy.products import agentenv_host as module

        host = self._host()
        calls: list[list[str]] = []
        with patch.object(module.AgentEnvHost, "is_active", return_value=True), patch.object(
            module, "run", side_effect=lambda args, **kw: calls.append(list(args))
        ):
            self.assertIn("已在运行", host.start_service())
        self.assertEqual(calls, [])

    def test_is_active_reads_systemctl(self) -> None:
        from unittest.mock import patch

        from kasandbox_deploy.products import agentenv_host as module

        host = self._host()
        with patch.object(
            module, "run", return_value=unittest.mock.Mock(returncode=0, stdout="active\n")
        ):
            self.assertTrue(host.is_active("aenv"))
        with patch.object(
            module, "run", return_value=unittest.mock.Mock(returncode=3, stdout="inactive\n")
        ):
            self.assertFalse(host.is_active("aenv"))

    def test_starts_the_unit_when_inactive(self) -> None:
        from unittest.mock import patch

        from kasandbox_deploy.products import agentenv_host as module

        host = self._host()
        calls: list[list[str]] = []

        def fake_run(args, **kw):
            calls.append(list(args))
            return unittest.mock.Mock(returncode=0, stdout="")

        with patch.object(module.AgentEnvHost, "is_active", return_value=False), patch.object(
            module, "run", side_effect=fake_run
        ):
            self.assertIn("已启动", host.start_service())
        self.assertEqual(calls, [["systemctl", "start", "aenv"]])


class RuntimeBusyTests(unittest.TestCase):
    """vendor 包脚本 cp 覆盖 /usr/local/bin/server 前必须让它退出。"""

    def test_detects_a_running_runtime_binary(self) -> None:
        from unittest.mock import patch

        from kasandbox_deploy.products import agentenv_host as module

        def fake_listdir(path):
            return ["1", "4242", "self"]

        def fake_readlink(path):
            if "/4242/" in path:
                return "/usr/local/bin/server"
            raise OSError("no")

        with patch.object(module.os, "listdir", side_effect=fake_listdir), patch.object(
            module.os, "readlink", side_effect=fake_readlink
        ):
            self.assertEqual(module.AgentEnvHost.runtime_busy(), "/usr/local/bin/server")

    def test_stop_waits_until_the_binary_is_free(self) -> None:
        from unittest.mock import patch

        from kasandbox_deploy.products import agentenv_host as module

        host = object.__new__(module.AgentEnvHost)
        calls: list[list[str]] = []

        def fake_run(args, **kw):
            calls.append(list(args))
            return unittest.mock.Mock(returncode=0, stdout="")

        # 第一次忙、第二次空闲
        with patch.object(
            module.AgentEnvHost, "runtime_busy", side_effect=["/usr/local/bin/server", ""]
        ), patch.object(module, "run", side_effect=fake_run), patch.object(module.time, "sleep"):
            note = host.stop_runtime_service()
        self.assertIn("空闲", note)
        self.assertTrue(any(c[:2] == ["systemctl", "stop"] for c in calls), calls)


class MuxUnusableFallbackTests(unittest.TestCase):
    """安装前的 endpoint 是 mux，但 mux 已不可用时，回退不能把节点指过去。"""

    def test_mux_usable_requires_unit_and_binary(self) -> None:
        import tempfile

        from unittest.mock import patch

        from kasandbox_deploy.products import agentenv_host as module

        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            host = object.__new__(module.AgentEnvHost)
            host.changes = {}
            with patch.object(module, "MUX_UNIT", root / "missing.service"), patch.object(
                module, "E2B_DIR", root
            ):
                self.assertFalse(host.mux_usable())
            (root / "bin").mkdir()
            (root / "bin" / "cri-multiplex").write_bytes(b"ELF")
            unit = root / "cri-multiplex.service"
            unit.write_text("[Service]\n", encoding="utf-8")
            with patch.object(module, "MUX_UNIT", unit), patch.object(module, "E2B_DIR", root):
                self.assertTrue(host.mux_usable())

    def test_force_containerd_rewrites_flags(self) -> None:
        import tempfile

        from unittest.mock import patch

        from kasandbox_deploy.products import agentenv_host as module

        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            flags = root / "kubeadm-flags.env"
            flags.write_text(
                'KUBELET_KUBEADM_ARGS="--container-runtime-endpoint=unix:///run/cri-multiplex.sock"\n',
                encoding="utf-8",
            )
            host = object.__new__(module.AgentEnvHost)
            host.changes = {}
            calls = []
            host.command = lambda args, **kw: calls.append(list(args))
            with patch.object(module, "KUBELET_FLAGS", flags):
                note = host.force_kubelet_containerd()
            self.assertIn("containerd", flags.read_text(encoding="utf-8"))
            self.assertTrue((root / "kubeadm-flags.env.bak-kasandbox").is_file())
            self.assertEqual(note, "containerd")
            self.assertTrue(any(c[:2] == ["systemctl", "restart"] for c in calls), calls)


class CliCredentialsTests(unittest.TestCase):
    """服务重装后 API Key 会变，CLI 凭据要跟着刷新，否则 401。"""

    def test_writes_credentials_with_600(self) -> None:
        import tempfile

        from kasandbox_deploy.products import agentenv_host as module

        with tempfile.TemporaryDirectory() as tmp:
            host = object.__new__(module.AgentEnvHost)
            host.changes = {}
            host.key = lambda: b"k" * 68
            old = os.environ.get("XDG_CONFIG_HOME")
            os.environ["XDG_CONFIG_HOME"] = tmp
            try:
                note = host.persist_cli_credentials()
            finally:
                if old is None:
                    os.environ.pop("XDG_CONFIG_HOME", None)
                else:
                    os.environ["XDG_CONFIG_HOME"] = old
            target = pathlib.Path(tmp) / "aenv" / "credentials"
            self.assertTrue(target.is_file())
            self.assertIn("api_key", target.read_text(encoding="utf-8"))
            self.assertEqual(target.stat().st_mode & 0o777, 0o600)
            self.assertIn("已刷新", note)

    def test_second_call_is_noop(self) -> None:
        import tempfile

        from kasandbox_deploy.products import agentenv_host as module

        with tempfile.TemporaryDirectory() as tmp:
            host = object.__new__(module.AgentEnvHost)
            host.changes = {}
            host.key = lambda: b"k" * 68
            old = os.environ.get("XDG_CONFIG_HOME")
            os.environ["XDG_CONFIG_HOME"] = tmp
            try:
                host.persist_cli_credentials()
                self.assertIn("已是最新", host.persist_cli_credentials())
            finally:
                if old is None:
                    os.environ.pop("XDG_CONFIG_HOME", None)
                else:
                    os.environ["XDG_CONFIG_HOME"] = old


class AgentEnvEmptyListTests(unittest.TestCase):
    """没配置/没模板时列表应为空，而不是 ERROR 行。"""

    def test_auth_failure_raises(self) -> None:
        from unittest.mock import patch

        from kasandbox_deploy.engine import template_agentenv as engine

        failed = type(
            "R", (), {"returncode": 1,
                      "stdout": "Error: authentication failed (HTTP 401 Unauthorized); run `aenv auth` to update your API key",
                      "stderr": ""},
        )()
        with patch.object(engine, "run", return_value=failed) as run:
            with self.assertRaises(CliError) as records_error:
                engine.list_template_records()
            with self.assertRaises(CliError) as list_error:
                engine.list_templates()
        self.assertIn("authentication failed", str(records_error.exception))
        self.assertIn("401", str(list_error.exception))
        self.assertFalse(run.call_args.kwargs["merge_stderr"])

    def test_other_failures_still_raise(self) -> None:
        from unittest.mock import patch

        from kasandbox_deploy.core.errors import CliError
        from kasandbox_deploy.engine import template_agentenv as engine

        failed = type("R", (), {"returncode": 1, "stdout": "Error: database is locked", "stderr": ""})()
        with patch.object(engine, "run", return_value=failed):
            with self.assertRaises(CliError):
                engine.list_template_records()


class NetworkRelocationTests(unittest.TestCase):
    """AgentENV 默认网段与 E2B 相同时应自动规划到空闲网段。"""

    def test_plan_skips_conflicting_subnets(self):
        from kasandbox_deploy.products import agentenv_host as module

        host = module.AgentEnvHost(Mock(config=CONFIG))
        occupied = [
            ("10.11.0.1/32", "宿主机路由 10.11.0.1 dev veth-1"),
            ("10.12.0.3/32", "宿主机路由 10.12.0.3 dev veth-1"),
        ]
        plan = host.network_plan.plan_network_pool(occupied, [])
        self.assertEqual(plan["host_interaction_cidr"], "10.21.0.0/16")
        self.assertEqual(plan["veth_cidr"], "10.22.0.0/16")

    def test_apply_is_noop_without_config_file(self):
        from kasandbox_deploy.products import agentenv_host as module

        with tempfile.TemporaryDirectory() as tmp:
            host = module.AgentEnvHost(Mock(config=CONFIG))
            with patch.object(
                host, "config_path", return_value=pathlib.Path(tmp) / "missing.toml"
            ):
                self.assertEqual(
                    host.apply_network_plan(
                        {
                            "host_interaction_cidr": "10.21.0.0/16",
                            "veth_cidr": "10.22.0.0/16",
                        }
                    ),
                    "",
                )


class AdoptOwnLeftoversTests(unittest.TestCase):
    """自己上次留下的原生文件可以接管；来路不明的手装环境仍要拒绝。"""

    def _host(self, record, version="aenv 0.2.4"):
        from unittest.mock import MagicMock

        from kasandbox_deploy.products import agentenv_host as module

        flow = MagicMock()
        flow.state.data = {"products": {"agentenv": record}}
        host = object.__new__(module.AgentEnvHost)
        host.flow = flow
        host.changes = {}
        host.command = lambda args, **kw: version
        return host

    def test_adopts_when_record_and_version_match(self) -> None:
        self.assertTrue(self._host({"status": "failed", "backup_dir": "/b"})._adopt_own_leftovers())

    def test_refuses_without_record(self) -> None:
        self.assertFalse(self._host({})._adopt_own_leftovers())

    def test_refuses_on_version_mismatch(self) -> None:
        host = self._host({"status": "complete"}, version="aenv 0.3.0")
        self.assertFalse(host._adopt_own_leftovers())


class CRIUninstallDriftTests(unittest.TestCase):
    """cri-multiplex 单元被别的产品重写后，卸载不能中断、也不能停别人的服务。"""

    def _host(self, tmp: pathlib.Path):
        from kasandbox_deploy.products import agentenv_host as module

        host = object.__new__(module.AgentEnvHost)
        host.changes = {"files": {}, "previous_endpoint": "unix:///run/containerd/containerd.sock"}
        host.commands = []
        host.command = lambda args, **kw: host.commands.append(list(args))
        host.check_kubelet = lambda: "unix:///run/containerd/containerd.sock"
        host.wait_cri = lambda endpoint: None
        return host, module

    def test_drifted_mux_unit_is_left_alone(self) -> None:
        import tempfile

        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            unit = root / "cri-multiplex.service"
            unit.write_text("[Service]\nExecStart=/new\n", encoding="utf-8")
            host, module = self._host(root)
            host.changes["files"][str(unit)] = "c29tZXRoaW5nLWVsc2U="
            # 把常量指向临时文件，避免动到真实 /etc
            with patch.object(module, "MUX_UNIT", unit):
                host.remove_file(unit, keep_on_drift=True)
            self.assertTrue(unit.exists(), "被别人改写的单元不能被删")
            self.assertNotIn(str(unit), host.changes["files"])

    def test_forget_drifted_files_prunes_records_only(self) -> None:
        import tempfile

        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            ours = root / "ours.conf"
            ours.write_text("[Service]\nok\n", encoding="utf-8")
            taken = root / "taken.service"
            taken.write_text("[Service]\nother product\n", encoding="utf-8")
            host, module = self._host(root)
            from kasandbox_deploy.products.agentenv_host import encode

            host.changes["files"] = {
                str(ours): encode(ours.read_bytes()),
                str(taken): encode(b"[Service]\nours\n"),
            }
            host.flow = unittest.mock.MagicMock()
            drifted = host.forget_drifted_files()
            self.assertEqual(drifted, [str(taken)])
            self.assertIn(str(ours), host.changes["files"])
            self.assertNotIn(str(taken), host.changes["files"])
            self.assertTrue(taken.exists(), "被接管的文件不能被删")

    def test_matching_file_is_removed(self) -> None:
        import tempfile

        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            unit = root / "cri-multiplex.service"
            unit.write_text("[Service]\nExecStart=/ours\n", encoding="utf-8")
            host, module = self._host(root)
            from kasandbox_deploy.products.agentenv_host import encode

            host.changes["files"][str(unit)] = encode(unit.read_bytes())
            self.assertTrue(host.remove_file(unit, keep_on_drift=True))
            self.assertFalse(unit.exists())


class CompatAwareAgentEnvTests(unittest.TestCase):
    """换包时可配置的 CRI 前缀与模板底图。"""

    def test_bundled_template_image_reads_compat(self) -> None:
        import json
        import tempfile

        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "metadata").mkdir()
            (root / "metadata" / "compat.json").write_text(
                json.dumps({"agentenv_template_image": "openeuler:25.03"}),
                encoding="utf-8",
            )
            endpoint = SimpleNamespace(
                registry="172.169.0.1:30443/e2b-orchestration"
            )
            with patch.object(agentenv, "load_harbor_endpoint", return_value=endpoint):
                self.assertEqual(
                    agentenv.bundled_template_image(root),
                    "172.169.0.1:30443/e2b-orchestration/openeuler:25.03",
                )

    def test_activation_uses_compat_cri_prefix(self) -> None:
        import json
        import tempfile

        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "metadata").mkdir()
            (root / "metadata" / "compat.json").write_text(
                json.dumps({"agentenv_cri_prefix": "0.3.0-cri."}),
                encoding="utf-8",
            )
            run = object.__new__(agentenv.AgentEnvRun)
            run.bundle = root
            run.host = Mock()
            run.changes = {}
            run.require_no_sandbox = Mock()
            run.remember = Mock()
            run.command = Mock(return_value="0.2.4-cri.23")
            with self.assertRaisesRegex(CliError, "0.3.0-cri."):
                run.activate()
        run.host.health.assert_not_called()

    def test_activation_accepts_compat_cri_prefix(self) -> None:
        import json
        import tempfile

        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "metadata").mkdir()
            (root / "metadata" / "compat.json").write_text(
                json.dumps({"agentenv_cri_prefix": "0.3.0-cri."}),
                encoding="utf-8",
            )
            run = object.__new__(agentenv.AgentEnvRun)
            run.bundle = root
            run.host = Mock()
            run.changes = {}
            run.require_no_sandbox = Mock()
            run.remember = Mock()
            run.command = Mock(return_value="0.3.0-cri.1")
            run.host.persist_cli_credentials.return_value = "最新"
            run.host.disable_unavailable_p2p.return_value = "未启用"
            notes = dict(run.activate())
        self.assertEqual(notes["CRI Runtime"], "0.3.0-cri.1")
        run.host.health.assert_called_once_with(runtime=True)

if __name__ == "__main__":
    unittest.main()
