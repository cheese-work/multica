package runguard

import "testing"

func TestEffectivePreservesMixedLegacyModes(t *testing.T) {
	raw := []byte(`{"ask_guard_mode":"block","reversible_ask_guard":"off","run_guard":{"stop_loss":{"mode":"warn"}}}`)
	got, err := Effective(raw, "ask", "ask_guard_mode", Off)
	if err != nil || got != Block {
		t.Fatalf("ask = %q, %v", got, err)
	}
	got, err = EffectivePath(raw, "runaway", []string{"run_guard", "stop_loss", "mode"}, Block)
	if err != nil || got != Warn {
		t.Fatalf("runaway = %q, %v", got, err)
	}
	got, err = Effective(raw, "ask", "reversible_ask_guard", Off)
	if err != nil || got != Off {
		t.Fatalf("reversible ask = %q, %v", got, err)
	}
}

func TestGroupedModesAreSiblingsAndValidateStallAct(t *testing.T) {
	m, err := Parse([]byte(`{"guard_policy":{"mode":"block"},"run_guards":{"runaway":"warn","ask":"off","stall":"act"}}`))
	if err != nil || m.Runaway != Warn || m.Ask != Off || m.Stall != Act {
		t.Fatalf("modes = %+v, %v", m, err)
	}
	if _, err := Parse([]byte(`{"run_guards":{"runaway":"strict"}}`)); err == nil {
		t.Fatal("invalid grouped mode accepted")
	}
}

func TestGroupedModesRejectInvalidObjects(t *testing.T) {
	for _, raw := range []string{`{"run_guards":null}`, `{"run_guards":[]}`, `{"run_guards":{"typo":"block"}}`, `{"run_guards":{"ask":null}}`} {
		if _, err := Parse([]byte(raw)); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
}

func TestEffectivePathUsesLegacyOnlyWhenSiblingIsAbsent(t *testing.T) {
	raw := []byte(`{"run_guard":{"mode":"warn","stop_loss":{"mode":"off"}},"run_budget":{"mode":"off"}}`)
	got, err := EffectivePath(raw, "runaway", []string{"run_guard", "mode"}, Block)
	if err != nil || got != Warn {
		t.Fatalf("weekly legacy mode = %q, %v", got, err)
	}
	got, err = EffectivePath(raw, "runaway", []string{"run_guard", "stop_loss", "mode"}, Block)
	if err != nil || got != Off {
		t.Fatalf("stop-loss legacy mode = %q, %v", got, err)
	}
	grouped := []byte(`{"run_guard":{"mode":"warn"},"run_guards":{"runaway":"block"}}`)
	got, err = EffectivePath(grouped, "runaway", []string{"run_guard", "mode"}, Off)
	if err != nil || got != Block {
		t.Fatalf("grouped mode = %q, %v", got, err)
	}
}
