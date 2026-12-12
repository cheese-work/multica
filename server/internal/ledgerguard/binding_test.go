package ledgerguard

import (
	"reflect"
	"strings"
	"testing"
)

func TestContentSHA256(t *testing.T) {
	if got := ContentSHA256("abc"); got != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Fatal(got)
	}
}

func TestCheckBinding(t *testing.T) {
	approved := Pair{Revision: 12, ContentSHA256: ContentSHA256("ledger v12")}
	cases := []struct {
		name string
		rev  int
		body string
		code string
	}{
		{"same revision and bytes", 12, "ledger v12", ""},
		{"reworded at the same revision", 12, "ledger v12 edited", CodeBindingStale},
		{"later revision, same bytes", 13, "ledger v12", CodeBindingStale},
		{"save between review and apply", 13, "ledger v13", CodeBindingStale},
		{"earlier revision (restore)", 11, "ledger v12", CodeBindingStale},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { wantCode(t, CheckBinding(c.rev, c.body, approved), c.code) })
	}
}

func TestCheckDocInUse(t *testing.T) {
	wantCode(t, CheckDocInUse("", "p1"), "")
	wantCode(t, CheckDocInUse("p1", "p1"), "")
	wantCode(t, CheckDocInUse("p2", "p1"), CodeDocInUse)
}

func TestCheckBindingWrite(t *testing.T) {
	a, b := []byte(`{"mode":"warn"}`), []byte(`{"mode":"block"}`)
	wantCode(t, CheckBindingWrite(nil, nil), "")
	wantCode(t, CheckBindingWrite(a, a), "")
	wantCode(t, CheckBindingWrite(a, b), CodeBindingCardOnly)
	wantCode(t, CheckBindingWrite(nil, a), CodeBindingCardOnly)
	wantCode(t, CheckBindingWrite(a, nil), CodeBindingCardOnly)
}

func TestEntryPath(t *testing.T) {
	stored := &Entry{DocID: "A", ApprovedRevision: 5, ApprovedContentSHA256: "h5", RetireRows: []string{"D-X-1"}}
	with := func(f func(e *Entry)) Entry {
		e := *stored
		e.RetireRows = append([]string{}, stored.RetireRows...)
		f(&e)
		return e
	}
	cases := []struct {
		name   string
		stored *Entry
		after  Entry
		want   Path
	}{
		{"new entry", nil, *stored, PathBinding},
		{"new entry with retire_rows", nil, with(func(e *Entry) { e.RetireRows = []string{"D-X-9"} }), PathBinding},
		{"changed doc", stored, with(func(e *Entry) { e.DocID = "B" }), PathBinding},
		{"changed revision", stored, with(func(e *Entry) { e.ApprovedRevision = 6 }), PathBinding},
		{"changed sha256", stored, with(func(e *Entry) { e.ApprovedContentSHA256 = "h6" }), PathBinding},
		{"changed pair and retire_rows grown", stored, with(func(e *Entry) { e.ApprovedRevision = 6; e.RetireRows = append(e.RetireRows, "D-X-2") }), PathBinding},
		{"only retire_rows grown", stored, with(func(e *Entry) { e.RetireRows = append(e.RetireRows, "D-X-2") }), PathRetirementOnly},
		{"nothing changed", stored, *stored, PathNone},
		{"new empty entry", nil, Entry{}, PathBinding},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := EntryPath(c.stored, c.after); got != c.want {
				t.Fatalf("got %v want %v", got, c.want)
			}
		})
	}
	// a stored entry with an empty retire list and an unchanged pair stays PathNone
	same := &Entry{DocID: "A", ApprovedRevision: 1, ApprovedContentSHA256: "h"}
	if EntryPath(same, *same) != PathNone {
		t.Fatal("empty retire_rows, nothing changed")
	}
}

func TestRetirementPlan(t *testing.T) {
	active := reg("D-X-2", "a")
	superseded := reg("D-X-3", "b")
	superseded.State = StateSuperseded
	retired := reg("D-X-4", "c")
	retired.State = StateRetired
	registry := []RegisteredRow{active, superseded, retired, reg("D-X-1", "z")}
	stored := &Entry{DocID: "A", ApprovedRevision: 5, ApprovedContentSHA256: "h", RetireRows: []string{"D-X-1"}}
	after := func(ids ...string) Entry {
		return Entry{DocID: "A", ApprovedRevision: 5, ApprovedContentSHA256: "h", RetireRows: ids}
	}
	cases := []struct {
		name   string
		stored *Entry
		after  Entry
		want   []string
		code   string
	}{
		{"nothing new", stored, after("D-X-1"), nil, ""},
		{"one new active row", stored, after("D-X-1", "D-X-2"), []string{"D-X-2"}, ""},
		{"superseded rows can be retired", stored, after("D-X-1", "D-X-3"), []string{"D-X-3"}, ""},
		{"already retired id is skipped", stored, after("D-X-1", "D-X-4"), nil, ""},
		{"duplicate ids retire once, in card order", stored, after("D-X-1", "D-X-3", "D-X-2", "D-X-3"), []string{"D-X-3", "D-X-2"}, ""},
		{"unregistered id", stored, after("D-X-1", "D-X-99"), nil, CodeRetireUnknownRow},
		{"one unknown id refuses the whole plan", stored, after("D-X-1", "D-X-2", "D-X-99"), nil, CodeRetireUnknownRow},
		{"an id removed from retire_rows", stored, after(), nil, CodeRetireRowsAppendOnly},
		{"an id removed and another added", stored, after("D-X-2"), nil, CodeRetireRowsAppendOnly},
		{"new entry: every id is new", nil, after("D-X-2", "D-X-4"), []string{"D-X-2"}, ""},
		{"new entry with an unknown id", nil, after("D-X-99"), nil, CodeRetireUnknownRow},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, r := RetirementPlan(c.stored, c.after, registry)
			wantCode(t, r, c.code)
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("got %v want %v", got, c.want)
			}
		})
	}
	t.Run("the refusal names the unknown id", func(t *testing.T) {
		_, r := RetirementPlan(stored, after("D-X-1", "D-X-99"), registry)
		if r.Message == "" || !strings.Contains(r.Message, "D-X-99") {
			t.Fatalf("got %+v", r)
		}
	})
}
