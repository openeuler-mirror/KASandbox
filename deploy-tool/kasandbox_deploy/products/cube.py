"""Cube sandbox installer; /data/cubelet and Kubernetes survive uninstall."""

from __future__ import annotations

from pathlib import Path
import re
import shutil
import time

from ..core.bundle import is_bundle
from ..core.bundle_compat import load_bundle_compat
from ..core.env import output, port_is_listening, read_env_file, rpm_query, update_env_file, wait_for_port
from ..core.dnf import remove_packages
from ..core.errors import CliError
from ..core.exec import CommandRunner
from ..core.ports import env_updates as _env_updates
from ..core.paths import (
    CUBE_API_PORT,
    CUBE_BUNDLE,
    CUBE_DATA,
    CUBE_DOWN_SH,
    CUBE_DOWN_WITH_DEPS_SH,
    CUBE_DNS_SCRIPT,
    CUBE_ENV_FILE,
    CUBE_ETC_DIR,
    CUBE_INSTALL_SH,
    CUBE_MINIO_PORT,
    CUBE_PROXY_HTTP_PORT,
    CUBE_PROXY_HTTPS_PORT,
    CUBE_REDIS_PORT,
    CUBE_SYSTEMD_UNIT_DIR,
    CUBE_TOOLBOX,
    CUBE_EGRESS_HEALTH_URL,
    CUBELET_CLEANUP_DIR,
    CUBELET_EGRESS_DUMP_URL,
    CUBELET_RUNTIME_LOCKS,
    INGRESS_HTTP_PORT,
)
from ..engine.ingress_admission import relocate_ingress_admission_port
from ..style import accent, warning
from .base import (
    InstallRequest,
    InstallRunBase,
    ProductSpec,
    UninstallRequest,
    finish_install,
    run_steps,
)

INSTALL_STEPS: tuple[tuple[str, str], ...] = (
    ("bundle", "校验 Cube 离线包"),
    ("preflight", "检查 KVM、XFS 和 Docker"),
    ("rpm", "安装 cubesandbox RPM"),
    ("images", "导入 Cube 容器镜像"),
    ("cri_tools", "安装 CRI 基准客户端"),
    ("apply", "启动 Cube 控制面"),
    ("verify", "验证 Cube"),
)

UNINSTALL_STEPS: tuple[tuple[str, str], ...] = (
    ("stop", "停止 Cube 控制面"),
    ("rpm", "卸载 cubesandbox RPM"),
    ("verify", "验证 Cube 已卸载"),
)

# Units that must not be active after uninstall.
CUBE_UNITS = (
    "cube-sandbox-cube-api",
    "cube-sandbox-cubelet",
    "cube-sandbox-cubemaster",
    "cube-sandbox-cubeops",
    "cube-sandbox-cube-proxy",
    "cube-sandbox-cube-egress",
    "cube-sandbox-cube-egress-net",
    "cube-sandbox-cube-lifecycle-manager",
    "cube-sandbox-cube-templatecenter",
    "cube-sandbox-coredns",
    "cube-sandbox-dns",
    "cube-sandbox-webui",
    "cube-sandbox-mysql",
    "cube-sandbox-redis",
    "cube-sandbox-minio",
    "cube-sandbox-s3lvol",
    "cube-sandbox-control.target",
    "cube-sandbox-compute.target",
)

# Container names from install.sh/compose don't all use the cube-sandbox- prefix.
CUBE_DOCKER_NAME_PREFIXES = (
    "cube-sandbox-",
    "cube-proxy",
    "cube-egress",
    "cube-lifecycle-manager",
    "cube-webui",
)

# Anchor at path start so pkill -f ignores parent shells containing the same string.
CUBELET_BIN_PATTERN = rf"^{CUBE_TOOLBOX}/Cubelet/bin/cubelet( |$)"


def _kill_matching_pids(runner: CommandRunner, pattern: str) -> int:
    listed = output(["pgrep", "-f", pattern], timeout=10)
    killed = 0
    for pid in listed.split():
        if not pid.isdigit():
            continue
        runner.run(["kill", "-TERM", pid], timeout=10, check=False)
        killed += 1
    if killed:
        time.sleep(1)
        for pid in listed.split():
            if not pid.isdigit():
                continue
            runner.run(["kill", "-KILL", pid], timeout=10, check=False)
    return killed


def clear_cubelet_cleanup_queue() -> bool:
    """Clear the nostate queue in /data/cubelet/cleanup; keep images and templates."""

    if not CUBELET_CLEANUP_DIR.exists():
        return False
    shutil.rmtree(CUBELET_CLEANUP_DIR, ignore_errors=True)
    CUBELET_CLEANUP_DIR.mkdir(parents=True, exist_ok=True)
    return True


def clear_cubelet_runtime_residue(runner: CommandRunner) -> list[str]:
    """Clear cubelet locks, zombie processes and the cleanup queue; keep /data/cubelet data."""

    cleared: list[str] = []
    runner.run(
        ["systemctl", "stop", "cube-sandbox-cubelet"],
        timeout=60,
        check=False,
    )
    if _kill_matching_pids(runner, CUBELET_BIN_PATTERN):
        cleared.append("cubelet-process")
    for path in CUBELET_RUNTIME_LOCKS:
        if not path.exists():
            continue
        try:
            path.unlink()
        except OSError:
            runner.run(["rm", "-f", str(path)], timeout=15, check=False)
        cleared.append(str(path))
    if clear_cubelet_cleanup_queue():
        cleared.append(str(CUBELET_CLEANUP_DIR))
    return cleared


def wait_http_ok(
    runner: CommandRunner, url: str, *, timeout: float = 60
) -> bool:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        result = runner.run(
            ["curl", "-fsS", "--max-time", "3", url],
            timeout=10,
            check=False,
            echo=False,
        )
        if result.returncode == 0:
            return True
        time.sleep(2)
    return False


def wait_cubelet_egress_dump(
    runner: CommandRunner, *, timeout: float = 180
) -> bool:
    """Wait for the Cubelet network policy dump to become ready."""

    return wait_http_ok(runner, CUBELET_EGRESS_DUMP_URL, timeout=timeout)


def ensure_cube_egress_ready(runner: CommandRunner) -> str:
    """Ensure cube-egress :9091 is healthy; cubelet needs it during startup."""

    if wait_http_ok(runner, CUBE_EGRESS_HEALTH_URL, timeout=20):
        return "ready"
    print(warning("cube-egress :9091 未就绪，正在重启 egress"))
    runner.run(
        ["systemctl", "reset-failed", "cube-sandbox-cube-egress-net"],
        timeout=30,
        check=False,
    )
    runner.run(
        ["systemctl", "reset-failed", "cube-sandbox-cube-egress"],
        timeout=30,
        check=False,
    )
    runner.run(
        ["systemctl", "restart", "cube-sandbox-cube-egress-net"],
        timeout=120,
        check=False,
    )
    runner.run(
        ["systemctl", "restart", "cube-sandbox-cube-egress"],
        timeout=180,
        check=False,
    )
    # Fall back to starting the container directly if the unit is stuck failed.
    if not wait_http_ok(runner, CUBE_EGRESS_HEALTH_URL, timeout=30):
        runner.run(["docker", "start", "cube-egress"], timeout=60, check=False)
    if wait_http_ok(runner, CUBE_EGRESS_HEALTH_URL, timeout=60):
        return "restarted"
    raise CliError(f"cube-egress 仍未就绪: {CUBE_EGRESS_HEALTH_URL}")


def ensure_cubelet_ready(runner: CommandRunner) -> str:
    """Bring up egress, then wait for or restart cubelet after install.sh quickcheck fails."""

    ensure_cube_egress_ready(runner)
    # Once egress is up, a stuck cubelet often finishes flushing nostate and binds :9998.
    if wait_cubelet_egress_dump(runner, timeout=90):
        return "ready"
    print(warning("cubelet :9998 仍未就绪，清理残留与锁并重启 cubelet"))
    clear_cubelet_runtime_residue(runner)
    ensure_cube_egress_ready(runner)
    runner.run(
        ["systemctl", "reset-failed", "cube-sandbox-cubelet"],
        timeout=30,
        check=False,
    )
    runner.run(
        ["systemctl", "start", "cube-sandbox-cubelet"],
        timeout=180,
        check=False,
    )
    if wait_cubelet_egress_dump(runner, timeout=180):
        return "restarted"
    raise CliError(
        f"cubelet 仍未就绪: {CUBELET_EGRESS_DUMP_URL} "
        "(常见原因：egress 未起 / cleanup nostate 队列堵启动)"
    )


def cube_port_updates() -> dict[str, str]:
    """Write all Cube ports according to the preset table."""

    return _env_updates("cube")


def cube_proxy_port_updates() -> dict[str, str]:
    """Override only the cube-proxy ports when 80 is occupied."""

    return {
        "CUBE_PROXY_HTTP_PORT": str(CUBE_PROXY_HTTP_PORT),
        "CUBE_PROXY_HTTPS_PORT": str(CUBE_PROXY_HTTPS_PORT),
    }


def _cube_installed() -> bool:
    return rpm_query("cubesandbox") != "missing"


def _cube_proxy_active() -> bool:
    return output(["systemctl", "is-active", "cube-sandbox-cube-proxy"]) == "active"


def _cube_proxy_owns_port(port: int) -> bool:
    """Whether the listener on port is the cube-proxy unit itself."""

    pid = output(
        ["systemctl", "show", "cube-sandbox-cube-proxy", "--property=MainPID", "--value"],
        timeout=10,
    ).strip()
    if not pid.isdigit() or pid == "0":
        return False
    rows = output(["ss", "-Hltnp", "sport", "=", f":{port}"], timeout=5)
    return f"pid={pid}," in rows


def _cube_proxy_port_usable(port: int) -> bool:
    return not port_is_listening(port) or _cube_proxy_owns_port(port)


def _pick_cube_proxy_port(preferred: int | None = None) -> int:
    """One port-selection policy for pre-install and post-install repair."""

    if (
        preferred is not None
        and preferred != INGRESS_HTTP_PORT
        and _cube_proxy_port_usable(preferred)
    ):
        return preferred
    if _cube_proxy_port_usable(INGRESS_HTTP_PORT):
        return INGRESS_HTTP_PORT
    for candidate in (CUBE_PROXY_HTTP_PORT, *range(8081, 8091)):
        if _cube_proxy_port_usable(candidate):
            return candidate
    raise CliError("80 端口被占用，且找不到可用的 cube-proxy 端口")


def _configured_cube_proxy_ports() -> tuple[int, int]:
    """Read effective cube-proxy ports from .one-click.env."""

    values = read_env_file(CUBE_ENV_FILE) if CUBE_ENV_FILE.is_file() else {}
    http_port = 80
    https_port = 443
    raw_http = values.get("CUBE_PROXY_HTTP_PORT", "").strip()
    raw_https = values.get("CUBE_PROXY_HTTPS_PORT", "").strip()
    if raw_http.isdigit():
        http_port = int(raw_http)
    if raw_https.isdigit():
        https_port = int(raw_https)
    return http_port, https_port


def _restart_cube_proxy(runner: CommandRunner, http_port: int, https_port: int) -> str:
    """Restart cube-proxy and wait for its ports to become ready."""

    runner.run(
        ["systemctl", "reset-failed", "cube-sandbox-cube-proxy"],
        timeout=30,
        check=False,
    )
    runner.run(["systemctl", "restart", "cube-sandbox-cube-proxy"], timeout=600)
    deadline = time.monotonic() + 180
    while time.monotonic() < deadline:
        if port_is_listening(http_port):
            return f"{http_port}/{https_port}"
        time.sleep(2)
    raise CliError(f"cube-proxy 重启后未监听 {http_port}；请检查 install.sh 端口配置与日志")


def ensure_cube_proxy_ports(runner: CommandRunner, *, repair: bool = False) -> str:
    """Ensure cube-proxy ports match .one-click.env; ``repair=True`` also fixes a stopped proxy."""

    if not _cube_installed():
        return "Cube 未安装，跳过"
    if not CUBE_ENV_FILE.is_file():
        return "Cube 配置缺失，跳过"
    if repair:
        configured_http, configured_https = _configured_cube_proxy_ports()
        if port_is_listening(configured_http) and _cube_proxy_active():
            return f"{configured_http}/{configured_https}"
        # install.sh may merge ports back to 80/443; pick a usable port before restarting.
        chosen = _pick_cube_proxy_port(configured_http)
        if chosen != configured_http:
            update_env_file(
                CUBE_ENV_FILE,
                {
                    "CUBE_PROXY_HTTP_PORT": str(chosen),
                    "CUBE_PROXY_HTTPS_PORT": str(CUBE_PROXY_HTTPS_PORT),
                },
            )
            configured_http, configured_https = chosen, CUBE_PROXY_HTTPS_PORT
        return _restart_cube_proxy(runner, configured_http, configured_https)
    if port_is_listening(CUBE_PROXY_HTTP_PORT) and _cube_proxy_owns_port(CUBE_PROXY_HTTP_PORT):
        return f"{CUBE_PROXY_HTTP_PORT}/{CUBE_PROXY_HTTPS_PORT}"
    if not port_is_listening(INGRESS_HTTP_PORT):
        return "80 空闲，Cube 保持 80"
    if not _cube_proxy_active():
        return "Cube 未运行，跳过"
    # Update config only after confirming migration is needed.
    update_env_file(CUBE_ENV_FILE, cube_proxy_port_updates())
    runner.run(
        ["systemctl", "restart", "cube-sandbox-cube-proxy"], timeout=600
    )
    deadline = time.monotonic() + 120
    while time.monotonic() < deadline:
        if port_is_listening(CUBE_PROXY_HTTP_PORT):
            return f"{CUBE_PROXY_HTTP_PORT}/{CUBE_PROXY_HTTPS_PORT}"
        time.sleep(2)
    raise CliError(f"cube-proxy 重启后未监听 {CUBE_PROXY_HTTP_PORT}")


def check_compose() -> None:
    for command in (["docker", "compose"], ["docker-compose"]):
        version = output([*command, "version"], timeout=15)
        match = re.search(r"\bv?(\d+)\.", version)
        if match and int(match[1]) >= 2:
            return
    raise CliError("Cube 需要 Docker Compose v2，请检查 docker compose 或 docker-compose")


def is_cube_bundle(path: Path) -> bool:
    return is_bundle(path, product="cube")


def xfs_mountpoints() -> list[str]:
    """Currently mounted XFS mount points."""

    listing = output(["findmnt", "-rnlo", "FSTYPE,TARGET"], timeout=10)
    mounts: list[str] = []
    for line in listing.splitlines():
        fields = line.split()
        if len(fields) >= 2 and fields[0] == "xfs":
            mounts.append(fields[1])
    return mounts


def kvm_available() -> bool:
    """Whether /dev/kvm exists on this host."""

    return Path("/dev/kvm").exists()


class CubeInstallRun(InstallRunBase):
    def step_functions(self) -> dict:
        return {
            "bundle": self.verify_cube_bundle,
            "preflight": self.preflight,
            "rpm": self.install_rpm,
            "images": self.load_images,
            "cri_tools": self.install_cri_tools,
            "apply": self.apply_install,
            "verify": self.verify_install,
        }

    def steps(self) -> list:
        return self.build_steps(INSTALL_STEPS, self.step_functions())

    def verify_cube_bundle(self) -> list[tuple[str, str]]:
        if not is_cube_bundle(self.bundle):
            raise CliError(f"Cube 离线包不完整: {self.bundle}")
        self.runner.text(["sha256sum", "-c", "SHA256SUMS"], cwd=self.bundle, timeout=1200)
        rpms = sorted(self.bundle.glob("rpms/product/cubesandbox-*.rpm"))
        archives = sorted((self.bundle / "images").glob("*.tar"))
        if not archives:
            raise CliError(f"离线包 images/ 下没有镜像: {self.bundle}")
        return [("RPM", rpms[-1].name), ("镜像", f"{len(archives)} 个")]

    def _prepare_cube_data(self) -> str:
        """Create or mount ``CUBE_DATA`` on XFS, loop-mounting cubelet.img when needed."""

        parent = CUBE_DATA.parent
        probe = parent if parent.exists() else Path("/")
        parent_fs = output(["findmnt", "-no", "FSTYPE", "-T", str(probe)], timeout=10)
        if parent_fs == "xfs":
            CUBE_DATA.mkdir(parents=True, exist_ok=True)
            return f"已创建 {CUBE_DATA}，XFS"
        mounts = [
            mount
            for mount in xfs_mountpoints()
            if not mount.startswith(
                ("/boot", "/efi", "/snap", "/sys", "/proc", "/run", "/dev")
            )
        ]
        if not mounts:
            raise CliError(
                f"无 XFS 盘：{CUBE_DATA} 不存在，且未检测到可用的 XFS 文件系统；"
                "Cube 要求 /data/cubelet 位于 XFS（reflink），"
                "请先将一块盘 mkfs.xfs 并挂载到 /data 或 /data/cubelet"
            )
        image = Path(mounts[0]) / "cubelet.img"
        if not image.exists():
            try:
                self.runner.run(["truncate", "-s", "200G", str(image)], timeout=120)
                self.runner.run(["mkfs.xfs", "-f", str(image)], timeout=300)
            except CliError as exc:
                raise CliError(
                    f"{exc}；创建 XFS 镜像 {image} 失败，请确认已安装 xfsprogs "
                    f"且 {mounts[0]} 有足够空间"
                ) from exc
        CUBE_DATA.mkdir(parents=True, exist_ok=True)
        self.runner.run(["mount", "-o", "loop", str(image), str(CUBE_DATA)], timeout=120)
        return f"已创建 {image} 并挂载到 {CUBE_DATA}，XFS"

    def preflight(self) -> list[tuple[str, str]]:
        if not kvm_available():
            raise CliError("缺少 /dev/kvm，install.sh 预检会直接退出")
        created = ""
        if not CUBE_DATA.is_dir():
            created = self._prepare_cube_data()
        fstype = output(["findmnt", "-no", "FSTYPE", "-T", str(CUBE_DATA)])
        if fstype != "xfs":
            raise CliError(f"{CUBE_DATA} 文件系统是 {fstype or '未知'}，Cube 需要 XFS")
        version = output(["docker", "version", "--format", "{{.Server.Version}}"], timeout=15)
        major = version.split(".", 1)[0]
        min_major = load_bundle_compat(self.bundle).cube_docker_major
        if not major.isdigit() or int(major) < min_major:
            raise CliError(
                f"Docker 需要 >= {min_major}，当前是 {version or '不可用'}"
            )
        check_compose()
        if rpm_query("cubesandbox") == "missing":
            occupied = [
                str(port)
                for port in (CUBE_API_PORT, CUBE_REDIS_PORT, CUBE_MINIO_PORT)
                if port_is_listening(port)
            ]
            if occupied:
                raise CliError(f"Cube 需要的端口已被占用: {', '.join(occupied)}")
        notes = [("Docker", version), ("/data/cubelet", "xfs")]
        if created:
            notes.append(("数据目录", created))
        return notes

    def install_rpm(self) -> list[tuple[str, str]]:
        rpms = sorted(self.bundle.glob("rpms/product/cubesandbox-*.rpm"))
        if not rpms:
            raise CliError(f"离线包缺少 cubesandbox RPM: {self.bundle}")
        # --replacefiles also overwrites files owned by other RPMs and can hide a real
        # package conflict; it is kept only for the vendor one-click tree overlap.
        self.runner.run(
            ["rpm", "-Uvh", "--replacepkgs", "--replacefiles", str(rpms[-1])], timeout=300
        )
        installed = rpm_query("cubesandbox")
        if installed == "missing":
            raise CliError("cubesandbox RPM 安装后未找到")
        return [("已安装", installed)]

    def load_images(self) -> list[tuple[str, str]]:
        archives = sorted((self.bundle / "images").glob("*.tar"))
        if not archives:
            raise CliError(f"离线包 images/ 下没有镜像: {self.bundle}")
        for archive in archives:
            print(f"导入镜像：{archive.name}")
            self.runner.run(["docker", "load", "-i", str(archive)], timeout=1800)
        return [("镜像", f"{len(archives)} 个")]

    def _ensure_env_file(self) -> bool:
        """Seed ``.one-click.env`` from env.example on a fresh install (avoids port-80 collision)."""

        if CUBE_ENV_FILE.is_file():
            return False
        CUBE_ENV_FILE.parent.mkdir(parents=True, exist_ok=True)
        example = CUBE_ENV_FILE.parent / "env.example"
        text = example.read_text(encoding="utf-8") if example.is_file() else ""
        CUBE_ENV_FILE.write_text(text, encoding="utf-8")
        return True

    def _apply_port_presets(self) -> tuple[str, str] | None:
        """Write all Cube port presets into .one-click.env."""

        if not CUBE_ENV_FILE.is_file():
            return None
        updates = cube_port_updates()
        current = read_env_file(CUBE_ENV_FILE)
        changed = [
            f"{key}={value}"
            for key, value in updates.items()
            if current.get(key, "").strip() != str(value)
        ]
        if not changed:
            return None
        update_env_file(CUBE_ENV_FILE, updates)
        return ("端口预设", f"{len(changed)} 项")

    def _ensure_proxy_port(self) -> str | None:
        """Prefer co-located port 18080 when cube-proxy's default 80 is occupied."""

        if not CUBE_ENV_FILE.is_file():
            return None
        if not port_is_listening(INGRESS_HTTP_PORT):
            return None
        current = read_env_file(CUBE_ENV_FILE).get("CUBE_PROXY_HTTP_PORT", "").strip()
        current_port = int(current) if current.isdigit() else None
        chosen = _pick_cube_proxy_port(current_port)
        if chosen == current_port:
            return str(chosen)
        update_env_file(
            CUBE_ENV_FILE,
            {
                "CUBE_PROXY_HTTP_PORT": str(chosen),
                "CUBE_PROXY_HTTPS_PORT": str(CUBE_PROXY_HTTPS_PORT),
            },
        )
        return str(chosen)

    def _ensure_dns_mode(self) -> str | None:
        """Use standalone dnsmasq when E2B owns 127.0.0.1:53; drop loopback from listen-address."""

        if not CUBE_ENV_FILE.is_file() or not port_is_listening(53, "127.0.0.1"):
            return None
        # NM's dnsmasq shares the port; only standalone dnsmasq.service blocks it.
        if output(["systemctl", "is-active", "dnsmasq"]) != "active":
            return None
        lines = CUBE_ENV_FILE.read_text(encoding="utf-8").splitlines()
        if any(line.strip() == "CUBE_PROXY_DNSMASQ_MODE=standalone" for line in lines):
            mode_note = "standalone"
        else:
            lines = [
                line
                for line in lines
                if not line.strip().startswith("CUBE_PROXY_DNSMASQ_MODE=")
            ]
            lines.append("CUBE_PROXY_DNSMASQ_MODE=standalone")
            CUBE_ENV_FILE.write_text("\n".join(lines) + "\n", encoding="utf-8")
            mode_note = "standalone"
        if CUBE_DNS_SCRIPT.is_file():
            text = CUBE_DNS_SCRIPT.read_text(encoding="utf-8")
            listen_target = "listen-address=${RESOLVED_COREDNS_BIND_ADDR}"
            patched = text.replace(
                "listen-address=127.0.0.1,${RESOLVED_COREDNS_BIND_ADDR}",
                listen_target,
            )
            # Cube rewrites resolv.conf on every start; mirror only the managed E2B zone.
            anchor = "server=/cube.app/${COREDNS_BIND_ADDR}#53"
            rule = '$(grep -F "  # kasandbox-e2b-domain" /etc/dnsmasq.conf | grep -E "^(address|local)=/\\.?e2b\\.app/" || true)'
            if anchor not in patched:
                raise CliError(
                    f"Cube DNS 脚本缺少预期锚点，无法安全加入 E2B 域名规则: {CUBE_DNS_SCRIPT}"
                )
            if rule not in patched:
                patched = patched.replace(anchor, anchor + "\n" + rule, 1)
            if listen_target not in patched or rule not in patched:
                raise CliError(
                    f"Cube DNS 脚本替换后未达到预期内容: {CUBE_DNS_SCRIPT}"
                )
            if patched != text:
                backup = CUBE_DNS_SCRIPT.with_suffix(".sh.orig")
                if not backup.exists():
                    backup.write_text(text, encoding="utf-8")
                CUBE_DNS_SCRIPT.write_text(patched, encoding="utf-8")
        return mode_note

    def install_cri_tools(self) -> list[tuple[str, str]]:
        """Install the benchmark CRI client ``cube-e2e`` from the bundle; missing only warns."""

        source = self.bundle / "cri" / "bin" / "cube-e2e"
        target = Path("/home/cube/cri/bin/cube-e2e")
        if not source.is_file():
            return [("cube-e2e", "离线包未提供，CRI 基准不可用；可设置 CUBE_E2E_BIN")]
        source_bytes = source.read_bytes()
        if target.is_file() and target.read_bytes() == source_bytes:
            return [("cube-e2e", f"{target} 已是最新")]
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_bytes(source_bytes)
        target.chmod(0o755)
        return [("cube-e2e", f"{target}，{len(source_bytes) // (1024 * 1024)} MB")]

    def _stage_installer_env(self) -> Path | None:
        """Stage ``.one-click.env`` as install.sh's ``.env`` override to keep port presets."""

        env_file = CUBE_INSTALL_SH.parent / ".env"
        if env_file.exists() or not CUBE_ENV_FILE.is_file():
            return None
        try:
            # install.sh only merges ``KEY=VALUE`` lines, so strip ``export`` when staging.
            content = CUBE_ENV_FILE.read_text(encoding="utf-8")
            env_file.write_text(
                re.sub(
                    r"(?m)^(\s*)export\s+([A-Za-z_][A-Za-z0-9_]*\s*=)",
                    r"\1\2",
                    content,
                ),
                encoding="utf-8",
            )
            env_file.chmod(0o600)
        except OSError as exc:
            raise CliError(f"无法同步 Cube 安装配置到 {env_file}: {exc}") from exc
        return env_file

    def apply_install(self) -> list[tuple[str, str]]:
        if not CUBE_INSTALL_SH.is_file():
            raise CliError(f"缺少 {CUBE_INSTALL_SH}")
        notes: list[tuple[str, str]] = []
        # This tool's .one-click.env looks like an upgrade; force --mode=install on a fresh node.
        fresh_install = not CUBE_ENV_FILE.is_file()
        if self._ensure_env_file():
            notes.append(("配置", "已生成 .one-click.env"))
        preset_note = self._apply_port_presets()
        if preset_note:
            notes.append(preset_note)
        proxy_port = self._ensure_proxy_port()
        if proxy_port:
            print(warning(f"80 端口被占用，cube-proxy 改用 {proxy_port}"))
            notes.append(("代理端口", proxy_port))
        dns_mode = self._ensure_dns_mode()
        if dns_mode:
            print(warning("127.0.0.1:53 已被 dnsmasq 占用，Cube 改用独立 dnsmasq"))
            notes.append(("DNS 模式", dns_mode))
        # Move ingress-nginx's admission webhook off host :8443 before Cube egress binds 192.168.0.1:8443.
        admission_note = relocate_ingress_admission_port(self.runner)
        if admission_note:
            admission_display = admission_note.removeprefix("admission ")
            print(warning(f"ingress-nginx 准入端口已调整：{admission_display}"))
            notes.append(("ingress-nginx 准入端口", admission_display))
        # Remove stale cubelet residue so install.sh's quickcheck does not fail.
        residue = clear_cubelet_runtime_residue(self.runner)
        if residue:
            print(warning(f"安装前清理 cubelet 运行时残留 {len(residue)} 项"))
            notes.append(("安装前清理", f"{len(residue)} 项"))
        staged_env = self._stage_installer_env()
        install_command = ["bash", str(CUBE_INSTALL_SH)]
        if fresh_install:
            install_command.append("--mode=install")
        print(f"运行安装脚本：{' '.join(install_command)}")
        try:
            result = self.runner.run(
                install_command,
                cwd=CUBE_INSTALL_SH.parent,
                timeout=1800,
                check=False,
            )
        finally:
            if staged_env is not None:
                staged_env.unlink(missing_ok=True)
        install_failed = result.returncode != 0
        if install_failed:
            print(
                warning(
                    f"install.sh 退出码 {result.returncode}，"
                    "正在尝试恢复 cubelet :9998 与 egress"
                )
            )
        else:
            notes.append(("install.sh", "完成"))
        cubelet_status = ensure_cubelet_ready(self.runner)
        notes.append(
            ("cubelet", {"ready": "已就绪", "restarted": "已重启"}.get(cubelet_status, cubelet_status))
        )
        proxy_note = ensure_cube_proxy_ports(self.runner, repair=True)
        if re.fullmatch(r"\d+/\d+", proxy_note):
            proxy_note = f"端口 {proxy_note}"
        notes.append(("cube-proxy", proxy_note))
        if install_failed:
            # Control-plane units checked by the offline package's
            # scripts/one-click/quickcheck.sh for the default local install.
            required_units = (
                "cube-sandbox-cubelet",
                "cube-sandbox-mysql",
                "cube-sandbox-redis",
                "cube-sandbox-minio",
                "cube-sandbox-cubemaster",
                "cube-sandbox-cube-templatecenter",
                "cube-sandbox-cube-api",
                "cube-sandbox-cubeops",
                "cube-sandbox-cube-proxy",
                "cube-sandbox-coredns",
                "cube-sandbox-dns",
                "cube-sandbox-webui",
            )
            inactive = []
            for unit in required_units:
                state = output(["systemctl", "is-active", unit]).strip()
                if state != "active":
                    inactive.append(f"{unit}={state or 'unknown'}")
            if inactive:
                raise CliError(
                    f"install.sh 退出码 {result.returncode}，必需单元未就绪: "
                    + ", ".join(inactive)
                )
            notes.append(("install.sh", f"退出码 {result.returncode}，必需单元已核对"))
        return notes

    def verify_install(self) -> list[tuple[str, str]]:
        installed = rpm_query("cubesandbox")
        if installed == "missing":
            raise CliError("cubesandbox 未安装")
        if output(["systemctl", "is-active", "cube-sandbox-cube-api"]) != "active":
            raise CliError("cube-sandbox-cube-api 不是 active")
        if not wait_for_port(CUBE_API_PORT, timeout=30):
            raise CliError(f"CubeAPI {CUBE_API_PORT} 未监听")
        result = self.runner.run(
            ["curl", "-fsS", "--max-time", "10", f"http://127.0.0.1:{CUBE_API_PORT}/health"],
            timeout=15,
            check=False,
        )
        if result.returncode != 0:
            raise CliError(f"CubeAPI 健康检查失败: {result.stdout.strip()}")
        if not wait_cubelet_egress_dump(self.runner, timeout=60):
            raise CliError(f"cubelet 未就绪: {CUBELET_EGRESS_DUMP_URL}")
        proxy_http, proxy_https = _configured_cube_proxy_ports()
        if not _cube_proxy_active() or not port_is_listening(proxy_http):
            raise CliError(
                f"cube-proxy 未就绪（服务 active={_cube_proxy_active()}，端口 {proxy_http} 未监听）；"
                "请检查 install.sh 是否重置了 CUBE_PROXY_HTTP_PORT"
            )
        return [
            ("cubesandbox", installed),
            ("CubeAPI", f"{CUBE_API_PORT} 正常"),
            ("cubelet", "9998 正常"),
            ("cube-proxy", f"端口 {proxy_http}/{proxy_https} 正常"),
        ]


def _cube_unit_file_names() -> list[str]:
    """Units written by install.sh to /etc/systemd/system."""

    names: list[str] = []
    if not CUBE_SYSTEMD_UNIT_DIR.is_dir():
        return names
    for pattern in (
        "cube-sandbox-*.service",
        "cube-sandbox-*.timer",
        "cube-sandbox-*.target",
    ):
        names.extend(path.name for path in CUBE_SYSTEMD_UNIT_DIR.glob(pattern))
    return sorted(set(names))


def _cube_docker_ids() -> list[str]:
    """Cube control-plane containers; leave cri-multiplex and other stacks alone."""

    listing = output(
        ["docker", "ps", "-a", "--format", "{{.ID}}\t{{.Names}}"],
        timeout=20,
    )
    ids: list[str] = []
    for line in listing.splitlines():
        if "\t" not in line:
            continue
        container_id, name = line.split("\t", 1)
        if any(name.startswith(prefix) for prefix in CUBE_DOCKER_NAME_PREFIXES):
            ids.append(container_id)
    return ids


class CubeUninstallRun(InstallRunBase):
    def step_functions(self) -> dict:
        return {
            "stop": self.stop_control_plane,
            "rpm": self.remove_rpm,
            "verify": self.verify_removed,
        }

    def steps(self) -> list:
        return self.build_steps(UNINSTALL_STEPS, self.step_functions())

    def _run_helper(self, script: Path, label: str) -> None:
        if not script.is_file():
            return
        print(f"运行 {label}")
        self.runner.run(
            ["bash", str(script)],
            cwd=script.parent,
            timeout=600,
            check=False,
        )

    @staticmethod
    def _unit_known(unit: str) -> bool:
        """Whether systemd still knows this unit (down.sh may have removed the file)."""

        state = output(
            ["systemctl", "show", "-p", "LoadState", "--value", unit], timeout=20
        )
        return bool(state) and state.strip() != "not-found"

    def _stop_cube_units(self) -> tuple[int, int]:
        units = _cube_unit_file_names()
        # The filename list is more complete than list-units for failed/inactive units.
        listed = output(
            ["systemctl", "list-units", "--all", "--no-legend", "cube-sandbox-*"],
            timeout=20,
        )
        for line in listed.splitlines():
            unit = line.split()[0] if line.split() else ""
            if unit.startswith("cube-sandbox-") and unit not in units:
                units.append(unit)
        stopped = skipped = 0
        for unit in units:
            if not self._unit_known(unit):
                # down.sh already removed the unit; systemctl would only print "not loaded".
                skipped += 1
                continue
            # Idempotent for stopped units; failures do not block uninstall.
            self.runner.run(
                ["systemctl", "disable", "--now", unit],
                timeout=120,
                check=False,
                quiet=True,
            )
            self.runner.run(
                ["systemctl", "reset-failed", unit],
                timeout=30,
                check=False,
                quiet=True,
            )
            stopped += 1
        return stopped, skipped

    def _stop_cube_containers(self) -> int:
        ids = _cube_docker_ids()
        for container_id in ids:
            self.runner.run(
                ["docker", "rm", "-f", container_id],
                timeout=120,
                check=False,
            )
        return len(ids)

    def _stop_orphan_helpers(self) -> None:
        """Stop still-running install/up helpers so they do not restart containers."""

        # Anchor with ^ so a parent shell containing the path is not killed.
        patterns = (
            rf"^{CUBE_TOOLBOX}/one-click/install\.sh( |$)",
            rf"^{CUBE_TOOLBOX}/scripts/one-click/up-",
            rf"^{CUBE_TOOLBOX}/CubeAPI/bin/cube-api( |$)",
            CUBELET_BIN_PATTERN,
            rf"^{CUBE_TOOLBOX}/CubeMaster/bin/cubemaster( |$)",
            rf"^{CUBE_TOOLBOX}/CubeOps/bin/cubeops( |$)",
        )
        for pattern in patterns:
            _kill_matching_pids(self.runner, pattern)

    def _remove_orphan_unit_files(self) -> int:
        removed = 0
        if not CUBE_SYSTEMD_UNIT_DIR.is_dir():
            return removed
        patterns = (
            "cube-sandbox-*.service",
            "cube-sandbox-*.service.d",
            "cube-sandbox-*.timer",
            "cube-sandbox-*.target",
            "cube-sandbox-*.target.wants",
        )
        for pattern in patterns:
            for path in list(CUBE_SYSTEMD_UNIT_DIR.glob(pattern)):
                if path.is_dir():
                    shutil.rmtree(path, ignore_errors=True)
                else:
                    path.unlink(missing_ok=True)
                removed += 1
        wants = CUBE_SYSTEMD_UNIT_DIR / "multi-user.target.wants"
        if wants.is_dir():
            for path in list(wants.glob("cube-sandbox-*.target")):
                path.unlink(missing_ok=True)
                removed += 1
        self.runner.run(["systemctl", "daemon-reload"], timeout=60, check=False)
        for unit in CUBE_UNITS:
            self.runner.run(["systemctl", "reset-failed", unit], timeout=30, check=False)
        return removed

    def stop_control_plane(self) -> list[tuple[str, str]]:
        # Must run before rpm -e: the down helpers live in the toolbox.
        self._run_helper(CUBE_DOWN_SH, str(CUBE_DOWN_SH))
        self._run_helper(CUBE_DOWN_WITH_DEPS_SH, str(CUBE_DOWN_WITH_DEPS_SH))
        stopped, skipped = self._stop_cube_units()
        containers = self._stop_cube_containers()
        self._stop_orphan_helpers()
        # A helper may have restarted compose; scan containers again.
        containers += self._stop_cube_containers()
        residue = clear_cubelet_runtime_residue(self.runner)
        return [
            (
                "systemd 单元",
                f"已停止 {stopped} 个" + (f"，跳过 {skipped} 个未加载" if skipped else ""),
            ),
            ("容器", f"已移除 {containers} 个"),
            ("运行时残留", f"已清理 {len(residue)} 项"),
            ("/data/cubelet", "保留"),
        ]

    def remove_rpm(self) -> list[tuple[str, str]]:
        notes: list[tuple[str, str]] = []
        if rpm_query("cubesandbox") == "missing":
            notes.append(("已卸载", "无 RPM"))
        else:
            remove_packages(self.runner, ["cubesandbox"])
            if rpm_query("cubesandbox") != "missing":
                raise CliError("cubesandbox 卸载后仍存在")
            notes.append(("已卸载", "cubesandbox"))
        # .one-click.env and unit files outlive rpm -e; remove them so Cube is not seen as installed.
        if CUBE_ENV_FILE.is_file():
            CUBE_ENV_FILE.unlink()
            notes.append(("安装标记", "已清理"))
        removed_units = self._remove_orphan_unit_files()
        notes.append(("残留 unit", f"已删 {removed_units}"))
        if CUBE_ETC_DIR.exists():
            shutil.rmtree(CUBE_ETC_DIR, ignore_errors=True)
            notes.append(("/etc/cube", "已清理"))
        return notes

    def verify_removed(self) -> list[tuple[str, str]]:
        if rpm_query("cubesandbox") != "missing":
            raise CliError("cubesandbox 仍安装")
        for unit in CUBE_UNITS:
            if output(["systemctl", "is-active", unit]) == "active":
                raise CliError(f"{unit} 仍在运行")
        leftover_units = _cube_unit_file_names()
        if leftover_units:
            raise CliError(
                "仍有 cube-sandbox unit 文件: " + ", ".join(leftover_units[:8])
            )
        leftover_containers = _cube_docker_ids()
        if leftover_containers:
            raise CliError(f"仍有 Cube 容器未删除: {len(leftover_containers)} 个")
        if port_is_listening(CUBE_API_PORT):
            raise CliError(f"CubeAPI 端口 {CUBE_API_PORT} 仍在监听")
        data = "保留" if CUBE_DATA.exists() else "不存在"
        return [("cubesandbox", "已卸载"), ("/data/cubelet", data)]


class CubeProduct:
    spec = ProductSpec(
        id="cube",
        label="Cube",
        package="cubesandbox",
        description="Cube sandbox control plane and guest runtime.",
    )
    scope = frozenset({"cube"})

    def is_installed(self) -> bool:
        return rpm_query(self.spec.package) != "missing"

    def optional_components(self):
        """No optional components."""

        return ()

    def install_steps(self) -> list[tuple[str, str]]:
        return list(INSTALL_STEPS)

    def install(self, request: InstallRequest) -> None:
        run_obj = CubeInstallRun(request, scope=self.scope)
        run_steps(
            request,
            ("cube",),
            run_obj.steps(),
            command_runner=run_obj.runner,
        )
        finish_install(self.spec.label, indent=2)

    def uninstall_targets(self) -> tuple[str, ...]:
        return ("cubesandbox",)

    def uninstall_steps(self) -> list[tuple[str, str]]:
        return list(UNINSTALL_STEPS)

    def uninstall(self, request: UninstallRequest) -> None:
        # Uninstall uses only node state, not the install media.
        install_request = InstallRequest(
            bundle=CUBE_BUNDLE,
            state=request.state,
            progress=request.progress,
            verbose=request.verbose,
        )
        run_obj = CubeUninstallRun(install_request, scope=self.scope)
        run_steps(
            install_request,
            ("cube",),
            run_obj.steps(),
            command_runner=run_obj.runner,
            log_prefix="uninstall-cube-",
        )
        request.state.product("cube")["status"] = "uninstalled"
        request.state.reset_product_steps("cube")
        request.state.save()
        print(accent(f"\n  {self.spec.label} 卸载完成", bold=True))
        print("    数据目录    /data/cubelet 保留")
        print("    Kubernetes  保留")
