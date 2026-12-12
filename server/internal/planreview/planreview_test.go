package planreview

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestFromSettingsDefaultsToTwoRounds(t *testing.T) {
	for name, raw := range map[string]string{
		"nil":     ``,
		"empty":   `{}`,
		"unset":   `{"other":1}`,
		"null":    `{"plan_review":null}`,
		"no cap":  `{"plan_review":{}}`,
		"garbage": `not json`,
	} {
		if got := FromSettings([]byte(raw)).MaxRounds; got != DefaultMaxRounds {
			t.Errorf("%s: MaxRounds = %d, want %d", name, got, DefaultMaxRounds)
		}
	}
	if DefaultMaxRounds != 2 {
		t.Fatalf("DefaultMaxRounds = %d, want 2 (CHE-12321)", DefaultMaxRounds)
	}
}

func TestFromSettingsReadsConfiguredCap(t *testing.T) {
	if got := FromSettings([]byte(`{"plan_review":{"max_rounds":4}}`)).MaxRounds; got != 4 {
		t.Fatalf("MaxRounds = %d, want 4", got)
	}
}

func TestFromSettingsIgnoresAnInvalidStoredCap(t *testing.T) {
	// A stored value the validator would refuse never loosens the cap.
	if got := FromSettings([]byte(`{"plan_review":{"max_rounds":99}}`)).MaxRounds; got != DefaultMaxRounds {
		t.Fatalf("MaxRounds = %d, want the default %d", got, DefaultMaxRounds)
	}
}

func TestValidate(t *testing.T) {
	ok := []string{
		`{}`,
		`{"plan_review":null}`,
		`{"plan_review":{"max_rounds":1}}`,
		`{"plan_review":{"max_rounds":2}}`,
		`{"plan_review":{"max_rounds":5}}`,
	}
	for _, raw := range ok {
		if err := ValidateSetting(decode(t, raw)); err != nil {
			t.Errorf("%s: %v", raw, err)
		}
	}
	bad := map[string]string{
		`{"plan_review":3}`:                                    "object",
		`{"plan_review":[]}`:                                   "object",
		`{"plan_review":{"max_rounds":0}}`:                     "max_rounds",
		`{"plan_review":{"max_rounds":6}}`:                     "max_rounds",
		`{"plan_review":{"max_rounds":-1}}`:                    "max_rounds",
		`{"plan_review":{"max_rounds":2.5}}`:                   "max_rounds",
		`{"plan_review":{"max_rounds":"2"}}`:                   "max_rounds",
		`{"plan_review":{"max_rounds":null}}`:                  "max_rounds",
		`{"plan_review":{"max_rounds":2,"escalate_all":true}}`: "escalate_all",
	}
	for raw, want := range bad {
		err := ValidateSetting(decode(t, raw))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want it to mention %q", raw, err, want)
		}
	}
}

func TestCriticalFinding(t *testing.T) {
	cases := []struct {
		f    Finding
		want bool
	}{
		{Finding{Severity: "P0", Category: "security"}, true},
		{Finding{Severity: "P1", Category: "security"}, false},
		{Finding{Severity: "P0", Category: "security_authz"}, true},
		{Finding{Severity: "P0", Category: "Security-Leak"}, true},
		{Finding{Severity: "P0", Category: "data_loss"}, true},
		{Finding{Severity: "P0", Category: "data-loss-risk"}, true},
		{Finding{Severity: "P0", Category: "irreversible_contract"}, true},
		{Finding{Severity: "P0", Category: "irreversible"}, true},
		// P1 never blocks past the cap, even in a critical category.
		{Finding{Severity: "P1", Category: "data_loss"}, false},
		// A P0 nobody tagged cannot be shown harmless: it fails closed.
		{Finding{Severity: "P0", Category: ""}, true},
		// Everything else converts.
		{Finding{Severity: "P1", Category: ""}, false},
		{Finding{Severity: "P0", Category: "missing_test_first"}, false},
		{Finding{Severity: "P1", Category: "scope_creep"}, false},
		{Finding{Severity: "P1", Category: "securityish"}, false},
		{Finding{Severity: "P2", Category: "security"}, false},
		{Finding{Severity: "P3", Category: "data_loss"}, false},
	}
	for _, c := range cases {
		if got := c.f.Critical(); got != c.want {
			t.Errorf("%+v: Critical = %v, want %v", c.f, got, c.want)
		}
	}
}

func TestEscalates(t *testing.T) {
	scope := Finding{Severity: "P1", Category: "scope_creep"}
	sec := Finding{Severity: "P0", Category: "security"}
	if Escalates([]Finding{scope, scope}) {
		t.Error("non-security findings must not escalate")
	}
	if !Escalates([]Finding{scope, sec}) {
		t.Error("one security finding must escalate")
	}
	if Escalates(nil) {
		t.Error("no findings must not escalate")
	}
}

func TestReached(t *testing.T) {
	cfg := Config{MaxRounds: 2}
	// round is the 1-based number of the CHANGES verdict being written.
	for round, want := range map[int]bool{1: false, 2: true, 3: true} {
		if got := cfg.Reached(round); got != want {
			t.Errorf("round %d: Reached = %v, want %v", round, got, want)
		}
	}
	if !(Config{MaxRounds: 1}).Reached(1) {
		t.Error("with max_rounds 1 the first round is the last")
	}
}

func decode(t *testing.T, raw string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatal(err)
	}
	return m
}
