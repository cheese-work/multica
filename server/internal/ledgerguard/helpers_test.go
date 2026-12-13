package ledgerguard

import (
	"fmt"
	"strings"
	"testing"
)

const dec1 = "6e090755-da6c-4eea-b422-4a26f911c5e2"
const dec2 = "e2d27707-306d-4eb3-9707-65e9aa32f061"

// reg builds an active registry row admitted at revision 3 by member u1.
func reg(id, stmt string) RegisteredRow {
	return RegisteredRow{
		ID: id, DocID: "docA", Date: "2026-12-02", Class: "architecture",
		Statement: stmt, Source: "c1", State: StateActive,
		AdmittedRevision: 3, AdmittedByType: "member", AdmittedByID: "u1",
	}
}

// line builds one ledger table line.
func line(id, stmt, state string) string {
	return fmt.Sprintf("| %s | 2026-12-02 | architecture | %s | c1 | %s |", id, stmt, state)
}

func doc(lines ...string) []Row {
	head := "# Ledger\n\n| ID | Date | Class | Statement | Source | State |\n|---|---|---|---|---|---|\n"
	return ParseRows(head + strings.Join(lines, "\n") + "\n")
}

func wantCode(t *testing.T, r *Refusal, code string) {
	t.Helper()
	if code == "" {
		if r != nil {
			t.Fatalf("want pass, got %v", r)
		}
		return
	}
	if r == nil || r.Code != code {
		t.Fatalf("want code %s, got %v", code, r)
	}
}

func rowIDs(r *Refusal) []string {
	var ids []string
	for _, x := range r.Rows {
		ids = append(ids, x.ID)
	}
	return ids
}
