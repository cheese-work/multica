#!/usr/bin/env python3
"""Host-file deploy suspension marker and audited lift for C00 (CHE-9878, C-10).

The deploy suspension marker lives on the C00 host at `$C00_MARKER_FILE`
(default `$C00_STATE_DIR/deploy-marker`, mode 0600, single line). Only C00 runner
jobs read or write it; no GitHub App, PAT, or repository-variable write is used
for deploy state.

Marker values (exact match, never prefix):
  clear:<32-hex-nonce>:<lift_run_id|restore>       automatic train deploys may run
  armed:<32-hex-nonce>:<run_id>:<40-hex-sha>       a deploy run is changing/watching C00
  suspended:<32-hex-nonce>:<run_id>:<40-hex-sha>:<reason>
                                                   automatic deploys stopped until lifted

An absent file reads as suspended; an unreadable or malformed file fails closed.
"""
import datetime as dt
from contextlib import contextmanager
import fcntl
import functools
import importlib.util
import json
import os
from pathlib import Path
import re
import secrets
import sys
import threading


def _load_owner() -> str:
    path = Path(__file__).with_name("authorize-c00.py")
    spec = importlib.util.spec_from_file_location("authorize_c00", path)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return str(module.OWNER)


OWNER = _load_owner()
NONCE_RE = r"[0-9a-f]{32}"
SHA40_RE = re.compile(r"^[0-9a-f]{40}\Z")
DIGEST_RE = re.compile(r"^sha256:[0-9a-f]{64}\Z")
RUN_ID_RE = re.compile(r"^[0-9]+\Z")
WORD_RE = re.compile(r"^[A-Za-z0-9_-]+\Z")
DECISION_RE = re.compile(
    r"^([A-Z][A-Z0-9]+-[1-9][0-9]*):([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})\Z"
)
KINDS = {
    "clear": re.compile(rf"^clear:{NONCE_RE}:[A-Za-z0-9_-]+\Z"),
    "armed": re.compile(rf"^armed:{NONCE_RE}:[0-9]+:[0-9a-f]{{40}}\Z"),
    "suspended": re.compile(rf"^suspended:{NONCE_RE}:[0-9]+:[0-9a-f]{{40}}:[A-Za-z0-9_-]+\Z"),
}
ICT = dt.timezone(dt.timedelta(hours=7))


class MarkerError(Exception):
    """Operational or integrity error reading or writing the host marker."""


class Refusal(Exception):
    """Policy or verification refusal during an audited lift."""


_registry_guard = threading.Lock()
_thread_locks = {}
_held = threading.local()


def _after_fork():
    global _registry_guard, _thread_locks, _held
    for fd in getattr(_held, "fds", {}).values():
        os.close(fd)
    _registry_guard = threading.Lock()
    _thread_locks = {}
    _held = threading.local()


os.register_at_fork(after_in_child=_after_fork)


@contextmanager
def marker_transaction(path: Path):
    path = path.resolve()
    with _registry_guard:
        mutex = _thread_locks.setdefault(path, threading.RLock())
    with mutex:
        held = getattr(_held, "fds", None)
        if held is None:
            held = _held.fds = {}
        if path in held:
            yield
            return
        fd = None
        try:
            fd = os.open(f"{path}.lock", os.O_CREAT | os.O_RDWR | os.O_CLOEXEC, 0o600)
            os.fchmod(fd, 0o600)
            fcntl.flock(fd, fcntl.LOCK_EX)
            held[path] = fd
            yield
        except OSError as exc:
            raise MarkerError(f"marker lock or transaction failed: {exc}") from exc
        finally:
            held.pop(path, None)
            if fd is not None:
                os.close(fd)


def locked_command(func):
    @functools.wraps(func)
    def wrapper(*args):
        env = args[-1]
        with marker_transaction(marker_path(env)):
            return func(*args)
    return wrapper


def nonce() -> str:
    return secrets.token_hex(16)


def ict_timestamp(when: dt.datetime | None = None) -> str:
    now = (when or dt.datetime.now(dt.timezone.utc)).astimezone(ICT)
    return now.strftime("%Y-%m-%d %H:%M:%S ICT")


def kind_of(value: str | None) -> str | None:
    if not isinstance(value, str) or "\n" in value or "\r" in value:
        return None
    for kind, pattern in KINDS.items():
        if pattern.fullmatch(value):
            return kind
    return None


def marker_path(env: dict[str, str]) -> Path:
    explicit = env.get("C00_MARKER_FILE", "").strip()
    if explicit:
        raw = explicit
    else:
        state_dir = env.get("C00_STATE_DIR", "").strip()
        if not state_dir or not state_dir.startswith("/"):
            raise MarkerError("C00_STATE_DIR must be an absolute path")
        raw = f"{state_dir.rstrip('/')}/deploy-marker"
    if not raw.startswith("/"):
        raise MarkerError(f"deploy marker path must be absolute, got '{raw}'")
    return Path(raw).resolve()


def read_marker(path: Path) -> str | None:
    try:
        raw = path.read_bytes().decode("utf-8")
    except FileNotFoundError:
        return None
    except (OSError, UnicodeDecodeError) as exc:
        raise MarkerError(f"cannot read deploy marker {path}: {exc}") from exc
    return raw[:-1] if raw.endswith("\n") else raw


def write_marker(path: Path, expected: str | None, next_value: str) -> str:
    path = path.resolve()
    with marker_transaction(path):
        return _write_marker(path, expected, next_value)


def _write_marker(path: Path, expected: str | None, next_value: str) -> str:
    if kind_of(next_value) is None:
        raise MarkerError("refusing to write a malformed marker value")
    now = read_marker(path)
    if now != expected:
        raise MarkerError("the suspension marker changed since it was read; nothing was written")
    tmp = Path(f"{path}.{os.getpid()}.{secrets.token_hex(4)}.tmp")
    try:
        fd = os.open(str(tmp), os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
        try:
            os.write(fd, f"{next_value}\n".encode("utf-8"))
            os.fsync(fd)
        finally:
            os.close(fd)
        os.replace(str(tmp), str(path))
    except OSError as exc:
        try:
            tmp.unlink(missing_ok=True)
        except OSError:
            pass
        raise MarkerError(f"cannot write deploy marker {path}: {exc}") from exc
    if read_marker(path) != next_value:
        raise MarkerError("the suspension marker write could not be read back")
    return next_value


def write_outputs(env: dict[str, str], **fields: str) -> None:
    out_path = env.get("GITHUB_OUTPUT", "")
    if not out_path:
        return
    with open(out_path, "a", encoding="utf-8") as handle:
        for key, value in fields.items():
            handle.write(f"{key}={value}\n")


def allowed_logins(extra_raw: str) -> set[str]:
    extra = [item.strip().lower() for item in extra_raw.split(",") if item.strip()]
    return {OWNER.lower(), *extra}


def require_run_and_sha(env: dict[str, str]) -> tuple[str, str]:
    run_id = env.get("RUN_ID", "")
    sha = env.get("SHA", "")
    if not RUN_ID_RE.fullmatch(run_id) or not SHA40_RE.fullmatch(sha):
        raise MarkerError("RUN_ID (numeric) and SHA (40-hex) are required")
    return run_id, sha


@locked_command
def cmd_predeploy(env: dict[str, str]) -> int:
    path = marker_path(env)
    run_id, sha = require_run_and_sha(env)
    event = env.get("EVENT_NAME", "")
    backup = env.get("INPUT_SCHEDULE_BACKUP", "") != ""
    is_train = event == "schedule" or (event == "workflow_dispatch" and backup)
    if not is_train and event != "workflow_dispatch":
        raise MarkerError(f"unsupported EVENT_NAME '{event}'")

    if is_train:
        if env.get("MAIN_RED_PAUSED", "") != "":
            print("::warning title=C00 auto-deploy paused::MAIN_RED_PAUSED is set; skipping automatic deploy.")
            write_outputs(env, go="false", marker="", reason="paused")
            return 0
        now = read_marker(path)
        if now is not None and kind_of(now) is None:
            write_outputs(env, go="false", marker="", reason="unreadable")
            raise MarkerError("marker file holds a malformed state; automatic deploy failed closed")
        if kind_of(now) != "clear":
            detail = "marker file is absent" if now is None else f"marker is {now.split(':', 1)[0]}"
            print(
                f"::warning title=C00 auto-deploy suspended::{detail}; {sha} was not deployed. "
                "Dispatch an audited lift on cd-deploy.yml after verifying C00."
            )
            write_outputs(env, go="false", marker="", reason="suspended")
            return 0
        armed = write_marker(path, expected=now, next_value=f"armed:{nonce()}:{run_id}:{sha}")
        print(f"deploy marker: armed automatic deploy ({run_id})")
        write_outputs(env, go="true", marker=armed, mode="train")
        return 0

    now = read_marker(path)
    if now is not None and kind_of(now) is None:
        raise MarkerError("marker file holds a malformed state; manual deploy failed closed")
    if kind_of(now) == "clear":
        armed = write_marker(path, expected=now, next_value=f"armed:{nonce()}:{run_id}:{sha}")
        print(f"deploy marker: armed manual deploy from clear ({run_id})")
        write_outputs(env, go="true", marker=armed, mode="dispatch")
        return 0
    suspended = write_marker(path, expected=now, next_value=f"suspended:{nonce()}:{run_id}:{sha}:recovery")
    print(f"deploy marker: manual recovery deploy keeps marker suspended ({run_id})")
    write_outputs(env, go="true", marker=suspended, mode="recovery")
    return 0


@locked_command
def cmd_restore(argv: list[str], env: dict[str, str]) -> int:
    if_matches = "--if-matches" in argv
    if any(a != "--if-matches" for a in argv):
        raise MarkerError(f"unknown restore options: {' '.join(argv)}")
    path = marker_path(env)
    expected = env.get("MARKER_EXPECT", "")
    if kind_of(expected) != "armed":
        raise MarkerError("restore requires this run's own armed MARKER_EXPECT")
    now = read_marker(path)
    if now != expected:
        if if_matches and kind_of(now) in ("armed", "suspended"):
            print(f"::warning title=C00 deploy marker::marker moved to {kind_of(now)} during window; leaving it unchanged")
            write_outputs(env, restored="false", marker=now or "")
            return 0
        raise MarkerError("the suspension marker changed since it was armed; nothing was restored")
    cleared = write_marker(path, expected=expected, next_value=f"clear:{nonce()}:restore")
    print("deploy marker: restored to clear")
    write_outputs(env, restored="true", marker=cleared)
    return 0


@locked_command
def cmd_suspend(argv: list[str], env: dict[str, str]) -> int:
    reason = ""
    any_standing = False
    if_matches = False
    idx = 0
    while idx < len(argv):
        arg = argv[idx]
        if arg == "--reason" and idx + 1 < len(argv):
            reason = argv[idx + 1]
            idx += 2
        elif arg == "--any":
            any_standing = True
            idx += 1
        elif arg == "--if-matches":
            if_matches = True
            idx += 1
        else:
            raise MarkerError(f"unknown suspend argument '{arg}'")
    if not WORD_RE.fullmatch(reason):
        raise MarkerError("--reason must be one word of letters, digits, _ or -")
    path = marker_path(env)
    run_id, sha = require_run_and_sha(env)
    now = read_marker(path)
    if now is not None and kind_of(now) is None:
        raise MarkerError("marker file holds a malformed state")
    if any_standing:
        over = now
    else:
        expected = env.get("MARKER_EXPECT", "")
        if kind_of(expected) not in ("armed", "suspended"):
            raise MarkerError("suspend requires an armed or suspended MARKER_EXPECT, or --any")
        if now != expected:
            if if_matches and kind_of(now) in ("armed", "suspended"):
                print(f"::notice title=C00 deploy marker::marker is already {kind_of(now)}; leaving newer state unchanged")
                write_outputs(env, marker=now or "")
                return 0
            raise MarkerError("the suspension marker changed since it was read; nothing was written")
        over = expected
    suspended = write_marker(path, expected=over, next_value=f"suspended:{nonce()}:{run_id}:{sha}:{reason}")
    print(f"deploy marker: suspended ({reason})")
    write_outputs(env, marker=suspended)
    return 0


def _lift_summary(ev: dict[str, object]) -> str:
    status = "lifted (marker is clear)" if ev["outcome"] == "lifted" else f"{ev['outcome']}: {ev['reason']}"
    rows = [
        ("Outcome", status),
        ("Lifter", ev["lifter"]),
        ("Decision issue", ev["decision_issue"]),
        ("Decision comment", ev["decision_comment"]),
        ("Lift run", ev["lift_run_id"]),
        ("Marker before", f"`{ev['marker_before']}`"),
        ("Marker after", f"`{ev['marker_after'] or ''}`"),
        ("Health", ev["health"]),
        ("Running revision", ev["revision"]),
        ("Backend digest", ev["backend_digest"]),
        ("Web digest", ev["web_digest"]),
        ("Started", ev["started_ict"]),
        ("Finished", ev["finished_ict"]),
    ]
    body = "\n".join(f"| {k} | {str(v).replace('|', '\\|')} |" for k, v in rows)
    return f"## C00 deploy lift\n\n| Field | Value |\n| --- | --- |\n{body}\n"


@locked_command
def cmd_lift(argv: list[str], env: dict[str, str]) -> int:
    baseline_path = ""
    evidence_path = "lift-evidence.json"
    idx = 0
    while idx < len(argv):
        arg = argv[idx]
        if arg == "--baseline" and idx + 1 < len(argv):
            baseline_path = argv[idx + 1]
            idx += 2
        elif arg == "--evidence" and idx + 1 < len(argv):
            evidence_path = argv[idx + 1]
            idx += 2
        else:
            raise MarkerError(f"unknown lift argument '{arg}'")

    started_ict = ict_timestamp()
    ev: dict[str, object] = {
        "outcome": "refused",
        "reason": "",
        "lifter": env.get("LIFTER", "").strip(),
        "actor": env.get("ACTOR", "").strip(),
        "decision_issue": "",
        "decision_comment": "",
        "lift_run_id": env.get("RUN_ID", "").strip(),
        "marker_before": "",
        "marker_after": None,
        "health": "healthy" if env.get("HEALTH_OK") == "true" else "failed",
        "revision": "",
        "backend_digest": "",
        "web_digest": "",
        "started_ict": started_ict,
        "finished_ict": started_ict,
    }

    try:
        path = marker_path(env)
        run_id = str(ev["lift_run_id"])
        if not RUN_ID_RE.fullmatch(run_id):
            raise Refusal("RUN_ID must be numeric")
        if env.get("RUN_ATTEMPT", "1") != "1":
            raise Refusal("a lift run cannot be rerun; dispatch a fresh lift (attempt must be 1)")

        allowed = allowed_logins(env.get("EXTRA_AUTHORIZERS", ""))
        for label, login in (("actor", str(ev["actor"])), ("lifter", str(ev["lifter"]))):
            low = login.lower()
            if not low or low.endswith("[bot]") or low not in allowed:
                raise Refusal(f"{label} '{login}' is not an allowlisted human lifter")

        decision_raw = env.get("DECISION", "").strip()
        match = DECISION_RE.fullmatch(decision_raw)
        if not match:
            raise Refusal("lift_decision must be '<ISSUE-KEY>:<comment-uuid>'")
        ev["decision_issue"], ev["decision_comment"] = match.group(1), match.group(2)

        standing = read_marker(path)
        ev["marker_before"] = "absent" if standing is None else standing
        if standing is not None and kind_of(standing) is None:
            raise Refusal("the standing deploy marker file is malformed")
        if kind_of(standing) == "clear":
            raise Refusal("the deploy marker is already clear; nothing to lift")

        expect = env.get("MARKER_EXPECT", "").strip()
        if expect:
            if expect == "absent":
                if standing is not None:
                    raise Refusal("expected absent marker, but a marker file exists")
            elif standing != expect:
                raise Refusal("standing marker does not match lift_marker")

        if env.get("HEALTH_OK") != "true":
            raise Refusal("C00 health verification failed")

        if not baseline_path:
            raise Refusal("--baseline tuple path is required")
        try:
            baseline = json.loads(Path(baseline_path).read_text(encoding="utf-8"))
        except (OSError, ValueError) as exc:
            raise Refusal(f"cannot read baseline tuple: {exc}") from exc

        revision = str(baseline.get("application_sha") or "")
        images = baseline.get("images") if isinstance(baseline, dict) else {}
        backend_digest = str(((images or {}).get("backend") or {}).get("digest") or "")
        web_digest = str(((images or {}).get("web") or {}).get("digest") or "")
        ev["revision"] = revision
        ev["backend_digest"] = backend_digest
        ev["web_digest"] = web_digest
        if not SHA40_RE.fullmatch(revision):
            raise Refusal("running revision is missing or not a 40-hex commit SHA")
        if not DIGEST_RE.fullmatch(backend_digest) or not DIGEST_RE.fullmatch(web_digest):
            raise Refusal("running backend or web image digest is missing or invalid")

        try:
            cleared = write_marker(path, expected=standing, next_value=f"clear:{nonce()}:{run_id}")
        except MarkerError as exc:
            msg = str(exc)
            if "nothing was written" in msg:
                raise Refusal(msg) from exc
            ev["outcome"] = "failed"
            ev["reason"] = msg
        else:
            ev["marker_after"] = cleared
            ev["outcome"] = "lifted"
            ev["reason"] = ""
            write_outputs(env, marker=cleared)
    except Refusal as exc:
        ev["outcome"] = "refused"
        ev["reason"] = str(exc)
    except MarkerError as exc:
        ev["outcome"] = "refused"
        ev["reason"] = str(exc)

    ev["finished_ict"] = ict_timestamp()
    Path(evidence_path).write_text(json.dumps(ev, indent=2) + "\n", encoding="utf-8")
    summary_path = env.get("GITHUB_STEP_SUMMARY", "")
    if summary_path:
        with open(summary_path, "a", encoding="utf-8") as handle:
            handle.write(_lift_summary(ev))
    if ev["outcome"] == "lifted":
        print(f"deploy lift: lifted ({ev['decision_issue']}:{ev['decision_comment']})")
        return 0
    print(f"::error title=C00 deploy lift {ev['outcome']}::{ev['reason']}", file=sys.stderr)
    return 1


def main(argv: list[str] | None = None, env: dict[str, str] | None = None) -> int:
    args = list(sys.argv[1:] if argv is None else argv)
    environ = dict(os.environ if env is None else env)
    if not args:
        print("usage: deploy-marker.py <predeploy|restore|suspend|lift> [options]", file=sys.stderr)
        return 2
    cmd, rest = args[0], args[1:]
    try:
        if cmd == "predeploy":
            if rest:
                raise MarkerError(f"unexpected predeploy arguments: {' '.join(rest)}")
            return cmd_predeploy(environ)
        if cmd == "restore":
            return cmd_restore(rest, environ)
        if cmd == "suspend":
            return cmd_suspend(rest, environ)
        if cmd == "lift":
            return cmd_lift(rest, environ)
        print(f"unknown command '{cmd}'", file=sys.stderr)
        return 2
    except MarkerError as exc:
        print(f"::error title=C00 deploy marker::{exc}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main())
