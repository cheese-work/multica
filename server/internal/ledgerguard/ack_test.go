package ledgerguard

import (
	"reflect"
	"strings"
	"testing"
)

func TestValidateAck(t *testing.T) {
	registry := []RegisteredRow{reg("D-DOOP-1", "lock"), reg("D-DOOP-4", "wasm")}
	sup := reg("D-DOOP-7", "old")
	sup.State, sup.SupersededByDecisionID = StateSuperseded, dec1
	ret := reg("D-DOOP-8", "junk")
	ret.State = StateRetired
	full := registry
	withDone := append(append([]RegisteredRow{}, registry...), sup, ret)

	cases := []struct {
		name     string
		raw      string
		registry []RegisteredRow
		code     string
		claims   []Supersession
	}{
		{"empty ledger needs no ack", "", nil, "", nil},
		{"all keeps", `{"doc":"docA","revision":80,"rows":{"D-DOOP-1":"keeps","D-DOOP-4":"keeps"}}`, full, "", nil},
		{"supersedes claim is returned", `{"doc":"docA","revision":80,"rows":{"D-DOOP-1":"keeps","D-DOOP-4":"supersedes:` + dec1 + `"}}`, full, "", []Supersession{{RowID: "D-DOOP-4", DecisionID: dec1}}},
		{"superseded and retired rows need no position", `{"doc":"docA","revision":80,"rows":{"D-DOOP-1":"keeps","D-DOOP-4":"keeps"}}`, withDone, "", nil},
		{"extra position for an unknown row is ignored", `{"doc":"docA","revision":1,"rows":{"D-DOOP-1":"keeps","D-DOOP-4":"keeps","D-NOPE-1":"keeps"}}`, full, "", nil},
		{"empty ack with active rows", "", full, CodeAckMissing, nil},
		{"blank ack with active rows", "  \n", full, CodeAckMissing, nil},
		{"bad json", `{"doc":`, full, CodeAckInvalid, nil},
		{"trailing garbage", `{"doc":"docA","revision":1,"rows":{"D-DOOP-1":"keeps","D-DOOP-4":"keeps"}} garbage`, full, CodeAckInvalid, nil},
		{"a second JSON value", `{"doc":"docA","revision":1,"rows":{"D-DOOP-1":"keeps","D-DOOP-4":"keeps"}}{"doc":"docZ"}`, full, CodeAckInvalid, nil},
		{"trailing whitespace is allowed", "{\"doc\":\"docA\",\"revision\":1,\"rows\":{\"D-DOOP-1\":\"keeps\",\"D-DOOP-4\":\"keeps\"}}\n \t\r\n", full, "", nil},
		{"leading whitespace is allowed", "\n  {\"doc\":\"docA\",\"revision\":1,\"rows\":{\"D-DOOP-1\":\"keeps\",\"D-DOOP-4\":\"keeps\"}}", full, "", nil},
		{"not an object", `["keeps"]`, full, CodeAckInvalid, nil},
		{"unknown field", `{"doc":"docA","revision":1,"rows":{},"extra":1}`, full, CodeAckInvalid, nil},
		{"unknown position", `{"doc":"docA","revision":1,"rows":{"D-DOOP-1":"keeps","D-DOOP-4":"maybe"}}`, full, CodeAckInvalid, nil},
		{"supersedes without a decision uuid", `{"doc":"docA","revision":1,"rows":{"D-DOOP-1":"keeps","D-DOOP-4":"supersedes:not-a-uuid"}}`, full, CodeAckInvalid, nil},
		{"wrong doc", `{"doc":"docZ","revision":1,"rows":{"D-DOOP-1":"keeps","D-DOOP-4":"keeps"}}`, full, CodeAckWrongDoc, nil},
		{"stale: a registered active row has no position", `{"doc":"docA","revision":1,"rows":{"D-DOOP-1":"keeps"}}`, full, CodeAckStale, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			claims, r := ValidateAck(c.raw, "docA", c.registry)
			wantCode(t, r, c.code)
			if !reflect.DeepEqual(claims, c.claims) {
				t.Fatalf("claims got %+v want %+v", claims, c.claims)
			}
		})
	}
}

func TestAckRefusalListsEveryActiveRow(t *testing.T) {
	long := reg("D-DOOP-2", strings.Repeat("é", 250))
	retired := reg("D-DOOP-3", "gone")
	retired.State = StateRetired
	superseded := reg("D-DOOP-0", "old")
	superseded.State = StateSuperseded
	_, r := ValidateAck("", "docA", []RegisteredRow{long, reg("D-DOOP-1", "lock"), retired, superseded})
	wantCode(t, r, CodeAckMissing)
	if !reflect.DeepEqual(rowIDs(r), []string{"D-DOOP-1", "D-DOOP-2"}) {
		t.Fatalf("rows %v", rowIDs(r))
	}
	if n := len([]rune(r.Rows[1].Statement)); n != 200 {
		t.Fatalf("statement not cut to 200 characters: %d", n)
	}
	if r.Rows[0].Date != "2026-12-02" || r.Rows[0].Source != "c1" {
		t.Fatalf("row %+v", r.Rows[0])
	}
}

func TestCheckSupersession(t *testing.T) {
	row := reg("D-DOOP-4", "wasm")
	claim := Supersession{RowID: "D-DOOP-4", DecisionID: dec1}
	ok := &Decision{ID: dec1, WorkspaceID: "ws", ProjectID: "p1", Status: "answered", Class: "product_direction", AnsweredEffect: "supersede", Supersedes: []string{"D-DOOP-4"}}
	mut := func(f func(d *Decision)) *Decision { d := *ok; f(&d); return &d }
	cases := []struct {
		name string
		d    *Decision
		code string
	}{
		{"accepted", ok, ""},
		{"decision not found", nil, CodeSupersedeUnrelated},
		{"another project", mut(func(d *Decision) { d.ProjectID = "p2" }), CodeSupersedeUnrelated},
		{"another workspace", mut(func(d *Decision) { d.WorkspaceID = "ws2" }), CodeSupersedeUnrelated},
		{"does not name the row", mut(func(d *Decision) { d.Supersedes = []string{"D-DOOP-1"} }), CodeSupersedeUnrelated},
		{"names no row", mut(func(d *Decision) { d.Supersedes = nil }), CodeSupersedeUnrelated},
		{"another decision id", mut(func(d *Decision) { d.ID = dec2 }), CodeSupersedeUnrelated},
		{"open (not yet answered)", mut(func(d *Decision) { d.Status = "open" }), CodeSupersedePending},
		{"disclaimed", mut(func(d *Decision) { d.Status = "disclaimed" }), CodeSupersedeRejected},
		{"cancelled", mut(func(d *Decision) { d.Status = "cancelled" }), CodeSupersedeRejected},
		{"unknown status", mut(func(d *Decision) { d.Status = "pending" }), CodeSupersedeRejected},
		{"answered with a keep option", mut(func(d *Decision) { d.AnsweredEffect = "" }), CodeSupersedeRejected},
		{"answered with another effect", mut(func(d *Decision) { d.AnsweredEffect = "keep" }), CodeSupersedeRejected},
		{"reversible class", mut(func(d *Decision) { d.Class = "reversible" }), CodeSupersedeClass},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { wantCode(t, CheckSupersession(claim, row, "ws", "p1", c.d), c.code) })
	}
	t.Run("refusal names the row", func(t *testing.T) {
		r := CheckSupersession(claim, row, "ws", "p1", nil)
		if !strings.Contains(r.Message, "D-DOOP-4") || len(r.Rows) != 1 || r.Rows[0].ID != "D-DOOP-4" {
			t.Fatalf("got %+v", r)
		}
	})
}

func TestCheckAskSupersede(t *testing.T) {
	cases := []struct {
		class      string
		supersedes []string
		code       string
	}{
		{"reversible", []string{"D-DOOP-4"}, CodeSupersedeClass},
		{"reversible", nil, ""},
		{"product_direction", []string{"D-DOOP-4"}, ""},
		{"product_direction", nil, ""},
	}
	for _, c := range cases {
		t.Run(c.class+"/"+strings.Join(c.supersedes, ","), func(t *testing.T) { wantCode(t, CheckAskSupersede(c.class, c.supersedes), c.code) })
	}
}
