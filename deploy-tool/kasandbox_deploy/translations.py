"""Bilingual UI text with a persisted language preference."""

from __future__ import annotations

from .core import prefs

_LANGUAGE = prefs.language()


def current_language() -> str:
    """Return the active language code (``zh`` or ``en``)."""

    return _LANGUAGE


def set_language(lang: str, *, persist: bool = True) -> str:
    """Set the active language; optionally persist it to ui-prefs.json."""

    global _LANGUAGE
    value = str(lang).strip().lower()
    if value not in prefs.LANGUAGES:
        value = prefs.DEFAULT_LANGUAGE
    if persist:
        prefs.set_language(value)
    _LANGUAGE = value
    return value


def toggle_language() -> str:
    """Switch between Chinese and English and persist the choice."""

    return set_language("en" if _LANGUAGE == "zh" else "zh")


def tr(zh: str, en: str) -> str:
    """Return the text for the active language."""

    return en if _LANGUAGE == "en" else zh


#: Install/uninstall step titles shown in plans, progress and diagnostics.
_STEP_TITLES_EN = {
    "安装系统依赖": "Install system dependencies",
    "校验 KASandbox 离线包": "Verify KASandbox bundle",
    "备份旧安装": "Back up previous installation",
    "安装 KASandbox RPM": "Install KASandbox RPM",
    "配置 .env": "Configure .env",
    "迁移旧 .env 配置": "Migrate old .env settings",
    "安装 Harbor": "Install Harbor",
    "启动 Harbor": "Start Harbor",
    "验证安装": "Verify installation",
    "为 Webhook 镜像补齐 chart 标签": "Add chart tag for webhook image",
    "校验 E2B 离线包": "Verify E2B bundle",
    "安装 E2B Runtime RPM": "Install E2B Runtime RPM",
    "创建 Harbor 项目": "Create Harbor project",
    "准备离线镜像": "Prepare offline images",
    "部署 E2B 工作负载": "Deploy E2B workloads",
    "启动 Orchestrator": "Start Orchestrator",
    "同步 E2B SDK 凭据": "Sync E2B SDK credentials",
    "安装可选组件": "Install optional components",
    "分发 Worker 节点": "Distribute worker nodes",
    "配置沙箱域名": "Configure sandbox domain",
    "验证 E2B": "Verify E2B",
    "校验 Cube 离线包": "Verify Cube bundle",
    "检查 KVM、XFS 和 Docker": "Check KVM, XFS and Docker",
    "安装 cubesandbox RPM": "Install cubesandbox RPM",
    "导入 Cube 容器镜像": "Import Cube container images",
    "安装 CRI 基准客户端": "Install CRI benchmark client",
    "启动 Cube 控制面": "Start Cube control plane",
    "验证 Cube": "Verify Cube",
    "离线准备节点工具": "Prepare node tools offline",
    "校验 AgentENV 离线包与目标节点": "Verify AgentENV bundle and target node",
    "安装本地 RPM 和依赖": "Install local RPMs and dependencies",
    "准备原生 AgentENV": "Prepare native AgentENV",
    "激活 AgentENV CRI Runtime": "Activate AgentENV CRI Runtime",
    "准备模板底包": "Prepare base template image",
    "准备并查询验收模板": "Prepare and query acceptance template",
    "接入 cri-multiplex 与 kubelet": "Attach cri-multiplex and kubelet",
    "配置 RuntimeClass 和统一 Webhook": "Configure RuntimeClass and unified Webhook",
    "验收模板 ID 和别名的 Pod 生命周期": "Verify Pod lifecycle for template ID and alias",
    "停止 Cube 控制面": "Stop Cube control plane",
    "卸载 cubesandbox RPM": "Uninstall cubesandbox RPM",
    "验证 Cube 已卸载": "Verify Cube removed",
    "回退 AgentENV 接入并停用 Runtime": "Revert AgentENV integration and disable Runtime",
    "移除 AgentENV CRI RPM": "Remove AgentENV CRI RPM",
    "核验原生 AgentENV 与 Kubernetes": "Verify native AgentENV and Kubernetes",
    "备份当前配置": "Back up current configuration",
    "停止并移除工作负载": "Stop and remove workloads",
    "处理 Harbor": "Handle Harbor",
    "释放系统资源": "Release system resources",
    "卸载 RPM": "Uninstall RPMs",
    "清理残留文件": "Clean up leftover files",
    "验证卸载": "Verify uninstallation",
}


def step_title(title: str) -> str:
    """Translate a step title for display, keeping unknown titles unchanged."""

    return tr(title, _STEP_TITLES_EN.get(title, title))
