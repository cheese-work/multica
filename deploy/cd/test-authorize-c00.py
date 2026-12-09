#!/usr/bin/env python3
"""authorize-c00.py decides who may deploy or lift on C00 (CHE-4582, CHE-9878).

The owner's merge into `main` authorizes a scheduled candidate; suspension is
enforced on the C00 runner via the host marker file, not derived from GitHub
Actions run history. A manual deploy or lift dispatch needs an allowlisted
identity (the repository owner or `C00_DEPLOY_AUTHORIZERS`).
`gh` is a stub that serves canned API responses; nothing here reaches GitHub.
"""
import importlib.util
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[2]
SCRIPT = ROOT / "deploy/cd/authorize-c00.py"


def _load_owner():
    spec = importlib.util.spec_from_file_location("authorize_c00", SCRIPT)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod.OWNER


OWNER = _load_owner()
REPO = "cheese-work/multica"
SHA = "a" * 40
OTHER_SHA = "b" * 40
PR_NUMBER = 1234
VALID_DECISION = "CHE-100:00000000-0000-0000-0000-000000000001"

STUB = """#!/usr/bin/env python3
import json, os, pathlib, sys
args = sys.argv[1:]
assert args[0] == "api", args
path = args[1]
log = os.environ.get("GH_CALL_LOG")
if log:
    with pathlib.Path(log).open("a", encoding="utf-8") as handle:
        handle.write(path + "\\n")
fixtures = json.loads(os.environ["GH_FIXTURES"])
if path not in fixtures:
    sys.exit("unexpected API request: " + path)
value = fixtures[path]
if value is None:
    sys.exit("simulated API failure: " + path)
print(json.dumps(value))
"""


def pull(sha=SHA, merged_by="congvc-dev", base="main", merged=True, number=PR_NUMBER, detail_sha=None, detail_base=None):
    """(list entry, detail). GitHub's commits/SHA/pulls list has no `merged_by`; only pulls/N does."""
    listed = {
        "number": number,
        "merged_at": "2026-11-08T03:00:00Z" if merged else None,
        "merge_commit_sha": sha,
        "base": {"ref": base},
    }
    detail = {
        **listed,
        "merge_commit_sha": detail_sha or sha,
        "base": {"ref": detail_base or base},
        "merged_by": {"login": merged_by} if merged_by else None,
    }
    return listed, detail


class AuthorizeC00Tests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        directory = Path(self.temp.name)
        bin_dir = directory / "bin"
        bin_dir.mkdir()
        gh = bin_dir / "gh"
        gh.write_text(STUB)
        gh.chmod(0o755)
        self.bin = bin_dir
        self.output = directory / "output"
        self.output.write_text("")
        self.call_log = directory / "calls"

    def authorize(
        self,
        event,
        actor="",
        triggering_actor=None,
        head_sha=SHA,
        candidate="",
        extra="",
        pulls=None,
        detail_failure=False,
        backup="",
        lift_decision="",
        manifest_path="",
        ref="refs/heads/main",
        attempt="1",
    ):
        self.output.write_text("")
        self.call_log.write_text("")
        pulls = pulls or []
        fixtures = {f"repos/{REPO}/commits/{head_sha}/pulls": [listed for listed, _ in pulls]}
        for listed, detail in pulls:
            fixtures[f"repos/{REPO}/pulls/{listed['number']}"] = None if detail_failure else detail
        trig = actor if triggering_actor is None else triggering_actor
        env = {
            **os.environ,
            "PATH": str(self.bin) + os.pathsep + os.environ["PATH"],
            "GH_FIXTURES": json.dumps(fixtures),
            "GH_CALL_LOG": str(self.call_log),
            "GITHUB_OUTPUT": str(self.output),
            "GITHUB_REPOSITORY": REPO,
            "GITHUB_RUN_ID": "99",
            "GITHUB_RUN_ATTEMPT": attempt,
            "GITHUB_REF": ref,
            "GH_TOKEN": "x",
            "EVENT_NAME": event,
            "ACTOR": actor,
            "TRIGGERING_ACTOR": trig,
            "HEAD_SHA": head_sha,
            "INPUT_CANDIDATE_SHA": candidate,
            "EXTRA_AUTHORIZERS": extra,
            "INPUT_SCHEDULE_BACKUP": backup,
            "INPUT_LIFT_DECISION": lift_decision,
            "INPUT_MANIFEST_PATH": manifest_path,
        }
        result = subprocess.run(["python3", str(SCRIPT)], env=env, text=True, capture_output=True)
        outputs = dict(line.split("=", 1) for line in self.output.read_text().splitlines() if "=" in line)
        return result.returncode, outputs, result.stdout + result.stderr

    # -- (a) the owner's merge is authorized without walking run history ------
    def test_merge_by_the_owner_is_authorized_and_makes_no_run_history_calls(self):
        code, out, text = self.authorize("schedule", pulls=[pull()])
        self.assertEqual(code, 0, text)
        self.assertEqual(out["authorized"], "true")
        self.assertEqual(out["candidate_sha"], SHA)
        calls = self.call_log.read_text().splitlines()
        self.assertEqual(
            calls,
            [
                f"repos/{REPO}/commits/{SHA}/pulls",
                f"repos/{REPO}/pulls/{PR_NUMBER}",
            ],
        )

    def test_merge_by_an_allowlisted_agent_identity_builds_and_stops(self):
        # CHE-11371: a Fast Lane bot merge is not a C00 deploy authorization.
        for extra in ["agent-merger", "someone, agent-merger ,x"]:
            with self.subTest(extra=extra):
                code, out, text = self.authorize("schedule", pulls=[pull(merged_by="agent-merger")], extra=extra)
                self.assertEqual(code, 0, text)
                self.assertEqual(out["authorized"], "false")
                self.assertEqual(out.get("candidate_sha", ""), "")
                self.assertIn("built, not deployed", text)

    def test_backup_dispatch_of_an_allowlisted_agent_merge_builds_and_stops(self):
        code, out, text = self.authorize(
            "workflow_dispatch",
            actor="github-actions[bot]",
            backup="true",
            pulls=[pull(merged_by="agent-merger")],
            extra="agent-merger",
        )
        self.assertEqual((code, out["authorized"]), (0, "false"), text)

    def test_dispatch_by_an_allowlisted_agent_identity_is_still_authorized(self):
        code, out, text = self.authorize("workflow_dispatch", actor="agent-merger", candidate=SHA, extra="agent-merger")
        self.assertEqual((code, out["authorized"], out["candidate_sha"]), (0, "true", SHA), text)

    # -- (b) any other merger builds and stops --------------------------------
    def test_merge_by_anyone_else_builds_and_stops_without_failing(self):
        for merger in ["someone-else", "congvc-dev-bot", "xcongvc-dev", "agent-merger"]:
            with self.subTest(merger=merger):
                code, out, text = self.authorize("schedule", pulls=[pull(merged_by=merger)])
                self.assertEqual(code, 0, text)
                self.assertEqual(out["authorized"], "false")
                self.assertEqual(out.get("candidate_sha", ""), "")

    def test_empty_allowlist_entries_authorize_nobody(self):
        code, out, _ = self.authorize("schedule", pulls=[pull(merged_by="someone-else")], extra=" , ,")
        self.assertEqual((code, out["authorized"]), (0, "false"))

    def test_a_commit_without_a_merged_main_pull_is_not_authorized(self):
        cases = {
            "no pull": [],
            "open pull": [pull(merged=False)],
            "other base": [pull(base="release")],
            "different merge commit": [pull(sha=OTHER_SHA)],
            "no merger recorded": [pull(merged_by=None)],
            "detail says another merge commit": [pull(detail_sha=OTHER_SHA)],
            "detail says another base": [pull(detail_base="release")],
        }
        for name, pulls in cases.items():
            with self.subTest(case=name):
                code, out, text = self.authorize("schedule", pulls=pulls)
                self.assertEqual(code, 0, text)
                self.assertEqual(out["authorized"], "false")

    def test_the_merger_comes_from_the_pull_detail_not_the_commit_list(self):
        other = pull(sha=OTHER_SHA, merged_by="congvc-dev", number=7)
        mine = pull(merged_by="someone-else")
        self.assertNotIn("merged_by", mine[0])
        code, out, text = self.authorize("schedule", pulls=[other, mine])
        self.assertEqual((code, out["authorized"]), (0, "false"), text)

    def test_a_pull_detail_failure_fails_closed_and_loud(self):
        code, out, text = self.authorize("schedule", pulls=[pull()], detail_failure=True)
        self.assertNotEqual(code, 0)
        self.assertNotEqual(out.get("authorized"), "true")
        self.assertIn("GitHub API read failed", text)

    def test_api_failure_fails_closed_and_loud(self):
        fixtures = {f"repos/{REPO}/commits/{SHA}/pulls": None}
        env = {
            **os.environ,
            "PATH": str(self.bin) + os.pathsep + os.environ["PATH"],
            "GH_FIXTURES": json.dumps(fixtures),
            "GITHUB_OUTPUT": str(self.output),
            "GITHUB_REPOSITORY": REPO,
            "GITHUB_RUN_ID": "99",
            "GH_TOKEN": "x",
            "EVENT_NAME": "schedule",
            "HEAD_SHA": SHA,
            "EXTRA_AUTHORIZERS": "",
        }
        result = subprocess.run(["python3", str(SCRIPT)], env=env, text=True, capture_output=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn("authorized=true", self.output.read_text())

    # -- (c) manual dispatch actor check --------------------------------------
    def test_dispatch_by_the_owner_is_authorized_and_passes_the_input_through(self):
        for candidate in [SHA, ""]:
            with self.subTest(candidate=candidate):
                code, out, text = self.authorize("workflow_dispatch", actor="congvc-dev", candidate=candidate)
                self.assertEqual(code, 0, text)
                self.assertEqual(out["authorized"], "true")
                self.assertEqual(out["candidate_sha"], candidate)

    def test_dispatch_by_another_actor_fails(self):
        for actor in ["someone-else", "congvc-dev-bot", "", "congvc-devx"]:
            with self.subTest(actor=actor):
                code, out, text = self.authorize("workflow_dispatch", actor=actor)
                self.assertNotEqual(code, 0)
                self.assertNotEqual(out.get("authorized"), "true")
                self.assertIn("refused", text)

    # -- CHE-5353: backup dispatch follows the schedule rules -----------------
    def test_backup_dispatch_by_the_workflow_robot_follows_the_merger_rule(self):
        code, out, text = self.authorize("workflow_dispatch", actor="github-actions[bot]", backup="true", pulls=[pull()])
        self.assertEqual((code, out["authorized"], out["candidate_sha"]), (0, "true", SHA), text)

    def test_backup_dispatch_of_a_commit_merged_by_anyone_else_builds_and_stops(self):
        code, out, text = self.authorize(
            "workflow_dispatch",
            actor="github-actions[bot]",
            backup="true",
            pulls=[pull(merged_by="someone-else")],
        )
        self.assertEqual((code, out["authorized"]), (0, "false"), text)

    def test_backup_marker_from_any_other_actor_is_refused(self):
        for actor in ["congvc-dev", "someone-else", "", "github-actions"]:
            with self.subTest(actor=actor):
                code, out, text = self.authorize("workflow_dispatch", actor=actor, backup="true", pulls=[pull()])
                self.assertNotEqual(code, 0)
                self.assertNotEqual(out.get("authorized"), "true")
                self.assertIn("refused", text)

    def test_the_robot_without_the_marker_is_still_refused(self):
        code, out, text = self.authorize("workflow_dispatch", actor="github-actions[bot]", pulls=[pull()])
        self.assertNotEqual(code, 0)
        self.assertNotEqual(out.get("authorized"), "true")

    # -- CHE-9878 / C-10.3: audited lift admission ----------------------------
    def test_lift_dispatch_by_allowlisted_human_admits_lift_and_skips_deploy_chain(self):
        for actor, extra in [(OWNER, ""), ("ops-helper", "ops-helper")]:
            with self.subTest(actor=actor):
                code, out, text = self.authorize(
                    "workflow_dispatch",
                    actor=actor,
                    extra=extra,
                    lift_decision=VALID_DECISION,
                )
                self.assertEqual(code, 0, text)
                self.assertEqual(out["authorized"], "false")
                self.assertEqual(out.get("candidate_sha", ""), "")

    def test_lift_dispatch_refuses_bad_actor_bot_rerun_branch_or_mixed_inputs(self):
        cases = {
            "unlisted actor": dict(actor="stranger", lift_decision=VALID_DECISION),
            "unlisted re-triggering actor": dict(actor=OWNER, triggering_actor="stranger", lift_decision=VALID_DECISION),
            "bot actor": dict(actor="helper[bot]", extra="helper[bot]", lift_decision=VALID_DECISION),
            "non-main branch": dict(actor=OWNER, lift_decision=VALID_DECISION, ref="refs/heads/feature"),
            "rerun attempt 2": dict(actor=OWNER, lift_decision=VALID_DECISION, attempt="2"),
            "malformed decision": dict(actor=OWNER, lift_decision="CHE-100:not-a-uuid"),
            "mixed with schedule_backup": dict(actor=OWNER, lift_decision=VALID_DECISION, backup="true"),
            "mixed with candidate_sha": dict(actor=OWNER, lift_decision=VALID_DECISION, candidate=SHA),
            "mixed with manifest_path": dict(actor=OWNER, lift_decision=VALID_DECISION, manifest_path="m.json"),
        }
        for name, kwargs in cases.items():
            with self.subTest(case=name):
                code, out, text = self.authorize("workflow_dispatch", **kwargs)
                self.assertNotEqual(code, 0, text)
                self.assertNotEqual(out.get("authorized"), "true")


if __name__ == "__main__":
    unittest.main(verbosity=2)
