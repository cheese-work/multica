package broker

import (
	"context"
	"errors"
	"strings"
)

// PathPin is the approved content of one protected path (CHE-13227): the entry
// mode and blob OID the approved commit held, or an explicit deletion. A path
// the approved commit did not change has no pin.
type PathPin struct {
	Mode    string `json:"mode,omitempty"`
	OID     string `json:"oid,omitempty"`
	Deleted bool   `json:"deleted,omitempty"`
}

// Valid reports whether the pin is a well-formed file entry or a deletion.
func (p PathPin) Valid() bool {
	if p.Deleted {
		return p.Mode == "" && p.OID == ""
	}
	return (p.Mode == "100644" || p.Mode == "100755" || p.Mode == "160000") && validOID(p.OID)
}

// pinProbe reads one path of the pushed tree and compares it with a pin.
type pinProbe struct {
	ctx context.Context
	o   *objReader
	tip string // tree of the pushed commit
}

// errUnpinnable marks a tree entry a pin cannot hold (a directory where the
// file was, a symlink). The exact approved commit still passes with it; it just
// has no pin, so a later push never covers that path.
var errUnpinnable = errors.New("entry cannot be pinned")

// current returns the pushed tree's entry at p as a pin: its mode and OID, or a
// deletion when p is absent. A tree or a symlink is errUnpinnable; any other
// error is a read failure. Nothing is pinned or matched in either case.
func (pp *pinProbe) current(p string) (PathPin, error) {
	e, found, err := pp.entry(p)
	if err != nil {
		return PathPin{}, err
	}
	if !found {
		return PathPin{Deleted: true}, nil
	}
	pin := PathPin{Mode: e.mode, OID: e.oid}
	if !pin.Valid() {
		return PathPin{}, errUnpinnable
	}
	return pin, nil
}

// matches reports whether the pushed tree holds exactly the pinned content at p.
func (pp *pinProbe) matches(p string, want PathPin) bool {
	if !want.Valid() {
		return false
	}
	got, err := pp.current(p)
	return err == nil && got == want
}

// entry looks up the exact (case-sensitive) path p below the pushed tree.
// found is false when any step is missing or passes through a non-directory.
func (pp *pinProbe) entry(p string) (treeEntry, bool, error) {
	cur := pp.tip
	segs := strings.Split(p, "/")
	for i, seg := range segs {
		es, err := pp.o.tree(cur)
		if err != nil {
			return treeEntry{}, false, err
		}
		var hit *treeEntry
		for k := range es {
			if es[k].name == seg {
				hit = &es[k]
				break
			}
		}
		if hit == nil {
			return treeEntry{}, false, nil
		}
		if i == len(segs)-1 {
			return *hit, true, nil
		}
		if !hit.isTree() {
			return treeEntry{}, false, nil
		}
		cur = hit.oid
	}
	return treeEntry{}, false, nil
}
