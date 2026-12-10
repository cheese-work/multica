#!/usr/bin/env python3
"""Controller admission must fence stale observations before runtime mutation."""
import json
import fcntl
import os
from pathlib import Path
import re
import signal
import subprocess
import tempfile
import time
import unittest
import yaml

ROOT = Path(__file__).resolve().parents[2]
CONTROLLER = ROOT / "deploy/cd/cutover.sh"
CONFIRM = ROOT / "deploy/cd/post-deploy-confirm.sh"
READBACK = ROOT / "deploy/cd/post-deploy-readback.sh"
SHA = "a" * 40


def committed(run):
    # Preserve the existing manifest image references and add the resolved IDs.
    return {"active_colour": "blue", "generation": f"{run}-1-{SHA}",
            "observation_owner": f"{run}-1", "source_sha": SHA,
            "image_tuple": {"backend": "example/backend@sha256:" + "b" * 64,
                            "web": "example/web@sha256:" + "c" * 64},
            "image_id_tuple": {"backend": "sha256:" + "b" * 64, "web": "sha256:" + "c" * 64},
            "container_tuple": {"backend": "d" * 64, "frontend": "e" * 64},
            "migration_ledger_version": "1", "minimum_rollback_version": "1",
            "router_generation_colour": "blue"}


class OwnershipTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.state = self.root / "state"
        self.state.mkdir()
        self.compose = self.root / "compose"
        self.compose.mkdir()
        self.bin = self.root / "bin"
        self.bin.mkdir()
        docker = self.bin / "docker"
        docker.write_text(f'#!/bin/sh\necho "$*" >> "{self.root}/docker-calls"\nexit 1\n')
        docker.chmod(0o755)

    def rollback(self, state, generation="123-1-" + SHA, owner="123-1"):
        state_path = self.state / "cutover-state.json"
        state_path.write_text(json.dumps(state))
        before = state_path.read_bytes()
        args = ["bash", str(CONTROLLER), "rollback", "--compose-dir", str(self.compose),
                "--state-dir", str(self.state), "--generation", generation, "--observation", owner]
        env = {**os.environ, "PATH": str(self.bin) + os.pathsep + os.environ["PATH"]}
        result = subprocess.run(args, env=env, text=True, capture_output=True, cwd=ROOT)
        self.assertEqual(state_path.read_bytes(), before)
        self.assertFalse((self.root / "docker-calls").exists())
        return result

    def test_stale_same_sha_owner_is_non_actionable(self):
        state = committed(124)
        result = self.rollback(state)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn("stale", (result.stdout + result.stderr).lower())

    def test_legacy_state_cannot_authorize_rollback(self):
        result = self.rollback({"active_colour": "blue"})
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn("unknown argument", result.stderr)

    def test_invalid_owner_cannot_authorize_rollback(self):
        state = {"active_colour": "blue", "generation": "123-1-" + SHA,
                 "observation_owner": "123-1", "source_sha": SHA}
        result = self.rollback(state, owner="../other")
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn("unknown argument", result.stderr)

    def test_validator_process_error_is_not_a_stale_receipt(self):
        node = self.bin / "node"
        node.write_text("#!/bin/sh\nexit 3\n")
        node.chmod(0o755)
        result = self.rollback(committed(123))
        self.assertNotEqual(result.returncode, 0)

    def test_incomplete_matching_authority_cannot_authorize_rollback(self):
        # Equality alone is not a committed container/image/route tuple.
        state = {"active_colour": "blue", "generation": "123-1-" + SHA,
                 "observation_owner": "123-1", "source_sha": SHA}
        result = self.rollback(state)
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn("unknown argument", result.stderr)

    def test_malformed_committed_identity_cannot_authorize_rollback(self):
        for field in ("container_tuple", "image_id_tuple", "image_tuple", "source_sha",
                      "router_generation_colour", "minimum_rollback_version"):
            with self.subTest(field=field):
                state = committed(123)
                state.pop(field)
                result = self.rollback(state)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("malformed committed authority", result.stderr)

        for field in ("source_sha", "observation_owner"):
            with self.subTest(field=field, type="array"):
                state = committed(123)
                state[field] = [state[field]]
                result = self.rollback(state)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("malformed committed authority", result.stderr)

    def test_current_owner_reaches_controller_preflight(self):
        (self.state / "cutover-state.json").write_text(json.dumps(committed(123)))
        self.identity_docker()
        env = {**os.environ, "PATH": str(self.bin) + os.pathsep + os.environ["PATH"],
               "CUTOVER_DATABASE_URL": "postgres://fixture"}
        args = ["bash", str(CONTROLLER), "rollback", "--compose-dir", str(self.compose),
                "--state-dir", str(self.state), "--generation", "123-1-" + SHA,
                "--observation", "123-1"]
        result = subprocess.run(args, env=env, text=True, capture_output=True, cwd=ROOT)
        self.assertNotIn("unknown argument", result.stderr)
        self.assertTrue((self.root / "docker-calls").exists(), result.stdout + result.stderr)
        self.assertIn("active owner identity verified", result.stdout)

    def identity_docker(self, backend_image="sha256:" + "b" * 64):
        docker = self.bin / "docker"
        docker.write_text(f'''#!/bin/sh
echo "$*" >> "{self.root}/docker-calls"
case "$*" in
  *"ps --all -q backend-blue"*) echo {"d" * 64};;
  *"ps --all -q frontend-blue"*) echo {"e" * 64};;
  *"inspect --format"*{"d" * 64}*) echo "{"d" * 64} {backend_image}";;
  *"inspect --format"*{"e" * 64}*) echo "{"e" * 64} sha256:{"c" * 64}";;
  *) exit 1;;
esac
''')
        docker.chmod(0o755)

    def test_changed_active_image_refuses_before_mutation(self):
        (self.state / "cutover-state.json").write_text(json.dumps(committed(123)))
        self.identity_docker("sha256:" + "f" * 64)
        env = {**os.environ, "PATH": str(self.bin) + os.pathsep + os.environ["PATH"],
               "CUTOVER_DATABASE_URL": "postgres://fixture"}
        result = subprocess.run(["bash", str(CONTROLLER), "rollback", "--compose-dir", str(self.compose),
                                 "--state-dir", str(self.state), "--generation", "123-1-" + SHA,
                                 "--observation", "123-1"], env=env, cwd=ROOT, text=True, capture_output=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("active owner identity", result.stderr)
        calls = (self.root / "docker-calls").read_text()
        self.assertNotRegex(calls, r"\b(stop|start|up|down)\b")

    def test_rollback_rechecks_owner_after_waiting_for_deploy_lock(self):
        state_path = self.state / "cutover-state.json"
        state_path.write_text(json.dumps(committed(123)))
        lock = (self.state / "deploy.lock").open("w")
        self.addCleanup(lock.close)
        fcntl.flock(lock, fcntl.LOCK_EX)
        # Signal immediately before entering the actual flock, while this test
        # holds the same inode. This proves the old invocation has reached the
        # lock boundary before the owner changes.
        ready = self.root / "waiting"
        flock = self.bin / "flock"
        flock.write_text(f'#!/bin/sh\necho ready > "{ready}"\nexec /usr/bin/flock "$@"\n')
        flock.chmod(0o755)
        env = {**os.environ, "PATH": str(self.bin) + os.pathsep + os.environ["PATH"],
               "CUTOVER_DATABASE_URL": "postgres://fixture", "CUTOVER_LOCK_WAIT_SECONDS": "10"}
        args = ["bash", str(CONTROLLER), "rollback", "--compose-dir", str(self.compose),
                "--state-dir", str(self.state), "--generation", "123-1-" + SHA,
                "--observation", "123-1"]
        proc = subprocess.Popen(args, env=env, cwd=ROOT, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        try:
            import time
            deadline = time.monotonic() + 10
            while not ready.exists() and proc.poll() is None and time.monotonic() < deadline:
                time.sleep(0.01)
            self.assertTrue(ready.exists(), "controller never reached deploy.lock")
            self.assertIsNone(proc.poll(), "controller passed a lock held by the test")
            state_path.write_text(json.dumps(committed(124)))
            before = state_path.read_bytes()
            fcntl.flock(lock, fcntl.LOCK_UN)
            stdout, stderr = proc.communicate(timeout=10)
            self.assertEqual(proc.returncode, 0, stdout + stderr)
            self.assertIn("stale", (stdout + stderr).lower())
            self.assertEqual(state_path.read_bytes(), before)
            self.assertFalse((self.root / "docker-calls").exists())
        finally:
            fcntl.flock(lock, fcntl.LOCK_UN)
            if proc.poll() is None:
                proc.kill()
                proc.communicate(timeout=10)

    def test_stale_same_sha_confirm_never_captures_or_touches_marker(self):
        current = committed(124)
        (self.state / "cutover-state.json").write_text(json.dumps(current))
        bash = self.bin / "bash"
        bash.write_text(f'#!/bin/sh\necho "$*" >> "{self.root}/capture-calls"\nexit 9\n')
        bash.chmod(0o755)
        markers = ["clear:" + "a" * 32 + ":restore",
                   "armed:" + "b" * 32 + ":123:" + SHA,
                   "armed:" + "c" * 32 + ":124:" + SHA,
                   "suspended:" + "d" * 32 + ":124:" + SHA + ":recovery"]
        marker = self.root / "marker"
        output = self.root / "output"
        for value in markers:
            with self.subTest(marker=value.split(":", 1)[0]):
                marker.write_text(value + "\n")
                output.write_text("")
                env = {**os.environ, "PATH": str(self.bin) + os.pathsep + os.environ["PATH"],
                       "C00_CUTOVER_STATE_DIR": str(self.state), "C00_STATE_DIR": str(self.root),
                       "C00_ROUTER_STATE_DIR": str(self.root / "router"),
                       "C00_COMPOSE_DIR": str(self.compose), "C00_MARKER_FILE": str(marker),
                       "DEPLOY_GENERATION": "123-1-" + SHA, "GITHUB_OUTPUT": str(output)}
                result = subprocess.run(["/bin/bash", str(CONFIRM), "check", SHA, "1", "0", "123-1"],
                                        cwd=ROOT, env=env, text=True, capture_output=True)
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                values = dict(line.split("=", 1) for line in output.read_text().splitlines())
                self.assertEqual(values, {"confirmed": "false", "superseded": "true"})
                self.assertEqual(marker.read_text(), value + "\n")
                self.assertFalse((self.root / "capture-calls").exists())
                self.assertFalse((self.root / "docker-calls").exists())

    def test_confirm_refuses_missing_or_malformed_authority_before_capture(self):
        bash = self.bin / "bash"
        bash.write_text(f'#!/bin/sh\necho called >> "{self.root}/capture-calls"\nexit 9\n')
        bash.chmod(0o755)
        output = self.root / "output"
        env = {**os.environ, "PATH": str(self.bin) + os.pathsep + os.environ["PATH"],
               "C00_CUTOVER_STATE_DIR": str(self.state), "C00_STATE_DIR": str(self.root),
               "C00_ROUTER_STATE_DIR": str(self.root / "router"), "C00_COMPOSE_DIR": str(self.compose),
               "DEPLOY_GENERATION": "123-1-" + SHA, "GITHUB_OUTPUT": str(output)}
        for state in (None, {"active_colour": "blue"}, {**committed(123), "source_sha": [SHA]}):
            with self.subTest(state=state):
                path = self.state / "cutover-state.json"
                if state is None:
                    path.unlink(missing_ok=True)
                else:
                    path.write_text(json.dumps(state))
                output.write_text("")
                result = subprocess.run(["/bin/bash", str(CONFIRM), "check", SHA, "1", "0", "123-1"],
                                        cwd=ROOT, env=env, text=True, capture_output=True)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(dict(line.split("=", 1) for line in output.read_text().splitlines()),
                                 {"confirmed": "false", "superseded": "false"})
                self.assertFalse((self.root / "capture-calls").exists())

    def test_confirm_rechecks_owner_when_capture_fails(self):
        state_path = self.state / "cutover-state.json"
        output = self.root / "output"
        marker = self.root / "marker"
        marker.write_text("unchanged\n")
        script = self.bin / "bash"
        env = {**os.environ, "PATH": str(self.bin) + os.pathsep + os.environ["PATH"],
               "C00_CUTOVER_STATE_DIR": str(self.state), "C00_STATE_DIR": str(self.root),
               "C00_ROUTER_STATE_DIR": str(self.root), "C00_COMPOSE_DIR": str(self.compose),
               "C00_MARKER_FILE": str(marker), "DEPLOY_GENERATION": "123-1-" + SHA,
               "GITHUB_OUTPUT": str(output)}
        for next_state, stale in ((committed(124), True), (committed(123), False), ({"active_colour": "blue"}, False)):
            with self.subTest(stale=stale, state=next_state):
                state_path.write_text(json.dumps(committed(123)))
                script.write_text(f'''#!/bin/sh
echo '{json.dumps(next_state)}' > '{state_path}'
exit 1
''')
                script.chmod(0o755)
                output.write_text("")
                result = subprocess.run(["/bin/bash", str(CONFIRM), "check", SHA, "1", "0", "123-1", "manifest"],
                                        cwd=ROOT, env=env, text=True, capture_output=True)
                self.assertEqual(result.returncode == 0, stale, result.stdout + result.stderr)
                values = dict(line.split("=", 1) for line in output.read_text().splitlines())
                self.assertEqual(values, {"confirmed": "false", "superseded": str(stale).lower()})
                self.assertEqual(marker.read_text(), "unchanged\n")
                self.assertFalse((self.root / "docker-calls").exists())

    def test_cancelled_confirm_is_not_converted_to_superseded(self):
        state_path = self.state / "cutover-state.json"
        state_path.write_text(json.dumps(committed(123)))
        ready = self.root / "capture-ready"
        script = self.bin / "bash"
        script.write_text(f'''#!/bin/sh
echo '{json.dumps(committed(124))}' > '{state_path}'
touch '{ready}'
exec sleep 30
''')
        script.chmod(0o755)
        output = self.root / "output"
        output.touch()
        env = {**os.environ, "PATH": str(self.bin) + os.pathsep + os.environ["PATH"],
               "C00_CUTOVER_STATE_DIR": str(self.state), "C00_STATE_DIR": str(self.root),
               "C00_ROUTER_STATE_DIR": str(self.root), "C00_COMPOSE_DIR": str(self.compose),
               "DEPLOY_GENERATION": "123-1-" + SHA, "GITHUB_OUTPUT": str(output)}
        proc = subprocess.Popen(["/bin/bash", str(CONFIRM), "check", SHA, "1", "0", "123-1", "manifest"],
                                cwd=ROOT, env=env, text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                                start_new_session=True)
        try:
            deadline = time.monotonic() + 10
            while not ready.exists() and proc.poll() is None and time.monotonic() < deadline:
                time.sleep(0.01)
            self.assertTrue(ready.exists())
            os.killpg(proc.pid, signal.SIGTERM)
            stdout, stderr = proc.communicate(timeout=10)
            self.assertNotEqual(proc.returncode, 0, stdout + stderr)
            self.assertEqual(dict(line.split("=", 1) for line in output.read_text().splitlines()),
                             {"confirmed": "false", "superseded": "false"})
        finally:
            if proc.poll() is None:
                os.killpg(proc.pid, signal.SIGKILL)
                proc.communicate(timeout=10)

    def test_confirm_checks_owner_after_waiting_for_deploy_lock(self):
        state_path = self.state / "cutover-state.json"
        state_path.write_text(json.dumps(committed(123)))
        lock = (self.state / "deploy.lock").open("w")
        self.addCleanup(lock.close)
        fcntl.flock(lock, fcntl.LOCK_EX)
        ready = self.root / "waiting"
        flock = self.bin / "flock"
        flock.write_text(f'#!/bin/sh\necho ready > "{ready}"\nexec /usr/bin/flock "$@"\n')
        flock.chmod(0o755)
        bash = self.bin / "bash"
        bash.write_text(f'#!/bin/sh\necho called >> "{self.root}/capture-calls"\nexit 9\n')
        bash.chmod(0o755)
        output = self.root / "output"
        env = {**os.environ, "PATH": str(self.bin) + os.pathsep + os.environ["PATH"],
               "C00_CUTOVER_STATE_DIR": str(self.state), "C00_STATE_DIR": str(self.root),
               "C00_ROUTER_STATE_DIR": str(self.root / "router"), "C00_COMPOSE_DIR": str(self.compose),
               "DEPLOY_GENERATION": "123-1-" + SHA, "GITHUB_OUTPUT": str(output)}
        proc = subprocess.Popen(["/bin/bash", str(CONFIRM), "check", SHA, "1", "0", "123-1"],
                                cwd=ROOT, env=env, text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        try:
            deadline = time.monotonic() + 10
            while not ready.exists() and proc.poll() is None and time.monotonic() < deadline:
                time.sleep(0.01)
            self.assertTrue(ready.exists(), "confirm never reached deploy.lock")
            self.assertIsNone(proc.poll())
            state_path.write_text(json.dumps(committed(124)))
            fcntl.flock(lock, fcntl.LOCK_UN)
            stdout, stderr = proc.communicate(timeout=10)
            self.assertEqual(proc.returncode, 0, stdout + stderr)
            self.assertEqual(dict(line.split("=", 1) for line in output.read_text().splitlines()),
                             {"confirmed": "false", "superseded": "true"})
            self.assertFalse((self.root / "capture-calls").exists())
        finally:
            fcntl.flock(lock, fcntl.LOCK_UN)
            if proc.poll() is None:
                proc.kill()
                proc.communicate(timeout=10)

    def test_stale_same_sha_readback_never_arms_an_observer(self):
        current = committed(124)
        (self.state / "cutover-state.json").write_text(json.dumps(current))
        bash = self.bin / "bash"
        bash.write_text(f'#!/bin/sh\ncase "$1" in\n'
                        f'  *ab-health-check.sh) exit 0;;\n'
                        f'  *capture-remote-baseline.sh) echo \'{{"application_sha":"{SHA}"}}\' > "$2"; exit 0;;\n'
                        f'esac\nexit 9\n')
        bash.chmod(0o755)
        node = self.bin / "node"
        node.write_text(f'#!/bin/sh\ncase "$1:$2" in *health-window.mjs:arm) '
                        f'echo armed >> "{self.root}/arm-calls"; exit 9;; esac\nexec /usr/bin/node "$@"\n')
        node.chmod(0o755)
        output = self.root / "output"
        output.write_text("")
        env = {**os.environ, "PATH": str(self.bin) + os.pathsep + os.environ["PATH"],
               "C00_CUTOVER_STATE_DIR": str(self.state), "C00_STATE_DIR": str(self.root),
               "C00_ROUTER_STATE_DIR": str(self.root / "router"), "C00_COMPOSE_DIR": str(self.compose),
               "OBSERVATION_ID": "123-1", "DEPLOY_GENERATION": "123-1-" + SHA,
               "GITHUB_OUTPUT": str(output)}
        result = subprocess.run(["/bin/bash", str(READBACK), SHA, "0"], cwd=ROOT,
                                env=env, text=True, capture_output=True)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn("superseded=true", output.read_text())

    def test_readback_rechecks_owner_when_health_fails(self):
        state_path = self.state / "cutover-state.json"
        output = self.root / "output"
        script = self.bin / "bash"
        env = {**os.environ, "PATH": str(self.bin) + os.pathsep + os.environ["PATH"],
               "C00_CUTOVER_STATE_DIR": str(self.state), "C00_STATE_DIR": str(self.root),
               "C00_ROUTER_STATE_DIR": str(self.root), "C00_COMPOSE_DIR": str(self.compose),
               "DEPLOY_GENERATION": "123-1-" + SHA, "OBSERVATION_ID": "123-1",
               "READBACK_RETRY_SECONDS": "1", "GITHUB_OUTPUT": str(output)}
        for next_state, stale in ((committed(124), True), (committed(123), False), ({"active_colour": "blue"}, False)):
            with self.subTest(stale=stale, state=next_state):
                state_path.write_text(json.dumps(committed(123)))
                script.write_text(f'''#!/bin/sh
echo '{json.dumps(next_state)}' > '{state_path}'
exit 1
''')
                script.chmod(0o755)
                output.write_text("")
                result = subprocess.run(["/bin/bash", str(READBACK), SHA, "0"], cwd=ROOT, env=env,
                                        text=True, capture_output=True)
                self.assertEqual(result.returncode == 0, stale, result.stdout + result.stderr)
                self.assertEqual(output.read_text().strip(), "superseded=true" if stale else "")
                self.assertFalse((self.root / "health-observer").exists())
                self.assertFalse((self.root / "docker-calls").exists())

    def test_cancelled_readback_is_not_converted_to_superseded(self):
        state_path = self.state / "cutover-state.json"
        state_path.write_text(json.dumps(committed(123)))
        ready = self.root / "health-ready"
        script = self.bin / "bash"
        script.write_text(f'''#!/bin/sh
echo '{json.dumps(committed(124))}' > '{state_path}'
touch '{ready}'
exec sleep 30
''')
        script.chmod(0o755)
        output = self.root / "output"
        output.touch()
        env = {**os.environ, "PATH": str(self.bin) + os.pathsep + os.environ["PATH"],
               "C00_CUTOVER_STATE_DIR": str(self.state), "C00_STATE_DIR": str(self.root),
               "C00_ROUTER_STATE_DIR": str(self.root), "C00_COMPOSE_DIR": str(self.compose),
               "DEPLOY_GENERATION": "123-1-" + SHA, "OBSERVATION_ID": "123-1", "GITHUB_OUTPUT": str(output)}
        proc = subprocess.Popen(["/bin/bash", str(READBACK), SHA, "90"], cwd=ROOT, env=env,
                                text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE, start_new_session=True)
        try:
            deadline = time.monotonic() + 10
            while not ready.exists() and proc.poll() is None and time.monotonic() < deadline:
                time.sleep(0.01)
            self.assertTrue(ready.exists())
            os.killpg(proc.pid, signal.SIGTERM)
            stdout, stderr = proc.communicate(timeout=10)
            self.assertNotEqual(proc.returncode, 0, stdout + stderr)
            self.assertEqual(output.read_text(), "")
        finally:
            if proc.poll() is None:
                os.killpg(proc.pid, signal.SIGKILL)
                proc.communicate(timeout=10)
        self.assertFalse((self.root / "arm-calls").exists())
        self.assertFalse((self.root / "health-observer").exists())

    def observer_fixture(self):
        (self.state / "cutover-state.json").write_text(json.dumps(committed(123)))
        docker = self.bin / "docker"
        docker.write_text(f'#!/bin/sh\nprintf "%s\\n%s\\n" {"d" * 64} {"e" * 64}\n')
        docker.chmod(0o755)
        health = self.root / "health.sh"
        health.write_text("#!/bin/sh\nexit 0\n")
        live = self.root / "live.sh"
        live.write_text(f"#!/bin/sh\nprintf '%s' {SHA}\n")
        obs = self.root / "observer"
        output = self.root / "output"
        output.write_text("")
        args = ["node", str(ROOT / "deploy/cd/health-window.mjs"), "arm", "--dir", str(obs),
                "--id", "123-1", "--sha", SHA, "--window", "900", "--interval", "10",
                "--generation", "123-1-" + SHA,
                "--verify-seconds", "0", "--compose-dir", str(self.compose),
                "--cutover-state-dir", str(self.state), "--router-state-dir", str(self.root),
                "--health-script", str(health), "--live-sha-script", str(live)]
        env = {**os.environ, "PATH": str(self.bin) + os.pathsep + os.environ["PATH"],
               "HW_NOW": "1700000000", "GITHUB_OUTPUT": str(output)}
        return obs, output, args, env

    def test_retry_after_same_sha_owner_change_does_not_touch_journal(self):
        obs, output, args, env = self.observer_fixture()
        first = subprocess.run(args, env=env, text=True, capture_output=True, cwd=ROOT)
        self.assertNotEqual(first.returncode, 0)
        before = {p.relative_to(obs): p.read_bytes() for p in obs.rglob("*") if p.is_file()}
        (self.state / "cutover-state.json").write_text(json.dumps(committed(124)))
        output.write_text("")
        retry = subprocess.run(args, env=env, text=True, capture_output=True, cwd=ROOT)
        self.assertEqual(retry.returncode, 3, retry.stdout + retry.stderr)
        self.assertEqual(output.read_text(), "")
        self.assertEqual({p.relative_to(obs): p.read_bytes() for p in obs.rglob("*") if p.is_file()}, before)

    def test_arm_rechecks_owner_after_waiting_for_deploy_lock(self):
        obs, output, args, env = self.observer_fixture()
        lock = (self.state / "deploy.lock").open("w")
        self.addCleanup(lock.close)
        fcntl.flock(lock, fcntl.LOCK_EX)
        ready = self.root / "arm-waiting"
        flock = self.bin / "flock"
        flock.write_text(f'#!/bin/sh\necho ready > "{ready}"\nexec /usr/bin/flock "$@"\n')
        flock.chmod(0o755)
        proc = subprocess.Popen(args, env=env, cwd=ROOT, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        try:
            deadline = time.monotonic() + 30
            while not ready.exists() and proc.poll() is None and time.monotonic() < deadline:
                time.sleep(0.01)
            self.assertTrue(ready.exists(), "arm did not reach deploy.lock")
            self.assertIsNone(proc.poll())
            (self.state / "cutover-state.json").write_text(json.dumps(committed(124)))
            fcntl.flock(lock, fcntl.LOCK_UN)
            stdout, stderr = proc.communicate(timeout=30)
            self.assertEqual(proc.returncode, 3, stdout + stderr)
            self.assertFalse(obs.exists())
            self.assertEqual(output.read_text(), "")
        finally:
            fcntl.flock(lock, fcntl.LOCK_UN)
            if proc.poll() is None:
                proc.kill()
                proc.communicate(timeout=10)

    def test_timer_does_not_sample_a_superseded_same_sha_owner(self):
        obs, output, args, env = self.observer_fixture()
        first = subprocess.run(args, env=env, text=True, capture_output=True, cwd=ROOT)
        self.assertNotEqual(first.returncode, 0)
        before = {p.relative_to(obs): p.read_bytes() for p in obs.rglob("*") if p.is_file()}
        (self.state / "cutover-state.json").write_text(json.dumps(committed(124)))
        env["HW_NOW"] = "1700000011"
        env["INVOCATION_ID"] = "timer-fixture"
        tick = subprocess.run(["node", str(ROOT / "deploy/cd/health-window.mjs"), "tick",
                               "--dir", str(obs), "--source", "timer"],
                              env=env, text=True, capture_output=True, cwd=ROOT)
        self.assertEqual(tick.returncode, 0, tick.stdout + tick.stderr)
        self.assertEqual({p.relative_to(obs): p.read_bytes() for p in obs.rglob("*") if p.is_file()}, before)

    def test_same_operation_retry_preserves_t0_and_failed_sample(self):
        # The existing observer CLI must eventually be bound to generation
        # authority too; this regression isolates the retry invariant.
        obs, output, args, env = self.observer_fixture()
        first = subprocess.run(args, env=env, text=True, capture_output=True, cwd=ROOT)
        self.assertNotEqual(first.returncode, 0)  # no timer sample
        journal = obs / "123-1" / "samples.jsonl"
        row = json.loads(journal.read_text())
        row["ok"] = False
        row["detail"] = "recorded failure"
        journal.write_text(json.dumps(row) + "\n")
        meta = (obs / "123-1" / "meta.json").read_bytes()
        before = journal.read_bytes()
        output.write_text("")
        env["HW_NOW"] = "1700000060"
        retry = subprocess.run(args, env=env, text=True, capture_output=True, cwd=ROOT)
        self.assertNotEqual(retry.returncode, 0)
        self.assertNotIn("already exists", retry.stderr)
        self.assertIn("recorded failure", retry.stderr)
        self.assertEqual((obs / "123-1" / "meta.json").read_bytes(), meta)
        self.assertEqual(journal.read_bytes(), before)

    def test_same_operation_retry_reuses_healthy_journal(self):
        obs, output, args, env = self.observer_fixture()
        first = subprocess.run(args, env=env, text=True, capture_output=True, cwd=ROOT)
        self.assertNotEqual(first.returncode, 0)  # no timer sample yet
        env["HW_NOW"] = "1700000011"
        env["INVOCATION_ID"] = "timer-fixture"
        tick = subprocess.run(["node", str(ROOT / "deploy/cd/health-window.mjs"), "tick",
                               "--dir", str(obs), "--source", "timer"],
                              env=env, text=True, capture_output=True, cwd=ROOT)
        self.assertEqual(tick.returncode, 0, tick.stdout + tick.stderr)
        meta = (obs / "123-1" / "meta.json").read_bytes()
        journal = (obs / "123-1" / "samples.jsonl").read_bytes()
        output.write_text("")
        retry = subprocess.run(args, env=env, text=True, capture_output=True, cwd=ROOT)
        self.assertEqual(retry.returncode, 0, retry.stdout + retry.stderr)
        self.assertIn("observation=123-1", output.read_text())
        self.assertIn("t0=1700000000", output.read_text())
        self.assertEqual((obs / "123-1" / "meta.json").read_bytes(), meta)
        self.assertEqual((obs / "123-1" / "samples.jsonl").read_bytes(), journal)

        # A matching journal cannot authorize a retry after a container is replaced.
        docker = self.bin / "docker"
        docker.write_text(f'#!/bin/sh\nprintf "%s\\n%s\\n" {"d" * 64} {"f" * 64}\n')
        docker.chmod(0o755)
        output.write_text("")
        changed = subprocess.run(args, env=env, text=True, capture_output=True, cwd=ROOT)
        self.assertNotEqual(changed.returncode, 0, changed.stdout + changed.stderr)
        self.assertEqual(output.read_text(), "")
        self.assertEqual((obs / "123-1" / "samples.jsonl").read_bytes(), journal)

    def test_retry_rejects_conflicting_window_or_active_journal_without_mutation(self):
        for conflict in ("interval", "active"):
            with self.subTest(conflict=conflict):
                obs, output, args, env = self.observer_fixture()
                first = subprocess.run(args, env=env, text=True, capture_output=True, cwd=ROOT)
                self.assertNotEqual(first.returncode, 0)
                if conflict == "interval":
                    args[args.index("--interval") + 1] = "30"
                else:
                    (obs / "active").write_text("other\n")
                before = {p.relative_to(obs): p.read_bytes() for p in obs.rglob("*") if p.is_file()}
                output.write_text("")
                retry = subprocess.run(args, env=env, text=True, capture_output=True, cwd=ROOT)
                self.assertNotEqual(retry.returncode, 0, retry.stdout + retry.stderr)
                self.assertEqual(output.read_text(), "")
                self.assertEqual({p.relative_to(obs): p.read_bytes() for p in obs.rglob("*") if p.is_file()}, before)
                import shutil
                shutil.rmtree(obs)

    def test_only_full_owner_journal_can_emit_confirmed(self):
        (self.state / "cutover-state.json").write_text(json.dumps(committed(123)))
        journal_dir = self.root / "health-observer" / "123-1"
        journal_dir.mkdir(parents=True)
        (journal_dir.parent / "active").write_text("123-1\n")
        t0 = 1700000000
        containers = ["d" * 64, "e" * 64]
        (journal_dir / "meta.json").write_text(json.dumps({
            "id": "123-1", "sha": SHA, "generation": "123-1-" + SHA,
            "t0": t0, "window": 900, "interval": 10, "colour": "blue", "containers": containers,
            "cutover_state_dir": str(self.state), "compose_dir": str(self.compose),
        }))
        rows = [{"kind": "sample", "slot": i, "scheduled": t0 + 10 * i,
                 "start": t0 + 10 * i, "source": "arm" if i == 0 else "timer",
                 "invocation": "timer-fixture", "ok": True, "colour": "blue", "containers": containers}
                for i in range(91)]
        backend_digest = "sha256:" + "b" * 64
        web_digest = "sha256:" + "c" * 64
        manifest = self.root / "manifest.json"
        manifest.write_text(json.dumps({"image_digests": {"backend": backend_digest, "web": web_digest}}))
        live = json.dumps({"application_sha": SHA, "images": {
            "backend": {"digest": backend_digest}, "web": {"digest": web_digest}}})
        script = self.bin / "bash"
        script.write_text(f'''#!/bin/sh
case "$1" in
  *capture-remote-baseline.sh) echo '{live}' > "$2" ;;
  *ab-health-check.sh) exit 0 ;;
  *restart-count.sh) echo 0 ;;
  *) exit 9 ;;
esac
''')
        script.chmod(0o755)
        docker = self.bin / "docker"
        docker.write_text(f'''#!/bin/sh
case "$1" in
  events) exit 0 ;;
  compose) printf '%s\\n%s\\n' {'d' * 64} {'e' * 64} ;;
  inspect) case "$4" in
    {'d' * 64}) echo '{'d' * 64} sha256:{'b' * 64}' ;;
    {'e' * 64}) echo '{'e' * 64} sha256:{'c' * 64}' ;;
    *) exit 1 ;;
  esac ;;
  *) exit 1 ;;
esac
''')
        docker.chmod(0o755)
        output = self.root / "confirm-output"
        env = {**os.environ, "PATH": str(self.bin) + os.pathsep + os.environ["PATH"],
               "C00_CUTOVER_STATE_DIR": str(self.state), "C00_STATE_DIR": str(self.root),
               "C00_ROUTER_STATE_DIR": str(self.root), "C00_COMPOSE_DIR": str(self.compose),
               "DEPLOY_GENERATION": "123-1-" + SHA, "GITHUB_OUTPUT": str(output)}
        for complete in (True, False):
            with self.subTest(complete=complete):
                (journal_dir / "samples.jsonl").write_text("".join(json.dumps(row) + "\n" for row in (rows if complete else rows[:-1])))
                output.write_text("")
                result = subprocess.run(["/bin/bash", str(CONFIRM), "check", SHA, str(t0), "0", "123-1", str(manifest)],
                                        env=env, text=True, capture_output=True, cwd=ROOT)
                values = dict(line.split("=", 1) for line in output.read_text().splitlines())
                self.assertEqual(result.returncode == 0, complete, result.stdout + result.stderr)
                self.assertEqual(values.get("confirmed"), "true" if complete else "false")
                self.assertEqual(values.get("superseded"), "false")

        # A complete journal is insufficient if its time base or identity is wrong.
        (journal_dir / "samples.jsonl").write_text("".join(json.dumps(row) + "\n" for row in rows))
        original = json.loads((journal_dir / "meta.json").read_text())
        for field, invalid in (("t0", t0 + 1), ("window", 10), ("generation", "124-1-" + SHA),
                               ("cutover_state_dir", str(self.root / "other")),
                               ("containers", ["d" * 64, "f" * 64])):
            with self.subTest(field=field):
                (journal_dir / "meta.json").write_text(json.dumps({**original, field: invalid}))
                output.write_text("")
                result = subprocess.run(["/bin/bash", str(CONFIRM), "check", SHA, str(t0), "0", "123-1", str(manifest)],
                                        env=env, text=True, capture_output=True, cwd=ROOT)
                self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
                values = dict(line.split("=", 1) for line in output.read_text().splitlines())
                self.assertEqual(values, {"confirmed": "false", "superseded": "false"})

        (journal_dir / "meta.json").write_text(json.dumps(original))
        for invalid_sample in ({**rows[1], "start": "not-a-number"}, {**rows[1], "invocation": 123}):
            with self.subTest(invalid_sample=invalid_sample):
                invalid_rows = list(rows)
                invalid_rows[1] = invalid_sample
                (journal_dir / "samples.jsonl").write_text("".join(json.dumps(row) + "\n" for row in invalid_rows))
                output.write_text("")
                result = subprocess.run(["/bin/bash", str(CONFIRM), "check", SHA, str(t0), "0", "123-1", str(manifest)],
                                        env=env, text=True, capture_output=True, cwd=ROOT)
                self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertEqual(dict(line.split("=", 1) for line in output.read_text().splitlines()),
                                 {"confirmed": "false", "superseded": "false"})

        # A new same-SHA owner committing during capture wins over this proof.
        (journal_dir / "meta.json").write_text(json.dumps(original))
        (journal_dir / "samples.jsonl").write_text("".join(json.dumps(row) + "\n" for row in rows))
        script.write_text(f'''#!/bin/sh
case "$1" in
  *capture-remote-baseline.sh) echo '{live}' > "$2"; echo '{json.dumps(committed(124))}' > '{self.state / "cutover-state.json"}' ;;
  *ab-health-check.sh) exit 0 ;;
  *restart-count.sh) echo 0 ;;
  *) exit 9 ;;
esac
''')
        output.write_text("")
        result = subprocess.run(["/bin/bash", str(CONFIRM), "check", SHA, str(t0), "0", "123-1", str(manifest)],
                                env=env, text=True, capture_output=True, cwd=ROOT)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(dict(line.split("=", 1) for line in output.read_text().splitlines()),
                         {"confirmed": "false", "superseded": "true"})


class WorkflowConfirmationTests(unittest.TestCase):
    def setUp(self):
        self.jobs = yaml.safe_load((ROOT / ".github/workflows/cd-deploy.yml").read_text())["jobs"]

    @staticmethod
    def evaluate(expression, values):
        expression = re.sub(r"(?:needs|steps|github|inputs)\.[A-Za-z0-9_.-]+",
                            lambda match: repr(values.get(match.group(), "")), expression)
        expression = expression.replace("always()", "True").replace("success()", "True")
        expression = expression.replace("&&", " and ").replace("||", " or ")
        return bool(eval(expression, {"__builtins__": {}, "startsWith": lambda value, prefix: value.startswith(prefix)}, {}))

    def test_confirm_outputs_bind_producer(self):
        confirm = self.jobs["readback-confirm"]
        producer = next((step for step in confirm["steps"] if step.get("id") == "confirm"), None)
        self.assertIsNotNone(producer)
        self.assertEqual(confirm.get("outputs", {}).get("confirmed"), "${{ steps.confirm.outputs.confirmed }}")
        self.assertEqual(confirm.get("outputs", {}).get("superseded"), "${{ steps.confirm.outputs.superseded }}")

    def test_receipt_requires_confirmed_output(self):
        receipt = self.jobs["release-receipt"]["if"]
        values = {"needs.deploy.result": "success", "needs.deploy.outputs.decision": "deploy",
                  "needs.readback.result": "success", "needs.readback-confirm.result": "success",
                  "needs.deploy.outputs.receipt_old": "old", "needs.deploy.outputs.receipt_digest": "digest"}
        for confirmed, expected in (("true", True), ("false", False), ("", False)):
            with self.subTest(confirmed=confirmed):
                values["needs.readback-confirm.outputs.confirmed"] = confirmed
                self.assertEqual(self.evaluate(receipt, values), expected)

    def test_baseline_skip_never_starts_the_readback(self):
        expression = self.jobs["readback"]["if"]
        self.assertFalse(self.evaluate(expression, {"needs.deploy.result": "success",
                                                    "needs.deploy.outputs.decision": "skip"}))
        self.assertTrue(self.evaluate(expression, {"needs.deploy.result": "success",
                                                   "needs.deploy.outputs.decision": "deploy"}))

    def test_superseded_readback_skips_restart_sampling(self):
        step = next(s for s in self.jobs["readback"]["steps"] if s.get("id") == "window")
        self.assertIn("if", step)
        self.assertFalse(self.evaluate(step["if"], {"steps.watch.outputs.superseded": "true"}))
        self.assertTrue(self.evaluate(step["if"], {"steps.watch.outputs.superseded": ""}))

    def test_stale_confirmation_disables_all_three_consumers(self):
        confirm = self.jobs["readback-confirm"]
        restore = next(s for s in confirm["steps"] if s["name"] == "Restore C00 deploy marker after confirmed window")
        markers = ["clear:token:restore", "armed:own:123:sha", "armed:foreign:124:sha", "suspended:token:recovery"]
        for marker in markers:
            with self.subTest(marker=marker):
                values = {"steps.confirm.outputs.confirmed": "false", "needs.deploy.outputs.marker": marker,
                          "needs.deploy.result": "success", "needs.deploy.outputs.decision": "deploy",
                          "needs.readback.result": "success", "needs.readback-delay.result": "success",
                          "needs.readback-confirm.result": "success", "needs.readback-confirm.outputs.confirmed": "false",
                          "needs.deploy.outputs.receipt_old": "old", "needs.deploy.outputs.receipt_digest": "digest",
                          "github.event_name": "push", "github.ref": "refs/heads/main", "github.run_attempt": 1,
                          "inputs.lift_decision": "", "inputs.schedule_backup": "", "needs.authorize-c00.result": "success"}
                self.assertFalse(self.evaluate(restore["if"], values))
                self.assertFalse(self.evaluate(self.jobs["release-receipt"]["if"], values))
                self.assertFalse(self.evaluate(self.jobs["rollback"]["if"], values))


if __name__ == "__main__":
    unittest.main(verbosity=2)
