#!/usr/bin/env python3
"""Isolated regression tests for database initialization after kubelet restarts.

Run with: python3 -m unittest discover -s tests -p test_k8s_database_init.py -v
No cluster, services, or real credentials are accessed.
"""

import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest


REPO_ROOT = Path(__file__).resolve().parents[1]
MOCK_KUBECTL = r'''#!/usr/bin/env python3
import json
import os
from pathlib import Path
import sys

config = json.loads(Path(os.environ["TEST_CONFIG"]).read_text())
state_file = Path(os.environ["TEST_STATE"])
state = json.loads(state_file.read_text()) if state_file.exists() else {}
args = sys.argv[1:]
if args[0].startswith("--request-timeout="):
    args = args[1:]

def finish(kind, output="", error="", code=0, **details):
    state_file.write_text(json.dumps(state))
    with open(os.environ["TEST_TRACE"], "a") as trace:
        trace.write(json.dumps(dict(kind=kind, args=args, **details)) + "\n")
    sys.stdout.write(output)
    sys.stderr.write(error)
    sys.exit(code)

if args[0] == "get":
    if "-l" not in args:
        finish("pod_status", "postgres-old 1/1 Running 0 1d\napi-old 1/1 Running 0 1d\n")
    role = args[args.index("-l") + 1].split("=")[1]
    assert "--field-selector=status.phase=Running" in args
    assert "deletionTimestamp" in args[args.index("-o") + 1]
    count = state[role + "_get"] = state.get(role + "_get", 0) + 1
    if config.get("get_forbidden"):
        finish("get", error="Error from server (Forbidden): pods is forbidden\n", code=1, role=role)
    if count <= config.get(role + "_empty_lists", 0):
        finish("get", role=role)
    if config.get(role + "_replace") and count > 1:
        rows = role + "-old\t2026-12-02T00:00:00Z\n" + role + "-new\t\n"
    else:
        rows = role + "-terminating\t2026-12-02T00:00:00Z\n" + role + "-old\t\n"
    finish("get", rows, role=role)

if args[0] == "cp":
    assert args[args.index("-c") + 1] == "api"
    assert state.get("api_ready"), "copy attempted before API exec became available"
    finish("copy")

assert args[0] == "exec", args
role = args[args.index("-c") + 1]
pod = args[args.index("-n") + 2]
command = args[args.index("--") + 1:]
if command[0] == "pg_isready" or command == ["/bin/sh", "-c", ":"]:
    assert role == ("postgres" if command[0] == "pg_isready" else "api")
    attempt = state[role + "_probe"] = state.get(role + "_probe", 0) + 1
    if config.get(role + "_forbidden"):
        finish("probe", error="Error from server (Forbidden): pods/exec is forbidden\n",
               code=1, role=role, pod=pod, ready=False)
    if config.get(role + "_never_ready") or attempt <= config.get(role + "_failures", 0):
        finish("probe", error="error: unable to upgrade connection: pod does not exist\n",
               code=1, role=role, pod=pod, ready=False)
    state[role + "_ready"] = True
    if role == "api":
        # The API container starts only after its db-migrator init container succeeds.
        state["teams_table_exists"] = "t"
    finish("probe", role=role, pod=pod, ready=True)

if command[0] == "psql":
    assert role == "postgres" and state.get("postgres_ready"), "SQL attempted before readiness"
    query = command[command.index("-c") + 1]
    if "pg_database" in query:
        kind, output = "database_lookup", config.get("database_result", "t")
    elif query.startswith("CREATE DATABASE"):
        state["teams_table_exists"] = "f"
        kind, output = "database_create", ""
    elif "to_regclass" in query:
        kind = "schema_lookup"
        output = state.get("teams_table_exists", config.get("schema_result", "t"))
    elif "SELECT EXISTS" in query:
        kind, output = "team_lookup", config.get("team_result", "f")
        if state.get("teams_table_exists", config.get("schema_result", "t")) == "f":
            finish(kind, error='ERROR: relation "public.teams" does not exist\n', code=1, pod=pod)
    else:
        kind, output = "tiers", ""
    if config.get("sql_error") == kind:
        finish(kind, error="psql: simulated SQL/connection failure\n", code=1, pod=pod)
    finish(kind, output + "\n", pod=pod)

assert role == "api" and state.get("api_ready")
if command[0] == "chmod":
    finish("chmod", pod=pod)
assert command[0] == "bash" and "/tmp/seed-db" in command[-1], command
assert state.get("teams_table_exists") == "t", "seed attempted before API migrations"
if config.get("seed_error"):
    finish("seed", error="seed-db: simulated failure\n", code=1, pod=pod)
finish("seed", "Team ID: test-team\nTeam API Key: test-key\n", pod=pod)
'''


class K8sDatabaseInitTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="k8s-db-init-")
        self.addCleanup(self.temp.cleanup)
        self.work = Path(self.temp.name)
        self.bin = self.work / "bin"
        self.bin.mkdir()
        kubectl = self.bin / "kubectl"
        kubectl.write_text(MOCK_KUBECTL)
        kubectl.chmod(0o755)
        shutil.copyfile(REPO_ROOT / "deploy/common.sh", self.work / "common.sh")
        source = (REPO_ROOT / "deploy/deploy.sh").read_text()
        # Source the real functions without running main; relocate only local output paths.
        source = source[:source.rindex('\nmain "$@"')]
        source = source.replace("/root/.e2b", str(self.work / "credentials"))
        (self.work / "functions.sh").write_text(source)

    def run_case(self, config=None, body="init_database_k8s", sleep_step=1):
        for name in ("state.json", "trace.jsonl"):
            (self.work / name).unlink(missing_ok=True)
        (self.work / "config.json").write_text(json.dumps(config or {}))
        env = dict(os.environ, PATH=str(self.bin) + os.pathsep + os.environ["PATH"],
                   TEST_CONFIG=str(self.work / "config.json"),
                   TEST_STATE=str(self.work / "state.json"),
                   TEST_TRACE=str(self.work / "trace.jsonl"),
                   TEST_FUNCTIONS=str(self.work / "functions.sh"),
                   TEST_SLEEP_STEP=str(sleep_step))
        # Advance Bash's clock instead of waiting, so timeout paths stay deterministic.
        harness = '''source "$TEST_FUNCTIONS"
sleep() { SECONDS=$((SECONDS + TEST_SLEEP_STEP)); }
''' + body + '\nprintf "AFTER_INIT\\n"\n'
        result = subprocess.run(["bash", "-c", harness], cwd=self.work, env=env,
                                text=True, capture_output=True, timeout=15)
        trace = self.work / "trace.jsonl"
        calls = [json.loads(line) for line in trace.read_text().splitlines()] if trace.exists() else []
        return result, calls

    def assert_success(self, result):
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn("AFTER_INIT", result.stdout)

    def test_ready_status_does_not_bypass_exec_recovery(self):
        result, calls = self.run_case({"postgres_failures": 2, "api_failures": 2},
                                      body="wait_for_pods\ninit_database_k8s")
        self.assert_success(result)
        self.assertIn("all pods are running", result.stdout)
        for role in ("postgres", "api"):
            probes = [call for call in calls if call["kind"] == "probe" and call["role"] == role]
            self.assertEqual([call["ready"] for call in probes], [False, False, True])
        kinds = [call["kind"] for call in calls]
        self.assertEqual(kinds.count("seed"), 1)
        self.assertEqual(kinds.count("tiers"), 3)
        credentials = json.loads((self.work / "credentials/config.json").read_text())
        self.assertEqual(credentials["teamApiKey"], "test-key")

    def test_reselects_pod_and_excludes_terminating_pods(self):
        result, calls = self.run_case({"postgres_replace": True, "postgres_failures": 1,
                                      "team_result": "t"})
        self.assert_success(result)
        probes = [call["pod"] for call in calls if call["kind"] == "probe"]
        self.assertEqual(probes, ["postgres-old", "postgres-new"])
        sql = [call for call in calls if call["kind"] in ("database_lookup", "schema_lookup", "team_lookup")]
        self.assertTrue(all(call["pod"] == "postgres-new" for call in sql))

    def test_waits_for_pod_to_appear(self):
        result, calls = self.run_case({"postgres_empty_lists": 2, "team_result": "t"})
        self.assert_success(result)
        self.assertEqual(len([call for call in calls if call["kind"] == "get"]), 3)

    def test_timeout_reports_cause_and_prevents_writes(self):
        for role in ("postgres", "api"):
            with self.subTest(role=role):
                result, calls = self.run_case({role + "_never_ready": True}, sleep_step=150)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("Timed out", result.stderr)
                self.assertIn("pod does not exist", result.stderr)
                self.assertNotIn("AFTER_INIT", result.stdout)
                kinds = [call["kind"] for call in calls]
                self.assertNotIn("copy", kinds)
                self.assertNotIn("seed", kinds)
                if role == "postgres":
                    self.assertNotIn("database_lookup", kinds)

    def test_permission_failure_is_not_retried(self):
        for failure in ("get_forbidden", "postgres_forbidden"):
            with self.subTest(failure=failure):
                result, calls = self.run_case({failure: True})
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("Forbidden", result.stderr)
                self.assertNotIn("Timed out", result.stderr)
                self.assertEqual(len([call for call in calls if call["kind"] == "get"]), 1)
                self.assertFalse(any(call["kind"] == "database_lookup" for call in calls))

    def test_existing_database_and_team_skip_seed_and_return(self):
        result, calls = self.run_case({"team_result": "t"},
                                      body='before="$SCRIPT_DIR"\ninit_database_k8s\n'
                                           'test "$SCRIPT_DIR" = "$before"')
        self.assert_success(result)
        kinds = [call["kind"] for call in calls]
        self.assertNotIn("database_create", kinds)
        self.assertNotIn("copy", kinds)

    def test_missing_database_is_created_once(self):
        result, calls = self.run_case({"database_result": "f"})
        self.assert_success(result)
        kinds = [call["kind"] for call in calls]
        self.assertEqual(kinds.count("database_create"), 1)
        self.assertLess(kinds.index("database_create"), kinds.index("schema_lookup"))
        self.assertNotIn("team_lookup", kinds)
        self.assertEqual(kinds.count("seed"), 1)

    def test_missing_teams_table_continues_after_api_migrations(self):
        result, calls = self.run_case({"schema_result": "f", "api_failures": 2})
        self.assert_success(result)
        self.assertIn("schema is not initialized", result.stdout)
        kinds = [call["kind"] for call in calls]
        self.assertNotIn("database_create", kinds)
        self.assertNotIn("team_lookup", kinds)
        self.assertEqual(kinds.count("seed"), 1)
        api_ready = next(i for i, call in enumerate(calls)
                         if call["kind"] == "probe" and call["role"] == "api" and call["ready"])
        self.assertLess(api_ready, kinds.index("seed"))

    def test_existing_schema_without_team_runs_seed_once(self):
        result, calls = self.run_case({"schema_result": "t", "team_result": "f"})
        self.assert_success(result)
        kinds = [call["kind"] for call in calls]
        self.assertLess(kinds.index("schema_lookup"), kinds.index("team_lookup"))
        self.assertEqual(kinds.count("seed"), 1)

    def test_sql_errors_stop_initialization(self):
        for operation in ("database_lookup", "database_create", "schema_lookup", "team_lookup"):
            with self.subTest(operation=operation):
                result, calls = self.run_case({"database_result": "f" if operation == "database_create" else "t",
                                              "sql_error": operation})
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("simulated SQL/connection failure", result.stderr)
                kinds = [call["kind"] for call in calls]
                self.assertNotIn("copy", kinds)
                self.assertNotIn("seed", kinds)

    def test_unexpected_query_output_does_not_seed(self):
        for field in ("database_result", "schema_result", "team_result"):
            with self.subTest(field=field):
                result, calls = self.run_case({field: ""})
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("Unexpected", result.stderr)
                self.assertFalse(any(call["kind"] == "seed" for call in calls))

    def test_failed_seed_is_not_retried(self):
        result, calls = self.run_case({"seed_error": True})
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("simulated failure", result.stdout)
        self.assertEqual(len([call for call in calls if call["kind"] == "seed"]), 1)

    def test_disabled_components_skip_database_probes(self):
        for api, postgres in (("false", "true"), ("true", "false")):
            with self.subTest(api=api, postgres=postgres):
                body = (f'DEPLOY_TYPE=k8s\nENABLE_API={api}\nENABLE_POSTGRES={postgres}\n'
                        'init_database')
                result, calls = self.run_case(body=body)
                self.assert_success(result)
                self.assertEqual(calls, [])


if __name__ == "__main__":
    unittest.main()
