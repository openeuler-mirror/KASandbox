"""Standalone E2B Webhook release managed by the installer."""

from __future__ import annotations

import base64
import json
import re
import tempfile
from pathlib import Path

from ..core.bundle_compat import DEFAULT_E2B_WEBHOOK_CHART_VERSION
from ..core.errors import CliError
from ..core.exec import run
from ..core.paths import E2B_WEBHOOK_RELEASE


NAMESPACE = "e2b"
TLS_SECRET = f"{E2B_WEBHOOK_RELEASE}-tls"
API_SECRET = f"{E2B_WEBHOOK_RELEASE}-api-key"


CA_BUNDLE_CHART_RE = re.compile(
    r'caBundle: \{\{ required .*?\.Values\.webhook\.caBundle \| quote \}\}'
)
CA_BUNDLE_INSTALLER = "caBundle: {{ .Values.installerWebhook.tlsCert | quote }}"


def isolated_template(source: str) -> str:
    # KASandbox 1.1.6+ chart requires .Values.webhook.caBundle.
    required = ("e2b-webhook-tls", "name: e2b-api-key", "  - name: pod.e2b-webhook.e2b.dev")
    if (
        not all(fragment in source for fragment in required)
        or not CA_BUNDLE_CHART_RE.search(source)
        or re.search(r"^\s*(hostNetwork|hostPort):", source, re.M)
    ):
        raise CliError("E2B Webhook Chart 模板不符合独立部署所需的资源和网络配置")
    source = source.replace("e2b-webhook", E2B_WEBHOOK_RELEASE)
    source = source.replace("name: e2b-api-key", f"name: {API_SECRET}")
    # Always use the installer-generated cert, never the chart's empty caBundle.
    source = CA_BUNDLE_CHART_RE.sub(CA_BUNDLE_INSTALLER, source)
    return _inject_exclude_agentenv(source)


def _inject_exclude_agentenv(source: str) -> str:
    """Insert the exclude-AgentENV condition at the start of matchConditions."""

    if "name: exclude-agentenv" in source:
        return source

    lines = source.splitlines(keepends=True)
    for index, line in enumerate(lines):
        if line.strip() != "matchConditions:":
            continue
        indent = " " * (len(line) - len(line.lstrip())) + "  "
        entry = (
            f"{indent}- name: exclude-agentenv\n"
            f"{indent}  expression: \"!has(object.spec.runtimeClassName) || object.spec.runtimeClassName != 'agentenv'\"\n"
        )
        lines.insert(index + 1, entry)
        return "".join(lines)
    raise CliError("无法为 E2B Pod Webhook 配置独立的准入规则")


def install_e2b_webhook(chart: Path, runner, *, chart_version: str | None = None) -> None:
    template_file = chart / "templates" / "e2b-webhook.yaml"
    values_file = chart / "values.yaml"
    if not template_file.is_file() or not values_file.is_file():
        raise CliError(f"缺少 E2B Webhook 模板或已渲染的 values: {chart}，请从部署工作负载步骤继续")
    template = isolated_template(template_file.read_text(encoding="utf-8"))
    status = run(
        ["kubectl", "-n", NAMESPACE, "get", "secret", TLS_SECRET, "--ignore-not-found", "-o", "json"],
        timeout=15,
    )
    if status.returncode:
        raise CliError("无法查询独立 E2B Webhook 的 TLS Secret")
    with tempfile.TemporaryDirectory(prefix="e2b-runtime-webhook.") as directory:
        work = Path(directory)
        templates = work / "templates"
        templates.mkdir()
        (work / "Chart.yaml").write_text(
            f"apiVersion: v2\nname: e2b-runtime-webhook\nversion: {chart_version or DEFAULT_E2B_WEBHOOK_CHART_VERSION}\n",
            encoding="utf-8",
        )
        (templates / "webhook.yaml").write_text(template, encoding="utf-8")
        if status.stdout.strip():
            secret = json.loads(status.stdout)
            annotations = secret["metadata"].get("annotations", {})
            if (
                annotations.get("meta.helm.sh/release-name") != E2B_WEBHOOK_RELEASE
                or annotations.get("meta.helm.sh/release-namespace") != NAMESPACE
            ):
                raise CliError(f"{TLS_SECRET} 已由其他部署管理")
            cert = secret["data"]["tls.crt"]
            key = secret["data"]["tls.key"]
        else:
            fqdn = f"{E2B_WEBHOOK_RELEASE}.{NAMESPACE}.svc"
            runner.run(
                ["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "365",
                 "-keyout", str(work / "tls.key"), "-out", str(work / "tls.crt"),
                 "-subj", f"/CN={fqdn}", "-addext", f"subjectAltName=DNS:{fqdn},DNS:{fqdn}.cluster.local"],
                timeout=30,
            )
            cert = base64.b64encode((work / "tls.crt").read_bytes()).decode("ascii")
            key = base64.b64encode((work / "tls.key").read_bytes()).decode("ascii")
        secrets = {
            "apiVersion": "v1",
            "kind": "List",
            "items": [{
                "apiVersion": "v1",
                "kind": "Secret",
                "metadata": {"name": TLS_SECRET, "namespace": NAMESPACE},
                "type": "kubernetes.io/tls",
                "data": {"tls.crt": cert, "tls.key": key},
            }],
        }
        credentials = Path.home() / ".e2b" / "config.json"
        api_key = json.loads(credentials.read_text(encoding="utf-8")).get("teamApiKey") if credentials.is_file() else None
        if api_key:
            secrets["items"].append({
                "apiVersion": "v1",
                "kind": "Secret",
                "metadata": {"name": API_SECRET, "namespace": NAMESPACE},
                "type": "Opaque",
                "data": {"api-key": base64.b64encode(api_key.encode()).decode("ascii")},
            })
        values = work / "installer-values.json"
        values.write_text(json.dumps({"installerWebhook": {"tlsCert": cert, "secrets": secrets["items"]}}), encoding="utf-8")
        (templates / "secrets.yaml").write_text(
            "{{- range .Values.installerWebhook.secrets }}\n---\n{{ toYaml . }}\n{{- end }}\n",
            encoding="utf-8",
        )
        runner.run(
            ["helm", "upgrade", "--install", E2B_WEBHOOK_RELEASE, str(work), "-n", NAMESPACE,
             "-f", str(values_file), "-f", str(values), "--set", "webhook.enabled=true",
             "--set-string", "webhook.agentenvApiURL=", "--atomic", "--timeout", "5m"],
            timeout=330,
        )
