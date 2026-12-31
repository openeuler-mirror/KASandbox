"""The orchestrator performance switches listed in deploy/.env reach the orchestrator in both host modes.

systemd: orchestrator-run.sh sources .env, so a switch only has to be listed there.
Nomad raw_exec: a switch also needs a line in the env block of nomad/template-manager.hcl and a place in
the envsubst list of deploy.sh; these tests keep the three lists the same and render the template.

Run: python3 -m unittest discover -s deploy/tests -v
The rendering test requires envsubst.
"""

from pathlib import Path
import json
import os
import re
import shutil
import subprocess
import tempfile
import unittest


ROOT = Path(__file__).resolve().parents[2]
SECTION = "# --- Orchestrator performance switches"


def listed_switches():
    text = (ROOT / "deploy/.env").read_text()
    start = text.index(SECTION)
    block = text[start:text.index("\n\n", start)]
    return re.findall(r"(?m)^export ([A-Z0-9_]+)=", block)


class OrchestratorSwitchDeploymentTests(unittest.TestCase):
    def test_env_turns_the_recommended_switches_on_and_leaves_the_others_at_their_default(self):
        names = listed_switches()
        self.assertEqual(10, len(names))
        self.assertEqual(len(names), len(set(names)))
        text = (ROOT / "deploy/.env").read_text()
        names.remove("E2B_FF_OVERRIDES")
        for name in names:
            value = re.search(rf"(?m)^export {name}=(\S*)", text).group(1)
            if name in ("E2B_SLOT_DISABLE_IPV6", "E2B_CACHE_META_SKIP_FSYNC", "E2B_FS_STORE_LINK"):
                self.assertEqual("true", value, name)
            else:
                self.assertIn(value, ("false", "", "''"), f"{name} is not at its default")

    def test_env_turns_the_recommended_flags_on(self):
        out = subprocess.run(["bash", "-c", f"set -eu; . {ROOT}/deploy/.env > /dev/null; printf %s \"$E2B_FF_OVERRIDES\""],
                             check=True, capture_output=True, text=True).stdout
        flags = json.loads(out)
        for name in ("defer-rootfs-export", "use-memfd", "memfd-background-copy", "memfd-export-skip-unchanged",
                     "pause-resume-prefetch-harvest", "pause-resume-prefetch-consume"):
            self.assertIs(flags[name], True, name)
        self.assertEqual("both", flags["resume-prefetch-source"])

    def test_nomad_template_and_envsubst_list_carry_every_switch(self):
        hcl = (ROOT / "deploy/nomad/template-manager.hcl").read_text()
        script = (ROOT / "deploy/deploy.sh").read_text()
        env_vars = re.search(r"local env_vars='(.*?)'", script, re.S).group(1).split()
        for name in listed_switches():
            source = "E2B_FF_OVERRIDES_HCL" if name == "E2B_FF_OVERRIDES" else name
            self.assertRegex(hcl, rf'(?m)^\s+{name}\s+= "\${{{source}}}"$', f"{name} is not in the template")
            self.assertIn(f"${source}", env_vars, f"{source} is not substituted by deploy.sh")

    def test_api_gogc_reaches_the_api_in_nomad_and_k8s(self):
        env_text = (ROOT / "deploy/.env").read_text()
        self.assertRegex(env_text, r"(?m)^export API_GOGC=100$")
        script = (ROOT / "deploy/deploy.sh").read_text()
        env_vars = re.search(r"local env_vars='(.*?)'", script, re.S).group(1).split()
        self.assertIn("$API_GOGC", env_vars)
        self.assertRegex((ROOT / "deploy/nomad/api.hcl").read_text(), r'(?m)^\s+GOGC\s+= "\$\{API_GOGC\}"$')
        self.assertIn('apiGogc: "${API_GOGC}"', (ROOT / "helm/values-template.yaml").read_text())
        self.assertRegex((ROOT / "helm/templates/api.yaml").read_text(),
                         r'- name: GOGC\n\s+value: "\{\{ \.Values\.apiGogc \}\}"')

    @unittest.skipUnless(shutil.which("envsubst"), "envsubst is not installed")
    def test_rendered_template_carries_values(self):
        with tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp)
            shutil.copytree(ROOT / "deploy/nomad", work / "nomad")
            script = (ROOT / "deploy/deploy.sh").read_text()
            render = re.search(r"(?ms)^render_hcl_files\(\) \{.*?^\}", script).group(0)
            env = dict(os.environ, SCRIPT_DIR=str(work), E2B_INPLACE_CHECKPOINT="true", FC_PREGROW_STACK_KB="0",
                       E2B_FF_OVERRIDES='{"use-memfd":true,"x":"a\\b"}', API_GOGC="100",
                       E2B_BUILD_KERNEL_CMDLINE_ARGS="initcall_blacklist=wg_mod_init")
            env.pop("E2B_UFFD_PREFETCH_COPIERS", None)
            subprocess.run(["bash", "-c", "set -eu; info() { :; }\n" + render + "\nrender_hcl_files"],
                           env=env, check=True)
            out = (work / "rendered/template-manager.hcl").read_text()
            api = (work / "rendered/api.hcl").read_text()
        self.assertRegex(api, r'(?m)^\s+GOGC\s+= "100"$')
        self.assertRegex(out, r'(?m)^\s+E2B_BUILD_KERNEL_CMDLINE_ARGS\s+= "initcall_blacklist=wg_mod_init"$')
        self.assertRegex(out, r'(?m)^\s+E2B_INPLACE_CHECKPOINT\s+= "true"$')
        self.assertRegex(out, r'(?m)^\s+FC_PREGROW_STACK_KB\s+= "0"$')
        self.assertRegex(out, r'(?m)^\s+E2B_UFFD_PREFETCH_COPIERS\s+= ""$')
        # The JSON {"use-memfd":true,"x":"a\b"} as an HCL string: quotes and the backslash escaped.
        self.assertIn(r'E2B_FF_OVERRIDES                 = "{\"use-memfd\":true,\"x\":\"a\\b\"}"', out)
        self.assertNotRegex(out, r"\$\{(E2B_|FC_PREGROW|MAX_STARTING)")


if __name__ == "__main__":
    unittest.main()
