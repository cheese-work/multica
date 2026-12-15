#!/usr/bin/env bash
set -euo pipefail

# CHE-13038: scripted-observation tests for the quiescence CLI around
# PostgreSQL autovacuum workers. No Docker daemon or Postgres is needed: a
# fake `docker` on PATH answers each observation from a numbered response
# file (the last one repeats), exactly as psql would print the rows.
#
# Covers: the exempting final-gate (fencing and rollback paths), the strict
# launch gate (transient success, persistent denial, late sample, failed
# observation, other contention), wraparound deferral in preflight, and a
# client backend spoofing autovacuum.

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/bin"

cat >"$work/bin/docker" <<'STUB'
#!/usr/bin/env bash
dir="$(dirname "$0")/.."
n=$(( $(cat "$dir/calls" 2>/dev/null || echo 0) + 1 ))
echo "$n" >"$dir/calls"
r="$dir/resp/$n"
[ -f "$r" ] || r="$dir/resp/last"
[ ! -f "$r.delay" ] || sleep "$(cat "$r.delay")"
[ ! -f "$r.fail" ] || { echo "synthetic psql failure" >&2; exit 2; }
cat "$r"
STUB
chmod +x "$work/bin/docker"

SEP=$'\x01'
REC=$'\x02'
join_fields() { local IFS="$SEP"; echo -n "$*"; }
NUL='<NULL>'
# activity <pid> <backend_type> <xact_start> <xmin> <query> <application_name>
activity_row() {
  join_fields activity "$1" "2026-12-15 06:00:00+00" multica "" "$2" "$3" active "$NUL" "$4" "$NUL" "$NUL" "$5" "$6"
  echo
}
# lock <pid> <mode> <detail>
lock_row() {
  join_fields lock "$1" "$NUL" multica "$NUL" "$NUL" "$NUL" "$2" "$NUL" "$NUL" "$NUL" "$NUL" "$3" "$NUL"
  echo
}
join_records() { local out="" r; for r in "$@"; do out+="$r$REC"; done; printf '%s' "${out%"$REC"}"; }

ANALYZE_QUERY="autovacuum: ANALYZE public.github_pull_request_check_run"
WRAP_QUERY="autovacuum: VACUUM public.issues (to prevent wraparound)"
routine_worker() { activity_row 7 "autovacuum worker" "2026-12-15 06:00:01+00" 270888078 "$ANALYZE_QUERY" ""; }
wrap_worker() { activity_row 7 "autovacuum worker" "2026-12-15 06:00:01+00" 270888078 "$WRAP_QUERY" ""; }
worker_lock() { lock_row 7 ShareUpdateExclusiveLock "relation:16543:true"; }

scenario() { # name; resets the stub
  rm -rf "$work/resp" "$work/calls"
  mkdir -p "$work/resp"
  name="$1"
}
respond() { # <n|last> <content-producing command...>
  local n="$1"; shift
  "$@" >"$work/resp/$n"
}
busy() { join_records "$(routine_worker)" "$(worker_lock)"; }

run_cli() { # prints output; sets status and elapsed_ms
  local start end
  start=$(date +%s%N)
  set +e
  output="$(PATH="$work/bin:$PATH" node deploy/cd/quiescence.mjs "$@" \
    --database-url postgres://synthetic@localhost:5432/synthetic \
    --psql-via-docker-exec synthetic-postgres --query-timeout-ms 4000 2>&1)"
  status=$?
  set -e
  end=$(date +%s%N)
  elapsed_ms=$(( (end - start) / 1000000 ))
  calls="$(cat "$work/calls" 2>/dev/null || echo 0)"
}

fail() { echo "FAIL: $name: $*" >&2; echo "$output" >&2; exit 1; }
pass() { echo "PASS: $name"; }

# 1. Exempting final-gate (the fencing and rollback paths) admits a routine worker + lock.
scenario "final-gate admits a routine autovacuum worker and its lock"
respond last busy
run_cli final-gate
[ "$status" -eq 0 ] || fail "expected admit (exit $status)"
pass

# 2. Strict launch gate: transient worker finishes within the wait -> admit after a retry.
scenario "launch gate admits after a transient routine worker finishes"
respond 1 busy
respond last printf ''
run_cli final-gate --launch-wait-ms 4000
[ "$status" -eq 0 ] || fail "expected admit (exit $status)"
[ "$calls" -eq 2 ] || fail "expected exactly 2 observations, saw $calls"
pass

# 3. Persistent worker: denied at the deadline, never admitted, bounded wall time.
scenario "launch gate denies a persistent routine worker within the wait"
respond last busy
run_cli final-gate --launch-wait-ms 1500
[ "$status" -ne 0 ] || fail "expected deny"
grep -q "launch wait" <<<"$output" || fail "denial does not name the launch wait"
[ "$elapsed_ms" -lt 4500 ] || fail "waited ${elapsed_ms}ms for a 1500ms wait"
pass

# 4. A clean sample that arrives after the deadline is not accepted.
scenario "launch gate does not accept a late clean sample"
respond 1 busy
respond last printf ''
echo 3 >"$work/resp/last.delay"
run_cli final-gate --launch-wait-ms 1500
[ "$status" -ne 0 ] || fail "late sample was admitted"
[ "$elapsed_ms" -lt 4500 ] || fail "waited ${elapsed_ms}ms for a 1500ms wait"
pass

# 5. A failed observation is never retried into an admission.
scenario "launch gate denies a failed observation without retrying"
respond 1 printf ''
touch "$work/resp/1.fail"
respond last printf ''
run_cli final-gate --launch-wait-ms 4000
[ "$status" -ne 0 ] || fail "failed observation was admitted"
[ "$calls" -eq 1 ] || fail "expected 1 observation, saw $calls"
pass

# 6. Other contention (a foreign transaction next to the worker) denies at once.
scenario "launch gate denies a foreign transaction at once"
respond 1 join_records "$(routine_worker)" "$(worker_lock)" "$(activity_row 9 'client backend' '2026-12-15 06:00:02+00' "$NUL" 'SELECT 1' server)"
respond last printf ''
run_cli final-gate --launch-wait-ms 4000
[ "$status" -ne 0 ] || fail "foreign transaction was admitted"
[ "$calls" -eq 1 ] || fail "expected 1 observation, saw $calls"
pass

# 7. Wraparound: preflight defers (deferred_contention), final-gate denies.
scenario "preflight defers a wraparound autovacuum"
respond last join_records "$(wrap_worker)" "$(worker_lock)"
run_cli preflight
[ "$status" -ne 0 ] || fail "wraparound worker was admitted by preflight"
grep -q '"decision":"deferred_contention"' <<<"$output" || fail "preflight decision is not deferred_contention"
scenario "final-gate denies a wraparound autovacuum"
respond last join_records "$(wrap_worker)" "$(worker_lock)"
run_cli final-gate
[ "$status" -ne 0 ] || fail "wraparound worker was admitted by final-gate"
pass

# 8. A client backend spoofing application_name and query text is still denied.
scenario "final-gate denies a client backend spoofing autovacuum"
respond last join_records "$(activity_row 9 'client backend' '2026-12-15 06:00:02+00' 1 "$ANALYZE_QUERY" autovacuum)" "$(lock_row 9 ShareUpdateExclusiveLock 'relation:16543:true')"
run_cli final-gate
[ "$status" -ne 0 ] || fail "spoofing client was admitted"
run_cli final-gate --launch-wait-ms 1000
[ "$status" -ne 0 ] || fail "spoofing client was admitted by the launch gate"
pass

# The real supervisor, with a stub migrator, uses the launch gate before it
# starts the migrator: a transient worker is waited out (migrator starts), a
# persistent one exits 3 without ever launching it.
cat >"$work/migrate" <<'MIG'
#!/usr/bin/env bash
touch "$(dirname "$0")/migrator-launched"
sleep 1
MIG
chmod +x "$work/migrate"

run_supervisor() {
  rm -f "$work/migrator-launched"
  set +e
  output="$(PATH="$work/bin:$PATH" bash deploy/cd/migrate-supervised.sh \
    --database-url postgres://synthetic@localhost:5432/synthetic \
    --migrate-binary "$work/migrate" --role-name synthetic --database-name synthetic \
    --psql-via-docker-network synthetic-net --migration-allocation-seconds 15 2>&1)"
  status=$?
  set -e
  calls="$(cat "$work/calls" 2>/dev/null || echo 0)"
}

scenario "supervisor waits out a transient routine worker, then launches the migrator"
respond 1 busy
respond last printf ''
run_supervisor
[ -f "$work/migrator-launched" ] || fail "migrator was not launched after the worker finished (exit $status)"
grep -q "pre-launch final-gate admitted" <<<"$output" || fail "no pre-launch admission line"
pass

scenario "supervisor exits 3 without launching when a routine worker persists"
respond last busy
run_supervisor
[ ! -f "$work/migrator-launched" ] || fail "migrator launched despite a persistent routine worker"
[ "$status" -eq 3 ] || fail "expected exit 3, got $status"
grep -q "pre-launch final-gate did not admit" <<<"$output" || fail "no pre-launch denial line"
pass

scenario "supervisor does not launch on a late clean sample"
respond 1 busy
respond last printf ''
echo 6 >"$work/resp/last.delay"
run_supervisor
[ ! -f "$work/migrator-launched" ] || fail "migrator launched on a late clean sample"
[ "$status" -eq 3 ] || fail "expected exit 3, got $status"
pass

echo "all quiescence launch-gate scenarios passed"
