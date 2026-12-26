"""Persistent installation state, namespaced per product (format v3).

Older formats (v1 ``install.state``, v2 flat ``state.json``) are migrated on load.
"""

from __future__ import annotations

import json
import os
import tempfile
from typing import Any

from .paths import legacy_state_file, state_file, state_dir

FORMAT_VERSION = 3

VALID_STEP_STATUS = ("pending", "running", "done", "failed", "skipped")

# Step ids of the pre-v3 flat table; needed only to read legacy state files.
LEGACY_STEP_IDS = (
    "preflight",
    "bundle",
    "backup",
    "rpms",
    "verify",
    "e2b_rpm",
    "e2b_config",
    "e2b_images",
    "e2b_workload",
    "e2b_orchestrator",
    "e2b_verify",
)


def _default_product() -> dict[str, Any]:
    return {
        "status": "not-started",
        "started_at": "",
        "completed_at": "",
        "failed_step": None,
        "bundle": "",
        "backup_dir": "",
        "steps": {},
    }


def _default_uninstall() -> dict[str, Any]:
    return {
        "product": "",
        "status": "not-run",
        "started_at": "",
        "completed_at": "",
        "backup_dir": "",
    }


def _default() -> dict[str, Any]:
    return {"format": FORMAT_VERSION, "updated_at": "", "products": {}, "uninstall": _default_uninstall()}


class StateStore:
    """Crash-safe JSON state, one run record per product."""

    def __init__(self) -> None:
        self.data = self._load()
        #: Products this instance owns; on save their in-memory records win over disk,
        #: so a stale snapshot cannot overwrite them after a rollback.
        self._owned: set[str] = set()

    def reload(self) -> None:
        """Re-read the state file. Install runs use their own store."""

        self.data = self._load()

    def run_status(self, product_id: str) -> str:
        record = self.data.get("products", {}).get(product_id)
        if not isinstance(record, dict):
            return "not-started"
        return str(record.get("status") or "not-started")

    # -- loading and migration -------------------------------------------------

    def _load(self) -> dict[str, Any]:
        file = state_file()
        if file.is_file():
            try:
                payload = json.loads(file.read_text(encoding="utf-8"))
            except (OSError, json.JSONDecodeError):
                payload = None
            if isinstance(payload, dict):
                if payload.get("format") == FORMAT_VERSION:
                    return self._normalize_v3(payload)
                if payload.get("format") == 2:
                    return self._migrate_v2(payload)
        legacy = self._load_legacy()
        if legacy is not None:
            return self._migrate_v2(legacy)
        return _default()

    @staticmethod
    def _normalize_v3(payload: dict[str, Any]) -> dict[str, Any]:
        data = _default()
        data.update(payload)
        if not isinstance(data.get("products"), dict):
            data["products"] = {}
        if not isinstance(data.get("uninstall"), dict):
            data["uninstall"] = _default_uninstall()
        return data

    def _load_legacy(self) -> dict[str, Any] | None:
        file = legacy_state_file()
        if not file.is_file():
            return None
        legacy: dict[str, str] = {}
        try:
            for line in file.read_text(encoding="utf-8").splitlines():
                if "=" in line:
                    key, value = line.split("=", 1)
                    legacy[key] = value
        except OSError:
            return None
        steps = {
            step_id: legacy.get(f"STEP_{step_id.upper()}", "pending")
            for step_id in LEGACY_STEP_IDS
        }
        return {
            "format": 2,
            "bundle": legacy.get("BUNDLE", ""),
            "backup_dir": legacy.get("BACKUP_DIR", ""),
            "started_at": legacy.get("STARTED_AT", ""),
            "updated_at": legacy.get("UPDATED_AT", ""),
            "completed_at": legacy.get("COMPLETED_AT", ""),
            "status": legacy.get("STATUS", "not-started"),
            "failed_step": legacy.get("FAILED_STEP") or None,
            "steps": steps,
        }

    @staticmethod
    def _migrate_v2(payload: dict[str, Any]) -> dict[str, Any]:
        data = _default()
        flat_steps = payload.get("steps", {}) or {}
        if not isinstance(flat_steps, dict):
            flat_steps = {}
        product_scope = payload.get("current_product", "all") or "all"
        status = payload.get("status", "not-started") or "not-started"
        if product_scope == "all":
            in_scope = ("kasandbox", "e2b")
        elif product_scope in ("kasandbox", "e2b"):
            in_scope = (product_scope,)
        else:
            in_scope = ()

        kasandbox_steps = {
            key: value
            for key, value in flat_steps.items()
            if not str(key).startswith("e2b_")
        }
        e2b_steps = {
            key: value
            for key, value in flat_steps.items()
            if str(key).startswith("e2b_") or key in ("bundle", "backup")
        }
        for product_id in ("kasandbox", "e2b"):
            record = _default_product()
            record["steps"] = dict(kasandbox_steps if product_id == "kasandbox" else e2b_steps)
            if product_id in in_scope:
                record["status"] = status
                for key in ("bundle", "backup_dir", "started_at", "completed_at"):
                    record[key] = payload.get(key, "") or ""
                failed = payload.get("failed_step")
                record["failed_step"] = failed if failed in flat_steps or failed is None else None
            if product_id == "e2b" and payload.get("e2b_node"):
                record["node"] = payload["e2b_node"]
            data["products"][product_id] = record

        uninstall = _default_uninstall()
        uninstall.update(
            {
                "product": payload.get("uninstall_product", "") or "",
                "status": payload.get("uninstall_status", "not-run") or "not-run",
                "started_at": payload.get("uninstall_started_at", "") or "",
                "completed_at": payload.get("uninstall_completed_at", "") or "",
                "backup_dir": payload.get("last_uninstall_backup", "") or "",
            }
        )
        data["uninstall"] = uninstall
        return data

    # -- persistence -----------------------------------------------------------

    def save(self) -> None:
        import datetime as dt

        directory = state_dir()
        directory.mkdir(parents=True, exist_ok=True)
        os.chmod(directory, 0o700)
        # Merge disk completions first so a stale snapshot cannot overwrite another product.
        try:
            current = json.loads(state_file().read_text(encoding="utf-8"))
        except (OSError, json.JSONDecodeError):
            current = {}
        disk_products = current.get("products") if isinstance(current, dict) else None
        if isinstance(disk_products, dict):
            products = self.data.setdefault("products", {})
            for name, record in disk_products.items():
                if not isinstance(record, dict) or name in self._owned:
                    continue
                if record.get("status") != "complete":
                    continue
                mine = products.get(name)
                if mine is None:
                    products[name] = record
                    continue
                if isinstance(mine, dict) and mine.get("status") != "complete":
                    # Replace in place; flows hold references to this dict.
                    mine.clear()
                    mine.update(record)
        self.data["updated_at"] = dt.datetime.now().astimezone().isoformat(timespec="seconds")
        fd, temp_name = tempfile.mkstemp(prefix=".state.", dir=directory)
        try:
            with os.fdopen(fd, "w", encoding="utf-8") as handle:
                json.dump(self.data, handle, ensure_ascii=False, indent=2)
                handle.write("\n")
                handle.flush()
                os.fsync(handle.fileno())
            os.chmod(temp_name, 0o600)
            os.replace(temp_name, state_file())
        finally:
            try:
                os.unlink(temp_name)
            except FileNotFoundError:
                pass

    # -- product-scoped access -------------------------------------------------

    def product(self, product_id: str) -> dict[str, Any]:
        """Return (creating if needed) the run record for one product."""

        record = self.data["products"].get(product_id)
        if not isinstance(record, dict):
            record = _default_product()
            self.data["products"][product_id] = record
        self._owned.add(product_id)
        return record

    def step_status(self, product_id: str, step_id: str) -> str:
        record = self.data["products"].get(product_id)
        if not isinstance(record, dict):
            return "pending"
        value = record.get("steps", {}).get(step_id)
        return value if value in VALID_STEP_STATUS else "pending"

    def set_step_status(self, product_id: str, step_id: str, value: str) -> None:
        self.product(product_id).setdefault("steps", {})[step_id] = value
        self.save()

    def reset_product_steps(self, product_id: str) -> None:
        record = self.product(product_id)
        record["steps"] = {key: "pending" for key in record.get("steps", {})}

    # -- uninstall-scoped access -------------------------------------------------

    def uninstall(self) -> dict[str, Any]:
        record = self.data.get("uninstall")
        if not isinstance(record, dict):
            record = _default_uninstall()
            self.data["uninstall"] = record
        return record
