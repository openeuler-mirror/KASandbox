#!/usr/bin/env python3
"""离线核对两仓九接口的入参与必填要求，不发送 HTTP 请求。依赖 PyYAML。"""
import argparse
import json
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from agentenv_contract import validate_request


def check(agentenv_path, kasandbox_path, *, legacy=False):
    import yaml

    agentenv = yaml.safe_load(agentenv_path.read_text(encoding="utf-8"))
    kasandbox = yaml.safe_load(kasandbox_path.read_text(encoding="utf-8"))
    checked = []
    for path, item in agentenv["paths"].items():
        if not path.startswith("/internal/"):
            continue
        for method, operation in item.items():
            if method not in ("get", "post", "delete", "put", "patch"):
                continue
            other = kasandbox["paths"][path][method]
            validate_request(agentenv, kasandbox, method, path, operation, other, legacy)
            checked.append(f"{method.upper()} {path}")
    if len(checked) != 9:
        raise ValueError(f"预期九接口，实际 {len(checked)}")
    return {"result": "PASS", "routes": checked, "request_contracts_equal": legacy,
            "request_contracts_validated": True}


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--agentenv", type=Path, required=True, help="AgentENV src/api/openapi.yml")
    parser.add_argument("--kasandbox", type=Path, default=Path(__file__).resolve().parents[3] / "spec/openapi.yml",
                        help="含九个 internal 接口的 KASandbox/E2B OpenAPI 文件")
    parser.add_argument("--legacy", action="store_true", help="验证两仓请求契约一致的旧版本")
    args = parser.parse_args()
    if not args.kasandbox.is_file():
        parser.error(f"找不到 KASandbox OpenAPI 文件 {args.kasandbox}，请通过 --kasandbox 指定")
    print(json.dumps(check(args.agentenv, args.kasandbox, legacy=args.legacy), ensure_ascii=False, indent=2))
