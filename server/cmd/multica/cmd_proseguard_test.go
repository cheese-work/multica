package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/multica-ai/multica/server/internal/guard"
	"github.com/multica-ai/multica/server/internal/proseguard"
)

const cliSyntheticCheckerPy = `#!/usr/bin/env python3
import base64
import hashlib
import json
import os
import re
import sys

CODE_SPAN_RE = re.compile(r"(` + "`" + `+)([\s\S]*?)\1")
INLINE_LINK_RE = re.compile(r"!?\[([^\]]*)\]\(([^)\n]+)\)")
RHC2_LINE_RE = re.compile(r"(?m)^[ \t]*(?:[-*][ \t]+)?(?:Reviewer|Signed|Author|Verdict|Candidate|SHA|Plan SHA256):[^\r\n]*$")

def mask_text(text):
    chars = list(text)
    def blank(s, e):
        for i in range(s, e):
            if chars[i] not in ("\n", "\r"):
                chars[i] = " "
    lines = text.splitlines(keepends=True)
    in_fence = False
    offset = 0
    for line in lines:
        s = offset
        e = offset + len(line)
        offset = e
        stripped = line.lstrip(" ")
        if stripped.startswith("` + "```" + `") or stripped.startswith("~~~"):
            blank(s, e)
            in_fence = not in_fence
            continue
        if in_fence:
            blank(s, e)
    cur = "".join(chars)
    for m in CODE_SPAN_RE.finditer(cur):
        blank(m.start(), m.end())
    cur = "".join(chars)
    for m in INLINE_LINK_RE.finditer(cur):
        blank(m.start(2) - 1, m.end(0))
    cur = "".join(chars)
    for m in RHC2_LINE_RE.finditer(cur):
        blank(m.start(), m.end())
    return "".join(chars)

def bundle_sha():
    me = os.path.abspath(__file__)
    with open(me, "rb") as fh:
        h = hashlib.sha256(fh.read()).hexdigest()
    return hashlib.sha256(f"ste-checker/1:ste-r2/1:{h}:{h}".encode("utf-8")).hexdigest()

def in_ranges(line, end_line, ranges):
    if ranges is None:
        return True
    for r in ranges:
        if end_line >= r[0] and line <= r[1]:
            return True
    return False

def main():
    count_file = os.environ.get("CLI_PROSE_CHECKER_COUNT_FILE", "")
    if count_file:
        with open(count_file, "a", encoding="utf-8") as fh:
            fh.write("1\n")
    req = json.loads(sys.stdin.read())
    pol = req.get("policy") or {}
    mode = pol.get("mode", "off")
    active = set(pol.get("active_deny_rules") or [])
    b_sha = bundle_sha()
    out_cands = []
    any_refuse = False
    any_findings = False

    for idx, c in enumerate(req.get("candidates") or []):
        cid = str(c.get("id", idx))
        route = c.get("route", "")
        kind = c.get("kind", "comment")
        if c.get("content_b64") is not None:
            raw = base64.b64decode(c["content_b64"])
            text = raw.decode("utf-8")
        else:
            text = c.get("content", "")
            raw = text.encode("utf-8")
        raw_sha = hashlib.sha256(raw).hexdigest()
        ranges = c.get("changed_ranges") if "changed_ranges" in c else None
        masked = mask_text(text)
        viols = []
        raw_lines = text.splitlines(keepends=True)
        line_starts = []
        off = 0
        for rl in raw_lines:
            line_starts.append(off)
            off += len(rl.encode("utf-8"))
        for lno, mline in enumerate(masked.splitlines(), 1):
            for m in re.finditer(r";", mline):
                if not in_ranges(lno, lno, ranges):
                    continue
                col = m.start() + 1
                boff = (line_starts[lno - 1] if lno - 1 < len(line_starts) else 0) + len(raw_lines[lno - 1][:col - 1].encode("utf-8"))
                blocking = "semicolon" in active
                viols.append({
                    "line": lno,
                    "col": col,
                    "end_line": lno,
                    "end_col": col + 1,
                    "byte_offset": boff,
                    "byte_length": 1,
                    "severity": "hard",
                    "blocking": blocking,
                    "rule": "semicolon",
                    "match": ";",
                    "message": "Semicolon joins clauses; split into two sentences.",
                })
        b_cnt = sum(1 for v in viols if v["blocking"])
        ev = "findings" if viols else "clean"
        if viols:
            any_findings = True
        disp = "refuse" if (mode == "deny" and b_cnt > 0) else "publish"
        if disp == "refuse":
            any_refuse = True
        action = "refused" if disp == "refuse" else ("shadow-hit" if viols else "pass")
        out_cands.append({
            "id": cid,
            "route": route,
            "kind": kind,
            "evaluation": ev,
            "disposition": disp,
            "candidate_sha256": raw_sha,
            "raw_sha256": raw_sha,
            "blob_sha256": raw_sha,
            "changed_ranges": ranges,
            "changed_ranges_sha256": None,
            "byte_length": len(raw),
            "word_count": len(text.split()),
            "blocking_count": b_cnt,
            "advisory_count": len(viols) - b_cnt,
            "violations": viols,
            "exclusion_reason": None,
            "elapsed_ms": 1.0,
            "error": None,
            "guard_decision": {
                "plugin": "ste-prose",
                "action": action,
                "mode": mode,
                "evaluation": ev,
                "disposition": disp,
                "route": route,
                "candidate_id": cid,
                "issue": c.get("issue") or req.get("run", {}).get("issue"),
                "candidate_sha256": raw_sha,
                "checker_version": "ste-checker/1",
                "policy_version": 1,
                "blocking_rules": ["semicolon"] if b_cnt > 0 else [],
                "advisory_rules": [],
                "elapsed_ms": 1.0,
                "error_code": None,
                "line": f"ste-prose: {action}",
            },
        })

    top_eval = "findings" if any_findings else "clean"
    top_disp = "refuse" if any_refuse else "publish"
    sys.stdout.write(json.dumps({
        "schema": "ste-checker-batch-response/1",
        "evaluation": top_eval,
        "disposition": top_disp,
        "elapsed_ms": 1.0,
        "checker": {
            "version": "ste-checker/1",
            "rule_set_version": "ste-r2/1",
            "checker_sha256": b_sha,
            "pipeline_sha256": b_sha,
            "linter_sha256": b_sha,
        },
        "policy": {
            "version": 1,
            "mode": mode,
            "active_deny_rules": sorted(active),
            "policy_sha256": pol.get("policy_sha256"),
        },
        "run": req.get("run") or {},
        "candidates": out_cands,
        "error": None,
    }) + "\n")
    return 2 if top_disp == "refuse" else 0

if __name__ == "__main__":
    sys.exit(main())
`

type cliProseFixture struct {
	workDir     string
	checkerPath string
	checkerSHA  string
	countFile   string
	logFile     string
	evidenceDir string
}

func setupCLIProseEnv(t *testing.T, mode string, rules []string, managed bool) *cliProseFixture {
	t.Helper()
	checkerDir := t.TempDir()
	checkerPath := os.Getenv("TEST_PROSEGUARD_CHECKER_PATH")
	var checkerSHA string
	if checkerPath != "" {
		pBytes, err := os.ReadFile(checkerPath)
		if err != nil {
			t.Fatalf("read external checker: %v", err)
		}
		lBytes, err := os.ReadFile(filepath.Join(filepath.Dir(checkerPath), "ste-lint.py"))
		if err != nil {
			t.Fatalf("read external linter: %v", err)
		}
		pSum := sha256.Sum256(pBytes)
		lSum := sha256.Sum256(lBytes)
		bSum := sha256.Sum256([]byte("ste-checker/1:ste-r2/1:" + hex.EncodeToString(pSum[:]) + ":" + hex.EncodeToString(lSum[:])))
		checkerSHA = hex.EncodeToString(bSum[:])
	} else {
		checkerPath = filepath.Join(checkerDir, "checker.py")
		if err := os.WriteFile(checkerPath, []byte(cliSyntheticCheckerPy), 0o700); err != nil {
			t.Fatal(err)
		}
		meSum := sha256.Sum256([]byte(cliSyntheticCheckerPy))
		meHex := hex.EncodeToString(meSum[:])
		bSum := sha256.Sum256([]byte("ste-checker/1:ste-r2/1:" + meHex + ":" + meHex))
		checkerSHA = hex.EncodeToString(bSum[:])
	}

	policyDir := t.TempDir()
	policyDoc := map[string]any{
		"version": 1,
		"plugins": []any{},
		"prose": map[string]any{
			"version":           1,
			"mode":              mode,
			"active_deny_rules": rules,
			"checker_sha256":    checkerSHA,
			"timeout_ms":        3000,
		},
	}
	policyBytes, err := json.Marshal(policyDoc)
	if err != nil {
		t.Fatal(err)
	}
	policySum := sha256.Sum256(policyBytes)
	policyHex := hex.EncodeToString(policySum[:])
	policyPath := filepath.Join(policyDir, "guard-policy.json")
	if err := os.WriteFile(policyPath, policyBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	workDir := t.TempDir()
	prevWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(prevWD) })

	countFile := filepath.Join(policyDir, "checker-count.txt")
	logFile := filepath.Join(policyDir, "guard.jsonl")
	evidenceDir := filepath.Join(policyDir, "evidence")

	t.Setenv(guard.PolicyEnv, policyPath)
	t.Setenv(guard.PolicySHAEnv, policyHex)
	t.Setenv(guard.LogEnv, logFile)
	t.Setenv(proseguard.CheckerPathEnv, checkerPath)
	t.Setenv(proseguard.CheckerSHAEnv, checkerSHA)
	t.Setenv(proseguard.EvidenceDirEnv, evidenceDir)
	t.Setenv("CLI_PROSE_CHECKER_COUNT_FILE", countFile)
	t.Setenv("MULTICA_WORKSPACE_ID", "ws-prose-test")
	t.Setenv("MULTICA_TOKEN", "mat_prose_test")

	if managed {
		t.Setenv("MULTICA_TASK_ID", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
		t.Setenv("MULTICA_AGENT_ID", "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")
		t.Setenv("MULTICA_HARNESS", "codex")
	} else {
		t.Setenv("MULTICA_TASK_ID", "")
		t.Setenv("MULTICA_AGENT_ID", "")
		t.Setenv("MULTICA_HARNESS", "")
	}

	return &cliProseFixture{
		workDir:     workDir,
		checkerPath: checkerPath,
		checkerSHA:  checkerSHA,
		countFile:   countFile,
		logFile:     logFile,
		evidenceDir: evidenceDir,
	}
}

func resetCobraFlags(t *testing.T, cmd *cobra.Command) {
	t.Helper()
	type savedFlag struct {
		val     string
		changed bool
		slice   []string
		isSlice bool
	}
	saved := map[string]savedFlag{}
	cmd.Flags().VisitAll(func(f *pflag.Flag) {
		sf := savedFlag{val: f.Value.String(), changed: f.Changed}
		if sv, ok := f.Value.(pflag.SliceValue); ok {
			sf.isSlice = true
			sf.slice = append([]string(nil), sv.GetSlice()...)
		}
		saved[f.Name] = sf
	})
	t.Cleanup(func() {
		cmd.Flags().VisitAll(func(f *pflag.Flag) {
			sf, ok := saved[f.Name]
			if !ok {
				return
			}
			if sf.isSlice {
				if sv, ok := f.Value.(pflag.SliceValue); ok {
					_ = sv.Replace(sf.slice)
				}
			} else {
				_ = f.Value.Set(sf.val)
			}
			f.Changed = sf.changed
		})
	})
}

func writeWorkdirFile(t *testing.T, relName, content string) string {
	t.Helper()
	p := filepath.Join(".", relName)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestProseGuardCLICommentAddAndUpdate(t *testing.T) {
	const issueUUID = "11111111-1111-4111-8111-111111111111"
	const commentUUID = "22222222-2222-4222-8222-222222222222"
	const steerAgentUUID = "33333333-3333-4333-8333-333333333333"
	const steerTaskUUID = "44444444-4444-4444-8444-444444444444"

	setupCLIProseEnv(t, proseguard.ModeDeny, []string{"semicolon"}, true)

	var uploadCount atomic.Int32
	var commentPostCount atomic.Int32
	var commentUpdateCount atomic.Int32
	var lastCommentBody string
	var simulateDropFirstPost atomic.Bool
	idempotentSaved := map[string]map[string]any{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && (r.URL.Path == "/api/issues/"+issueUUID || r.URL.Path == "/api/issues/MUL-101"):
			_ = json.NewEncoder(w).Encode(map[string]any{"id": issueUUID, "identifier": "MUL-101"})
		case r.Method == http.MethodGet && r.URL.Path == "/api/issues/"+issueUUID+"/task-runs":
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"id":             steerTaskUUID,
				"agent_id":       steerAgentUUID,
				"agent_name":     "worker-beta",
				"status":         "running",
				"can_supplement": true,
			}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/agents/"+steerAgentUUID:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":   steerAgentUUID,
				"name": "worker-beta",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/upload-file":
			n := uploadCount.Add(1)
			attID := "55555555-5555-4555-8555-555555555555"
			_ = n
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           attID,
				"filename":     "plan-note.md",
				"content_type": "text/markdown",
				"markdown_url": "https://files.example.test/att/" + attID,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/issues/"+issueUUID+"/comments/idempotent":
			key := r.Header.Get("Idempotency-Key")
			if saved, ok := idempotentSaved[key]; ok {
				w.Header().Set("Idempotent-Replayed", "true")
				_ = json.NewEncoder(w).Encode(saved)
				return
			}
			http.NotFound(w, r)
		case r.Method == http.MethodPost && r.URL.Path == "/api/issues/"+issueUUID+"/comments":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			lastCommentBody, _ = body["content"].(string)
			commentPostCount.Add(1)
			saved := map[string]any{
				"id":      commentUUID,
				"content": lastCommentBody,
			}
			if key := r.Header.Get("Idempotency-Key"); key != "" {
				idempotentSaved[key] = saved
			}
			if simulateDropFirstPost.Load() {
				http.Error(w, `{"error":"upstream gateway timeout after commit"}`, http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(saved)
		case r.Method == http.MethodPut && r.URL.Path == "/api/comments/"+commentUUID:
			commentUpdateCount.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": commentUUID, "revision": 2})
		default:
			t.Errorf("unexpected server call: %s %s", r.Method, r.URL.String())
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("MULTICA_SERVER_URL", srv.URL)

	// 1. Hard prose in comment body -> zero uploads, zero comment POST, draft preserved.
	t.Run("hard comment body refuses before upload and preserves draft", func(t *testing.T) {
		resetCobraFlags(t, issueCommentAddCmd)
		bodyText := "First clause; second clause.\n"
		replyFile := writeWorkdirFile(t, "bad-reply.md", bodyText)
		attFile := writeWorkdirFile(t, "clean-plan.md", "Clean attachment sentence.\n")

		_ = issueCommentAddCmd.Flags().Set("content-file", replyFile)
		_ = issueCommentAddCmd.Flags().Set("attachment", attFile)
		_ = issueCommentAddCmd.Flags().Set("output", "json")

		err := runIssueCommentAdd(issueCommentAddCmd, []string{"MUL-101"})
		if err == nil {
			t.Fatal("expected hard comment body to be refused in deny mode")
		}
		if uploadCount.Load() != 0 || commentPostCount.Load() != 0 {
			t.Fatalf("mutations occurred on refusal: uploads=%d posts=%d", uploadCount.Load(), commentPostCount.Load())
		}
		diskBytes, readErr := os.ReadFile(replyFile)
		if readErr != nil || string(diskBytes) != bodyText {
			t.Fatalf("draft file was altered or lost: err=%v got=%q", readErr, string(diskBytes))
		}
	})

	// 2. Clean comment body + bad Markdown attachment -> zero uploads, zero comment POST.
	t.Run("hard markdown attachment refuses before upload", func(t *testing.T) {
		resetCobraFlags(t, issueCommentAddCmd)
		replyFile := writeWorkdirFile(t, "clean-reply.md", "See [plan](./plan-bad.md).\n")
		badAtt := writeWorkdirFile(t, "plan-bad.md", "Plan intro; hard semicolon.\n")

		_ = issueCommentAddCmd.Flags().Set("content-file", replyFile)
		_ = issueCommentAddCmd.Flags().Set("attachment", badAtt)
		_ = issueCommentAddCmd.Flags().Set("output", "json")

		err := runIssueCommentAdd(issueCommentAddCmd, []string{"MUL-101"})
		if err == nil {
			t.Fatal("expected bad Markdown attachment to be refused before upload")
		}
		if uploadCount.Load() != 0 || commentPostCount.Load() != 0 {
			t.Fatalf("mutations occurred on attachment refusal: uploads=%d posts=%d", uploadCount.Load(), commentPostCount.Load())
		}
	})

	// 3. Clean comment + Markdown attachment + uncertain retry -> posts once, rewrites link safely, replays on retry without re-uploading.
	t.Run("clean comment with attachment rewrites link and preserves idempotent retry", func(t *testing.T) {
		resetCobraFlags(t, issueCommentAddCmd)
		replyFile := writeWorkdirFile(t, "good-reply.md", "Attached [plan](./plan-note.md) with `a; b` code.\n")
		goodAtt := writeWorkdirFile(t, "plan-note.md", "Clean plan content.\n")

		_ = issueCommentAddCmd.Flags().Set("content-file", replyFile)
		_ = issueCommentAddCmd.Flags().Set("attachment", goodAtt)
		_ = issueCommentAddCmd.Flags().Set("output", "json")

		simulateDropFirstPost.Store(true)
		firstErr := runIssueCommentAdd(issueCommentAddCmd, []string{"MUL-101"})
		simulateDropFirstPost.Store(false)
		if firstErr == nil {
			t.Fatal("expected simulated uncertain 500 error on first attempt")
		}
		if uploadCount.Load() != 1 || commentPostCount.Load() < 1 {
			t.Fatalf("after first attempt: uploads=%d posts=%d, want 1 upload and >=1 post attempt", uploadCount.Load(), commentPostCount.Load())
		}
		postsAfterFirst := commentPostCount.Load()
		if !strings.Contains(lastCommentBody, "https://files.example.test/att/") {
			t.Fatalf("expected rewritten attachment URL in body, got %q", lastCommentBody)
		}

		// Retry same command in same task: lookupIdempotentComment replays without uploading or posting a second time.
		_, retryErr := captureStdout(t, func() error {
			return runIssueCommentAdd(issueCommentAddCmd, []string{"MUL-101"})
		})
		if retryErr != nil {
			t.Fatalf("idempotent retry failed: %v", retryErr)
		}
		if uploadCount.Load() != 1 || commentPostCount.Load() != postsAfterFirst {
			t.Fatalf("idempotent retry duplicated work: uploads=%d posts=%d (want 1 and %d)", uploadCount.Load(), commentPostCount.Load(), postsAfterFirst)
		}
	})

	// 4. Steer mention assembly passes preflight when clean and refuses when prose violates.
	t.Run("steer comment pre-assembles mention before preflight", func(t *testing.T) {
		resetCobraFlags(t, issueCommentAddCmd)
		steerReply := writeWorkdirFile(t, "steer-clean.md", "Please check the latest test output.\n")
		_ = issueCommentAddCmd.Flags().Set("content-file", steerReply)
		_ = issueCommentAddCmd.Flags().Set("steer-active", "true")
		_ = issueCommentAddCmd.Flags().Set("output", "json")

		if _, err := captureStdout(t, func() error {
			return runIssueCommentAdd(issueCommentAddCmd, []string{"MUL-101"})
		}); err != nil {
			t.Fatalf("clean steer comment failed: %v", err)
		}
		if !strings.Contains(lastCommentBody, "mention://agent/"+steerAgentUUID) {
			t.Fatalf("steer mention missing from posted body: %q", lastCommentBody)
		}
	})

	// 5. Comment update refuses hard prose and allows clean prose.
	t.Run("comment update enforces prose preflight before PUT", func(t *testing.T) {
		resetCobraFlags(t, issueCommentUpdateCmd)
		badUpd := writeWorkdirFile(t, "upd-bad.md", "Updated clause; second clause.\n")
		_ = issueCommentUpdateCmd.Flags().Set("content-file", badUpd)
		_ = issueCommentUpdateCmd.Flags().Set("expected-revision", "1")
		_ = issueCommentUpdateCmd.Flags().Set("output", "json")

		if err := runIssueCommentUpdate(issueCommentUpdateCmd, []string{commentUUID}); err == nil {
			t.Fatal("expected comment update with semicolon to be refused")
		}
		if commentUpdateCount.Load() != 0 {
			t.Fatalf("PUT /api/comments ran on refused update: count=%d", commentUpdateCount.Load())
		}

		resetCobraFlags(t, issueCommentUpdateCmd)
		goodUpd := writeWorkdirFile(t, "upd-good.md", "Updated clause. Second sentence.\n")
		_ = issueCommentUpdateCmd.Flags().Set("content-file", goodUpd)
		_ = issueCommentUpdateCmd.Flags().Set("expected-revision", "1")
		_ = issueCommentUpdateCmd.Flags().Set("output", "json")
		if _, err := captureStdout(t, func() error {
			return runIssueCommentUpdate(issueCommentUpdateCmd, []string{commentUUID})
		}); err != nil {
			t.Fatalf("clean comment update failed: %v", err)
		}
		if commentUpdateCount.Load() != 1 {
			t.Fatalf("commentUpdateCount = %d, want 1", commentUpdateCount.Load())
		}
	})
}

func TestProseGuardCLIIssueCreateAndEditDescription(t *testing.T) {
	const issueUUID = "11111111-1111-4111-8111-111111111111"
	fx := setupCLIProseEnv(t, proseguard.ModeDeny, []string{"semicolon"}, true)

	var uploadCount atomic.Int32
	var createCount atomic.Int32
	var editCount atomic.Int32
	serverDesc := "Legacy human note; keep this.\n\n```sh\necho one\n```\n\nTarget paragraph.\n"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/upload-file":
			uploadCount.Add(1)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           "66666666-6666-4666-8666-666666666666",
				"filename":     "spec.md",
				"content_type": "text/markdown",
				"markdown_url": "https://files.example.test/att/666",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/issues":
			createCount.Add(1)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": issueUUID, "identifier": "MUL-200", "title": "Created", "status": "todo", "priority": "medium"})
		case r.Method == http.MethodGet && (r.URL.Path == "/api/issues/"+issueUUID || r.URL.Path == "/api/issues/MUL-200"):
			_ = json.NewEncoder(w).Encode(map[string]any{"id": issueUUID, "identifier": "MUL-200", "description": serverDesc, "description_revision": 3})
		case r.Method == http.MethodPost && r.URL.Path == "/api/issues/"+issueUUID+"/description/edits":
			editCount.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": issueUUID, "identifier": "MUL-200", "title": "Created", "description_revision": 4})
		default:
			t.Errorf("unexpected server call: %s %s", r.Method, r.URL.String())
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("MULTICA_SERVER_URL", srv.URL)

	// Metadata-only create does not start Python.
	t.Run("metadata-only issue create skips python", func(t *testing.T) {
		_ = os.Remove(fx.countFile)
		resetCobraFlags(t, issueCreateCmd)
		_ = issueCreateCmd.Flags().Set("title", "Metadata only task")
		_ = issueCreateCmd.Flags().Set("output", "json")

		if _, err := captureStdout(t, func() error {
			return runIssueCreate(issueCreateCmd, nil)
		}); err != nil {
			t.Fatalf("metadata-only create failed: %v", err)
		}
		if createCount.Load() != 1 {
			t.Fatalf("createCount = %d, want 1", createCount.Load())
		}
		if _, statErr := os.Stat(fx.countFile); !os.IsNotExist(statErr) {
			t.Fatal("metadata-only issue create invoked Python checker")
		}
	})

	// Hard description or attachment on issue create -> zero uploads, zero POST /api/issues.
	t.Run("issue create refuses hard description or attachment before upload and create", func(t *testing.T) {
		createCount.Store(0)
		uploadCount.Store(0)
		resetCobraFlags(t, issueCreateCmd)
		badDesc := writeWorkdirFile(t, "create-bad.md", "Bad clause; another clause.\n")
		cleanAtt := writeWorkdirFile(t, "spec.md", "Clean attachment.\n")
		_ = issueCreateCmd.Flags().Set("title", "Blocked create")
		_ = issueCreateCmd.Flags().Set("description-file", badDesc)
		_ = issueCreateCmd.Flags().Set("attachment", cleanAtt)
		_ = issueCreateCmd.Flags().Set("output", "json")

		if err := runIssueCreate(issueCreateCmd, nil); err == nil {
			t.Fatal("expected issue create with bad description to be refused")
		}
		if uploadCount.Load() != 0 || createCount.Load() != 0 {
			t.Fatalf("mutations occurred: uploads=%d creates=%d", uploadCount.Load(), createCount.Load())
		}
	})

	// issue edit-description uses server description for fence masking and changed-line attribution.
	t.Run("edit-description masks fenced code from existing description and scopes to changed lines", func(t *testing.T) {
		editCount.Store(0)
		resetCobraFlags(t, issueEditDescriptionCmd)
		_ = issueEditDescriptionCmd.Flags().Set("old", "echo one")
		_ = issueEditDescriptionCmd.Flags().Set("new", "echo one; echo two")
		_ = issueEditDescriptionCmd.Flags().Set("output", "json")
		if _, err := captureStdout(t, func() error {
			return runIssueEditDescription(issueEditDescriptionCmd, []string{"MUL-200"})
		}); err != nil {
			t.Fatalf("fenced code replacement was falsely refused: %v", err)
		}
		if editCount.Load() != 1 {
			t.Fatalf("editCount = %d, want 1", editCount.Load())
		}

		// Clean prose replacement succeeds despite existing human semicolon on line 1.
		resetCobraFlags(t, issueEditDescriptionCmd)
		_ = issueEditDescriptionCmd.Flags().Set("old", "Target paragraph.")
		_ = issueEditDescriptionCmd.Flags().Set("new", "Updated clean paragraph.")
		_ = issueEditDescriptionCmd.Flags().Set("output", "json")
		if _, err := captureStdout(t, func() error {
			return runIssueEditDescription(issueEditDescriptionCmd, []string{"MUL-200"})
		}); err != nil {
			t.Fatalf("clean prose replacement refused by existing semicolon: %v", err)
		}
		if editCount.Load() != 2 {
			t.Fatalf("editCount = %d, want 2", editCount.Load())
		}

		// Newly introduced prose semicolon refuses before POST /description/edits.
		resetCobraFlags(t, issueEditDescriptionCmd)
		_ = issueEditDescriptionCmd.Flags().Set("old", "Target paragraph.")
		_ = issueEditDescriptionCmd.Flags().Set("new", "Updated bad; paragraph.")
		_ = issueEditDescriptionCmd.Flags().Set("output", "json")
		if err := runIssueEditDescription(issueEditDescriptionCmd, []string{"MUL-200"}); err == nil {
			t.Fatal("expected newly introduced semicolon in edit-description to be refused")
		}
		if editCount.Load() != 2 {
			t.Fatalf("refused edit-description still hit POST: editCount=%d", editCount.Load())
		}
	})
}

// REQUIRED_TEST id=FP-01 severity=P1 class=failure-path fix=step 2
// Plan SHA256: 7f2e8d3770f5983dbbef2db50cb2eb041493fc2100350402c3e0fbfb93680870
//
// Proves that a managed agent running `issue update --description-file` over an
// existing issue description containing legacy human semicolons:
//  1. PASSES in deny mode when only clean agent prose lines are added/modified;
//  2. REFUSES in deny mode before any workflow PUT, attachment upload, or issue
//     PUT when a newly added or changed agent line introduces a hard violation.
func TestProseGuardFP01IssueUpdateDescriptionRetainsHumanSemicolons(t *testing.T) {
	const issueUUID = "11111111-1111-4111-8111-111111111111"
	setupCLIProseEnv(t, proseguard.ModeDeny, []string{"semicolon"}, true)

	existingHumanDesc := "Human context clause one; human clause two.\n Legacy constraints; keep intact.\n"
	var workflowPutCount atomic.Int32
	var uploadCount atomic.Int32
	var issuePutCount atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && (r.URL.Path == "/api/issues/"+issueUUID || r.URL.Path == "/api/issues/MUL-301"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                   issueUUID,
				"identifier":           "MUL-301",
				"title":                "Legacy issue",
				"description":          existingHumanDesc,
				"description_revision": 7,
			})
		case r.Method == http.MethodPut && r.URL.Path == "/api/issues/"+issueUUID+"/workflow":
			workflowPutCount.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": issueUUID, "identifier": "MUL-301", "revision": 8})
		case r.Method == http.MethodPost && r.URL.Path == "/api/upload-file":
			uploadCount.Add(1)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           "77777777-7777-4777-8777-777777777777",
				"filename":     "note.md",
				"content_type": "text/markdown",
				"markdown_url": "https://files.example.test/att/777",
			})
		case r.Method == http.MethodPut && r.URL.Path == "/api/issues/"+issueUUID:
			issuePutCount.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":         issueUUID,
				"identifier": "MUL-301",
				"title":      "Legacy issue",
				"status":     "in_progress",
				"priority":   "high",
			})
		default:
			t.Errorf("unexpected server call: %s %s", r.Method, r.URL.String())
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("MULTICA_SERVER_URL", srv.URL)

	// Part 1: Retaining human semicolons while appending clean agent prose PASSES in deny.
	resetCobraFlags(t, issueUpdateCmd)
	cleanReplacement := existingHumanDesc + "\n## Agent Scope\nAdded clean implementation summary.\n"
	cleanDescPath := writeWorkdirFile(t, "fp01-clean.md", cleanReplacement)
	_ = issueUpdateCmd.Flags().Set("description-file", cleanDescPath)
	_ = issueUpdateCmd.Flags().Set("output", "json")

	if _, err := captureStdout(t, func() error {
		return runIssueUpdate(issueUpdateCmd, []string{"MUL-301"})
	}); err != nil {
		t.Fatalf("FP-01 failed: clean update retaining human semicolons was refused: %v", err)
	}
	if issuePutCount.Load() != 1 {
		t.Fatalf("issuePutCount = %d, want 1", issuePutCount.Load())
	}

	// Part 2: Adding a new violating agent line REFUSES before workflow switch, upload, or issue PUT.
	issuePutCount.Store(0)
	workflowPutCount.Store(0)
	uploadCount.Store(0)
	resetCobraFlags(t, issueUpdateCmd)

	badReplacement := existingHumanDesc + "\n## Agent Scope\nAdded bad clause; newly introduced semicolon.\n"
	badDescPath := writeWorkdirFile(t, "fp01-bad.md", badReplacement)
	cleanAttPath := writeWorkdirFile(t, "note.md", "Clean attachment body.\n")

	_ = issueUpdateCmd.Flags().Set("workflow", "wf-custom")
	_ = issueUpdateCmd.Flags().Set("attachment", cleanAttPath)
	_ = issueUpdateCmd.Flags().Set("description-file", badDescPath)
	_ = issueUpdateCmd.Flags().Set("output", "json")

	err := runIssueUpdate(issueUpdateCmd, []string{"MUL-301"})
	if err == nil {
		t.Fatal("FP-01 control failed: new violating line in issue update was not refused")
	}
	if workflowPutCount.Load() != 0 || uploadCount.Load() != 0 || issuePutCount.Load() != 0 {
		t.Fatalf("FP-01 ordering broken: workflowPuts=%d uploads=%d issuePuts=%d (all must be 0)",
			workflowPutCount.Load(), uploadCount.Load(), issuePutCount.Load())
	}
	diskBytes, readErr := os.ReadFile(badDescPath)
	if readErr != nil || string(diskBytes) != badReplacement {
		t.Fatalf("draft file was not preserved: err=%v", readErr)
	}
}

func TestProseGuardCLIDecisionRequest(t *testing.T) {
	const issueUUID = "11111111-1111-4111-8111-111111111111"
	const sessionUUID = "33333333-3333-4333-8333-333333333333"
	setupCLIProseEnv(t, proseguard.ModeDeny, []string{"semicolon"}, true)

	var decisionPostCount atomic.Int32
	var lastPostedBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && (r.URL.Path == "/api/issues/"+issueUUID || r.URL.Path == "/api/issues/MUL-401"):
			_ = json.NewEncoder(w).Encode(map[string]any{"id": issueUUID, "identifier": "MUL-401"})
		case r.Method == http.MethodPost && r.URL.Path == "/api/decisions":
			decisionPostCount.Add(1)
			_ = json.NewDecoder(r.Body).Decode(&lastPostedBody)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "88888888-8888-4888-8888-888888888888", "status": "open", "escalation_class": "publish", "ask": "ok"})
		default:
			t.Errorf("unexpected server call: %s %s", r.Method, r.URL.String())
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("MULTICA_SERVER_URL", srv.URL)

	nowStr := time.Now().UTC().Format(time.RFC3339)

	// 1. Clean decision ask with shell semicolons in human_steps.command + RHC-2 footer passes and preserves command bytes.
	t.Run("decision kind preserves command semicolons and RHC-2 footer", func(t *testing.T) {
		resetCobraFlags(t, decisionRequestCmd)
		cmdStr := "d=$(mktemp -d); trap 'rm -rf \"$d\"' EXIT; echo ready"
		askDoc := map[string]any{
			"context_eli10":       "A public release needs owner confirmation.",
			"agent_did":           "Verified all local tests pass.",
			"decision":            "Choose whether to publish now.",
			"stakes_if_wrong":     "Publishing early exposes unfinished docs.",
			"recommended_option":  "Hold",
			"recommendation":      "Hold until final check.",
			"default_if_no_reply": "No action until you pick.",
			"source_issue_id":     issueUUID,
			"source_comment_id":   "44444444-4444-4444-8444-444444444444",
			"options": []map[string]any{
				{"label": "Publish", "what_happens": "Open the draft pull request.", "pros": []string{"Fast"}, "cons": []string{"Public visibility"}, "cost_or_time": "Five minutes"},
				{"label": "Hold", "what_happens": "Keep the commit local.", "pros": []string{"Private"}, "cons": []string{"Waits on review"}, "cost_or_time": "No cost"},
			},
			"human_steps": []map[string]any{{
				"action":      "Run the verification helper.",
				"command":     cmdStr,
				"verify_done": "Exit status is zero.",
				"dry_run":     map[string]any{"host": "linux bash", "result": "exit 0"},
			}},
			"probes":     []string{"Ran local dry-run check."},
			"after_done": "Agent resumes verification.",
			"state_claims": []map[string]any{{
				"claim":            "Local branch is clean.",
				"readback_command": "git status --short; git rev-parse HEAD",
				"observed_at":      nowStr,
			}},
		}
		askBytes, _ := json.Marshal(askDoc)
		askFile := writeWorkdirFile(t, "ask-clean.json", string(askBytes))
		footerFile := writeWorkdirFile(t, "footer-rhc2.md", "Reviewer: agent-alpha; signed\n")

		_ = decisionRequestCmd.Flags().Set("issue", "MUL-401")
		_ = decisionRequestCmd.Flags().Set("session", sessionUUID)
		_ = decisionRequestCmd.Flags().Set("class", "publish")
		_ = decisionRequestCmd.Flags().Set("kind", "decision")
		_ = decisionRequestCmd.Flags().Set("ask-file", askFile)
		_ = decisionRequestCmd.Flags().Set("footer-file", footerFile)
		_ = decisionRequestCmd.Flags().Set("output", "json")

		if _, err := captureStdout(t, func() error {
			return runDecisionRequest(decisionRequestCmd, nil)
		}); err != nil {
			t.Fatalf("clean decision request failed: %v", err)
		}
		if decisionPostCount.Load() != 1 {
			t.Fatalf("decisionPostCount = %d, want 1", decisionPostCount.Load())
		}
		postedAsk, _ := lastPostedBody["ask"].(map[string]any)
		steps, _ := postedAsk["human_steps"].([]any)
		step0, _ := steps[0].(map[string]any)
		if step0["command"] != cmdStr {
			t.Fatalf("human_steps[0].command mutated: got %q, want %q", step0["command"], cmdStr)
		}
	})

	// 2. Hard prose in decision ask refuses with zero POST /api/decisions.
	t.Run("decision kind refuses hard prose before POST", func(t *testing.T) {
		decisionPostCount.Store(0)
		resetCobraFlags(t, decisionRequestCmd)
		askBytes := structuredAskJSON(t, "Pick one window; ship immediately.")
		askFile := writeWorkdirFile(t, "ask-bad.json", askBytes)

		_ = decisionRequestCmd.Flags().Set("issue", "MUL-401")
		_ = decisionRequestCmd.Flags().Set("session", sessionUUID)
		_ = decisionRequestCmd.Flags().Set("class", "publish")
		_ = decisionRequestCmd.Flags().Set("kind", "decision")
		_ = decisionRequestCmd.Flags().Set("ask-file", askFile)
		_ = decisionRequestCmd.Flags().Set("footer-file", "")
		_ = decisionRequestCmd.Flags().Set("output", "json")

		if err := runDecisionRequest(decisionRequestCmd, nil); err == nil {
			t.Fatal("expected decision request with prose semicolon to be refused")
		}
		if decisionPostCount.Load() != 0 {
			t.Fatalf("refused decision request hit POST /api/decisions: count=%d", decisionPostCount.Load())
		}
	})

	// 3. Action kind refuses hard prose in steps[] and allows clean action ask.
	t.Run("action kind enforces prose preflight on steps and prose fields", func(t *testing.T) {
		decisionPostCount.Store(0)
		resetCobraFlags(t, decisionRequestCmd)
		badAction := map[string]any{
			"context_eli10":       "An owner setting is needed.",
			"agent_did":           "Checked workspace configuration.",
			"why_human":           "Owner-only action.",
			"steps":               []string{"Open settings; flip the toggle."},
			"done_when":           "The setting reads enabled.",
			"default_if_no_reply": "No action until you reply.",
			"source_issue_id":     issueUUID,
			"source_comment_id":   "44444444-4444-4444-8444-444444444444",
			"observed":            "Settings page observed today.",
			"dry_run":             map[string]any{"host": "linux bash", "result": "exit 0"},
			"state_claims": []map[string]any{{
				"claim":            "Setting is unset.",
				"readback_command": "multica workspace get",
				"observed_at":      nowStr,
			}},
		}
		bBytes, _ := json.Marshal(badAction)
		badFile := writeWorkdirFile(t, "action-bad.json", string(bBytes))

		_ = decisionRequestCmd.Flags().Set("issue", "MUL-401")
		_ = decisionRequestCmd.Flags().Set("session", sessionUUID)
		_ = decisionRequestCmd.Flags().Set("class", "reversible")
		_ = decisionRequestCmd.Flags().Set("kind", "action")
		_ = decisionRequestCmd.Flags().Set("ask-file", badFile)
		_ = decisionRequestCmd.Flags().Set("footer-file", "")
		_ = decisionRequestCmd.Flags().Set("output", "json")

		if err := runDecisionRequest(decisionRequestCmd, nil); err == nil {
			t.Fatal("expected action ask with prose semicolon to be refused")
		}
		if decisionPostCount.Load() != 0 {
			t.Fatalf("refused action ask hit POST /api/decisions: count=%d", decisionPostCount.Load())
		}

		badAction["steps"] = []string{"Open the workspace settings page and enable the toggle."}
		gBytes, _ := json.Marshal(badAction)
		goodFile := writeWorkdirFile(t, "action-good.json", string(gBytes))
		_ = decisionRequestCmd.Flags().Set("ask-file", goodFile)
		if _, err := captureStdout(t, func() error {
			return runDecisionRequest(decisionRequestCmd, nil)
		}); err != nil {
			t.Fatalf("clean action ask failed: %v", err)
		}
		if decisionPostCount.Load() != 1 {
			t.Fatalf("decisionPostCount = %d, want 1", decisionPostCount.Load())
		}
	})

	// 4. Unprotected footer prose violation refuses before POST.
	t.Run("unprotected footer violation refuses before POST", func(t *testing.T) {
		decisionPostCount.Store(0)
		resetCobraFlags(t, decisionRequestCmd)
		askFile := writeWorkdirFile(t, "ask-footer-check.json", structuredAskJSON(t, "Pick a window."))
		badFooter := writeWorkdirFile(t, "footer-bad.md", "Extra prose note; violates semicolon rule.\n")

		_ = decisionRequestCmd.Flags().Set("issue", "MUL-401")
		_ = decisionRequestCmd.Flags().Set("session", sessionUUID)
		_ = decisionRequestCmd.Flags().Set("class", "reversible")
		_ = decisionRequestCmd.Flags().Set("kind", "decision")
		_ = decisionRequestCmd.Flags().Set("ask-file", askFile)
		_ = decisionRequestCmd.Flags().Set("footer-file", badFooter)
		_ = decisionRequestCmd.Flags().Set("output", "json")

		if err := runDecisionRequest(decisionRequestCmd, nil); err == nil {
			t.Fatal("expected bad footer prose to refuse decision request")
		}
		if decisionPostCount.Load() != 0 {
			t.Fatalf("refused footer still hit POST /api/decisions")
		}
	})

	// 5. Atomic --source-comment-file prose violation refuses before POST, clean source comment posts once.
	t.Run("source-comment-file violation refuses before POST", func(t *testing.T) {
		decisionPostCount.Store(0)
		resetCobraFlags(t, decisionRequestCmd)
		const humanUUID = "55555555-5555-4555-8555-555555555555"
		askNoSourceDoc := map[string]any{
			"context_eli10":       "A host rollout needs an operator check.",
			"agent_did":           "Verified the rollout script and hashes.",
			"decision":            "Run the bounded read-only snapshot?",
			"stakes_if_wrong":     "Recovery stays blocked without host state.",
			"recommended_option":  "Run snapshot",
			"recommendation":      "Run snapshot",
			"default_if_no_reply": "No action until you pick.",
			"source_issue_id":     issueUUID,
			"options": []map[string]any{
				{"label": "Run snapshot", "what_happens": "Operator posts host state.", "pros": []string{"Unblocks recovery"}, "cons": []string{"Takes two minutes"}, "cost_or_time": "Five minutes"},
				{"label": "Pause", "what_happens": "Keep rollout paused.", "pros": []string{"No host access"}, "cons": []string{"Leaves rollout blocked"}, "cost_or_time": "No cost"},
			},
			"state_claims": []map[string]any{{
				"claim":            "Rollout failed readback.",
				"readback_command": "multica issue comment list MUL-401",
				"observed_at":      nowStr,
			}},
		}
		askNoSourceBytes, _ := json.Marshal(askNoSourceDoc)
		askFile := writeWorkdirFile(t, "ask-inline-source.json", string(askNoSourceBytes))
		badSourceText := "Scoped context; violates semicolon rule.\n"
		badSourceFile := writeWorkdirFile(t, "source-bad.md", badSourceText)

		_ = decisionRequestCmd.Flags().Set("issue", "MUL-401")
		_ = decisionRequestCmd.Flags().Set("session", "")
		_ = decisionRequestCmd.Flags().Set("for", humanUUID)
		_ = decisionRequestCmd.Flags().Set("class", "deploy")
		_ = decisionRequestCmd.Flags().Set("kind", "decision")
		_ = decisionRequestCmd.Flags().Set("ask-file", askFile)
		_ = decisionRequestCmd.Flags().Set("footer-file", "")
		_ = decisionRequestCmd.Flags().Set("source-comment-file", badSourceFile)
		_ = decisionRequestCmd.Flags().Set("output", "json")

		if err := runDecisionRequest(decisionRequestCmd, nil); err == nil {
			t.Fatal("expected bad --source-comment-file prose to refuse decision request")
		}
		if decisionPostCount.Load() != 0 {
			t.Fatalf("refused --source-comment-file still hit POST /api/decisions: count=%d", decisionPostCount.Load())
		}
		diskSource, readErr := os.ReadFile(badSourceFile)
		if readErr != nil || string(diskSource) != badSourceText {
			t.Fatalf("source-comment-file draft was not preserved: err=%v", readErr)
		}

		cleanSourceFile := writeWorkdirFile(t, "source-clean.md", "Scoped context for [@Reviewer](mention://member/"+humanUUID+").\n")
		_ = decisionRequestCmd.Flags().Set("source-comment-file", cleanSourceFile)
		if _, err := captureStdout(t, func() error {
			return runDecisionRequest(decisionRequestCmd, nil)
		}); err != nil {
			t.Fatalf("clean --source-comment-file decision request failed: %v", err)
		}
		if decisionPostCount.Load() != 1 {
			t.Fatalf("decisionPostCount = %d, want 1", decisionPostCount.Load())
		}
	})
}

func TestProseGuardCLIGuardNonBypassAndDiagnostics(t *testing.T) {
	const issueUUID = "11111111-1111-4111-8111-111111111111"

	// 1. Human / unmanaged member invocation never starts Python on CLI routes.
	t.Run("member invocation never starts Python", func(t *testing.T) {
		fx := setupCLIProseEnv(t, proseguard.ModeDeny, []string{"semicolon"}, false)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet:
				_ = json.NewEncoder(w).Encode(map[string]any{"id": issueUUID, "identifier": "MUL-501", "description": "base"})
			case r.Method == http.MethodPost || r.Method == http.MethodPut:
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "99999999-9999-4999-8999-999999999999", "identifier": "MUL-501", "status": "open", "escalation_class": "reversible", "ask": "ok"})
			}
		}))
		defer srv.Close()
		t.Setenv("MULTICA_SERVER_URL", srv.URL)

		resetCobraFlags(t, issueCommentAddCmd)
		memberReply := writeWorkdirFile(t, "member-reply.md", "Member comment; semicolons allowed freely.\n")
		_ = issueCommentAddCmd.Flags().Set("content-file", memberReply)
		_ = issueCommentAddCmd.Flags().Set("output", "json")
		if _, err := captureStdout(t, func() error {
			return runIssueCommentAdd(issueCommentAddCmd, []string{"MUL-501"})
		}); err != nil {
			t.Fatalf("member comment failed: %v", err)
		}
		if _, statErr := os.Stat(fx.countFile); !os.IsNotExist(statErr) {
			t.Fatal("unmanaged member CLI call started Python checker")
		}
	})

	// 2. Shadow checker failure never bypasses existing local-path, self-mention, or ask-decoder guards.
	t.Run("shadow checker error never skips existing CLI guards", func(t *testing.T) {
		setupCLIProseEnv(t, proseguard.ModeShadow, []string{"semicolon"}, true)
		t.Setenv(proseguard.PythonBinEnv, "/nonexistent/python3-shadow-broken")

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("invalid guarded CLI call reached server: %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected", http.StatusBadRequest)
		}))
		defer srv.Close()
		t.Setenv("MULTICA_SERVER_URL", srv.URL)

		// Local-path link guard still rejects dead local link.
		resetCobraFlags(t, issueCommentAddCmd)
		deadLink := writeWorkdirFile(t, "dead-link.md", "See [local](file:///etc/hosts).\n")
		_ = issueCommentAddCmd.Flags().Set("content-file", deadLink)
		if err := runIssueCommentAdd(issueCommentAddCmd, []string{issueUUID}); err == nil || !strings.Contains(err.Error(), "comment body") {
			t.Fatalf("local-path guard bypassed: err=%v", err)
		}

		// Self-mention guard still rejects self-mention.
		resetCobraFlags(t, issueCommentAddCmd)
		selfMention := writeWorkdirFile(t, "self-mention.md", "Hello [@me](mention://agent/bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb).\n")
		_ = issueCommentAddCmd.Flags().Set("content-file", selfMention)
		if err := runIssueCommentAdd(issueCommentAddCmd, []string{issueUUID}); err == nil {
			t.Fatal("self-mention guard bypassed")
		}

		// Ask schema decoder still rejects malformed ask JSON.
		resetCobraFlags(t, decisionRequestCmd)
		badAsk := writeWorkdirFile(t, "malformed-ask.json", `{"decision":"missing required fields"}`)
		_ = decisionRequestCmd.Flags().Set("issue", issueUUID)
		_ = decisionRequestCmd.Flags().Set("session", "33333333-3333-4333-8333-333333333333")
		_ = decisionRequestCmd.Flags().Set("class", "reversible")
		_ = decisionRequestCmd.Flags().Set("kind", "decision")
		_ = decisionRequestCmd.Flags().Set("ask-file", badAsk)
		if err := runDecisionRequest(decisionRequestCmd, nil); err == nil {
			t.Fatal("ask schema validation bypassed")
		}
	})

	// 3. `guard prose-status` and `guard prose-check` diagnostics report bundle/mode and preserve drafts.
	t.Run("guard prose-status and prose-check subcommands", func(t *testing.T) {
		fx := setupCLIProseEnv(t, proseguard.ModeDeny, []string{"semicolon"}, true)

		statusSub, _, err := guardCmd.Find([]string{"prose-status"})
		if err != nil || statusSub == nil || statusSub.Name() != "prose-status" {
			t.Fatalf("guard prose-status subcommand not registered: err=%v", err)
		}
		resetCobraFlags(t, statusSub)
		_ = statusSub.Flags().Set("output", "json")
		var statusOut bytes.Buffer
		statusSub.SetOut(&statusOut)
		defer statusSub.SetOut(nil)
		if err := statusSub.RunE(statusSub, nil); err != nil {
			t.Fatalf("guard prose-status failed: %v", err)
		}
		var statusDoc map[string]any
		if err := json.Unmarshal(statusOut.Bytes(), &statusDoc); err != nil {
			t.Fatalf("invalid prose-status JSON %q: %v", statusOut.String(), err)
		}
		if statusDoc["mode"] != "deny" || statusDoc["expected_checker_sha256"] != fx.checkerSHA {
			t.Fatalf("unexpected prose-status payload: %+v", statusDoc)
		}

		checkSub, _, err := guardCmd.Find([]string{"prose-check"})
		if err != nil || checkSub == nil || checkSub.Name() != "prose-check" {
			t.Fatalf("guard prose-check subcommand not registered: err=%v", err)
		}
		resetCobraFlags(t, checkSub)
		draftText := "Draft clause one; draft clause two.\n"
		draftPath := writeWorkdirFile(t, "draft-check.md", draftText)
		_ = checkSub.Flags().Set("output", "json")

		exitCode := 0
		prevExit := guardExit
		guardExit = func(c int) { exitCode = c }
		defer func() { guardExit = prevExit }()

		var checkOut, checkErr bytes.Buffer
		checkSub.SetOut(&checkOut)
		checkSub.SetErr(&checkErr)
		defer func() { checkSub.SetOut(nil); checkSub.SetErr(nil) }()

		if err := checkSub.RunE(checkSub, []string{draftPath}); err != nil {
			t.Fatalf("guard prose-check unexpected error: %v", err)
		}
		if exitCode != 2 {
			t.Fatalf("guard prose-check exitCode = %d, want 2 on hard violation", exitCode)
		}
		afterDraft, err := os.ReadFile(draftPath)
		if err != nil || string(afterDraft) != draftText {
			t.Fatalf("prose-check altered draft: err=%v", err)
		}
	})

	// 4. Wrapper composition: `guard exec multica -- issue comment add ...` never double-checks.
	t.Run("guard exec multica wrapper invokes checker once", func(t *testing.T) {
		fx := setupCLIProseEnv(t, proseguard.ModeDeny, []string{"semicolon"}, true)
		_ = os.Remove(fx.countFile)

		fakeMultica := filepath.Join(t.TempDir(), "fake-multica.sh")
		// Simulates the real multica binary invoking the checker once inside its CLI route.
		script := "#!/bin/sh\necho 1 >> \"$CLI_PROSE_CHECKER_COUNT_FILE\"\nexit 0\n"
		if err := os.WriteFile(fakeMultica, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("MULTICA_GUARD_REAL_MULTICA", fakeMultica)

		var outBuf, errBuf bytes.Buffer
		guardExecCmd.SetOut(&outBuf)
		guardExecCmd.SetErr(&errBuf)
		guardExecCmd.SetIn(io.NopCloser(strings.NewReader("")))
		defer func() { guardExecCmd.SetOut(nil); guardExecCmd.SetErr(nil); guardExecCmd.SetIn(nil) }()

		exitCode := 0
		prevExit := guardExit
		guardExit = func(c int) { exitCode = c }
		defer func() { guardExit = prevExit }()

		if err := runGuardExec(guardExecCmd, []string{"multica", "issue", "comment", "add", issueUUID, "--content-file", "./reply.md"}); err != nil {
			t.Fatalf("runGuardExec(multica): %v", err)
		}
		if exitCode != 0 {
			t.Fatalf("exitCode = %d, want 0 (stderr=%s)", exitCode, errBuf.String())
		}
		cntBytes, err := os.ReadFile(fx.countFile)
		if err != nil {
			t.Fatalf("expected fake multica to run once: %v", err)
		}
		lines := strings.Fields(string(cntBytes))
		if len(lines) != 1 {
			t.Fatalf("checker invocation count = %d, want 1 (no double-check)", len(lines))
		}
		if !proseguard.HandledByCLI("multica", []string{"issue", "comment", "add", issueUUID}) ||
			!proseguard.HandledByCLI("/usr/local/bin/multica", []string{"decision", "request", "--issue", issueUUID}) ||
			proseguard.HandledByCLI("gh", []string{"pr", "create"}) {
			t.Fatal("HandledByCLI classification mismatch")
		}
		envErr := verifyAttachmentLinkEnvelope("See [plan](./a.md).", "Tampered prose [plan](https://files.example.test/att/1).",
			nil, nil, []string{"55555555-5555-4555-8555-555555555555"})
		if envErr == nil || !strings.Contains(envErr.Error(), "multica attachment delete 55555555-5555-4555-8555-555555555555") {
			t.Fatalf("expected orphan cleanup hint on envelope mismatch, got %v", envErr)
		}
	})
}

func TestProseGuardCLIPolicyLockdownPublishesCommentAndRecordsError(t *testing.T) {
	const issueUUID = "11111111-1111-4111-8111-111111111111"
	const commentUUID = "22222222-2222-4222-8222-222222222222"

	fx := setupCLIProseEnv(t, proseguard.ModeOff, nil, true)
	// Corrupt MULTICA_GUARD_POLICY_SHA256 so guard.PolicyFromEnv enters lockdown (even with no prose block).
	noProsePolicy := filepath.Join(t.TempDir(), "no-prose-policy.json")
	if err := os.WriteFile(noProsePolicy, []byte(`{"version":1,"plugins":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(guard.PolicyEnv, noProsePolicy)
	t.Setenv(guard.PolicySHAEnv, strings.Repeat("f", 64))

	var commentPostCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && (r.URL.Path == "/api/issues/"+issueUUID || r.URL.Path == "/api/issues/MUL-101"):
			_ = json.NewEncoder(w).Encode(map[string]any{"id": issueUUID, "identifier": "MUL-101"})
		case r.Method == http.MethodGet && r.URL.Path == "/api/issues/"+issueUUID+"/comments/idempotent":
			http.NotFound(w, r)
		case r.Method == http.MethodPost && r.URL.Path == "/api/issues/"+issueUUID+"/comments":
			commentPostCount.Add(1)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": commentUUID, "content": "Blocker report."})
		default:
			t.Errorf("unexpected server call: %s %s", r.Method, r.URL.String())
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("MULTICA_SERVER_URL", srv.URL)

	resetCobraFlags(t, issueCommentAddCmd)
	replyFile := writeWorkdirFile(t, "lockdown-reply.md", "Guard policy verification failed on this host.\n")
	_ = issueCommentAddCmd.Flags().Set("content-file", replyFile)
	_ = issueCommentAddCmd.Flags().Set("output", "json")

	if _, err := captureStdout(t, func() error {
		return runIssueCommentAdd(issueCommentAddCmd, []string{"MUL-101"})
	}); err != nil {
		t.Fatalf("clean issue comment add under policy lockdown failed: %v", err)
	}
	if commentPostCount.Load() != 1 {
		t.Fatalf("commentPostCount = %d, want 1", commentPostCount.Load())
	}

	entries, err := os.ReadDir(fx.evidenceDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("evidence entries = %d (err=%v), want 1", len(entries), err)
	}
	evBytes, err := os.ReadFile(filepath.Join(fx.evidenceDir, entries[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	var evRec map[string]any
	if err := json.Unmarshal(evBytes, &evRec); err != nil {
		t.Fatalf("unmarshal evidence JSON: %v", err)
	}
	if evRec["mode"] != proseguard.ModeShadow || evRec["evaluation"] != proseguard.EvalCheckerError || evRec["disposition"] != proseguard.DispositionPublish {
		t.Fatalf("unexpected lockdown evidence record: %+v", evRec)
	}
	errMap, _ := evRec["error"].(map[string]any)
	if errMap == nil || errMap["code"] != "policy-lockdown" {
		t.Fatalf("expected error.code=policy-lockdown in evidence, got %+v", evRec["error"])
	}
}
