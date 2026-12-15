package issueworkflow

import (
	"strings"
	"testing"
)

// CHE-12995: the red_proof entry guard of the Bug workflow.

func redGate(mode string) []EntryGate { return []EntryGate{{Guard: GuardRedProof, Mode: mode}} }

const redSHA = "3df5044a93"

func TestHasRedProof(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"fenced block and sha", "Base: " + redSHA + "\nRED:\n```\nFAIL TestX 0.1s\n```", true},
		{"url value and sha", "base " + redSHA + "\nRED: https://example.com/run/1", true},
		{"full 40 char sha", "RED: https://example.com/run/1\n" + strings.Repeat("a1", 20), true},
		{"bold and bullet RED line", "- **RED**: https://example.com/run/1\non " + redSHA, true},
		{"lowercase red", "red:\n```\nboom\n```\nsha " + redSHA, true},
		{"blank lines before fence", "sha " + redSHA + "\nRED:\n\n```\nboom\n```", true},
		{"url with trailing words is not a URL value", "RED: https://example.com/run/1 failed\nsha " + redSHA, false},
		{"no RED line", "all failing\nsha " + redSHA, false},
		{"RED line without proof", "RED: it fails, trust me\nsha " + redSHA, false},
		{"empty fence", "RED:\n```\n```\nsha " + redSHA, false},
		{"unclosed fence", "RED:\n```\nboom\nsha " + redSHA, false},
		{"url not http", "RED: ftp://example.com/x\nsha " + redSHA, false},
		{"no sha", "RED: https://example.com/run/1", false},
		{"sha too short", "RED: https://example.com/run/1\nsha 3df504", false},
		{"sha too long", "RED: https://example.com/run/1\nsha " + strings.Repeat("a", 41), false},
		{"non-hex token", "RED: https://example.com/run/1\nsha 3df5044g9z", false},
	}
	for _, c := range cases {
		if got := HasRedProof(c.body); got != c.want {
			t.Errorf("%s: HasRedProof = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestRedProofHoldsAcrossTheWholeHistory(t *testing.T) {
	good := "RED: https://example.com/run/1\nbase " + redSHA
	// The line and the SHA must sit in the same comment.
	for name, facts := range map[string]*REDFacts{
		"one comment":               {Bodies: []string{"noise", good}},
		"proof first, then chatter": {Bodies: []string{good, "agent_review: changes", "back to work"}},
	} {
		if got := EvaluateEntry(redGate(EntryModeBlock), Facts{RED: facts}); len(got) != 0 {
			t.Errorf("%s must pass: %+v", name, got)
		}
	}
}

func TestRedProofEachFailureTimesMode(t *testing.T) {
	cases := []struct {
		name  string
		facts *REDFacts
		fact  string
	}{
		{"no comments", &REDFacts{}, "RED: line"},
		{"no RED line", &REDFacts{Bodies: []string{"all failing " + redSHA}}, "RED: line"},
		{"RED line without proof", &REDFacts{Bodies: []string{"RED: it fails\n" + redSHA}}, "fenced block"},
		{"empty fence", &REDFacts{Bodies: []string{"RED:\n```\n```\n" + redSHA}}, "fenced block"},
		{"proof without sha", &REDFacts{Bodies: []string{"RED: https://example.com/run/1"}}, "base SHA"},
		{"line and sha in different comments", &REDFacts{Bodies: []string{"RED: https://example.com/run/1", "base " + redSHA}}, "base SHA"},
		{"facts not loaded", nil, "not loaded"},
		{"read failed", &REDFacts{Err: "comments unreadable"}, "unreadable"},
	}
	for _, c := range cases {
		for _, mode := range []string{EntryModeOff, EntryModeWarn, EntryModeBlock} {
			got := EvaluateEntry(redGate(mode), Facts{RED: c.facts})
			if mode == EntryModeOff {
				if len(got) != 0 {
					t.Errorf("%s / off: must not run, got %+v", c.name, got)
				}
				continue
			}
			if len(got) != 1 || got[0].Guard != GuardRedProof || got[0].Mode != mode || !strings.Contains(got[0].Fact, c.fact) || got[0].Fix == "" {
				t.Errorf("%s / %s: got %+v, want a failure mentioning %q", c.name, mode, got, c.fact)
			}
			if len(got) == 1 && !got[0].MemberOverride {
				t.Errorf("%s / %s: member_override defaults to true", c.name, mode)
			}
		}
	}
}

func TestRedProofIsAnEntryGateWithoutParam(t *testing.T) {
	ok := func(g EntryGate) bool { return validateEntry(Step{Entry: []EntryGate{g}}) == nil }
	if !ok(EntryGate{Guard: GuardRedProof, Mode: EntryModeBlock}) {
		t.Fatal("red_proof without Param must validate")
	}
	if ok(EntryGate{Guard: GuardRedProof, Mode: EntryModeBlock, Param: "1"}) {
		t.Fatal("red_proof takes no Param")
	}
	step := Step{StatusKey: "todo", Edges: []Edge{{To: "done", Guard: GuardRedProof}}}
	if validateEdges(step, Definition{Steps: []Step{step, {StatusKey: "done"}}}) == nil {
		t.Fatal("red_proof must be rejected as an edge guard")
	}
}
