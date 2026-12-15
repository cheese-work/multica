package decisionaction

import (
	"encoding/json"
	"strings"
	"testing"
)

func routingStatusesPatch(key string) json.RawMessage {
	return json.RawMessage(`{"routing":{"statuses":["` + key + `"]}}`)
}

// Status keys have the shape issue_status.key allows: 1 to 32 characters of
// lowercase letters, digits and underscore, starting with a letter or digit.
func TestParseRoutingStatusesPatchMatchesTheStatusKeyShape(t *testing.T) {
	for _, key := range []string{"2nd_review", strings.Repeat("a", 32), "x", "agent_review"} {
		if _, err := ParseRoutingStatusesPatch(routingStatusesPatch(key)); err != nil {
			t.Errorf("%q refused: %v", key, err)
		}
	}
	for _, key := range []string{strings.Repeat("a", 33), "_review", "Review", "in-review", ""} {
		if _, err := ParseRoutingStatusesPatch(routingStatusesPatch(key)); err == nil {
			t.Errorf("%q accepted", key)
		}
	}
}

func TestMergeRoutingStatusesKeepsEveryOtherStoredField(t *testing.T) {
	stored := json.RawMessage(`{"dm_title":{"agent_id":"a1"},"routing":{"agent_id":"r1","fallback_agent_id":"r2","statuses":["todo"],"overrides":{"blocked":"r3"}}}`)
	merged, err := MergeRoutingStatuses(stored, []string{"merged"})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]map[string]any
	if err := json.Unmarshal(merged, &got); err != nil {
		t.Fatal(err)
	}
	routing := got["routing"]
	if routing["agent_id"] != "r1" || routing["fallback_agent_id"] != "r2" || got["dm_title"]["agent_id"] != "a1" {
		t.Fatalf("merged = %s", merged)
	}
	if overrides, _ := json.Marshal(routing["overrides"]); string(overrides) != `{"blocked":"r3"}` {
		t.Fatalf("overrides = %s", overrides)
	}
	if _, err := MergeRoutingStatuses(nil, []string{"merged"}); err == nil || !strings.Contains(err.Error(), "routing agent") {
		t.Fatalf("err = %v", err)
	}
}
