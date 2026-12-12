"""CHE-3603: no one-off smoke workflow, one queue-alarm workflow, mechanical-tier on GitHub-hosted runners."""

import unittest
from pathlib import Path

import yaml

WORKFLOWS = Path(__file__).resolve().parents[1] / ".github/workflows"


def load(name):
    return yaml.safe_load((WORKFLOWS / name).read_text())


class CiRunners(unittest.TestCase):
    def test_retired_queue_and_oneoff_workflows_are_deleted(self):
        for name in (
            "che701-services-smoke.yml",
            "cd-queue-watch.yml",
            "merge-queue-watch.yml",
            "queue-watch.yml",
            "merge-queue-dequeue-report.yml",
            "merge-queue-stale-cancel.yml",
            "pr-guard-rules-queue.yml",
            "copy-check.yml",
        ):
            self.assertFalse((WORKFLOWS / name).exists(), name)

    def test_cd_queue_alarm_is_parallel_hosted_job_in_cd_freshness_watch(self):
        wf = load("cd-freshness-watch.yml")
        self.assertEqual(set(wf["jobs"]), {"freshness-alarm", "cd-queue-alarm"})
        self.assertEqual(wf.get("permissions"), {})
        self.assertNotIn("concurrency", wf)
        self.assertNotIn("workflow_dispatch", wf[True])
        self.assertEqual(len(wf[True]["schedule"]), 3)
        for job_name, job in wf["jobs"].items():
            self.assertEqual(job["runs-on"], "ubuntu-24.04", job_name)
        q = wf["jobs"]["cd-queue-alarm"]
        self.assertEqual(q["permissions"], {"contents": "read", "actions": "read"})
        self.assertEqual(q["timeout-minutes"], 5)
        self.assertNotIn("needs", q)
        f = wf["jobs"]["freshness-alarm"]
        self.assertEqual(f["permissions"], {"contents": "read", "actions": "write"})
        paths = wf[True]["pull_request"]["paths"]
        for path in (
            ".github/workflows/cd-freshness-watch.yml",
            "deploy/cd/check-deploy-freshness.py",
            "deploy/cd/test-check-deploy-freshness.py",
            "deploy/cd/check-deploy-queue.py",
            "deploy/cd/test-check-deploy-queue.py",
        ):
            self.assertIn(path, paths)

    def test_alarms_keep_self_tests_and_skip_live_checks_on_pull_requests(self):
        jobs = load("cd-freshness-watch.yml")["jobs"]
        for name, test, live, cond in (
            ("cd-queue-alarm", "test-check-deploy-queue.py", "check-deploy-queue.py", "github.event_name != 'pull_request'"),
            ("freshness-alarm", "test-check-deploy-freshness.py", "check-deploy-freshness.py",
             "github.event_name != 'pull_request' && github.ref == 'refs/heads/main'"),
        ):
            steps = jobs[name]["steps"]
            self.assertTrue(any(test in s.get("run", "") and "if" not in s for s in steps), name)
            self.assertTrue(any(live in s.get("run", "") and test not in s["run"] and s.get("if") == cond for s in steps), name)

    def test_mechanical_tier_runs_on_github_hosted_runners(self):
        for job in load("mechanical-tier.yml")["jobs"].values():
            self.assertEqual(job["runs-on"], "ubuntu-latest")


if __name__ == "__main__":
    unittest.main()
