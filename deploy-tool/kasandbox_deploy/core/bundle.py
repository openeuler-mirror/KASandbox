"""Offline bundle discovery, validation and safe extraction."""

from __future__ import annotations

import tarfile
import tempfile
from pathlib import Path

from .bundle_compat import load_bundle_compat
from .errors import CliError
from .paths import AGENTENV_DEFAULT_BUNDLE
from ..translations import tr


def repo_rpms(repo: Path, name: str) -> list[Path]:
    return sorted(repo.glob(f"{name}-*.aarch64.rpm"))


def is_bundle(path: Path, *, product: str = "kasandbox") -> bool:
    """Check for SHA256SUMS, repo/ and the product's RPM."""

    if not path.is_dir():
        return False
    if not (path / "SHA256SUMS").is_file():
        return False
    if product == "cube":
        # Cube bundles have no repo/: RPMs live under rpms/product/ and images under images/.
        return bool(list(path.glob("rpms/product/cubesandbox-*.rpm")))
    repo = path / "repo"
    if not repo.is_dir():
        return False
    if product == "e2b":
        return bool(list(repo.glob("e2b-infra-*.aarch64.rpm")))
    if product == "agentenv":
        return bool(repo_rpms(repo, "agentenv"))
    return bool(list(repo.glob("KASandbox-*.aarch64.rpm")))


def default_bundle(product: str) -> Path:
    return Path(AGENTENV_DEFAULT_BUNDLE) if product == "agentenv" else Path("/home/kasandbox-package") / product


def reject_lfs_pointers(bundle: Path) -> None:
    """A Git checkout may contain tiny text pointers in place of RPMs and images."""
    try:
        for path in bundle.rglob("*"):
            if path.is_symlink() or not path.is_file() or path.stat().st_size > 1024:
                continue
            if path.read_bytes().startswith(b"version https://git-lfs.github.com/spec/v1"):
                raise CliError(
                    tr(
                        f"{path} 是 Git LFS 指针。请在有网机器的 kasandbox-package "
                        "仓库执行 git lfs pull，再完整复制到离线节点",
                        f"{path} is a Git LFS pointer. Run git lfs pull in the "
                        "kasandbox-package repository on a networked machine, then "
                        "copy the complete bundle to the offline node",
                    )
                )
    except OSError as exc:
        raise CliError(
            tr(f"无法读取离线包 {bundle}: {exc}", f"Cannot read bundle {bundle}: {exc}")
        ) from exc


def check_payloads(bundle: Path, product: str) -> None:
    """Reject unlisted extra RPMs/images that glob-based installers could select."""
    patterns = {
        "kasandbox": ("repo/KASandbox-*.aarch64.rpm",),
        "e2b": ("repo/e2b-infra-*.aarch64.rpm",),
        "cube": ("rpms/product/cubesandbox-*.rpm", "images/*.tar"),
        "agentenv": ("repo/agentenv-*.aarch64.rpm", "repo/KASandbox-*.aarch64.rpm"),
    }
    try:
        lines = (bundle / "SHA256SUMS").read_text(encoding="utf-8").splitlines()
    except (OSError, UnicodeError) as exc:
        raise CliError(
            tr(f"无法读取 SHA256SUMS: {exc}", f"Cannot read SHA256SUMS: {exc}")
        ) from exc
    listed = {Path(line[66:]) for line in lines if line[64:66] in ("  ", " *")}
    compat = bundle / "metadata/compat.json"
    if compat.is_file() and compat.relative_to(bundle) not in listed:
        raise CliError(
            tr(
                "SHA256SUMS 未覆盖 metadata/compat.json，请同步完整离线包",
                "SHA256SUMS does not cover metadata/compat.json; sync the complete bundle",
            )
        )
    for pattern in patterns[product]:
        files = sorted(bundle.glob(pattern))
        if not files:
            raise CliError(tr(f"缺少 {pattern}", f"Missing {pattern}"))
        if pattern.endswith(".rpm") and len(files) > 1:
            raise CliError(
                tr(
                    f"{pattern} 匹配多个 RPM，请使用单一版本的离线包",
                    f"{pattern} matches multiple RPMs; use a single-version bundle",
                )
            )
        for path in files:
            if path.relative_to(bundle) not in listed:
                raise CliError(
                    tr(
                        f"SHA256SUMS 未覆盖 {path.name}，请同步完整离线包",
                        f"SHA256SUMS does not cover {path.name}; sync the complete bundle",
                    )
                )


def resolve_bundle(
    raw: str | Path | None,
    *,
    product: str = "kasandbox",
) -> Path:
    path = (Path(raw).expanduser() if raw else default_bundle(product)).resolve()
    if not path.exists():
        raise CliError(
            tr(
                f"找不到 {product} 离线包 · {path}。请核对路径或用 --bundle 指定有效介质",
                f"Cannot find the {product} bundle at {path}; check the path or pass --bundle",
            )
        )
    if path.is_file():
        path = _extract_archive(path)
    if raw and not is_bundle(path, product=product) and (path / product).is_dir():
        path = (path / product).resolve()
    if not is_bundle(path, product=product):
        if product == "cube":
            raise CliError(
                tr(
                    f"Cube 离线包不完整 · {path}。需要 SHA256SUMS、rpms/product/cubesandbox-*.rpm "
                    "和 images/*.tar（官方 one-click tar 不含 RPM，需先用 "
                    "src-openeuler/CubeSandbox 的 spec 构建 RPM 后再组装）",
                    f"Incomplete Cube bundle at {path}. SHA256SUMS, "
                    "rpms/product/cubesandbox-*.rpm and images/*.tar are required "
                    "(the official one-click tar has no RPMs; build them from the "
                    "src-openeuler/CubeSandbox spec first)",
                )
            )
        if product == "agentenv":
            raise CliError(
                tr(
                    f"AgentENV 离线包不存在或不完整: {path}。"
                    "需要 SHA256SUMS、repo/ 和 AgentENV RPM，可用 --bundle 指定有效路径",
                    f"The AgentENV bundle is missing or incomplete: {path}. "
                    "SHA256SUMS, repo/ and the AgentENV RPM are required; "
                    "pass a valid path with --bundle",
                )
            )
        needed = "e2b-infra" if product == "e2b" else "KASandbox"
        raise CliError(
            tr(
                f"{product} 离线包不完整 · {path}。需要 SHA256SUMS、repo/ 和 {needed} RPM",
                f"Incomplete {product} bundle at {path}; SHA256SUMS, repo/ and the {needed} RPM are required",
            )
        )
    reject_lfs_pointers(path)
    # Optional compat manifest: validate when present; older bundles may omit it.
    load_bundle_compat(path)
    return path


def _extract_archive(path: Path) -> Path:
    """Extract a tar.gz bundle into a stat-named directory reused across runs."""

    stat = path.stat()
    extract_root = path.with_name(
        f"{path.name.removesuffix('.tar.gz')}.unpacked-v2-{stat.st_size}-{stat.st_mtime_ns}"
    )
    marker = extract_root / ".extraction-complete"
    if marker.is_file() and not extract_root.is_symlink():
        return extract_root
    if extract_root.exists() or extract_root.is_symlink():
        raise CliError(
            tr(
                f"解包目录不完整，请移走后重试: {extract_root}",
                f"Incomplete extraction directory; move it away and retry: {extract_root}",
            )
        )
    try:
        with tempfile.TemporaryDirectory(dir=path.parent) as tmp:
            staging = Path(tmp) / "bundle"
            staging.mkdir()
            with tarfile.open(path, "r:gz") as archive:
                members = _bundle_members(archive)
                if hasattr(tarfile, "data_filter"):
                    archive.extractall(staging, members=members, filter="data")
                else:
                    for member in members:
                        _validate_member(member, staging)
                        archive.extract(member, staging)
            (staging / marker.name).touch(exist_ok=False)
            staging.rename(extract_root)
    except (tarfile.TarError, EOFError, OSError) as exc:
        raise CliError(
            tr(f"离线包解包失败: {exc}", f"Failed to extract the bundle: {exc}")
        ) from exc
    return extract_root


def _bundle_members(archive: tarfile.TarFile) -> list[tarfile.TarInfo]:
    """Support flat archives and archives wrapped in a single directory."""
    members = archive.getmembers()
    for member in members:
        parts = Path(member.name).parts
        if member.name.startswith("/") or ".." in parts:
            raise CliError(
                tr(
                    f"离线包包含不安全路径: {member.name}",
                    f"Bundle contains an unsafe path: {member.name}",
                )
            )
    files = [m for m in members if Path(m.name).parts]
    if not files:
        raise CliError(tr("离线包为空", "The bundle is empty"))
    roots = {Path(m.name).parts[0] for m in files}
    if len(roots) == 1 and next(iter(roots)) not in {"kasandbox", "e2b", "cube", "agentenv"}:
        files = [m for m in files if len(Path(m.name).parts) > 1]
        for member in files:
            member.name = str(Path(*Path(member.name).parts[1:]))
    return files


def _validate_member(member: tarfile.TarInfo, extract_root: Path) -> None:
    """Fallback member validation when tarfile extraction filters are absent."""

    parts = Path(member.name).parts
    if member.name.startswith("/") or ".." in parts:
        raise CliError(
            tr(
                f"离线包包含不安全路径: {member.name}",
                f"Bundle contains an unsafe path: {member.name}",
            )
        )
    if member.isdev():
        raise CliError(
            tr(
                f"离线包包含特殊文件: {member.name}",
                f"Bundle contains a special file: {member.name}",
            )
        )
    if member.issym() or member.islnk():
        target = (extract_root / member.name).parent / member.linkname
        resolved = target.resolve()
        root = extract_root.resolve()
        if root != resolved and root not in resolved.parents:
            raise CliError(
                tr(
                    f"离线包包含越界链接: {member.name} -> {member.linkname}",
                    f"Bundle contains a link escaping the extraction root: "
                    f"{member.name} -> {member.linkname}",
                )
            )
