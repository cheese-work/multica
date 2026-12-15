#!/usr/bin/env python3
"""Host-file deploy suspension marker and audited lift tests (CHE-9878, C-10).

Covers:
- Marker grammar (`clear`, `armed`, `suspended`) and atomic 0600 file writes.
- `predeploy`: train (`schedule`, `schedule_backup`) vs manual dispatch; absent,
  unreadable, malformed, `armed` and `suspended` markers stop train runs;
  `MAIN_RED_PAUSED` recheck under lock stops train runs; manual dispatch from
  `clear` arms and from suspended/absent writes `suspended:*:recovery`.
- `restore`: restores `clear:*:restore` only over this run's own `armed:*`;
  never clears `suspended:*` or another run's marker.
- `suspend`: writes `suspended:*:<reason>` over `MARKER_EXPECT` or `--any`;
  `--if-matches` preserves a newer run's marker without clobbering it.
- `lift`: allowlisted non-bot lifter, recorded `<issue>:<comment-uuid>` decision,
  verified health, running backend/web digests and 40-hex revision, compare-and-set
  write to `clear:*:<run_id>`, ICT timestamps in `lift-evidence.json` and summary.
- Static CD workflow checks: no GitHub App/PAT/repo-variable write for deploy state,
  `deploy/cd/pick-api-token.sh` keeps its `GITHUB_TOKEN` fallback, and C00 jobs
  wire arm/restore/suspend/lift.
"""
import importlib.util
import fcntl
import json
import os
from pathlib import Path
import re
import select
import stat
import subprocess
import tempfile
import threading
import time
import unittest

import yaml

ROOT = Path(__file__).resolve().parents[2]
SCRIPT = ROOT / "deploy/cd/deploy-marker.py"
WORKFLOW = ROOT / ".github/workflows/cd-deploy.yml"
PICK_TOKEN = ROOT / "deploy/cd/pick-api-token.sh"

SHA1 = "a" * 40
SHA2 = "b" * 40
DIGEST1 = "sha256:" + "1" * 64
DIGEST2 = "sha256:" + "2" * 64
DECISION = "CHE-9878:00000000-0000-0000-0000-000000000001"


def load_module():
    spec = importlib.util.spec_from_file_location("deploy_marker", SCRIPT)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


OWNER = load_module().OWNER


class DeployMarkerTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.dir = Path(self.temp.name)
        self.state_dir = self.dir / "state"
        self.state_dir.mkdir(mode=0o700)
        self.marker_path = self.state_dir / "deploy-marker"
        self.output = self.dir / "github_output"
        self.summary = self.dir / "step_summary"
        self.evidence = self.dir / "lift-evidence.json"

    def run_cli(self, *args, env_overrides=None):
        self.output.write_text("")
        self.summary.write_text("")
        env = {
            **os.environ,
            "C00_STATE_DIR": str(self.state_dir),
            "GITHUB_OUTPUT": str(self.output),
            "GITHUB_STEP_SUMMARY": str(self.summary),
            "RUN_ID": "101",
            "SHA": SHA1,
            **(env_overrides or {}),
        }
        res = subprocess.run(["python3", str(SCRIPT), *args], env=env, text=True, capture_output=True)
        outputs = dict(line.split("=", 1) for line in self.output.read_text().splitlines() if "=" in line)
        return res.returncode, outputs, res.stdout + res.stderr

    def seed(self, text):
        self.marker_path.write_text(text + "\n", encoding="utf-8")
        self.marker_path.chmod(0o600)

    def read_disk(self):
        return self.marker_path.read_text(encoding="utf-8").rstrip("\n")

    def make_baseline(self, sha=SHA1, backend_digest=DIGEST1, web_digest=DIGEST2):
        path = self.dir / "baseline.json"
        path.write_text(json.dumps({
            "application_sha": sha,
            "images": {
                "backend": {"digest": backend_digest},
                "web": {"digest": web_digest},
            },
        }), encoding="utf-8")
        return path

    # -- grammar and atomic file store ----------------------------------------
    def test_restore_and_recovery_serialize_in_both_orders(self):
        # Each worker loads the real helper in its own interpreter. The first
        # pauses inside the transaction, immediately before the real writer.
        worker = '''
import importlib.util, os, sys
spec = importlib.util.spec_from_file_location("marker", sys.argv[1])
m = importlib.util.module_from_spec(spec)
spec.loader.exec_module(m)
original = m._write_marker
def paused(*args):
    print("inside", flush=True)
    if sys.stdin.readline().strip() != "continue":
        raise RuntimeError("missing release")
    return original(*args)
if sys.argv[2] == "pause":
    m._write_marker = paused
print("attempt", flush=True)
if sys.argv[3] == "direct":
    try:
        m.write_marker(m.marker_path(dict(os.environ)), os.environ["MARKER_EXPECT"], os.environ["NEXT_MARKER"])
    except m.MarkerError as exc:
        print(str(exc), file=sys.stderr)
        sys.exit(1)
    sys.exit(0)
sys.exit(m.main(sys.argv[3:], dict(os.environ)))
'''
        old = f"armed:{'a' * 32}:101:{SHA1}"
        for scenario in ("restore-first", "recovery-first", "direct-after-recovery", "suspend-after-recovery"):
            with self.subTest(scenario=scenario):
                self.seed(old)
                common = {**os.environ, "C00_MARKER_FILE": str(self.marker_path),
                          "RUN_ID": "102", "SHA": SHA2,
                          "EVENT_NAME": "workflow_dispatch"}
                restore_env = {**common, "MARKER_EXPECT": old,
                               "GITHUB_OUTPUT": str(self.dir / "restore-output")}
                recovery_env = {**common, "GITHUB_OUTPUT": str(self.dir / "recovery-output")}
                for name in ("restore-output", "recovery-output"):
                    (self.dir / name).write_text("")
                restore = (["restore", "--if-matches"], restore_env)
                recovery = (["predeploy"], recovery_env)
                direct_env = {**restore_env, "NEXT_MARKER": f"clear:{'c' * 32}:restore"}
                direct = (["direct"], direct_env)
                suspend = (["suspend", "--reason", "confirm_failed", "--if-matches"], restore_env)
                first, second = {
                    "restore-first": (restore, recovery),
                    "recovery-first": (recovery, restore),
                    "direct-after-recovery": (recovery, direct),
                    "suspend-after-recovery": (recovery, suspend),
                }[scenario]
                def start(which, mode):
                    args, env = which
                    return subprocess.Popen(["python3", "-u", "-c", worker, str(SCRIPT), mode, *args],
                                            env=env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                            stderr=subprocess.PIPE, bufsize=0)
                def read_line(proc):
                    deadline = time.monotonic() + 10
                    line = bytearray()
                    while not line.endswith(b"\n"):
                        ready, _, _ = select.select([proc.stdout], [], [], max(0, deadline - time.monotonic()))
                        if not ready:
                            self.fail("worker did not reach its barrier")
                        byte = os.read(proc.stdout.fileno(), 1)
                        if not byte:
                            self.fail("worker exited before its barrier")
                        line.extend(byte)
                    return line.decode().strip()
                a = start(first, "pause")
                b = None
                try:
                    self.assertEqual(read_line(a), "attempt")
                    self.assertEqual(read_line(a), "inside")
                    b = start(second, "normal")
                    self.assertEqual(read_line(b), "attempt")
                    self.assertEqual(select.select([b.stdout], [], [], 0.2)[0], [])
                    a.stdin.write(b"continue\n")
                    a.stdin.flush()
                    aout, aerr = a.communicate(timeout=10)
                    bout, berr = b.communicate(timeout=10)
                    self.assertEqual(a.returncode, 0, aout + aerr)
                    self.assertEqual(b.returncode, 1 if scenario == "direct-after-recovery" else 0, bout + berr)
                    marker = self.read_disk()
                    if scenario == "restore-first":
                        self.assertTrue(marker.startswith("armed:"), marker)
                        self.assertIn("restored=true", (self.dir / "restore-output").read_text())
                    else:
                        self.assertTrue(marker.startswith("suspended:"), marker)
                        self.assertTrue(marker.endswith(":recovery"), marker)
                        if scenario == "recovery-first":
                            self.assertIn("restored=false", (self.dir / "restore-output").read_text())
                        elif scenario == "direct-after-recovery":
                            self.assertIn(b"nothing was written", berr)
                        self.assertIn(marker, (self.dir / "recovery-output").read_text())
                finally:
                    for proc in (a, b):
                        if proc is not None and proc.poll() is None:
                            proc.kill()
                            proc.communicate(timeout=10)

    def test_cli_restore_waits_for_stable_marker_lock(self):
        old = f"armed:{'a' * 32}:101:{SHA1}"
        newer = f"suspended:{'b' * 32}:102:{SHA2}:recovery"
        self.seed(old)
        lock_path = Path(str(self.marker_path) + ".lock")
        fd = os.open(lock_path, os.O_CREAT | os.O_RDWR, 0o600)
        self.addCleanup(os.close, fd)
        fcntl.flock(fd, fcntl.LOCK_EX)
        env = {**os.environ, "C00_MARKER_FILE": str(self.marker_path),
               "MARKER_EXPECT": old, "GITHUB_OUTPUT": str(self.output)}
        proc = subprocess.Popen(["python3", str(SCRIPT), "restore", "--if-matches"],
                                env=env, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        try:
            with self.assertRaises(subprocess.TimeoutExpired):
                proc.wait(timeout=1)
            self.seed(newer)
        finally:
            fcntl.flock(fd, fcntl.LOCK_UN)
        stdout, stderr = proc.communicate(timeout=10)
        self.assertEqual(proc.returncode, 0, stdout + stderr)
        self.assertEqual(self.read_disk(), newer)
        self.assertIn("restored=false", self.output.read_text())

    def test_process_death_releases_marker_transaction(self):
        old = f"armed:{'a' * 32}:101:{SHA1}"
        self.seed(old)
        worker = '''
import importlib.util, pathlib, sys
spec = importlib.util.spec_from_file_location("marker", sys.argv[1])
m = importlib.util.module_from_spec(spec)
spec.loader.exec_module(m)
with m.marker_transaction(pathlib.Path(sys.argv[2])):
    print("locked", flush=True)
    sys.stdin.read()
'''
        proc = subprocess.Popen(["python3", "-u", "-c", worker, str(SCRIPT), str(self.marker_path)],
                                stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        try:
            self.assertTrue(select.select([proc.stdout], [], [], 10)[0], "worker did not acquire lock")
            self.assertEqual(proc.stdout.readline().strip(), b"locked")
            proc.kill()
            proc.communicate(timeout=10)
            code, outputs, text = self.run_cli("restore", "--if-matches", env_overrides={"MARKER_EXPECT": old})
            self.assertEqual(code, 0, text)
            self.assertEqual(outputs["restored"], "true")
            self.assertTrue(self.read_disk().startswith("clear:"))
        finally:
            if proc.poll() is None:
                proc.kill()
                proc.communicate(timeout=10)

    def test_lock_inode_and_mode_survive_marker_replacements(self):
        self.seed(f"clear:{'a' * 32}:restore")
        code, outputs, text = self.run_cli("predeploy", env_overrides={"EVENT_NAME": "schedule"})
        self.assertEqual(code, 0, text)
        lock_path = Path(str(self.marker_path) + ".lock")
        first = lock_path.stat()
        self.assertEqual(stat.S_IMODE(first.st_mode), 0o600)
        code, _, text = self.run_cli("restore", "--if-matches", env_overrides={
            "MARKER_EXPECT": outputs["marker"]})
        self.assertEqual(code, 0, text)
        second = lock_path.stat()
        self.assertEqual((first.st_dev, first.st_ino), (second.st_dev, second.st_ino))
        self.assertEqual(stat.S_IMODE(second.st_mode), 0o600)

    def test_direct_writer_is_reentrant_and_checks_expected_value(self):
        module = load_module()
        old = f"armed:{'a' * 32}:101:{SHA1}"
        new = f"clear:{'b' * 32}:restore"
        self.seed(old)
        with module.marker_transaction(self.marker_path):
            self.assertEqual(module.write_marker(self.marker_path, old, new), new)
        with self.assertRaises(module.MarkerError):
            module.write_marker(self.marker_path, old, new)
        self.assertEqual(self.read_disk(), new)
        final = f"suspended:{'c' * 32}:102:{SHA2}:recovery"
        self.assertEqual(module.write_marker(self.marker_path, new, final), final)

    def test_other_thread_cannot_reuse_held_transaction(self):
        module = load_module()
        old = f"armed:{'a' * 32}:101:{SHA1}"
        new = f"clear:{'b' * 32}:restore"
        self.seed(old)
        attempted, finished = threading.Event(), threading.Event()
        errors = []
        def writer():
            attempted.set()
            try:
                module.write_marker(self.marker_path, old, new)
            except Exception as exc:
                errors.append(exc)
            finally:
                finished.set()
        with module.marker_transaction(self.marker_path):
            thread = threading.Thread(target=writer)
            thread.start()
            self.assertTrue(attempted.wait(10))
            self.assertFalse(finished.wait(0.2))
            self.assertEqual(self.read_disk(), old)
        thread.join(10)
        self.assertFalse(thread.is_alive())
        self.assertEqual(errors, [])
        self.assertEqual(self.read_disk(), new)

    def test_forked_child_cannot_reuse_parent_transaction(self):
        module = load_module()
        old = f"armed:{'a' * 32}:101:{SHA1}"
        new = f"clear:{'b' * 32}:restore"
        self.seed(old)
        read_fd, write_fd = os.pipe()
        pid = None
        try:
            with module.marker_transaction(self.marker_path):
                pid = os.fork()
                if pid == 0:
                    try:
                        os.close(read_fd)
                        os.write(write_fd, b"attempt\n")
                        module.write_marker(self.marker_path, old, new)
                        os.write(write_fd, b"done\n")
                        os._exit(0)
                    except BaseException:
                        os._exit(1)
                os.close(write_fd)
                write_fd = None
                self.assertTrue(select.select([read_fd], [], [], 10)[0])
                self.assertEqual(os.read(read_fd, 8), b"attempt\n")
                self.assertEqual(select.select([read_fd], [], [], 0.2)[0], [])
                self.assertEqual(self.read_disk(), old)
            self.assertTrue(select.select([read_fd], [], [], 10)[0])
            self.assertEqual(os.read(read_fd, 5), b"done\n")
            _, status = os.waitpid(pid, 0)
            pid = None
            self.assertEqual(os.waitstatus_to_exitcode(status), 0)
            self.assertEqual(self.read_disk(), new)
        finally:
            os.close(read_fd)
            if write_fd is not None:
                os.close(write_fd)
            if pid is not None:
                os.kill(pid, 9)
                os.waitpid(pid, 0)

    def test_unavailable_lock_fails_closed_without_outputs_or_marker_change(self):
        old = f"armed:{'a' * 32}:101:{SHA1}"
        self.seed(old)
        Path(str(self.marker_path) + ".lock").mkdir()
        code, outputs, text = self.run_cli("restore", "--if-matches", env_overrides={"MARKER_EXPECT": old})
        self.assertNotEqual(code, 0, text)
        self.assertIn("marker lock", text)
        self.assertEqual(outputs, {})
        self.assertEqual(self.read_disk(), old)

    def test_all_callable_and_cli_entrypoints_wait_for_the_same_lock(self):
        old = f"armed:{'a' * 32}:101:{SHA1}"
        self.seed(old)
        # Invalid inputs make every command refuse after acquiring the lock.
        # A pipe establishes that the independent process has started before
        # checking exclusion; no command may mutate the isolated marker.
        worker = '''
import fcntl, importlib.util, os, runpy, sys
script, mode, command = sys.argv[1:]
real_flock = fcntl.flock
def announced_flock(fd, operation):
    print("attempt", flush=True)
    return real_flock(fd, operation)
fcntl.flock = announced_flock
if mode == "cli":
    sys.argv = [script, command]
    runpy.run_path(script, run_name="__main__")
    sys.exit(0)
spec = importlib.util.spec_from_file_location("marker", script)
m = importlib.util.module_from_spec(spec)
spec.loader.exec_module(m)
try:
    fn = getattr(m, "cmd_" + command)
    result = fn(dict(os.environ)) if command == "predeploy" else fn([], dict(os.environ))
    sys.exit(result)
except (m.MarkerError, m.Refusal):
    sys.exit(1)
'''
        lock_path = Path(str(self.marker_path) + ".lock")
        for mode in ("callable", "cli"):
            for command in ("predeploy", "restore", "suspend", "lift"):
                with self.subTest(mode=mode, command=command):
                    fd = os.open(lock_path, os.O_CREAT | os.O_RDWR, 0o600)
                    fcntl.flock(fd, fcntl.LOCK_EX)
                    env = {**os.environ, "C00_MARKER_FILE": str(self.marker_path),
                           "RUN_ID": "invalid", "SHA": SHA1, "MARKER_EXPECT": "invalid",
                           "GITHUB_OUTPUT": str(self.output)}
                    self.output.write_text("")
                    proc = subprocess.Popen(["python3", "-u", "-c", worker, str(SCRIPT), mode, command],
                                            cwd=self.dir, env=env, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
                    try:
                        self.assertTrue(select.select([proc.stdout], [], [], 10)[0])
                        self.assertEqual(proc.stdout.readline().strip(), b"attempt")
                        with self.assertRaises(subprocess.TimeoutExpired):
                            proc.wait(timeout=0.3)
                        fcntl.flock(fd, fcntl.LOCK_UN)
                        stdout, stderr = proc.communicate(timeout=10)
                        self.assertNotEqual(proc.returncode, 0, stdout + stderr)
                        self.assertEqual(self.read_disk(), old)
                        self.assertEqual(self.output.read_text(), "")
                    finally:
                        fcntl.flock(fd, fcntl.LOCK_UN)
                        os.close(fd)
                        if proc.poll() is None:
                            proc.kill()
                            proc.communicate(timeout=10)

    def test_exception_releases_transaction_for_another_process(self):
        module = load_module()
        old = f"armed:{'a' * 32}:101:{SHA1}"
        self.seed(old)
        with self.assertRaisesRegex(RuntimeError, "injected"):
            with module.marker_transaction(self.marker_path):
                raise RuntimeError("injected")
        code, output, text = self.run_cli("restore", "--if-matches", env_overrides={"MARKER_EXPECT": old})
        self.assertEqual(code, 0, text)
        self.assertEqual(output["restored"], "true")
        self.assertRegex(self.read_disk(), r"^clear:[0-9a-f]{32}:restore$")

    def test_baseline_skip_workflow_restores_only_its_own_armed_token(self):
        workflow = yaml.safe_load(WORKFLOW.read_text())
        steps = workflow["jobs"]["deploy"]["steps"]
        restore = next(step for step in steps if step.get("name") == "Restore C00 deploy marker on baseline skip")
        self.assertEqual(restore["env"]["MARKER_EXPECT"], "${{ steps.marker.outputs.marker }}")
        self.assertEqual(restore["run"], "python3 .cd-control/deploy/cd/deploy-marker.py restore --if-matches")
        expression = restore["if"].replace("success()", "True").replace("&&", " and ")
        expression = expression.replace("steps.deploy.outputs.decision", "decision")
        expression = expression.replace("steps.marker.outputs.marker", "token")
        expression = expression.replace("startsWith(", "starts_with(")
        (self.dir / ".cd-control").symlink_to(ROOT, target_is_directory=True)
        for case in ("own", "foreign", "suspended", "denied"):
            with self.subTest(case=case):
                if case == "denied":
                    self.seed(f"suspended:{'a' * 32}:100:{SHA1}:recovery")
                else:
                    self.seed(f"clear:{'a' * 32}:restore")
                code, marker_outputs, text = self.run_cli("predeploy", env_overrides={"EVENT_NAME": "schedule"})
                self.assertEqual(code, 0, text)
                token = marker_outputs["marker"]
                if case == "foreign":
                    self.seed(f"armed:{'b' * 32}:102:{SHA2}")
                elif case == "suspended":
                    self.seed(f"suspended:{'c' * 32}:102:{SHA2}:recovery")
                before = self.read_disk()
                condition = eval(expression, {"__builtins__": {}}, {
                    "decision": "skip", "token": token,
                    "starts_with": lambda value, prefix: value.startswith(prefix),
                })
                self.assertEqual(condition, case != "denied")
                if condition:
                    env = {**os.environ, "C00_STATE_DIR": str(self.state_dir),
                           "MARKER_EXPECT": token, "GITHUB_OUTPUT": str(self.output)}
                    self.output.write_text("")
                    result = subprocess.run(["/bin/bash", "-c", restore["run"]], cwd=self.dir,
                                            env=env, text=True, capture_output=True, timeout=10)
                    self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                    self.assertIn("restored=" + ("true" if case == "own" else "false"), self.output.read_text())
                if case == "own":
                    self.assertRegex(self.read_disk(), r"^clear:[0-9a-f]{32}:restore$")
                else:
                    self.assertEqual(self.read_disk(), before)

    def test_kind_of_matches_exact_shapes_only(self):
        m = load_module()
        nonce = "f" * 32
        self.assertEqual(m.kind_of(f"clear:{nonce}:restore"), "clear")
        self.assertEqual(m.kind_of(f"clear:{nonce}:48215273516"), "clear")
        self.assertEqual(m.kind_of(f"armed:{nonce}:101:{SHA1}"), "armed")
        self.assertEqual(m.kind_of(f"suspended:{nonce}:101:{SHA1}:readback_failed"), "suspended")
        for bad in [
            None,
            "",
            f"clear:{nonce}:restore\nextra",
            f"clear:short:restore",
            f"clear:{nonce}:bad space",
            f"armed:{nonce}:notanumber:{SHA1}",
            f"armed:{nonce}:101:shortsha",
            f"suspended:{nonce}:101:{SHA1}:",
            f"suspended:{nonce}:101:{SHA1}:bad/reason",
        ]:
            with self.subTest(bad=bad):
                self.assertIsNone(m.kind_of(bad))

    def test_relative_or_tilde_marker_path_fails_closed(self):
        for bad in ["relative/state", "~/state", ""]:
            with self.subTest(path=bad):
                code, _, text = self.run_cli("predeploy", env_overrides={
                    "C00_STATE_DIR": bad,
                    "C00_MARKER_FILE": "",
                    "EVENT_NAME": "schedule",
                })
                self.assertNotEqual(code, 0, text)

    # -- predeploy: train vs manual dispatch ----------------------------------
    def test_train_skips_when_marker_is_absent_armed_or_suspended(self):
        nonce = "a" * 32
        cases = {
            "absent": None,
            "armed": f"armed:{nonce}:99:{SHA2}",
            "suspended": f"suspended:{nonce}:99:{SHA2}:confirm_failed",
        }
        for name, initial in cases.items():
            for event, backup in [("schedule", ""), ("workflow_dispatch", "true")]:
                with self.subTest(case=name, event=event):
                    if initial is None:
                        self.marker_path.unlink(missing_ok=True)
                    else:
                        self.seed(initial)
                    code, out, text = self.run_cli("predeploy", env_overrides={
                        "EVENT_NAME": event,
                        "INPUT_SCHEDULE_BACKUP": backup,
                        "MAIN_RED_PAUSED": "",
                    })
                    self.assertEqual(code, 0, text)
                    self.assertEqual(out.get("go"), "false")
                    self.assertEqual(out.get("marker", ""), "")
                    self.assertIn("suspended", text.lower())
                    if initial is None:
                        self.assertFalse(self.marker_path.exists())
                    else:
                        self.assertEqual(self.read_disk(), initial)

    def test_train_skips_under_lock_when_main_red_paused(self):
        nonce = "a" * 32
        clear = f"clear:{nonce}:restore"
        self.seed(clear)
        code, out, text = self.run_cli("predeploy", env_overrides={
            "EVENT_NAME": "schedule",
            "MAIN_RED_PAUSED": "sha backend failing",
        })
        self.assertEqual(code, 0, text)
        self.assertEqual(out.get("go"), "false")
        self.assertEqual(self.read_disk(), clear)

    def test_unreadable_or_malformed_marker_fails_train_closed(self):
        # Malformed text in marker file -> unreadable/corrupt, fails closed.
        self.seed("corrupt-garbage-value")
        code, out, text = self.run_cli("predeploy", env_overrides={
            "EVENT_NAME": "schedule",
            "MAIN_RED_PAUSED": "",
        })
        self.assertNotEqual(code, 0, text)
        self.assertNotEqual(out.get("go"), "true")
        self.assertEqual(self.read_disk(), "corrupt-garbage-value")

        # Directory at marker path -> OS read error, fails closed.
        self.marker_path.unlink()
        self.marker_path.mkdir()
        try:
            code, out, _ = self.run_cli("predeploy", env_overrides={
                "EVENT_NAME": "schedule",
                "MAIN_RED_PAUSED": "",
            })
            self.assertNotEqual(code, 0)
            self.assertNotEqual(out.get("go"), "true")
        finally:
            self.marker_path.rmdir()

    def test_train_arms_from_clear_with_0600_mode(self):
        self.seed(f"clear:{'c' * 32}:restore")
        code, out, text = self.run_cli("predeploy", env_overrides={
            "EVENT_NAME": "schedule",
            "MAIN_RED_PAUSED": "",
        })
        self.assertEqual(code, 0, text)
        self.assertEqual(out.get("go"), "true")
        armed = out["marker"]
        self.assertRegex(armed, rf"^armed:[0-9a-f]{{32}}:101:{SHA1}$")
        self.assertEqual(self.read_disk(), armed)
        mode = stat.S_IMODE(self.marker_path.stat().st_mode)
        self.assertEqual(mode, 0o600)

    def test_manual_dispatch_from_clear_arms_and_from_suspended_or_absent_stays_suspended(self):
        # Healthy clear -> arms so a routine dispatch preserves clear after confirm passes.
        self.seed(f"clear:{'c' * 32}:restore")
        code, out, text = self.run_cli("predeploy", env_overrides={
            "EVENT_NAME": "workflow_dispatch",
            "INPUT_SCHEDULE_BACKUP": "",
        })
        self.assertEqual(code, 0, text)
        self.assertEqual(out.get("go"), "true")
        self.assertTrue(out["marker"].startswith("armed:"))

        # Absent or already suspended -> recovery dispatch writes suspended:*:recovery (never clear).
        for initial in [None, f"suspended:{'d' * 32}:88:{SHA2}:readback_failed", f"armed:{'e' * 32}:89:{SHA2}"]:
            with self.subTest(initial=initial):
                if initial is None:
                    self.marker_path.unlink(missing_ok=True)
                else:
                    self.seed(initial)
                code, out, text = self.run_cli("predeploy", env_overrides={
                    "EVENT_NAME": "workflow_dispatch",
                    "INPUT_SCHEDULE_BACKUP": "",
                })
                self.assertEqual(code, 0, text)
                self.assertEqual(out.get("go"), "true")
                self.assertRegex(out["marker"], rf"^suspended:[0-9a-f]{{32}}:101:{SHA1}:recovery$")
                self.assertEqual(self.read_disk(), out["marker"])

    # -- restore & suspend ----------------------------------------------------
    def test_restore_clears_only_own_armed_marker(self):
        own = f"armed:{'1' * 32}:101:{SHA1}"
        self.seed(own)
        code, out, text = self.run_cli("restore", env_overrides={"MARKER_EXPECT": own})
        self.assertEqual(code, 0, text)
        self.assertRegex(out["marker"], r"^clear:[0-9a-f]{32}:restore$")
        self.assertEqual(self.read_disk(), out["marker"])

    def test_restore_never_clears_a_recovery_suspended_or_superseded_marker(self):
        own = f"armed:{'1' * 32}:101:{SHA1}"
        recovery = f"suspended:{'2' * 32}:102:{SHA2}:recovery"
        # Calling restore with a suspended MARKER_EXPECT fails closed.
        self.seed(recovery)
        code, _, _ = self.run_cli("restore", env_overrides={"MARKER_EXPECT": recovery})
        self.assertNotEqual(code, 0)
        self.assertEqual(self.read_disk(), recovery)

        # Calling restore --if-matches when a newer run already superseded the marker leaves the newer marker intact.
        code, out, text = self.run_cli("restore", "--if-matches", env_overrides={"MARKER_EXPECT": own})
        self.assertEqual(code, 0, text)
        self.assertEqual(out.get("restored"), "false")
        self.assertEqual(self.read_disk(), recovery)

    def test_suspend_sets_reason_and_if_matches_does_not_clobber_newer_run(self):
        own = f"armed:{'1' * 32}:101:{SHA1}"
        self.seed(own)
        code, out, text = self.run_cli("suspend", "--reason", "readback_failed", env_overrides={"MARKER_EXPECT": own})
        self.assertEqual(code, 0, text)
        suspended = out["marker"]
        self.assertRegex(suspended, rf"^suspended:[0-9a-f]{{32}}:101:{SHA1}:readback_failed$")
        self.assertEqual(self.read_disk(), suspended)

        # Newer run took over with armed:...:102:SHA2; delayed failure from 101 with --if-matches must not overwrite 102.
        newer = f"armed:{'3' * 32}:102:{SHA2}"
        self.seed(newer)
        code, out, text = self.run_cli("suspend", "--reason", "rollback", "--if-matches", env_overrides={"MARKER_EXPECT": own})
        self.assertEqual(code, 0, text)
        self.assertEqual(self.read_disk(), newer)

    # -- audited lift (C-10.3 & C-10.4) ---------------------------------------
    def test_lift_verifies_actor_decision_health_digests_revision_and_records_ict_evidence(self):
        standing = f"suspended:{'9' * 32}:100:{SHA1}:confirm_failed"
        self.seed(standing)
        baseline = self.make_baseline()
        code, out, text = self.run_cli(
            "lift",
            "--baseline", str(baseline),
            "--evidence", str(self.evidence),
            env_overrides={
                "RUN_ID": "202",
                "RUN_ATTEMPT": "1",
                "ACTOR": OWNER,
                "LIFTER": OWNER,
                "EXTRA_AUTHORIZERS": "",
                "DECISION": DECISION,
                "MARKER_EXPECT": standing,
                "HEALTH_OK": "true",
            },
        )
        self.assertEqual(code, 0, text)
        self.assertRegex(out["marker"], r"^clear:[0-9a-f]{32}:202$")
        self.assertEqual(self.read_disk(), out["marker"])
        ev = json.loads(self.evidence.read_text(encoding="utf-8"))
        self.assertEqual(ev["outcome"], "lifted")
        self.assertEqual(ev["lifter"], OWNER)
        self.assertEqual(ev["decision_issue"], "CHE-9878")
        self.assertEqual(ev["decision_comment"], "00000000-0000-0000-0000-000000000001")
        self.assertEqual(ev["marker_before"], standing)
        self.assertEqual(ev["marker_after"], out["marker"])
        self.assertEqual(ev["health"], "healthy")
        self.assertEqual(ev["revision"], SHA1)
        self.assertEqual(ev["backend_digest"], DIGEST1)
        self.assertEqual(ev["web_digest"], DIGEST2)
        self.assertRegex(ev["started_ict"], r"^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2} ICT$")
        self.assertRegex(ev["finished_ict"], r"^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2} ICT$")
        self.assertIn("ICT", self.summary.read_text(encoding="utf-8"))

    def test_lift_can_initialize_absent_host_marker_once_verified(self):
        self.marker_path.unlink(missing_ok=True)
        baseline = self.make_baseline()
        code, out, text = self.run_cli(
            "lift",
            "--baseline", str(baseline),
            "--evidence", str(self.evidence),
            env_overrides={
                "RUN_ID": "203",
                "RUN_ATTEMPT": "1",
                "ACTOR": OWNER,
                "LIFTER": OWNER,
                "DECISION": DECISION,
                "MARKER_EXPECT": "",
                "HEALTH_OK": "true",
            },
        )
        self.assertEqual(code, 0, text)
        self.assertTrue(self.read_disk().startswith("clear:"))
        ev = json.loads(self.evidence.read_text(encoding="utf-8"))
        self.assertEqual(ev["marker_before"], "absent")
        self.assertEqual(ev["outcome"], "lifted")

    def test_lift_refuses_bad_actor_decision_health_digest_rerun_or_changed_marker(self):
        standing = f"suspended:{'9' * 32}:100:{SHA1}:confirm_failed"
        good_baseline = self.make_baseline()
        bad_digest = self.make_baseline(backend_digest="not-a-digest")
        bad_sha = self.make_baseline(sha="short")

        base_env = {
            "RUN_ID": "204",
            "RUN_ATTEMPT": "1",
            "ACTOR": OWNER,
            "LIFTER": OWNER,
            "EXTRA_AUTHORIZERS": "ops-helper",
            "DECISION": DECISION,
            "MARKER_EXPECT": "",
            "HEALTH_OK": "true",
        }
        cases = [
            ("unlisted actor", {**base_env, "ACTOR": "stranger"}, good_baseline, standing),
            ("bot lifter", {**base_env, "ACTOR": "app[bot]", "LIFTER": "app[bot]", "EXTRA_AUTHORIZERS": "app[bot]"}, good_baseline, standing),
            ("rerun attempt 2", {**base_env, "RUN_ATTEMPT": "2"}, good_baseline, standing),
            ("missing decision", {**base_env, "DECISION": ""}, good_baseline, standing),
            ("decision missing comment uuid", {**base_env, "DECISION": "CHE-9878:not-a-uuid"}, good_baseline, standing),
            ("unhealthy c00", {**base_env, "HEALTH_OK": "false"}, good_baseline, standing),
            ("bad digest", base_env, bad_digest, standing),
            ("bad revision", base_env, bad_sha, standing),
            ("mismatched expected marker", {**base_env, "MARKER_EXPECT": f"suspended:{'0' * 32}:1:{SHA2}:other"}, good_baseline, standing),
            ("already clear", base_env, good_baseline, f"clear:{'c' * 32}:restore"),
        ]
        for label, env_ov, bl, seed_val in cases:
            with self.subTest(case=label):
                self.seed(seed_val)
                code, _, _ = self.run_cli("lift", "--baseline", str(bl), "--evidence", str(self.evidence), env_overrides=env_ov)
                self.assertNotEqual(code, 0, label)
                self.assertEqual(self.read_disk(), seed_val, label)
                ev = json.loads(self.evidence.read_text(encoding="utf-8"))
                self.assertEqual(ev["outcome"], "refused", label)


class WorkflowHostMarkerContractTests(unittest.TestCase):
    def setUp(self):
        self.text = WORKFLOW.read_text(encoding="utf-8")
        self.workflow = yaml.safe_load(self.text)
        self.jobs = self.workflow["jobs"]
        self.triggers = self.workflow.get("on", self.workflow.get(True))

    def test_workflow_dispatch_stays_within_github_ten_input_limit(self):
        inputs = self.triggers["workflow_dispatch"]["inputs"]
        self.assertLessEqual(len(inputs), 10, list(inputs))
        self.assertIn("lift_decision", inputs)

    def test_no_repo_variable_or_app_token_write_for_deploy_state(self):
        self.assertNotIn("actions/variables", self.text)
        self.assertNotIn("permission-actions-variables", self.text)
        self.assertNotIn("permission-variables", self.text)
        # Only candidate-preflight mints the read-only App token with GITHUB_TOKEN fallback.
        mint_jobs = [
            name for name, job in self.jobs.items()
            if any(str(s.get("uses", "")).startswith("actions/create-github-app-token@") for s in job.get("steps", []))
        ]
        self.assertEqual(mint_jobs, ["candidate-preflight"])
        mint_step = next(
            s for s in self.jobs["candidate-preflight"]["steps"]
            if str(s.get("uses", "")).startswith("actions/create-github-app-token@")
        )
        for key, perm in mint_step["with"].items():
            if key.startswith("permission-"):
                self.assertEqual(perm, "read", key)

    def test_pick_api_token_keeps_github_token_fallback(self):
        pick = PICK_TOKEN.read_text(encoding="utf-8")
        self.assertIn("FALLBACK_TOKEN", pick)
        self.assertIn("falling back to GITHUB_TOKEN", pick)
        preflight_steps = json.dumps(self.jobs["candidate-preflight"]["steps"])
        self.assertIn("deploy/cd/pick-api-token.sh", preflight_steps)
        self.assertIn("secrets.GITHUB_TOKEN", preflight_steps)

    def test_c00_jobs_wire_host_marker_and_lift(self):
        self.assertNotIn("lift", self.jobs)
        for name in ("deploy", "readback", "readback-confirm", "rollback"):
            self.assertIn(name, self.jobs)
            self.assertIn("deploy-marker.py", yaml.safe_dump(self.jobs[name]), name)
        self.assertIn("needs.deploy.outputs.decision == 'deploy'", self.jobs["readback"]["if"])
        rollback = self.jobs["rollback"]
        self.assertIn("needs.authorize-c00.result == 'success'", rollback["if"])
        self.assertIn("inputs.lift_decision != ''", rollback["if"])
        self.assertIn("github.ref == 'refs/heads/main'", rollback["if"])
        self.assertIn("github.run_attempt == 1", rollback["if"])
        rollback_step = next(s for s in rollback["steps"] if "rollback-failed-readback.sh" in s.get("run", ""))
        self.assertIn("inputs.lift_decision == ''", rollback_step["if"])
        lift_step = next(s for s in rollback["steps"] if "deploy-marker.py lift" in s.get("run", ""))
        self.assertIn("inputs.lift_decision != ''", lift_step["if"])


if __name__ == "__main__":
    unittest.main(verbosity=2)
