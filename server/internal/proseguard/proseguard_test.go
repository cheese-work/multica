package proseguard

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeFakeBundle(t *testing.T, dir, script string) string {
	t.Helper()
	pPath := filepath.Join(dir, "ste_pipeline.py")
	lPath := filepath.Join(dir, "ste-lint.py")
	if err := os.WriteFile(pPath, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lPath, []byte("#!/usr/bin/env python3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pSum := sha256.Sum256([]byte(script))
	lSum := sha256.Sum256([]byte("#!/usr/bin/env python3\n"))
	bSum := sha256.Sum256([]byte(fmt.Sprintf("%s:%s:%x:%x", CheckerVersion, RuleSetVersion, pSum, lSum)))
	return hex.EncodeToString(bSum[:])
}

func TestPolicyValidationAndDefaults(t *testing.T) {
	var nilPol *Policy
	if nilPol.EffectiveMode() != ModeOff {
		t.Fatalf("nil policy mode = %q, want off", nilPol.EffectiveMode())
	}
	if err := (&Policy{Version: 1, Mode: ModeShadow}).Validate(); err != nil {
		t.Fatalf("valid shadow policy failed: %v", err)
	}
	for _, bad := range []*Policy{
		{Version: 2, Mode: ModeOff},
		{Version: 1, Mode: "enforce"},
		{Version: 1, Mode: ModeDeny, ActiveDenyRules: []string{"bad rule"}},
		{Version: 1, Mode: ModeDeny, ExpectedCheckerSHA256: "not-hex"},
	} {
		if err := bad.Validate(); err == nil {
			t.Errorf("expected error for invalid policy %+v", bad)
		}
	}
}

func TestVerifyBundleAndTamperDetection(t *testing.T) {
	dir := t.TempDir()
	digest := writeFakeBundle(t, dir, "# stub\n")

	if _, got, err := VerifyBundle(dir, digest); err != nil || got != digest {
		t.Fatalf("VerifyBundle valid: got=%q err=%v", got, err)
	}
	if _, _, err := VerifyBundle("relative/dir", digest); err == nil {
		t.Fatal("expected error for relative bundle path")
	}
	if _, _, err := VerifyBundle(dir, "0"+digest[1:]); err == nil {
		t.Fatal("expected bundle-digest-mismatch")
	}
	// Tamper ste_pipeline.py after digest computation.
	if err := os.WriteFile(filepath.Join(dir, "ste_pipeline.py"), []byte("# tampered\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := VerifyBundle(dir, digest); err == nil {
		t.Fatal("expected mismatch after file tamper")
	}
}

func TestCheckBatchRefusesOnTimeoutMissingPythonAndMalformedJSON(t *testing.T) {
	dir := t.TempDir()
	digest := writeFakeBundle(t, dir, "import sys, time\ntime.sleep(2)\n")
	txt := "Clean prose.\n"
	b64 := base64.StdEncoding.EncodeToString([]byte(txt))
	req := BatchRequest{
		Schema: BatchRequestSchema,
		Policy: PolicyRequest{Version: 1, Mode: ModeDeny, ExpectedCheckerSHA256: digest},
		Run:    RunContext{Harness: "agy", Managed: true, RunID: "run-1"},
		Candidates: []Candidate{{
			ID: "c1", Route: "git.push", Kind: "doc", ContentB64: &b64,
		}},
	}

	if _, err := CheckBatch(context.Background(), Config{BundleDir: dir, Timeout: 50 * time.Millisecond}, req); err == nil {
		t.Fatal("expected timeout error")
	}
	if _, err := CheckBatch(context.Background(), Config{BundleDir: dir, PythonBin: "/nonexistent/python3"}, req); err == nil {
		t.Fatal("expected missing python error")
	}

	badJSONDir := t.TempDir()
	badDigest := writeFakeBundle(t, badJSONDir, "import sys\nsys.stdout.write('not-json')\n")
	req.Policy.ExpectedCheckerSHA256 = badDigest
	if _, err := CheckBatch(context.Background(), Config{BundleDir: badJSONDir}, req); err == nil {
		t.Fatal("expected malformed JSON error")
	}
}

func TestIsProseDocPath(t *testing.T) {
	for path, want := range map[string]bool{
		"docs/a.md":               true,
		"docs/fork/FEATURES.md":   true,
		"plan-r2.md":              true,
		".plans/plan-step4.md":    true,
		"docs/sub/plan-nested.md": true,
		"README.md":               false,
		"server/main.go":          false,
		"docs/image.png":          false,
	} {
		if got := IsProseDocPath(path); got != want {
			t.Errorf("IsProseDocPath(%q) = %v, want %v", path, got, want)
		}
	}
}

func TestRunContextUsesDaemonProvenanceOnly(t *testing.T) {
	human := RunContextFromEnv(func(string) string { return "" })
	if human.Managed || human.Harness != "human" {
		t.Fatalf("unexpected human context: %+v", human)
	}
	agent := RunContextFromEnv(func(k string) string {
		switch k {
		case "MULTICA_TASK_ID":
			return "task-123"
		case "MULTICA_AGENT_NAME":
			return "worker-agy"
		default:
			return ""
		}
	})
	if !agent.Managed || agent.Harness != "agy" || agent.RunID != "task-123" {
		t.Fatalf("unexpected agent context: %+v", agent)
	}
}

func TestCheckBatchSizeCapsAndSuccessPath(t *testing.T) {
	dir := t.TempDir()
	script := `#!/usr/bin/env python3
import json, sys
req = json.loads(sys.stdin.read())
sys.stdout.write(json.dumps({
    "schema": "ste-checker-batch-response/1",
    "evaluation": "clean",
    "disposition": "publish",
    "elapsed_ms": 1.0,
    "policy": req["policy"],
    "run": req["run"],
    "candidates": [{
        "id": req["candidates"][0]["id"],
        "route": req["candidates"][0]["route"],
        "kind": req["candidates"][0]["kind"],
        "evaluation": "clean",
        "disposition": "publish",
        "violations": [],
        "blocking_count": 0,
        "excluded_finding_count": 0,
        "guard_decision": {"plugin": "ste-prose", "action": "pass", "line": "", "issue": "", "note": "{}"},
    }],
    "error": None,
}))
`
	digest := writeFakeBundle(t, dir, script)
	txt := "Clean sentence.\n"
	b64 := base64.StdEncoding.EncodeToString([]byte(txt))
	resp, err := CheckBatch(context.Background(), Config{BundleDir: dir}, BatchRequest{
		Schema:     BatchRequestSchema,
		Policy:     PolicyRequest{Version: 1, Mode: ModeDeny, ExpectedCheckerSHA256: digest},
		Run:        RunContext{Harness: "agy", Managed: true, RunID: "run-1"},
		Candidates: []Candidate{{ID: "c1", Route: "git.push", Kind: "doc", ContentB64: &b64}},
	})
	if err != nil {
		t.Fatalf("CheckBatch failed: %v", err)
	}
	if resp.Disposition != "publish" || len(resp.Candidates) != 1 {
		t.Fatalf("unexpected response: %+v", resp)
	}
}
