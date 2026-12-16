#!/usr/bin/env python3
"""验收原生网络安装态，仅创建和清理本次唯一 Pod，不重启任何服务。"""
import argparse
import ipaddress
import json
import shlex
import subprocess as sp
import time
import tomllib
import urllib.request
import uuid
from pathlib import Path
from urllib.error import HTTPError


def main():

    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--output', required=True)
    parser.add_argument('--template', required=True)
    parser.add_argument('--node', default='node1')
    parser.add_argument('--socket', default='/run/cri-multiplex.sock')
    parser.add_argument('--namespace', default='agentenv-e2e')
    parser.add_argument('--vcpu', type=int)
    parser.add_argument('--ram-mb', type=int)
    args = parser.parse_args()
    if (args.vcpu is None) != (args.ram_mb is None):
        parser.error('--vcpu 和 --ram-mb 需要一起指定')
    if args.vcpu is not None and min(args.vcpu, args.ram_mb) <= 0:
        parser.error('CPU 和内存须为正数')
    from e2b import Sandbox, CommandExitException
    out = Path(args.output); out.mkdir(parents=True, exist_ok=False)
    ns = args.namespace
    pod_name = 'native-' + uuid.uuid4().hex[:10]
    key = tomllib.loads(Path('/root/.config/aenv/credentials').read_text())['api_key']
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))

    def command(argv, timeout=120):
        return sp.check_output(argv, text=True, stderr=sp.STDOUT, timeout=timeout).strip()

    def save(name, value):
        text = value if isinstance(value, str) else json.dumps(value, indent=2)
        assert key not in text
        (out / name).write_text(text)

    def api(path):
        return json.load(opener.open(urllib.request.Request('http://127.0.0.1:8000' + path,
                                                           headers={'X-API-Key': key}), timeout=15))

    def healthy():
        with opener.open('http://127.0.0.1:8000/health', timeout=15) as response:
            return response.status == 204

    def cri(*argv):
        return command(['crictl', '--runtime-endpoint=unix://' + args.socket, *argv])

    def snapshot():
        # 统一 Webhook 由 Kubernetes Deployment 管理，记录该对象的 UID 和 generation。
        deployment = command(['kubectl', '-n', 'e2b', 'get', 'deployment',
                              'e2b-webhook', '--ignore-not-found', '-o', 'json'])
        webhook = json.loads(deployment)['metadata'] if deployment else None
        return {'health': healthy(), 'sandboxes': len(api('/sandboxes')),
                'boot': Path('/proc/sys/kernel/random/boot_id').read_text(),
                'services': command(['systemctl', 'show', 'aenv', 'cri-multiplex', 'kubelet', 'containerd',
                                     '-p', 'Id', '-p', 'MainPID', '-p', 'ActiveEnterTimestamp']),
                'webhook': {field: webhook[field] for field in ('uid', 'generation')} if webhook else None,
                'netns': sorted(x.split()[0] for x in command(['ip', 'netns', 'list']).splitlines()),
                'pods': json.loads(command(['kubectl', 'get', 'pods', '-A', '-o', 'json']))}

    def wait(predicate, description, timeout=180):
        end = time.monotonic() + timeout
        while time.monotonic() < end:
            if predicate(): return
            time.sleep(1)
        raise RuntimeError('timeout: ' + description)

    before = snapshot(); save('before.json', before)
    assert before['sandboxes'] == 0 and before['health']
    assert not any(p['spec'].get('runtimeClassName') in ('agentenv', 'aenv') for p in before['pods']['items'])
    assert command(['kubectl', 'get', 'runtimeclass', 'agentenv', '-o', 'jsonpath={.handler}']) == 'agentenv'
    # 只在调用方确认可用的测试 namespace 内运行。
    command(['kubectl', 'get', 'namespace', ns])
    existing = json.loads(command(['kubectl', 'get', 'pods', '-n', ns, '-o', 'json']))
    assert all(p['metadata']['name'] != pod_name for p in existing['items'])
    uid = None
    sandbox_id = None
    try:
        pod = {'apiVersion': 'v1', 'kind': 'Pod', 'metadata': {'name': pod_name, 'namespace': ns, 'labels': {'native-installed-probe': pod_name},
               'annotations': {'sandbox.cri/template': args.template}},
               'spec': {'nodeName': args.node, 'runtimeClassName': 'agentenv', 'restartPolicy': 'Never',
                        'terminationGracePeriodSeconds': 5, 'containers': [{'name': 'app', 'image': 'agentenv.dev/app:v1',
                        'imagePullPolicy': 'IfNotPresent',
                        'ports': [{'name': 'http', 'containerPort': 18080, 'protocol': 'TCP'}]}]}}
        if args.vcpu is not None:
            shape = {'cpu': str(args.vcpu), 'memory': f'{args.ram_mb}Mi'}
            pod['spec']['containers'][0]['resources'] = {'requests': shape, 'limits': shape}
        save('pod-input.json', pod)
        dry = json.loads(command(['kubectl', 'create', '--dry-run=server', '-f', str(out/'pod-input.json'), '-o', 'json']))
        save('pod-dryrun.json', dry)
        assert dry['metadata']['annotations']['sandbox.cri/template'] == args.template
        resources = dry['spec']['containers'][0].get('resources', {})
        if not all(resources.get('requests', {}).get(k) for k in ('cpu', 'memory')):
            raise RuntimeError('准入未补齐 CPU 和内存，请指定模板对应的 --vcpu 和 --ram-mb')
        command(['kubectl', 'create', '-f', str(out/'pod-input.json')])
        command(['kubectl', 'wait', '-n', ns, 'pod/' + pod_name, '--for=condition=Ready', '--timeout=180s'], timeout=190)
        live = json.loads(command(['kubectl', 'get', 'pod', pod_name, '-n', ns, '-o', 'json'])); save('pod-live.json', live)
        uid = live['metadata']['uid']; ip = live['status']['podIP']; assert ipaddress.ip_address(ip).is_global or ipaddress.ip_address(ip).is_private
        assert not ipaddress.ip_address(ip).is_link_local
        cid = live['status']['containerStatuses'][0]['containerID'].split('://', 1)[1]
        sandbox_id = uid
        status = json.loads(cri('inspectp', sandbox_id)); save('cri-pod.json', status)
        assert status['status']['state'] == 'SANDBOX_READY' and status['status']['network']['ip'] == ip
        container = json.loads(cri('inspect', cid)); save('cri-container.json', container)
        assert container['status']['state'] == 'CONTAINER_RUNNING'
        sandboxes = api('/sandboxes')
        assert len(sandboxes) == 1, '预期隔离验收中仅有本次 Sandbox'
        native_id = sandboxes[0]['sandboxID']
        envd_token = api('/sandboxes/' + native_id).get('envdAccessToken')
        assert envd_token, 'Kubernetes Sandbox 应签发独立的 envd token'
        proxy_headers = {'E2b-Sandbox-Id': native_id, 'E2b-Sandbox-Port': '49983'}
        for headers in (proxy_headers, {**proxy_headers, 'X-Access-Token': 'invalid'}):
            request = urllib.request.Request('http://127.0.0.1:8000/proxy/health', headers=headers)
            try:
                with opener.open(request, timeout=10):
                    raise AssertionError('envd 接受了缺失或无效的 token')
            except HTTPError as error:
                with error:
                    assert error.code == 401
        request = urllib.request.Request(
            'http://127.0.0.1:8000/proxy/health',
            headers={**proxy_headers, 'X-Access-Token': envd_token},
        )
        with opener.open(request, timeout=10) as response:
            assert response.status == 204
        # 业务命令通过 AgentENV 兼容的 E2B SDK 执行，不依赖 CRI Exec。
        sandbox = Sandbox.connect(
            native_id,
            api_key=key,
            api_url='http://127.0.0.1:8000',
            sandbox_url='http://127.0.0.1:8000/proxy',
            headers=proxy_headers,
            request_timeout=30,
        )
        assert sandbox.commands.run('printf NATIVE_INSTALLED_EXEC_OK', timeout=30).stdout == 'NATIVE_INSTALLED_EXEC_OK'
        try:
            sandbox.commands.run('exit 37', timeout=30)
        except CommandExitException as error:
            assert error.exit_code == 37
        else:
            raise AssertionError('SDK did not report exit code 37')
        stats = json.loads(cri('stats', '--output', 'json', cid)); save('stats.json', stats)
        assert len(stats.get('stats', [])) == 1
        measured = stats['stats'][0]
        assert measured['attributes']['id'] == cid
        assert not measured.get('memory') and not measured.get('writableLayer')
        body = 'NATIVE_INSTALLED_' + pod_name
        # 用 AgentENV 自带的 BusyBox 启动测试 HTTP 服务。
        server = (
            'bb=/agentenv/bin/busybox; '
            'if ! "$bb" --list | "$bb" grep -qx httpd; then '
            'echo "AgentENV BusyBox 缺少 httpd" >&2; exit 1; fi; '
            'http_dir=$("$bb" mktemp -d /tmp/agentenv-http.XXXXXX) && '
            f'printf %s {shlex.quote(body)} >"$http_dir/index.html" && '
            'exec "$bb" httpd -c /dev/null -p 18080 -h "$http_dir"'
        )
        save('http-server-fixture.txt', sandbox.commands.run(server, timeout=30).stdout)
        def http_ok():
            try:
                with opener.open('http://' + ip + ':18080/', timeout=2) as response:
                    return response.status == 200 and response.read() == body.encode()
            except OSError: return False
        wait(http_ok, 'PodIP HTTP', timeout=30)
        request = urllib.request.Request('http://127.0.0.1:8000/proxy', headers={'X-API-Key': key,
                    'x-agentenv-sandbox-id': native_id, 'x-agentenv-target-port': '18080'})
        with opener.open(request, timeout=10) as response: assert response.status == 200 and response.read() == body.encode()
        save('live-result.json', {'uid': uid, 'native_id': native_id, 'pod_ip': ip,
                                 'webhook': before['webhook'] is not None,
                                 'envd_token_auth': True, 'sdk_exec': True, 'exit37': True, 'stats': True,
                                 'pod_ip_http': True, 'native_proxy_http': True, 'portforward_supported': False})
        print('PASS native installed functional checks', flush=True)
    finally:
        # 只删除带本次唯一标签的 Pod，保留已有 namespace。
        try: save('pod-final.json', json.loads(command(['kubectl', 'get', 'pods', '-n', ns, '-o', 'json'])))
        except sp.CalledProcessError: pass
        remaining = json.loads(command(['kubectl', 'get', 'pods', '-n', ns, '-o', 'json']))
        for item in remaining['items']:
            if item['metadata']['name'] == pod_name:
                assert item['metadata'].get('labels', {}).get('native-installed-probe') == pod_name
                command(['kubectl', 'delete', 'pod', pod_name, '-n', ns, '--wait=true', '--timeout=180s'], timeout=190)
        def drained():
            return not api('/sandboxes') and healthy()
        wait(drained, 'Runtime cleanup')
        if sandbox_id:
            wait(lambda: not any(p['id'] == sandbox_id for p in json.loads(cri('pods', '-o', 'json')).get('items', [])), 'CRI cleanup')
        after = snapshot(); save('after.json', after)
        for k in ['boot', 'services', 'webhook', 'netns']: assert before[k] == after[k], k
        assert {p['metadata']['uid'] for p in before['pods']['items']} == {p['metadata']['uid'] for p in after['pods']['items']}
    save('result.json', {'result': 'PASS', 'namespace': ns, 'pod': pod_name, 'cleanup': True})
    print('PASS native installed cleanup and shared service audit', flush=True)


if __name__ == '__main__': main()
