package issueworkflow

import (
	"reflect"
	"strings"
	"testing"
)

// CHE-12848: route_by_instructions (#Step soft routing) must never clear or
// bypass the fork's fixed, server-enforced routes. These tests pin that for
// guarded edges, entry gates, CI advance, auto close and the stored round
// trip.

func hardGateStep() Step {
	return Step{
		StatusKey:           "in_review",
		Handler:             Handler{Type: HandlerAgent, ID: testAgentID},
		Instructions:        "Send blocking issues back to {{status:in_progress}}.",
		AdvanceOnCIGreen:    true,
		Edges:               []Edge{{To: "done", Guard: GuardAgentDone}},
		Entry:               []EntryGate{{Guard: GuardPRReady, Mode: EntryModeBlock}},
		AutoClose:           &AutoClose{Mode: "block", TopLevel: true},
		WaitsOnOpenDecision: true,
		ChainSameOwner:      true,
		RouteByInstructions: true,
	}
}

func hardGateDefinition() Definition {
	def := Definition{Name: "Gated", Steps: stepsFor(ArrangeKeys([]string{"in_progress", "in_review", "blocked"}))}
	return withHandoffs(def, []Step{hardGateStep()})
}

func TestRouteByInstructionsKeepsFixedAgentDoneEdgeAsNextStatus(t *testing.T) {
	def := hardGateDefinition()
	if got := def.NextStatus("in_review"); got != "done" {
		t.Fatalf("NextStatus = %q, want the fixed agent_done edge target %q", got, "done")
	}
	// A step with no fixed exit and routing on names no next status.
	soft := withHandoffs(Definition{Name: "Soft", Steps: stepsFor(ArrangeKeys([]string{"in_progress", "in_review"}))}, []Step{
		{StatusKey: "in_review", Handler: Handler{Type: HandlerAgent, ID: testAgentID}, RouteByInstructions: true},
	})
	if got := soft.NextStatus("in_review"); got != "" {
		t.Fatalf("soft NextStatus = %q, want none", got)
	}
}

func TestBriefNamesFixedEdgeEvenWhenRoutingByInstructions(t *testing.T) {
	in := BriefInput{Workflow: hardGateDefinition(), IssueIdentifier: "CHE-1", StatusKey: "in_review"}
	for name, brief := range map[string]string{"brief": Brief(in), "commands": stepCommandsBrief(in)} {
		if !strings.Contains(brief, "`done`") && !strings.Contains(brief, "status CHE-1 done") {
			t.Errorf("%s must carry the fixed route, not a free choice:\n%s", name, brief)
		}
		if strings.Contains(brief, "<status>") || strings.Contains(brief, "Follow the step instructions for this outcome") {
			t.Errorf("%s offers a free status choice beside a fixed edge:\n%s", name, brief)
		}
	}
}

func TestNormalizeHandoffKeepsHardGatesWhenRoutingByInstructions(t *testing.T) {
	want := hardGateStep()
	got := NormalizeHandoff(want)
	if !got.RouteByInstructions {
		t.Fatalf("routing dropped: %+v", got)
	}
	if !reflect.DeepEqual(got.Edges, want.Edges) || len(got.Entry) != 1 || got.Entry[0].Guard != GuardPRReady || got.Entry[0].Mode != EntryModeBlock ||
		!got.AdvanceOnCIGreen || got.AutoClose == nil || got.AutoClose.Mode != "block" ||
		!got.WaitsOnOpenDecision || !got.ChainSameOwner {
		t.Fatalf("NormalizeHandoff cleared a hard gate: %+v", got)
	}
}

func TestEncodeDecodeRoundTripKeepsHardGatesAndRouting(t *testing.T) {
	want := NormalizeHandoff(hardGateStep())
	raw, err := EncodeSteps([]Step{want})
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeSteps(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !reflect.DeepEqual(got[0], want) {
		t.Fatalf("round trip changed the step:\n got %+v\nwant %+v", got, want)
	}
	// Encoding again is stable: no field is lost on a second write.
	again, err := EncodeSteps(got)
	if err != nil || string(again) != string(raw) {
		t.Fatalf("second encode differs: %s vs %s (%v)", again, raw, err)
	}
}

func TestRouteByInstructionsNeverAppliesToNonAgentHandlers(t *testing.T) {
	step := hardGateStep()
	step.Handler = Handler{Type: HandlerMember, ID: testAgentID}
	got := NormalizeHandoff(step)
	if got.RouteByInstructions {
		t.Fatalf("a member step cannot route by instructions: %+v", got)
	}
	if !reflect.DeepEqual(got.Edges, step.Edges) {
		t.Fatalf("edges changed: %+v", got.Edges)
	}
}

func TestValidateHandoffStillRefusesBadRoutesWhenRoutingByInstructions(t *testing.T) {
	def := hardGateDefinition()
	step := hardGateStep()
	step.Edges = []Edge{{To: "no_such_status", Guard: GuardAgentDone}}
	if err := ValidateHandoff(NormalizeHandoff(step), def); err == nil {
		t.Fatal("an edge to an unknown status passed validation under route_by_instructions")
	}
	step = hardGateStep()
	step.Instructions = "Go to {{status:missing_status}}."
	if err := ValidateHandoff(NormalizeHandoff(step), def); err == nil {
		t.Fatal("a reference to an unknown status passed validation")
	}
	if err := ValidateHandoff(NormalizeHandoff(hardGateStep()), def); err != nil {
		t.Fatalf("valid gated step refused: %v", err)
	}
}
