"""Offline deployment regression tests using real Helm/OpenSSL and a fake cluster.

Run: python3 -m unittest discover -s deploy/tests -p 'test_webhook_deploy.py' -v
Requires bash, helm, envsubst and openssl. Does not access a Kubernetes cluster.
"""

import base64
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
import unittest


ROOT = Path(__file__).resolve().parents[2]
FAKE_KUBECTL = r'''#!/usr/bin/env python3
import fcntl
import json
import os
from pathlib import Path
import re
import sys

args = sys.argv[1:]
if args[:1] == ['-n']:
    args = args[2:]
state_path = Path(os.environ['FAKE_STATE'])
input_manifest = sys.stdin.read() if args[:3] == ['apply', '-f', '-'] else None
lock = state_path.with_suffix('.lock').open('w')
fcntl.flock(lock, fcntl.LOCK_EX)
state = json.loads(state_path.read_text()) if state_path.exists() else {'events': [], 'namespace': False, 'tls': False, 'mwc': False}

def save():
    state_path.write_text(json.dumps(state))

def fail(message):
    save()
    print(message, file=sys.stderr)
    sys.exit(1)

def record(event):
    state['events'].append(event)

if args[:2] == ['create', 'namespace']:
    record('namespace-render')
    print('apiVersion: v1\nkind: Namespace\nmetadata:\n  name: e2b')
elif 'create' in args and 'secret' in args:
    name = args[args.index('secret') + 2]
    record('secret-render:' + name)
    if os.environ.get('FAKE_FAIL') == 'tls' and name == 'e2b-webhook-tls':
        fail('injected TLS creation failure')
    print('apiVersion: v1\nkind: Secret\nmetadata:\n  name: ' + name)
elif args[:2] == ['delete', 'mutatingwebhookconfiguration']:
    record('unregister')
    state['mwc'] = False
elif args[:2] == ['apply', '-f']:
    manifest = input_manifest if args[2] == '-' else Path(args[2]).read_text()
    if 'kind: Namespace' in manifest:
        record('namespace-apply')
        state['namespace'] = True
    elif 'kind: Secret' in manifest:
        if not state['namespace']:
            fail('namespace e2b does not exist')
        name = re.search(r'  name: (\S+)', manifest).group(1)
        record('secret-apply:' + name)
        if name == 'e2b-webhook-tls':
            state['tls'] = True
    else:
        if not state['namespace'] or not state['tls']:
            fail('workloads applied before namespace/TLS')
        if 'kind: Deployment' in manifest:
            record('workloads-apply')
            state.setdefault('workload_manifests', []).append(manifest)
        if 'kind: MutatingWebhookConfiguration' in manifest:
            record('register')
            if 'ready' not in state['events']:
                fail('admission registered before rollout completed')
            bundles = re.findall(r'caBundle: "([^"\n]+)"', manifest)
            if len(bundles) != 2:
                fail('missing CA bundle')
            state['ca_bundles'] = bundles
            state['mwc'] = True
            if os.environ.get('FAKE_FAIL') == 'register':
                fail('injected partial registration failure')
elif args[:2] == ['rollout', 'status']:
    record('rollout')
    if os.environ.get('FAKE_FAIL') == 'rollout':
        fail('injected rollout timeout')
    record('ready')
else:
    fail('unexpected kubectl command: ' + repr(args))
save()
'''


def chart_digest(chart):
    return {str(path.relative_to(chart)): hashlib.sha256(path.read_bytes()).hexdigest()
            for path in chart.rglob('*') if path.is_file()}


@unittest.skipUnless(all(shutil.which(name) for name in ('helm', 'envsubst', 'openssl')),
                     'requires helm, envsubst and openssl')
class WebhookDeployTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix='issue72-test-')
        self.addCleanup(self.temp.cleanup)
        self.base = Path(self.temp.name)
        self.install = self.base / 'install'
        self.install.mkdir()
        for name in ('deploy.sh', 'common.sh', '.env'):
            shutil.copy2(ROOT / 'deploy' / name, self.install / name)
        # Match an RPM which installed deploy.sh without its execution bit.
        (self.install / 'deploy.sh').chmod(0o644)
        shutil.copytree(ROOT / 'helm', self.install / 'helm')
        (self.install / 'helm' / 'values.yaml').write_text('# packaged values; do not change\n')
        self.original_chart = chart_digest(self.install / 'helm')
        with (self.install / '.env').open('a') as env:
            env.write('\nexport ENABLE_WEBHOOK=true\nexport WEBHOOK_REQUIRE_API_POOL=false\n')
            env.write('export CUBE_API_URL=http://192.0.2.1:3000\n')
        (self.install / 'bin').mkdir()
        (self.install / 'bin' / 'e2b-webhook.Dockerfile').write_text('FROM scratch\n')
        commands = self.base / 'commands'
        commands.mkdir()
        (commands / 'kubectl').write_text(FAKE_KUBECTL.replace(
            '#!/usr/bin/env python3', '#!' + sys.executable, 1))
        (commands / 'docker').write_text('#!/bin/sh\nexit 0\n')
        # Isolate any /root/.e2b credentials. The script's API-key read uses python3.
        (commands / 'python3').write_text('#!/bin/sh\nexit 0\n')
        for path in commands.iterdir():
            path.chmod(0o755)
        self.tmp = self.base / 'tmp'
        self.tmp.mkdir()
        self.state_path = self.base / 'state.json'
        self.env = dict(os.environ, PATH=str(commands) + os.pathsep + os.environ['PATH'],
                        FAKE_STATE=str(self.state_path), TMPDIR=str(self.tmp))

    def run_deploy(self, failure=''):
        result = subprocess.run(['bash', str(self.install / 'deploy.sh'), 'deploy-webhook'],
                                cwd=self.install, env=dict(self.env, FAKE_FAIL=failure),
                                capture_output=True, text=True, timeout=30)
        state = json.loads(self.state_path.read_text()) if self.state_path.exists() else {}
        self.assertEqual(chart_digest(self.install / 'helm'), self.original_chart)
        self.assertEqual(list(self.tmp.iterdir()), [], 'temporary chart/TLS data leaked')
        self.assertFalse((self.install / 'rendered-e2b-webhook.yaml').exists())
        return result, state

    def test_first_install_prepares_namespace_and_tls_before_admission(self):
        result, state = self.run_deploy()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertTrue(state['mwc'])
        events = state['events']
        for before, after in [('namespace-apply', 'secret-apply:e2b-webhook-tls'),
                              ('secret-apply:e2b-webhook-tls', 'workloads-apply'),
                              ('ready', 'register')]:
            self.assertLess(events.index(before), events.index(after))
        self.assertEqual(state['ca_bundles'][0], state['ca_bundles'][1])
        cert = base64.b64decode(state['ca_bundles'][0])
        self.assertIn(b'BEGIN CERTIFICATE', cert)
        checked = subprocess.run(['openssl', 'x509', '-noout', '-ext', 'subjectAltName'],
                                 input=cert, capture_output=True)
        self.assertEqual(checked.returncode, 0)
        self.assertIn(b'DNS:e2b-webhook.e2b.svc', checked.stdout)
        manifests = state['workload_manifests']
        self.assertNotIn('MutatingWebhookConfiguration', manifests[0])
        self.assertIn('CUBE_API_URL', manifests[0])
        self.assertNotIn('nodeAffinity:', manifests[0])

    def test_rerun_changes_pod_checksum_and_keeps_packaged_chart(self):
        first, state = self.run_deploy()
        self.assertEqual(first.returncode, 0, first.stderr)
        second, state = self.run_deploy()
        self.assertEqual(second.returncode, 0, second.stderr)
        checksums = [re.search(r'checksum/webhook-tls: "([^\"]+)"', m).group(1)
                     for m in state['workload_manifests']]
        self.assertNotEqual(checksums[0], checksums[2])
        self.assertTrue(state['mwc'])

    def test_failures_remove_old_or_partially_applied_registration(self):
        for failure in ('tls', 'rollout', 'register'):
            with self.subTest(failure=failure):
                # Simulate the broken registration left by the old installer.
                self.state_path.write_text(json.dumps({'events': [], 'namespace': False,
                                                      'tls': False, 'mwc': True}))
                result, state = self.run_deploy(failure)
                self.assertNotEqual(result.returncode, 0)
                self.assertFalse(state['mwc'])
                self.assertEqual(state['events'][-1], 'unregister')
                self.assertIn('重跑', result.stdout)
                if failure != 'register':
                    self.assertNotIn('register', state['events'])

    def test_helm_rejects_admission_without_ca(self):
        # Render the full chart with its real env, replacing only this test's cluster CLI.
        chart = self.install / 'helm'
        for name in ('clickhouse.yaml', 'logs-collector.yaml', 'otel-collector.yaml', 'loki.yaml'):
            (chart / 'templates' / name).unlink()
        rendered = subprocess.run(
            ['bash', '-c', 'set -a; source "$1"; envsubst < "$2"', 'bash',
             str(self.install / '.env'), str(chart / 'values-template.yaml')],
            env=self.env, capture_output=True, text=True, check=True)
        (chart / 'values.yaml').write_text(rendered.stdout)
        result = subprocess.run(['helm', 'template', 'e2b-api', str(chart), '-n', 'e2b',
                                 '--set', 'apiEnabled=false',
                                 '--show-only', 'templates/e2b-webhook.yaml'],
                                capture_output=True, text=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('webhook.caBundle is required', result.stderr)

    def test_full_k8s_chart_receives_ca_before_helm_install(self):
        # Load functions without main; keep the real Helm renderer while replacing
        # cluster installation/waiting. This also covers the shared render path.
        with (self.install / '.env').open('a') as env:
            env.write('export ORCHESTRATOR_STATIC_NODES="node1=192.0.2.1"\n')
        library = self.install / 'deploy-library.sh'
        library.write_text((self.install / 'deploy.sh').read_text().rsplit('\nmain "$@"', 1)[0])
        manifest = self.base / 'helm-rendered.yaml'
        runner = r'''
source "$1"
DEPLOY_TYPE=k8s
load_env
install_helm_chart() {
    test -s "$DEPLOY_WORK_DIR/tls/tls.crt"
    helm template e2b-api "$HELM_CHART_DIR" -n e2b \
        --set-file "webhook.caBundle=$DEPLOY_WORK_DIR/ca-bundle" > "$FAKE_RENDERED"
}
wait_for_pods() { :; }
deploy_k8s
'''
        result = subprocess.run(['bash', '-c', runner, 'bash', str(library)],
                                env=dict(self.env, FAKE_RENDERED=str(manifest)),
                                capture_output=True, text=True, timeout=30)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        rendered = manifest.read_text()
        self.assertIn('kind: MutatingWebhookConfiguration', rendered)
        self.assertEqual(len(re.findall(r'caBundle: "[^"\n]+"', rendered)), 2)
        self.assertEqual(chart_digest(self.install / 'helm'), self.original_chart)
        self.assertEqual(list(self.tmp.iterdir()), [])

    def test_source_layout_with_chart_in_parent_directory(self):
        chart = self.install / 'helm'
        target = self.base / 'helm'
        chart.rename(target)
        try:
            result = subprocess.run(['bash', str(self.install / 'deploy.sh'), 'deploy-webhook'],
                                    env=self.env, capture_output=True, text=True, timeout=30)
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            self.assertEqual(chart_digest(target), self.original_chart)
            self.assertEqual(list(self.tmp.iterdir()), [])
        finally:
            target.rename(chart)

    def test_verify_tool_fallback_uses_same_safe_registration_order(self):
        deploy = self.install / 'deploy'
        deploy.mkdir()
        shutil.copy2(self.install / '.env', deploy / '.env')
        logs, work = self.base / 'logs', self.base / 'verify'
        logs.mkdir()
        work.mkdir()
        runner = r'''
REPO_ROOT="$2"
LOG_DIR="$3"
WV_TMP="$4"
source "$1"
WV_NAMESPACE=e2b
WV_SERVICE=e2b-webhook
WV_DEPLOYMENT=e2b-webhook
WV_TLS_SECRET=e2b-webhook-tls
WV_APIKEY_SECRET=e2b-api-key
WV_MWC=e2b-webhook
WV_IMAGE_TAG=regression
log_error() { echo "$*" >&2; }
webhook_registry_url() { echo '192.0.2.1:30443/e2b'; }
webhook_api_key() { :; }
if ! webhook_deploy_via_chart; then exit 1; fi
'''
        for failure in ('', 'rollout'):
            with self.subTest(failure=failure):
                self.state_path.write_text(json.dumps({'events': [], 'namespace': False,
                                                      'tls': False, 'mwc': True}))
                result = subprocess.run(
                    ['bash', '-c', runner, 'bash',
                     str(ROOT / 'e2b-webhook/webhook-verify/lib/webhook.sh'),
                     str(self.install), str(logs), str(work)],
                    env=dict(self.env, FAKE_FAIL=failure),
                    capture_output=True, text=True, timeout=30)
                state = json.loads(self.state_path.read_text())
                log_path = logs / 'deploy-webhook.log'
                log = log_path.read_text() if log_path.exists() else result.stdout + result.stderr
                if failure:
                    self.assertNotEqual(result.returncode, 0)
                    self.assertFalse(state['mwc'], log)
                else:
                    self.assertEqual(result.returncode, 0, result.stdout + result.stderr + log)
                    self.assertTrue(state['mwc'])
                    self.assertLess(state['events'].index('ready'), state['events'].index('register'))
                self.assertEqual(chart_digest(self.install / 'helm'), self.original_chart)


if __name__ == '__main__':
    unittest.main()
