// Package ledgerguard holds the pure parts of the decision-ledger guard
// (CHE-12186 plan r6, step 4): the row-line parser, capture processing, the
// registry invariant, the acknowledgement and supersession checks, the binding
// comparison, and the entry classification and retirement plan the binding
// executor calls. No function here touches the database, a clock or the network.
package ledgerguard

import (
	"fmt"
	"sort"
	"strings"
)

// Failure codes. The server and the plan lint use the same names.
const (
	CodeAckMissing           = "ledger_ack_missing"
	CodeAckInvalid           = "ledger_ack_invalid"
	CodeAckWrongDoc          = "ledger_ack_wrong_doc"
	CodeAckStale             = "ledger_ack_stale"
	CodeSupersedePending     = "ledger_supersede_pending"
	CodeSupersedeRejected    = "ledger_supersede_rejected"
	CodeSupersedeUnrelated   = "ledger_supersede_unrelated"
	CodeSupersedeClass       = "ledger_supersede_class"
	CodeInvalid              = "ledger_invalid"
	CodeUnavailable          = "ledger_unavailable"
	CodeBindingStale         = "ledger_binding_stale"
	CodeRebindDropsRows      = "ledger_rebind_drops_rows"
	CodeDocInUse             = "ledger_doc_in_use"
	CodeBindingCardOnly      = "ledger_binding_card_only"
	CodeRetireUnknownRow     = "ledger_retire_unknown_row"
	CodeRetireRowsAppendOnly = "ledger_retire_rows_append_only"
	CodeGuardMisconfigured   = "guard_misconfigured"
)

// AllCodes lists every failure code of the plan.
var AllCodes = []string{
	CodeAckMissing, CodeAckInvalid, CodeAckWrongDoc, CodeAckStale,
	CodeSupersedePending, CodeSupersedeRejected, CodeSupersedeUnrelated, CodeSupersedeClass,
	CodeInvalid, CodeUnavailable, CodeBindingStale, CodeRebindDropsRows, CodeDocInUse,
	CodeBindingCardOnly, CodeRetireUnknownRow, CodeRetireRowsAppendOnly, CodeGuardMisconfigured,
}

// Registry row states.
const (
	StateActive     = "active"
	StateSuperseded = "superseded"
	StateRetired    = "retired"
)

var transitions = map[[2]string]bool{
	{StateActive, StateSuperseded}:  true,
	{StateActive, StateRetired}:     true,
	{StateSuperseded, StateRetired}: true,
}

// CanTransition reports whether the registry allows from → to. There is no
// edge back to active and none out of retired.
func CanTransition(from, to string) bool { return transitions[[2]string{from, to}] }

// RegisteredRow is one row of the project's registry (decision_ledger_row).
type RegisteredRow struct {
	ID, DocID, Date, Class, Statement, Source string
	State                                     string
	SupersededByDecisionID                    string
	AdmittedRevision                          int
	AdmittedByType, AdmittedByID              string
}

// RowRef is a registered row as a refusal quotes it.
type RowRef struct {
	ID, Date, Statement, Source, DocID string
	AdmittedRevision                   int
	AdmittedByType, AdmittedByID       string
}

// Refusal is a refusal with a stable code and the rows it quotes.
type Refusal struct {
	Code, Message string
	Rows          []RowRef
}

func (r *Refusal) Error() string { return r.Code + ": " + r.Message }

// Status is the HTTP status of a refusal: 503 when the guard cannot decide,
// 403 for a settings write that must go through a card, else 409.
func Status(code string) int {
	switch code {
	case CodeUnavailable, CodeGuardMisconfigured:
		return 503
	case CodeBindingCardOnly:
		return 403
	}
	return 409
}

// Unavailable is the refusal for a deleted or unreadable ledger doc.
func Unavailable(msg string) *Refusal { return &Refusal{Code: CodeUnavailable, Message: msg} }

// Misconfigured is the refusal for a setting the guard cannot read.
func Misconfigured(msg string) *Refusal { return &Refusal{Code: CodeGuardMisconfigured, Message: msg} }

func refuse(code string, rows []RowRef, format string, args ...any) *Refusal {
	return &Refusal{Code: code, Message: fmt.Sprintf(format, args...), Rows: rows}
}

func quote(r RegisteredRow, max int) RowRef {
	s := r.Statement
	if max > 0 {
		if rs := []rune(s); len(rs) > max {
			s = string(rs[:max])
		}
	}
	return RowRef{ID: r.ID, Date: r.Date, Statement: s, Source: r.Source, DocID: r.DocID,
		AdmittedRevision: r.AdmittedRevision, AdmittedByType: r.AdmittedByType, AdmittedByID: r.AdmittedByID}
}

func sortedByID(rows []RegisteredRow) []RegisteredRow {
	out := append([]RegisteredRow(nil), rows...)
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// activeRefs lists every active row, statements cut to 200 characters (the refusal body).
func activeRefs(registry []RegisteredRow) []RowRef {
	var out []RowRef
	for _, r := range sortedByID(registry) {
		if r.State == StateActive {
			out = append(out, quote(r, 200))
		}
	}
	return out
}

func ids(rows []RowRef) string {
	s := make([]string, len(rows))
	for i, r := range rows {
		s[i] = r.ID
	}
	return strings.Join(s, ", ")
}
