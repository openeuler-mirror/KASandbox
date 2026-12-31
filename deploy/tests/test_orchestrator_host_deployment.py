"""Host-only orchestrator deployment contracts; never contacts a cluster or daemon.

Run: python3 -m unittest discover -s deploy/tests -v
Nomad rendering requires envsubst; Helm checks also require helm on PATH.
"""

import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile
import unittest


ROOT = Path(__file__).resolve().parents[2]


def _is_yaml_doc_marker(line, marker):
    return line == marker or (line.startswith(marker) and line[3:4] in (" ", "\t"))


def _split_yaml_documents(text):
    docs = []
    current = []
    for line in text.splitlines():
        if _is_yaml_doc_marker(line, "---"):
            if current:
                docs.append(current)
                current = []
            continue
        if _is_yaml_doc_marker(line, "..."):
            if current:
                docs.append(current)
                current = []
            continue
        current.append(line)
    if current:
        docs.append(current)
    return docs


def _parse_yaml_scalar(raw):
    text = raw.strip()
    if not text:
        return "", False
    if text[0] == '"':
        buf = []
        escaped = False
        for idx in range(1, len(text)):
            ch = text[idx]
            if escaped:
                buf.append(ch)
                escaped = False
            elif ch == "\\":
                escaped = True
            elif ch == '"':
                trailing = text[idx + 1:].strip()
                if not trailing or trailing.startswith("#"):
                    return "".join(buf), True
                break
            else:
                buf.append(ch)
    elif text[0] == "'":
        buf = []
        idx = 1
        while idx < len(text):
            if text[idx] == "'":
                if idx + 1 < len(text) and text[idx + 1] == "'":
                    buf.append("'")
                    idx += 2
                    continue
                trailing = text[idx + 1:].strip()
                if not trailing or trailing.startswith("#"):
                    return "".join(buf), True
                break
            buf.append(text[idx])
            idx += 1
    # Unquoted scalar: strip comment starting at '#' preceded by whitespace (or at start).
    if text.startswith("#"):
        return "", False
    for idx, ch in enumerate(text):
        if ch == "#" and idx > 0 and text[idx - 1] in (" ", "\t"):
            return text[:idx].rstrip(" \t"), False
    return text, False


def _extract_workload_sa_info(lines, *, allow_template_directives=False):
    kinds = []
    names = []
    sa_names = []
    stack = []
    block_scalar_indent = None

    for line in lines:
        stripped = line.strip()
        if not stripped or stripped.startswith("#"):
            continue
        if allow_template_directives and stripped.startswith("{{") and stripped.endswith("}}"):
            continue
        indent = len(line) - len(line.lstrip(" "))
        if block_scalar_indent is not None:
            if indent > block_scalar_indent:
                continue
            block_scalar_indent = None

        while stack and stack[-1][0] >= indent:
            stack.pop()

        content = line[indent:]
        if content == "-" or content.startswith(("- ", "-\t")):
            stack.append((indent, None))
            continue

        colon = -1
        for idx, ch in enumerate(content):
            if ch == ":" and (idx + 1 == len(content) or content[idx + 1] in (" ", "\t")):
                colon = idx
                break
        if colon <= 0:
            stack.append((indent, None))
            continue

        key = content[:colon].strip()
        val, is_quoted = _parse_yaml_scalar(content[colon + 1:])
        if all(entry is not None for _, entry in stack):
            path = tuple(entry for _, entry in stack) + (key,)
            if path == ("kind",):
                kinds.append(val)
            elif path == ("metadata", "name"):
                names.append(val)
            elif path == ("spec", "template", "spec", "serviceAccountName"):
                sa_names.append(val)

        if not is_quoted and val == "":
            stack.append((indent, key))
        elif not is_quoted and val[:1] in ("|", ">"):
            block_scalar_indent = indent

    return kinds, names, sa_names


def _find_api_deployments_sa_names(text, *, allow_template_directives=False):
    matches = []
    for doc_lines in _split_yaml_documents(text):
        kinds, names, sa_names = _extract_workload_sa_info(
            doc_lines, allow_template_directives=allow_template_directives,
        )
        if kinds == ["Deployment"] and names == ["api"]:
            matches.append(sa_names)
    return matches


class HostOrchestratorDeploymentTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.work = Path(self.temp.name)
        self.deploy = self.work / "deploy"
        self.deploy.mkdir()
        for path in (ROOT / "deploy").glob("*.sh"):
            shutil.copy2(path, self.deploy / path.name)
        shutil.copytree(ROOT / "deploy/nomad", self.deploy / "nomad")
        shutil.copytree(ROOT / "helm", self.deploy / "helm")
        self.bin = self.deploy / "bin"
        self.bin.mkdir()
        # Legacy e2b-infra RPMs can still carry the unsupported Dockerfile.
        for name in ("orchestrator", "api"):
            (self.bin / f"{name}.Dockerfile").write_text("FROM unused\n")
        self.commands = self.work / "commands"
        self.commands.touch()
        mocks = self.work / "mocks"
        mocks.mkdir()
        self.env = dict(os.environ, PATH=f"{mocks}:{os.environ['PATH']}",
                        COMMAND_LOG=str(self.commands))
        self.env.pop("ORCHESTRATOR_TYPE", None)
        for name in ("docker", "nomad"):
            mock = mocks / name
            mock.write_text(
                '#!/bin/bash\nprintf "%s %s\\n" "${0##*/}" "$*" >> "$COMMAND_LOG"\n'
                'if [[ "$1 $2" == "image inspect" ]]; then exit 1; fi\n'
            )
            mock.chmod(0o755)

    def configure_env(self, orchestrator_type=None, *, static_nodes="node1=192.0.2.1",
                      enable_api=True):
        config = (ROOT / "deploy/.env").read_text()
        config = re.sub(r"^export ORCHESTRATOR_TYPE=.*\n", "", config, flags=re.M)
        config += '\nexport ENABLE_POSTGRES=false ENABLE_REDIS=false ENABLE_EDGE=false\n'
        config += f'export ORCHESTRATOR_STATIC_NODES="{static_nodes}"\n'
        config += f'export ENABLE_API={str(enable_api).lower()}\n'
        if orchestrator_type is not None:
            config += f"export ORCHESTRATOR_TYPE={orchestrator_type}\n"
        (self.deploy / ".env").write_text(config)

    def stub_handlers(self, script, marker, functions):
        """Keep real argument parsing/validation while preventing host mutations."""
        path = self.deploy / script
        content = path.read_text()
        self.assertEqual(content.count(marker), 1)
        stubs = "\n".join(
            f'{name}() {{ printf "%s %s\\n" "{name}" "$*" >> "$COMMAND_LOG"; }}'
            for name in functions
        )
        path.write_text(content.replace(marker, stubs + "\n" + marker))

    def run_script(self, *args, check=True):
        result = subprocess.run(["bash", *map(str, args)], env=self.env,
                                capture_output=True, text=True, timeout=30)
        if check:
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        return result

    def render_chart(self):
        library = self.deploy / "deploy-functions.sh"
        library.write_text((self.deploy / "deploy.sh").read_text().rsplit('\nmain "$@"', 1)[0])
        chart = self.work / "rendered-helm"
        self.run_script("-c", '''
            source "$1"
            load_env
            prepare_k8s_deployment
            render_helm_values
            cp -a "$HELM_CHART_DIR" "$2"
        ''', "test", library, chart)
        return chart

    def deployed_api_image(self, mode):
        """Deploy with mocked docker/nomad and return the API image the scheduler would run."""
        if mode == "nomad":
            self.run_script(self.deploy / "deploy.sh", "--type", "nomad")
            rendered = (self.deploy / "rendered/api.hcl").read_text()
            return re.search(r'image +=\s*"192\.0\.2\.1:30443/\S+?/(api\S*)"', rendered).group(1)
        library = self.deploy / "deploy-functions.sh"
        library.write_text((self.deploy / "deploy.sh").read_text().rsplit('\nmain "$@"', 1)[0])
        result = self.run_script("-c", '''
            source "$1"
            load_env
            DOCKER_CMD=docker
            build_and_push_dockerfiles true ""
            prepare_k8s_deployment
            render_helm_values
            grep '^  api:' "$HELM_CHART_DIR/values.yaml"
        ''', "test", library)
        return re.findall(r'^  api: "(\S+)"$', result.stdout, re.M)[-1]

    def test_a_changed_binary_gets_a_new_image(self):
        # Nomad and Kubernetes replace a container only when its image reference
        # changes, so an upgrade of e2b-infra has to show in the tag.
        (self.bin / "api.Dockerfile").write_text("FROM unused\nCOPY api /api\nCOPY data ./data\n")
        (self.bin / "data").mkdir()
        (self.bin / "data/1.sql").write_text("one")
        for mode in ("nomad", "k8s"):
            with self.subTest(mode=mode):
                self.configure_env("systemd")
                config = self.deploy / ".env"
                config.write_text(re.sub(r"^export SERVER_IP=.*$", "export SERVER_IP=192.0.2.1",
                                         config.read_text(), flags=re.M))
                images = []
                for change in (lambda: (self.bin / "api").write_text("v1"),
                               lambda: None,
                               lambda: (self.bin / "api").write_text("v2"),
                               lambda: (self.bin / "data/1.sql").write_text("two " + mode)):
                    change()
                    self.commands.write_text("")
                    image = self.deployed_api_image(mode)
                    self.assertRegex(image, r"^api:[0-9a-f]{12}$")
                    log = self.commands.read_text()
                    self.assertRegex(log, rf"docker build .*/{image} -f api\.Dockerfile")
                    self.assertRegex(log, rf"docker push \S+/{image}\n")
                    images.append(image)
                self.assertEqual(images[0], images[1])
                self.assertEqual(len(set(images)), 3, images)

                # An image that .env names with a tag is the user's choice.
                with config.open("a") as env:
                    env.write("\nexport API_DOCKER_IMAGE=api:mine\n")
                self.assertEqual(self.deployed_api_image(mode), "api:mine")

    def test_supported_host_modes_and_rejected_container_modes(self):
        for mode, setting, expected in (
            ("k8s", "", "systemd"), ("k8s", "systemd", "systemd"),
            ("nomad", "", "nomad"), ("nomad", "nomad", "nomad"),
            ("nomad", "systemd", "systemd"),
            ("k8s", "k8s", None), ("nomad", "k8s", None),
            ("k8s", "nomad", None), ("nomad", "unknown", None),
        ):
            with self.subTest(mode=mode, setting=setting):
                result = self.run_script(
                    "-c", 'set -eu; source "$1"; ORCHESTRATOR_TYPE="$3"; '
                    'configure_orchestrator_type "$2"; printf "%s" "$ORCHESTRATOR_TYPE"',
                    "test", self.deploy / "common.sh", mode, setting, check=False)
                if expected:
                    self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                    self.assertEqual(result.stdout, expected)
                else:
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn("不支持", result.stdout)

    def test_no_legacy_orchestrator_image_build_or_push(self):
        for mode, setting in (("k8s", None), ("nomad", "systemd"), ("nomad", "nomad")):
            with self.subTest(mode=mode, setting=setting):
                self.configure_env(setting)
                self.commands.write_text("")
                if mode == "k8s":
                    self.run_script(self.deploy / "deploy.sh", "--type", mode, "--build-image", "")
                else:
                    # Exercise full Nomad deploy, including image push and Job submission.
                    self.run_script(self.deploy / "deploy.sh", "--type", mode)
                log = self.commands.read_text()
                self.assertIn("api.Dockerfile", log)
                self.assertNotIn("orchestrator", log)
                if mode == "nomad":
                    self.assertIn("docker push", log)
                    self.assertIn("rendered/api.hcl", log)
                    self.assertEqual("rendered/template-manager.hcl" in log, setting == "nomad")

    def test_removed_modes_fail_before_any_runtime_call(self):
        for mode, setting in (("k8s", "k8s"), ("nomad", "k8s"),
                              ("k8s", "nomad"), ("nomad", "unknown")):
            with self.subTest(mode=mode, setting=setting):
                self.configure_env(setting)
                result = self.run_script(self.deploy / "deploy.sh", "--type", mode,
                                         check=False)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("不支持", result.stdout)
                self.assertEqual(self.commands.read_text(), "")

    def test_removed_orchestrator_image_fails_before_any_runtime_call(self):
        for setting in (None, "systemd", "k8s"):
            with self.subTest(setting=setting):
                self.configure_env(setting)
                result = self.run_script(self.deploy / "deploy.sh", "--type", "k8s",
                                         "--build-image", "api,orchestrator", check=False)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("不支持构建 orchestrator 容器镜像", result.stdout)
                self.assertEqual(self.commands.read_text(), "")

    def test_install_and_worker_entries_reject_removed_mode(self):
        self.configure_env("k8s")
        self.env["E2B_ENV_FILE"] = str(self.deploy / ".env")
        for name, args in (("build.sh", ("--k8s", "node1", "--start")),
                           ("deploy-worker.sh", ("--env-file", str(self.deploy / ".env"), "worker1"))):
            with self.subTest(name=name):
                result = self.run_script(self.deploy / name, *args, check=False)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("不支持", result.stdout)
                self.assertEqual(self.commands.read_text(), "")

    def test_legacy_config_allows_cleanup_and_unrelated_build_actions(self):
        self.stub_handlers("build.sh", "# ===================== 执行逻辑阶段", (
            "set_container_runtime", "stop", "uninstall", "undeploy_component",
            "download_packages", "deploy_component",
            "nomad_job_stop", "nomad_job_delete", "nomad_job_list",
        ))
        for setting in ("k8s", "unknown"):
            self.configure_env(setting, static_nodes="")
            for args, handler in (
                (("--stop",), "stop"), (("--uninstall",), "uninstall"),
                (("--remove", "harbor"), "undeploy_component harbor"),
                (("--download", "harbor"), "download_packages harbor"),
                (("--deploy", "harbor"), "deploy_component harbor"),
                (("--nomad-job", "stop", "all"), "nomad_job_stop all"),
                (("--nomad-job", "delete", "api"), "nomad_job_delete api"),
                (("--nomad-job", "list"), "nomad_job_list"),
            ):
                with self.subTest(setting=setting, args=args):
                    self.commands.write_text("")
                    self.run_script(self.deploy / "build.sh", "--k8s", "node1", *args)
                    self.assertIn(handler, self.commands.read_text())

    def test_build_deployment_actions_still_reject_legacy_config(self):
        self.stub_handlers("build.sh", "# ===================== 执行逻辑阶段", (
            "set_container_runtime", "install", "install_client", "start",
            "deploy_component", "nomad_job_deploy", "nomad_job_start",
        ))
        self.configure_env("k8s")
        for args in (("--install",), ("--install-client",), ("--start",),
                     ("--deploy", "services"), ("--nomad-job", "deploy", "api"),
                     ("--nomad-job", "start", "all")):
            with self.subTest(args=args):
                result = self.run_script(self.deploy / "build.sh", "--k8s", "node1",
                                         *args, check=False)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("不支持", result.stdout)
                self.assertEqual(self.commands.read_text(), "")

    def test_empty_static_nodes_rejected_before_api_deploy(self):
        self.stub_handlers("deploy.sh", '\nmain "$@"', (
            "set_container_runtime", "check_k8s_helm", "build_and_push_dockerfiles", "push_prebuilt_images",
            "deploy_webhook", "init_database", "deploy_k8s", "deploy_nomad",
        ))
        for mode, setting, nodes, enable_api in (
            ("k8s", None, "", True), ("k8s", "systemd", " \t ", True),
            ("nomad", "systemd", "", True), ("nomad", "systemd", "", False),
        ):
            with self.subTest(mode=mode, setting=setting, nodes=nodes, enable_api=enable_api):
                self.configure_env(setting, static_nodes=nodes, enable_api=enable_api)
                result = self.run_script(self.deploy / "deploy.sh", "--type", mode, check=False)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("ORCHESTRATOR_STATIC_NODES", result.stdout)
                self.assertIn("node1=192.0.2.1", result.stdout)
                self.assertEqual(self.commands.read_text(), "")

    def test_empty_static_nodes_rejected_before_api_start(self):
        self.stub_handlers("build.sh", "# ===================== 执行逻辑阶段", (
            "set_container_runtime", "start", "deploy_component",
            "nomad_job_deploy", "nomad_job_start",
        ))
        for mode in ("k8s", "nomad"):
            self.configure_env("systemd", static_nodes="")
            for args in (("--start",), ("--deploy", "services"),
                         ("--nomad-job", "deploy", "api"), ("--nomad-job", "start")):
                with self.subTest(mode=mode, args=args):
                    mode_args = ("--k8s", "node1") if mode == "k8s" else ()
                    result = self.run_script(self.deploy / "build.sh", *mode_args,
                                             *args, check=False)
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn("ORCHESTRATOR_STATIC_NODES", result.stdout)
                    self.assertEqual(self.commands.read_text(), "")

    def test_empty_static_nodes_allowed_without_api_deployment(self):
        self.stub_handlers("deploy.sh", '\nmain "$@"', (
            "set_container_runtime", "check_k8s_helm", "build_and_push_dockerfiles", "push_prebuilt_images",
            "deploy_webhook", "init_database", "deploy_k8s", "deploy_nomad",
        ))
        for mode in ("k8s", "nomad"):
            for setting in (None, "systemd", "k8s", "unknown"):
                for args, handler in (
                    (("--build-image", "api"), "build_and_push_dockerfiles false api"),
                    (("createapikey",), "init_database"),
                    (("deploy-webhook",), "deploy_webhook"),
                ):
                    with self.subTest(mode=mode, setting=setting, args=args):
                        self.configure_env(setting, static_nodes="")
                        self.commands.write_text("")
                        self.run_script(self.deploy / "deploy.sh", "--type", mode, *args)
                        log = self.commands.read_text()
                        self.assertIn(handler, log)
                        self.assertNotIn("deploy_k8s", log)
                        self.assertNotIn("deploy_nomad", log)

        self.configure_env("systemd", static_nodes="", enable_api=False)
        self.commands.write_text("")
        self.run_script(self.deploy / "deploy.sh", "--type", "k8s")
        self.assertIn("deploy_k8s", self.commands.read_text())

    def test_empty_static_nodes_allowed_for_worker_install_and_external_api_start(self):
        self.stub_handlers("build.sh", "# ===================== 执行逻辑阶段", (
            "require_k8s_tools", "set_container_runtime", "install_client", "start",
        ))
        for args, enable_api, handler in (
            (("--install-client",), True, "install_client"),
            (("--start",), False, "start"),
        ):
            with self.subTest(args=args):
                self.configure_env(None, static_nodes="", enable_api=enable_api)
                self.commands.write_text("")
                self.run_script(self.deploy / "build.sh", "--k8s", "node1", *args)
                self.assertIn(handler, self.commands.read_text())

    def test_worker_warns_for_each_unregistered_node(self):
        self.env["E2B_ENV_FILE"] = str(self.deploy / ".env")
        self.stub_handlers("deploy-worker.sh", '\nmain "$@"', (
            "preflight_check", "prepare_ssh_keys", "deploy_node", "resolve_worker_endpoints",
        ))
        (self.deploy / "k8s-deploy.sh").write_text("#!/bin/bash\nexit 0\n")
        for nodes, missing in (
            ("", ("worker1", "worker2")),
            ("worker10=192.0.2.10", ("worker1", "worker2")),
            ("worker1=192.0.2.1,worker2=192.0.2.2", ()),
            (" other=192.0.2.3, worker1 = 192.0.2.1 ", ("worker2",)),
            ("worker1=", ("worker1", "worker2")),
        ):
            with self.subTest(nodes=nodes):
                self.configure_env("systemd", static_nodes=nodes)
                before = (self.deploy / ".env").read_bytes()
                self.commands.write_text("")
                result = self.run_script(self.deploy / "deploy-worker.sh", "--env-file",
                                         str(self.deploy / ".env"), "worker1", "worker2")
                for node in ("worker1", "worker2"):
                    self.assertIn(f"deploy_node {node}", self.commands.read_text())
                    self.assertEqual(f"{node} 未登记到 ORCHESTRATOR_STATIC_NODES" in result.stdout,
                                     node in missing, result.stdout)
                if missing:
                    self.assertIn("无法发现或调度", result.stdout)
                    self.assertIn(f"{missing[0]}=InternalIP", result.stdout)
                    self.assertIn("NODE_ID", result.stdout)
                    self.assertIn("./build.sh --deploy", result.stdout)
                self.assertEqual((self.deploy / ".env").read_bytes(), before)

    @unittest.skipUnless(shutil.which("helm") and shutil.which("envsubst"), "needs helm and envsubst")
    def test_standalone_webhook_renders_without_api_static_nodes(self):
        self.stub_handlers("deploy.sh", '\nmain "$@"', (
            "set_container_runtime", "build_and_push_dockerfiles",
        ))
        script = self.deploy / "deploy.sh"
        script.write_text(script.read_text().replace('\nmain "$@"', '''
setup_webhook_certificates() { printf 'test-ca' > "$DEPLOY_WORK_DIR/ca-bundle"; }
main "$@"
'''))
        values = self.deploy / "helm/values.yaml"
        original_values = "# packaged values; do not overwrite\n"
        values.write_text(original_values)
        applied = self.work / "applied-webhook.yaml"
        self.env["APPLIED_MANIFEST"] = str(applied)
        for name, body in (
            ("kubectl", 'printf "kubectl %s\\n" "$*" >> "$COMMAND_LOG"\n'
                        'if [ "${1:-}" = apply ]; then\n'
                        '    if [ "$3" = - ]; then cat >/dev/null;\n'
                        '    else cp "$3" "$APPLIED_MANIFEST"; fi\n'
                        'fi\n'),
            # The test must not read credentials from the host's /root/.e2b/config.json.
            ("python3", 'exit 0\n'),
        ):
            mock = self.work / "mocks" / name
            mock.write_text("#!/bin/bash\n" + body)
            mock.chmod(0o755)
        for setting in (None, "systemd", "k8s"):
            with self.subTest(setting=setting):
                self.configure_env(setting, static_nodes="", enable_api=True)
                with (self.deploy / ".env").open("a") as config:
                    config.write("export ENABLE_WEBHOOK=true\n")
                original_env = (self.deploy / ".env").read_bytes()
                self.commands.write_text("")
                self.run_script(self.deploy / "deploy.sh", "--type", "k8s", "deploy-webhook")
                manifest = applied.read_text()
                self.assertIn("kind: MutatingWebhookConfiguration", manifest)
                self.assertIn("name: e2b-webhook", manifest)
                self.assertNotIn("# Source: e2b/templates/api.yaml", manifest)
                self.assertIn("kubectl apply -f", self.commands.read_text())
                self.assertIn("kubectl rollout status deployment/e2b-webhook", self.commands.read_text())
                # This command-local override must not disable API for the next full deployment.
                self.assertEqual(values.read_text(), original_values)
                self.assertEqual((self.deploy / ".env").read_bytes(), original_env)

    def test_worker_distributes_systemd_files_without_container_mode(self):
        self.configure_env()
        self.env["E2B_ENV_FILE"] = str(self.deploy / ".env")
        library = self.deploy / "worker-functions.sh"
        library.write_text((self.deploy / "deploy-worker.sh").read_text().rsplit('\nmain "$@"', 1)[0])
        kubectl = self.work / "mocks/kubectl"
        kubectl.write_text('#!/bin/bash\nprintf "kubectl %s\\n" "$*" >> "$COMMAND_LOG"\n')
        kubectl.chmod(0o755)
        for path in (self.bin / "orchestrator-run.sh", self.deploy / "e2b-orchestrator.service"):
            path.touch()
        self.run_script("-c", '''
            source "$1"
            parse_args --env-file "$2/.env"
            load_worker_config
            resolve_worker_endpoints
            DEPLOY_DIR="$2"
            INFRA_SRC="$2"
            get_node_ip() { echo 192.0.2.2; }
            ssh() { return 0; }
            ssh_open() { :; }
            ssh_close() { :; }
            ssh_run() {
                printf 'ssh %s\\n' "$*" >> "$COMMAND_LOG"
                if [[ "$2" == *mktemp* ]]; then echo /tmp/e2b-worker.HOSTTEST; fi
            }
            scp_to() { printf 'scp %s\\n' "$*" >> "$COMMAND_LOG"; }
            configure_orchestrator_type k8s
            deploy_node worker1
        ''', "test", library, self.deploy)
        log = self.commands.read_text()
        self.assertIn("orchestrator-run.sh", log)
        self.assertIn("e2b-orchestrator.service", log)
        self.assertNotIn("label node", log)
        self.assertNotIn("IMAGE=", log)

    @unittest.skipUnless(shutil.which("helm") and shutil.which("envsubst"), "needs helm and envsubst")
    def test_chart_requires_static_nodes_only_when_api_enabled(self):
        self.configure_env("systemd")
        chart = self.render_chart()
        for nodes in (None, "", " \t "):
            with self.subTest(nodes=nodes):
                # JSON is valid YAML and preserves null, empty, and whitespace values.
                override = self.work / "override.yaml"
                override.write_text(json.dumps({"orchestratorStaticNodes": nodes}))
                command = ["helm", "template", "e2b", str(chart),
                           "--namespace", "e2b", "-f", str(override)]
                result = subprocess.run(command, capture_output=True, text=True, timeout=30)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("ORCHESTRATOR_STATIC_NODES", result.stderr)
                self.assertIn("node1=192.0.2.1", result.stderr)
                result = subprocess.run(command + ["--set", "apiEnabled=false"],
                                        capture_output=True, text=True, timeout=30)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertNotIn("# Source: e2b/templates/api.yaml", result.stdout)

    @unittest.skipUnless(shutil.which("helm") and shutil.which("envsubst"), "needs helm and envsubst")
    def test_chart_renders_only_host_discovery_even_with_legacy_override(self):
        self.configure_env("systemd")
        # Simulate files left behind by a previous RPM; rendering must discard them.
        for name in ("orchestrator", "template-manager", "rbac-orchestrator"):
            (self.deploy / f"helm/templates/{name}.yaml").write_text("obsolete template\n")
        source_chart = self.deploy / "helm"
        original_chart = {path.relative_to(source_chart): path.read_bytes()
                          for path in source_chart.rglob("*") if path.is_file()}
        chart = self.render_chart()
        self.assertEqual({path.relative_to(source_chart): path.read_bytes()
                          for path in source_chart.rglob("*") if path.is_file()}, original_chart)
        lint = subprocess.run(["helm", "lint", str(chart)],
                              capture_output=True, text=True, timeout=30)
        self.assertEqual(lint.returncode, 0, lint.stdout + lint.stderr)
        for overrides in ((), ("--set", "orchestratorType=k8s"),
                          ("--set", "redisEnabled=false,postgresEnabled=false,edgeEnabled=false")):
            with self.subTest(overrides=overrides):
                result = subprocess.run(
                    ["helm", "template", "e2b", str(chart), "--namespace", "e2b",
                     *overrides], capture_output=True, text=True, timeout=30)
                self.assertEqual(result.returncode, 0, result.stderr)
                manifest = result.stdout
                self.assertNotIn("kind: DaemonSet", manifest)
                self.assertNotIn("template-manager", manifest)
                self.assertNotIn("e2b-orchestrator", manifest)
                self.assertNotIn("rbac-orchestrator", manifest)
                self.assertNotIn("SERVICE_DISCOVERY_ORCHESTRATOR", manifest)
                self.assertNotIn("K8S_ORCHESTRATOR", manifest)
                types = re.findall(r'name: ORCHESTRATOR_TYPE\s+value: "([^\"]+)"', manifest)
                self.assertTrue(types)
                self.assertEqual(set(types), {"systemd"})
                self.assertIn('value: "node1=192.0.2.1"', manifest)

    def test_api_template_explicitly_sets_default_service_account(self):
        template = (ROOT / "helm/templates/api.yaml").read_text()
        self.assertNotIn("e2b-orchestrator", template)
        self.assertNotIn("rbac-orchestrator", template)
        matches = _find_api_deployments_sa_names(template, allow_template_directives=True)
        self.assertEqual(matches, [["default"]], template)

    @unittest.skipUnless(shutil.which("helm") and shutil.which("envsubst"), "needs helm and envsubst")
    def test_api_deployment_renders_default_service_account(self):
        self.configure_env("systemd")
        chart = self.render_chart()
        for overrides in (
            (),
            ("--set", "redisEnabled=true,postgresEnabled=true,edgeEnabled=true"),
            (
                "--set",
                "redisEnabled=true,postgresEnabled=true,edgeEnabled=true,"
                "webhook.enabled=true,webhook.registerAdmission=true,webhook.caBundle=dGVzdA==",
            ),
        ):
            with self.subTest(overrides=overrides):
                result = subprocess.run(
                    ["helm", "template", "e2b", str(chart), "--namespace", "e2b", *overrides],
                    capture_output=True, text=True, timeout=30,
                )
                self.assertEqual(result.returncode, 0, result.stderr)
                manifest = result.stdout
                self.assertNotIn("e2b-orchestrator", manifest)
                self.assertNotIn("rbac-orchestrator", manifest)
                matches = _find_api_deployments_sa_names(manifest)
                self.assertEqual(matches, [["default"]], manifest)


if __name__ == "__main__":
    unittest.main()
