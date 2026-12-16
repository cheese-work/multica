package issueworkflow

import (
	"strings"
	"testing"
)

// CHE-12995: the red_proof entry guard of the Bug workflow.

func redGate(mode string) []EntryGate { return []EntryGate{{Guard: GuardRedProof, Mode: mode}} }

const redSHA = "3df5044a93"

func TestHasRedProof(t *testing.T) {
	base := "\nBase: " + redSHA
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"fenced block and base", "RED:\n```\nFAIL TestX 0.1s\n```" + base, true},
		{"url value and base", "RED: https://example.com/run/1" + base, true},
		{"base line first", "Base: " + redSHA + "\nRED:\n```\nboom\n```", true},
		{"full 40 char base", "RED: https://example.com/run/1\nBase: " + strings.Repeat("a1", 20), true},
		{"Base SHA label", "RED: https://example.com/run/1\nBase SHA: " + redSHA, true},
		{"bold bullet lines", "- **RED**: https://example.com/run/1\n- **Base**: " + redSHA, true},
		{"backticked base", "RED: https://example.com/run/1\nBase: `" + redSHA + "`", true},
		{"lowercase red", "red:\n```\nboom\n```" + base, true},
		{"blank lines before fence", "RED:\n\n```\nboom\n```" + base, true},
		{"url with trailing words is not a URL value", "RED: https://example.com/run/1 failed" + base, false},
		{"no RED line", "all failing" + base, false},
		{"RED line without proof", "RED: it fails, trust me" + base, false},
		{"empty fence", "RED:\n```\n```" + base, false},
		{"unclosed fence", "RED:\n```\nboom" + base, false},
		{"url not http", "RED: ftp://example.com/x" + base, false},
		{"no base", "RED: https://example.com/run/1", false},
		// A hex token inside the proof is not the base SHA.
		{"hex in the artifact url only", "RED: https://ci.example.com/run/3df5044a93", false},
		{"hex in the fenced output only", "RED:\n```\nFAIL at 3df5044a93\n```", false},
		{"base line inside the fence only", "RED:\n```\nBase: " + redSHA + "\n```", false},
		{"hex in prose only", "RED: https://example.com/run/1\nreproduced on " + redSHA, false},
		{"base too short", "RED: https://example.com/run/1\nBase: 3df504", false},
		{"base too long", "RED: https://example.com/run/1\nBase: " + strings.Repeat("a", 41), false},
		{"base not hex", "RED: https://example.com/run/1\nBase: 3df5044g9z", false},
	}
	for _, c := range cases {
		if got := HasRedProof(c.body); got != c.want {
			t.Errorf("%s: HasRedProof = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestRedProofHoldsAcrossTheWholeHistory(t *testing.T) {
	good := "RED: https://example.com/run/1\nBase: " + redSHA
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
		{"no RED line", &REDFacts{Bodies: []string{"all failing\nBase: " + redSHA}}, "RED: line"},
		{"RED line without proof", &REDFacts{Bodies: []string{"RED: it fails\nBase: " + redSHA}}, "fenced block"},
		{"empty fence", &REDFacts{Bodies: []string{"RED:\n```\n```\nBase: " + redSHA}}, "fenced block"},
		{"proof without base", &REDFacts{Bodies: []string{"RED: https://example.com/run/1"}}, "Base: <sha>"},
		{"hex only in the artifact", &REDFacts{Bodies: []string{"RED: https://ci.example.com/run/" + redSHA}}, "Base: <sha>"},
		{"line and base in different comments", &REDFacts{Bodies: []string{"RED: https://example.com/run/1", "Base: " + redSHA}}, "Base: <sha>"},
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
