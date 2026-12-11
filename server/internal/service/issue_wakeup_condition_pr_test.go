package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

// Exercise evaluation and diagnostic persistence even without local PostgreSQL.
// The DB-backed test covers the full registration/dispatch and parent-link path.
type prConditionTx struct {
	pgx.Tx
	issue     pgtype.UUID
	instIDs   []int64
	addresses [][]any
	prs       [][]any
	vcsPRs    [][]any
	workspace pgtype.UUID
	hasVCS    bool
	vcsErr    error
	vcsChecks int
	queryErr  error
	lastError pgtype.Text
	state     string
	next      pgtype.Timestamptz
	writes    int
}

func (tx *prConditionTx) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	if strings.Contains(sql, "UPDATE issue_wakeup_receipt") {
		return &sliceRows{}, nil
	}
	// The canned GitHub rows below describe an issue with no self-hosted VCS
	// pull requests; the VCS aggregation finds nothing to add. The VCS path
	// itself is covered against PostgreSQL by the condition test suite.
	if strings.Contains(sql, "FROM vcs_pull_request") {
		return &sliceRows{rows: tx.vcsPRs}, nil
	}
	if strings.Contains(sql, "SELECT pr.installation_id,pr.repo_owner") {
		return &sliceRows{rows: tx.addresses}, nil
	}
	if strings.Contains(sql, "SELECT DISTINCT pr.installation_id") {
		rows := make([][]any, 0, len(tx.instIDs))
		for _, id := range tx.instIDs {
			rows = append(rows, []any{id})
		}
		return &sliceRows{rows: rows}, nil
	}
	if !strings.Contains(sql, "WHERE ipr.issue_id=$1") || len(args) != 1 || args[0] != tx.issue {
		return nil, fmt.Errorf("unexpected PR scope: %s %v", sql, args)
	}
	return &sliceRows{rows: tx.prs}, tx.queryErr
}

// QueryRow answers the kill-switch read (no repository is halted) and whether
// the workspace has a self-hosted VCS connection.
func (tx *prConditionTx) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	switch {
	case strings.Contains(sql, "github_dispatch_halt"):
		return &sliceRowsOne{sliceRows{rows: [][]any{{false}}}}
	case strings.Contains(sql, "FROM vcs_connection") && len(args) == 1 && args[0] == tx.workspace:
		tx.vcsChecks++
		return prConditionRow{value: tx.hasVCS, err: tx.vcsErr}
	}
	return errRow{fmt.Errorf("unexpected row query: %s %v", sql, args)}
}

type sliceRowsOne struct{ sliceRows }

func (r *sliceRowsOne) Scan(dest ...any) error {
	r.Next()
	return r.sliceRows.Scan(dest...)
}

type prConditionRow struct {
	value bool
	err   error
}

func (r prConditionRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	*dest[0].(*bool) = r.value
	return nil
}
func (tx *prConditionTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	switch {
	case strings.Contains(sql, "NoteWakeupFailure"):
		tx.lastError = args[0].(pgtype.Text)
		tx.writes++
	case strings.Contains(sql, "SetWakeupConditionState"):
		tx.state = args[0].(string)
		tx.next = args[1].(pgtype.Timestamptz)
	case strings.Contains(sql, "LockGitHubDispatchHaltShared"):
	default:
		return pgconn.CommandTag{}, fmt.Errorf("unexpected write: %s", sql)
	}
	return pgconn.NewCommandTag("UPDATE 1"), nil
}

func TestWakeupConditionPREvaluation(t *testing.T) {
	row := func(state, head, checks string) []any {
		return []any{int32(1), state, head, checks, head, "", "p1", "acme", "widget", false, int64(1)}
	}
	// conflictRow describes a PR whose snapshot was fetched for snapshotHead
	// while the PR's current head is "head".
	conflictRow := func(state, snapshotHead, mergeable string) []any {
		return []any{int32(1), state, snapshotHead, "", "head", mergeable, "p1", "acme", "widget", false, int64(1)}
	}
	for _, tc := range []struct {
		name, event string
		available   bool
		prs         [][]any
		wantErr     error
		wantMet     bool
	}{
		{"unconfigured", "checks_finished", false, nil, errPRSnapshotsUnavailable, false},
		{"unlinked", "checks_finished", true, nil, errPRNotLinked, false},
		{"unlinked merged", "merged", false, nil, errPRNotLinked, false},
		{"no snapshot", "checks_finished", true, [][]any{row("open", "", "SUCCESS")}, errPRSnapshotPending, false},
		{"checks verdict for an older head", "checks_finished", true, [][]any{{int32(1), "open", "old", "FAILURE", "head", "MERGEABLE", "p1", "acme", "widget", false, int64(1)}}, errPRSnapshotPending, false},
		{"checks legacy row with empty head_sha", "checks_finished", true, [][]any{{int32(1), "open", "old", "SUCCESS", "", "MERGEABLE", "p1", "acme", "widget", false, int64(1)}}, nil, true},
		{"pending", "checks_finished", true, [][]any{row("open", "head", "PENDING")}, nil, false},
		{"no checks", "checks_finished", true, [][]any{row("open", "head", "")}, nil, false},
		{"success", "checks_finished", true, [][]any{row("open", "head", "SUCCESS")}, nil, true},
		{"draft", "checks_finished", true, [][]any{row("draft", "head", "SUCCESS")}, nil, true},
		{"merged", "checks_finished", true, [][]any{row("merged", "head", "SUCCESS")}, nil, true},
		{"closed", "checks_finished", true, [][]any{row("closed", "head", "SUCCESS")}, nil, false},
		{"closed without snapshot alongside pending open PR", "checks_finished", true, [][]any{row("closed", "", ""), row("open", "head", "PENDING")}, nil, false},
		{"failure", "checks_finished", true, [][]any{row("open", "head", "FAILURE")}, nil, true},
		{"error", "checks_finished", true, [][]any{row("open", "head", "ERROR")}, nil, true},
		{"one matching PR", "checks_finished", true, [][]any{row("open", "", ""), row("open", "head", "SUCCESS")}, nil, true},
		{"merge without snapshots", "merged", false, [][]any{row("merged", "", "")}, nil, true},
		{"open without snapshots", "merged", false, [][]any{row("open", "", "")}, nil, false},
		{"conflicts unconfigured", "conflicts", false, [][]any{conflictRow("open", "head", "CONFLICTING")}, errPRSnapshotsUnavailable, false},
		{"conflicts unlinked", "conflicts", true, nil, errPRNotLinked, false},
		{"conflicts no snapshot", "conflicts", true, [][]any{conflictRow("open", "", "")}, errPRSnapshotPending, false},
		{"conflicts verdict for an older head", "conflicts", true, [][]any{conflictRow("open", "old", "CONFLICTING")}, errPRSnapshotPending, false},
		{"mergeable", "conflicts", true, [][]any{conflictRow("open", "head", "MERGEABLE")}, nil, false},
		{"mergeability unknown", "conflicts", true, [][]any{conflictRow("open", "head", "UNKNOWN")}, nil, false},
		{"conflicting", "conflicts", true, [][]any{conflictRow("open", "head", "CONFLICTING")}, nil, true},
		{"conflicting draft", "conflicts", true, [][]any{conflictRow("draft", "head", "CONFLICTING")}, nil, true},
		{"conflicting but closed", "conflicts", true, [][]any{conflictRow("closed", "head", "CONFLICTING")}, nil, false},
		{"conflicting but merged", "conflicts", true, [][]any{conflictRow("merged", "head", "CONFLICTING")}, nil, false},
		{"one conflicting PR", "conflicts", true, [][]any{conflictRow("open", "old", "MERGEABLE"), conflictRow("open", "head", "CONFLICTING")}, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &IssueWakeupService{Tasks: &TaskService{PRSnapshotsEnabled: tc.available}}
			w := db.IssueWakeup{IssueID: dbid.NewV7(), Condition: condition(t, map[string]any{"type": "pull_request", "event": tc.event})}
			tx := &prConditionTx{issue: w.IssueID, prs: tc.prs}
			met, fingerprint, observed, err := s.evaluateCondition(context.Background(), tx, db.New(tx), w)
			if met != tc.wantMet || !errors.Is(err, tc.wantErr) {
				t.Fatalf("met=%t err=%v; want met=%t err=%v", met, err, tc.wantMet, tc.wantErr)
			}
			if met && (fingerprint == "" || len(observed["pull_requests"].([]map[string]any)) != 1) {
				t.Fatalf("missing terminal PR evidence: fingerprint=%q observed=%v", fingerprint, observed)
			}
		})
	}
}

// Without the snapshot client an unlinked checks rule is blocked by the
// missing client only when no self-hosted VCS PR could be linked instead;
// otherwise the missing link is what to fix. Conflicts need snapshots
// whichever PR is linked, so they keep the snapshot diagnostic.
func TestWakeupConditionPRUnlinkedDiagnostic(t *testing.T) {
	for _, event := range []string{"checks_finished", "conflicts", "merged"} {
		for _, available := range []bool{false, true} {
			for _, hasVCS := range []bool{false, true} {
				// merged needs no snapshots; only checks without the client
				// asks whether a VCS PR could be linked.
				wantErr, wantChecks := errPRNotLinked, 0
				switch {
				case event == "checks_finished" && !available:
					wantChecks = 1
					if !hasVCS {
						wantErr = errPRSnapshotsUnavailable
					}
				case event == "conflicts" && !available:
					wantErr = errPRSnapshotsUnavailable
				}
				t.Run(fmt.Sprintf("%s/snapshots=%t/vcs=%t", event, available, hasVCS), func(t *testing.T) {
					s := &IssueWakeupService{Tasks: &TaskService{PRSnapshotsEnabled: available}}
					w := db.IssueWakeup{IssueID: dbid.NewV7(), WorkspaceID: dbid.NewV7(), Condition: condition(t, map[string]any{"type": "pull_request", "event": event})}
					tx := &prConditionTx{issue: w.IssueID, workspace: w.WorkspaceID, hasVCS: hasVCS}
					met, _, _, err := s.evaluateCondition(context.Background(), tx, db.New(tx), w)
					if met || !errors.Is(err, wantErr) || tx.vcsChecks != wantChecks {
						t.Fatalf("met=%t err=%v connection lookups=%d; want unmet with %v and %d lookups", met, err, tx.vcsChecks, wantErr, wantChecks)
					}
				})
			}
		}
	}
	t.Run("lookup failure", func(t *testing.T) {
		s := &IssueWakeupService{Tasks: &TaskService{}}
		w := db.IssueWakeup{IssueID: dbid.NewV7(), WorkspaceID: dbid.NewV7(), Condition: condition(t, map[string]any{"type": "pull_request", "event": "checks_finished"})}
		lookupErr := errors.New("connection lookup failed")
		tx := &prConditionTx{issue: w.IssueID, workspace: w.WorkspaceID, vcsErr: lookupErr}
		_, _, _, err := s.evaluateCondition(context.Background(), tx, db.New(tx), w)
		if !errors.Is(err, lookupErr) || conditionDiagnostic(err) {
			t.Fatalf("err=%v; want the lookup failure, not a diagnostic", err)
		}
	})
}

func TestConditionNewlyMet(t *testing.T) {
	for _, tc := range []struct {
		previous, current string
		want              bool
	}{
		{"", "pr:a@1:conflicting", true},
		{"pr:a@1:conflicting", "pr:a@1:conflicting", false},
		{"pr:a@1:conflicting,b@1:conflicting", "pr:b@1:conflicting", false},
		{"pr:b@1:conflicting", "pr:a@1:conflicting,b@1:conflicting", true},
		{"pr:a@1:conflicting", "pr:a@2:conflicting", true},
		{"pr:1@h:SUCCESS,2@h:FAILURE", "pr:2@h:FAILURE", false},
		// Number-only keys repeat across repositories; a second one is news.
		{"pr:7", "pr:7,7", true},
		{"pr:7,7", "pr:7", false},
		{"pr:7,7", "pr:7,7", false},
		{"status:todo", "status:in_review", true},
		{"status:in_review", "status:in_review", false},
		{`property:{"a":1,"b":2}`, `property:{"a":1,"b":2}`, false},
		{"children:2", "children:3", true},
	} {
		if got := conditionNewlyMet(tc.previous, tc.current); got != tc.want {
			t.Errorf("conditionNewlyMet(%q, %q) = %t, want %t", tc.previous, tc.current, got, tc.want)
		}
	}
}

func TestWakeupConditionPRConflictsAcrossRecompute(t *testing.T) {
	ctx := context.Background()
	s := &IssueWakeupService{Tasks: &TaskService{PRSnapshotsEnabled: true}}
	w := db.IssueWakeup{ID: dbid.NewV7(), IssueID: dbid.NewV7(), Condition: condition(t, map[string]any{"type": "pull_request", "event": "conflicts"})}
	tx := &prConditionTx{issue: w.IssueID}
	q := db.New(tx)
	snapshot := func(head, mergeable string) [][]any {
		return [][]any{{int32(1), "open", head, "", head, mergeable, "p1", "acme", "widget", false, int64(1)}}
	}
	for _, step := range []struct {
		name, previous string
		prs            [][]any
		wantMet        bool
		wantState      string
	}{
		{"conflict", "", snapshot("a", "CONFLICTING"), true, "pr:p1@a:conflicting"},
		{"recompute on the same head keeps it", "pr:p1@a:conflicting", snapshot("a", "UNKNOWN"), true, "pr:p1@a:conflicting"},
		{"resolved", "pr:p1@a:conflicting", snapshot("a", "MERGEABLE"), false, ""},
		{"recompute after resolving stays resolved", "", snapshot("a", "UNKNOWN"), false, ""},
		{"recompute on a new head starts over", "pr:p1@a:conflicting", snapshot("b", "UNKNOWN"), false, ""},
		{"new head still conflicting", "pr:p1@a:conflicting", snapshot("b", "CONFLICTING"), true, "pr:p1@b:conflicting"},
	} {
		t.Run(step.name, func(t *testing.T) {
			tx.prs = step.prs
			w.ConditionState = step.previous
			met, fingerprint, _, err := s.evaluateCondition(ctx, tx, q, w)
			if err != nil || met != step.wantMet || (met && fingerprint != step.wantState) {
				t.Fatalf("met=%t fingerprint=%q err=%v; want met=%t fingerprint=%q", met, fingerprint, err, step.wantMet, step.wantState)
			}
		})
	}
}

// Checks already finished on a PR's current head must fire a new
// checks_finished rule. Only a result for a replaced head is baselined, even
// when another linked PR has a current result.
func TestBaselineChecksFinishedOnCurrentHead(t *testing.T) {
	current := []any{int32(1), "open", "head", "SUCCESS", "head", "", "p1", "acme", "widget", false, int64(1)}
	replaced := []any{int32(2), "open", "old", "SUCCESS", "head", "", "p2", "acme", "widget", false, int64(1)}
	running := []any{int32(1), "open", "head", "PENDING", "head", "", "p1", "acme", "widget", false, int64(1)}
	for _, tc := range []struct {
		name      string
		rows      [][]any
		wantState string
	}{
		{"finished on current head", [][]any{current}, ""},
		{"finished on replaced head", [][]any{replaced}, ""},
		{"still running", [][]any{running}, ""},
		{"current and replaced PRs", [][]any{current, replaced}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &IssueWakeupService{Tasks: &TaskService{PRSnapshotsEnabled: true}}
			w := db.IssueWakeup{ID: dbid.NewV7(), IssueID: dbid.NewV7(), Condition: condition(t, map[string]any{"type": "pull_request", "event": "checks_finished"})}
			tx := &prConditionTx{issue: w.IssueID, prs: tc.rows}
			if err := s.baselineCondition(context.Background(), tx, db.New(tx), w, time.Now()); err != nil {
				t.Fatal(err)
			}
			if tx.state != tc.wantState {
				t.Fatalf("baseline state=%q, want %q", tx.state, tc.wantState)
			}
		})
	}
}

func TestWakeupConditionPRDiagnosticPolling(t *testing.T) {
	ctx := context.Background()
	s := &IssueWakeupService{Tasks: &TaskService{}}
	w := db.IssueWakeup{ID: dbid.NewV7(), IssueID: dbid.NewV7(), Condition: condition(t, map[string]any{"type": "pull_request", "event": "checks_finished"})}
	tx := &prConditionTx{issue: w.IssueID}
	q := db.New(tx)
	now := time.Now()
	wantUnavailable := conditionDiagnosticPrefix + errPRSnapshotsUnavailable.Error()
	if err := s.baselineCondition(ctx, tx, q, w, now); err != nil || tx.lastError.String != wantUnavailable {
		t.Fatalf("registration must retain diagnostic without rejecting: %v, %+v", err, tx.lastError)
	}
	w.LastError = tx.lastError
	if err := s.baselineCondition(ctx, tx, q, w, now); err != nil || tx.writes != 1 {
		t.Fatalf("unchanged diagnostic must not be rewritten: err=%v writes=%d", err, tx.writes)
	}
	s.Tasks.PRSnapshotsEnabled = true
	for _, step := range []struct {
		prs  [][]any
		want error
	}{
		{nil, errPRNotLinked},
		{[][]any{{int32(1), "open", "", "", "head", "", "p1", "acme", "widget", false, int64(1)}}, errPRSnapshotPending},
		{[][]any{{int32(1), "open", "head", "PENDING", "head", "MERGEABLE", "p1", "acme", "widget", false, int64(1)}}, nil},
	} {
		tx.prs = step.prs
		w.LastError = tx.lastError
		next, _, err := s.pollCondition(ctx, tx, q, w, now)
		if err != nil || !next.Valid || !next.Time.Equal(now.Add(conditionPollInterval)) {
			t.Fatalf("poll must remain scheduled: next=%+v err=%v", next, err)
		}
		if step.want == nil {
			if tx.lastError.Valid {
				t.Fatalf("recovery retained diagnostic: %+v", tx.lastError)
			}
		} else if tx.lastError.String != conditionDiagnosticPrefix+step.want.Error() {
			t.Fatalf("diagnostic=%+v, want %v", tx.lastError, step.want)
		}
	}
	// Real query failures still propagate; they are never treated as unmet facts.
	tx.queryErr = errors.New("database offline")
	if _, _, err := s.pollCondition(ctx, tx, q, w, now); !errors.Is(err, tx.queryErr) {
		t.Fatalf("database error swallowed: %v", err)
	}
}

func TestSaveConditionDiagnosticReplacesEarlierFailures(t *testing.T) {
	ctx := context.Background()
	tx := &prConditionTx{}
	q := db.New(tx)
	realFailure := pgtype.Text{String: "dispatch failed", Valid: true}
	tx.lastError = realFailure
	w := db.IssueWakeup{ID: dbid.NewV7(), LastError: realFailure}

	if err := saveConditionDiagnostic(ctx, q, w, errPRNotLinked); err != nil {
		t.Fatal(err)
	}
	if tx.writes != 1 || tx.lastError.String != conditionDiagnosticPrefix+errPRNotLinked.Error() {
		t.Fatalf("recovered evaluation kept the earlier dispatch failure: writes=%d error=%+v", tx.writes, tx.lastError)
	}
	if err := saveConditionDiagnostic(ctx, q, w, nil); err != nil {
		t.Fatal(err)
	}
	if tx.writes != 2 || tx.lastError.Valid {
		t.Fatalf("recovered evaluation did not clear the earlier dispatch failure: writes=%d error=%+v", tx.writes, tx.lastError)
	}

	w.LastError = pgtype.Text{String: conditionDiagnosticPrefix + errPRNotLinked.Error(), Valid: true}
	if err := saveConditionDiagnostic(ctx, q, w, errPRSnapshotPending); err != nil {
		t.Fatal(err)
	}
	if tx.writes != 3 || tx.lastError.String != conditionDiagnosticPrefix+errPRSnapshotPending.Error() {
		t.Fatalf("owned diagnostic was not updated: writes=%d error=%+v", tx.writes, tx.lastError)
	}
	w.LastError = tx.lastError
	if err := saveConditionDiagnostic(ctx, q, w, nil); err != nil {
		t.Fatal(err)
	}
	if tx.writes != 4 || tx.lastError.Valid {
		t.Fatalf("owned diagnostic was not cleared: writes=%d error=%+v", tx.writes, tx.lastError)
	}
}

func TestWakeupConditionPRSupersededClosedPR(t *testing.T) {
	ctx := context.Background()
	prRow := func(number int32, state, head, checks string, id string) []any {
		return []any{number, state, head, checks, head, "", id, "acme", "widget", false, int64(0)}
	}
	for _, replacementState := range []string{"open", "draft"} {
		t.Run(replacementState, func(t *testing.T) {
			s := &IssueWakeupService{Tasks: &TaskService{PRSnapshotsEnabled: true}}
			w := db.IssueWakeup{
				ID:        dbid.NewV7(),
				IssueID:   dbid.NewV7(),
				Condition: condition(t, map[string]any{"type": "pull_request", "event": "checks_finished"}),
			}
			superseded := prRow(2289, "closed", "f1d84678", "SUCCESS", "p2289")
			tx := &prConditionTx{
				issue: w.IssueID,
				prs:   [][]any{superseded, prRow(2321, replacementState, "55e5f13f", "PENDING", "p2321")},
			}
			q := db.New(tx)
			if err := s.baselineCondition(ctx, tx, q, w, time.Now()); err != nil {
				t.Fatal(err)
			}
			if tx.state != "" || tx.lastError.Valid {
				t.Fatalf("baseline state=%q lastError=%+v; want empty baseline without diagnostic", tx.state, tx.lastError)
			}
			w.ConditionState = tx.state
			met, _, _, err := s.evaluateCondition(ctx, tx, q, w)
			if err != nil || met {
				t.Fatalf("while replacement PR is PENDING: met=%t err=%v; want met=false err=nil", met, err)
			}
			for _, terminal := range []string{"SUCCESS", "FAILURE", "ERROR"} {
				tx.prs = [][]any{superseded, prRow(2321, replacementState, "55e5f13f", terminal, "p2321")}
				met, fingerprint, observed, err := s.evaluateCondition(ctx, tx, q, w)
				wantFP := fmt.Sprintf("pr:2321@55e5f13f:%s", finishedChecksKey(terminal, 0))
				if err != nil || !met || fingerprint != wantFP {
					t.Fatalf("terminal %s: met=%t fingerprint=%q err=%v; want met=true fingerprint=%q", terminal, met, fingerprint, err, wantFP)
				}
				prs, _ := observed["pull_requests"].([]map[string]any)
				if len(prs) != 1 || prs[0]["number"] != int32(2321) || prs[0]["head_sha"] != "55e5f13f" {
					t.Fatalf("terminal %s: observed pull_requests=%v; want only PR 2321", terminal, prs)
				}
			}
		})
	}
}

func TestWakeupConditionPRVCSClosedPRParity(t *testing.T) {
	ctx := context.Background()
	vcsRow := func(id pgtype.UUID, number int32, state, head string, failed, pending, total int64) []any {
		return []any{id, number, "forgejo", state, head, failed, pending, total}
	}
	closedID := dbid.NewV7()
	replacementID := dbid.NewV7()

	t.Run("single closed VCS PR", func(t *testing.T) {
		for _, tc := range []struct {
			name                   string
			failed, pending, total int64
		}{
			{"passed", 0, 0, 1},
			{"failed", 1, 0, 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s := &IssueWakeupService{Tasks: &TaskService{}}
				w := db.IssueWakeup{
					ID:        dbid.NewV7(),
					IssueID:   dbid.NewV7(),
					Condition: condition(t, map[string]any{"type": "pull_request", "event": "checks_finished"}),
				}
				tx := &prConditionTx{
					issue:  w.IssueID,
					vcsPRs: [][]any{vcsRow(closedID, 10, "closed", "h1", tc.failed, tc.pending, tc.total)},
				}
				met, _, _, err := s.evaluateCondition(ctx, tx, db.New(tx), w)
				if err != nil || met {
					t.Fatalf("met=%t err=%v; want met=false err=nil", met, err)
				}
			})
		}
	})

	t.Run("merged VCS PR preserved", func(t *testing.T) {
		s := &IssueWakeupService{Tasks: &TaskService{}}
		w := db.IssueWakeup{
			ID:        dbid.NewV7(),
			IssueID:   dbid.NewV7(),
			Condition: condition(t, map[string]any{"type": "pull_request", "event": "checks_finished"}),
		}
		tx := &prConditionTx{
			issue:  w.IssueID,
			vcsPRs: [][]any{vcsRow(replacementID, 11, "merged", "h2", 0, 0, 1)},
		}
		met, _, _, err := s.evaluateCondition(ctx, tx, db.New(tx), w)
		if err != nil || !met {
			t.Fatalf("met=%t err=%v; want met=true err=nil", met, err)
		}
	})

	for _, replacementState := range []string{"open", "draft"} {
		t.Run("superseded closed alongside "+replacementState, func(t *testing.T) {
			s := &IssueWakeupService{Tasks: &TaskService{}}
			w := db.IssueWakeup{
				ID:        dbid.NewV7(),
				IssueID:   dbid.NewV7(),
				Condition: condition(t, map[string]any{"type": "pull_request", "event": "checks_finished"}),
			}
			superseded := vcsRow(closedID, 10, "closed", "h1", 0, 0, 1)
			tx := &prConditionTx{
				issue:  w.IssueID,
				vcsPRs: [][]any{superseded, vcsRow(replacementID, 11, replacementState, "h2", 0, 1, 1)},
			}
			q := db.New(tx)
			if err := s.baselineCondition(ctx, tx, q, w, time.Now()); err != nil {
				t.Fatal(err)
			}
			if tx.state != "" || tx.lastError.Valid {
				t.Fatalf("baseline state=%q lastError=%+v; want empty baseline", tx.state, tx.lastError)
			}
			w.ConditionState = tx.state
			met, _, _, err := s.evaluateCondition(ctx, tx, q, w)
			if err != nil || met {
				t.Fatalf("while replacement VCS PR is pending: met=%t err=%v; want met=false err=nil", met, err)
			}
			tx.vcsPRs = [][]any{superseded, vcsRow(replacementID, 11, replacementState, "h2", 0, 0, 1)}
			met, _, observed, err := s.evaluateCondition(ctx, tx, q, w)
			if err != nil || !met {
				t.Fatalf("after replacement VCS PR finishes: met=%t err=%v; want met=true err=nil", met, err)
			}
			prs, _ := observed["pull_requests"].([]map[string]any)
			if len(prs) != 1 || prs[0]["number"] != int32(11) || prs[0]["head_sha"] != "h2" {
				t.Fatalf("observed pull_requests=%v; want only VCS PR 11", prs)
			}
		})
	}
}

func TestWakeupConditionPRRateLimitDiagnostic(t *testing.T) {
	ctx := context.Background()
	pausedUntil := time.Date(2026, 12, 8, 0, 36, 1, 0, time.UTC)
	for _, tc := range []struct {
		name string
		prs  [][]any
	}{
		{
			name: "pending rollup on current head while paused (CHE-11689)",
			prs:  [][]any{{int32(1), "open", "h1", "PENDING", "h1", "", "p1", "acme", "widget", false, int64(0)}},
		},
		{
			name: "missing snapshot while paused (CHE-11682)",
			prs:  [][]any{{int32(1), "open", "", "", "h1", "", "p1", "acme", "widget", false, int64(0)}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &IssueWakeupService{Tasks: &TaskService{
				PRSnapshotsEnabled: true,
				PRSnapshotRateLimitUntil: func(installationID int64) (time.Time, bool) {
					if installationID == 42 {
						return pausedUntil, true
					}
					return time.Time{}, false
				},
			}}
			w := db.IssueWakeup{ID: dbid.NewV7(), IssueID: dbid.NewV7(), Condition: condition(t, map[string]any{"type": "pull_request", "event": "checks_finished"})}
			tx := &prConditionTx{issue: w.IssueID, instIDs: []int64{42}, prs: tc.prs}
			q := db.New(tx)
			if err := s.baselineCondition(ctx, tx, q, w, time.Now()); err != nil {
				t.Fatal(err)
			}
			if !tx.lastError.Valid || !strings.Contains(tx.lastError.String, errPRSnapshotRateLimited.Error()) || !strings.Contains(tx.lastError.String, "2026-12-08T00:36:01Z") {
				t.Fatalf("expected rate-limit diagnostic in last_error, got %+v", tx.lastError)
			}
			// Once the snapshot updates to SUCCESS (even while rate limit remains),
			// evaluation succeeds and clears the diagnostic.
			tx.prs = [][]any{{int32(1), "open", "h1", "SUCCESS", "h1", "", "p1", "acme", "widget", false, int64(0)}}
			met, _, _, err := s.evaluateCondition(ctx, tx, q, w)
			if err != nil || !met {
				t.Fatalf("after snapshot refreshes: met=%t err=%v; want met=true err=nil", met, err)
			}
		})
	}
}

// CHE-12368: a PR snapshot that stays unavailable is reconciled by asking the
// refresh pipeline for a priority refresh on each poll for at most five
// minutes, with a diagnostic that says so. After the bound the rule keeps
// polling (the checks-watch sweep still refreshes it) but stops asking.
func TestWakeupConditionPRSnapshotReconcileIsBounded(t *testing.T) {
	ctx := context.Background()
	type call struct {
		installation int64
		owner, repo  string
		number       int32
	}
	var calls []call
	s := &IssueWakeupService{Tasks: &TaskService{PRSnapshotsEnabled: true, PRSnapshotReconcile: func(installation int64, owner, repo string, number int32) {
		calls = append(calls, call{installation, owner, repo, number})
	}}}
	w := db.IssueWakeup{ID: dbid.NewV7(), IssueID: dbid.NewV7(), Condition: condition(t, map[string]any{"type": "pull_request", "event": "checks_finished"})}
	missing := [][]any{{int32(7), "open", "", "", "head", "", "p7", "acme", "widget", false, int64(0)}}
	tx := &prConditionTx{issue: w.IssueID, prs: missing, addresses: [][]any{{int64(42), "acme", "widget", int32(7)}}}
	q := db.New(tx)
	t0 := time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC)
	poll := func(at time.Time) {
		t.Helper()
		w.LastError = tx.lastError
		w.NextFireAt = pgtype.Timestamptz{}
		if _, _, err := s.pollCondition(ctx, tx, q, w, at); err != nil {
			t.Fatal(err)
		}
	}

	poll(t0)
	first := tx.lastError.String
	for _, want := range []string{errPRSnapshotPending.Error(), "refresh requested", "unresolved since 2026-12-11T01:00:00Z", "5m"} {
		if !strings.Contains(first, want) {
			t.Fatalf("diagnostic %q lacks %q", first, want)
		}
	}
	if len(calls) != 1 || calls[0] != (call{42, "acme", "widget", 7}) {
		t.Fatalf("first poll reconcile calls = %+v", calls)
	}

	// Inside the window each poll asks again and the unchanged diagnostic is not rewritten.
	writes := tx.writes
	poll(t0.Add(2 * time.Minute))
	poll(t0.Add(5 * time.Minute))
	if len(calls) != 3 || tx.lastError.String != first || tx.writes != writes {
		t.Fatalf("inside the window: calls=%d rewritten=%t", len(calls), tx.writes != writes || tx.lastError.String != first)
	}

	// Past the bound the requests stop and the diagnostic says why.
	poll(t0.Add(5*time.Minute + time.Second))
	stopped := tx.lastError.String
	if len(calls) != 3 || !strings.Contains(stopped, "reconcile stopped after 5m") || !strings.Contains(stopped, "unresolved since 2026-12-11T01:00:00Z") || !strings.Contains(stopped, errPRSnapshotPending.Error()) {
		t.Fatalf("after the bound: calls=%d diagnostic=%q", len(calls), stopped)
	}
	poll(t0.Add(20 * time.Minute))
	if len(calls) != 3 || tx.lastError.String != stopped {
		t.Fatalf("a stopped reconcile must stay stopped: calls=%d diagnostic=%q", len(calls), tx.lastError.String)
	}

	// A healed snapshot clears the diagnostic; a later gap gets a fresh window.
	tx.prs = [][]any{{int32(7), "open", "head", "PENDING", "head", "MERGEABLE", "p7", "acme", "widget", false, int64(1)}}
	poll(t0.Add(21 * time.Minute))
	if tx.lastError.Valid {
		t.Fatalf("recovery kept the diagnostic: %+v", tx.lastError)
	}
	tx.prs = missing
	poll(t0.Add(30 * time.Minute))
	if len(calls) != 4 || !strings.Contains(tx.lastError.String, "unresolved since 2026-12-11T01:30:00Z") {
		t.Fatalf("new gap: calls=%d diagnostic=%q", len(calls), tx.lastError.String)
	}
}

// Without a refresh pipeline there is nothing to reconcile: the diagnostic is
// the plain one and no query for PR addresses runs.
func TestWakeupConditionPRSnapshotReconcileNeedsPipeline(t *testing.T) {
	ctx := context.Background()
	s := &IssueWakeupService{Tasks: &TaskService{PRSnapshotsEnabled: true}}
	w := db.IssueWakeup{ID: dbid.NewV7(), IssueID: dbid.NewV7(), Condition: condition(t, map[string]any{"type": "pull_request", "event": "checks_finished"})}
	tx := &prConditionTx{issue: w.IssueID, prs: [][]any{{int32(7), "open", "", "", "head", "", "p7", "acme", "widget", false, int64(0)}}}
	if _, _, err := s.pollCondition(ctx, tx, db.New(tx), w, time.Now()); err != nil {
		t.Fatal(err)
	}
	if tx.lastError.String != conditionDiagnosticPrefix+errPRSnapshotPending.Error() {
		t.Fatalf("diagnostic = %q", tx.lastError.String)
	}
}
