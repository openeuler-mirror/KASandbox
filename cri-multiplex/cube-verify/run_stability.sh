#!/bin/bash
# CubeBench multi-round stability: CRI create/density + native §3.2/3.3/4.1–4.6
#
# Lives next to cube-verify, but is not part of ./run_all.sh. One 5-round pass
# takes about an hour and shells out to CubeSandbox tests/perf/cubebench.sh.
# Machine-specific disk and IP defaults stay outside this script; set them
# with ROOT / ROUNDS / CUBE_PROXY_NODE_IP / ENSURE_OE_XFS.
#
# Usage (on the Cube node, as root, from a tree that contains tests/perf/cubebench.sh
# or with BENCH_DIR pointing at that tree):
#   ROUNDS=5 CUBE_PROXY_NODE_IP=<node-ip> bash run_stability.sh
#
# Optional env:
#   ROOT                 output dir (default: /home/cube/bench/stability)
#   STABILITY_TITLE      report title
#   CRI_BIN              dir with cube-e2e / cri-multiplex (default: /home/cube/cri/bin)
#   BENCH_DIR            CubeSandbox bench tree with tests/perf/cubebench.sh
#   ENSURE_OE_XFS=1      mount opencloudos-home → /mnt/oc9-xfs → /home/data (33468 OE profile)
#   CUBELET_ADDR         override cubelet address for cri-multiplex
#                        (default: unix:///data/cubelet/cubelet.sock if sock exists, else 127.0.0.1:9999)
#   CUBELET_READY_TIMEOUT
#                        seconds to wait for a live Cubelet (default 180, above the
#                        observed 101–111s boot). Not ready → exit 2. KASandbox #83.
#   CUBELET_SOCK         unix socket to probe and, when CUBELET_ADDR is unset,
#                        to connect (default /data/cubelet/cubelet.sock)
#   CUBELET_XFS          Cubelet XFS root (default /data/cubelet/storage/xfs)
#   PATCH_CUBELET_QUOTA=1
#                        Explicitly allow rewriting Cubelet dynamicconf quotas for the
#                        run. Default is off (KASandbox #68). When enabled, conf.yaml is
#                        backed up first and restored on EXIT (including failure).
#
# Does not use Kubernetes. It killall's cri-multiplex and binds /tmp/cube-verify,
# so do not run it on a node whose kubelet is using the production multiplex.
# ALL_STABILITY_OK is printed only when every section of every round succeeded
# and this process is about to exit 0. Any section failure prints
# ALL_STABILITY_FAIL and exits 1. Exit status is the pass/fail criterion.
#
set -euo pipefail

CRI_BIN=${CRI_BIN:-/home/cube/cri/bin}
BENCH_DIR=${BENCH_DIR:-/home/cube/bench}
export PATH="${CRI_BIN}:/usr/bin:/usr/sbin:/usr/local/bin:${BENCH_DIR}/examples/cube-bench/bin:${PATH:-}"

ROUNDS=${ROUNDS:-5}
NODE=${CUBE_PROXY_NODE_IP:-127.0.0.1}
ROOT=${ROOT:-/home/cube/bench/stability}
OUT=$ROOT/out
SUMMARY=$ROOT/summary.tsv
STABILITY_TITLE=${STABILITY_TITLE:-"CubeBench multi-round stability"}
ENSURE_OE_XFS=${ENSURE_OE_XFS:-0}
CUBELET_READY_TIMEOUT=${CUBELET_READY_TIMEOUT:-180}
CUBELET_SOCK=${CUBELET_SOCK:-/data/cubelet/cubelet.sock}
CUBELET_XFS=${CUBELET_XFS:-/data/cubelet/storage/xfs}
export CUBE_MASTER_IP=${CUBE_MASTER_IP:-127.0.0.1}
export CUBE_MASTER_PORT=${CUBE_MASTER_PORT:-8089}
FAILS=0
MUX_PID=""

log() { echo "[$(date '+%F %T')] $*" | tee -a "${ROOT}/run.log"; }

ensure_oe_xfs_data() {
  [[ "$ENSURE_OE_XFS" == "1" ]] || return 0
  findmnt /mnt/oc9-xfs >/dev/null 2>&1 || mount -t xfs /dev/mapper/opencloudos-home /mnt/oc9-xfs
  findmnt /home/data >/dev/null 2>&1 || mount --bind /mnt/oc9-xfs/oe-cube-data /home/data
  mkdir -p /home/cube
  if [[ ! -e /home/cube/bench ]]; then
    ln -sfn /mnt/oc9-xfs/cube/bench /home/cube/bench
  fi
  ln -sfn /mnt/oc9-xfs/cube/cri /home/cube/cri 2>/dev/null || true
  df -hT /data || true
  cp --reflink=always /data/.oe-cube-xfs-ok /data/.reflink-stab-check 2>/dev/null && echo REFLINK_OK || true
}

QUOTA_CFG="${QUOTA_CFG:-/usr/local/services/cubetoolbox/Cubelet/dynamicconf/conf.yaml}"
QUOTA_BAK=""
QUOTA_STATUS=""

restore_quota() {
  if [[ -z "${QUOTA_BAK}" || ! -f "${QUOTA_BAK}" ]]; then
    return 0
  fi
  if [[ ! -f "${QUOTA_CFG}" ]]; then
    log "WARN quota backup present but cfg missing: ${QUOTA_CFG}"
    return 0
  fi
  cp -a "${QUOTA_BAK}" "${QUOTA_CFG}"
  rm -f "${QUOTA_BAK}"
  QUOTA_BAK=""
  if command -v systemctl >/dev/null 2>&1; then
    systemctl restart cube-sandbox-cubelet.service || true
  fi
  log "quota restored from backup"
}

fail() {
  FAILS=$((FAILS + 1))
  log "FAIL $*"
  echo "$*" >> "${ROOT}/failures.txt"
}

# Mutates QUOTA_STATUS / QUOTA_BAK in the *current* shell. Do not call via
# $(ensure_quota) when PATCH_CUBELET_QUOTA=1 — that would run the backup/trap
# in a subshell and restore immediately (KASandbox #68).
ensure_quota() {
  local CFG="${QUOTA_CFG}"
  QUOTA_STATUS="quota_skip_no_cfg"
  [[ -f "$CFG" ]] || { echo "${QUOTA_STATUS}"; return 0; }
  if [[ "${PATCH_CUBELET_QUOTA:-0}" != "1" ]]; then
    QUOTA_STATUS="quota_skip_need_PATCH_CUBELET_QUOTA=1"
    echo "${QUOTA_STATUS}"
    return 0
  fi
  QUOTA_BAK="${CFG}.stability.bak.$$"
  cp -a "$CFG" "${QUOTA_BAK}"
  # Restored from the EXIT trap in main, including failure / Ctrl-C.
  QUOTA_STATUS="$(python3 - "$CFG" <<'PY'
from pathlib import Path
import re
import sys
p = Path(sys.argv[1])
text = p.read_text(encoding="utf-8")
text2 = text
text2 = re.sub(r'(?m)^(\s*mcpu_limit:\s*).*$', r'\g<1>1000000', text2, count=1)
text2 = re.sub(r'(?m)^(\s*mem_limit:\s*).*$', r'\g<1>"4096Gi"', text2, count=1)
text2 = re.sub(r'(?m)^(\s*mvm_limit:\s*).*$', r'\g<1>2000', text2, count=1)
if text2 != text:
    p.write_text(text2, encoding="utf-8")
    print("quota_patched")
else:
    print("quota_ok")
PY
)"
  echo "${QUOTA_STATUS}"
}

cubelet_sock_path() {
  if [[ "${CUBELET_ADDR:-}" == unix://* ]]; then
    echo "${CUBELET_ADDR#unix://}"
  else
    echo "$CUBELET_SOCK"
  fi
}

unix_sock_accepts() {
  local sock=$1
  [[ -S "$sock" ]] || return 1
  python3 - "$sock" <<'PY'
import socket, sys
path = sys.argv[1]
s = socket.socket(socket.AF_UNIX)
s.settimeout(2)
try:
    s.connect(path)
except OSError:
    sys.exit(1)
finally:
    s.close()
PY
}

cubelet_boot_logged() {
  journalctl -u cube-sandbox-cubelet.service --since "${CUBELET_WAIT_SINCE}" -n 400 --no-pager 2>/dev/null \
    | grep -q 'cubelet successfully booted'
}

# Live listener, not a leftover socket inode. Boot log alone is not enough:
# after a quota restart the old log line is outside --since, and a new boot
# is only usable once :9999 or the unix socket accepts a connection.
cubelet_endpoint_up() {
  local sock
  sock=$(cubelet_sock_path)
  if ss -lnt 2>/dev/null | grep -qE ':9999\b'; then
    return 0
  fi
  unix_sock_accepts "$sock"
}

wait_cubelet_ready() {
  local timeout=$CUBELET_READY_TIMEOUT
  local i sock why
  sock=$(cubelet_sock_path)
  CUBELET_WAIT_SINCE=$(date '+%F %T')
  log "wait cubelet ready timeout=${timeout}s sock=${sock}"
  for i in $(seq 1 "$timeout"); do
    why=""
    if cubelet_boot_logged; then
      why="booted"
    fi
    if ss -lnt 2>/dev/null | grep -qE ':9999\b'; then
      why="${why:+$why+}tcp9999"
    fi
    if unix_sock_accepts "$sock"; then
      why="${why:+$why+}unix"
    fi
    if [[ -n "$why" ]] && cubelet_endpoint_up; then
      log "cubelet_ready try=${i} signals=${why}"
      return 0
    fi
    sleep 1
  done
  log "ERROR cubelet not ready after ${timeout}s (need a live :9999 or unix socket; boot log is recorded when present)"
  journalctl -u cube-sandbox-cubelet.service -n 40 --no-pager 2>/dev/null | tee -a "${ROOT}/run.log" || true
  ls -l "$sock" 2>/dev/null | tee -a "${ROOT}/run.log" || true
  ss -lnt | grep -E '9999|3000|8089' | tee -a "${ROOT}/run.log" || true
  exit 2
}

resolve_cubelet_addr() {
  if [[ -n "${CUBELET_ADDR:-}" ]]; then
    echo "$CUBELET_ADDR"
    return 0
  fi
  local sock
  sock=$(cubelet_sock_path)
  if [[ -S "$sock" ]]; then
    echo "unix://${sock}"
  elif ss -lntp 2>/dev/null | grep -qE ':9999\b'; then
    echo "127.0.0.1:9999"
  else
    echo "unix://${sock}"
  fi
}

ensure_proxy_cri() {
  curl -sS -m 3 -o /dev/null -w 'proxy80=%{http_code}\n' -H 'Host: cube.app' "http://${NODE}:80/" || true
  wait_cubelet_ready
  mkdir -p /tmp/cube-verify/state
  killall -q cri-multiplex 2>/dev/null || true
  sleep 1
  rm -f /tmp/cube-verify/cri.sock /tmp/cube-verify/admin.sock
  local addr
  addr=$(resolve_cubelet_addr)
  log "cri-multiplex cubelet-address=$addr"
  nohup "${CRI_BIN}/cri-multiplex" \
    -cube-enabled=true -cubelet-address="$addr" \
    -socket=/tmp/cube-verify/cri.sock -admin-socket=/tmp/cube-verify/admin.sock \
    -state-dir=/tmp/cube-verify/state >"${ROOT}/cri-multiplex.log" 2>&1 &
  MUX_PID=$!
  for i in $(seq 1 30); do
    [[ -S /tmp/cube-verify/cri.sock ]] && break
    sleep 0.5
  done
  if [[ ! -S /tmp/cube-verify/cri.sock ]]; then
    log "ERROR cri-multiplex socket missing: /tmp/cube-verify/cri.sock"
    exit 2
  fi
  ls -l /tmp/cube-verify/cri.sock

  if curl -sS -m 3 -o /dev/null -w '%{http_code}' http://127.0.0.1:3000/templates/sandbox-code | grep -q 200; then
    TPL=sandbox-code
  else
    TPL=$(curl -sS -m 5 http://127.0.0.1:3000/templates \
      | python3 -c 'import sys,json; d=json.load(sys.stdin); print(next(x["templateID"] for x in d if x.get("status")=="READY"))' 2>/dev/null || true)
  fi
  if [[ -z "${TPL:-}" ]]; then
    log "ERROR no READY template"
    exit 2
  fi
  export CUBE_E2E_TEMPLATE="$TPL"
  log "template=$TPL"
}

native_env() {
  export CUBE_API_URL=http://127.0.0.1:3000 CUBE_API_KEY=e2b_000000
  export E2B_API_URL=http://127.0.0.1:3000 E2B_API_KEY=e2b_000000
  export E2B_DOMAIN=cube.app
  export CUBE_MASTER_IP=127.0.0.1 CUBE_MASTER_PORT=8089
  export CUBE_PROXY_NODE_IP="$NODE"
  export CUBE_PROXY_PORT_HTTP=80
  export CUBE_BENCH_YES=1
  export PIP_INDEX_URL=${PIP_INDEX_URL:-https://mirrors.cloud.tencent.com/pypi/simple/}
  cd "$BENCH_DIR"
}

cm() {
  cubemastercli --address "$CUBE_MASTER_IP" --port "$CUBE_MASTER_PORT" "$@"
}

# Print one id per line. Return 0 only when a list command succeeded,
# including a genuinely empty cluster. Return 1 when both the JSON and
# table commands fail, so the caller does not treat that as "no ids".
list_master_ids() {
  local kind=$1
  shift
  local raw ids shape
  if raw=$(cm "$kind" list --json 2>/dev/null); then
    if printf '%s' "$raw" | python3 -c 'import json,sys; json.load(sys.stdin)' >/dev/null 2>&1; then
      shape=$(printf '%s' "$raw" | python3 -c 'import json,sys; o=json.load(sys.stdin); print("array" if isinstance(o, list) else "object")')
      ids=$(printf '%s' "$raw" | python3 -c '
import json, sys
keys = set(sys.argv[1:])
found = []
def walk(obj):
    if isinstance(obj, dict):
        for k, v in obj.items():
            if k in keys and isinstance(v, str) and v:
                found.append(v)
            else:
                walk(v)
    elif isinstance(obj, list):
        for item in obj:
            walk(item)
walk(json.load(sys.stdin))
for item in found:
    print(item)
' "$@")
      # An object with no id keys is not an empty list (error payloads look
      # like that). Fall through to the table. A JSON array is authoritative.
      if [[ "$shape" == "array" || -n "$ids" ]]; then
        [[ -n "$ids" ]] && printf '%s\n' "$ids"
        return 0
      fi
    fi
  fi
  local table
  if ! table=$(cm "$kind" list 2>/dev/null); then
    return 1
  fi
  printf '%s\n' "$table" | awk 'NR>1 {print $1}' | grep -E '^(tpl-|snap-)' || true
  return 0
}

drop_baseline() {
  rm -f "$ROOT/baseline-captured.ok" \
    "$ROOT/baseline-templates.txt" \
    "$ROOT/baseline-snapshots.txt" \
    "$ROOT/baseline-storage.txt"
}

capture_baseline() {
  local tf sf st kind dir names
  drop_baseline
  tf=$(mktemp)
  sf=$(mktemp)
  st=$(mktemp)
  if ! list_master_ids tpl template_id templateID | sort -u > "$tf"; then
    rm -f "$tf" "$sf" "$st"
    log "ERROR baseline template list failed; not treating that as an empty cluster"
    exit 2
  fi
  if ! list_master_ids snapshot snapshot_id snapshotID | sort -u > "$sf"; then
    rm -f "$tf" "$sf" "$st"
    log "ERROR baseline snapshot list failed; not treating that as an empty cluster"
    exit 2
  fi
  : > "$st"
  for kind in snapshots pause-snapshots; do
    dir="${CUBELET_XFS}/${kind}"
    [[ -d "$dir" ]] || continue
    if ! names=$(find "$dir" -mindepth 1 -maxdepth 1 -printf '%f\n' 2>/dev/null); then
      rm -f "$tf" "$sf" "$st"
      log "ERROR baseline storage list failed: ${dir}"
      exit 2
    fi
    [[ -n "$names" ]] && printf '%s\n' "$names" | sed "s|^|${kind}/|" >> "$st"
  done
  sort -u -o "$st" "$st"
  mv "$tf" "$ROOT/baseline-templates.txt"
  mv "$sf" "$ROOT/baseline-snapshots.txt"
  mv "$st" "$ROOT/baseline-storage.txt"
  : > "$ROOT/baseline-captured.ok"
  log "baseline templates=$(wc -l < "$ROOT/baseline-templates.txt") snapshots=$(wc -l < "$ROOT/baseline-snapshots.txt") storage=$(wc -l < "$ROOT/baseline-storage.txt")"
}

delete_new_ids() {
  local kind flag baseline id current
  kind=$1
  flag=$2
  baseline=$3
  shift 3
  if [[ ! -f "$ROOT/baseline-captured.ok" || ! -f "$baseline" ]]; then
    log "WARN skip ${kind} delete: baseline was not captured"
    return 0
  fi
  if ! current=$(list_master_ids "$kind" "$@" | sort -u); then
    log "WARN skip ${kind} delete: list failed"
    return 0
  fi
  while IFS= read -r id; do
    [[ -n "$id" ]] || continue
    grep -Fxq "$id" "$baseline" && continue
    log "delete ${kind} ${id}"
    cm "$kind" delete "$flag" "$id" || log "WARN ${kind} delete failed: ${id}"
  done <<< "$current"
}

sweep_new_storage_dirs() {
  local kind dir name rel
  if [[ ! -f "$ROOT/baseline-captured.ok" || ! -f "$ROOT/baseline-storage.txt" ]]; then
    log "WARN skip storage sweep: baseline was not captured"
    return 0
  fi
  for kind in snapshots pause-snapshots; do
    dir="${CUBELET_XFS}/${kind}"
    [[ -d "$dir" ]] || continue
    while IFS= read -r name; do
      [[ -n "$name" ]] || continue
      rel="${kind}/${name}"
      grep -Fxq "$rel" "$ROOT/baseline-storage.txt" && continue
      log "remove new ${rel}"
      rm -rf -- "${dir}/${name}" || log "WARN could not remove ${dir}/${name}"
    done < <(find "$dir" -mindepth 1 -maxdepth 1 -printf '%f\n' 2>/dev/null || true)
  done
}

list_sandbox_ids() {
  if command -v cubemaster >/dev/null 2>&1; then
    cubemaster list --all --size 1000 --quiet 2>/dev/null || true
    return 0
  fi
  if command -v cubemastercli >/dev/null 2>&1; then
    cm list --all --size 1000 --quiet 2>/dev/null || true
  fi
}

sandboxes_gone() {
  local ids
  if ! command -v cubemaster >/dev/null 2>&1 && ! command -v cubemastercli >/dev/null 2>&1; then
    return 0
  fi
  ids=$(list_sandbox_ids)
  if [[ -n "${ids//[$' \t\n']/}" ]]; then
    log "WARN sandboxes remain: $(printf '%s' "$ids" | tr '\n' ' ')"
    return 1
  fi
  return 0
}

cleanup_sandboxes() {
  "${CRI_BIN}/cube-e2e" cleanup 2>/dev/null || true
  if command -v cubecli >/dev/null 2>&1; then
    cubecli unsafe rm --all 2>/dev/null || true
  fi
  local ids
  ids=$(list_sandbox_ids)
  if [[ -n "${ids//[$' \t\n']/}" ]]; then
    # cubecli list misses some paused sandboxes that CubeMaster still counts.
    # shellcheck disable=SC2086
    printf '%s\n' $ids | xargs -r -n 50 -P 4 \
      cubemastercli --address "$CUBE_MASTER_IP" --port "$CUBE_MASTER_PORT" cubebox destroy \
      >/dev/null 2>&1 || true
  fi
  sleep 2
}

cleanup_created() {
  cleanup_sandboxes
  delete_new_ids tpl --template-id "$ROOT/baseline-templates.txt" template_id templateID
  delete_new_ids snapshot --snapshot-id "$ROOT/baseline-snapshots.txt" snapshot_id snapshotID
  sweep_new_storage_dirs
}

stop_mux() {
  if [[ -n "${MUX_PID}" ]] && kill -0 "$MUX_PID" 2>/dev/null; then
    kill "$MUX_PID" 2>/dev/null || true
    sleep 1
    kill -9 "$MUX_PID" 2>/dev/null || true
  fi
  pkill -f '/tmp/cube-verify/cri.sock' 2>/dev/null || true
  rm -f /tmp/cube-verify/cri.sock /tmp/cube-verify/admin.sock
  rm -rf /tmp/cube-verify/state
}

cleanup_run() {
  cleanup_created
  stop_mux
}

parse_cri_metrics() {
  local round=$1 file=$2 line c avg p50 p95 thr
  # No matching lines makes grep exit 1. Under pipefail that used to abort
  # the whole run before the section failure was recorded (KASandbox #83).
  while IFS= read -r line; do
    c=$(echo "$line" | sed -n 's/.* c=\([0-9]*\).*/\1/p')
    avg=$(echo "$line" | sed -n 's/.* avg_ms=\([0-9.]*\).*/\1/p')
    p50=$(echo "$line" | sed -n 's/.* p50_ms=\([0-9.]*\).*/\1/p')
    p95=$(echo "$line" | sed -n 's/.* p95_ms=\([0-9.]*\).*/\1/p')
    thr=$(echo "$line" | sed -n 's/.* throughput_per_s=\([0-9.]*\).*/\1/p')
    [[ -n "$avg" ]] || continue
    echo -e "cri_create\t${round}\tc${c}_avg_ms\t${avg}" >> "$SUMMARY"
    [[ -n "$p50" ]] && echo -e "cri_create\t${round}\tc${c}_p50_ms\t${p50}" >> "$SUMMARY"
    [[ -n "$p95" ]] && echo -e "cri_create\t${round}\tc${c}_p95_ms\t${p95}" >> "$SUMMARY"
    echo -e "cri_create\t${round}\tc${c}_thr\t${thr}" >> "$SUMMARY"
  done < <(grep -E '^\[CRIMetric\]' "$file" || true)
}

# Default: small waves (n≈c) to avoid sandbox accumulation inflating p95.
# Old CubeBench-like load: CRI_CREATE_PAIRS="1 20|10 200|20 300|50 500"
CRI_CREATE_PAIRS=${CRI_CREATE_PAIRS:-"1 20|10 20|20 20|50 50"}

run_cri_create() {
  local round=$1
  local f=$OUT/cri-create-r${round}.log
  : > "$f"
  log "CRI create round=$round pairs=${CRI_CREATE_PAIRS}"
  cleanup_sandboxes
  SOCK=unix:///tmp/cube-verify/cri.sock
  ADMIN=unix:///tmp/cube-verify/admin.sock
  local pair C N
  local _old_ifs=$IFS
  IFS='|'
  # shellcheck disable=SC2086
  for pair in $CRI_CREATE_PAIRS; do
    IFS=$' \t\n'
    # shellcheck disable=SC2086
    set -- $pair
    C=$1; N=$2
    echo "===== CRI c=$C n=$N round=$round =====" | tee -a "$f"
    set +e
    "${CRI_BIN}/cube-e2e" \
      -mode concurr -c "$C" -n "$N" \
      -cri-socket "$SOCK" -admin-socket "$ADMIN" \
      -cube-api http://127.0.0.1:3000 \
      -template "$CUBE_E2E_TEMPLATE" \
      -timeout 10m \
      2>&1 | tee -a "$f"
    local rc=${PIPESTATUS[0]}
    set -e
    if [[ "$rc" -ne 0 ]]; then
      fail "cri_create round=${round} c=${C} n=${N} rc=${rc}"
    fi
    # Drop in-flight sandboxes between tiers so the next c/n is not polluted.
    cleanup_sandboxes
    IFS='|'
  done
  IFS=$_old_ifs
  parse_cri_metrics "$round" "$f"
  if ! grep -q '^\[CRIMetric\]' "$f"; then
    fail "cri_create round=${round} produced no CRIMetric"
  fi
}

run_cri_density() {
  local round=$1
  local f=$OUT/cri-density-r${round}.log
  : > "$f"
  log "CRI density round=$round"
  cleanup_sandboxes
  set +e
  "${CRI_BIN}/cube-e2e" \
    -mode density -n 500 \
    -cri-socket unix:///tmp/cube-verify/cri.sock \
    -admin-socket unix:///tmp/cube-verify/admin.sock \
    -cube-api http://127.0.0.1:3000 \
    -template "$CUBE_E2E_TEMPLATE" \
    -timeout 30m \
    2>&1 | tee "$f"
  local rc=${PIPESTATUS[0]}
  set -e
  if [[ "$rc" -ne 0 || ! -f "$f" ]] || ! grep -q 'density summary' "$f"; then
    fail "cri_density round=${round} rc=${rc}"
  fi
  per=""
  if grep -q 'density summary free-used:' "$f"; then
    per=$(grep 'density summary free-used:' "$f" | tail -1 | sed -n 's/.*per_vm_mb=\([0-9.]*\).*/\1/p' || true)
  elif grep -q 'density summary' "$f"; then
    per=$(grep -E 'density summary' "$f" | tail -1 | sed -n 's/.*per_vm_mb=\([0-9.]*\).*/\1/p' || true)
  fi
  for n in 100 200 300 400 500; do
    line=$(grep -E "alive=${n} " "$f" | tail -1 || true)
    if [[ -n "$line" ]]; then
      if echo "$line" | grep -q used_per=; then
        v=$(echo "$line" | sed -n 's/.*used_per=\([0-9.]*\).*/\1/p')
      else
        v=$(echo "$line" | sed -n 's/.*per_vm_mb=\([0-9.]*\).*/\1/p')
      fi
      echo -e "cri_density\t${round}\tlive${n}_mib\t${v}" >> "$SUMMARY"
    fi
  done
  if [[ -n "${per:-}" ]]; then
    echo -e "cri_density\t${round}\tlive500_mib\t${per}" >> "$SUMMARY"
  fi
}

run_native_section() {
  local round=$1
  local sections=$2
  local tag=$3
  native_env
  local md=$OUT/native-${tag}-r${round}.md
  local lg=$OUT/native-${tag}-r${round}.log
  export OUTPUT_MD="$md"
  log "native $sections round=$round"
  cleanup_created
  set +e
  bash tests/perf/cubebench.sh run -y $sections 2>&1 | tee "$lg"
  local rc=${PIPESTATUS[0]}
  set -e
  if [[ ! -f "$md" ]]; then
    local latest
    latest=$(ls -t /tmp/cubebench_*.md 2>/dev/null | head -1 || true)
    [[ -n "$latest" ]] && cp -a "$latest" "$md"
  fi
  if echo "$sections" | grep -q 3.2 && [[ -f "$md" ]]; then
    python3 - "$md" "$round" "$SUMMARY" <<'PY'
import re,sys
md,round,summary=sys.argv[1:4]
text=open(md,encoding='utf-8',errors='replace').read()
for m in re.finditer(r'\|\s*(\d+)\s*\|\s*\d+(?:\s*\(\d+\))?\s*\|\s*([0-9.]+)\s*ms', text):
    c,avg=m.group(1),m.group(2)
    open(summary,'a').write(f"native_create\t{round}\tc{c}_avg_ms\t{avg}\n")
PY
  fi
  if echo "$sections" | grep -q 3.3 && [[ -f "$md" ]]; then
    python3 - "$md" "$round" "$SUMMARY" <<'PY'
import re,sys
md,round,summary=sys.argv[1:4]
text=open(md,encoding='utf-8',errors='replace').read()
for m in re.finditer(r'\|\s*(\d+)\s*\|[^|\n]*\|\s*~\s*([0-9.]+)\s*MiB', text):
    live,per=m.group(1),m.group(2)
    if live in {'100','200','300','400','500'}:
        open(summary,'a').write(f"native_density\t{round}\tlive{live}_mib\t{per}\n")
PY
  fi
  if [[ "$tag" == "4x" && -f "$md" ]]; then
    # Parse wall/snapshot avg columns (not Rounds / Dirty Page).
    python3 - "$md" "$round" "$SUMMARY" <<'PY'
import re,sys
md,round,summary=sys.argv[1:4]
text=open(md,encoding='utf-8',errors='replace').read()

def w(name, val):
    open(summary,'a').write(f"native_4x\t{round}\t{name}\t{val}\n")

m=re.search(r'### 4\.1[\s\S]*?\n\|\s*1\s*\|\s*\d+\s*\|\s*([0-9.]+)', text)
if m: w('snap_c1_wall', m.group(1))

m=re.search(r'### 4\.2[\s\S]*?\n\|\s*0\s*\|\s*[0-9.]+\s*\|\s*([0-9.]+)', text)
if m: w('dirty0_snap', m.group(1))
m=re.search(r'### 4\.2[\s\S]*?\n\|\s*1024\s*\|\s*[0-9.]+\s*\|\s*([0-9.]+)', text)
if m: w('dirty1024_snap', m.group(1))

m=re.search(r'### 4\.3[\s\S]*?\n\|\s*1\s*\|\s*\d+\s*\|\s*\d+\s*\|\s*([0-9.]+)', text)
if m: w('fromsnap_c1_wall', m.group(1))

m=re.search(r'### 4\.4[\s\S]*?\n\|\s*1\s*\|\s*\d+\s*\|\s*([0-9.]+)', text)
if m: w('rollback_c1_wall', m.group(1))

m=re.search(r'### 4\.5[\s\S]*?\n\|\s*1\s*\|\s*1\s*\|\s*\d+\s*\|\s*([0-9.]+)', text)
if m: w('clone_c1_wall', m.group(1))

# 4.6: Concurrency | Rounds | pause_wall | ... | per_pause | resume_wall | ...
m=re.search(
    r'### 4\.6[\s\S]*?\n\|\s*1\s*\|\s*\d+\s*\|\s*([0-9.]+)\s*\|(?:[^|\n]*\|){4}\s*([0-9.]+)',
    text,
)
if m:
    w('pause_c1', m.group(1))
    w('resume_c1', m.group(2))
PY
  fi
  local skipped=0
  grep -q 'Section skipped' "$lg" && skipped=1
  [[ -f "$md" ]] && grep -q 'Section skipped' "$md" && skipped=1
  if [[ "$rc" -ne 0 || "$skipped" -eq 1 ]]; then
    fail "native ${sections} round=${round} rc=${rc}"
  fi
  # 4.x leaves paused sandboxes, templates and snapshots that block the next section.
  cleanup_created
  if ! sandboxes_gone; then
    fail "sandboxes remain after native ${sections} round=${round}"
  fi
}

finalize_stats() {
  log "computing stats"
  python3 - "$SUMMARY" "$ROOT/stability-report.md" "$STABILITY_TITLE" "$ROOT" <<'PY'
import collections,sys,statistics
src,dst,title,root=sys.argv[1:5]
rows=[]
with open(src,encoding='utf-8') as f:
    next(f)
    for line in f:
        line=line.strip()
        if not line: continue
        kind,round,metric,value=line.split('\t')
        try: value=float(value)
        except: continue
        rows.append((kind,metric,value,int(round)))
seen=set(); cleaned=[]
for kind,metric,value,round in rows:
    key=(kind,metric,round)
    if key in seen: continue
    seen.add(key)
    cleaned.append((kind,metric,value,round))
by=collections.defaultdict(list)
for kind,metric,value,round in cleaned:
    by[(kind,metric)].append((round,value))

def stats(vals):
    vals=sorted(vals)
    n=len(vals)
    mean=sum(vals)/n
    if n>=2:
        sd=statistics.stdev(vals)
        cv=sd/mean*100 if mean else 0
    else:
        sd=0; cv=0
    return n,mean,min(vals),max(vals),sd,cv

lines=[]
lines.append(f'# {title}')
lines.append('')
lines.append(f'> ROUNDS from `{src}` · out `{root}/out/`')
lines.append('')
lines.append('| 类别 | 指标 | n | 均值 | 最小 | 最大 | 标准差 | CV% | 各轮 |')
lines.append('|:--|:--|---:|---:|---:|---:|---:|---:|:--|')
order=['cri_create','native_create','cri_density','native_density','native_4x']
for kind in order:
    items=[(k,m,v) for (k,m),v in by.items() if k==kind]
    items.sort(key=lambda x: x[1])
    for _,metric,pairs in items:
        vals=[v for _,v in sorted(pairs)]
        n,mean,mn,mx,sd,cv=stats(vals)
        rounds=', '.join(f'{v:.2f}' for v in vals)
        lines.append(f'| {kind} | {metric} | {n} | **{mean:.2f}** | {mn:.2f} | {mx:.2f} | {sd:.2f} | {cv:.1f} | {rounds} |')
lines.append('')
lines.append('## 解读')
lines.append('')
lines.append('- **CV%** = 标准差/均值×100；Create c=1 一般希望 CV 个位数到十余。')
lines.append('- 密度 Live=500 以 MiB/沙箱计；§4.x 为 c=1 wall/snapshot avg（ms）。')
lines.append(f'- 原始：`{root}/out/` · TSV：`summary.tsv`')
open(dst,'w',encoding='utf-8').write('\n'.join(lines)+'\n')
print('wrote',dst)
PY
}

on_exit() {
  local rc=$?
  trap - EXIT
  set +eu
  cleanup_run
  restore_quota
  exit "$rc"
}

# ---- main ----
trap on_exit EXIT
pkill -f 'tests/perf/cubebench.sh' 2>/dev/null || true
pkill -f 'cube-e2e' 2>/dev/null || true
sleep 1
ensure_oe_xfs_data
mkdir -p "$OUT" "$ROOT/rounds" /tmp/cube-verify/state
: > "$SUMMARY"
echo -e "kind\tround\tmetric\tvalue" >> "$SUMMARY"
: > "$ROOT/run.log"
: > "$ROOT/failures.txt"
log "START rounds=$ROUNDS node=$NODE root=$ROOT"
ensure_quota >/dev/null
qout="${QUOTA_STATUS}"
log "quota: $qout"
if [[ "$qout" == "quota_patched" ]]; then
  systemctl restart cube-sandbox-cubelet.service || true
fi
systemctl is-active cube-sandbox-cubelet.service cube-sandbox-cube-api.service cube-sandbox-cubemaster.service || true
ensure_proxy_cri
capture_baseline

log "warm native 3.2 once"
native_env
cleanup_created
set +e
bash tests/perf/cubebench.sh run -y 3.2 2>&1 | tee "$OUT/warm-32.log"
warm_rc=${PIPESTATUS[0]}
set -e
if [[ "$warm_rc" -ne 0 ]] || grep -q 'Section skipped' "$OUT/warm-32.log"; then
  fail "warm 3.2 rc=${warm_rc}"
fi
cleanup_created
if ! sandboxes_gone; then
  fail "sandboxes remain after warm"
fi

for r in $(seq 1 "$ROUNDS"); do
  log "======== ROUND $r / $ROUNDS ========"
  ensure_proxy_cri
  run_cri_create "$r"
  run_native_section "$r" "3.2" "32"
  run_native_section "$r" "4.1 4.2 4.3 4.4 4.5 4.6" "4x"
  run_native_section "$r" "3.3" "33"
  run_cri_density "$r"
  log "ROUND $r done"
done

finalize_stats
ls -la "$ROOT" "$OUT" | tee -a "$ROOT/run.log"
if [[ "$FAILS" -eq 0 ]]; then
  log "ALL_STABILITY_OK"
  exit 0
fi
log "ALL_STABILITY_FAIL failures=${FAILS} file=${ROOT}/failures.txt"
exit 1
