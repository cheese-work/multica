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
	off := []byte(`{"run_guard":{"mode":"off"},"run_guards":{"runaway":"block"}}`)
	got, err = EffectivePath(off, "runaway", []string{"run_guard", "mode"}, Block)
	if err != nil || got != Off {
		t.Fatalf("explicit off must beat grouped block, got %q, %v", got, err)
	}
	// CHE-12636: the umbrella only lowers a sub-guard, it never raises one.
	grouped := []byte(`{"run_guard":{"mode":"warn"},"run_guards":{"runaway":"block"}}`)
	got, err = EffectivePath(grouped, "runaway", []string{"run_guard", "mode"}, Off)
	if err != nil || got != Warn {
		t.Fatalf("block umbrella must not raise explicit warn, got %q, %v", got, err)
	}
	unset := []byte(`{"run_guards":{"runaway":"block"}}`)
	got, err = EffectivePath(unset, "runaway", []string{"run_guard", "stop_loss", "mode"}, Warn)
	if err != nil || got != Warn {
		t.Fatalf("block umbrella must not raise an unset warn default, got %q, %v", got, err)
	}
	lower := []byte(`{"run_guards":{"runaway":"warn"}}`)
	got, err = EffectivePath(lower, "runaway", []string{"run_budget", "mode"}, Block)
	if err != nil || got != Warn {
		t.Fatalf("warn umbrella must lower a block default, got %q, %v", got, err)
	}
}

func TestEffectiveStallMappingMatrix(t *testing.T) {
	for _, tc := range []struct {
		name     string
		settings string
		actMode  Mode
		want     Mode
		wantOK   bool
		wantErr  bool
	}{
		{name: "absent", settings: `{"idle_started_guard":{"mode":"act"}}`, actMode: Block, wantOK: false},
		{name: "off", settings: `{"run_guards":{"stall":"off"}}`, actMode: Block, want: Off, wantOK: true},
		{name: "warn for block guard", settings: `{"run_guards":{"stall":"warn"}}`, actMode: Block, want: Warn, wantOK: true},
		{name: "warn for idle act guard", settings: `{"run_guards":{"stall":"warn"}}`, actMode: Act, want: Mode("shadow"), wantOK: true},
		{name: "block for block guard", settings: `{"run_guards":{"stall":"block"}}`, actMode: Block, want: Block, wantOK: true},
		{name: "block for idle act guard", settings: `{"run_guards":{"stall":"block"}}`, actMode: Act, want: Act, wantOK: true},
		{name: "act for block guard", settings: `{"run_guards":{"stall":"act"}}`, actMode: Block, want: Block, wantOK: true},
		{name: "act for idle act guard", settings: `{"run_guards":{"stall":"act"}}`, actMode: Act, want: Act, wantOK: true},
		{name: "invalid", settings: `{"run_guards":{"stall":"bogus"}}`, actMode: Block, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok, err := EffectiveStall([]byte(tc.settings), tc.actMode)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr=%v", err, tc.wantErr)
			}
			if ok != tc.wantOK || got != tc.want {
				t.Fatalf("got (%q, %v), want (%q, %v)", got, ok, tc.want, tc.wantOK)
			}
		})
	}
}
