package ledgerguard

import (
	"reflect"
	"strings"
	"testing"
)

func TestParseRows(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    []Row
	}{
		{"free text, header and separator are not rows", "# T\n\nnotes D-X-1 here\n| ID | Date |\n|---|---|\n", nil},
		{"well formed", line("D-DOOP-1", "Lean fork", "active"), []Row{{ID: "D-DOOP-1", Date: "2026-12-02", Class: "architecture", Statement: "Lean fork", Source: "c1", State: "active"}}},
		{"no leading or trailing pipe", "D-DOOP-1 | d | architecture | s | c1 | active", []Row{{ID: "D-DOOP-1", Date: "d", Class: "architecture", Statement: "s", Source: "c1", State: "active"}}},
		{"CRLF and padding", "  | D-A1-2 |  d | requirement |  spaced  | c |  active  |  \r\n", []Row{{ID: "D-A1-2", Date: "d", Class: "requirement", Statement: "spaced", Source: "c", State: "active"}}},
		{"escaped pipe stays in the cell", `| D-X-1 | d | constraint | a \| b | c | active |`, []Row{{ID: "D-X-1", Date: "d", Class: "constraint", Statement: `a \| b`, Source: "c", State: "active"}}},
		{"lowercase id is not a row line", "| d-x-1 | d | c | s | c | active |", nil},
		{"id with a suffix is not a row line", "| D-X-1b | d | c | s | c | active |", nil},
		{"id in a later cell is not a row line", "| x | D-X-1 | c | s | c | active |", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ParseRows(c.content)
			for i := range got {
				got[i].Line = ""
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("got %+v want %+v", got, c.want)
			}
		})
	}
}

func TestParseRowsMalformed(t *testing.T) {
	for name, l := range map[string]string{
		"five cells":  "| D-X-1 | d | architecture | s | c |",
		"seven cells": "| D-X-1 | d | architecture | s | c | active | extra |",
		"one cell":    "| D-X-1 |",
	} {
		t.Run(name, func(t *testing.T) {
			rows := ParseRows("a\n" + l + "\nb")
			if len(rows) != 1 || !rows[0].Malformed || rows[0].ID != "D-X-1" || rows[0].Class != "malformed" || rows[0].Statement != l {
				t.Fatalf("got %+v", rows)
			}
		})
	}
}

func TestProcessCaptures(t *testing.T) {
	cap := func(rev int, by string, lines ...string) Capture {
		return Capture{DocID: "docA", Revision: rev, Content: strings.Join(lines, "\n"), AuthorType: "member", AuthorID: by}
	}
	t.Run("add then delete keeps the row", func(t *testing.T) {
		got := ProcessCaptures(nil, []Capture{cap(1, "u1", line("D-NEW-1", "x", "active")), cap(2, "u2")})
		if len(got) != 1 || got[0].ID != "D-NEW-1" || got[0].AdmittedRevision != 1 || got[0].AdmittedByID != "u1" || got[0].DocID != "docA" || got[0].State != StateActive {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("add then reword registers the first text", func(t *testing.T) {
		got := ProcessCaptures(nil, []Capture{cap(1, "u1", line("D-NEW-1", "first", "active")), cap(2, "u2", line("D-NEW-1", "second", "active"))})
		if len(got) != 1 || got[0].Statement != "first" || got[0].AdmittedRevision != 1 {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("a registered row is not added again", func(t *testing.T) {
		got := ProcessCaptures([]RegisteredRow{reg("D-NEW-1", "kept")}, []Capture{cap(9, "u9", line("D-NEW-1", "other", "active"), line("D-NEW-2", "b", "active"))})
		if len(got) != 1 || got[0].ID != "D-NEW-2" || got[0].AdmittedRevision != 9 {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("two docs of one project, capture order", func(t *testing.T) {
		a := cap(1, "u1", line("D-X-1", "from A", "active"))
		b := Capture{DocID: "docB", Revision: 4, Content: line("D-X-1", "from B", "active") + "\n" + line("D-X-2", "only B", "active"), AuthorType: "agent", AuthorID: "ag"}
		got := ProcessCaptures(nil, []Capture{a, b})
		if len(got) != 2 || got[0].DocID != "docA" || got[1].ID != "D-X-2" || got[1].DocID != "docB" || got[1].AdmittedByType != "agent" {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("duplicate id in one capture: first wins", func(t *testing.T) {
		got := ProcessCaptures(nil, []Capture{cap(1, "u1", line("D-X-1", "one", "active"), line("D-X-1", "two", "active"))})
		if len(got) != 1 || got[0].Statement != "one" {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("malformed line registers as class malformed", func(t *testing.T) {
		got := ProcessCaptures(nil, []Capture{cap(1, "u1", "| D-X-1 | only | five | cells | here |")})
		if len(got) != 1 || got[0].Class != "malformed" || got[0].Statement != "| D-X-1 | only | five | cells | here |" {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("a row first seen as superseded text registers active", func(t *testing.T) {
		got := ProcessCaptures(nil, []Capture{cap(1, "u1", line("D-X-1", "s", "superseded by "+dec1))})
		if len(got) != 1 || got[0].State != StateActive {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("input registry is not changed", func(t *testing.T) {
		in := []RegisteredRow{reg("D-X-1", "a")}
		ProcessCaptures(in, []Capture{cap(1, "u1", line("D-X-2", "b", "active"))})
		if len(in) != 1 {
			t.Fatal("registry mutated")
		}
	})
}

func TestCheckInvariant(t *testing.T) {
	sup := reg("D-X-2", "old")
	sup.State, sup.SupersededByDecisionID = StateSuperseded, dec1
	ret := reg("D-X-3", "junk")
	ret.State = StateRetired
	mal := reg("D-X-4", "| D-X-4 | a | b |")
	mal.Class = "malformed"
	cases := []struct {
		name     string
		registry []RegisteredRow
		current  []Row
		exempt   []string
		code     string
		supers   []Supersession
	}{
		{"empty registry, empty doc", nil, doc(), nil, "", nil},
		{"present and unchanged", []RegisteredRow{reg("D-X-1", "keep")}, doc(line("D-X-1", "keep", "active")), nil, "", nil},
		{"extra unregistered row is allowed", []RegisteredRow{reg("D-X-1", "keep")}, doc(line("D-X-1", "keep", "active"), line("D-X-9", "new", "active")), nil, "", nil},
		{"add then delete: row absent", []RegisteredRow{reg("D-X-1", "keep")}, doc(), nil, CodeInvalid, nil},
		{"add then reword", []RegisteredRow{reg("D-X-1", "keep")}, doc(line("D-X-1", "changed", "active")), nil, CodeInvalid, nil},
		{"active row marked superseded asks for a supersession check", []RegisteredRow{reg("D-X-1", "keep")}, doc(line("D-X-1", "keep", "superseded by "+dec1)), nil, "", []Supersession{{RowID: "D-X-1", DecisionID: dec1}}},
		{"active row with a garbage state", []RegisteredRow{reg("D-X-1", "keep")}, doc(line("D-X-1", "keep", "retired")), nil, CodeInvalid, nil},
		{"superseded row unchanged", []RegisteredRow{sup}, doc(line("D-X-2", "old", "superseded by "+dec1)), nil, "", nil},
		{"superseded row reworded", []RegisteredRow{sup}, doc(line("D-X-2", "new", "superseded by "+dec1)), nil, CodeInvalid, nil},
		{"superseded row removed", []RegisteredRow{sup}, doc(), nil, CodeInvalid, nil},
		{"superseded row put back to active", []RegisteredRow{sup}, doc(line("D-X-2", "old", "active")), nil, CodeInvalid, nil},
		{"superseded row names another decision", []RegisteredRow{sup}, doc(line("D-X-2", "old", "superseded by "+dec2)), nil, CodeInvalid, nil},
		{"retired row absent", []RegisteredRow{ret}, doc(), nil, "", nil},
		{"retired row reworded", []RegisteredRow{ret}, doc(line("D-X-3", "whatever", "active")), nil, "", nil},
		{"exempt row absent", []RegisteredRow{reg("D-X-1", "keep")}, doc(), []string{"D-X-1"}, "", nil},
		{"malformed row unchanged", []RegisteredRow{mal}, ParseRows("| D-X-4 | a | b |"), nil, "", nil},
		{"malformed row repaired", []RegisteredRow{mal}, doc(line("D-X-4", "fixed", "active")), nil, CodeInvalid, nil},
		{"well formed row broken into a malformed line", []RegisteredRow{reg("D-X-1", "keep")}, ParseRows("| D-X-1 | only | three |"), nil, CodeInvalid, nil},
		{"duplicate id in the doc: the first line is checked", []RegisteredRow{reg("D-X-1", "keep")}, doc(line("D-X-1", "reworded", "active"), line("D-X-1", "keep", "active")), nil, CodeInvalid, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			supers, r := CheckInvariant(c.registry, c.current, c.exempt)
			wantCode(t, r, c.code)
			if !reflect.DeepEqual(supers, c.supers) {
				t.Fatalf("supersessions got %+v want %+v", supers, c.supers)
			}
		})
	}
}

func TestInvariantRefusalQuotesTheRegisteredRow(t *testing.T) {
	a := reg("D-X-9", "z row")
	a.AdmittedRevision, a.AdmittedByType, a.AdmittedByID = 3, "agent", "ag-7"
	_, r := CheckInvariant([]RegisteredRow{a, reg("D-X-1", "a row")}, doc(), nil)
	wantCode(t, r, CodeInvalid)
	if !reflect.DeepEqual(rowIDs(r), []string{"D-X-1", "D-X-9"}) {
		t.Fatalf("rows not sorted by id: %v", rowIDs(r))
	}
	q := r.Rows[1]
	if q.Statement != "z row" || q.AdmittedRevision != 3 || q.AdmittedByType != "agent" || q.AdmittedByID != "ag-7" || q.DocID != "docA" {
		t.Fatalf("quote %+v", q)
	}
}

func TestCheckCarry(t *testing.T) {
	a := reg("D-NEW-1", "added in A then deleted")
	a.AdmittedRevision, a.AdmittedByID = 1, "u1"
	t.Run("R4-1: registry {} + old-doc captures [add, delete] + new doc without it", func(t *testing.T) {
		registry := ProcessCaptures(nil, []Capture{
			{DocID: "docA", Revision: 1, Content: line("D-NEW-1", "added in A then deleted", "active"), AuthorType: "member", AuthorID: "u1"},
			{DocID: "docA", Revision: 2, Content: "", AuthorType: "member", AuthorID: "u2"},
		})
		r := CheckCarry(registry, doc(), nil)
		wantCode(t, r, CodeRebindDropsRows)
		q := r.Rows[0]
		if q.ID != "D-NEW-1" || q.AdmittedRevision != 1 || q.AdmittedByID != "u1" || q.DocID != "docA" || q.Statement != "added in A then deleted" {
			t.Fatalf("quote %+v", q)
		}
	})
	cases := []struct {
		name    string
		current []Row
		retire  []string
		code    string
	}{
		{"row dropped", doc(), nil, CodeRebindDropsRows},
		{"row reworded in the new doc", doc(line("D-NEW-1", "other", "active")), nil, CodeRebindDropsRows},
		{"row copied into the new doc", doc(line("D-NEW-1", "added in A then deleted", "active")), nil, ""},
		{"row named in retire_rows", doc(), []string{"D-NEW-1"}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { wantCode(t, CheckCarry([]RegisteredRow{a}, c.current, c.retire), c.code) })
	}
}

func TestRowAdmittedAtRevision3IsStillProtectedAtRevision80(t *testing.T) {
	registry := ProcessCaptures(nil, []Capture{{DocID: "docA", Revision: 3, Content: line("D-X-1", "keep", "active"), AuthorType: "member", AuthorID: "u3"}})
	// 77 saves later the current revision (80) holds no such row, or a reworded one.
	for name, current := range map[string][]Row{"removed": doc(), "reworded": doc(line("D-X-1", "drifted", "active"))} {
		t.Run(name, func(t *testing.T) {
			_, r := CheckInvariant(registry, current, nil)
			wantCode(t, r, CodeInvalid)
			if r.Rows[0].AdmittedRevision != 3 || r.Rows[0].AdmittedByID != "u3" {
				t.Fatalf("quote %+v", r.Rows[0])
			}
		})
	}
	_, r := CheckInvariant(registry, doc(line("D-X-1", "keep", "active"), line("D-X-2", "added later", "active")), nil)
	wantCode(t, r, "")
}
