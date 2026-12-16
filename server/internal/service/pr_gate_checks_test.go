package service

import (
	"strings"
	"testing"
	"time"
)

// CHE-12341 (CHE-12334 part 3): the in_review gate facts. The evaluator is pure,
// so these tests run without a database.

const gateHead = "0123456789012345678901234567890123456789"

var gateNow = time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

func gateInput(runs ...GateCheckRun) GateChecksInput {
	return GateChecksInput{RequestedHead: gateHead, PRHead: gateHead, SnapshotHead: gateHead, Rollup: "SUCCESS", Runs: runs,
		SnapshotFetchedAt: gateNow.Add(-30 * time.Second), Now: gateNow}
}

var (
	ciPass    = GateCheckRun{Name: "build", Status: "completed", Conclusion: "success"}
	ciFail    = GateCheckRun{Name: "build", Status: "completed", Conclusion: "failure"}
	gatePass  = GateCheckRun{Name: "security-gate", Status: "completed", Conclusion: "success", IsStatusContext: true}
	gateFail  = GateCheckRun{Name: "security-gate", Status: "completed", Conclusion: "failure", IsStatusContext: true}
	gateWait  = GateCheckRun{Name: "security-gate", Status: "in_progress", IsStatusContext: true}
	runActive = GateCheckRun{Name: "lint", Status: "in_progress"}
)

func TestGateChecksRedNewestRunFailsEvenWithAnOlderGreenRun(t *testing.T) {
	// The snapshot keeps the newest run of a check; an older green run of the
	// same check must never outvote a red one, in either row order.
	for name, runs := range map[string][]GateCheckRun{
		"red after green": {ciPass, ciFail, gatePass},
		"green after red": {ciFail, ciPass, gatePass},
	} {
		got := EvaluateGateChecks(gateInput(runs...))
		if got.CIGreen || got.Pass {
			t.Errorf("%s: ci_green=%v pass=%v, want both false", name, got.CIGreen, got.Pass)
		}
		if !strings.Contains(got.CIReason, "build") {
			t.Errorf("%s: reason = %q, want it to name the failing check", name, got.CIReason)
		}
	}
}

func TestGateChecksSecurityGateThatIsNotSuccessFails(t *testing.T) {
	for name, tc := range map[string]struct {
		runs  []GateCheckRun
		state string
	}{
		"failed":  {[]GateCheckRun{ciPass, gateFail}, "failure"},
		"pending": {[]GateCheckRun{ciPass, gateWait}, "pending"},
		"missing": {[]GateCheckRun{ciPass}, "missing"},
		// A check run that merely carries the name is not the security-gate status.
		"check run with the same name": {[]GateCheckRun{ciPass, {Name: "security-gate", Status: "completed", Conclusion: "success"}}, "missing"},
	} {
		in := gateInput(tc.runs...)
		if name == "pending" {
			in.Rollup = "PENDING"
		}
		got := EvaluateGateChecks(in)
		if got.SecurityGate.Success || got.Pass {
			t.Errorf("%s: security_gate.success=%v pass=%v, want both false", name, got.SecurityGate.Success, got.Pass)
		}
		if got.SecurityGate.State != tc.state {
			t.Errorf("%s: security_gate.state = %q, want %q", name, got.SecurityGate.State, tc.state)
		}
	}
}

func TestGateChecksGreenNewestRunAndSecurityGatePasses(t *testing.T) {
	got := EvaluateGateChecks(gateInput(ciPass, gatePass, GateCheckRun{Name: "docs", Status: "completed", Conclusion: "skipped"}))
	if !got.CIGreen || !got.SecurityGate.Success || !got.Pass {
		t.Fatalf("result = %+v, want ci_green, security_gate.success and pass", got)
	}
	if got.CIReason != "" {
		t.Errorf("reason = %q, want empty when green", got.CIReason)
	}
	if len(got.Checks) != 3 || got.Checks[0].State != "passed" {
		t.Errorf("checks = %+v, want three checks, build passed", got.Checks)
	}
}

func TestGateChecksNeverPassesOnWeakEvidence(t *testing.T) {
	cases := map[string]GateChecksInput{
		"requested head is not the PR head": func() GateChecksInput {
			in := gateInput(ciPass, gatePass)
			in.PRHead = strings.Repeat("a", 40)
			return in
		}(),
		"snapshot is for another head": func() GateChecksInput {
			in := gateInput(ciPass, gatePass)
			in.SnapshotHead = strings.Repeat("b", 40)
			return in
		}(),
		"rollup not SUCCESS": func() GateChecksInput {
			in := gateInput(ciPass, gatePass)
			in.Rollup = "PENDING"
			return in
		}(),
		"no checks":                gateInput(),
		"only neutral and skipped": gateInput(GateCheckRun{Name: "a", Status: "completed", Conclusion: "neutral"}, GateCheckRun{Name: "b", Status: "completed", Conclusion: "skipped"}),
		"a check still running":    gateInput(ciPass, gatePass, runActive),
		"unknown conclusion":       gateInput(ciPass, gatePass, GateCheckRun{Name: "x", Status: "completed", Conclusion: "weird"}),
	}
	for name, in := range cases {
		got := EvaluateGateChecks(in)
		if got.CIGreen || got.Pass {
			t.Errorf("%s: ci_green=%v pass=%v, want both false", name, got.CIGreen, got.Pass)
		}
		if got.CIReason == "" {
			t.Errorf("%s: reason is empty, want why the gate fails", name)
		}
	}
}

func TestGateChecksHeadFactsEchoTheComparison(t *testing.T) {
	in := gateInput(ciPass, gatePass)
	in.PRHead = strings.Repeat("a", 40)
	got := EvaluateGateChecks(in)
	if got.HeadCurrent || !got.SnapshotCurrent {
		t.Fatalf("head_current=%v snapshot_current=%v, want false, true", got.HeadCurrent, got.SnapshotCurrent)
	}
}

func TestGateChecksStaleOrUndatedSnapshotWithholdsPass(t *testing.T) {
	// A failed refresh keeps the last green snapshot of the same head, so a red
	// rerun on that head would read green. An old or undated snapshot is not
	// evidence: no pass until it is refreshed.
	for name, fetched := range map[string]time.Time{
		"stale":   gateNow.Add(-admissionSnapshotMaxAge - time.Second),
		"undated": {},
	} {
		in := gateInput(ciPass, gatePass)
		in.SnapshotFetchedAt = fetched
		got := EvaluateGateChecks(in)
		if got.SnapshotFresh || got.CIGreen || got.Pass {
			t.Errorf("%s: snapshot_fresh=%v ci_green=%v pass=%v, want all false", name, got.SnapshotFresh, got.CIGreen, got.Pass)
		}
		if !strings.Contains(got.CIReason, "refresh") {
			t.Errorf("%s: reason = %q, want it to ask for a refresh", name, got.CIReason)
		}
	}
	got := EvaluateGateChecks(gateInput(ciPass, gatePass))
	if !got.SnapshotFresh || !got.Pass {
		t.Errorf("fresh snapshot: snapshot_fresh=%v pass=%v, want both true", got.SnapshotFresh, got.Pass)
	}
}
