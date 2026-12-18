#!/usr/bin/env python3
"""验证九个内部接口的响应 schema 和请求契约。"""
import argparse
import copy
import json
import re
import sys
from pathlib import Path
from urllib.parse import urlsplit

import jsonschema
import yaml

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from agentenv_contract import expand, validate_request


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('--agentenv', type=Path, required=True)
    parser.add_argument('--kasandbox', type=Path, required=True)
    parser.add_argument('--results', type=Path, required=True)
    parser.add_argument('--output', type=Path, required=True)
    parser.add_argument('--legacy', action='store_true', help='验证两仓请求契约一致的旧版本')
    args = parser.parse_args()
    agent = yaml.safe_load(args.agentenv.read_text(encoding='utf-8'))
    kas = yaml.safe_load(args.kasandbox.read_text(encoding='utf-8'))
    rows = json.loads(args.results.read_text(encoding='utf-8'))['requests']
    routes = []
    for path, item in agent['paths'].items():
        if not path.startswith('/internal/'):
            continue
        for method, op in item.items():
            if method not in ('get', 'post', 'delete', 'put', 'patch'):
                continue
            other = kas['paths'][path][method]
            validate_request(agent, kas, method, path, op, other, args.legacy)
            routes.append((method.upper(), path, op))
    assert len(routes) == 9
    coverage = {method + ' ' + path: 0 for method, path, _ in routes}
    for row in rows:
        path = urlsplit(row['path']).path
        matches = [(method, template, op) for method, template, op in routes
                   if method == row['method'] and re.fullmatch(re.sub(r'\{[^}]+\}', '[^/]+', template), path)]
        assert len(matches) == 1, path
        method, template, op = matches[0]
        response = op['responses'].get(str(row['status']))
        assert response is not None, f'未声明状态码: {method} {template} {row["status"]}'
        response = expand(agent, response, normalize_nullable=True)
        schema = response.get('content', {}).get('application/json', {}).get('schema')
        if schema:
            jsonschema.Draft7Validator(copy.deepcopy(schema), format_checker=jsonschema.FormatChecker()).validate(row['response'])
        else:
            assert row['response'] is None, f'无响应体接口出现 JSON: {template}'
        coverage[method + ' ' + template] += 1
    assert all(coverage.values())
    args.output.write_text(json.dumps(dict(result='PASS', responses=len(rows), coverage=coverage,
                                          request_contracts_equal=args.legacy,
                                          request_contracts_validated=True), indent=2), encoding='utf-8')
    print(f'PASS: {len(rows)} responses, 9 schemas, request contracts validated')


if __name__ == '__main__':
    main()
