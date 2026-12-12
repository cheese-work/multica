package guard

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/proseguard"
)

// syntheticBatchChecker implements ste-checker-batch-request/1 -> ste-checker-batch-response/1
// using LF-only line coordinates and strict exclusion_reason validation, with no private workspace data.
const syntheticBatchChecker = `#!/usr/bin/env python3
import base64, hashlib, json, sys

ALLOWED_EXCLUSIONS = {"merge_commit", "verified_upstream_import", "unchanged_history", "human_control"}
ELIGIBLE = {"semicolon"}

def main():
    if sys.argv[1:2] != ["batch"]:
        sys.exit(2)
    req = json.loads(sys.stdin.read())
    pol = req.get("policy", {})
    mode = pol.get("mode", "off")
    active = set(pol.get("active_deny_rules") or [])
    results = []
    for c in req.get("candidates", []):
        cid = c["id"]
        route = c["route"]
        kind = c["kind"]
        if c.get("error"):
            results.append({
                "id": cid, "route": route, "kind": kind,
                "evaluation": "checker-error",
                "disposition": "refuse" if mode == "deny" else "publish",
                "error": c["error"],
                "violations": [], "blocking_count": 0, "excluded_finding_count": 0,
                "guard_decision": {"plugin": "ste-prose", "action": "refused" if mode == "deny" else "plugin-error", "line": c["error"]["code"], "issue": "", "note": "{}"},
            })
            continue
        excl = c.get("exclusion_reason")
        if excl is not None:
            if excl not in ALLOWED_EXCLUSIONS:
                results.append({
                    "id": cid, "route": route, "kind": kind,
                    "evaluation": "checker-error",
                    "disposition": "refuse" if mode == "deny" else "publish",
                    "error": {"code": "invalid-exclusion-reason", "message": f"bad exclusion {excl!r}"},
                    "violations": [], "blocking_count": 0, "excluded_finding_count": 0,
                    "guard_decision": {"plugin": "ste-prose", "action": "refused" if mode == "deny" else "plugin-error", "line": "invalid-exclusion-reason", "issue": "", "note": "{}"},
                })
                continue
            results.append({
                "id": cid, "route": route, "kind": kind,
                "evaluation": "excluded", "disposition": "publish",
                "exclusion_reason": excl,
                "violations": [], "blocking_count": 0, "excluded_finding_count": 0,
                "guard_decision": {"plugin": "ste-prose", "action": "pass", "line": "", "issue": "", "note": json.dumps({"exclusion_reason": excl})},
            })
            continue
        raw = base64.b64decode(c["content_b64"])
        cand_sha = hashlib.sha256(raw).hexdigest()
        text = raw.decode("utf-8")
        lines = text.split("\n")
        if len(lines) > 1 and lines[-1] == "":
            lines = lines[:-1]
        ranges = c.get("changed_ranges")
        ranges_sha = hashlib.sha256(json.dumps(ranges, separators=(",", ":")).encode()).hexdigest() if ranges is not None else None
        in_fence = False
        violations = []
        excluded_cnt = 0
        for idx, line in enumerate(lines, 1):
            s = line.strip()
            if s.startswith("` + "```" + `"):
                in_fence = not in_fence
                continue
            if in_fence:
                continue
            col = line.find(";")
            if col >= 0:
                in_range = ranges is None or any(a <= idx <= b for a, b in ranges)
                if not in_range:
                    excluded_cnt += 1
                    continue
                blk = (mode == "deny" and "semicolon" in active)
                violations.append({
                    "rule": "semicolon", "tier": "eligible-deterministic",
                    "eligible_for_deny": True, "blocking": blk, "in_changed_range": True,
                    "line": idx, "col": col + 1, "end_line": idx, "end_col": col + 2,
                    "finding_span": {"line": idx, "col": col + 1, "end_line": idx, "end_col": col + 2, "byte_offset": 0, "byte_length": 1},
                    "match": ";", "message": "semicolon",
                })
        blocking = sum(1 for v in violations if v["blocking"])
        ev = "findings" if violations else "clean"
        disp = "refuse" if (mode == "deny" and blocking > 0) else "publish"
        act = "refused" if disp == "refuse" else ("shadow-hit" if (mode == "shadow" and violations) else "pass")
        msg = f"ste-prose ({mode}): {len(violations)} blocking finding(s) on {route} ({cid})" if disp == "refuse" else act
        results.append({
            "id": cid, "route": route, "kind": kind,
            "evaluation": ev, "disposition": disp,
            "candidate_sha256": cand_sha, "raw_sha256": cand_sha, "blob_sha256": c.get("blob_sha256") or cand_sha,
            "changed_ranges": ranges, "changed_ranges_sha256": ranges_sha,
            "byte_length": len(raw), "words": len(text.split()), "elapsed_ms": 1.0,
            "violations": violations, "blocking_count": blocking, "excluded_finding_count": excluded_cnt,
            "guard_decision": {"plugin": "ste-prose", "action": act, "line": msg, "issue": "", "note": json.dumps({"blob_sha256": c.get("blob_sha256"), "changed_ranges_sha256": ranges_sha})},
        })
    any_err = any(r["evaluation"] == "checker-error" for r in results)
    any_find = any(r["evaluation"] == "findings" for r in results)
    batch_disp = "refuse" if any(r["disposition"] == "refuse" for r in results) else "publish"
    out = {
        "schema": "ste-checker-batch-response/1",
        "evaluation": "checker-error" if any_err else ("findings" if any_find else "clean"),
        "disposition": batch_disp,
        "elapsed_ms": 1.0,
        "policy": pol, "run": req.get("run", {}),
        "candidates": results,
        "error": next((r["error"] for r in results if r.get("error")), None),
    }
    sys.stdout.write(json.dumps(out))
    sys.exit(0 if batch_disp == "publish" else 2)

if __name__ == "__main__":
    main()
`

func setupCheckerBundle(t *testing.T) (dir string, digest string) {
	t.Helper()
	if real := os.Getenv("MULTICA_TEST_REAL_STE_BUNDLE"); real != "" {
		_, sha, err := proseguard.VerifyBundle(real, "")
		if err != nil {
			t.Fatalf("real bundle invalid: %v", err)
		}
		return real, sha
	}
	dir = t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ste_pipeline.py"), []byte(syntheticBatchChecker), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ste-lint.py"), []byte("#!/usr/bin/env python3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, sha, err := proseguard.VerifyBundle(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	return dir, sha
}

type gitTestEnv struct {
	t         *testing.T
	originDir string
	workDir   string
	bundleDir string
	bundleSHA string
}

func newGitTestEnv(t *testing.T) *gitTestEnv {
	t.Helper()
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_AUTHOR_NAME", "Test User")
	t.Setenv("GIT_AUTHOR_EMAIL", "test@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "Test User")
	t.Setenv("GIT_COMMITTER_EMAIL", "test@example.com")

	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	work := filepath.Join(root, "work")
	runGit(t, root, "init", "--bare", "-b", "main", origin)
	runGit(t, root, "clone", "-q", origin, work)
	runGit(t, work, "config", "user.name", "Test User")
	runGit(t, work, "config", "user.email", "test@example.com")
	runGit(t, work, "checkout", "-q", "-b", "main")

	// Seed legacy ledger with pre-existing semicolons on main.
	writeRepoFile(t, work, "docs/fork/FORK-FEATURES.md", "# Ledger\n- Legacy item; keep historical semicolon.\n- Second legacy; keep.\n")
	writeRepoFile(t, work, "README.md", "# Repo\nBaseline.\n")
	runGit(t, work, "add", ".")
	runGit(t, work, "commit", "-q", "-m", "chore: seed legacy ledger")
	runGit(t, work, "push", "-q", "-u", "origin", "main")

	bundleDir, bundleSHA := setupCheckerBundle(t)
	return &gitTestEnv{t: t, originDir: origin, workDir: work, bundleDir: bundleDir, bundleSHA: bundleSHA}
}

func writeRepoFile(t *testing.T, repoDir, rel, content string) {
	t.Helper()
	p := filepath.Join(repoDir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func realGitBinary() string {
	if p := os.Getenv("MULTICA_GUARD_REAL_GIT"); p != "" {
		return p
	}
	return "git"
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command(realGitBinary(), append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (g *gitTestEnv) execPush(pol *Policy, env map[string]string, args ...string) (int, string, string, string) {
	g.t.Helper()
	var out, errs, logBuf bytes.Buffer
	mergedEnv := map[string]string{
		"MULTICA_TASK_ID":    "00000000-0000-7000-8000-000000000001",
		"MULTICA_AGENT_NAME": "agent-agy-test",
		proseguard.BundleEnv: g.bundleDir,
	}
	for k, v := range env {
		if v == "" {
			delete(mergedEnv, k)
		} else {
			mergedEnv[k] = v
		}
	}
	e := &Engine{
		Policy: pol,
		Runner: ExecRunner{
			Stdin: strings.NewReader(""),
			Real: func(tool string) string {
				if tool == "git" {
					return realGitBinary()
				}
				return ""
			},
		},
		Log: &logBuf,
		Out: &out,
		Err: &errs,
		Env: func(k string) string { return mergedEnv[k] },
	}
	code, err := e.Exec(context.Background(), "git", args)
	if err != nil {
		g.t.Fatalf("Engine.Exec error: %v", err)
	}
	return code, out.String(), errs.String(), logBuf.String()
}

func (g *gitTestEnv) denyPolicy() *Policy {
	p := DefaultPolicy()
	p.Prose = &proseguard.Policy{
		Version:               1,
		Mode:                  proseguard.ModeDeny,
		ActiveDenyRules:       []string{"semicolon"},
		ExpectedCheckerSHA256: g.bundleSHA,
	}
	return p
}

func TestGitPushChangedProseAttributionAndControls(t *testing.T) {
	g := newGitTestEnv(t)
	pol := g.denyPolicy()

	// 1. Clean ledger addition beside old semicolons passes and updates origin.
	runGit(g.t, g.workDir, "checkout", "-q", "-b", "feat/clean-ledger")
	writeRepoFile(g.t, g.workDir, "docs/fork/FORK-FEATURES.md",
		"# Ledger\n- Legacy item; keep historical semicolon.\n- Second legacy; keep.\n- Clean new entry.\n")
	runGit(g.t, g.workDir, "add", "docs/fork/FORK-FEATURES.md")
	runGit(g.t, g.workDir, "commit", "-q", "-m", "docs: add clean ledger entry")
	wantTip := runGit(g.t, g.workDir, "rev-parse", "HEAD")

	code, _, errs, logStr := g.execPush(pol, nil, "-C", g.workDir, "push", "origin", "feat/clean-ledger")
	if code != 0 {
		t.Fatalf("clean ledger push refused: code=%d errs=%s log=%s", code, errs, logStr)
	}
	if got := runGit(g.t, g.originDir, "rev-parse", "refs/heads/feat/clean-ledger"); got != wantTip {
		t.Fatalf("remote branch not updated: got=%s want=%s", got, wantTip)
	}
	if !strings.Contains(logStr, `"plugin":"ste-prose"`) || !strings.Contains(logStr, `"action":"pass"`) {
		t.Fatalf("expected ste-prose pass log, got: %s", logStr)
	}
	if !strings.Contains(logStr, "blob_sha256") || !strings.Contains(logStr, "changed_ranges_sha256") {
		t.Fatalf("expected blob_sha256 and changed_ranges_sha256 in pass log, got: %s", logStr)
	}

	// 1b. Deletion-only hunk beside old semicolons passes via unchanged_history without false positives.
	writeRepoFile(g.t, g.workDir, "docs/fork/FORK-FEATURES.md",
		"# Ledger\n- Legacy item; keep historical semicolon.\n- Second legacy; keep.\n")
	runGit(g.t, g.workDir, "add", "docs/fork/FORK-FEATURES.md")
	runGit(g.t, g.workDir, "commit", "-q", "-m", "docs: remove line cleanly")
	wantTip = runGit(g.t, g.workDir, "rev-parse", "HEAD")
	if code, _, errs, delLog := g.execPush(pol, nil, "-C", g.workDir, "push", "origin", "feat/clean-ledger"); code != 0 || !strings.Contains(delLog, "unchanged_history") {
		t.Fatalf("deletion-only hunk should pass with unchanged_history: code=%d errs=%s log=%s", code, errs, delLog)
	}

	// 2. Adding a newly violating semicolon in deny refuses BEFORE push; remote tip stays unchanged.
	writeRepoFile(g.t, g.workDir, "docs/fork/FORK-FEATURES.md",
		"# Ledger\n- Legacy item; keep historical semicolon.\n- Second legacy; keep.\n- Clean new entry.\n- Bad new entry; fails.\n")
	runGit(g.t, g.workDir, "add", "docs/fork/FORK-FEATURES.md")
	runGit(g.t, g.workDir, "commit", "-q", "-m", "docs: add violating entry")

	code, _, errs, logStr = g.execPush(pol, nil, "-C", g.workDir, "push", "origin", "feat/clean-ledger")
	if code != 2 {
		t.Fatalf("bad push should exit 2, got %d errs=%s", code, errs)
	}
	if got := runGit(g.t, g.originDir, "rev-parse", "refs/heads/feat/clean-ledger"); got != wantTip {
		t.Fatalf("remote mutated on refused push: got=%s want=%s", got, wantTip)
	}
	if !strings.Contains(logStr, `"action":"refused"`) {
		t.Fatalf("expected refused decision log, got: %s", logStr)
	}
}

func TestGitPushEdgeCasesRenameMultiRefIntermediateMergeAndWorktree(t *testing.T) {
	// A. Pure rename of file with legacy semicolons -> no changed prose lines -> passes.
	g := newGitTestEnv(t)
	pol := g.denyPolicy()
	runGit(g.t, g.workDir, "checkout", "-q", "-b", "feat/rename-only")
	runGit(g.t, g.workDir, "mv", "docs/fork/FORK-FEATURES.md", "docs/fork/FORK-FEATURES-MOVED.md")
	runGit(g.t, g.workDir, "commit", "-q", "-m", "docs: pure rename")
	if code, _, errs, _ := g.execPush(pol, nil, "-C", g.workDir, "push", "origin", "feat/rename-only"); code != 0 {
		t.Fatalf("pure rename refused: code=%d errs=%s", code, errs)
	}

	// B. Intermediate eligible bad commit fixed by later commit -> still caught!
	runGit(g.t, g.workDir, "checkout", "-q", "-b", "feat/intermediate-bad", "main")
	writeRepoFile(g.t, g.workDir, ".plans/plan-test.md", "# Plan\nBad intermediate; text.\n")
	runGit(g.t, g.workDir, "add", ".plans/plan-test.md")
	runGit(g.t, g.workDir, "commit", "-q", "-m", "docs: bad intermediate")
	writeRepoFile(g.t, g.workDir, ".plans/plan-test.md", "# Plan\nFixed clean text.\n")
	runGit(g.t, g.workDir, "add", ".plans/plan-test.md")
	runGit(g.t, g.workDir, "commit", "-q", "-m", "docs: clean follow-up")
	if code, _, errs, _ := g.execPush(pol, nil, "-C", g.workDir, "push", "origin", "feat/intermediate-bad"); code != 2 {
		t.Fatalf("intermediate bad commit should refuse, got code=%d errs=%s", code, errs)
	}

	// C. Multiple refs push: one clean ref + one bad ref -> refused before pushing either!
	runGit(g.t, g.workDir, "checkout", "-q", "-b", "feat/multi-clean", "main")
	writeRepoFile(g.t, g.workDir, "docs/clean.md", "# Clean\nOne line.\n")
	runGit(g.t, g.workDir, "add", "docs/clean.md")
	runGit(g.t, g.workDir, "commit", "-q", "-m", "docs: clean")
	if code, _, errs, _ := g.execPush(pol, nil, "-C", g.workDir, "push", "origin", "feat/multi-clean", "feat/intermediate-bad"); code != 2 {
		t.Fatalf("multi-ref with one bad ref should refuse, got code=%d errs=%s", code, errs)
	}
	cmd := exec.Command(realGitBinary(), "-C", g.originDir, "rev-parse", "--verify", "refs/heads/feat/multi-clean")
	if cmd.Run() == nil {
		t.Fatal("clean ref should not be pushed when batch multi-ref push is refused")
	}

	// D. Ordinary bad topic commit carried through a merge commit -> refused!
	runGit(g.t, g.workDir, "checkout", "-q", "-b", "topic/bad", "main")
	writeRepoFile(g.t, g.workDir, "docs/topic.md", "# Topic\nTopic violation; refused.\n")
	runGit(g.t, g.workDir, "add", "docs/topic.md")
	runGit(g.t, g.workDir, "commit", "-q", "-m", "docs: topic violation")
	runGit(g.t, g.workDir, "checkout", "-q", "-b", "feat/merge-topic", "main")
	runGit(g.t, g.workDir, "merge", "-q", "--no-ff", "topic/bad", "-m", "Merge topic/bad")
	if code, _, errs, _ := g.execPush(pol, nil, "-C", g.workDir, "push", "origin", "feat/merge-topic"); code != 2 {
		t.Fatalf("bad topic commit carried through merge must refuse, got code=%d errs=%s", code, errs)
	}

	// E. Worktree independence: dirty worktree A does not affect clean committed push from worktree B.
	wtB := filepath.Join(t.TempDir(), "wtB")
	runGit(g.t, g.workDir, "checkout", "-q", "main")
	runGit(g.t, g.workDir, "worktree", "add", "-q", "-b", "feat/wt-clean", wtB, "main")
	writeRepoFile(g.t, g.workDir, "docs/dirty.md", "Uncommitted bad; text in worktree A.\n")
	writeRepoFile(g.t, wtB, "docs/wtb.md", "# Worktree B\nClean committed line.\n")
	runGit(g.t, wtB, "add", "docs/wtb.md")
	runGit(g.t, wtB, "commit", "-q", "-m", "docs: clean in worktree B")
	if code, _, errs, _ := g.execPush(pol, nil, "-C", wtB, "push", "origin", "feat/wt-clean"); code != 0 {
		t.Fatalf("clean push from worktree B failed: code=%d errs=%s", code, errs)
	}
}

func TestGitPushN1LineCoordinatesWithNonLFChars(t *testing.T) {
	g := newGitTestEnv(t)
	pol := g.denyPolicy()
	runGit(g.t, g.workDir, "checkout", "-q", "-b", "feat/n1-coords")
	// Line 1 has \f, \u2028, lone \r, and a legacy semicolon; line 2 adds clean prose -> must PASS!
	writeRepoFile(g.t, g.workDir, "docs/n1.md", "Line one \f \u2028 \r legacy; keep.\n")
	runGit(g.t, g.workDir, "add", "docs/n1.md")
	runGit(g.t, g.workDir, "commit", "-q", "-m", "docs: seed n1")
	runGit(g.t, g.workDir, "push", "-q", "origin", "feat/n1-coords")

	writeRepoFile(g.t, g.workDir, "docs/n1.md", "Line one \f \u2028 \r legacy; keep.\nLine two added cleanly.\n")
	runGit(g.t, g.workDir, "add", "docs/n1.md")
	runGit(g.t, g.workDir, "commit", "-q", "-m", "docs: add clean line 2 after non-LF line 1")
	if code, _, errs, _ := g.execPush(pol, nil, "-C", g.workDir, "push", "origin", "feat/n1-coords"); code != 0 {
		t.Fatalf("N1 clean line 2 after \\f/\\u2028/\\r should pass, got code=%d errs=%s", code, errs)
	}

	writeRepoFile(g.t, g.workDir, "docs/n1.md", "Line one \f \u2028 \r legacy; keep.\nLine two added cleanly.\nLine three; fails.\n")
	runGit(g.t, g.workDir, "add", "docs/n1.md")
	runGit(g.t, g.workDir, "commit", "-q", "-m", "docs: add violating line 3 after non-LF line 1")
	code, _, errs, logStr := g.execPush(pol, nil, "-C", g.workDir, "push", "origin", "feat/n1-coords")
	if code != 2 || !strings.Contains(errs, "ste-prose") || !strings.Contains(logStr, `"action":"refused"`) {
		t.Fatalf("N1 violation on line 3 after \\f/\\u2028/\\r should refuse via prose checker, got code=%d errs=%s log=%s", code, errs, logStr)
	}
}

// REQUIRED_TEST id=FP-02 severity=P1 class=failure-path fix=step 4
// Plan SHA256: 7f2e8d3770f5983dbbef2db50cb2eb041493fc2100350402c3e0fbfb93680870
func TestFP02UpstreamSyncExcludesOriginMirrorWithoutUpstreamAPIAndErrorsOnUnverifiableImport(t *testing.T) {
	g := newGitTestEnv(t)
	pol := g.denyPolicy()

	// Create an upstream mirror branch on origin with historical/upstream semicolons, with NO upstream remote or API.
	runGit(g.t, g.workDir, "checkout", "-q", "-b", "upstream-main", "main")
	writeRepoFile(g.t, g.workDir, "docs/upstream-notes.md", "# Upstream\nImported upstream prose; keep verbatim.\n")
	runGit(g.t, g.workDir, "add", "docs/upstream-notes.md")
	runGit(g.t, g.workDir, "commit", "-q", "-m", "upstream: prose with semicolon")
	runGit(g.t, g.workDir, "push", "-q", "origin", "upstream-main")

	// Positive FP-02: upstream-sync branch merges origin's advertised upstream-main and adds a clean ledger update.
	runGit(g.t, g.workDir, "checkout", "-q", "-b", "upstream-sync/v0.14.0", "main")
	runGit(g.t, g.workDir, "merge", "-q", "--no-ff", "upstream-main", "-m", "chore: merge upstream-main")
	writeRepoFile(g.t, g.workDir, "docs/fork/FORK-FEATURES.md",
		"# Ledger\n- Legacy item; keep historical semicolon.\n- Second legacy; keep.\n- Synced v0.14.0 cleanly.\n")
	runGit(g.t, g.workDir, "add", "docs/fork/FORK-FEATURES.md")
	runGit(g.t, g.workDir, "commit", "-q", "-m", "docs: record upstream sync")
	syncTip := runGit(g.t, g.workDir, "rev-parse", "HEAD")

	code, _, errs, logStr := g.execPush(pol, nil, "-C", g.workDir, "push", "origin", "upstream-sync/v0.14.0")
	if code != 0 {
		t.Fatalf("FP-02 verified upstream-sync push failed: code=%d errs=%s log=%s", code, errs, logStr)
	}
	if got := runGit(g.t, g.originDir, "rev-parse", "refs/heads/upstream-sync/v0.14.0"); got != syncTip {
		t.Fatalf("upstream-sync branch not pushed: got=%s want=%s", got, syncTip)
	}

	// Negative FP-02: upstream-sync branch merges an unadvertised local branch (not on origin mirror) -> named checker error.
	runGit(g.t, g.workDir, "checkout", "-q", "-b", "unverified-upstream-src", "main")
	writeRepoFile(g.t, g.workDir, "docs/unverified.md", "# Unverified\nUnverified import; fail.\n")
	runGit(g.t, g.workDir, "add", "docs/unverified.md")
	runGit(g.t, g.workDir, "commit", "-q", "-m", "unverified upstream commit")

	runGit(g.t, g.workDir, "checkout", "-q", "-b", "upstream-sync/unverifiable", "main")
	runGit(g.t, g.workDir, "merge", "-q", "--no-ff", "unverified-upstream-src", "-m", "chore: merge unverified upstream")
	code, _, errs, logStr = g.execPush(pol, nil, "-C", g.workDir, "push", "origin", "upstream-sync/unverifiable")
	if code != 2 {
		t.Fatalf("FP-02 unverifiable import must refuse (exit 2), got code=%d errs=%s", code, errs)
	}
	if !strings.Contains(errs, "unverifiable-upstream-import") {
		t.Fatalf("expected named error unverifiable-upstream-import, got errs=%q log=%s", errs, logStr)
	}

	// Negative FP-02b: modifying UPSTREAM_VERSION without origin mirror ancestry -> named error unverifiable-upstream-import.
	runGit(g.t, g.workDir, "checkout", "-q", "-b", "feat/spoof-upstream-version", "main")
	writeRepoFile(g.t, g.workDir, "UPSTREAM_VERSION", "v9.9.9\n")
	runGit(g.t, g.workDir, "add", "UPSTREAM_VERSION")
	runGit(g.t, g.workDir, "commit", "-q", "-m", "chore: bump UPSTREAM_VERSION locally")
	if code, _, errs, _ := g.execPush(pol, nil, "-C", g.workDir, "push", "origin", "feat/spoof-upstream-version"); code != 2 || !strings.Contains(errs, "unverifiable-upstream-import") {
		t.Fatalf("modifying UPSTREAM_VERSION outside mirror must fail with unverifiable-upstream-import: code=%d errs=%s", code, errs)
	}
}

func TestGitPushDispositionsHumanBypassAndProvenance(t *testing.T) {
	g := newGitTestEnv(t)
	pol := g.denyPolicy()

	runGit(g.t, g.workDir, "checkout", "-q", "-b", "feat/bad-prose", "main")
	writeRepoFile(g.t, g.workDir, "docs/bad.md", "# Bad\nViolating; sentence.\n")
	runGit(g.t, g.workDir, "add", "docs/bad.md")
	runGit(g.t, g.workDir, "commit", "-q", "-m", "docs: bad")

	// 1. Spoofed human Git author inside a managed run STILL runs the checker and refuses!
	code, _, errs, _ := g.execPush(pol, nil,
		"-C", g.workDir, "-c", "user.name=Human", "-c", "user.email=human@example.com",
		"push", "origin", "feat/bad-prose:refs/heads/spoofed-push")
	if code != 2 {
		t.Fatalf("managed push with human git email must still refuse, got code=%d errs=%s", code, errs)
	}

	// 2. Shadow mode logs shadow-hit and publishes (run BEFORE human-push so origin does not already know the OID).
	shadowPol := DefaultPolicy()
	shadowPol.Prose = &proseguard.Policy{Version: 1, Mode: proseguard.ModeShadow, ExpectedCheckerSHA256: g.bundleSHA}
	code, _, errs, logStr := g.execPush(shadowPol, nil, "-C", g.workDir, "push", "origin", "feat/bad-prose:refs/heads/shadow-push")
	if code != 0 || !strings.Contains(logStr, `"action":"shadow-hit"`) {
		t.Fatalf("shadow push should publish and log shadow-hit: code=%d errs=%s log=%s", code, errs, logStr)
	}

	// 3. Human invocation (no MULTICA_TASK_ID) stays outside checker and succeeds without spawning Python.
	code, _, errs, _ = g.execPush(pol, map[string]string{
		"MULTICA_TASK_ID":    "",
		proseguard.BundleEnv: "/nonexistent/must-not-run",
	}, "-C", g.workDir, "push", "origin", "feat/bad-prose:refs/heads/human-push")
	if code != 0 {
		t.Fatalf("human push should bypass prose checker, got code=%d errs=%s", code, errs)
	}

	// 3b. Off mode runs no checker even inside a managed run.
	offPol := DefaultPolicy()
	offPol.Prose = &proseguard.Policy{Version: 1, Mode: proseguard.ModeOff, ExpectedCheckerSHA256: g.bundleSHA}
	if code, _, errs, _ := g.execPush(offPol, map[string]string{proseguard.BundleEnv: "/nonexistent/must-not-run"}, "-C", g.workDir, "push", "origin", "feat/bad-prose:refs/heads/off-push"); code != 0 {
		t.Fatalf("off mode should not run checker: code=%d errs=%s", code, errs)
	}

	// 4. Tampered bundle in deny refuses; in shadow emits plugin-error and publishes.
	runGit(g.t, g.workDir, "checkout", "-q", "-b", "feat/err-prose", "main")
	writeRepoFile(g.t, g.workDir, "docs/err-prose.md", "# Err\nViolating; prose.\n")
	runGit(g.t, g.workDir, "add", "docs/err-prose.md")
	runGit(g.t, g.workDir, "commit", "-q", "-m", "docs: unpushed prose for bundle error test")
	badEnv := map[string]string{proseguard.BundleEnv: t.TempDir()}
	if code, _, _, _ := g.execPush(pol, badEnv, "-C", g.workDir, "push", "origin", "feat/err-prose:refs/heads/err-deny"); code != 2 {
		t.Fatalf("missing bundle in deny must refuse, got %d", code)
	}
	if code, _, errs, logStr := g.execPush(shadowPol, badEnv, "-C", g.workDir, "push", "origin", "feat/err-prose:refs/heads/err-shadow"); code != 0 || !strings.Contains(logStr, `"action":"plugin-error"`) {
		t.Fatalf("missing bundle in shadow must publish with plugin-error: code=%d errs=%s log=%s", code, errs, logStr)
	}

	// 5. Shallow clone whose outgoing history hits a graft returns explicit missing-ancestry error (never whole-file fallback).
	shallowDir := filepath.Join(t.TempDir(), "shallow")
	runGit(g.t, g.workDir, "clone", "--depth=1", "file://"+g.originDir, shallowDir)
	runGit(g.t, shallowDir, "config", "user.name", "Test User")
	runGit(g.t, shallowDir, "config", "user.email", "test@example.com")
	runGit(g.t, shallowDir, "checkout", "-q", "-b", "feat/shallow-branch")
	writeRepoFile(g.t, shallowDir, "docs/shallow.md", "# Shallow\nClean text.\n")
	runGit(g.t, shallowDir, "add", "docs/shallow.md")
	runGit(g.t, shallowDir, "commit", "-q", "-m", "docs: commit on shallow clone")
	// Remove origin's main knowledge locally by pretending remote is bare without main commit via pushing to fresh empty bare repo.
	emptyBare := filepath.Join(t.TempDir(), "empty.git")
	runGit(g.t, shallowDir, "init", "--bare", "-b", "main", emptyBare)
	runGit(g.t, shallowDir, "remote", "add", "emptyremote", emptyBare)
	if code, _, errs, _ := g.execPush(pol, nil, "-C", shallowDir, "push", "emptyremote", "feat/shallow-branch"); code != 2 || !strings.Contains(errs, "missing-ancestry") {
		t.Fatalf("shallow clone hitting graft must fail with missing-ancestry: code=%d errs=%s", code, errs)
	}

	// 6. Repository allowlist still blocks unapproved remote even if prose check is off or would pass.
	allowPol := g.denyPolicy()
	allowPol.RepositoryAllowlist = map[string][]string{"example-org": {"only-this"}}
	if code, _, errs, _ := g.execPush(allowPol, nil, "-C", g.workDir, "push", "https://github.com/example-org/forbidden.git", "HEAD"); code != 2 || !strings.Contains(errs, "allowlist") {
		t.Fatalf("allowlist must still run before prose preflight: code=%d errs=%s", code, errs)
	}
}

func TestGitPushConfiguredRemotePushAndMatchingDefault(t *testing.T) {
	g := newGitTestEnv(t)
	pol := g.denyPolicy()

	// 1. remote.<name>.push configured with a bad second branch while HEAD is clean.
	runGit(g.t, g.workDir, "checkout", "-q", "-b", "feat/clean-head", "main")
	writeRepoFile(g.t, g.workDir, "docs/clean-head.md", "# Clean\nClean head line.\n")
	runGit(g.t, g.workDir, "add", "docs/clean-head.md")
	runGit(g.t, g.workDir, "commit", "-q", "-m", "docs: clean head")

	runGit(g.t, g.workDir, "checkout", "-q", "-b", "feat/bad-second", "main")
	writeRepoFile(g.t, g.workDir, "docs/bad-second.md", "# Bad Second\nSecond branch; fails.\n")
	runGit(g.t, g.workDir, "add", "docs/bad-second.md")
	runGit(g.t, g.workDir, "commit", "-q", "-m", "docs: bad second branch")

	runGit(g.t, g.workDir, "checkout", "-q", "feat/clean-head")
	runGit(g.t, g.workDir, "config", "--add", "remote.origin.push", "refs/heads/feat/clean-head")
	runGit(g.t, g.workDir, "config", "--add", "remote.origin.push", "refs/heads/feat/bad-second")

	beforeOriginRefs := runGit(g.t, g.originDir, "show-ref")
	code, _, errs, logStr := g.execPush(pol, nil, "-C", g.workDir, "push", "origin")
	if code != 2 {
		t.Fatalf("plain push with remote.origin.push bad second branch must exit 2, got %d errs=%s log=%s", code, errs, logStr)
	}
	if afterOriginRefs := runGit(g.t, g.originDir, "show-ref"); afterOriginRefs != beforeOriginRefs {
		t.Fatalf("remote refs mutated on refused remote.origin.push:\nbefore:\n%s\nafter:\n%s", beforeOriginRefs, afterOriginRefs)
	}

	// Clean remote.origin.push pair succeeds and updates both branches.
	runGit(g.t, g.workDir, "checkout", "-q", "-b", "feat/clean-second", "main")
	writeRepoFile(g.t, g.workDir, "docs/clean-second.md", "# Clean Second\nClean second line.\n")
	runGit(g.t, g.workDir, "add", "docs/clean-second.md")
	runGit(g.t, g.workDir, "commit", "-q", "-m", "docs: clean second branch")
	wantSecond := runGit(g.t, g.workDir, "rev-parse", "HEAD")

	runGit(g.t, g.workDir, "checkout", "-q", "feat/clean-head")
	wantHead := runGit(g.t, g.workDir, "rev-parse", "HEAD")
	runGit(g.t, g.workDir, "config", "--unset-all", "remote.origin.push")
	runGit(g.t, g.workDir, "config", "--add", "remote.origin.push", "refs/heads/feat/clean-head")
	runGit(g.t, g.workDir, "config", "--add", "remote.origin.push", "refs/heads/feat/clean-second")

	if code, _, errs, _ := g.execPush(pol, nil, "-C", g.workDir, "push", "origin"); code != 0 {
		t.Fatalf("clean remote.origin.push failed: code=%d errs=%s", code, errs)
	}
	if got := runGit(g.t, g.originDir, "rev-parse", "refs/heads/feat/clean-head"); got != wantHead {
		t.Fatalf("clean-head not updated: got=%s want=%s", got, wantHead)
	}
	if got := runGit(g.t, g.originDir, "rev-parse", "refs/heads/feat/clean-second"); got != wantSecond {
		t.Fatalf("clean-second not updated: got=%s want=%s", got, wantSecond)
	}

	// 2. push.default=matching with a bad matching branch while HEAD is clean on main.
	runGit(g.t, g.workDir, "config", "--unset-all", "remote.origin.push")
	runGit(g.t, g.workDir, "checkout", "-q", "-b", "feat/matching", "main")
	writeRepoFile(g.t, g.workDir, "docs/matching.md", "# Matching\nInitial clean matching line.\n")
	runGit(g.t, g.workDir, "add", "docs/matching.md")
	runGit(g.t, g.workDir, "commit", "-q", "-m", "docs: seed matching branch")
	runGit(g.t, g.workDir, "push", "-q", "origin", "feat/matching")

	// Add a violating commit to feat/matching, then check out clean main as HEAD.
	writeRepoFile(g.t, g.workDir, "docs/matching.md", "# Matching\nInitial clean matching line.\nAdded violation; refused.\n")
	runGit(g.t, g.workDir, "add", "docs/matching.md")
	runGit(g.t, g.workDir, "commit", "-q", "-m", "docs: violating matching branch")
	runGit(g.t, g.workDir, "checkout", "-q", "main")

	beforeOriginRefs = runGit(g.t, g.originDir, "show-ref")
	code, _, errs, logStr = g.execPush(pol, nil, "-C", g.workDir, "-c", "push.default=matching", "push", "origin")
	if code != 2 {
		t.Fatalf("push.default=matching with bad matching branch must exit 2, got %d errs=%s log=%s", code, errs, logStr)
	}
	if afterOriginRefs := runGit(g.t, g.originDir, "show-ref"); afterOriginRefs != beforeOriginRefs {
		t.Fatalf("remote refs mutated on refused push.default=matching:\nbefore:\n%s\nafter:\n%s", beforeOriginRefs, afterOriginRefs)
	}

	// Replace feat/matching with a clean commit and verify push.default=matching passes and updates remote.
	runGit(g.t, g.workDir, "checkout", "-q", "feat/matching")
	runGit(g.t, g.workDir, "reset", "--hard", "-q", "HEAD~1")
	writeRepoFile(g.t, g.workDir, "docs/matching.md", "# Matching\nInitial clean matching line.\nClean update.\n")
	runGit(g.t, g.workDir, "add", "docs/matching.md")
	runGit(g.t, g.workDir, "commit", "-q", "-m", "docs: clean matching branch")
	wantMatching := runGit(g.t, g.workDir, "rev-parse", "HEAD")
	runGit(g.t, g.workDir, "checkout", "-q", "main")

	if code, _, errs, _ := g.execPush(pol, nil, "-C", g.workDir, "-c", "push.default=matching", "push", "origin"); code != 0 {
		t.Fatalf("clean push.default=matching failed: code=%d errs=%s", code, errs)
	}
	if got := runGit(g.t, g.originDir, "rev-parse", "refs/heads/feat/matching"); got != wantMatching {
		t.Fatalf("feat/matching not updated on clean matching push: got=%s want=%s", got, wantMatching)
	}

	// 3. Unknown push.default fails explicitly rather than silently checking only HEAD.
	if code, _, errs, _ := g.execPush(pol, nil, "-C", g.workDir, "-c", "push.default=unknown-mode", "push", "origin"); code != 2 || !strings.Contains(errs, "push.default") {
		t.Fatalf("unknown push.default must fail explicitly: code=%d errs=%s", code, errs)
	}
}
