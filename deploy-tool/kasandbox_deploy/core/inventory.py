"""Node inventory probing over local execution and SSH."""

from __future__ import annotations

import concurrent.futures
import os
import shlex
import tempfile
import threading
from typing import Sequence

from .env import local_addresses
from .errors import CliError
from .exec import run
from .paths import KUBEKEY_CONFIG_PATHS, state_dir

NODE_INVENTORY_CACHE: dict[str, dict[str, str]] = {}
NODE_PACKAGE_CACHE: dict[str, dict[str, str]] = {}
NODE_INVENTORY_LOCK = threading.Lock()

INVENTORY_SCRIPT_TEMPLATE = r"""
set -eu
. /etc/os-release
printf 'os=%s\n' "$PRETTY_NAME"
printf 'kernel=%s\n' "$(uname -r)"
printf 'arch=%s\n' "$(uname -m)"
cpu_model=$(sed -n -E 's/^(model name|Processor|Hardware)[[:space:]]*:[[:space:]]*//p' /proc/cpuinfo | head -n 1)
if [ -z "$cpu_model" ]; then
  cpu_model=$(lscpu 2>/dev/null | sed -n 's/^Model name[[:space:]]*:[[:space:]]*//p' | head -n 1)
fi
if [ -z "$cpu_model" ]; then
  for model_file in /sys/firmware/devicetree/base/model /proc/device-tree/model /sys/class/dmi/id/product_name /sys/class/dmi/id/board_name; do
    if [ -r "$model_file" ]; then
      cpu_model=$(tr -d '\000' < "$model_file" | head -n 1 | sed 's/[[:space:]]*$//')
      [ -n "$cpu_model" ] && break
    fi
  done
fi
if [ -z "$cpu_model" ]; then
  cpu_model=$(dmidecode -s processor-version 2>/dev/null | head -n 1)
fi
if [ -z "$cpu_model" ]; then
  cpu_model=Unknown
fi
printf 'cpu_model=%s\n' "$cpu_model"
printf 'cpu=%s\n' "$(nproc)"
printf 'memory_mb=%s\n' "$(awk '/MemTotal/{print int($2/1024)}' /proc/meminfo)"
printf 'disk_total_mb=%s\n' "$(df -Pm / | awk 'NR==2{print $2}')"
printf 'disk_free_mb=%s\n' "$(df -Pm / | awk 'NR==2{print $4}')"
printf 'hugepages_total=%s\n' "$(awk '/^HugePages_Total:/{print $2}' /proc/meminfo)"
printf 'hugepages_free=%s\n' "$(awk '/^HugePages_Free:/{print $2}' /proc/meminfo)"
printf 'hugepages_size_kb=%s\n' "$(awk '/^Hugepagesize:/{print $2}' /proc/meminfo)"
# Skip block-device enumeration; lsblk is slow with many NBD devices and the dashboard only needs df free space.
for package in @@PACKAGES@@; do
  value=$(LC_ALL=C rpm -q "$package" 2>/dev/null | head -n 1 || true)
  if [ -z "$value" ] || printf '%s' "$value" | grep -qi 'not installed'; then
    value="未安装"
  fi
  printf 'package_%s=%s\n' "$package" "$value"
done
"""


def inventory_script(packages: Sequence[str]) -> str:
    return INVENTORY_SCRIPT_TEMPLATE.replace("@@PACKAGES@@", " ".join(packages))


def parse_inventory(text: str) -> dict[str, str]:
    result: dict[str, str] = {}
    for line in text.splitlines():
        if "=" in line:
            key, value = line.split("=", 1)
            result[key.strip()] = value.strip()
    return result


def local_inventory(packages: Sequence[str]) -> dict[str, str]:
    # Use a non-login shell: ``bash -lc`` loads the profile and adds ~60 ms per call.
    result = run(["bash", "-c", inventory_script(packages)], timeout=10)
    return parse_inventory(result.stdout)


def kubekey_node_credentials() -> dict[str, dict[str, str]]:
    credentials: dict[str, dict[str, str]] = {}
    for path in KUBEKEY_CONFIG_PATHS:
        try:
            content = path.read_text(encoding="utf-8")
        except OSError:
            continue
        for line in content.splitlines():
            if "- {" not in line or "name:" not in line:
                continue
            payload = line.split("{", 1)[1].rsplit("}", 1)[0]
            fields: dict[str, str] = {}
            for part in payload.split(","):
                if ":" not in part:
                    continue
                key, value = part.split(":", 1)
                fields[key.strip()] = value.strip().strip('"')

            name = fields.get("name", "")
            address = fields.get("address", "")
            internal = fields.get("internalAddress", "")
            user = fields.get("user", "") or "root"
            password = fields.get("password", "")
            if not name or not address:
                continue
            item = {
                "name": name,
                "address": address,
                "internal": internal,
                "user": user,
                "password": password,
            }
            for key in (item["name"], item["address"], item["internal"]):
                credentials[key] = item
    return credentials


def ssh_inventory(address: str, user: str, password: str = "", packages: Sequence[str] = ()) -> dict[str, str]:
    # ssh joins the trailing arguments into one command string for the remote
    # shell; quote the whole script so pipes, semicolons and newlines survive.
    remote_command = shlex.quote(inventory_script(packages))
    base = [
        "ssh",
        "-o",
        "StrictHostKeyChecking=accept-new",
        "-o",
        "ConnectTimeout=4",
        "-o",
        "NumberOfPasswordPrompts=1",
    ]
    # The first attempt must never prompt for a password: inside the TUI that
    # prompt is invisible and only times out.  BatchMode makes it fail fast so
    # the explicit askpass password branch below can run.
    key_result = run(
        [*base, "-o", "BatchMode=yes", f"{user}@{address}", "bash", "-lc", remote_command],
        timeout=10,
    )
    if key_result.returncode == 0:
        return parse_inventory(key_result.stdout)
    if not password:
        raise CliError(f"SSH inventory failed for {user}@{address}")

    askpass_path = ""
    try:
        directory = state_dir()
        directory.mkdir(parents=True, exist_ok=True)
        os.chmod(directory, 0o700)
        with tempfile.NamedTemporaryFile(
            "w", delete=False, dir=directory, prefix=".askpass."
        ) as handle:
            handle.write("#!/bin/sh\nprintf '%s\\n' \"$KASANDBOX_SSH_PASSWORD\"\n")
            askpass_path = handle.name
        os.chmod(askpass_path, 0o700)
        env = os.environ.copy()
        env.update(
            {
                "KASANDBOX_SSH_PASSWORD": password,
                "SSH_ASKPASS": askpass_path,
                "SSH_ASKPASS_REQUIRE": "force",
                "DISPLAY": "none",
            }
        )
        result = run(
            [
                *base,
                "-o",
                "PubkeyAuthentication=no",
                "-o",
                "PreferredAuthentications=password",
                f"{user}@{address}",
                "bash",
                "-lc",
                remote_command,
            ],
            timeout=10,
            env=env,
        )
        if result.returncode != 0:
            raise CliError(f"SSH inventory failed for {user}@{address}")
        return parse_inventory(result.stdout)
    finally:
        if askpass_path:
            try:
                os.unlink(askpass_path)
            except FileNotFoundError:
                pass


def node_inventory(
    node: dict[str, str],
    credentials: dict[str, dict[str, str]],
    packages: Sequence[str],
) -> dict[str, str]:
    name = node["name"]
    address = node["address"]
    with NODE_INVENTORY_LOCK:
        if name in NODE_INVENTORY_CACHE:
            return NODE_INVENTORY_CACHE[name]

    if name in local_addresses() or address in local_addresses():
        inventory = local_inventory(packages)
    else:
        credential = credentials.get(name) or credentials.get(address)
        user = credential.get("user", "root") if credential else "root"
        password = credential.get("password", "") if credential else ""
        try:
            inventory = ssh_inventory(address, user, password, packages)
        except Exception:
            inventory = {
                "os": node.get("os", "unknown"),
                "kernel": node.get("kernel", "unknown"),
                "arch": node.get("arch", "unknown"),
                "cpu": "-",
                "memory_mb": "-",
                "disk_free_mb": "-",
                "unreachable": "true",
            }

    package_values = {
        key: value
        for key, value in inventory.items()
        if key.startswith("package_")
    }
    with NODE_INVENTORY_LOCK:
        cached_packages = NODE_PACKAGE_CACHE.get(name)
        if cached_packages:
            inventory.update(cached_packages)
        else:
            NODE_PACKAGE_CACHE[name] = package_values
    for package in packages:
        inventory.setdefault(f"package_{package}", "unknown")
    with NODE_INVENTORY_LOCK:
        NODE_INVENTORY_CACHE[name] = inventory
    return inventory


def probe_all_nodes(
    nodes: list[dict[str, str]],
    packages: Sequence[str],
) -> dict[str, dict[str, str]]:
    if not nodes:
        return {}
    credentials = kubekey_node_credentials()
    workers = min(8, len(nodes))
    with concurrent.futures.ThreadPoolExecutor(max_workers=workers) as executor:
        futures = {
            executor.submit(node_inventory, node, credentials, packages): node["name"]
            for node in nodes
        }
        for future in concurrent.futures.as_completed(futures):
            try:
                future.result()
            except Exception:
                node = next(item for item in nodes if item["name"] == futures[future])
                with NODE_INVENTORY_LOCK:
                    NODE_INVENTORY_CACHE[node["name"]] = {
                        "os": node.get("os", "unknown"),
                        "kernel": node.get("kernel", "unknown"),
                        "arch": node.get("arch", "unknown"),
                        "unreachable": "true",
                    }
    with NODE_INVENTORY_LOCK:
        return {node["name"]: NODE_INVENTORY_CACHE[node["name"]] for node in nodes}


def node_health(node: dict[str, str], inventory: dict[str, str]) -> tuple[str, int]:
    if node.get("ready") != "Ready":
        return node.get("ready", "NotReady"), 196
    if node.get("unschedulable") == "true":
        return "SchedulingDisabled", 226
    if inventory.get("unreachable") == "true":
        return "ProbeFailed", 226
    return "Ready", 46


def reset_inventory_caches(*, environment: bool = False, packages: bool = False) -> None:
    with NODE_INVENTORY_LOCK:
        if environment:
            NODE_INVENTORY_CACHE.clear()
        if packages:
            NODE_PACKAGE_CACHE.clear()
