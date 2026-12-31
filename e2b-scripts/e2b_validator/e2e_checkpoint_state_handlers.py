"""Checkpoint cases that check the restored state itself: memory, disk, lineage, and API edge states."""

from __future__ import annotations

import hashlib
import time
from concurrent.futures import ThreadPoolExecutor

from .e2b_sdk_compat import create_snapshot, delete_snapshot
from .e2e_api_client import E2BApiClient, sandbox_id_from, sandbox_state_from, snapshot_ids_from
from .e2e_models import CaseStatus
from .e2e_sdk_common import create_sdk_sandbox, evidence, run_path, sdk_options, sdk_sandbox
from .e2e_verifiers import kill_sandbox, wait_until


# A tmpfs lives only in guest memory, so its content comes back only if the memory snapshot is right.
MEMORY_DIR = "/mnt/e2e-checkpoint-memory"
MEMORY_FILE = f"{MEMORY_DIR}/data"
# Several times the 2 MiB huge page of the guest memory, and aligned to it.
PATCH_MB = 8


class _CheckpointRun:
    """The sandboxes and checkpoints of one case; close() stops the sandboxes early to give their memory back."""

    def __init__(self, case, context: dict[str, object], owner):
        self.case_id = case.case_id
        self.parameters = case.parameters
        self.context = context
        self.owner = owner
        self.client = E2BApiClient()
        self._sandbox_ids: list[str] = []

    def source(self, **options):
        sandbox = create_sdk_sandbox(
            self.owner,
            case_id=self.case_id,
            template=self.owner.fixture_template,
            timeout=900,
            **options,
        )
        self._sandbox_ids.append(sandbox.sandbox_id)
        return sandbox

    def adopt(self, sandbox_id: str):
        """Register a sandbox this case caused and return a connected SDK object."""
        self.owner.ledger.record_sandbox(sandbox_id, self.case_id)
        sandbox_ids = self.owner.context.setdefault("sandbox_ids", [])
        if isinstance(sandbox_ids, list):
            sandbox_ids.append(sandbox_id)
        self._sandbox_ids.append(sandbox_id)
        return sdk_sandbox(self.owner, sandbox_id, refresh=True)

    def record_checkpoint(self, snapshot_id: str) -> str:
        self.owner.ledger.record_snapshot(snapshot_id, self.case_id)
        return snapshot_id

    def checkpoint(self, sandbox) -> str:
        snapshot = create_snapshot(sandbox, **sdk_options(sandbox_id=sandbox.sandbox_id))
        return self.record_checkpoint(snapshot.snapshot_id)

    def refresh(self, sandbox):
        """Reconnect to a sandbox after its checkpoint: the connections from before it are gone."""
        return sdk_sandbox(self.owner, sandbox.sandbox_id, refresh=True)

    def restore(self, snapshot_id: str):
        return self.restore_many(snapshot_id, 1)[0]

    def restore_many(self, snapshot_id: str, count: int) -> list:
        from e2b import Sandbox

        def _create(_index: int):
            try:
                return Sandbox.create(snapshot_id, timeout=300, **sdk_options()).sandbox_id
            except Exception as exc:
                return exc

        with ThreadPoolExecutor(max_workers=count) as pool:
            created = list(pool.map(_create, range(count)))
        # Adopt what was created before reporting a failure, so nothing is left behind.
        restored = [self.adopt(value) for value in created if isinstance(value, str)]
        for value in created:
            if isinstance(value, Exception):
                raise value
        return restored

    def kill(self, sandbox) -> bool:
        killed = kill_sandbox(sandbox.sandbox_id)
        cache = self.context.get("sdk_sandboxes")
        if isinstance(cache, dict):
            cache.pop(sandbox.sandbox_id, None)
        if killed and sandbox.sandbox_id in self._sandbox_ids:
            self._sandbox_ids.remove(sandbox.sandbox_id)
        return killed

    def wait_state(self, sandbox_id: str, expected: str) -> bool:
        return wait_until(
            lambda: sandbox_state_from(self.client.get_sandbox(sandbox_id).data) == expected, 60, 0.5
        )[0]

    def close(self) -> None:
        cache = self.context.get("sdk_sandboxes")
        for sandbox_id in self._sandbox_ids:
            try:
                kill_sandbox(sandbox_id)
            except Exception:
                continue  # still in the ledger: the cleanup at the end of the run retries and reports it
            if isinstance(cache, dict):
                cache.pop(sandbox_id, None)


def _sh(sandbox, command: str, *, timeout: int = 120) -> str:
    result = sandbox.commands.run(command, user="root", timeout=timeout)
    if result.exit_code != 0:
        raise RuntimeError(f"command failed with exit code {result.exit_code}: {result.stderr}")
    return result.stdout.strip()


def _digest(sandbox, path: str = MEMORY_FILE) -> str:
    return _sh(sandbox, f"sha256sum {path}").split()[0]


def _fill_memory(sandbox) -> int:
    """Write random data to a tmpfs and return its size in MB: 256, or less when the guest is small."""
    available_mb = int(_sh(sandbox, "awk '/^MemAvailable:/{print int($2/1024)}' /proc/meminfo"))
    size_mb = min(256, int(available_mb * 0.4)) // PATCH_MB * PATCH_MB
    if size_mb < 6 * PATCH_MB:
        raise RuntimeError(f"the Template has too little memory for this case: {available_mb} MB available")
    _sh(
        sandbox,
        f"mkdir -p {MEMORY_DIR} && mount -t tmpfs -o size={size_mb + PATCH_MB}m tmpfs {MEMORY_DIR} && "
        f"dd if=/dev/urandom of={MEMORY_FILE} bs=1M count={size_mb} status=none",
    )
    return size_mb


def _patch_memory(sandbox, slot: int) -> str:
    """Rewrite one slot of the memory data, leave the rest as it is, and return the digest of the whole."""
    _sh(
        sandbox,
        f"dd if=/dev/urandom of={MEMORY_FILE} bs=1M count={PATCH_MB} seek={slot * PATCH_MB} "
        "conv=notrunc status=none",
    )
    return _digest(sandbox)


def _outcome(passed: bool, actual: str, *values):
    return (CaseStatus.PASS if passed else CaseStatus.FAIL), actual, [evidence(value) for value in values]


def _memory_content(run: _CheckpointRun):
    source = run.source()
    size_mb = _fill_memory(source)
    beat = f"{MEMORY_DIR}/beat"
    # The token is only in the memory of this process.
    source.commands.run(
        "token=$(cat /proc/sys/kernel/random/uuid); n=0; "
        f"echo $token > {MEMORY_DIR}/token; "
        f"while :; do n=$((n+1)); echo \"$token $n\" > {beat}.new; mv {beat}.new {beat}; sleep 0.2; done",
        background=True,
        user="root",
        timeout=0,
    )
    time.sleep(1)
    token = _sh(source, f"cat {MEMORY_DIR}/token")
    expected = _digest(source)
    snapshot_id = run.checkpoint(source)
    found = {}
    for name, sandbox in (("source", run.refresh(source)), ("restored", run.restore(snapshot_id))):
        first = _sh(sandbox, f"cat {beat}").split()
        time.sleep(1)
        second = _sh(sandbox, f"cat {beat}").split()
        found[name] = {
            "digest_ok": _digest(sandbox) == expected,
            "token_ok": first[0] == second[0] == token,
            "process_running": int(second[1]) > int(first[1]),
        }
    passed = all(all(item.values()) for item in found.values())
    return _outcome(passed, f"memory_mb={size_mb}, {found}", {"sha256": expected})


def _repeated(run: _CheckpointRun):
    rounds = int(run.parameters["rounds"])
    source = run.source()
    size_mb = _fill_memory(source)
    marker = run_path(run.context, "checkpoint-repeated", "generation.txt")
    saved = []
    for generation in range(1, rounds + 1):
        digest = _patch_memory(source, generation)
        source.files.write(marker, f"generation-{generation}")
        saved.append((generation, run.checkpoint(source), digest))
        source = run.refresh(source)
    source_ok = _digest(source) == saved[-1][2]
    wrong = {}
    for generation, snapshot_id, digest in saved:
        restored = run.restore(snapshot_id)
        found = {"digest_ok": _digest(restored) == digest, "file": restored.files.read(marker)}
        if found != {"digest_ok": True, "file": f"generation-{generation}"}:
            wrong[generation] = found
        run.kill(restored)
    return _outcome(
        source_ok and not wrong,
        f"memory_mb={size_mb}, checkpoints={rounds}, source_ok={source_ok}, wrong={wrong}",
        {generation: snapshot_id for generation, snapshot_id, _digest_value in saved},
    )


def _lineage(run: _CheckpointRun):
    """A -> checkpoint -> B -> checkpoint -> C -> checkpoint -> D, each adding its own change."""
    directory = run_path(run.context, "checkpoint-lineage")
    names = "ABCD"
    sandbox = run.source()
    size_mb = _fill_memory(sandbox)
    digests, sandboxes = {}, {}
    for index, name in enumerate(names):
        if index:
            sandbox = run.restore(snapshot_id)
        digests[name] = {"inherited": _digest(sandbox)} if index else {}
        digests[name]["own"] = _patch_memory(sandbox, index)
        sandbox.files.write(f"{directory}/{name}", name)
        sandboxes[name] = sandbox
        if index < len(names) - 1:
            snapshot_id = run.checkpoint(sandbox)
            sandboxes[name] = run.refresh(sandbox)
    problems = []
    for index, name in enumerate(names):
        present = sorted(_sh(sandboxes[name], f"ls {directory}").split())
        if present != list(names[: index + 1]):
            problems.append(f"{name}: files={present}")
        if index and digests[name]["inherited"] != digests[names[index - 1]]["own"]:
            problems.append(f"{name}: memory differs from its parent {names[index - 1]}")
        if _digest(sandboxes[name]) != digests[name]["own"]:
            problems.append(f"{name}: own memory changed")
    return _outcome(not problems, f"memory_mb={size_mb}, generations={len(names)}, problems={problems}", digests)


def _fan_out(run: _CheckpointRun):
    count = int(run.parameters["count"])
    source = run.source()
    _fill_memory(source)
    expected = _digest(source)
    snapshot_id = run.checkpoint(source)
    restored = run.restore_many(snapshot_id, count)
    ids = {sandbox.sandbox_id for sandbox in restored}
    marker = run_path(run.context, "checkpoint-fan-out", "owner.txt")
    same = [_digest(sandbox) == expected for sandbox in restored]
    for slot, sandbox in enumerate(restored):
        sandbox.files.write(marker, sandbox.sandbox_id)
        _patch_memory(sandbox, slot)
    isolated = [sandbox.files.read(marker) == sandbox.sandbox_id for sandbox in restored]
    different = len({_digest(sandbox) for sandbox in restored}) == count
    source = run.refresh(source)
    source_ok = _digest(source) == expected and not source.files.exists(marker)
    passed = (
        len(ids) == count and source.sandbox_id not in ids and all(same) and all(isolated) and different and source_ok
    )
    return _outcome(
        passed,
        f"restored={len(ids)}/{count}, same_content={sum(same)}, isolated={sum(isolated)}, "
        f"memory_independent={different}, source_unchanged={source_ok}",
        sorted(ids),
    )


def _source_killed(run: _CheckpointRun):
    source = run.source()
    _fill_memory(source)
    marker = run_path(run.context, "checkpoint-source-killed", "state.txt")
    source.files.write(marker, "before-kill")
    expected = _digest(source)
    snapshot_id = run.checkpoint(source)
    killed = run.kill(source)
    gone = wait_until(lambda: run.client.get_sandbox(source.sandbox_id).status == 404, 60, 0.5)[0]
    restored = run.restore(snapshot_id)
    content, digest_ok = restored.files.read(marker), _digest(restored) == expected
    return _outcome(
        killed and gone and content == "before-kill" and digest_ok,
        f"source_killed={killed and gone}, file={content!r}, memory_ok={digest_ok}",
        {"checkpoint": snapshot_id},
    )


def _delete_older(run: _CheckpointRun):
    source = run.source()
    _fill_memory(source)
    marker = run_path(run.context, "checkpoint-delete-older", "state.txt")
    source.files.write(marker, "state-1")
    older = run.checkpoint(source)
    source = run.refresh(source)
    source.files.write(marker, "state-2")
    expected = _patch_memory(source, 1)
    newer = run.checkpoint(source)
    deleted = delete_snapshot(older, **sdk_options())
    restored = run.restore(newer)
    content, digest_ok = restored.files.read(marker), _digest(restored) == expected
    return _outcome(
        deleted and content == "state-2" and digest_ok,
        f"older_deleted={deleted}, file={content!r}, memory_ok={digest_ok}",
        {"older": older, "newer": newer},
    )


def _while_writing(run: _CheckpointRun):
    source = run.source()
    directory = run_path(run.context, "checkpoint-writing")
    log = f"{directory}/records.log"
    source.commands.run(
        f"mkdir -p {directory}; n=0; while :; do n=$((n+1)); printf '%08d\\n' $n >> {log}; "
        "[ $((n % 50)) = 0 ] && sleep 0.01; done",
        background=True,
        user="root",
        timeout=0,
    )
    time.sleep(2)
    before = int(_sh(source, f"wc -l < {log}"))
    snapshot_id = run.checkpoint(source)
    found = {}
    for name, sandbox in (("source", run.refresh(source)), ("restored", run.restore(snapshot_id))):
        first = int(_sh(sandbox, f"wc -l < {log}"))
        time.sleep(1)
        # The last line may be half written; every line before it has to be its own line number.
        lines, wrong = _sh(sandbox, f"head -n -1 {log} | awk '$1+0!=NR{{w++}} END{{print NR, w+0}}'").split()
        found[name] = {"lines": int(lines), "wrong": int(wrong), "still_writing": int(lines) > first}
    passed = before > 0 and all(
        item["lines"] >= before and not item["wrong"] and item["still_writing"] for item in found.values()
    )
    return _outcome(passed, f"lines_before_checkpoint={before}, {found}", {"checkpoint": snapshot_id})


def _source_attributes(run: _CheckpointRun):
    metadata = {"e2e-checkpoint-run": str(run.context["run_id"])}
    source = run.source(metadata=metadata)
    handle = source.commands.run("exec sleep 3600", background=True, user="root", timeout=0)
    boot_id = _sh(source, "cat /proc/sys/kernel/random/boot_id")

    def _attributes() -> dict[str, object]:
        data = run.client.get_sandbox(source.sandbox_id).data or {}
        return {key: data.get(key) for key in ("sandboxID", "templateID", "metadata", "startedAt", "endAt", "state")}

    before = _attributes()
    snapshot_id = run.checkpoint(source)
    running = run.wait_state(source.sandbox_id, "running")
    after = _attributes()  # before the reconnect below, which moves endAt
    source = run.refresh(source)
    same_boot = _sh(source, "cat /proc/sys/kernel/random/boot_id") == boot_id
    process = _sh(source, f"cat /proc/{handle.pid}/comm 2>/dev/null || true")
    changed = {key: (before[key], after[key]) for key in before if before[key] != after[key]}
    passed = running and not changed and before["metadata"] == metadata and same_boot and process == "sleep"
    return _outcome(
        passed,
        f"changed={changed}, same_boot={same_boot}, process={process!r}",
        {"before": before, "after": after, "checkpoint": snapshot_id},
    )


def _large_file(run: _CheckpointRun):
    source = run.source()
    directory = run_path(run.context, "checkpoint-large-file")
    path = f"{directory}/data"
    free_mb = int(_sh(source, f"mkdir -p {directory} && df -Pm {directory} | awk 'NR==2{{print $4}}'"))
    size_mb = min(512, int(free_mb * 0.6))
    if size_mb < 64:
        return CaseStatus.BLOCKED, f"the Template has too little free disk for this case: {free_mb} MB", []
    # Without the page cache the content can only come from the disk.
    drop = "sync; echo 3 > /proc/sys/vm/drop_caches"
    _sh(source, f"dd if=/dev/urandom of={path} bs=1M count={size_mb} conv=fsync status=none", timeout=300)
    expected = _digest(source, path)
    _sh(source, drop)
    snapshot_id = run.checkpoint(source)
    found = {}
    for name, sandbox in (("source", run.refresh(source)), ("restored", run.restore(snapshot_id))):
        _sh(sandbox, drop)
        found[name] = _digest(sandbox, path) == expected
    return _outcome(all(found.values()), f"file_mb={size_mb}, sha256_ok={found}", {"sha256": expected})


def _with_pause(run: _CheckpointRun):
    source = run.source()
    _fill_memory(source)
    marker = run_path(run.context, "checkpoint-pause", "state.txt")
    source.files.write(marker, "state-1")
    saved = [("state-1", _digest(source), run.checkpoint(source))]
    paused = run.client.pause(source.sandbox_id).status
    if paused != 204 or not run.wait_state(source.sandbox_id, "paused"):
        return CaseStatus.FAIL, f"pause after the checkpoint failed: status={paused}", []
    source = run.refresh(source)  # connecting resumes it
    kept = source.files.read(marker) == "state-1" and _digest(source) == saved[0][1]
    source.files.write(marker, "state-2")
    digest = _patch_memory(source, 2)
    saved.append(("state-2", digest, run.checkpoint(source)))
    found = {}
    for state, digest, snapshot_id in saved:
        restored = run.restore(snapshot_id)
        found[state] = {"file": restored.files.read(marker), "memory_ok": _digest(restored) == digest}
        run.kill(restored)
    passed = kept and all(item == {"file": state, "memory_ok": True} for state, item in found.items())
    return _outcome(passed, f"source_kept_state={kept}, restored={found}", [item[2] for item in saved])


def _named(run: _CheckpointRun):
    name = f"e2e-{run.context['run_id']}-checkpoint".lower()
    source = run.source()
    marker = run_path(run.context, "checkpoint-named", "state.txt")
    responses = []
    for state in ("state-1", "state-2"):
        source.files.write(marker, state)
        path = run.client.sandbox_path(source.sandbox_id, "/snapshots")
        response = run.client.request("POST", path, payload={"name": name})
        if response.status != 201:
            return CaseStatus.FAIL, f"named checkpoint failed: status={response.status}", [evidence(response.text)]
        snapshot_id = str(response.data["snapshotID"])
        if not responses:
            run.record_checkpoint(snapshot_id)
        responses.append(response.data)
        source = run.refresh(source)
    listed = run.client.request("GET", "/snapshots", query={"name": name})
    visible = snapshot_id in snapshot_ids_from(listed.data)
    same_id = responses[0]["snapshotID"] == responses[1]["snapshotID"]
    named = any(value.split("/")[-1].split(":")[0] == name for value in responses[1].get("names") or [])
    contents = {key: run.restore(key).files.read(marker) for key in (name, snapshot_id)}
    passed = visible and same_id and named and set(contents.values()) == {"state-2"}
    return _outcome(
        passed, f"listed={visible}, same_id={same_id}, named={named}, restored={contents}", responses, listed.data
    )


def _invalid_state(run: _CheckpointRun):
    source = run.source()
    marker = run_path(run.context, "checkpoint-invalid-state", "state.txt")
    source.files.write(marker, "kept")
    paused = run.client.pause(source.sandbox_id).status
    if paused != 204 or not run.wait_state(source.sandbox_id, "paused"):
        return CaseStatus.FAIL, f"pause failed: status={paused}", []
    statuses = {}

    def _try(label: str, sandbox_id: str) -> None:
        response = run.client.request("POST", run.client.sandbox_path(sandbox_id, "/snapshots"), payload={})
        statuses[label] = response.status
        for snapshot_id in snapshot_ids_from([response.data]):
            run.record_checkpoint(snapshot_id)

    _try("paused", source.sandbox_id)
    source = run.refresh(source)  # connecting resumes it: the refused request must not have damaged it
    usable = source.files.read(marker) == "kept"
    run.kill(source)
    wait_until(lambda: run.client.get_sandbox(source.sandbox_id).status == 404, 60, 0.5)
    _try("killed", source.sandbox_id)
    _try("missing", "z" + hashlib.sha256(str(run.context["run_id"]).encode("utf-8")).hexdigest()[:20])
    created = snapshot_ids_from(run.client.list_snapshots(sandbox_id=source.sandbox_id).data)
    passed = all(400 <= status < 500 for status in statuses.values()) and usable and not created
    return _outcome(passed, f"statuses={statuses}, usable_after_refusal={usable}, checkpoints={created}")


def _concurrent_same_source(run: _CheckpointRun):
    source = run.source()
    _fill_memory(source)
    expected = _digest(source)
    path = run.client.sandbox_path(source.sandbox_id, "/snapshots")
    with ThreadPoolExecutor(max_workers=2) as pool:
        responses = list(pool.map(lambda _index: run.client.request("POST", path, payload={}), range(2)))
    statuses = sorted(response.status for response in responses)
    snapshot_ids = [
        run.record_checkpoint(snapshot_id)
        for response in responses if response.status == 201
        for snapshot_id in snapshot_ids_from([response.data])
    ]
    source_ok = _digest(run.refresh(source)) == expected
    restored = [_digest(run.restore(snapshot_id)) == expected for snapshot_id in snapshot_ids]
    passed = statuses in ([201, 201], [201, 409]) and len(restored) == statuses.count(201) and all(restored)
    return _outcome(
        passed and source_ok, f"statuses={statuses}, restored_ok={restored}, source_ok={source_ok}", snapshot_ids
    )


def _fork(run: _CheckpointRun):
    count = int(run.parameters["count"])
    source = run.source()
    _fill_memory(source)
    expected = _digest(source)
    path = run.client.sandbox_path(source.sandbox_id, "/fork")
    response = run.client.request("POST", path, payload={"count": count, "timeout": 300})
    if response.status in (404, 405) and run.client.get_sandbox(source.sandbox_id).status == 200:
        return CaseStatus.BLOCKED, "the deployed API has no fork endpoint", [evidence(response.text)]
    entries = response.data if isinstance(response.data, list) else []
    ids = [sandbox_id for sandbox_id in (sandbox_id_from(entry.get("sandbox")) for entry in entries) if sandbox_id]
    forks = [run.adopt(sandbox_id) for sandbox_id in ids]
    same = [_digest(sandbox) == expected for sandbox in forks]
    source_ok = _digest(run.refresh(source)) == expected
    passed = response.status == 201 and len(set(ids) - {source.sandbox_id}) == count and all(same) and source_ok
    return _outcome(
        passed,
        f"status={response.status}, forks={len(set(ids))}/{count}, same_content={sum(same)}, source_ok={source_ok}",
        [entry.get("error") for entry in entries if entry.get("error")],
    )


MODES = {
    "memory-content": _memory_content,
    "repeated": _repeated,
    "lineage": _lineage,
    "fan-out": _fan_out,
    "source-killed": _source_killed,
    "delete-older": _delete_older,
    "while-writing": _while_writing,
    "source-attributes": _source_attributes,
    "large-file": _large_file,
    "with-pause": _with_pause,
    "named": _named,
    "invalid-state": _invalid_state,
    "concurrent-same-source": _concurrent_same_source,
    "fork": _fork,
}


def handle(case, context: dict[str, object], owner):
    run = _CheckpointRun(case, context, owner)
    try:
        return MODES[str(case.parameters["mode"])](run)
    finally:
        run.close()
