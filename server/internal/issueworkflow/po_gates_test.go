package issueworkflow

import (
	"strings"
	"testing"
)

func TestIntakePORefusal(t *testing.T) {
	full := "Problem: runs ping-pong\nGUI parity: Checks sheet\nMetric: runs per done p50 <= 8"
	for name, tc := range map[string]struct {
		title string
		text  string
		want  string // substring of the refusal; "" = holds
	}{
		"feat with all lines":      {"feat(x): a", full, ""},
		"plan with all lines":      {"plan(x): a", full, ""},
		"epic with all lines":      {"epic: a", full, ""},
		"feat missing all":         {"feat(x): a", "no lines", "Problem: line is missing"},
		"feat missing metric":      {"feat(x): a", "Problem: p\nGUI parity: none, API only", "Metric: line is missing"},
		"placeholder is missing":   {"feat(x): a", "Problem: TBD\nGUI parity: n/a\nMetric: <reading>", "Problem: line is missing"},
		"bold markdown lines":      {"feat(x): a", "**Problem:** p\n- **GUI parity:** g\n> Metric: m", ""},
		"bug bypasses":             {"bug(x): a", "", ""},
		"fix bypasses":             {"fix(x): a", "", ""},
		"ci bypasses":              {"ci(x): a", "", ""},
		"chore bypasses":           {"chore: a", "", ""},
		"untyped title bypasses":   {"just a title", "", ""},
		"type case is ignored":     {"FEAT(x): a", "", "Problem"},
		"empty value is missing":   {"feat: a", "Problem:\nGUI parity: g\nMetric: m", "Problem: line is missing"},
		"newest line wins (empty)": {"feat: a", "Problem: p\nProblem:\nGUI parity: g\nMetric: m", "Problem: line is missing"},
	} {
		f := &POIntakeFacts{Title: tc.title, Lines: ParsePOLines(tc.text)}
		got := f.Refusal()
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: Refusal() = %q, want containing %q", name, got, tc.want)
		}
	}
}

func TestIntakePOFailsClosed(t *testing.T) {
	var nilFacts *POIntakeFacts
	if nilFacts.Refusal() == "" {
		t.Error("nil facts must refuse")
	}
	if (&POIntakeFacts{Err: "boom", Title: "bug: x"}).Refusal() != "boom" {
		t.Error("a failed read refuses even for a bypassed type")
	}
}

func TestOutcomeMeasuredRefusal(t *testing.T) {
	good := "Deployed: 4a04efb940 on C00\nApplied: intake_po=block\nMeasured: 6 runs per done, source: https://example.test/q/1"
	for name, tc := range map[string]struct {
		bodies []string
		want   string
	}{
		"all three in one comment": {[]string{good}, ""},
		"three comments": {[]string{
			"Deployed: https://example.test/deploy/9",
			"Applied: workflow Default step done gate active",
			"Measured: p50 7\nSource: query 123",
		}, ""},
		"no comments":               {nil, "Deployed:"},
		"deployed without revision": {[]string{"Deployed: yes\nApplied: a\nMeasured: 1 source: x"}, "Deployed:"},
		"applied placeholder":       {[]string{"Deployed: abcdef1\nApplied: TBD\nMeasured: 1 source: x"}, "Applied:"},
		"measured without source":   {[]string{"Deployed: abcdef1\nApplied: a\nMeasured: 6 runs"}, "no source:"},
		"measured placeholder":      {[]string{"Deployed: abcdef1\nApplied: a\nMeasured: n/a"}, "Measured: no comment"},
		"source placeholder":        {[]string{"Deployed: abcdef1\nApplied: a\nMeasured: 6 source: tbd"}, "no source:"},
		"newest deployed wins":      {[]string{good, "Deployed:"}, "Deployed:"},
		"source of older reading does not carry": {[]string{
			"Measured: 5 source: x", "Deployed: abcdef1\nApplied: a\nMeasured: 6",
		}, "no source:"},
	} {
		got := (&OutcomeFacts{Merged: true, Bodies: tc.bodies}).Refusal()
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: Refusal() = %q, want containing %q", name, got, tc.want)
		}
	}
	if got := (&OutcomeFacts{Bodies: []string{good}}).Refusal(); !strings.Contains(got, "Merged:") {
		t.Errorf("complete evidence with no merge recorded must refuse, got %q", got)
	}
	var nilFacts *OutcomeFacts
	if nilFacts.Refusal() == "" || (&OutcomeFacts{Err: "boom"}).Refusal() != "boom" {
		t.Error("unloaded or failed facts must refuse")
	}
}

func TestEvaluateEntryPOGates(t *testing.T) {
	gates := []EntryGate{{Guard: GuardIntakePO, Mode: EntryModeBlock}, {Guard: GuardOutcomeMeasured, Mode: EntryModeWarn}}
	failed := EvaluateEntry(gates, Facts{
		IntakePO: &POIntakeFacts{Title: "feat: x", Lines: POLines{}},
		Outcome:  &OutcomeFacts{},
	})
	if len(failed) != 2 || failed[0].Guard != GuardIntakePO || failed[0].Mode != EntryModeBlock || !failed[0].MemberOverride || failed[0].Fix == "" {
		t.Fatalf("failures = %+v", failed)
	}
	if failed[1].Guard != GuardOutcomeMeasured || failed[1].Mode != EntryModeWarn {
		t.Fatalf("failures = %+v", failed)
	}
	off := false
	gates[0].MemberOverride = &off
	if got := EvaluateEntry(gates[:1], Facts{IntakePO: &POIntakeFacts{Title: "feat: x"}}); len(got) != 1 || got[0].MemberOverride {
		t.Fatalf("member_override=false must show: %+v", got)
	}
	if got := EvaluateEntry([]EntryGate{{Guard: GuardIntakePO, Mode: EntryModeOff}}, Facts{}); len(got) != 0 {
		t.Fatalf("off gate must not fail: %+v", got)
	}
}
