package ledgerguard

import (
	"regexp"
	"strings"
)

// Row is one row line of a ledger doc.
type Row struct {
	ID, Date, Class, Statement, Source, State string
	// Malformed is a row line without exactly 6 cells. Its Class is "malformed"
	// and its Statement is the exact line, so it is protected like any row.
	Malformed bool
	Line      string
}

var (
	rowID     = regexp.MustCompile(`^D-[A-Z0-9]+-[0-9]+$`)
	supersede = regexp.MustCompile(`(?i)^superseded by ([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})$`)
)

// cells splits a table line on unescaped pipes; `\|` stays inside its cell.
func cells(line string) []string {
	s := strings.TrimPrefix(line, "|")
	if strings.HasSuffix(s, "|") && !strings.HasSuffix(s, `\|`) {
		s = s[:len(s)-1]
	}
	var out []string
	var cur strings.Builder
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] == '\\' && i+1 < len(s) && s[i+1] == '|':
			cur.WriteString(`\|`)
			i++
		case s[i] == '|':
			out = append(out, strings.TrimSpace(cur.String()))
			cur.Reset()
		default:
			cur.WriteByte(s[i])
		}
	}
	return append(out, strings.TrimSpace(cur.String()))
}

// ParseRows returns the row lines of a ledger doc in document order. A row line
// is any line whose first table cell is D-<PROJ>-<n>; text outside row lines is free.
func ParseRows(content string) []Row {
	var rows []Row
	for _, l := range strings.Split(content, "\n") {
		l = strings.TrimSpace(l)
		c := cells(l)
		if !rowID.MatchString(c[0]) {
			continue
		}
		if len(c) != 6 {
			rows = append(rows, Row{ID: c[0], Class: "malformed", Statement: l, Malformed: true, Line: l})
			continue
		}
		rows = append(rows, Row{ID: c[0], Date: c[1], Class: c[2], Statement: c[3], Source: c[4], State: c[5], Line: l})
	}
	return rows
}

// Capture is one stored revision of a registered ledger doc.
type Capture struct {
	DocID, Content, AuthorType, AuthorID string
	Revision                             int
}

// ProcessCaptures returns the rows the captures add to the registry. Captures
// come in drain order (per doc by revision). A row ID is registered once, from
// the first capture that holds it, so add→delete and add→reword keep the first text.
func ProcessCaptures(registry []RegisteredRow, captures []Capture) []RegisteredRow {
	seen := make(map[string]bool, len(registry))
	for _, r := range registry {
		seen[r.ID] = true
	}
	var added []RegisteredRow
	for _, c := range captures {
		for _, r := range ParseRows(c.Content) {
			if seen[r.ID] {
				continue
			}
			seen[r.ID] = true
			added = append(added, RegisteredRow{
				ID: r.ID, DocID: c.DocID, Date: r.Date, Class: r.Class, Statement: r.Statement, Source: r.Source,
				State: StateActive, AdmittedRevision: c.Revision, AdmittedByType: c.AuthorType, AdmittedByID: c.AuthorID,
			})
		}
	}
	return added
}

// Supersession is a request to mark a row superseded by a decision; the caller
// runs CheckSupersession on it before MarkLedgerRowSuperseded.
type Supersession struct{ RowID, DecisionID string }

// CheckInvariant compares the registry with the parsed current revision of the
// bound doc. Every non-retired, non-exempt row must be present with the same
// statement; an active row may say `superseded by <uuid>` (returned for the
// supersession check); a superseded row must keep its decision.
func CheckInvariant(registry []RegisteredRow, current []Row, exempt []string) ([]Supersession, *Refusal) {
	first := map[string]Row{}
	for _, r := range current {
		if _, ok := first[r.ID]; !ok {
			first[r.ID] = r
		}
	}
	skip := map[string]bool{}
	for _, id := range exempt {
		skip[id] = true
	}
	var bad []RowRef
	var sups []Supersession
	for _, r := range sortedByID(registry) {
		if r.State == StateRetired || skip[r.ID] {
			continue
		}
		d, ok := first[r.ID]
		if !ok || d.Statement != r.Statement {
			bad = append(bad, quote(r, 0))
			continue
		}
		if d.Malformed {
			continue
		}
		m := supersede.FindStringSubmatch(d.State)
		switch {
		case r.State == StateSuperseded:
			if len(m) != 2 || !strings.EqualFold(m[1], r.SupersededByDecisionID) {
				bad = append(bad, quote(r, 0))
			}
		case d.State == StateActive:
		case m != nil:
			sups = append(sups, Supersession{RowID: r.ID, DecisionID: strings.ToLower(m[1])})
		default:
			bad = append(bad, quote(r, 0))
		}
	}
	if len(bad) > 0 {
		return nil, refuse(CodeInvalid, bad, "registered rows are missing or changed in the ledger doc: %s; put the exact registered text back or retire the row with a passkey card", ids(bad))
	}
	return sups, nil
}

// CheckCarry is the rebind carry check: the invariant on the new doc's approved
// revision over every registered row of the project, rows in retire exempt.
func CheckCarry(registry []RegisteredRow, newDoc []Row, retire []string) *Refusal {
	_, r := CheckInvariant(registry, newDoc, retire)
	if r == nil {
		return nil
	}
	return refuse(CodeRebindDropsRows, r.Rows, "the new doc drops or changes registered rows: %s; copy the exact text into the new doc or name them in retire_rows", ids(r.Rows))
}
