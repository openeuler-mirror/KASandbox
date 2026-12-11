"""Database initialization tests with isolated container/Kubernetes commands."""

import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import time
import unittest


DEPLOY = Path(__file__).resolve().parents[1]

MOCK_COMMAND = r'''#!/usr/bin/env python3
import json
import os
from pathlib import Path
import sys
import time

args = sys.argv[1:]
name = Path(sys.argv[0]).name
kind = "other"
if name == "seed-db" or ("bash" in args and any("/tmp/seed-db" in arg for arg in args)):
    kind = "seed"
elif "psql" in args:
    query = args[args.index("-c") + 1]
    if "to_regclass" in query:
        kind = "probe"
    elif "DISTINCT ON (version_id)" in query:
        kind = "migrations"
    elif "SELECT EXISTS" in query:
        kind = "team"
    else:
        kind = "sql"
with open(os.environ["COMMAND_LOG"], "a") as log:
    log.write(json.dumps({"kind": kind, "command": name, "args": args}) + "\n")

if name == "kubectl" and args[:2] == ["get", "pod"]:
    print("postgres-test" if "app=postgres" in args else "api-test")
elif kind == "seed":
    print("Team ID: test-team\nTeam API Key: test-key\nDatabase seeded.")
elif kind in ("probe", "migrations", "team"):
    state_file = Path(os.environ["MOCK_STATE"])
    state = json.loads(state_file.read_text()) if state_file.exists() else {}
    index = state.get(kind, 0)
    state[kind] = index + 1
    state_file.write_text(json.dumps(state))
    responses = json.loads(os.environ["MOCK_RESPONSES"]).get(kind, ["t"])
    response = responses[min(index, len(responses) - 1)]
    if isinstance(response, str):
        print(response)
    else:
        time.sleep(response.get("delay", 0))
        print(response.get("stdout", ""))
        print(response.get("stderr", ""), file=sys.stderr)
        sys.exit(response.get("code", 0))
'''


class DatabaseInitializationTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory(prefix="issue116-")
        self.addCleanup(temp.cleanup)
        self.work = Path(temp.name)
        self.bin = self.work / "bin"
        self.bin.mkdir()
        self.migrations = self.bin / "migrations"
        self.migrations.mkdir()
        for version in (20000101000000, 20260121175429):
            (self.migrations / f"{version}_test.sql").write_text("-- fixture\n")
        self.config = self.work / "e2b"
        self.config.mkdir()
        self.credentials = self.config / "config.json"
        self.credentials.write_text('{"existing": true}')
        self.commands = self.work / "commands.jsonl"
        self.state = self.work / "state.json"
        for name in ("docker", "nerdctl", "kubectl", "seed-db"):
            path = self.bin / name
            path.write_text(MOCK_COMMAND)
            path.chmod(0o755)
        shutil.copy2(DEPLOY / "common.sh", self.work / "common.sh")
        script = (DEPLOY / "deploy.sh").read_text()
        self.assertTrue(script.endswith('main "$@"\n'))
        # Use the real functions, with all output and commands confined to temp.
        script = script.removesuffix('main "$@"\n')
        script = script.replace("/root/.e2b", str(self.config))
        script = script.replace("/opt/e2b-infra/bin/seed-db", str(self.bin / "seed-db"))
        script = script.replace("wait_for_database_migrations 180", 'wait_for_database_migrations "$TEST_WAIT_SECONDS"')
        script += '''
sleep() { command sleep 0.01; }
DB_MODE="$TEST_DB_MODE"
ENABLE_POSTGRES="$TEST_ENABLE_POSTGRES"
DOCKER_CMD="$TEST_RUNTIME"
POSTGRES_CONNECTION_STRING="postgresql://unused"
init_database
'''
        self.script = self.work / "deploy.sh"
        self.script.write_text(script)

    def run_init(self, responses=None, mode="container", runtime="docker", enabled=True, wait_seconds=3):
        self.commands.write_text("")
        self.state.unlink(missing_ok=True)
        env = dict(os.environ, PATH=f"{self.bin}:{os.environ['PATH']}",
                   COMMAND_LOG=str(self.commands), MOCK_STATE=str(self.state),
                   MOCK_RESPONSES=json.dumps(responses or {}), TEST_DB_MODE=mode,
                   TEST_RUNTIME=runtime, TEST_ENABLE_POSTGRES=str(enabled).lower(),
                   TEST_WAIT_SECONDS=str(wait_seconds))
        return subprocess.run(["bash", str(self.script)], env=env,
                              capture_output=True, text=True, timeout=8)

    def events(self):
        return [json.loads(line) for line in self.commands.read_text().splitlines()]

    def assert_no_seed(self, result):
        self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertNotIn("seed", [event["kind"] for event in self.events()])
        self.assertEqual(json.loads(self.credentials.read_text()), {"existing": True})

    def test_fresh_database_waits_for_schema_before_seed(self):
        for mode, runtime in (("container", "docker"), ("container", "nerdctl"), ("k8s", "docker")):
            with self.subTest(mode=mode, runtime=runtime):
                result = self.run_init({"probe": ["f", "t"], "team": ["f"]}, mode, runtime)
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                kinds = [event["kind"] for event in self.events() if event["kind"] not in ("other", "sql")]
                self.assertEqual(kinds[:5], ["probe", "probe", "migrations", "team", "seed"])
                self.assertEqual(kinds.count("seed"), 1)
                self.assertEqual(json.loads(self.credentials.read_text())["teamApiKey"], "test-key")

    def test_existing_teams_table_does_not_bypass_incomplete_migrations(self):
        for mode in ("container", "k8s"):
            with self.subTest(mode=mode):
                result = self.run_init({"migrations": ["f", "t"], "team": ["f"]}, mode)
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                kinds = [event["kind"] for event in self.events() if event["kind"] not in ("other", "sql")]
                self.assertEqual(kinds[:6], ["probe", "migrations", "probe", "migrations", "team", "seed"])

    def test_existing_team_skips_seed(self):
        for mode in ("container", "k8s"):
            with self.subTest(mode=mode):
                result = self.run_init(mode=mode)
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertNotIn("seed", [event["kind"] for event in self.events()])
                self.assertEqual(json.loads(self.credentials.read_text()), {"existing": True})

    def test_missing_schema_or_incomplete_migration_times_out_before_seed(self):
        for mode in ("container", "k8s"):
            for responses in ({"probe": ["f"]}, {"migrations": ["f"]}):
                with self.subTest(mode=mode, responses=responses):
                    result = self.run_init(responses, mode, wait_seconds=1)
                    self.assert_no_seed(result)
                    self.assertIn("迁移超时", result.stdout)
                    self.assertIn("最后一次数据库检查", result.stderr)
                    self.assertNotIn("team", [event["kind"] for event in self.events()])

    def test_connection_and_migration_query_errors_preserve_diagnostics(self):
        for kind in ("probe", "migrations"):
            with self.subTest(kind=kind):
                result = self.run_init({kind: [{"code": 2, "stderr": "connection refused: test database"}]}, wait_seconds=1)
                self.assert_no_seed(result)
                self.assertIn("connection refused: test database", result.stderr)
                self.assertIn("迁移超时", result.stdout)

    def test_temporary_connection_error_is_retried(self):
        result = self.run_init({"probe": [{"code": 2, "stderr": "starting up"}, "t"]})
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual([event["kind"] for event in self.events()].count("probe"), 2)

    def test_query_failure_after_readiness_does_not_run_seed(self):
        for mode in ("container", "k8s"):
            with self.subTest(mode=mode):
                result = self.run_init({"team": [{"code": 1, "stderr": "permission denied for table teams"}]}, mode)
                self.assert_no_seed(result)
                self.assertIn("permission denied for table teams", result.stderr)
                self.assertIn("查询 E2B 团队失败", result.stdout)

    def test_invalid_team_result_does_not_run_seed(self):
        result = self.run_init({"team": [""]})
        self.assert_no_seed(result)
        self.assertIn("异常结果", result.stdout)

    def test_hung_query_is_bounded_by_deadline(self):
        start = time.monotonic()
        result = self.run_init({"probe": [{"delay": 5}]}, wait_seconds=1)
        self.assert_no_seed(result)
        self.assertLess(time.monotonic() - start, 3)
        self.assertIn("迁移超时", result.stdout)

    def test_missing_migration_files_fails_before_database_commands(self):
        shutil.rmtree(self.migrations)
        result = self.run_init()
        self.assert_no_seed(result)
        self.assertIn("找不到 PostgreSQL 迁移文件", result.stdout)
        self.assertEqual(self.events(), [])

    def test_external_database_keeps_skip_behavior(self):
        shutil.rmtree(self.migrations)
        result = self.run_init(enabled=False)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(self.events(), [])


if __name__ == "__main__":
    unittest.main()
