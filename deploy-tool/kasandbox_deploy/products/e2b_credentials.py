"""E2B SDK credentials: API Key probe, Secret sync and the SDK config file."""

from __future__ import annotations

import base64
import json
from pathlib import Path

from ..core import http
from ..core.errors import CliError
from ..core.exec import run
from ..core.fs import atomic_write
from ..core.paths import E2B_API_PORT
from ..translations import tr

#: Client config read by the E2B SDK/CLI; its teamApiKey is required for template builds
#: and by the standalone E2B Webhook release.
E2B_SDK_CONFIG = Path("/root/.e2b/config.json")


class SdkCredentials:
    """Keep the SDK config, the ``e2b-api-key`` Secret and the API in sync."""

    def __init__(self, runner=None) -> None:
        self.runner = runner

    def _probe_api_key(self, api_key: str) -> str:
        """Hit /templates once with the key and return the HTTP status code."""

        try:
            status, _body = http.request(
                "GET",
                f"http://127.0.0.1:{E2B_API_PORT}/templates",
                headers={"X-API-Key": api_key},
                timeout=10,
            )
        except (CliError, OSError, ValueError):
            return ""
        return str(status)

    def _secret_api_key(self) -> str:
        """Read the e2b-api-key Secret; empty string when the Secret is absent."""

        secret = run(
            [
                "kubectl", "-n", "e2b", "get", "secret", "e2b-api-key",
                "-o", "jsonpath={.data.api-key}",
            ],
            timeout=20,
            merge_stderr=False,
        )
        encoded = (secret.stdout or "").strip()
        if secret.returncode != 0 or not encoded:
            return ""
        try:
            return base64.b64decode(encoded).decode("utf-8").strip()
        except (ValueError, UnicodeDecodeError):
            return ""

    def _config_api_key(self) -> tuple[str, dict[str, object]]:
        try:
            data = json.loads(E2B_SDK_CONFIG.read_text(encoding="utf-8") or "{}")
        except (OSError, json.JSONDecodeError):
            return "", {}
        if not isinstance(data, dict):
            return "", {}
        return str(data.get("teamApiKey") or "").strip(), data

    def _refresh_api_secret(self, api_key: str) -> bool:
        """Apply the e2b-api-key Secret atomically; failure is non-fatal.

        The manifest goes to ``kubectl apply -f -`` through stdin so the key
        never appears in the process argument list, and an existing Secret is
        replaced in one operation instead of delete-then-create.
        """

        manifest = {
            "apiVersion": "v1",
            "kind": "Secret",
            "metadata": {"name": "e2b-api-key", "namespace": "e2b"},
            "type": "Opaque",
            "data": {"api-key": base64.b64encode(api_key.encode()).decode("ascii")},
        }
        result = run(
            ["kubectl", "-n", "e2b", "apply", "-f", "-"],
            input=json.dumps(manifest),
            timeout=20,
            check=False,
        )
        return result.returncode == 0

    def sync(self) -> list[tuple[str, str]]:
        """Make the SDK config, e2b-api-key Secret and API use one usable team API Key."""

        secret_key = self._secret_api_key()
        config_key, data = self._config_api_key()
        candidates: list[tuple[str, str]] = []
        if secret_key:
            candidates.append(("e2b-api-key Secret", secret_key))
        if config_key and config_key != secret_key:
            candidates.append((E2B_SDK_CONFIG.name, config_key))
        if not candidates:
            raise CliError(
                tr(
                    "未找到 E2B team API Key：e2b-api-key Secret 与 "
                    f"{E2B_SDK_CONFIG} 都没有可用值。请先执行 "
                    "bash /opt/e2b-infra/deploy.sh createapikey --type k8s",
                    "No E2B team API Key found: neither the e2b-api-key Secret nor "
                    f"{E2B_SDK_CONFIG} has a usable value. Run "
                    "bash /opt/e2b-infra/deploy.sh createapikey --type k8s first",
                )
            )

        failures: list[str] = []
        api_key = ""
        origin = ""
        for label, key in candidates:
            code = self._probe_api_key(key)
            if code == "200":
                api_key, origin = key, label
                break
            failures.append(f"{label}={code or tr('无响应', 'no response')}")
        if not api_key:
            raise CliError(
                tr(
                    "E2B team API Key 鉴权失败（GET /templates）: "
                    + "、".join(failures)
                    + "。请确认 API 已就绪，或重新执行 deploy.sh createapikey --type k8s",
                    "E2B team API Key authentication failed (GET /templates): "
                    + "、".join(failures)
                    + ". Check that the API is ready or run deploy.sh createapikey --type k8s again",
                )
            )

        data["teamApiKey"] = api_key
        E2B_SDK_CONFIG.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
        atomic_write(
            E2B_SDK_CONFIG,
            json.dumps(data, ensure_ascii=False, indent=2) + "\n",
            0o600,
        )

        notes: list[tuple[str, str]] = [
            ("API Key 来源", origin),
            ("SDK 配置", str(E2B_SDK_CONFIG)),
            ("API 校验", "GET /templates 返回 200"),
        ]
        if secret_key != api_key:
            # Refresh the Secret when missing or inconsistent with a usable key.
            refreshed = self._refresh_api_secret(api_key)
            notes.append(
                (
                    "e2b-api-key Secret",
                    "已按可用 API Key 刷新" if refreshed else "刷新失败，不影响 SDK 凭据",
                )
            )
        return notes
