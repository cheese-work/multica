package ledgerguard

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
)

// Pair is the approved revision and content digest of a ledger binding.
type Pair struct {
	Revision      int
	ContentSHA256 string
}

// ContentSHA256 is the lowercase hex SHA256 of the UTF-8 content.
func ContentSHA256(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

// CheckBinding compares the live revision and content with the approved pair.
func CheckBinding(liveRevision int, liveContent string, approved Pair) *Refusal {
	if liveRevision != approved.Revision || ContentSHA256(liveContent) != approved.ContentSHA256 {
		return refuse(CodeBindingStale, nil, "the ledger doc is at revision %d, the card approved revision %d with a different digest; rebuild the card", liveRevision, approved.Revision)
	}
	return nil
}

// CheckDocInUse refuses a doc already registered for another project.
func CheckDocInUse(registeredProjectID, projectID string) *Refusal {
	if registeredProjectID != "" && registeredProjectID != projectID {
		return refuse(CodeDocInUse, nil, "the doc is registered for project %s", registeredProjectID)
	}
	return nil
}

// CheckBindingWrite refuses a plain settings write that changes the stored
// decision_ledger_guard value; only the passkey card path may change it.
func CheckBindingWrite(stored, next []byte) *Refusal {
	if !bytes.Equal(stored, next) {
		return refuse(CodeBindingCardOnly, nil, "decision_ledger_guard changes only through a passkey card")
	}
	return nil
}

// Entry is one project's binding entry in decision_ledger_guard.ledgers.
type Entry struct {
	DocID                 string
	ApprovedRevision      int
	ApprovedContentSHA256 string
	RetireRows            []string
}

// Path is what the binding executor does with an entry.
type Path int

const (
	PathNone Path = iota
	PathBinding
	PathRetirementOnly
)

func (p Path) String() string { return [...]string{"none", "binding", "retirement-only"}[p] }

func set(ids []string) map[string]bool {
	m := make(map[string]bool, len(ids))
	for _, id := range ids {
		m[id] = true
	}
	return m
}

// EntryPath classifies an entry: binding when it is new or its doc or approved
// pair changed; retirement-only when the doc and pair are unchanged and
// retire_rows gained an ID; else none. stored is nil for a new entry.
func EntryPath(stored *Entry, after Entry) Path {
	if stored == nil || stored.DocID != after.DocID || stored.ApprovedRevision != after.ApprovedRevision || stored.ApprovedContentSHA256 != after.ApprovedContentSHA256 {
		return PathBinding
	}
	had := set(stored.RetireRows)
	for _, id := range after.RetireRows {
		if !had[id] {
			return PathRetirementOnly
		}
	}
	return PathNone
}

// RetirementPlan returns the IDs the executor retires for this entry: those
// newly named in retire_rows, registered, and not yet retired, in card order.
// retire_rows is append-only; an unregistered ID refuses the whole plan.
func RetirementPlan(stored *Entry, after Entry, registry []RegisteredRow) ([]string, *Refusal) {
	var had map[string]bool
	if stored != nil {
		had = set(stored.RetireRows)
		now := set(after.RetireRows)
		for _, id := range stored.RetireRows {
			if !now[id] {
				return nil, refuse(CodeRetireRowsAppendOnly, nil, "retire_rows cannot drop %s: a retired row never comes back", id)
			}
		}
	}
	byID := make(map[string]RegisteredRow, len(registry))
	for _, r := range registry {
		byID[r.ID] = r
	}
	var plan []string
	done := map[string]bool{}
	for _, id := range after.RetireRows {
		if had[id] || done[id] {
			continue
		}
		done[id] = true
		r, ok := byID[id]
		if !ok {
			return nil, refuse(CodeRetireUnknownRow, nil, "%s is not registered for this project", id)
		}
		if r.State != StateRetired {
			plan = append(plan, id)
		}
	}
	return plan, nil
}
