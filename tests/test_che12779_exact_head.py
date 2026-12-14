"""CHE-12779: the read-only `--exact-head` mode of the security gate counts only a verdict for the PR's exact head.

The default mode lets a verdict that names a Diff-Digest carry over to a later head with the same diff (CHE-3610).
A caller that must not act on a carried-over PASS (the draft branch sync) asks for the exact head instead.
"""

from __future__ import annotations

import json
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest import mock

from test_che3610_diff_digest import BOT, PR, ROOT, Repo, sg, verdict


class ExactHeadTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.r = Repo(self.tmp.name)
        self.main = self.r.git("rev-parse", "main")
        self.r.git("checkout", "-q", "-b", "pr")
        self.r.write("pr.txt", "l1\nPR\n" + "".join(f"l{i}\n" for i in range(3, 11)))
        self.h1 = self.r.commit("pr change")
        self.d1 = "d" * 64  # the PR diff digest; both heads below carry the same PR diff
        self.r.git("checkout", "-q", "main")
        self.r.write("other.txt", "o2\n")
        self.main2 = self.r.commit("main moves")
        self.r.git("checkout", "-q", "pr")
        self.r.git("merge", "-q", "--no-edit", "main")
        self.h2 = self.r.git("rev-parse", "HEAD")  # a clean merge of main: same PR diff, new head

    def gate(self, comments, **kw):
        pull = {"head": {"sha": self.h2, "ref": PR["head_ref"]}, "base": {"sha": self.main2, "ref": "main"}, "user": {"id": BOT}}
        lines = "\n".join(json.dumps(c) for c in comments)

        def fake(*args):
            return json.dumps(pull) if args[0].endswith("/pulls/918") else lines

        with mock.patch.object(sg, "_gh", side_effect=fake), mock.patch.object(sg, "pr_diff_digest", return_value=self.d1), \
             mock.patch.object(sg, "diff_paths", return_value=()):
            return sg.gate_pr(self.tmp.name, "cheese-work/multica", 918, "main", {BOT}, set(), **kw)

    def comments(self):
        return [{"id": 1, "author_id": BOT, "body": verdict(self.h1, self.d1), "updated_at": "2026-12-14T01:00:00Z"}]

    def test_default_mode_keeps_a_digest_pass_on_a_clean_merge_head(self):
        self.assertEqual(self.gate(self.comments())[1], "success")

    def test_exact_head_mode_refuses_a_pass_that_names_another_head(self):
        self.assertEqual(self.gate(self.comments(), exact_head=True)[1], "pending")

    def test_exact_head_mode_accepts_a_pass_for_the_exact_head(self):
        c = [{"id": 1, "author_id": BOT, "body": verdict(self.h2, self.d1), "updated_at": "2026-12-14T01:00:00Z"}]
        self.assertEqual(self.gate(c, exact_head=True)[1], "success")

    def test_cli_flag_reaches_the_evaluation_and_posts_nothing(self):
        argv = ["x", "--repo", str(ROOT), "--github", "o/r", "--pr", "918", "--default-branch", "main", "--exact-head"]
        with mock.patch.object(sg, "gate_pr", return_value=(self.h2, "pending", "x")) as g, \
             mock.patch.object(sg, "_gh", return_value=json.dumps({"head": {"sha": self.h2}})), mock.patch.object(sg, "_post") as post, mock.patch("sys.argv", argv):
            sg.main()
        self.assertTrue(g.call_args.kwargs.get("exact_head") or g.call_args.args[-1] is True)
        post.assert_not_called()


if __name__ == "__main__":
    unittest.main()
