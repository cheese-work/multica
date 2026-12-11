package ledgerguard

import (
	"bytes"
	"encoding/json"
	"io"
	"regexp"
	"sort"
	"strings"
)

var (
	supersedesPos = regexp.MustCompile(`(?i)^supersedes:([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})$`)
)

// ValidateAck checks the typed acknowledgement
// {"doc":"<uuid>","revision":<n>,"rows":{"D-X-1":"keeps","D-X-4":"supersedes:<decision uuid>"}}
// against the bound doc and the registry. Every active row needs a position.
// It returns the supersession claims for CheckSupersession.
// The revision is informational: staleness is a missing row position.
func ValidateAck(raw, boundDocID string, registry []RegisteredRow) ([]Supersession, *Refusal) {
	active := activeRefs(registry)
	if strings.TrimSpace(raw) == "" {
		if len(active) == 0 {
			return nil, nil
		}
		return nil, refuse(CodeAckMissing, active, "the ledger has active decisions (%s); state a position for each in the ledger ack", ids(active))
	}
	var in struct {
		Doc      string            `json:"doc"`
		Revision int               `json:"revision"`
		Rows     map[string]string `json:"rows"`
	}
	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return nil, refuse(CodeAckInvalid, active, "the ledger ack is not valid JSON of the expected shape: %v", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, refuse(CodeAckInvalid, active, "the ledger ack has content after the JSON object")
	}
	for id, pos := range in.Rows {
		if pos != "keeps" && !supersedesPos.MatchString(pos) {
			return nil, refuse(CodeAckInvalid, active, "unknown position %q for %s: use keeps or supersedes:<decision uuid>", pos, id)
		}
	}
	if in.Doc != boundDocID {
		return nil, refuse(CodeAckWrongDoc, active, "the ledger ack names doc %q, the bound ledger doc is %q", in.Doc, boundDocID)
	}
	var claims []Supersession
	for _, r := range sortedByID(registry) {
		if r.State != StateActive {
			continue
		}
		pos, ok := in.Rows[r.ID]
		if !ok {
			return nil, refuse(CodeAckStale, active, "the ledger ack has no position for %s", r.ID)
		}
		if m := supersedesPos.FindStringSubmatch(pos); m != nil {
			claims = append(claims, Supersession{RowID: r.ID, DecisionID: strings.ToLower(m[1])})
		}
	}
	sort.Slice(claims, func(i, j int) bool { return claims[i].RowID < claims[j].RowID })
	return claims, nil
}

// Decision is the part of a decision record the supersession check reads.
type Decision struct {
	ID, WorkspaceID, ProjectID, Status, Class string
	// AnsweredEffect is the ledger_effect of the answered option.
	AnsweredEffect string
	// Supersedes is the ask field ledger_supersedes.
	Supersedes []string
}

// CheckSupersession accepts a supersession only for an answered decision of the
// same workspace and project that names the row, is not class reversible and
// whose answered option carries ledger_effect: supersede. d is nil when not found.
func CheckSupersession(s Supersession, row RegisteredRow, workspaceID, projectID string, d *Decision) *Refusal {
	rows := []RowRef{quote(row, 200)}
	named := false
	if d != nil {
		for _, id := range d.Supersedes {
			named = named || id == s.RowID
		}
	}
	switch {
	case d == nil || !strings.EqualFold(d.ID, s.DecisionID) || d.WorkspaceID != workspaceID || d.ProjectID != projectID || !named:
		return refuse(CodeSupersedeUnrelated, rows, "decision %s is not a decision of this project that names %s", s.DecisionID, s.RowID)
	case d.Status == "open":
		return refuse(CodeSupersedePending, rows, "decision %s is still open, so %s is not superseded", s.DecisionID, s.RowID)
	case d.Status != "answered":
		return refuse(CodeSupersedeRejected, rows, "decision %s is %s, so %s is not superseded", s.DecisionID, d.Status, s.RowID)
	case d.Class == "reversible":
		return refuse(CodeSupersedeClass, rows, "decision %s has class reversible; replacing %s needs a product_direction decision", s.DecisionID, s.RowID)
	case d.AnsweredEffect != "supersede":
		return refuse(CodeSupersedeRejected, rows, "the answered option of decision %s does not carry ledger_effect supersede", s.DecisionID)
	}
	return nil
}

// CheckAskSupersede refuses an ask that carries ledger_supersedes with class
// reversible: a routed ask leaves no decision record a later check can read.
func CheckAskSupersede(class string, supersedes []string) *Refusal {
	if class == "reversible" && len(supersedes) > 0 {
		return refuse(CodeSupersedeClass, nil, "an ask with ledger_supersedes must not have class reversible")
	}
	return nil
}
