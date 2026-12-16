package broker

import (
	"context"
	"strings"
)

// pinProbe answers, for one push, whether a path in the pushed tree is
// byte-identical to the same path in an approved commit's tree (CHE-13227).
// "Identical" is exact: the same entry mode and object ID, or absent from both
// (an approved deletion). It reads trees only; it never trusts a name.
type pinProbe struct {
	b     *Broker
	ctx   context.Context
	work  string
	o     *objReader
	tip   string            // tree of the pushed commit
	trees map[string]string // approved commit -> its tree ("" when unreadable)
}

// pinned reports whether p in the pushed tree equals p in the tree of the
// approved commit. Any read failure answers false: an approved commit this
// broker cannot read (it is not in the pushed history) pins nothing.
func (pp *pinProbe) pinned(approved, p string) bool {
	tree, ok := pp.trees[approved]
	if !ok {
		out, err := pp.b.git(pp.ctx, pp.work, nil, "rev-parse", "--verify", "--quiet", approved+"^{tree}")
		if err == nil && validOID(strings.TrimSpace(out)) {
			tree = strings.TrimSpace(out)
		}
		pp.trees[approved] = tree
	}
	if tree == "" {
		return false
	}
	want, wantOK, err := pp.entry(tree, p)
	if err != nil {
		return false
	}
	got, gotOK, err := pp.entry(pp.tip, p)
	if err != nil || wantOK != gotOK {
		return false
	}
	return !wantOK || (want.mode == got.mode && want.oid == got.oid)
}

// entry looks up the exact (case-sensitive) path p below a tree. found is false
// when any step is missing or passes through a non-directory.
func (pp *pinProbe) entry(root, p string) (treeEntry, bool, error) {
	cur := root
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
