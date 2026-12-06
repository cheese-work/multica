#!/usr/bin/env python3
"""Bounded, read-only host telemetry sampler for the optional NFR loop.

The process is intentionally a trusted root/Docker operator. Its PostgreSQL
session guards accidental writes; they do not constrain a compromised root.
"""

import argparse
import fcntl
import json
import math
import os
from pathlib import Path
import re
import selectors
import sqlite3
import stat
import subprocess
import sys
import time
import shutil

MAX_OUTPUT = 2 * 1024 * 1024
MAX_DB_BYTES = 20_000_000
MAX_JOURNAL_BYTES = 20_000_000
MAX_PROFILES_BYTES = 50_000_000
MAX_JSONL_BYTES = 50_000_000
MAX_INGEST_BYTES = 1_000_000
MAX_INGEST_EVENTS = 500
MAX_TOTAL_BYTES = 150_000_000
RETENTION_SECONDS = 14 * 86400
HOST_DEADLINE = 5
CPU_TRIGGER_PERCENT = 50.0
RSS_TRIGGER_BYTES = 201_326_592
HTTP_5XX_TRIGGER = 5
SPIKE_COOLDOWN_SECONDS = 900
MAX_CAPTURE_COUNT = 20
PROFILE_PATHS = (
    ("heap.txt", "/debug/pprof/heap?debug=1", 12_000_000, 40),
    ("goroutine.txt", "/debug/pprof/goroutine?debug=1", 12_000_000, 40),
    ("heap.pb.gz", "/debug/pprof/heap", 12_000_000, 40),
    ("cpu.pb.gz", "/debug/pprof/profile?seconds=30", 14_000_000, 45),
)
CONTAINER_ID = re.compile(r"^[0-9a-f]{64}$")
DOCKER_BIN = "/usr/bin/docker"
IDENTIFIER = re.compile(r"^[A-Za-z_][A-Za-z0-9_]{0,62}$")
COMMIT = re.compile(r"^[0-9a-f]{40}$")
ALLOWED_METRICS = {
    "multica_http_requests_total", "multica_http_request_duration_seconds_count",
    "multica_http_request_duration_seconds_sum", "process_cpu_seconds_total",
    "go_goroutines", "go_memstats_alloc_bytes", "go_memstats_heap_alloc_bytes",
}
POSTGRES_SAMPLE_SQL = """BEGIN READ ONLY;
SELECT current_setting('transaction_read_only') = 'on'
   AND current_setting('default_transaction_read_only') = 'on'
   AND current_setting('statement_timeout') = '1s'
   AND current_setting('lock_timeout') = '250ms'
   AND current_setting('application_name') = 'multica_nfr_sampler';
SELECT 'pg_stat_statements', queryid::text, calls::text, total_exec_time::text
  FROM pg_stat_statements ORDER BY total_exec_time DESC LIMIT 10;
ROLLBACK;"""
POSTGRES_FALLBACK_SQL = """BEGIN READ ONLY;
SELECT current_setting('transaction_read_only') = 'on'
   AND current_setting('default_transaction_read_only') = 'on'
   AND current_setting('statement_timeout') = '1s'
   AND current_setting('lock_timeout') = '250ms'
   AND current_setting('application_name') = 'multica_nfr_sampler';
SELECT 'pg_stat_activity', count(*)::text, coalesce(wait_event_type, '')
  FROM pg_stat_activity GROUP BY wait_event_type ORDER BY count(*) DESC LIMIT 10;
ROLLBACK;"""
POSTGRES_ACTIVITY_SQL = """BEGIN READ ONLY;
SELECT current_setting('transaction_read_only') = 'on'
   AND current_setting('default_transaction_read_only') = 'on'
   AND current_setting('statement_timeout') = '1s'
   AND current_setting('lock_timeout') = '250ms'
   AND current_setting('application_name') = 'multica_nfr_sampler';
SELECT count(*)::text, coalesce(wait_event_type, '')
  FROM pg_stat_activity GROUP BY wait_event_type ORDER BY count(*) DESC LIMIT 10;
ROLLBACK;"""


class Unavailable(RuntimeError):
    """A source could not be sampled safely; record a gap and continue."""


def postgres_argv(container_id, user, database):
    if not CONTAINER_ID.fullmatch(container_id):
        raise ValueError("invalid PostgreSQL container ID")
    if not IDENTIFIER.fullmatch(user) or not IDENTIFIER.fullmatch(database):
        raise ValueError("invalid PostgreSQL user or database")
    return [
        DOCKER_BIN, "exec", "-i", "--user", "postgres",
        "--env", "PGOPTIONS=-c default_transaction_read_only=on -c statement_timeout=1000 "
        "-c lock_timeout=250 -c application_name=multica_nfr_sampler",
        "--env", "PGAPPNAME=multica_nfr_sampler", container_id, "psql", "-X", "-w", "-U", user, "-d", database,
        "-A", "-t", "-v", "ON_ERROR_STOP=1", "-v", "VERBOSITY=verbose", "-f", "-",
    ]


def run_bounded(argv, *, input_text=None, timeout=HOST_DEADLINE, max_output=MAX_OUTPUT, env=None, binary=False):
    """Run argv with streaming output and wall-clock bounds."""
    try:
        proc = subprocess.Popen(argv, stdin=subprocess.PIPE if input_text is not None else subprocess.DEVNULL,
                                stdout=subprocess.PIPE, stderr=subprocess.PIPE, env=env or {"PATH": "/usr/bin:/bin", "LANG": "C"},
                                close_fds=True, shell=False)
    except OSError as exc:
        raise Unavailable("command could not start") from exc
    selector = selectors.DefaultSelector()
    out, err = bytearray(), bytearray()
    streams = ((proc.stdout, out), (proc.stderr, err))
    for stream, target in streams:
        os.set_blocking(stream.fileno(), False)
        selector.register(stream, selectors.EVENT_READ, target)
    pending = memoryview((input_text.encode() if isinstance(input_text, str) else input_text) or b"") if input_text is not None else memoryview(b"")
    if input_text is not None:
        os.set_blocking(proc.stdin.fileno(), False)
        selector.register(proc.stdin, selectors.EVENT_WRITE, "stdin")
    deadline = time.monotonic() + timeout
    try:
        while selector.get_map() or proc.poll() is None:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise Unavailable("command timed out")
            for key, _ in selector.select(min(remaining, 0.25)):
                if key.data == "stdin":
                    if pending:
                        try:
                            sent = os.write(key.fileobj.fileno(), pending[:65536])
                            pending = pending[sent:]
                        except BrokenPipeError:
                            pending = memoryview(b"")
                    if not pending:
                        selector.unregister(key.fileobj)
                        key.fileobj.close()
                    continue
                try:
                    block = os.read(key.fileobj.fileno(), min(65536, max_output + 1 - len(key.data)))
                except BlockingIOError:
                    continue
                if not block:
                    selector.unregister(key.fileobj)
                    key.fileobj.close()
                    continue
                key.data.extend(block)
                if len(out) + len(err) > max_output:
                    raise Unavailable("command output exceeded limit")
        code = proc.wait(timeout=max(0.1, deadline - time.monotonic()))
    except (Unavailable, subprocess.TimeoutExpired):
        proc.kill()
        proc.wait()
        raise
    finally:
        selector.close()
        for stream in (proc.stdin, proc.stdout, proc.stderr):
            if stream and not stream.closed:
                stream.close()
    if code:
        # Never include SQL, labels, environment values, or arbitrary stderr in persisted data.
        raise Unavailable(f"command failed with exit {code}")
    return bytes(out) if binary else out.decode("utf-8", "replace")


def docker_json(*args, timeout=HOST_DEADLINE):
    output = run_bounded([DOCKER_BIN, *args], timeout=timeout)
    try:
        return json.loads(output)
    except (ValueError, TypeError) as exc:
        raise Unavailable("Docker returned invalid JSON") from exc


def resolve_services(compose_project):
    if not IDENTIFIER.fullmatch(compose_project):
        raise Unavailable("invalid Compose project")
    containers = run_bounded([DOCKER_BIN, "ps", "-aq", "--no-trunc", "--filter", f"label=com.docker.compose.project={compose_project}"])
    ids = [line for line in containers.splitlines() if line]
    if not ids or any(not CONTAINER_ID.fullmatch(cid) for cid in ids):
        raise Unavailable("no validated Compose containers")
    inspected = docker_json("inspect", *ids)
    result = {}
    for item in inspected:
        cfg = item.get("Config") or {}
        labels = cfg.get("Labels") or {}
        service = labels.get("com.docker.compose.service")
        project = labels.get("com.docker.compose.project")
        if project != compose_project or service not in ("backend-blue", "backend-green", "postgres"):
            continue
        result[service] = {"id": item.get("Id"), "image": item.get("Image"), "image_ref": cfg.get("Image"), "running": (item.get("State") or {}).get("Running"), "labels": labels}
    return result


def read_active_slot(cutover_state):
    try:
        state = json.loads(Path(cutover_state).read_text(encoding="utf-8"))
        colour = state["active_colour"]
        tuple_state = state["image_tuple"]
        backend_ref = tuple_state["backend"]
    except (OSError, ValueError, KeyError, TypeError) as exc:
        raise Unavailable("cutover state unavailable") from exc
    if colour not in ("blue", "green") or not isinstance(backend_ref, str) or not backend_ref:
        raise Unavailable("cutover identity invalid")
    return colour, backend_ref


def active_identity(compose_project, cutover_state):
    colour, backend_ref = read_active_slot(cutover_state)
    services = resolve_services(compose_project)
    backend = services.get(f"backend-{colour}")
    pg = services.get("postgres")
    if not backend or not pg or not backend["running"] or not pg["running"]:
        raise Unavailable("active backend or PostgreSQL container unavailable")
    if not CONTAINER_ID.fullmatch(backend.get("id", "")) or not CONTAINER_ID.fullmatch(pg.get("id", "")):
        raise Unavailable("container identity invalid")
    if backend.get("image_ref") != backend_ref:
        raise Unavailable("active backend image differs from cutover tuple")
    image = docker_json("image", "inspect", backend["image"])
    labels = (image[0].get("Config") or {}).get("Labels") or {} if image else {}
    commit = labels.get("org.opencontainers.image.revision")
    if not isinstance(commit, str) or not COMMIT.fullmatch(commit):
        raise Unavailable("active backend commit label unavailable")
    return {"colour": colour, "commit": commit, "backend_ref": backend_ref, "backend_id": backend["id"], "backend_image": backend["image"], "pg_id": pg["id"], "pg_image": pg.get("image")}


def verify_identity(before, compose_project, cutover_state):
    after = active_identity(compose_project, cutover_state)
    if before != after:
        raise Unavailable("active slot changed during sample")
    return after


def parse_metrics(text):
    """Keep only allowlisted numeric samples; discard labels and comments."""
    values = {}
    for line in text.splitlines():
        if not line or line.startswith("#"):
            continue
        sample = re.fullmatch(r"([a-zA-Z_:][a-zA-Z0-9_:]*)(?:\{([^{}]*)\})?\s+([-+]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:[eE][-+]?[0-9]+)?)(?:\s+[0-9]+)?", line)
        if not sample:
            continue
        name, label_text = sample.group(1), sample.group(2) or ""
        if name not in ALLOWED_METRICS:
            continue
        value = float(sample.group(3))
        if name == "multica_http_requests_total":
            status = re.search(r'(?:^|,)status="(5[0-9]{2})"(?:,|$)', label_text)
            if status:
                values["http_5xx_total"] = values.get("http_5xx_total", 0.0) + value
        else:
            values[name] = value
    return values


def counter_delta(current, previous, sampled_at):
    if current is None or previous is None:
        return None, None
    value, previous_at = previous
    if not 45 <= sampled_at - previous_at <= 90:
        return None, "http_5xx_interval_unavailable"
    if current < value:
        return None, "http_5xx_counter_reset"
    return int(current - value), None


def backend_resources(container_id):
    stats = run_bounded([
        DOCKER_BIN, "stats", "--no-stream", "--format", "{{.CPUPerc}}|{{.MemUsage}}", container_id,
    ], timeout=HOST_DEADLINE, max_output=4096).strip()
    match = re.fullmatch(r"([0-9]+(?:\.[0-9]+)?)%\|.+ / .+", stats)
    if not match:
        raise Unavailable("Docker stats format unavailable")
    cpu = float(match.group(1))
    proc = run_bounded([
        DOCKER_BIN, "exec", container_id, "cat", "/proc/1/status",
    ], timeout=HOST_DEADLINE, max_output=64_000)
    rss = re.search(r"^VmRSS:\s+(\d+)\s+kB\s*$", proc, re.MULTILINE)
    if not rss:
        raise Unavailable("backend RSS unavailable")
    return cpu, int(rss.group(1)) * 1024


def postgres_sample(pg_id, user, database):
    argv = postgres_argv(pg_id, user, database)
    env = {"PATH": "/usr/bin:/bin", "LANG": "C"}
    try:
        result = run_bounded(argv, input_text=POSTGRES_SAMPLE_SQL, timeout=HOST_DEADLINE, env=env)
        if result.splitlines()[1:2] != ["t"]:
            raise Unavailable("PostgreSQL read-only setting was not confirmed")
        source = "pg_stat_statements"
    except Unavailable:
        try:
            result = run_bounded(argv, input_text=POSTGRES_FALLBACK_SQL, timeout=HOST_DEADLINE, env=env)
            if result.splitlines()[1:2] != ["t"]:
                raise Unavailable("PostgreSQL read-only setting was not confirmed")
            source = "pg_stat_activity"
        except Unavailable:
            return {"source": "unavailable", "result": None, "activity": None}
    try:
        activity = run_bounded(argv, input_text=POSTGRES_ACTIVITY_SQL, timeout=HOST_DEADLINE, env=env)
        if activity.splitlines()[1:2] != ["t"]:
            activity = None
    except Unavailable:
        activity = None
    return {"source": source, "result": result[:MAX_OUTPUT], "activity": activity[:MAX_OUTPUT] if activity else None}


def init_db(path):
    path = Path(path)
    path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    os.chmod(path.parent, 0o700)
    db = sqlite3.connect(path, timeout=2, isolation_level=None)
    try:
        db.execute("PRAGMA journal_mode=DELETE")
        db.execute("PRAGMA temp_store=MEMORY")
        db.execute(f"PRAGMA max_page_count={MAX_DB_BYTES // 4096}")
        db.execute("PRAGMA synchronous=FULL")
        db.executescript("""
        CREATE TABLE IF NOT EXISTS samples (
          id INTEGER PRIMARY KEY, sampled_at INTEGER NOT NULL, colour TEXT NOT NULL,
          server_commit TEXT NOT NULL, backend_cpu REAL, backend_rss_bytes INTEGER,
          http_5xx INTEGER, metrics_json TEXT NOT NULL, pg_source TEXT NOT NULL,
          pg_json TEXT, activity_json TEXT, gaps_json TEXT NOT NULL
        );
        CREATE TABLE IF NOT EXISTS checkpoints (
          path TEXT PRIMARY KEY, inode INTEGER NOT NULL, offset INTEGER NOT NULL,
          gap TEXT
        );
        CREATE TABLE IF NOT EXISTS spike_state (
          singleton INTEGER PRIMARY KEY CHECK(singleton=1), cpu_count INTEGER NOT NULL DEFAULT 0,
          rss_count INTEGER NOT NULL DEFAULT 0, cpu_at INTEGER, rss_at INTEGER,
          last_capture INTEGER, attempts INTEGER NOT NULL DEFAULT 0
        );
        CREATE TABLE IF NOT EXISTS captures (
          id INTEGER PRIMARY KEY, captured_at INTEGER NOT NULL, path TEXT NOT NULL,
          size_bytes INTEGER NOT NULL, outcome TEXT NOT NULL
        );
        CREATE TABLE IF NOT EXISTS metric_counters (
          name TEXT PRIMARY KEY, value REAL NOT NULL, sampled_at INTEGER NOT NULL
        );
        CREATE TABLE IF NOT EXISTS rum_events (
          id INTEGER PRIMARY KEY, sampled_at INTEGER NOT NULL, event TEXT NOT NULL,
          route TEXT, region TEXT, duration_ms REAL, outcome TEXT, client_env TEXT,
          details_json TEXT NOT NULL DEFAULT '{}'
        );
        INSERT OR IGNORE INTO spike_state(singleton) VALUES(1);
        """)
        if "activity_json" not in {row[1] for row in db.execute("PRAGMA table_info(samples)")}:
            db.execute("ALTER TABLE samples ADD COLUMN activity_json TEXT")
        rum_columns = {row[1] for row in db.execute("PRAGMA table_info(rum_events)")}
        if "details_json" not in rum_columns:
            db.execute("ALTER TABLE rum_events ADD COLUMN details_json TEXT NOT NULL DEFAULT '{}'")
        spike_columns = {row[1] for row in db.execute("PRAGMA table_info(spike_state)")}
        if "cpu_at" not in spike_columns:
            db.execute("ALTER TABLE spike_state ADD COLUMN cpu_at INTEGER")
        if "rss_at" not in spike_columns:
            db.execute("ALTER TABLE spike_state ADD COLUMN rss_at INTEGER")
        os.chmod(path, 0o600)
    except Exception:
        db.close()
        raise
    return db


def allocated_size(path):
    path = Path(path)
    return sum(p.stat().st_blocks * 512 for p in path.parent.iterdir() if p.is_file() and (p == path or p.name.startswith(path.name + "-")))


def enforce_database_cap(path):
    db_bytes = allocated_size(path)
    main_bytes = Path(path).stat().st_blocks * 512
    journal = Path(str(path) + "-journal")
    journal_bytes = journal.stat().st_blocks * 512 if journal.exists() else 0
    if main_bytes > MAX_DB_BYTES or journal_bytes > MAX_JOURNAL_BYTES or db_bytes > MAX_DB_BYTES + MAX_JOURNAL_BYTES:
        raise Unavailable("SQLite reservation cap reached")


def allocated_files_bytes(paths):
    total = 0
    for root in paths:
        path = Path(root)
        if path.is_file():
            total += path.stat().st_blocks * 512
        elif path.is_dir():
            total += sum(item.stat().st_blocks * 512 for item in path.rglob("*") if item.is_file())
    return total


def enforce_total_cap(db_path, jsonl_paths, profile_dir):
    files = [db_path, str(db_path) + "-journal", profile_dir, *jsonl_paths]
    total = allocated_files_bytes(files)
    free = os.statvfs(Path(db_path).parent).f_bavail * os.statvfs(Path(db_path).parent).f_frsize
    if total > MAX_TOTAL_BYTES - 10_000_000:
        raise Unavailable("combined telemetry storage cap reached")
    if free < 10_000_000:
        raise Unavailable("telemetry reserve unavailable")


def profile_bytes(profile_dir):
    root = Path(profile_dir)
    if not root.exists():
        return 0
    total = 0
    for path in root.rglob("*"):
        if path.is_file():
            total += path.stat().st_blocks * 512
    return total


def prune_profiles(profile_dir, now):
    root = Path(profile_dir)
    if not root.exists():
        return
    for path in root.iterdir():
        timestamp = int(path.name[8:]) if path.is_dir() and re.fullmatch(r"capture-[0-9]+", path.name) else 0
        captured_at = timestamp / 1_000_000_000 if timestamp >= 1_000_000_000_000_000_000 else timestamp
        if path.is_dir() and re.fullmatch(r"capture-[0-9]+", path.name) and captured_at < now - RETENTION_SECONDS:
            for item in path.iterdir():
                if item.is_file():
                    item.unlink()
            path.rmdir()
        elif path.is_dir() and path.name.startswith(".capture-") and path.stat().st_mtime < now - RETENTION_SECONDS:
            for item in path.iterdir():
                if item.is_file():
                    item.unlink()
            path.rmdir()


def capture_profiles(backend_id, profile_dir, activity_text):
    root = Path(profile_dir)
    root.mkdir(mode=0o700, parents=True, exist_ok=True)
    os.chmod(root, 0o700)
    prune_profiles(root, int(time.time()))
    existing = profile_bytes(root)
    captures = [p for p in root.iterdir() if p.is_dir() and re.fullmatch(r"capture-[0-9]+", p.name)]
    if len(captures) >= MAX_CAPTURE_COUNT:
        raise Unavailable("profile bundle count cap reached")
    if existing >= MAX_PROFILES_BYTES:
        raise Unavailable("profile ring reservation unavailable")
    staged = root / f".capture-{int(time.time())}.tmp"
    staged.mkdir(mode=0o700)
    total = 0
    try:
        for filename, url, limit, deadline in PROFILE_PATHS:
            output = run_bounded([
                DOCKER_BIN, "exec", backend_id,
                "busybox", "timeout", str(deadline), "wget", "-T", "5", "-qO-",
                "http://127.0.0.1:6060" + url,
            ], timeout=deadline + 5, max_output=limit, binary=True)
            data = output
            if total + len(data) > MAX_PROFILES_BYTES:
                raise Unavailable("profile capture exceeded reserved cap")
            target = staged / filename
            with target.open("xb") as stream:
                os.chmod(target, 0o600)
                stream.write(data)
            total += len(data)
            if profile_bytes(root) > MAX_PROFILES_BYTES:
                raise Unavailable("profile ring reservation unavailable")
        summary = staged / "activity.txt"
        with summary.open("x", encoding="utf-8") as stream:
            os.chmod(summary, 0o600)
            stream.write(activity_text[:64_000])
        total += summary.stat().st_size
        if profile_bytes(root) > MAX_PROFILES_BYTES:
            raise Unavailable("profile ring reservation unavailable")
        final = root / f"capture-{time.time_ns()}"
        if final.exists():
            raise Unavailable("profile capture timestamp collision")
        os.replace(staged, final)
        return str(final), total
    except Exception:
        for path in staged.iterdir():
            path.unlink()
        staged.rmdir()
        raise


def update_spike_state(db, sampled_at, cpu, rss, http5xx, backend_id, profile_dir, activity_text, identity_check=None):
    row = db.execute("SELECT cpu_count,rss_count,last_capture,attempts,cpu_at,rss_at FROM spike_state WHERE singleton=1").fetchone()
    cpu_count, rss_count, last_capture, attempts, cpu_at, rss_at = row
    cpu_count = cpu_count + 1 if cpu is not None and cpu >= CPU_TRIGGER_PERCENT and cpu_at is not None and 45 <= sampled_at - cpu_at <= 90 else (1 if cpu is not None and cpu >= CPU_TRIGGER_PERCENT else 0)
    rss_count = rss_count + 1 if rss is not None and rss >= RSS_TRIGGER_BYTES and rss_at is not None and 45 <= sampled_at - rss_at <= 90 else (1 if rss is not None and rss >= RSS_TRIGGER_BYTES else 0)
    should_capture = cpu_count >= 2 or rss_count >= 2 or (http5xx is not None and http5xx >= HTTP_5XX_TRIGGER)
    recent = db.execute("SELECT count(*) FROM captures WHERE captured_at >= ?", (sampled_at - 86400,)).fetchone()[0]
    if last_capture is not None and sampled_at - last_capture < SPIKE_COOLDOWN_SECONDS:
        should_capture = False
    if recent >= MAX_CAPTURE_COUNT:
        should_capture = False
    db.execute("UPDATE spike_state SET cpu_count=?,rss_count=?,cpu_at=?,rss_at=? WHERE singleton=1", (cpu_count, rss_count, sampled_at if cpu is not None else None, sampled_at if rss is not None else None))
    if not should_capture:
        return
    # Persist the attempt time before external work so failures are also cooled down.
    db.execute("UPDATE spike_state SET last_capture=?,attempts=attempts+1 WHERE singleton=1", (sampled_at,))
    db.commit()
    try:
        if identity_check:
            identity_check()
        path, size = capture_profiles(backend_id, profile_dir, activity_text)
        if identity_check:
            try:
                identity_check()
            except Unavailable:
                shutil.rmtree(path)
                raise
        outcome = "captured"
        record_path = path
    except (Unavailable, OSError):
        outcome, size, record_path = "failed", 0, "unavailable"
    db.execute("INSERT INTO captures(captured_at,path,size_bytes,outcome) VALUES(?,?,?,?)", (sampled_at, record_path, size, outcome))


def ingest_jsonl(db, sources, now=None, sample_row=None, counter_row=None):
    """Ingest complete bounded JSON lines and checkpoint rows in one transaction."""
    now = int(now if now is not None else time.time())
    db.execute("BEGIN IMMEDIATE")
    try:
        if sample_row is not None:
            db.execute("INSERT INTO samples(sampled_at,colour,server_commit,backend_cpu,backend_rss_bytes,http_5xx,metrics_json,pg_source,pg_json,activity_json,gaps_json) VALUES(?,?,?,?,?,?,?,?,?,?,?)", sample_row)
        if counter_row is not None:
            db.execute("INSERT INTO metric_counters(name,value,sampled_at) VALUES('http_5xx_total',?,?) ON CONFLICT(name) DO UPDATE SET value=excluded.value,sampled_at=excluded.sampled_at", counter_row)
        remaining_bytes, remaining_events = MAX_INGEST_BYTES, MAX_INGEST_EVENTS
        for filename in sources:
            if remaining_bytes <= 0 or remaining_events <= 0:
                break
            path = Path(filename)
            try:
                st = path.stat()
                if not path.is_file() or st.st_size > MAX_JSONL_BYTES:
                    continue
                previous = db.execute("SELECT inode, offset FROM checkpoints WHERE path=?", (str(path),)).fetchone()
                gap = None
                offset = 0
                if previous:
                    if previous[0] != st.st_ino or st.st_size < previous[1]:
                        gap = "rotation_or_truncation"
                    else:
                        offset = previous[1]
                with path.open("rb") as stream:
                    stream.seek(offset)
                    data = stream.read(remaining_bytes + 16_385)
                complete = data.rfind(b"\n") + 1
                if complete == 0 and len(data) > 16_384:
                    complete = len(data)
                    gap = "oversize_line"
                chunk = data[:complete]
                lines = chunk.splitlines(keepends=True)
                while lines and sum(len(line) for line in lines) > remaining_bytes:
                    lines.pop()
                complete = sum(len(line) for line in lines)
                if len(lines) > remaining_events:
                    lines = lines[:remaining_events]
                    complete = sum(len(line) for line in lines)
                    gap = "batch_limit"
                remaining_bytes -= complete
                remaining_events -= len(lines)
                for line in lines:
                    raw = line.rstrip(b"\r\n")
                    if len(raw) > 16_384:
                        gap = "oversize_line"
                        continue
                    try:
                        record = json.loads(raw)
                    except (ValueError, UnicodeDecodeError):
                        gap = "invalid_line"
                        continue
                    # Only a strict bounded schema crosses into SQLite.
                    event = record.get("event") if isinstance(record, dict) else None
                    if event not in ("page_ready", "region_ready", "chip_resolve", "scroll_jank", "safari_back_anomaly"):
                        gap = "invalid_event"
                        continue
                    details_keys = {"chip_count", "unique_identifiers", "first_chip_ms", "all_chips_ms", "unresolved_count", "jank_count"}
                    allowed = {"event", "route", "region", "duration_ms", "outcome", "client_env", *details_keys}
                    if set(record) - allowed:
                        gap = "unknown_fields"
                        continue
                    route = record.get("route")
                    region = record.get("region")
                    outcome = record.get("outcome")
                    client_env = record.get("client_env")
                    duration = record.get("duration_ms")
                    if (route is not None and route not in ("issue", "dm", "board", "other") or
                        region is not None and region not in ("issue_body", "issue_comments", "issue_sidebar", "issue_runs", "dm_list", "dm_messages", "board_columns", "board_cards") or
                        outcome is not None and outcome not in ("ok", "empty", "error", "incomplete") or
                        client_env is not None and client_env not in ("web", "desktop", "mobile_safari") or
                        duration is not None and (not isinstance(duration, (int, float)) or isinstance(duration, bool) or not math.isfinite(duration) or duration < 0 or duration > 600_000)):
                        gap = "invalid_fields"
                        continue
                    details = {key: record[key] for key in details_keys if key in record}
                    if any(not isinstance(value, (int, float)) or isinstance(value, bool) or not math.isfinite(value) or value < 0 or value > 1_000_000 for value in details.values()):
                        gap = "invalid_fields"
                        continue
                    db.execute("INSERT INTO rum_events(sampled_at,event,route,region,duration_ms,outcome,client_env,details_json) VALUES(?,?,?,?,?,?,?,?)",
                               (now, event, route, region, duration, outcome, client_env, json.dumps(details, sort_keys=True)))
                db.execute("INSERT INTO checkpoints(path,inode,offset,gap) VALUES(?,?,?,?) ON CONFLICT(path) DO UPDATE SET inode=excluded.inode,offset=excluded.offset,gap=excluded.gap",
                           (str(path), st.st_ino, offset + complete, gap))
            except OSError:
                continue
        db.execute("DELETE FROM samples WHERE sampled_at < ?", (now - RETENTION_SECONDS,))
        db.execute("DELETE FROM rum_events WHERE sampled_at < ?", (now - RETENTION_SECONDS,))
        db.execute("DELETE FROM captures WHERE captured_at < ?", (now - RETENTION_SECONDS,))
        db.execute("COMMIT")
    except Exception:
        db.execute("ROLLBACK")
        raise


def sample_once(args):
    state = Path(args.state_dir)
    state.mkdir(mode=0o700, parents=True, exist_ok=True)
    os.chmod(state, 0o700)
    lock_path = state / "sampler.lock"
    with lock_path.open("a") as lock:
        os.chmod(lock_path, 0o600)
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError as exc:
            raise Unavailable("another sampler run is active") from exc
        before = active_identity(args.compose_project, args.cutover_state)
        enforce_total_cap(state / "telemetry.db", args.rum_jsonl, state / "profiles")
        gaps = []
        try:
            metrics_text = run_bounded([
                DOCKER_BIN, "exec", before["backend_id"],
                "busybox", "timeout", "5", "wget", "-T", "4", "-qO-", "http://127.0.0.1:9090/metrics",
            ], timeout=7, max_output=MAX_OUTPUT)
            metrics = parse_metrics(metrics_text)
        except Unavailable:
            metrics = {}
            gaps.append("metrics_unavailable")
        try:
            cpu, rss = backend_resources(before["backend_id"])
        except Unavailable:
            cpu, rss = None, None
            gaps.append("docker_stats_or_rss_unavailable")
        pg = postgres_sample(before["pg_id"], args.pg_user, args.pg_database)
        if pg["source"] == "unavailable":
            gaps.append("postgres_unavailable")
        verify_identity(before, args.compose_project, args.cutover_state)
        db_path = state / "telemetry.db"
        db = init_db(db_path)
        try:
            sampled_at = int(time.time())
            current_5xx = metrics.get("http_5xx_total")
            previous = db.execute("SELECT value,sampled_at FROM metric_counters WHERE name='http_5xx_total'").fetchone()
            http5xx, counter_gap = counter_delta(current_5xx, previous, sampled_at)
            if counter_gap:
                gaps.append(counter_gap)
            sample_row = (sampled_at, before["colour"], before["commit"], cpu, rss, http5xx,
                          json.dumps(metrics, sort_keys=True), pg["source"], pg["result"], pg.get("activity"), json.dumps(gaps))
            counter_row = (current_5xx, sampled_at) if current_5xx is not None else None
            ingest_jsonl(db, args.rum_jsonl, sampled_at, sample_row=sample_row, counter_row=counter_row)
            update_spike_state(db, sampled_at, cpu, rss, http5xx, before["backend_id"], state / "profiles", pg.get("activity") or "PostgreSQL activity unavailable",
                               identity_check=lambda: verify_identity(before, args.compose_project, args.cutover_state))
            enforce_database_cap(db_path)
            enforce_total_cap(db_path, args.rum_jsonl, state / "profiles")
        finally:
            db.close()


def load_config(filename):
    path = Path(filename)
    try:
        st = path.lstat()
        if not stat.S_ISREG(st.st_mode) or st.st_uid != 0 or st.st_mode & 0o077 or st.st_size > 16_384:
            raise Unavailable("sampler configuration permissions are too broad")
        config = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError) as exc:
        raise Unavailable("sampler configuration unavailable") from exc
    required = {"compose_project", "cutover_state", "state_dir", "pg_user", "pg_database", "rum_jsonl"}
    if not isinstance(config, dict) or set(config) != required:
        raise Unavailable("sampler configuration schema invalid")
    if (not IDENTIFIER.fullmatch(config["compose_project"]) or
        not IDENTIFIER.fullmatch(config["pg_user"]) or not IDENTIFIER.fullmatch(config["pg_database"]) or
        not isinstance(config["rum_jsonl"], list) or len(config["rum_jsonl"]) > 8 or
        any(not isinstance(p, str) or not p.startswith("/") or ".." in Path(p).parts for p in config["rum_jsonl"]) or
        any(not isinstance(config[k], str) or not config[k].startswith("/") for k in ("cutover_state", "state_dir"))):
        raise Unavailable("sampler configuration values invalid")
    return argparse.Namespace(**config)


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--config", required=True)
    args = load_config(parser.parse_args(argv).config)
    try:
        sample_once(args)
    except Unavailable as exc:
        print(f"sampler unavailable: {exc}", file=sys.stderr)
        return 2
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
