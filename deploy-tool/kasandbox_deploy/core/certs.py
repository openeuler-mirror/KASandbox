"""TLS certificate helpers shared by the product installers."""

from __future__ import annotations

import base64
import re
import ssl
from pathlib import Path

from .errors import CliError
from .exec import run


def certificate_hosts(host: str, port: str) -> set[str]:
    """Return IP / DNS names from the certificate offered at ``host:port``.

    The certificate is only inspected for SAN names (to pick a local address
    Docker can use); it is never trusted or written as a CA here.
    """

    try:
        pem = ssl.get_server_certificate((host, int(port)), timeout=5)
    except (OSError, ValueError, ssl.SSLError):
        return set()
    try:
        result = run(
            ["openssl", "x509", "-noout", "-text"],
            input=pem,
            timeout=10,
            merge_stderr=False,
        )
    except (OSError, CliError):
        return set()
    if result.returncode != 0 or not result.stdout:
        return set()
    text = result.stdout
    ips = set(re.findall(r"IP Address:([0-9.]+)", text))
    names = set(re.findall(r"DNS:([^,\s]+)", text))
    return ips | names


def self_signed_certificate(command, directory: Path, fqdn: str) -> tuple[str, str]:
    """Generate a webhook TLS certificate and return base64 cert/key values.

    ``command`` accepts the same ``(args, timeout=...)`` shape as
    ``CommandRunner.run``; callers may pass their own logging wrapper.
    """

    cert = Path(directory) / "tls.crt"
    key = Path(directory) / "tls.key"
    command(
        [
            "openssl",
            "req",
            "-x509",
            "-newkey",
            "rsa:2048",
            "-nodes",
            "-days",
            "365",
            "-keyout",
            str(key),
            "-out",
            str(cert),
            "-subj",
            f"/CN={fqdn}",
            "-addext",
            f"subjectAltName=DNS:{fqdn},DNS:{fqdn}.cluster.local",
        ],
        timeout=30,
    )
    return (
        base64.b64encode(cert.read_bytes()).decode("ascii"),
        base64.b64encode(key.read_bytes()).decode("ascii"),
    )
