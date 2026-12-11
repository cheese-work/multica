package ledgerguard

import "testing"

// producers has one function per failure code of the plan. A new code with no
// producer here fails TestEveryFailureCodeHasAProducer.
var producers = map[string]func() *Refusal{
	CodeAckMissing: func() *Refusal { _, r := ValidateAck("", "d", []RegisteredRow{reg("D-X-1", "s")}); return r },
	CodeAckInvalid: func() *Refusal { _, r := ValidateAck("{", "d", []RegisteredRow{reg("D-X-1", "s")}); return r },
	CodeAckWrongDoc: func() *Refusal {
		_, r := ValidateAck(`{"doc":"z","rows":{"D-X-1":"keeps"}}`, "d", []RegisteredRow{reg("D-X-1", "s")})
		return r
	},
	CodeAckStale: func() *Refusal {
		_, r := ValidateAck(`{"doc":"d","rows":{}}`, "d", []RegisteredRow{reg("D-X-1", "s")})
		return r
	},
	CodeSupersedePending: func() *Refusal {
		return CheckSupersession(Supersession{"D-X-1", dec1}, reg("D-X-1", "s"), "w", "p", &Decision{ID: dec1, WorkspaceID: "w", ProjectID: "p", Status: "pending", Supersedes: []string{"D-X-1"}})
	},
	CodeSupersedeRejected: func() *Refusal {
		return CheckSupersession(Supersession{"D-X-1", dec1}, reg("D-X-1", "s"), "w", "p", &Decision{ID: dec1, WorkspaceID: "w", ProjectID: "p", Status: "declined", Supersedes: []string{"D-X-1"}})
	},
	CodeSupersedeUnrelated: func() *Refusal {
		return CheckSupersession(Supersession{"D-X-1", dec1}, reg("D-X-1", "s"), "w", "p", nil)
	},
	CodeSupersedeClass:       func() *Refusal { return CheckAskSupersede("reversible", []string{"D-X-1"}) },
	CodeInvalid:              func() *Refusal { _, r := CheckInvariant([]RegisteredRow{reg("D-X-1", "s")}, nil, nil); return r },
	CodeUnavailable:          func() *Refusal { return Unavailable("doc deleted") },
	CodeBindingStale:         func() *Refusal { return CheckBinding(2, "x", Pair{Revision: 1, ContentSHA256: ContentSHA256("x")}) },
	CodeRebindDropsRows:      func() *Refusal { return CheckCarry([]RegisteredRow{reg("D-X-1", "s")}, nil, nil) },
	CodeDocInUse:             func() *Refusal { return CheckDocInUse("p2", "p1") },
	CodeBindingCardOnly:      func() *Refusal { return CheckBindingWrite([]byte("1"), []byte("2")) },
	CodeRetireUnknownRow:     func() *Refusal { _, r := RetirementPlan(nil, Entry{RetireRows: []string{"D-X-9"}}, nil); return r },
	CodeRetireRowsAppendOnly: func() *Refusal { _, r := RetirementPlan(&Entry{RetireRows: []string{"D-X-1"}}, Entry{}, nil); return r },
	CodeGuardMisconfigured:   func() *Refusal { return Misconfigured("bad setting") },
}

func TestEveryFailureCodeHasAProducer(t *testing.T) {
	if len(AllCodes) != 17 {
		t.Fatalf("the plan lists 17 failure codes, AllCodes has %d", len(AllCodes))
	}
	for _, code := range AllCodes {
		p, ok := producers[code]
		if !ok {
			t.Fatalf("no producer for %s", code)
		}
		r := p()
		wantCode(t, r, code)
		if r.Message == "" || r.Error() == "" {
			t.Fatalf("%s: empty message", code)
		}
	}
	if len(producers) != len(AllCodes) {
		t.Fatalf("producers has %d entries, AllCodes %d", len(producers), len(AllCodes))
	}
}

func TestStatus(t *testing.T) {
	for _, code := range AllCodes {
		want := 409
		switch code {
		case CodeUnavailable, CodeGuardMisconfigured:
			want = 503
		case CodeBindingCardOnly:
			want = 403
		}
		if got := Status(code); got != want {
			t.Fatalf("%s: status %d want %d", code, got, want)
		}
	}
}

func TestTransitions(t *testing.T) {
	cases := []struct {
		from, to string
		ok       bool
	}{
		{StateActive, StateSuperseded, true},
		{StateActive, StateRetired, true},
		{StateSuperseded, StateRetired, true},
		{StateRetired, StateActive, false},
		{StateRetired, StateSuperseded, false},
		{StateSuperseded, StateActive, false},
		{StateActive, StateActive, false},
		{StateRetired, StateRetired, false},
		{"", StateActive, false},
		{StateActive, "deleted", false},
	}
	for _, c := range cases {
		if got := CanTransition(c.from, c.to); got != c.ok {
			t.Fatalf("%s -> %s: got %v want %v", c.from, c.to, got, c.ok)
		}
	}
}
