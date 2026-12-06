package proseguard

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/guard"
)

const syntheticBatchCheckerPy = `#!/usr/bin/env python3
import base64, hashlib, json, os, re, sys, time
from pathlib import Path

BATCH_REQ = "ste-checker-batch-request/1"
BATCH_RESP = "ste-checker-batch-response/1"
ELIGIBLE = ("semicolon", "phrasal-verb", "marketing-adjective", "nominalization")
CODE_FENCE = re.compile(r"^\s*(?:` + "```" + `|~~~)")
INLINE_CODE = re.compile(r"` + "`" + `[^` + "`" + `\r\n]*` + "`" + `")
MD_LINK = re.compile(r"\[[^\]\r\n]*\]\([^)\r\n]*\)")
URL_RE = re.compile(r"(?:https?|mention)://[^\s)>\]]+")
UUID_RE = re.compile(r"\b[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\b")
SHA_RE = re.compile(r"\b(?:[0-9a-fA-F]{40}|[0-9a-fA-F]{64})\b")
RHC2_RE = re.compile(r"^[ \t]*[-*]?[ \t]*\*{0,2}(?:Independent reviewer|Reviewer|Signed(?: by)?|Approver|Monitor|Return assignee|Next owner(?:/action)?)\*{0,2}[ \t]*:")

def blank(s):
    return re.sub(r"[^\r\n]", " ", s)

def mask(text):
    lines = text.split("\n")
    in_fence = False
    out = []
    for l in lines:
        s = l[:-1] if l.endswith("\r") else l
        if CODE_FENCE.match(s):
            in_fence = not in_fence
            out.append(blank(l))
            continue
        if in_fence or RHC2_RE.match(s):
            out.append(blank(l))
            continue
        l2 = INLINE_CODE.sub(lambda m: blank(m.group(0)), l)
        for rx in (MD_LINK, URL_RE, UUID_RE, SHA_RE):
            l2 = rx.sub(lambda m: blank(m.group(0)), l2)
        out.append(l2)
    return "\n".join(out)

def checker_id():
    me = hashlib.sha256(Path(__file__).read_bytes()).hexdigest()
    bundle = hashlib.sha256(f"ste-checker/1:ste-r2/1:{me}:{me}".encode()).hexdigest()
    return {
        "version": "ste-checker/1",
        "rule_set_version": "ste-r2/1",
        "checker_sha256": bundle,
        "pipeline_sha256": me,
        "linter_sha256": me,
    }

def disp_for(mode, ev, blocking):
    if mode in ("off", "shadow"):
        return "publish"
    if mode == "deny":
        return "refuse" if (ev == "checker-error" or blocking > 0) else "publish"
    return "refuse"

def main():
    marker = os.environ.get("SYNTHETIC_CHECKER_COUNT_FILE", "")
    if marker:
        with open(marker, "a", encoding="utf-8") as fh:
            fh.write("1\n")
    behaviour = os.environ.get("SYNTHETIC_CHECKER_BEHAVIOUR", "")
    if behaviour == "sleep":
        time.sleep(2.0)
    if behaviour == "bad-json":
        sys.stdout.write("{not-json\n")
        return 2
    if behaviour == "spoof-exclusion":
        chk = checker_id()
        resp = {
            "schema": BATCH_RESP,
            "evaluation": "clean",
            "disposition": "publish",
            "elapsed_ms": 0.1,
            "checker": chk,
            "policy": {"version": 1, "mode": "deny", "active_deny_rules": ["semicolon"], "policy_sha256": None},
            "run": {"run_id": None, "harness": "unknown", "managed": True, "agent": "unknown", "lab": "unknown", "host": "local", "issue": None, "cold_start": False},
            "candidates": [{
                "id": "0", "route": "cli.issue.comment.add", "kind": "comment",
                "evaluation": "excluded", "disposition": "publish",
                "candidate_sha256": None, "raw_sha256": None, "blob_sha256": None,
                "changed_ranges": None, "changed_ranges_sha256": None,
                "byte_length": 0, "words": 0, "elapsed_ms": 0.1,
                "violations": [], "blocking_count": 0, "excluded_finding_count": 0,
                "exclusion_reason": "arbitrary_unapproved_bypass", "error": None,
                "guard_decision": {"plugin": "ste-prose", "action": "pass", "line": "", "issue": "", "note": "{}"}
            }],
            "error": None,
        }
        sys.stdout.write(json.dumps(resp) + "\n")
        return 0

    raw = sys.stdin.buffer.read().decode("utf-8")
    req = json.loads(raw)
    chk = checker_id()
    pol = req["policy"]
    mode = pol.get("mode", "off")
    active = pol.get("active_deny_rules", [])
    bad_rules = [r for r in active if r not in ELIGIBLE]
    if bad_rules:
        resp = {
            "schema": BATCH_RESP, "evaluation": "checker-error", "disposition": disp_for(mode, "checker-error", 0),
            "elapsed_ms": 0.1, "checker": chk,
            "policy": {"version": 1, "mode": mode, "active_deny_rules": active, "policy_sha256": pol.get("policy_sha256")},
            "run": req.get("run", {}), "candidates": [],
            "error": {"code": "ineligible-deny-rule", "message": f"ineligible rules {bad_rules!r}"},
        }
        sys.stdout.write(json.dumps(resp) + "\n")
        return 0 if resp["disposition"] == "publish" else 2

    exp = pol.get("expected_checker_sha256")
    if exp and exp.lower() != chk["checker_sha256"].lower():
        resp = {
            "schema": BATCH_RESP, "evaluation": "checker-error", "disposition": disp_for(mode, "checker-error", 0),
            "elapsed_ms": 0.1, "checker": chk,
            "policy": {"version": 1, "mode": mode, "active_deny_rules": active, "policy_sha256": pol.get("policy_sha256")},
            "run": req.get("run", {}), "candidates": [],
            "error": {"code": "bundle-digest-mismatch", "message": "digest mismatch"},
        }
        sys.stdout.write(json.dumps(resp) + "\n")
        return 0 if resp["disposition"] == "publish" else 2

    results = []
    for item in req.get("candidates", []):
        cid, route, kind = str(item.get("id", "0")), item["route"], item["kind"]
        if item.get("error") is not None:
            err = item["error"]
            d = disp_for(mode, "checker-error", 0)
            results.append({
                "id": cid, "route": route, "kind": kind, "evaluation": "checker-error", "disposition": d,
                "candidate_sha256": None, "raw_sha256": None, "blob_sha256": None,
                "changed_ranges": None, "changed_ranges_sha256": None, "byte_length": 0, "words": 0, "elapsed_ms": 0.1,
                "violations": [], "blocking_count": 0, "excluded_finding_count": 0, "exclusion_reason": None,
                "error": err,
                "guard_decision": {"plugin": "ste-prose", "action": "refused" if mode == "deny" else "plugin-error", "line": err.get("message", ""), "issue": item.get("issue") or "", "note": "{}"},
            })
            continue
        excl = item.get("exclusion_reason")
        if excl is not None or not req.get("run", {}).get("managed", True):
            reason = str(excl or "human_control")
            results.append({
                "id": cid, "route": route, "kind": kind, "evaluation": "excluded", "disposition": "publish",
                "candidate_sha256": item.get("candidate_sha256"), "raw_sha256": item.get("candidate_sha256"),
                "blob_sha256": item.get("blob_sha256"), "changed_ranges": None, "changed_ranges_sha256": None,
                "byte_length": 0, "words": 0, "elapsed_ms": 0.1, "violations": [], "blocking_count": 0,
                "excluded_finding_count": 0, "exclusion_reason": reason, "error": None,
                "guard_decision": {"plugin": "ste-prose", "action": "pass", "line": "", "issue": item.get("issue") or "", "note": "{}"},
            })
            continue
        if "content_b64" in item and item["content_b64"] is not None:
            b = base64.b64decode(item["content_b64"].encode("ascii"))
        else:
            b = item["text"].encode("utf-8")
        sha = hashlib.sha256(b).hexdigest()
        text = b.decode("utf-8")
        masked = mask(text)
        # Intentionally uses Python splitlines() like upstream ste-lint.py so N1 is exercised!
        raw_chunks = text.splitlines(keepends=True)
        starts, off, raw_lines = [], 0, []
        for ch in raw_chunks:
            starts.append(off)
            off += len(ch.encode("utf-8"))
            raw_lines.append(ch[:-2] if ch.endswith("\r\n") else (ch[:-1] if ch.endswith(("\n", "\r")) else ch))
        if not raw_lines:
            raw_lines, starts = [""], [0]
        ranges = item.get("changed_ranges")
        ranges_sha = hashlib.sha256(json.dumps(ranges, separators=(",", ":")).encode()).hexdigest() if ranges is not None else None
        violations, excluded = [], 0
        for lineno, mline in enumerate(masked.splitlines(), 1):
            for rule, pat, tier, elig in (
                ("semicolon", re.compile(r";"), "eligible-deterministic", True),
                ("phrasal-verb", re.compile(r"\bspin up\b", re.I), "eligible-deterministic", True),
                ("passive-voice", re.compile(r"\b(?:is|was)\s+(?:removed|sent|held)\b", re.I), "advisory", False),
            ):
                for m in pat.finditer(mline):
                    col = m.start() + 1
                    end_col = col + len(m.group(0))
                    idx = min(lineno - 1, len(raw_lines) - 1)
                    bstart = starts[idx] + len(raw_lines[idx][:col - 1].encode("utf-8"))
                    blen = len(m.group(0).encode("utf-8"))
                    in_r = True if ranges is None else any(lineno <= r[1] and lineno >= r[0] for r in ranges)
                    if not in_r:
                        excluded += 1
                        continue
                    blk = bool(mode == "deny" and elig and rule in active)
                    violations.append({
                        "rule": rule, "tier": tier, "eligible_for_deny": elig, "blocking": blk, "in_changed_range": True,
                        "line": lineno, "col": col, "end_line": lineno, "end_col": end_col,
                        "byte_offset": bstart, "byte_length": blen,
                        "finding_span": {"line": lineno, "col": col, "end_line": lineno, "end_col": end_col, "byte_offset": bstart, "byte_length": blen},
                        "match": m.group(0), "message": rule, "false_positive": None,
                    })
        blocking_count = sum(1 for v in violations if v["blocking"])
        ev = "findings" if violations else "clean"
        d = disp_for(mode, ev, blocking_count)
        action = "refused" if (mode == "deny" and blocking_count > 0) else ("shadow-hit" if (mode == "shadow" and violations) else "pass")
        line_msg = f"ste-prose ({mode}): {blocking_count or len(violations)} finding(s) on {route}" if action != "pass" else ""
        note = json.dumps({"candidate_sha256": sha, "checker_version": "ste-checker/1", "policy_version": 1, "route": route, "findings": len(violations), "blocking": blocking_count, "elapsed_ms": 0.2}, separators=(",", ":"))
        results.append({
            "id": cid, "route": route, "kind": kind, "evaluation": ev, "disposition": d,
            "candidate_sha256": sha, "raw_sha256": sha, "blob_sha256": (item.get("blob_sha256") or sha).lower(),
            "changed_ranges": ranges, "changed_ranges_sha256": ranges_sha,
            "byte_length": len(b), "words": len(masked.split()), "elapsed_ms": 0.2,
            "violations": violations, "blocking_count": blocking_count, "excluded_finding_count": excluded,
            "exclusion_reason": None, "error": None,
            "guard_decision": {"plugin": "ste-prose", "action": action, "line": line_msg, "issue": item.get("issue") or "", "note": note},
        })
    any_err = any(c["evaluation"] == "checker-error" for c in results)
    any_find = any(c["evaluation"] == "findings" for c in results)
    tot_blk = sum(c["blocking_count"] for c in results)
    bev = "checker-error" if any_err else ("findings" if any_find else "clean")
    bd = "refuse" if any(c["disposition"] == "refuse" for c in results) else disp_for(mode, bev, tot_blk)
    resp = {
        "schema": BATCH_RESP, "evaluation": bev, "disposition": bd, "elapsed_ms": 0.3,
        "checker": chk,
        "policy": {"version": 1, "mode": mode, "active_deny_rules": active, "policy_sha256": pol.get("policy_sha256")},
        "run": req.get("run", {}), "candidates": results,
        "error": next((c["error"] for c in results if c["error"] is not None), None),
    }
    sys.stdout.write(json.dumps(resp) + "\n")
    return 0 if bd == "publish" else 2

if __name__ == "__main__":
    sys.exit(main())
`

func writeCheckerFixture(t *testing.T) (checkerPath, bundleSHA string) {
	t.Helper()
	if ext := os.Getenv("TEST_PROSEGUARD_CHECKER_PATH"); ext != "" {
		linterPath := filepath.Join(filepath.Dir(ext), "ste-lint.py")
		pBytes, err := os.ReadFile(ext)
		if err != nil {
			t.Fatalf("read external checker %s: %v", ext, err)
		}
		lBytes, err := os.ReadFile(linterPath)
		if err != nil {
			t.Fatalf("read external linter %s: %v", linterPath, err)
		}
		pSum := sha256.Sum256(pBytes)
		lSum := sha256.Sum256(lBytes)
		bSum := sha256.Sum256([]byte("ste-checker/1:ste-r2/1:" + hex.EncodeToString(pSum[:]) + ":" + hex.EncodeToString(lSum[:])))
		return ext, hex.EncodeToString(bSum[:])
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "checker.py")
	if err := os.WriteFile(path, []byte(syntheticBatchCheckerPy), 0o700); err != nil {
		t.Fatal(err)
	}
	meSum := sha256.Sum256([]byte(syntheticBatchCheckerPy))
	meHex := hex.EncodeToString(meSum[:])
	bSum := sha256.Sum256([]byte("ste-checker/1:ste-r2/1:" + meHex + ":" + meHex))
	return path, hex.EncodeToString(bSum[:])
}

func testPolicy(t *testing.T, mode string, rules []string, checkerSHA string, timeoutMS int) *guard.Policy {
	t.Helper()
	doc := map[string]any{
		"version": 1,
		"plugins": []any{},
		"prose": map[string]any{
			"version":           1,
			"mode":              mode,
			"active_deny_rules": rules,
			"checker_sha256":    checkerSHA,
			"timeout_ms":        timeoutMS,
		},
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	pol, err := guard.ParsePolicy(raw)
	if err != nil {
		t.Fatalf("ParsePolicy: %v", err)
	}
	return pol
}

func envLookup(m map[string]string) func(string) string {
	return func(k string) string {
		if v, ok := m[k]; ok {
			return v
		}
		if k == "PATH" {
			return os.Getenv("PATH")
		}
		return ""
	}
}

func TestProseGuardMemberControlDoesNotStartPython(t *testing.T) {
	countFile := filepath.Join(t.TempDir(), "count.txt")
	t.Setenv("SYNTHETIC_CHECKER_COUNT_FILE", countFile)
	checkerPath, sha := writeCheckerFixture(t)
	pol := testPolicy(t, ModeDeny, []string{"semicolon"}, sha, 2000)

	env := map[string]string{
		CheckerPathEnv: checkerPath,
		CheckerSHAEnv:  sha,
	}
	ev := &Evaluator{
		Getenv:  envLookup(env),
		WorkDir: t.TempDir(),
		Policy:  pol,
	}
	resp, err := ev.Check(context.Background(), "MUL-1", []Candidate{{
		ID: "0", Route: "cli.issue.comment.add", Kind: KindComment,
		Bytes: []byte("human text; semicolons allowed"), HasBytes: true,
	}})
	if err != nil {
		t.Fatalf("member check failed: %v", err)
	}
	if resp != nil && resp.Disposition != DispositionPublish {
		t.Fatalf("disposition = %q, want publish", resp.Disposition)
	}
	if _, statErr := os.Stat(countFile); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("member invocation started Python checker: count file exists")
	}
}

func TestProseGuardModesCleanProtectedAdvisoryAndHard(t *testing.T) {
	checkerPath, sha := writeCheckerFixture(t)
	logPath := filepath.Join(t.TempDir(), "guard-decisions.jsonl")
	evDir := t.TempDir()

	makeEval := func(pol *guard.Policy) *Evaluator {
		env := map[string]string{
			"MULTICA_TASK_ID":  "11111111-1111-4111-8111-111111111111",
			"MULTICA_AGENT_ID": "22222222-2222-4222-8222-222222222222",
			"MULTICA_HARNESS":  "agy",
			CheckerPathEnv:     checkerPath,
			CheckerSHAEnv:      sha,
			EvidenceDirEnv:     evDir,
			guard.LogEnv:       logPath,
		}
		return &Evaluator{
			Getenv:  envLookup(env),
			WorkDir: t.TempDir(),
			Policy:  pol,
		}
	}

	// Absent prose policy -> default off (does not block hard violation).
	defaultEv := makeEval(guard.DefaultPolicy())
	if _, err := defaultEv.Check(context.Background(), "MUL-1", []Candidate{{
		ID: "0", Route: "cli.issue.comment.add", Kind: KindComment,
		Bytes: []byte("hard hit; but policy is off"), HasBytes: true,
	}}); err != nil {
		t.Fatalf("default off refused: %v", err)
	}

	// Deny mode: protected code/links/RHC-2 and advisory-only passive voice pass.
	denyEv := makeEval(testPolicy(t, ModeDeny, []string{"semicolon", "phrasal-verb"}, sha, 2000))
	protectedSample := "The report was sent.\n\nUse `a; b` and [link](https://example.com/a;b).\n\n```sh\necho one; spin up two\n```\n\nReviewer: agent-alpha; signed\n"
	resp, err := denyEv.Check(context.Background(), "MUL-1", []Candidate{{
		ID: "0", Route: "cli.issue.comment.add", Kind: KindComment,
		Bytes: []byte(protectedSample), HasBytes: true,
	}})
	if err != nil {
		t.Fatalf("protected/advisory sample refused in deny: %v", err)
	}
	if resp.Disposition != DispositionPublish || resp.Candidates[0].BlockingCount != 0 {
		t.Fatalf("unexpected response: %+v", resp)
	}

	// Deny mode: hard unprotected violation refuses with RefusedError.
	_, err = denyEv.Check(context.Background(), "MUL-1", []Candidate{{
		ID: "0", Route: "cli.issue.comment.add", Kind: KindComment,
		Bytes: []byte("First clause; second clause."), HasBytes: true,
	}})
	var refErr *RefusedError
	if !errors.As(err, &refErr) {
		t.Fatalf("err = %v, want *RefusedError", err)
	}

	// Shadow mode: hard violation logs shadow-hit and evidence, but publishes.
	shadowEv := makeEval(testPolicy(t, ModeShadow, []string{"semicolon"}, sha, 2000))
	sResp, err := shadowEv.Check(context.Background(), "MUL-1", []Candidate{{
		ID: "0", Route: "cli.issue.comment.add", Kind: KindComment,
		Bytes: []byte("Shadow clause; still publishes."), HasBytes: true,
	}})
	if err != nil {
		t.Fatalf("shadow mode refused: %v", err)
	}
	if sResp.Disposition != DispositionPublish || len(sResp.Candidates[0].Violations) == 0 {
		t.Fatalf("shadow response = %+v", sResp)
	}
	entries, readErr := os.ReadDir(evDir)
	if readErr != nil || len(entries) == 0 {
		t.Fatalf("expected enforcement evidence files in %s, err=%v", evDir, readErr)
	}
}

// N1 follow-up regression: LF ("\n") line coordinates must align between caller
// changed ranges and checker findings across form feed (\f), U+2028 and lone CR (\r),
// while preserving exact candidate byte/digest identity and UTF-8 byte offsets.
func TestProseGuardN1LineCoordinatesPreserveLFAndDigests(t *testing.T) {
	checkerPath, sha := writeCheckerFixture(t)
	pol := testPolicy(t, ModeDeny, []string{"semicolon"}, sha, 2000)

	cases := []struct {
		name      string
		text      string
		ranges    []LineRange
		wantBlock bool
		wantMatch string
	}{
		{
			name:      "form feed on earlier unchanged line does not skip changed line 2 violation",
			text:      "unchanged\fpart\nadded bad; clause\n",
			ranges:    []LineRange{{2, 2}},
			wantBlock: true,
			wantMatch: ";",
		},
		{
			name:      "U+2028 on changed line 2 stays on LF line 2 and preserves multibyte offset",
			text:      "old; allowed\nunchanged\u2028added; violation\n",
			ranges:    []LineRange{{2, 2}},
			wantBlock: true,
			wantMatch: ";",
		},
		{
			name:      "lone CR on changed line 2 stays on LF line 2",
			text:      "old; allowed\nprefix\radded; violation\n",
			ranges:    []LineRange{{2, 2}},
			wantBlock: true,
			wantMatch: ";",
		},
		{
			name:      "form feed inside inline code on changed line 1 never attributes unchanged line 2",
			text:      "`code\fspan` clean edit\nold human; semicolon\n",
			ranges:    []LineRange{{1, 1}},
			wantBlock: false,
		},
		{
			name:      "CRLF line endings align with LF line numbers",
			text:      "old; allowed\r\nadded; violation\r\n",
			ranges:    []LineRange{{2, 2}},
			wantBlock: true,
			wantMatch: ";",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{
				"MULTICA_TASK_ID":  "11111111-1111-4111-8111-111111111111",
				"MULTICA_AGENT_ID": "22222222-2222-4222-8222-222222222222",
				CheckerPathEnv:     checkerPath,
				CheckerSHAEnv:      sha,
			}
			ev := &Evaluator{
				Getenv:  envLookup(env),
				WorkDir: t.TempDir(),
				Policy:  pol,
			}
			raw := []byte(tc.text)
			wantSum := sha256.Sum256(raw)
			wantSHA := hex.EncodeToString(wantSum[:])

			resp, err := ev.Check(context.Background(), "MUL-1", []Candidate{{
				ID: "n1", Route: "cli.issue.update", Kind: KindIssueDescription,
				Bytes: raw, HasBytes: true,
				ChangedRanges: tc.ranges, HasRanges: true,
			}})
			if tc.wantBlock {
				var refErr *RefusedError
				if !errors.As(err, &refErr) || refErr.Response == nil {
					t.Fatalf("expected RefusedError, got resp=%+v err=%v", resp, err)
				}
				resp = refErr.Response
			} else if err != nil {
				t.Fatalf("expected clean publish, got err=%v", err)
			}

			cand := resp.Candidates[0]
			if cand.CandidateSHA256 == nil || *cand.CandidateSHA256 != wantSHA {
				t.Fatalf("candidate_sha256 = %v, want exact raw SHA %s", cand.CandidateSHA256, wantSHA)
			}
			if cand.ByteLength != len(raw) {
				t.Fatalf("byte_length = %d, want %d", cand.ByteLength, len(raw))
			}
			if tc.wantBlock {
				if len(cand.Violations) != 1 {
					t.Fatalf("violations = %+v, want 1", cand.Violations)
				}
				v := cand.Violations[0]
				if v.Line != 2 || v.EndLine != 2 {
					t.Fatalf("finding line = %d..%d, want LF line 2", v.Line, v.EndLine)
				}
				gotSlice := string(raw[v.ByteOffset : v.ByteOffset+v.ByteLength])
				if gotSlice != tc.wantMatch {
					t.Fatalf("raw[%d:%d] = %q, want %q", v.ByteOffset, v.ByteOffset+v.ByteLength, gotSlice, tc.wantMatch)
				}
			}
		})
	}
}

// N2 follow-up regression: only the 4 documented exclusion reasons with verified
// provenance may exclude a candidate; unknown strings, missing provenance, or a
// spoofed checker exclusion fail closed in deny and record checker-error in shadow.
func TestProseGuardN2ExclusionReasonAndProvenanceValidation(t *testing.T) {
	checkerPath, sha := writeCheckerFixture(t)
	shaA := strings.Repeat("1", 40)
	shaB := strings.Repeat("2", 40)
	shaC := strings.Repeat("3", 40)
	sample := []byte("legacy; semicolon")
	sampleSum := sha256.Sum256(sample)
	sampleSHA256 := hex.EncodeToString(sampleSum[:])

	validCases := []struct {
		name    string
		managed bool
		excl    *ExclusionProvenance
	}{
		{
			name:    "merge_commit with verified two parents",
			managed: true,
			excl:    &ExclusionProvenance{Reason: ExclusionMergeCommit, CommitSHA: shaA, ParentSHAs: []string{shaB, shaC}},
		},
		{
			name:    "verified_upstream_import with advertised ref",
			managed: true,
			excl:    &ExclusionProvenance{Reason: ExclusionVerifiedUpstreamImport, CommitSHA: shaA, VerifiedRef: "refs/remotes/origin/upstream-main", VerifiedRefSHA: shaB},
		},
		{
			name:    "unchanged_history with matching base digest",
			managed: true,
			excl:    &ExclusionProvenance{Reason: ExclusionUnchangedHistory, BaseSHA256: sampleSHA256},
		},
		{
			name:    "human_control on unmanaged invocation",
			managed: false,
			excl:    &ExclusionProvenance{Reason: ExclusionHumanControl},
		},
	}

	for _, tc := range validCases {
		t.Run("valid_"+tc.name, func(t *testing.T) {
			env := map[string]string{CheckerPathEnv: checkerPath, CheckerSHAEnv: sha}
			if tc.managed {
				env["MULTICA_TASK_ID"] = "11111111-1111-4111-8111-111111111111"
			}
			ev := &Evaluator{
				Getenv:  envLookup(env),
				WorkDir: t.TempDir(),
				Policy:  testPolicy(t, ModeDeny, []string{"semicolon"}, sha, 2000),
			}
			resp, err := ev.Check(context.Background(), "MUL-1", []Candidate{{
				ID: "0", Route: "git.push", Kind: KindDoc,
				Bytes: sample, HasBytes: true,
				Exclusion: tc.excl,
			}})
			if err != nil {
				t.Fatalf("valid exclusion %s refused: %v", tc.name, err)
			}
			if tc.managed && (resp.Candidates[0].Evaluation != EvalExcluded || *resp.Candidates[0].ExclusionReason != tc.excl.Reason) {
				t.Fatalf("unexpected candidate result: %+v", resp.Candidates[0])
			}
		})
	}

	invalidCases := []struct {
		name string
		excl *ExclusionProvenance
	}{
		{
			name: "unknown exclusion reason string",
			excl: &ExclusionProvenance{Reason: "skip_lint_for_speed"},
		},
		{
			name: "merge_commit with single parent",
			excl: &ExclusionProvenance{Reason: ExclusionMergeCommit, CommitSHA: shaA, ParentSHAs: []string{shaB}},
		},
		{
			name: "verified_upstream_import missing ref sha",
			excl: &ExclusionProvenance{Reason: ExclusionVerifiedUpstreamImport, CommitSHA: shaA, VerifiedRef: "refs/remotes/origin/main"},
		},
		{
			name: "unchanged_history mismatched digest",
			excl: &ExclusionProvenance{Reason: ExclusionUnchangedHistory, BaseSHA256: strings.Repeat("f", 64)},
		},
		{
			name: "human_control claimed inside managed run",
			excl: &ExclusionProvenance{Reason: ExclusionHumanControl},
		},
	}

	for _, tc := range invalidCases {
		t.Run("invalid_"+tc.name, func(t *testing.T) {
			env := map[string]string{
				"MULTICA_TASK_ID": "11111111-1111-4111-8111-111111111111",
				CheckerPathEnv:    checkerPath,
				CheckerSHAEnv:     sha,
			}
			// Deny refuses.
			denyEv := &Evaluator{
				Getenv:  envLookup(env),
				WorkDir: t.TempDir(),
				Policy:  testPolicy(t, ModeDeny, []string{"semicolon"}, sha, 2000),
			}
			_, err := denyEv.Check(context.Background(), "MUL-1", []Candidate{{
				ID: "0", Route: "git.push", Kind: KindDoc,
				Bytes: sample, HasBytes: true,
				Exclusion: tc.excl,
			}})
			var refErr *RefusedError
			if !errors.As(err, &refErr) {
				t.Fatalf("deny allowed invalid exclusion %s: err=%v", tc.name, err)
			}
			// Shadow publishes but records explicit checker-error.
			shadowEv := &Evaluator{
				Getenv:  envLookup(env),
				WorkDir: t.TempDir(),
				Policy:  testPolicy(t, ModeShadow, []string{"semicolon"}, sha, 2000),
			}
			sResp, sErr := shadowEv.Check(context.Background(), "MUL-1", []Candidate{{
				ID: "0", Route: "git.push", Kind: KindDoc,
				Bytes: sample, HasBytes: true,
				Exclusion: tc.excl,
			}})
			if sErr != nil || sResp.Evaluation != EvalCheckerError {
				t.Fatalf("shadow disposition mismatch for %s: resp=%+v err=%v", tc.name, sResp, sErr)
			}
			// Off publishes cleanly.
			offEv := &Evaluator{
				Getenv:  envLookup(env),
				WorkDir: t.TempDir(),
				Policy:  testPolicy(t, ModeOff, nil, "", 2000),
			}
			if _, oErr := offEv.Check(context.Background(), "MUL-1", []Candidate{{
				ID: "0", Route: "git.push", Kind: KindDoc,
				Bytes: sample, HasBytes: true,
				Exclusion: tc.excl,
			}}); oErr != nil {
				t.Fatalf("off refused %s: %v", tc.name, oErr)
			}
		})
	}

	// Spoofed unrequested exclusion returned by a broken checker must also fail closed in deny.
	if os.Getenv("TEST_PROSEGUARD_CHECKER_PATH") == "" {
		t.Run("spoofed checker exclusion response refused in deny", func(t *testing.T) {
			t.Setenv("SYNTHETIC_CHECKER_BEHAVIOUR", "spoof-exclusion")
			env := map[string]string{
				"MULTICA_TASK_ID": "11111111-1111-4111-8111-111111111111",
				CheckerPathEnv:    checkerPath,
				CheckerSHAEnv:     sha,
			}
			ev := &Evaluator{
				Getenv:  envLookup(env),
				WorkDir: t.TempDir(),
				Policy:  testPolicy(t, ModeDeny, []string{"semicolon"}, sha, 2000),
			}
			if _, err := ev.Check(context.Background(), "MUL-1", []Candidate{{
				ID: "0", Route: "cli.issue.comment.add", Kind: KindComment,
				Bytes: []byte("clean text"), HasBytes: true,
			}}); err == nil {
				t.Fatal("spoofed checker exclusion was accepted in deny")
			}
		})
	}
}

func TestProseGuardFailureDispositions(t *testing.T) {
	checkerPath, sha := writeCheckerFixture(t)
	unwritableAsDir := t.TempDir() // passing a directory where a file is expected causes a write error

	cases := []struct {
		name      string
		behaviour string
		setupEnv  func(t *testing.T, base map[string]string) *guard.Policy
		cand      Candidate
		synthOnly bool
	}{
		{
			name: "missing python",
			setupEnv: func(_ *testing.T, env map[string]string) *guard.Policy {
				env[PythonBinEnv] = "/nonexistent/python3-missing"
				return testPolicy(t, ModeDeny, []string{"semicolon"}, sha, 2000)
			},
			cand: Candidate{ID: "0", Route: "cli.issue.comment.add", Kind: KindComment, Bytes: []byte("clean."), HasBytes: true},
		},
		{
			name: "altered bundle digest",
			setupEnv: func(_ *testing.T, env map[string]string) *guard.Policy {
				bad := strings.Repeat("0", 64)
				env[CheckerSHAEnv] = bad
				return testPolicy(t, ModeDeny, []string{"semicolon"}, bad, 2000)
			},
			cand: Candidate{ID: "0", Route: "cli.issue.comment.add", Kind: KindComment, Bytes: []byte("clean."), HasBytes: true},
		},
		{
			name: "checker inside workdir rejected",
			setupEnv: func(t *testing.T, env map[string]string) *guard.Policy {
				wd := env["__WORKDIR__"]
				inTree := filepath.Join(wd, "in_tree_checker.py")
				_ = os.WriteFile(inTree, []byte(syntheticBatchCheckerPy), 0o700)
				env[CheckerPathEnv] = inTree
				return testPolicy(t, ModeDeny, []string{"semicolon"}, sha, 2000)
			},
			cand: Candidate{ID: "0", Route: "cli.issue.comment.add", Kind: KindComment, Bytes: []byte("clean."), HasBytes: true},
		},
		{
			name: "invalid utf8",
			setupEnv: func(_ *testing.T, _ map[string]string) *guard.Policy {
				return testPolicy(t, ModeDeny, []string{"semicolon"}, sha, 2000)
			},
			cand: Candidate{ID: "0", Route: "cli.issue.comment.add", Kind: KindComment, Bytes: []byte{0xff, 0xfe, 'a'}, HasBytes: true},
		},
		{
			name: "oversized candidate",
			setupEnv: func(_ *testing.T, _ map[string]string) *guard.Policy {
				return testPolicy(t, ModeDeny, []string{"semicolon"}, sha, 2000)
			},
			cand: Candidate{ID: "0", Route: "cli.issue.comment.add", Kind: KindComment, Bytes: bytes.Repeat([]byte("a"), MaxCandidateBytes+1), HasBytes: true},
		},
		{
			name: "guard log write failure",
			setupEnv: func(_ *testing.T, env map[string]string) *guard.Policy {
				env[guard.LogEnv] = unwritableAsDir
				return testPolicy(t, ModeDeny, []string{"semicolon"}, sha, 2000)
			},
			cand: Candidate{ID: "0", Route: "cli.issue.comment.add", Kind: KindComment, Bytes: []byte("clean."), HasBytes: true},
		},
		{
			name:      "malformed checker json",
			behaviour: "bad-json",
			synthOnly: true,
			setupEnv: func(_ *testing.T, _ map[string]string) *guard.Policy {
				return testPolicy(t, ModeDeny, []string{"semicolon"}, sha, 2000)
			},
			cand: Candidate{ID: "0", Route: "cli.issue.comment.add", Kind: KindComment, Bytes: []byte("clean."), HasBytes: true},
		},
		{
			name:      "checker timeout",
			behaviour: "sleep",
			synthOnly: true,
			setupEnv: func(_ *testing.T, _ map[string]string) *guard.Policy {
				return testPolicy(t, ModeDeny, []string{"semicolon"}, sha, 80)
			},
			cand: Candidate{ID: "0", Route: "cli.issue.comment.add", Kind: KindComment, Bytes: []byte("clean."), HasBytes: true},
		},
	}

	for _, tc := range cases {
		if tc.synthOnly && os.Getenv("TEST_PROSEGUARD_CHECKER_PATH") != "" {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			if tc.behaviour != "" {
				t.Setenv("SYNTHETIC_CHECKER_BEHAVIOUR", tc.behaviour)
			}
			wd := t.TempDir()
			baseEnv := func() map[string]string {
				return map[string]string{
					"__WORKDIR__":      wd,
					"MULTICA_TASK_ID":  "11111111-1111-4111-8111-111111111111",
					"MULTICA_AGENT_ID": "22222222-2222-4222-8222-222222222222",
					CheckerPathEnv:     checkerPath,
					CheckerSHAEnv:      sha,
				}
			}
			// Deny refuses.
			envDeny := baseEnv()
			polDeny := tc.setupEnv(t, envDeny)
			evDeny := &Evaluator{Getenv: envLookup(envDeny), WorkDir: wd, Policy: polDeny}
			if _, err := evDeny.Check(context.Background(), "MUL-1", []Candidate{tc.cand}); err == nil {
				t.Fatalf("%s: deny did not refuse", tc.name)
			}

			// Shadow publishes with explicit checker-error.
			envShadow := baseEnv()
			polShadow := tc.setupEnv(t, envShadow)
			polShadow.Prose.Mode = ModeShadow
			evShadow := &Evaluator{Getenv: envLookup(envShadow), WorkDir: wd, Policy: polShadow}
			sResp, sErr := evShadow.Check(context.Background(), "MUL-1", []Candidate{tc.cand})
			if sErr != nil {
				t.Fatalf("%s: shadow refused: %v", tc.name, sErr)
			}
			if sResp == nil || sResp.Evaluation != EvalCheckerError {
				t.Fatalf("%s: shadow response = %+v, want checker-error", tc.name, sResp)
			}
		})
	}
}

func TestProseGuardPolicyLockdownMapsToShadow(t *testing.T) {
	wd := t.TempDir()
	evDir := filepath.Join(t.TempDir(), "evidence")
	badPolicy := filepath.Join(t.TempDir(), "tampered-policy.json")
	if err := os.WriteFile(badPolicy, []byte(`{"version":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"MULTICA_TASK_ID":  "11111111-1111-4111-8111-111111111111",
		"MULTICA_AGENT_ID": "22222222-2222-4222-8222-222222222222",
		guard.PolicyEnv:    badPolicy,
		guard.PolicySHAEnv: strings.Repeat("0", 64),
		EvidenceDirEnv:     evDir,
	}
	ev := &Evaluator{Getenv: envLookup(env), WorkDir: wd}
	mode, lockdown := ev.Mode()
	if !lockdown || mode != ModeShadow {
		t.Fatalf("Mode() = (%q, %v), want (%q, true)", mode, lockdown, ModeShadow)
	}
	st := ev.Status()
	if st.Mode != ModeShadow || !st.Lockdown || st.Error == nil || st.Error.Code != "policy-lockdown" {
		t.Fatalf("Status() = %+v, want shadow lockdown with policy-lockdown error", st)
	}
	resp, err := ev.Check(context.Background(), "MUL-1", []Candidate{{
		ID:       "0",
		Route:    "cli.issue.comment.add",
		Kind:     KindComment,
		Bytes:    []byte("Blocker report on managed run.\n"),
		HasBytes: true,
	}})
	if err != nil {
		t.Fatalf("lockdown Check() returned error %v, want publish in shadow", err)
	}
	if resp == nil || resp.Disposition != DispositionPublish || resp.Evaluation != EvalCheckerError || resp.Error == nil || resp.Error.Code != "policy-lockdown" {
		t.Fatalf("lockdown Check() response = %+v, want publish + checker-error(policy-lockdown)", resp)
	}
}
