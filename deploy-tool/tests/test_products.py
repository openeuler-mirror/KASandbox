from __future__ import annotations

import pathlib
import unittest
from pathlib import Path
from unittest.mock import patch

from kasandbox_deploy.products import (
    InstallRequest,
    PRODUCT_INSTALLERS,
    get_product,
    product_ids,
)



def setUpModule() -> None:
    from kasandbox_deploy import translations

    translations.set_language("zh", persist=False)

class ListenPortParsingTests(unittest.TestCase):
    def test_parse_listen_ports(self) -> None:
        from kasandbox_deploy.core.env import parse_listeners

        text = (
            "State  Recv-Q Send-Q Local Address:Port  Peer Address:Port\n"
            "LISTEN 0      4096   0.0.0.0:80          0.0.0.0:*\n"
            "LISTEN 0      4096   [::]:30443           [::]:*\n"
            "LISTEN 0      511    127.0.0.1:8082      0.0.0.0:*\n"
        )
        listeners = parse_listeners(text)
        self.assertEqual({port for _address, port in listeners}, {80, 30443, 8082})
        self.assertEqual(
            listeners,
            {("0.0.0.0", 80), ("::", 30443), ("127.0.0.1", 8082)},
        )


class ListenerAddressTests(unittest.TestCase):
    def test_listener_matches_respects_address(self) -> None:
        from kasandbox_deploy.core.env import listener_matches, parse_listeners

        entries = parse_listeners(
            "LISTEN 0 511 127.0.0.54:53 0.0.0.0:*\n"
            "LISTEN 0 511 169.254.254.53:53 0.0.0.0:*\n"
            "LISTEN 0 511 0.0.0.0:3000 0.0.0.0:*\n"
        )
        # E2B 释放的是 127.0.0.1:53；CoreDNS/Cube 的地址不应命中
        self.assertFalse(listener_matches(entries, 53, "127.0.0.1"))
        self.assertTrue(listener_matches(entries, 53, "127.0.0.54"))
        self.assertTrue(listener_matches(entries, 53, "169.254.254.53"))
        # 通配地址视为占用
        self.assertTrue(listener_matches(entries, 3000, "127.0.0.1"))


class CubeProxyPortTests(unittest.TestCase):
    def setUp(self) -> None:
        import os
        import tempfile

        self._tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self._tmp.cleanup)
        os.environ["KASANDBOX_LOG_DIR"] = self._tmp.name + "/log"
        os.environ["KASANDBOX_STATE_DIR"] = self._tmp.name + "/state"
        os.environ["KASANDBOX_BACKUP_DIR"] = self._tmp.name + "/backup"

    def test_cube_proxy_port_switches_when_80_busy(self) -> None:
        import tempfile
        from pathlib import Path as P
        from unittest.mock import patch

        from kasandbox_deploy.core.state import StateStore
        from kasandbox_deploy.products import InstallRequest
        from kasandbox_deploy.products import cube as module

        with tempfile.TemporaryDirectory() as tmp:
            env_file = P(tmp) / ".one-click.env"
            env_file.write_text("A=1\n", encoding="utf-8")
            run = module.CubeInstallRun(
                InstallRequest(bundle=P(tmp), state=StateStore()), scope=frozenset({"cube"})
            )
            with patch.object(module, "CUBE_ENV_FILE", env_file), patch.object(
                module, "port_is_listening", side_effect=lambda p: p in (80, 8081)
            ):
                port = run._ensure_proxy_port()
            self.assertEqual(port, "18080")
            self.assertIn("CUBE_PROXY_HTTP_PORT=18080", env_file.read_text(encoding="utf-8"))

    def test_dns_mode_switches_when_53_busy(self) -> None:
        import tempfile
        from pathlib import Path as P
        from unittest.mock import patch

        from kasandbox_deploy.core.state import StateStore
        from kasandbox_deploy.products import InstallRequest
        from kasandbox_deploy.products import cube as module

        with tempfile.TemporaryDirectory() as tmp:
            env_file = P(tmp) / ".one-click.env"
            env_file.write_text("A=1\n", encoding="utf-8")
            script = P(tmp) / "dns-host-route-up.sh"
            script.write_text(
                "listen-address=127.0.0.1,${RESOLVED_COREDNS_BIND_ADDR}\n"
                "server=/cube.app/${COREDNS_BIND_ADDR}#53\n", encoding="utf-8"
            )
            run = module.CubeInstallRun(
                InstallRequest(bundle=P(tmp), state=StateStore()), scope=frozenset({"cube"})
            )
            with patch.object(module, "CUBE_ENV_FILE", env_file), patch.object(
                module, "CUBE_DNS_SCRIPT", script
            ), patch.object(module, "port_is_listening", return_value=True), patch.object(
                module, "output", return_value="active"
            ):
                self.assertEqual(run._ensure_dns_mode(), "standalone")
            self.assertIn("CUBE_PROXY_DNSMASQ_MODE=standalone", env_file.read_text(encoding="utf-8"))
            self.assertNotIn("127.0.0.1,", script.read_text(encoding="utf-8"))
            # 幂等：再跑一次不改动
            with patch.object(module, "CUBE_ENV_FILE", env_file), patch.object(
                module, "CUBE_DNS_SCRIPT", script
            ), patch.object(module, "port_is_listening", return_value=True), patch.object(
                module, "output", return_value="active"
            ):
                run._ensure_dns_mode()
            self.assertEqual(script.read_text().count("kasandbox-e2b-domain"), 1)
            self.assertEqual(
                env_file.read_text(encoding="utf-8").count("CUBE_PROXY_DNSMASQ_MODE"), 1
            )

    def test_env_file_created_before_conflict_checks(self) -> None:
        """首次安装前 .one-click.env 不存在：要先生成，否则检查会被跳过。"""

        import tempfile
        from pathlib import Path as P
        from unittest.mock import patch

        from kasandbox_deploy.core.state import StateStore
        from kasandbox_deploy.products import InstallRequest
        from kasandbox_deploy.products import cube as module

        with tempfile.TemporaryDirectory() as tmp:
            env_file = P(tmp) / ".one-click.env"
            (P(tmp) / "env.example").write_text(
                "CUBE_PROXY_HTTP_PORT=80\nOTHER=1\n", encoding="utf-8"
            )
            run = module.CubeInstallRun(
                InstallRequest(bundle=P(tmp), state=StateStore()), scope=frozenset({"cube"})
            )
            with patch.object(module, "CUBE_ENV_FILE", env_file):
                self.assertTrue(run._ensure_env_file())
                self.assertFalse(run._ensure_env_file())
            self.assertIn("CUBE_PROXY_HTTP_PORT=80", env_file.read_text(encoding="utf-8"))

    def test_dns_mode_ignores_nm_managed_dnsmasq(self) -> None:
        """dnsmasq 由 NetworkManager 托管时不应切 standalone（会再撞车）。"""

        import tempfile
        from pathlib import Path as P
        from unittest.mock import patch

        from kasandbox_deploy.core.state import StateStore
        from kasandbox_deploy.products import InstallRequest
        from kasandbox_deploy.products import cube as module

        with tempfile.TemporaryDirectory() as tmp:
            env_file = P(tmp) / ".one-click.env"
            env_file.write_text("A=1\n", encoding="utf-8")
            run = module.CubeInstallRun(
                InstallRequest(bundle=P(tmp), state=StateStore()), scope=frozenset({"cube"})
            )
            with patch.object(module, "CUBE_ENV_FILE", env_file), patch.object(
                module, "port_is_listening", return_value=True
            ), patch.object(module, "output", return_value="inactive"):
                self.assertIsNone(run._ensure_dns_mode())

    def test_no_change_when_80_free(self) -> None:
        import tempfile
        from pathlib import Path as P
        from unittest.mock import patch

        from kasandbox_deploy.core.state import StateStore
        from kasandbox_deploy.products import InstallRequest
        from kasandbox_deploy.products import cube as module

        with tempfile.TemporaryDirectory() as tmp:
            env_file = P(tmp) / ".one-click.env"
            env_file.write_text("A=1\n", encoding="utf-8")
            run = module.CubeInstallRun(
                InstallRequest(bundle=P(tmp), state=StateStore()), scope=frozenset({"cube"})
            )
            with patch.object(module, "CUBE_ENV_FILE", env_file), patch.object(
                module, "port_is_listening", return_value=False
            ):
                self.assertIsNone(run._ensure_proxy_port())
            self.assertNotIn("CUBE_PROXY_HTTP_PORT", env_file.read_text(encoding="utf-8"))


class CubeProxyMigrationTests(unittest.TestCase):
    """ensure_cube_proxy_ports 只在 Cube 真装且真跑时才动 80。"""

    def setUp(self) -> None:
        import os
        import tempfile

        self._tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self._tmp.cleanup)
        os.environ["KASANDBOX_LOG_DIR"] = self._tmp.name + "/log"
        os.environ["KASANDBOX_STATE_DIR"] = self._tmp.name + "/state"
        os.environ["KASANDBOX_BACKUP_DIR"] = self._tmp.name + "/backup"

    def _flow(self):
        from kasandbox_deploy.core.state import StateStore
        from kasandbox_deploy.products import InstallRequest
        from kasandbox_deploy.products import cube as module

        run = module.CubeInstallRun(
            InstallRequest(bundle=Path("."), state=StateStore()), scope=frozenset({"cube"})
        )
        return module, run

    def test_skips_when_cube_not_installed(self) -> None:
        from unittest.mock import patch

        module, run = self._flow()
        with patch.object(module, "rpm_query", return_value="missing"), patch.object(
            module, "port_is_listening", return_value=True
        ):
            self.assertIn("未安装", module.ensure_cube_proxy_ports(run.runner))

    def test_skips_when_80_busy_but_cube_not_running(self) -> None:
        import tempfile
        from pathlib import Path as P
        from unittest.mock import patch

        module, run = self._flow()
        with tempfile.TemporaryDirectory() as tmp:
            env_file = P(tmp) / ".one-click.env"
            env_file.write_text("A=1\n", encoding="utf-8")
            with patch.object(module, "CUBE_ENV_FILE", env_file), patch.object(
                module, "rpm_query", return_value="cubesandbox-0.7.2-5.aarch64"
            ), patch.object(module, "port_is_listening", side_effect=lambda p, *a: p == 80), patch.object(
                module, "output", return_value="inactive"
            ):
                self.assertIn("未运行", module.ensure_cube_proxy_ports(run.runner))
            self.assertNotIn("CUBE_PROXY_HTTP_PORT", env_file.read_text(encoding="utf-8"))

    def test_migrates_when_cube_running_on_80(self) -> None:
        import tempfile
        from pathlib import Path as P
        from unittest.mock import MagicMock, patch

        module, run = self._flow()
        with tempfile.TemporaryDirectory() as tmp:
            env_file = P(tmp) / ".one-click.env"
            env_file.write_text("A=1\n", encoding="utf-8")
            state = {"listening": {80}}
            runner = MagicMock()

            def fake_listen(port, *args):
                return port in state["listening"]

            def fake_restart(args, **kwargs):
                state["listening"] = {80, 18080}

            runner.run.side_effect = fake_restart
            with patch.object(module, "CUBE_ENV_FILE", env_file), patch.object(
                module, "rpm_query", return_value="cubesandbox-0.7.2-5.aarch64"
            ), patch.object(module, "port_is_listening", side_effect=fake_listen), patch.object(
                module, "output", return_value="active"
            ):
                result = module.ensure_cube_proxy_ports(runner)
            self.assertEqual(result, "18080/18443")
            self.assertIn("CUBE_PROXY_HTTP_PORT=18080", env_file.read_text(encoding="utf-8"))
            runner.run.assert_called_once()


class HarborMovedToKasandboxTests(unittest.TestCase):
    """Harbor 的安装从 E2B 提前到 KASandbox 流程。"""

    def test_kasandbox_owns_the_harbor_steps(self) -> None:
        from kasandbox_deploy.products import get_product

        ids = [step_id for step_id, _ in get_product("kasandbox").install_steps()]
        self.assertIn("harbor_install", ids)
        self.assertIn("harbor_start", ids)
        # .env 必须先写好，Harbor 才知道 SERVER_IP
        self.assertLess(ids.index("env"), ids.index("harbor_install"))

    def test_e2b_no_longer_installs_harbor(self) -> None:
        from kasandbox_deploy.products import get_product

        ids = [step_id for step_id, _ in get_product("e2b").install_steps()]
        self.assertNotIn("harbor_install", ids)
        self.assertIn("harbor_start", ids)

    def test_harbor_boot_points_at_the_e2b_bundle(self) -> None:
        import tempfile

        from pathlib import Path

        from kasandbox_deploy.products.kasandbox import KasandboxInstallRun

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            kas = root / "kasandbox"
            kas.mkdir()
            (root / "e2b" / "harbor").mkdir(parents=True)
            from kasandbox_deploy.products.e2b_harbor import HarborDeployer

            run_obj = object.__new__(KasandboxInstallRun)
            run_obj.bundle = kas
            run_obj.runner = None
            harbor = run_obj._harbor()
        self.assertIsInstance(harbor, HarborDeployer)
        self.assertEqual(harbor.bundle, root / "e2b")


class CubeCriToolsStepTests(unittest.TestCase):
    """离线包带了 cube-e2e 就铺到 /home/cube/cri/bin。"""

    def _job(self, bundle):
        from kasandbox_deploy.products import cube

        job = object.__new__(cube.CubeInstallRun)
        job.bundle = bundle
        return job

    def test_copies_binary_with_0755(self) -> None:
        import tempfile

        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            source = root / "pkg" / "cri" / "bin"
            source.mkdir(parents=True)
            (source / "cube-e2e").write_bytes(b"ELF")
            job = self._job(root / "pkg")
            target = root / "home" / "cube" / "cri" / "bin" / "cube-e2e"
            with patch("kasandbox_deploy.products.cube.Path", side_effect=lambda v: target if str(v).startswith("/home/cube") else pathlib.Path(v)):
                notes = job.install_cri_tools()
            self.assertTrue(target.is_file())
            self.assertEqual(target.stat().st_mode & 0o777, 0o755)
            self.assertIn("cube-e2e", notes[0][0])

    def test_missing_binary_is_a_note_not_an_error(self) -> None:
        import tempfile

        with tempfile.TemporaryDirectory() as tmp:
            job = self._job(pathlib.Path(tmp))
            notes = job.install_cri_tools()
            self.assertIn("未提供", notes[0][1])


class CubeImportOutputTests(unittest.TestCase):
    """镜像导入是普通进度日志：不带黄色、不写感叹号，数量备注用中文单位。"""

    def test_import_info_is_plain_and_counted(self) -> None:
        import io
        import tempfile
        from contextlib import redirect_stdout
        from unittest.mock import MagicMock

        from kasandbox_deploy.products import cube

        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            (root / "images").mkdir()
            (root / "images" / "a.tar").write_bytes(b"a")
            (root / "images" / "b.tar").write_bytes(b"b")
            job = object.__new__(cube.CubeInstallRun)
            job.bundle = root
            job.runner = MagicMock()
            buffer = io.StringIO()
            with patch("kasandbox_deploy.style.COLOR", True), redirect_stdout(buffer):
                notes = job.load_images()
        output = buffer.getvalue()
        self.assertIn("导入镜像：a.tar", output)
        self.assertIn("导入镜像：b.tar", output)
        self.assertNotIn("38;5;220", output)
        self.assertNotIn("!", output)
        self.assertEqual(notes, [("镜像", "2 个")])


class ProductRegistryTests(unittest.TestCase):
    def test_every_installer_exposes_optional_components(self) -> None:
        """安装页会统一读取 optional_components，任何产品都不能缺这个方法。"""

        from kasandbox_deploy.products import PRODUCT_DEFS, resolve_installer

        for definition in PRODUCT_DEFS:
            components = resolve_installer(definition["id"]).optional_components()
            self.assertIsInstance(components, tuple, definition["id"])

    def test_product_order(self) -> None:
        self.assertEqual(
            product_ids(),
            ["kasandbox", "e2b", "cube", "agentenv", "templates"],
        )

    def test_install_and_manage_defs_split(self) -> None:
        from kasandbox_deploy.products import install_product_defs, manage_product_defs

        install_ids = [str(item["id"]) for item in install_product_defs()]
        manage_ids = [str(item["id"]) for item in manage_product_defs()]
        self.assertEqual(install_ids, ["kasandbox", "e2b", "cube", "agentenv"])
        self.assertEqual(manage_ids, ["templates"])
        self.assertTrue(all(str(item.get("panel") or "install") != "manage" for item in install_product_defs()))
        self.assertTrue(all(str(item.get("panel")) == "manage" for item in manage_product_defs()))

    def test_runtime_products_are_implemented(self) -> None:
        for product_id in ("kasandbox", "e2b", "cube"):
            self.assertTrue(PRODUCT_INSTALLERS[product_id].spec.implemented)

    def test_cube_install_and_uninstall_steps(self) -> None:
        product = PRODUCT_INSTALLERS["cube"]
        self.assertEqual(
            [step_id for step_id, _ in product.install_steps()],
            ["bundle", "preflight", "rpm", "images", "cri_tools", "apply", "verify"],
        )
        self.assertEqual(
            [step_id for step_id, _ in product.uninstall_steps()],
            ["stop", "rpm", "verify"],
        )
        self.assertEqual(product.spec.package, "cubesandbox")

    def test_cube_uninstall_stops_compose_containers_and_helpers(self) -> None:
        import tempfile
        from pathlib import Path as P
        from unittest.mock import MagicMock, patch

        from kasandbox_deploy.core.state import StateStore
        from kasandbox_deploy.products import InstallRequest
        from kasandbox_deploy.products import cube as module

        with tempfile.TemporaryDirectory() as tmp:
            unit_dir = P(tmp) / "systemd"
            unit_dir.mkdir()
            (unit_dir / "cube-sandbox-cube-api.service").write_text("", encoding="utf-8")
            (unit_dir / "cube-sandbox-control.target").write_text("", encoding="utf-8")
            down_sh = P(tmp) / "down.sh"
            down_deps = P(tmp) / "down-with-deps.sh"
            down_sh.write_text("#!/bin/bash\n", encoding="utf-8")
            down_deps.write_text("#!/bin/bash\n", encoding="utf-8")
            env_file = P(tmp) / ".one-click.env"
            env_file.write_text("ROLE=control\n", encoding="utf-8")
            etc_cube = P(tmp) / "etc-cube"
            etc_cube.mkdir()

            run = module.CubeUninstallRun(
                InstallRequest(bundle=P(tmp), state=StateStore()),
                scope=frozenset({"cube"}),
            )
            runner = MagicMock()
            runner.run.return_value = MagicMock(returncode=0, stdout="", stderr="")
            run.runner = runner

            docker_listing = (
                "aaa\tcube-proxy\n"
                "bbb\tcube-egress\n"
                "ccc\tcube-sandbox-mysql\n"
                "ddd\tsome-other\n"
            )

            def fake_output(args, timeout=5):  # noqa: ARG001
                cmd = " ".join(args)
                if "list-units" in cmd:
                    return "cube-sandbox-cube-api.service loaded active\n"
                if "docker" in cmd and "ps" in cmd:
                    # first container sweep returns listing; later sweeps empty
                    if not getattr(fake_output, "docker_used", False):
                        fake_output.docker_used = True
                        return docker_listing
                    return ""
                return ""

            with patch.object(module, "CUBE_DOWN_SH", down_sh), patch.object(
                module, "CUBE_DOWN_WITH_DEPS_SH", down_deps
            ), patch.object(module, "CUBE_SYSTEMD_UNIT_DIR", unit_dir), patch.object(
                module, "CUBE_ENV_FILE", env_file
            ), patch.object(module, "CUBE_ETC_DIR", etc_cube), patch.object(
                module, "CUBE_TOOLBOX", P(tmp) / "toolbox"
            ), patch.object(module, "output", side_effect=fake_output), patch.object(
                module, "clear_cubelet_runtime_residue", return_value=["lock"]
            ), patch.object(module, "time") as mock_time:
                mock_time.sleep.return_value = None
                notes = run.stop_control_plane()

            invoked = [
                " ".join(call.args[0])
                for call in runner.run.call_args_list
                if call.args
            ]
            self.assertTrue(any(str(down_sh) in cmd for cmd in invoked))
            self.assertTrue(any(str(down_deps) in cmd for cmd in invoked))
            self.assertTrue(any("docker rm -f aaa" in cmd for cmd in invoked))
            self.assertTrue(any("docker rm -f bbb" in cmd for cmd in invoked))
            self.assertTrue(any("docker rm -f ccc" in cmd for cmd in invoked))
            self.assertFalse(any("docker rm -f ddd" in cmd for cmd in invoked))
            self.assertEqual(dict(notes)["运行时残留"], "已清理 1 项")
            self.assertEqual(dict(notes)["/data/cubelet"], "保留")

            with patch.object(module, "rpm_query", return_value="missing"), patch.object(
                module, "CUBE_ENV_FILE", env_file
            ), patch.object(module, "CUBE_SYSTEMD_UNIT_DIR", unit_dir), patch.object(
                module, "CUBE_ETC_DIR", etc_cube
            ):
                rpm_notes = run.remove_rpm()
            self.assertFalse(env_file.exists())
            self.assertFalse((unit_dir / "cube-sandbox-cube-api.service").exists())
            self.assertIn(("残留 unit", "已删 2"), rpm_notes)

    def test_cube_uninstall_skips_units_systemd_no_longer_knows(self) -> None:
        """down.sh 收走 unit 文件后，disable/reset-failed 只会报 not loaded。"""

        import tempfile
        from pathlib import Path as P
        from unittest.mock import MagicMock, patch

        from kasandbox_deploy.core.state import StateStore
        from kasandbox_deploy.products import InstallRequest
        from kasandbox_deploy.products import cube as module

        with tempfile.TemporaryDirectory() as tmp:
            unit_dir = P(tmp) / "systemd"
            unit_dir.mkdir()
            (unit_dir / "cube-sandbox-cubelet.service").write_text("", encoding="utf-8")
            (unit_dir / "cube-sandbox-gone.service").write_text("", encoding="utf-8")
            run = module.CubeUninstallRun(
                InstallRequest(bundle=P(tmp), state=StateStore()),
                scope=frozenset({"cube"}),
            )
            runner = MagicMock()
            runner.run.return_value = MagicMock(returncode=0, stdout="", stderr="")
            run.runner = runner

            def fake_output(args, timeout=5):  # noqa: ARG001
                cmd = " ".join(args)
                if "list-units" in cmd:
                    return ""
                if "cube-sandbox-gone.service" in cmd:
                    return "not-found"
                if "cube-sandbox-cubelet.service" in cmd:
                    return "loaded"
                return ""

            with patch.object(module, "CUBE_SYSTEMD_UNIT_DIR", unit_dir), patch.object(
                module, "output", side_effect=fake_output
            ):
                stopped, skipped = run._stop_cube_units()

        self.assertEqual((stopped, skipped), (1, 1))
        invoked = [call.args[0] for call in runner.run.call_args_list]
        self.assertTrue(any("cube-sandbox-cubelet.service" in cmd for cmd in invoked))
        self.assertFalse(any("cube-sandbox-gone.service" in cmd for cmd in invoked))
        # 清理类命令必须安静执行：不刷面板
        self.assertTrue(all(call.kwargs.get("quiet") for call in runner.run.call_args_list))

    def test_cube_docker_ids_match_compose_names(self) -> None:
        from unittest.mock import patch

        from kasandbox_deploy.products import cube as module

        listing = (
            "1\tcube-proxy\n"
            "2\tcube-proxy-coredns\n"
            "3\tcube-lifecycle-manager\n"
            "4\tcube-webui\n"
            "5\tharbor-core\n"
        )
        with patch.object(module, "output", return_value=listing):
            self.assertEqual(
                module._cube_docker_ids(),
                ["1", "2", "3", "4"],
            )

    def test_clear_cubelet_runtime_residue_removes_locks(self) -> None:
        import tempfile
        from pathlib import Path as P
        from unittest.mock import MagicMock, patch

        from kasandbox_deploy.products import cube as module

        with tempfile.TemporaryDirectory() as tmp:
            lock = P(tmp) / "cubelock.db"
            lock.write_text("x", encoding="utf-8")
            cleanup = P(tmp) / "cleanup"
            cleanup.mkdir()
            (cleanup / "db").mkdir()
            runner = MagicMock()
            with patch.object(module, "CUBELET_RUNTIME_LOCKS", (lock,)), patch.object(
                module, "CUBELET_CLEANUP_DIR", cleanup
            ), patch.object(module, "output", return_value=""), patch.object(
                module, "time"
            ) as mock_time:
                mock_time.sleep.return_value = None
                cleared = module.clear_cubelet_runtime_residue(runner)
            self.assertFalse(lock.exists())
            self.assertTrue(cleanup.is_dir())
            self.assertIn(str(lock), cleared)
            self.assertIn(str(cleanup), cleared)
            self.assertTrue(
                any(
                    "stop cube-sandbox-cubelet" in " ".join(call.args[0])
                    for call in runner.run.call_args_list
                    if call.args
                )
            )

    def test_ensure_cubelet_ready_restarts_when_dump_down(self) -> None:
        from unittest.mock import MagicMock, patch

        from kasandbox_deploy.products import cube as module

        runner = MagicMock()
        with patch.object(
            module, "ensure_cube_egress_ready", return_value="ready"
        ), patch.object(
            module, "wait_cubelet_egress_dump", side_effect=[False, True]
        ), patch.object(
            module, "clear_cubelet_runtime_residue", return_value=["lock"]
        ) as clear:
            status = module.ensure_cubelet_ready(runner)
        self.assertEqual(status, "restarted")
        clear.assert_called_once_with(runner)
        invoked = [" ".join(c.args[0]) for c in runner.run.call_args_list if c.args]
        self.assertTrue(any("start cube-sandbox-cubelet" in cmd for cmd in invoked))

    def test_apply_install_recovers_after_install_sh_failure(self) -> None:
        import tempfile
        from pathlib import Path as P
        from unittest.mock import MagicMock, patch

        from kasandbox_deploy.core.state import StateStore
        from kasandbox_deploy.products import InstallRequest
        from kasandbox_deploy.products import cube as module

        with tempfile.TemporaryDirectory() as tmp:
            install_sh = P(tmp) / "install.sh"
            install_sh.write_text("#!/bin/bash\n", encoding="utf-8")
            env_file = P(tmp) / ".one-click.env"
            env_file.write_text("A=1\n", encoding="utf-8")
            run = module.CubeInstallRun(
                InstallRequest(bundle=P(tmp), state=StateStore()),
                scope=frozenset({"cube"}),
            )
            runner = MagicMock()
            runner.run.return_value = MagicMock(returncode=1, stdout="dump timeout")
            run.runner = runner
            with patch.object(module, "CUBE_INSTALL_SH", install_sh), patch.object(
                module, "CUBE_ENV_FILE", env_file
            ), patch.object(run, "_ensure_env_file", return_value=False), patch.object(
                run, "_apply_port_presets", return_value=None
            ), patch.object(run, "_ensure_proxy_port", return_value=None), patch.object(
                run, "_ensure_dns_mode", return_value=None
            ), patch.object(
                module, "relocate_ingress_admission_port", return_value=None
            ), patch.object(
                module, "clear_cubelet_runtime_residue", return_value=["/run/cubelock.db"]
            ), patch.object(
                module, "ensure_cubelet_ready", return_value="restarted"
            ), patch.object(
                module, "ensure_cube_proxy_ports", return_value="18080/18443"
            ), patch.object(module, "output", return_value="active"):
                notes = run.apply_install()
            self.assertEqual(dict(notes)["install.sh"], "退出码 1，必需单元已核对")
            self.assertEqual(dict(notes)["cubelet"], "已重启")
            self.assertEqual(dict(notes)["安装前清理"], "1 项")
            # 只为本次 install.sh 暂存的 .env 不能留在盘上。
            self.assertFalse((P(tmp) / ".env").exists())

    def test_agentenv_requires_explicit_config_and_maintenance(self) -> None:
        from kasandbox_deploy.core.errors import CliError

        request = InstallRequest(bundle=Path("."), state=object())
        product = PRODUCT_INSTALLERS["agentenv"]
        self.assertTrue(product.spec.implemented)
        with self.assertRaisesRegex(CliError, "--config、--drained"):
            product.install(request)

    def test_kasandbox_steps_follow_the_manual_install_checklist(self) -> None:
        """KASandbox 的可见步骤固定为 deps…verify，标题不带内嵌编号。"""

        steps = get_product("kasandbox").install_steps()
        self.assertEqual(
            [step_id for step_id, _ in steps],
            ["deps", "bundle", "backup", "rpms", "env", "harbor_install", "harbor_start", "verify", "webhook_tag"],
        )
        for _step_id, title in steps:
            self.assertFalse(title.startswith("S"), title)

    def test_step_numbers_are_generated_by_the_display_layer(self) -> None:
        """编号 S1…Sn 由渲染生成，组合安装时也连续。"""

        import io
        from contextlib import redirect_stdout

        from kasandbox_deploy.actions import _print_step_plan

        for product_id in ("kasandbox", "e2b", "agentenv"):
            steps = get_product(product_id).install_steps()
            buffer = io.StringIO()
            with redirect_stdout(buffer):
                _print_step_plan(steps)
            printed = [line.strip() for line in buffer.getvalue().splitlines() if line.strip()]
            self.assertEqual(len(printed), len(steps))
            for position, line in enumerate(printed, 1):
                self.assertTrue(line.startswith(f"S{position} "), line)

    def test_every_product_declares_scope(self) -> None:
        for product_id in product_ids():
            installer = get_product(product_id)
            self.assertIsInstance(installer.scope, frozenset)
            self.assertTrue(installer.scope)

    def test_single_source_package_list(self) -> None:
        from kasandbox_deploy.products import display_packages, inventory_packages

        displayed_rpms = {rpm for _, rpm in display_packages()}
        self.assertTrue(displayed_rpms.issubset(set(inventory_packages())))
        for definition in PRODUCT_INSTALLERS.values():
            if not definition.spec.package.strip():
                continue
            self.assertIn(definition.spec.package, inventory_packages())


class CubePreflightTests(unittest.TestCase):
    """Cube S2 预检：KVM、XFS、Docker 以及 /data/cubelet 的自动准备。"""

    def _run(self):
        from kasandbox_deploy.core.state import StateStore
        from kasandbox_deploy.products import cube as module

        return module.CubeInstallRun(
            InstallRequest(bundle=Path("."), state=StateStore()),
            scope=frozenset({"cube"}),
        )

    def test_creates_cubelet_dir_when_parent_is_xfs(self) -> None:
        import tempfile
        from unittest.mock import MagicMock

        from kasandbox_deploy.products import cube as module

        with tempfile.TemporaryDirectory() as tmp:
            data = Path(tmp) / "data" / "cubelet"
            data.parent.mkdir()
            run = self._run()
            run.runner = MagicMock()

            def fake_output(args, timeout=None):
                if args[:2] == ["docker", "version"]:
                    return "25.0.5"
                if "findmnt" in args:
                    return "xfs"
                return ""

            with patch.object(module, "CUBE_DATA", data), patch.object(
                module, "kvm_available", return_value=True
            ), patch.object(module, "output", side_effect=fake_output), patch.object(
                module, "check_compose"
            ), patch.object(
                module, "rpm_query", return_value="missing"
            ), patch.object(module, "port_is_listening", return_value=False):
                notes = run.preflight()
            self.assertTrue(data.is_dir())
            self.assertIn("数据目录", dict(notes))
            self.assertEqual(dict(notes)["/data/cubelet"], "xfs")

    def test_missing_cubelet_without_any_xfs_reports_explicit_error(self) -> None:
        import tempfile

        from kasandbox_deploy.core.errors import CliError
        from kasandbox_deploy.products import cube as module

        with tempfile.TemporaryDirectory() as tmp:
            data = Path(tmp) / "data" / "cubelet"
            data.parent.mkdir()
            run = self._run()
            with patch.object(module, "CUBE_DATA", data), patch.object(
                module, "kvm_available", return_value=True
            ), patch.object(module, "output", return_value="ext4"), patch.object(
                module, "xfs_mountpoints", return_value=[]
            ):
                with self.assertRaisesRegex(CliError, "无 XFS 盘"):
                    run.preflight()

    def test_missing_cubelet_creates_loop_image_on_xfs_mount(self) -> None:
        import tempfile
        from unittest.mock import MagicMock

        from kasandbox_deploy.products import cube as module

        with tempfile.TemporaryDirectory() as tmp:
            data = Path(tmp) / "data" / "cubelet"
            data.parent.mkdir()
            xfs = Path(tmp) / "xfs"
            xfs.mkdir()
            run = self._run()
            run.runner = MagicMock()
            with patch.object(module, "CUBE_DATA", data), patch.object(
                module, "output", return_value="ext4"
            ), patch.object(module, "xfs_mountpoints", return_value=[str(xfs)]):
                note = run._prepare_cube_data()
            commands = [call.args[0] for call in run.runner.run.call_args_list]
            self.assertTrue(any(cmd[:2] == ["truncate", "-s"] for cmd in commands))
            self.assertTrue(any(cmd[:1] == ["mkfs.xfs"] for cmd in commands))
            self.assertTrue(any(cmd[:1] == ["mount"] for cmd in commands))
            self.assertIn("cubelet.img", note)


if __name__ == "__main__":
    unittest.main()


class CubeFreshInstallEnvTests(unittest.TestCase):
    """fresh install.sh 必须看到与 .one-click.env 一致的端口覆盖。"""

    def _run(self, tmp: Path):
        import os

        from kasandbox_deploy.core.state import StateStore
        from kasandbox_deploy.products import cube as module

        os.environ["KASANDBOX_LOG_DIR"] = str(tmp / "log")
        os.environ["KASANDBOX_STATE_DIR"] = str(tmp / "state")
        os.environ["KASANDBOX_BACKUP_DIR"] = str(tmp / "backup")
        return module, module.CubeInstallRun(
            InstallRequest(bundle=tmp, state=StateStore()), scope=frozenset({"cube"})
        )

    def test_stage_env_copies_once_and_skips_existing_override(self) -> None:
        import tempfile
        from pathlib import Path as P
        from unittest.mock import patch

        with tempfile.TemporaryDirectory() as tmp:
            root = P(tmp)
            module, run = self._run(root)
            install_sh = root / "install.sh"
            install_sh.write_text("#!/bin/bash\n", encoding="utf-8")
            env_file = root / ".one-click.env"
            env_file.write_text(
                "export CUBE_PROXY_HTTP_PORT=18080\nexport OTHER=1\n",
                encoding="utf-8",
            )
            with patch.object(module, "CUBE_INSTALL_SH", install_sh), patch.object(
                module, "CUBE_ENV_FILE", env_file
            ):
                staged = run._stage_installer_env()
                self.assertEqual(staged, root / ".env")
                staged_text = staged.read_text(encoding="utf-8")
                self.assertIn("CUBE_PROXY_HTTP_PORT=18080", staged_text)
                self.assertNotIn("export CUBE_PROXY_HTTP_PORT", staged_text)
                self.assertIn("OTHER=1", staged_text)
                self.assertIsNone(run._stage_installer_env())
                # 已有用户覆盖文件时不覆盖
                staged.unlink()
                (root / ".env").write_text("USER=1\n", encoding="utf-8")
                self.assertIsNone(run._stage_installer_env())
                self.assertEqual((root / ".env").read_text(encoding="utf-8"), "USER=1\n")

    def test_apply_install_moves_ingress_admission_before_installer(self) -> None:
        import tempfile
        from pathlib import Path as P
        from unittest.mock import MagicMock, patch

        with tempfile.TemporaryDirectory() as tmp:
            root = P(tmp)
            module, run = self._run(root)
            install_sh = root / "install.sh"
            install_sh.write_text("#!/bin/bash\n", encoding="utf-8")
            env_file = root / ".one-click.env"
            env_file.write_text("CUBE_PROXY_HTTP_PORT=18080\n", encoding="utf-8")
            run.runner = MagicMock()
            run.runner.run.return_value = MagicMock(returncode=0, stdout="")
            with patch.object(module, "CUBE_INSTALL_SH", install_sh), patch.object(
                module, "CUBE_ENV_FILE", env_file
            ), patch.object(run, "_ensure_env_file", return_value=False), patch.object(
                run, "_apply_port_presets", return_value=None
            ), patch.object(run, "_ensure_proxy_port", return_value=None), patch.object(
                run, "_ensure_dns_mode", return_value=None
            ), patch.object(
                module,
                "relocate_ingress_admission_port",
                return_value="admission 8443 → 9443",
            ) as relocate, patch.object(
                module, "clear_cubelet_runtime_residue", return_value=[]
            ), patch.object(
                module, "ensure_cubelet_ready", return_value="ready"
            ), patch.object(
                module, "ensure_cube_proxy_ports", return_value="18080/18443"
            ):
                notes = run.apply_install()
            relocate.assert_called_once_with(run.runner)
            self.assertEqual(dict(notes)["ingress-nginx 准入端口"], "8443 → 9443")
            self.assertEqual(dict(notes)["install.sh"], "完成")
            self.assertFalse((root / ".env").exists())


class CubeEnvPortParsingTests(unittest.TestCase):
    def test_export_prefixed_ports_are_parsed(self) -> None:
        import tempfile
        from pathlib import Path as P
        from unittest.mock import patch

        from kasandbox_deploy.products import cube as module

        with tempfile.TemporaryDirectory() as tmp:
            env_file = P(tmp) / ".one-click.env"
            env_file.write_text(
                "export CUBE_PROXY_HTTP_PORT=18080\n"
                "export CUBE_PROXY_HTTPS_PORT=18443\n"
                "CUBE_PROXY_DNSMASQ_MODE=standalone\n",
                encoding="utf-8",
            )
            with patch.object(module, "CUBE_ENV_FILE", env_file):
                self.assertEqual(module._configured_cube_proxy_ports(), (18080, 18443))
                self.assertEqual(module._configured_cube_proxy_ports(), (18080, 18443))

    def test_verify_uses_actual_exported_proxy_port_not_80(self) -> None:
        import tempfile
        from pathlib import Path as P
        from unittest.mock import MagicMock, patch

        from kasandbox_deploy.core.state import StateStore
        from kasandbox_deploy.products import InstallRequest
        from kasandbox_deploy.products import cube as module

        run = module.CubeInstallRun(
            InstallRequest(bundle=P("."), state=StateStore()),
            scope=frozenset({"cube"}),
            runner=MagicMock(),
        )
        run.runner.run.return_value = MagicMock(returncode=0, stdout="")
        with tempfile.TemporaryDirectory() as tmp:
            env_file = P(tmp) / ".one-click.env"
            env_file.write_text(
                "export CUBE_PROXY_HTTP_PORT=18080\n"
                "export CUBE_PROXY_HTTPS_PORT=18443\n",
                encoding="utf-8",
            )
            with patch.object(module, "CUBE_ENV_FILE", env_file), patch.object(
                module, "rpm_query", return_value="cubesandbox-0.7.2-5.aarch64"
            ), patch.object(module, "output", return_value="active"), patch.object(
                module, "wait_for_port", return_value=True
            ), patch.object(
                module, "wait_cubelet_egress_dump", return_value=True
            ), patch.object(module, "_cube_proxy_active", return_value=True), patch.object(
                module,
                "port_is_listening",
                side_effect=lambda port, *args: port == 18080,
            ):
                notes = dict(run.verify_install())
        self.assertEqual(notes["cube-proxy"], "端口 18080/18443 正常")

    def test_verify_fails_when_80_is_occupied_by_another_process(self) -> None:
        import tempfile
        from pathlib import Path as P
        from unittest.mock import MagicMock, patch

        from kasandbox_deploy.core.errors import CliError
        from kasandbox_deploy.core.state import StateStore
        from kasandbox_deploy.products import InstallRequest
        from kasandbox_deploy.products import cube as module

        run = module.CubeInstallRun(
            InstallRequest(bundle=P("."), state=StateStore()),
            scope=frozenset({"cube"}),
            runner=MagicMock(),
        )
        run.runner.run.return_value = MagicMock(returncode=0, stdout="")
        with tempfile.TemporaryDirectory() as tmp:
            env_file = P(tmp) / ".one-click.env"
            env_file.write_text(
                "export CUBE_PROXY_HTTP_PORT=18080\n"
                "export CUBE_PROXY_HTTPS_PORT=18443\n",
                encoding="utf-8",
            )
            with patch.object(module, "CUBE_ENV_FILE", env_file), patch.object(
                module, "rpm_query", return_value="cubesandbox-0.7.2-5.aarch64"
            ), patch.object(module, "output", return_value="active"), patch.object(
                module, "wait_for_port", return_value=True
            ), patch.object(
                module, "wait_cubelet_egress_dump", return_value=True
            ), patch.object(module, "_cube_proxy_active", return_value=True), patch.object(
                module,
                "port_is_listening",
                side_effect=lambda port, *args: port == 80,
            ):
                with self.assertRaisesRegex(CliError, "cube-proxy 未就绪"):
                    run.verify_install()


class CubeProxyRepairTests(unittest.TestCase):
    """install.sh 重置端口或 cube-proxy 崩溃后，apply 阶段要能恢复。"""

    def test_repair_moves_stopped_proxy_when_80_is_occupied(self) -> None:
        import tempfile
        from pathlib import Path as P
        from unittest.mock import MagicMock, patch

        from kasandbox_deploy.products import cube as module

        with tempfile.TemporaryDirectory() as tmp:
            env_file = P(tmp) / ".one-click.env"
            env_file.write_text(
                "CUBE_PROXY_HTTP_PORT=80\nCUBE_PROXY_HTTPS_PORT=443\n",
                encoding="utf-8",
            )
            listener = {"ports": {80}}
            runner = MagicMock()

            def fake_run(args, **kwargs):
                if "restart" in args:
                    listener["ports"].add(18080)
                return MagicMock(returncode=0, stdout="")

            runner.run.side_effect = fake_run

            def fake_listen(port, *args):
                return port in listener["ports"]

            with patch.object(module, "CUBE_ENV_FILE", env_file), patch.object(
                module, "rpm_query", return_value="cubesandbox-0.7.2-5.aarch64"
            ), patch.object(module, "port_is_listening", side_effect=fake_listen), patch.object(
                module, "_cube_proxy_active", return_value=False
            ):
                result = module.ensure_cube_proxy_ports(runner, repair=True)
            self.assertEqual(result, "18080/18443")
            text = env_file.read_text(encoding="utf-8")
            self.assertIn("CUBE_PROXY_HTTP_PORT=18080", text)
            self.assertIn("CUBE_PROXY_HTTPS_PORT=18443", text)
            invoked = [" ".join(map(str, c.args[0])) for c in runner.run.call_args_list]
            self.assertTrue(any("reset-failed cube-sandbox-cube-proxy" in c for c in invoked))
            self.assertTrue(any("restart cube-sandbox-cube-proxy" in c for c in invoked))

    def test_repair_keeps_proxy_on_80_when_port_is_free(self) -> None:
        import tempfile
        from pathlib import Path as P
        from unittest.mock import MagicMock, patch

        from kasandbox_deploy.products import cube as module

        with tempfile.TemporaryDirectory() as tmp:
            env_file = P(tmp) / ".one-click.env"
            env_file.write_text(
                "CUBE_PROXY_HTTP_PORT=80\nCUBE_PROXY_HTTPS_PORT=443\n",
                encoding="utf-8",
            )
            listener = {"ports": set()}
            runner = MagicMock()

            def fake_run(args, **kwargs):
                if "restart" in args:
                    listener["ports"].add(80)
                return MagicMock(returncode=0, stdout="")

            runner.run.side_effect = fake_run
            with patch.object(module, "CUBE_ENV_FILE", env_file), patch.object(
                module, "rpm_query", return_value="cubesandbox-0.7.2-5.aarch64"
            ), patch.object(
                module,
                "port_is_listening",
                side_effect=lambda port, *args: port in listener["ports"],
            ), patch.object(module, "_cube_proxy_active", return_value=False):
                result = module.ensure_cube_proxy_ports(runner, repair=True)
            self.assertEqual(result, "80/443")
            text = env_file.read_text(encoding="utf-8")
            self.assertIn("CUBE_PROXY_HTTP_PORT=80", text)
            self.assertNotIn("CUBE_PROXY_HTTP_PORT=18080", text)


class CubeVerifyProxyTests(unittest.TestCase):
    def test_verify_fails_when_cube_proxy_is_down(self) -> None:
        from unittest.mock import MagicMock, patch

        from kasandbox_deploy.core.errors import CliError
        from kasandbox_deploy.core.state import StateStore
        from kasandbox_deploy.products import InstallRequest
        from kasandbox_deploy.products import cube as module

        run = module.CubeInstallRun(
            InstallRequest(bundle=Path("."), state=StateStore()),
            scope=frozenset({"cube"}),
        )
        run.runner = MagicMock()
        run.runner.run.return_value = MagicMock(returncode=0, stdout="")
        with patch.object(module, "rpm_query", return_value="cubesandbox-0.7.2-5.aarch64"), patch.object(
            module, "output", return_value="active"
        ), patch.object(module, "wait_for_port", return_value=True), patch.object(
            module, "wait_cubelet_egress_dump", return_value=True
        ), patch.object(
            module, "_configured_cube_proxy_ports", return_value=(18080, 18443)
        ), patch.object(module, "_cube_proxy_active", return_value=False), patch.object(
            module, "port_is_listening", return_value=False
        ):
            with self.assertRaisesRegex(CliError, "cube-proxy 未就绪"):
                run.verify_install()


class CubeFreshInstallModeTests(unittest.TestCase):
    def _run(self, tmp: Path):
        import os

        from kasandbox_deploy.core.state import StateStore
        from kasandbox_deploy.products import cube as module

        os.environ["KASANDBOX_LOG_DIR"] = str(tmp / "log")
        os.environ["KASANDBOX_STATE_DIR"] = str(tmp / "state")
        os.environ["KASANDBOX_BACKUP_DIR"] = str(tmp / "backup")
        return module, module.CubeInstallRun(
            InstallRequest(bundle=tmp, state=StateStore()), scope=frozenset({"cube"})
        )

    def test_fresh_install_passes_install_mode_to_install_sh(self) -> None:
        import tempfile
        from pathlib import Path as P
        from unittest.mock import MagicMock, patch

        with tempfile.TemporaryDirectory() as tmp:
            root = P(tmp)
            module, run = self._run(root)
            install_sh = root / "install.sh"
            install_sh.write_text("#!/bin/bash\n", encoding="utf-8")
            env_file = root / ".one-click.env"  # intentionally absent
            run.runner = MagicMock()
            run.runner.run.return_value = MagicMock(returncode=0, stdout="")
            with patch.object(module, "CUBE_INSTALL_SH", install_sh), patch.object(
                module, "CUBE_ENV_FILE", env_file
            ), patch.object(run, "_apply_port_presets", return_value=None), patch.object(
                run, "_ensure_proxy_port", return_value=None
            ), patch.object(run, "_ensure_dns_mode", return_value=None), patch.object(
                module, "relocate_ingress_admission_port", return_value=None
            ), patch.object(
                module, "clear_cubelet_runtime_residue", return_value=[]
            ), patch.object(
                module, "ensure_cubelet_ready", return_value="ready"
            ), patch.object(
                module, "ensure_cube_proxy_ports", return_value="18080/18443"
            ):
                notes = run.apply_install()
            commands = [call.args[0] for call in run.runner.run.call_args_list]
            self.assertTrue(
                any(
                    isinstance(cmd, list)
                    and cmd[:3] == ["bash", str(install_sh), "--mode=install"]
                    for cmd in commands
                ),
                commands,
            )
            self.assertEqual(dict(notes)["install.sh"], "完成")
            self.assertFalse((root / ".env").exists())
