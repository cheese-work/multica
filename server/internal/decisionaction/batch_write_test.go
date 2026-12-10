package decisionaction

import (
	"encoding/json"
	"strings"
	"testing"
)

const (
	batchWriteWS    = "00000000-0000-4000-8000-000000000001"
	batchWriteAgent = "00000000-0000-4000-8000-0000000000a1"
	batchWriteSquad = "00000000-0000-4000-8000-0000000000b1"
	batchWriteFlow  = "00000000-0000-4000-8000-0000000000c1"
)

func batchWriteTextItem(idKey, id, contentKey, itemType string) ConfigBatchWriteItem {
	params, _ := json.Marshal(map[string]string{idKey: id, contentKey: "new", "base_sha256": TextDigest("old"), "after_sha256": TextDigest("new")})
	return ConfigBatchWriteItem{Type: itemType, Params: params}
}

func batchWriteRequest(t *testing.T, items ...ConfigBatchWriteItem) (json.RawMessage, error) {
	t.Helper()
	raw, err := json.Marshal(ConfigBatchWriteParams{WorkspaceID: batchWriteWS, Items: items, BaseSHA256: TextDigest("manifest")})
	if err != nil {
		t.Fatal(err)
	}
	normalized, err := Normalize(Request{Type: ConfigBatchWrite, Version: 1, Params: raw})
	return normalized.Params, err
}

func TestConfigBatchWriteIsRegisteredAsAnOwnerPasskeyPreviewAction(t *testing.T) {
	def, found := Lookup(ConfigBatchWrite, 1)
	if !found || !def.OwnerOnly || !def.RequiresPreview || !def.RequiresPasskey() || def.Target != TargetWorkspace {
		t.Fatalf("definition = %+v (found %v)", def, found)
	}
	if err := CheckConfigChange(ConfigBatchWriteField, nil); err != nil {
		t.Fatalf("the batch field is not on the config allow table: %v", err)
	}
}

func TestNormalizeConfigBatchWriteKeepsEachItemsOwnCanonicalParams(t *testing.T) {
	out, err := batchWriteRequest(t,
		batchWriteTextItem("agent_id", strings.ToUpper(batchWriteAgent), "instructions", "agent.instructions.set"),
		batchWriteTextItem("squad_id", batchWriteSquad, "instructions", "squad.instructions.set"),
		batchWriteTextItem("workspace_id", batchWriteWS, "context", "workspace.context.set"),
	)
	if err != nil {
		t.Fatal(err)
	}
	var got ConfigBatchWriteParams
	if err := json.Unmarshal(out, &got); err != nil || len(got.Items) != 3 {
		t.Fatalf("normalized = %s (%v)", out, err)
	}
	target, err := BatchWriteTarget(got.Items[0].Type, got.Items[0].Params)
	if err != nil || target != batchWriteAgent {
		t.Fatalf("agent target = %q (%v); want the canonical lowercase id", target, err)
	}
}

func TestNormalizeConfigBatchWriteRefusals(t *testing.T) {
	agent := batchWriteTextItem("agent_id", batchWriteAgent, "instructions", "agent.instructions.set")
	for name, tc := range map[string]struct {
		items   []ConfigBatchWriteItem
		code    string
		message string
	}{
		"no items":        {nil, CodeInvalidParams, "1 to"},
		"nested batch":    {[]ConfigBatchWriteItem{{Type: ConfigBatchWrite, Params: json.RawMessage(`{}`)}}, CodeDenylisted, "cannot be part"},
		"off the table":   {[]ConfigBatchWriteItem{{Type: "agent.skills.set", Params: json.RawMessage(`{}`)}}, CodeDenylisted, "cannot be part"},
		"same agent":      {[]ConfigBatchWriteItem{agent, agent}, CodeInvalidParams, "repeats a target"},
		"foreign context": {[]ConfigBatchWriteItem{batchWriteTextItem("workspace_id", batchWriteAgent, "context", "workspace.context.set")}, CodeInvalidParams, "this workspace"},
		"bad item params": {[]ConfigBatchWriteItem{{Type: "agent.instructions.set", Params: json.RawMessage(`{"agent_id":"` + batchWriteAgent + `"}`)}}, CodeInvalidParams, "item 0"},
		"too many": func() struct {
			items   []ConfigBatchWriteItem
			code    string
			message string
		} {
			items := make([]ConfigBatchWriteItem, MaxBatchWriteItems+1)
			for i := range items {
				items[i] = agent
			}
			return struct {
				items   []ConfigBatchWriteItem
				code    string
				message string
			}{items, CodeInvalidParams, "1 to"}
		}(),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := batchWriteRequest(t, tc.items...)
			var coded *Error
			if err == nil || !asError(err, &coded) || coded.Code != tc.code || !strings.Contains(coded.Message, tc.message) {
				t.Fatalf("err = %v, want code %s containing %q", err, tc.code, tc.message)
			}
		})
	}
}

func asError(err error, target **Error) bool {
	coded, ok := err.(*Error)
	*target = coded
	return ok
}

func TestNormalizeConfigBatchWriteRefusesSecretSlotsAndBadDigest(t *testing.T) {
	raw := json.RawMessage(`{"workspace_id":"` + batchWriteWS + `","items":[],"base_sha256":"nope"}`)
	if _, err := Normalize(Request{Type: ConfigBatchWrite, Version: 1, Params: raw, SecretSlots: []SecretSlot{{Slot: "x"}}}); err == nil {
		t.Fatal("a batch with secret slots was accepted")
	}
	item := batchWriteTextItem("agent_id", batchWriteAgent, "instructions", "agent.instructions.set")
	raw, _ = json.Marshal(map[string]any{"workspace_id": batchWriteWS, "items": []ConfigBatchWriteItem{item}, "base_sha256": "nope"})
	if _, err := Normalize(Request{Type: ConfigBatchWrite, Version: 1, Params: raw}); err == nil {
		t.Fatal("a malformed base digest was accepted")
	}
}

func TestBatchWriteDigestMovesWithAnyTargetDigestOrOrder(t *testing.T) {
	a := BatchWriteDigestEntry{Type: "agent.instructions.set", TargetID: batchWriteAgent, SHA256: TextDigest("1")}
	b := BatchWriteDigestEntry{Type: "squad.instructions.set", TargetID: batchWriteSquad, SHA256: TextDigest("2")}
	base := BatchWriteDigest(batchWriteWS, []BatchWriteDigestEntry{a, b})
	if base != BatchWriteDigest(batchWriteWS, []BatchWriteDigestEntry{a, b}) {
		t.Fatal("digest is not deterministic")
	}
	moved := b
	moved.SHA256 = TextDigest("3")
	for name, other := range map[string]string{
		"changed item digest": BatchWriteDigest(batchWriteWS, []BatchWriteDigestEntry{a, moved}),
		"reordered":           BatchWriteDigest(batchWriteWS, []BatchWriteDigestEntry{b, a}),
		"dropped item":        BatchWriteDigest(batchWriteWS, []BatchWriteDigestEntry{a}),
		"other workspace":     BatchWriteDigest(batchWriteFlow, []BatchWriteDigestEntry{a, b}),
	} {
		if other == base {
			t.Errorf("%s did not move the digest", name)
		}
	}
}
