package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Gate evaluation evidence (CHE-10255, CHE-9779 step 5). The core gate is
// children_done: it denies while the issue's child is open and allows once it is
// done, so each test chooses the core verdict independently of the plugin's.

const coreEvidenceGate = "children_done"

type evidenceFixture struct {
	pluginGuardFixture
}

// newEvidenceCase installs the guard plugin and puts the issue at in_progress on
// a workflow whose in_review step carries the core gate and the plugin gate.
func newEvidenceCase(t *testing.T, installationID int64, coreMode, pluginMode string) evidenceFixture {
	t.Helper()
	withPluginsV1Flag(t, testHandler, true)
	cleanupPluginInstallations(t)
	recorder := installGuardPlugin(t, withLocalPluginSourceIn(t, t.TempDir(), guardMetadataTestManifest))
	if recorder.Code != http.StatusCreated {
		t.Fatalf("install status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	var installed struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &installed); err != nil {
		t.Fatalf("decode installation: %v", err)
	}
	c := newEdgeCase(t, installationID, gateSteps(gate(coreEvidenceGate, coreMode), gate(pluginGateGuard, pluginMode)))
	c.enter(t, "in_progress")
	clean := func() {
		testPool.Exec(context.Background(), `DELETE FROM workflow_gate_evaluation WHERE workspace_id = $1`, testWorkspaceID)
	}
	clean()
	t.Cleanup(clean)
	return evidenceFixture{pluginGuardFixture{edgeCase: c, installationID: installed.ID}}
}

func (f evidenceFixture) childDone(t *testing.T) {
	t.Helper()
	dbfx.Exec(t, `UPDATE issue SET status='done' WHERE id=$1`, f.fx.child.ID)
}

type evidenceRow struct {
	attempt, gate, kind, mode, verdict, reason, outcome, from, to string
	invocation, statusActivity                                    *string
	snapshotRevision, lockedRevision                              int64
}

func evidenceRows(t *testing.T, issueID string) []evidenceRow {
	t.Helper()
	rows, err := testPool.Query(context.Background(), `
		SELECT attempt_id::text, gate, kind, mode, verdict, reason, write_outcome, from_status, to_status,
		       plugin_invocation_id::text, status_activity_id::text, snapshot_revision, locked_revision
		FROM workflow_gate_evaluation WHERE issue_id = $1 ORDER BY created_at, id`, issueID)
	if err != nil {
		t.Fatalf("read evidence: %v", err)
	}
	defer rows.Close()
	var out []evidenceRow
	for rows.Next() {
		var r evidenceRow
		if err := rows.Scan(&r.attempt, &r.gate, &r.kind, &r.mode, &r.verdict, &r.reason, &r.outcome, &r.from, &r.to, &r.invocation, &r.statusActivity, &r.snapshotRevision, &r.lockedRevision); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func wantEvidence(t *testing.T, rows []evidenceRow, core, plugin, outcome string) {
	t.Helper()
	if len(rows) != 2 {
		t.Fatalf("evidence rows = %+v, want one per gate", rows)
	}
	byKind := map[string]evidenceRow{}
	for _, r := range rows {
		byKind[r.kind] = r
	}
	if c := byKind[gateKindCore]; c.gate != coreEvidenceGate || c.verdict != core || c.outcome != outcome {
		t.Fatalf("core row = %+v, want %s %s %s", c, coreEvidenceGate, core, outcome)
	}
	if p := byKind[gateKindPlugin]; p.gate != pluginGateGuard || p.verdict != plugin || p.outcome != outcome {
		t.Fatalf("plugin row = %+v, want %s %s %s", p, pluginGateGuard, plugin, outcome)
	}
	for _, r := range rows {
		if (r.statusActivity != nil) != (outcome == gateOutcomeCommitted) {
			t.Fatalf("row %+v: the status_changed row of the move is named exactly when the write committed", r)
		}
	}
	if rows[0].attempt != rows[1].attempt {
		t.Fatalf("both gates belong to one attempt, got %s and %s", rows[0].attempt, rows[1].attempt)
	}
}

func compareGates(t *testing.T, workflowID string) GateCompareResponse {
	t.Helper()
	q := url.Values{"compare_core": {coreEvidenceGate}, "compare_plugin": {pluginGateGuard}}
	req := withURLParam(newRequest(http.MethodGet, "/api/issue-workflows/"+workflowID+"/gate-evaluations?"+q.Encode(), nil), "id", workflowID)
	var out GateCompareResponse
	testutil.Call(t, testHandler.ListWorkflowGateEvaluations, req).Want(http.StatusOK).JSON(&out)
	return out
}

func testGateDefinition(t *testing.T, workflowID string) *issueworkflow.Definition {
	t.Helper()
	row, err := testHandler.Queries.GetIssueWorkflow(context.Background(), db.GetIssueWorkflowParams{ID: parseUUID(workflowID), WorkspaceID: parseUUID(testWorkspaceID)})
	if err != nil {
		t.Fatal(err)
	}
	def, err := issueworkflow.Decode(row)
	if err != nil {
		t.Fatal(err)
	}
	return &def
}

func wantCompare(t *testing.T, got GateCompareResponse, result string) GateAttemptResponse {
	t.Helper()
	if len(got.Attempts) != 1 || got.Attempts[0].Result != result || got.Summary[result] != 1 {
		t.Fatalf("compare = %+v, want one attempt printing %s", got, result)
	}
	return got.Attempts[0]
}

// The plugin allows and the core gate denies: the write is refused and rolled
// back, and the attempt is still on record as a mismatch.
func TestGateEvaluationPluginAllowCoreDenyPersistsAndMismatches(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	f := newEvidenceCase(t, 1025701, "block", "block")
	stubGuard(t, nil)

	f.move(t).Want(http.StatusConflict)

	wantIssueStatus(t, f.issueID, "in_progress")
	rows := evidenceRows(t, f.issueID)
	wantEvidence(t, rows, gateVerdictDeny, gateVerdictAllow, gateOutcomeRefused)
	for _, r := range rows {
		if r.from != "in_progress" || r.to != "in_review" || r.snapshotRevision == 0 || r.lockedRevision == 0 {
			t.Fatalf("row = %+v, want the move and both revisions", r)
		}
		if r.kind == gateKindCore && r.reason != "a child issue is not done" {
			t.Fatalf("core reason = %q", r.reason)
		}
	}
	got := wantCompare(t, compareGates(t, f.workflowID), compareMismatch)
	if got.Core.Verdict != gateVerdictDeny || got.Plugin.Verdict != gateVerdictAllow || got.WriteOutcome != gateOutcomeRefused {
		t.Fatalf("attempt = %+v", got)
	}
}

// The plugin denies in warn mode and the core gate allows: the move commits
// with a warning, and the attempt is a mismatch the other way round.
func TestGateEvaluationPluginDenyCoreAllowPersistsAndMismatches(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	f := newEvidenceCase(t, 1025702, "block", "warn")
	f.childDone(t)
	stubGuard(t, func(int, service.HookInvocation) service.GuardResult { return denyGuard("no QA line") })

	f.move(t).Want(http.StatusOK)

	wantIssueStatus(t, f.issueID, "in_review")
	rows := evidenceRows(t, f.issueID)
	wantEvidence(t, rows, gateVerdictAllow, gateVerdictDeny, gateOutcomeCommitted)
	for _, r := range rows {
		if r.kind == gateKindPlugin && (r.reason != "no QA line" || r.mode != "warn") {
			t.Fatalf("plugin row = %+v, want the plugin's own reason in warn mode", r)
		}
	}
	got := wantCompare(t, compareGates(t, f.workflowID), compareMismatch)
	if got.Core.Verdict != gateVerdictAllow || got.Plugin.Verdict != gateVerdictDeny || got.WriteOutcome != gateOutcomeCommitted {
		t.Fatalf("attempt = %+v", got)
	}
}

func TestGateEvaluationEqualVerdictsMatch(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	t.Run("both allow", func(t *testing.T) {
		f := newEvidenceCase(t, 1025703, "block", "block")
		f.childDone(t)
		stubGuard(t, nil)
		f.move(t).Want(http.StatusOK)
		wantEvidence(t, evidenceRows(t, f.issueID), gateVerdictAllow, gateVerdictAllow, gateOutcomeCommitted)
		wantCompare(t, compareGates(t, f.workflowID), compareMatch)
	})
	t.Run("both deny", func(t *testing.T) {
		f := newEvidenceCase(t, 1025704, "block", "block")
		stubGuard(t, func(int, service.HookInvocation) service.GuardResult { return denyGuard("no") })
		f.move(t).Want(http.StatusConflict)
		wantEvidence(t, evidenceRows(t, f.issueID), gateVerdictDeny, gateVerdictDeny, gateOutcomeRefused)
		wantCompare(t, compareGates(t, f.workflowID), compareMatch)
	})
}

// A committed move into the step with no evidence row, read from the issue's
// own activity, prints gap.
func TestGateEvaluationCommittedMoveWithoutARowIsAGap(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	f := newEvidenceCase(t, 1025705, "block", "block")
	f.childDone(t)
	stubGuard(t, nil)
	f.move(t).Want(http.StatusOK)
	if got := compareGates(t, f.workflowID); got.Summary[compareGap] != 0 || got.Summary[compareMatch] != 1 {
		t.Fatalf("a recorded move is not a gap: %+v", got)
	}

	dbfx.Exec(t, `DELETE FROM workflow_gate_evaluation WHERE issue_id = $1`, f.issueID)

	got := compareGates(t, f.workflowID)
	gap := wantCompare(t, got, compareGap)
	if gap.IssueID != f.issueID || gap.ToStatus != "in_review" || gap.FromStatus != "in_progress" || gap.AttemptID != "" {
		t.Fatalf("gap = %+v, want the move of the issue", gap)
	}
}

// Two committed moves into the step inside one minute, only one of them with a
// row: the row belongs to its own move, so the other one is still a gap.
func TestGateEvaluationGapIsCorrelatedToItsOwnMove(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	f := newEvidenceCase(t, 1025717, "block", "block")
	f.childDone(t)
	stubGuard(t, nil)
	f.move(t).Want(http.StatusOK)
	putIssue(t, f.issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)
	f.move(t).Want(http.StatusOK)
	var activities []string
	rows, err := testPool.Query(context.Background(),
		`SELECT id::text FROM activity_log WHERE issue_id = $1 AND action = 'status_changed' AND details->>'to' = 'in_review' ORDER BY created_at, id`, f.issueID)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		activities = append(activities, id)
	}
	rows.Close()
	if len(activities) != 2 {
		t.Fatalf("status_changed rows into in_review = %v, want 2", activities)
	}
	evidence := evidenceRows(t, f.issueID)
	if len(evidence) != 4 {
		t.Fatalf("evidence rows = %d, want a pair per move", len(evidence))
	}
	for _, r := range evidence {
		if r.statusActivity == nil || (*r.statusActivity != activities[0] && *r.statusActivity != activities[1]) {
			t.Fatalf("row %+v is not tied to the status_changed row of its move", r)
		}
	}
	if got := compareGates(t, f.workflowID); got.Summary[compareGap] != 0 || got.Summary[compareMatch] != 2 {
		t.Fatalf("both moves are recorded: %+v", got)
	}

	dbfx.Exec(t, `DELETE FROM workflow_gate_evaluation WHERE issue_id = $1 AND status_activity_id = $2`, f.issueID, activities[0])

	got := compareGates(t, f.workflowID)
	if got.Summary[compareGap] != 1 || got.Summary[compareMatch] != 1 {
		t.Fatalf("compare = %+v, want the first move a gap and the second a match", got)
	}
	for _, a := range got.Attempts {
		if a.Result == compareGap && a.StatusActivityID != activities[0] {
			t.Fatalf("gap names %s, want the first move %s", a.StatusActivityID, activities[0])
		}
	}
}

// The attempt a write refused with 409 is recorded stale on every gate.
func TestGateEvaluationStaleAttemptIsRecorded(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	f := newEvidenceCase(t, 1025706, "block", "block")
	f.childDone(t)
	stubGuard(t, func(int, service.HookInvocation) service.GuardResult {
		f.declare(t, "qa_note", "again") // moves the fingerprint on every call
		return allowGuard()
	})

	res := f.move(t)
	res.Want(http.StatusConflict)

	if code, _ := res.Map()["code"].(string); code != "entry_gate_stale" {
		t.Fatalf("code = %q, want entry_gate_stale", code)
	}
	rows := evidenceRows(t, f.issueID)
	wantEvidence(t, rows, gateVerdictStale, gateVerdictStale, gateOutcomeStale)
	wantCompare(t, compareGates(t, f.workflowID), compareStale)
}

// A restart that ends well leaves the evidence of the attempt that counted, once.
func TestGateEvaluationRestartRecordsTheFinalAttemptOnce(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	f := newEvidenceCase(t, 1025707, "block", "block")
	f.childDone(t)
	stubGuard(t, func(n int, _ service.HookInvocation) service.GuardResult {
		if n == 1 {
			f.declare(t, "qa_note", "once")
		}
		return allowGuard()
	})

	f.move(t).Want(http.StatusOK)

	wantEvidence(t, evidenceRows(t, f.issueID), gateVerdictAllow, gateVerdictAllow, gateOutcomeCommitted)
}

// A plugin that could not answer is an error row, whatever on_error then decided.
func TestGateEvaluationPluginFailureIsAnErrorRow(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	f := newEvidenceCase(t, 1025708, "block", "block")
	f.childDone(t)
	stubGuard(t, func(int, service.HookInvocation) service.GuardResult {
		return service.GuardResult{
			Decision: service.GuardDecisionDeny, Reason: "guard plugin unavailable: com.example.guarded",
			Status: "timeout", Source: service.GuardSourceOnError, Error: "deadline exceeded",
		}
	})

	f.move(t).Want(http.StatusConflict)

	wantEvidence(t, evidenceRows(t, f.issueID), gateVerdictAllow, gateVerdictError, gateOutcomeRefused)
	wantCompare(t, compareGates(t, f.workflowID), compareError)
}

// The evidence names the plugin invocation of a call that was made.
func TestGateEvaluationNamesThePluginInvocation(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	f := newEvidenceCase(t, 1025709, "block", "block")
	f.childDone(t)
	invocation := pgtype.UUID{Bytes: [16]byte{7, 7, 7}, Valid: true}
	stubGuard(t, func(int, service.HookInvocation) service.GuardResult {
		return service.GuardResult{Decision: service.GuardDecisionAllow, Status: "ok", Called: true, InvocationID: invocation}
	})

	f.move(t).Want(http.StatusOK)

	for _, r := range evidenceRows(t, f.issueID) {
		if r.kind == gateKindPlugin && (r.invocation == nil || *r.invocation != uuidToString(invocation)) {
			t.Fatalf("plugin row invocation = %v, want %s", r.invocation, uuidToString(invocation))
		}
		if r.kind == gateKindCore && r.invocation != nil {
			t.Fatalf("a core gate has no plugin invocation, got %v", *r.invocation)
		}
	}
}

// A step with no plugin gate in a mode other than off leaves no row.
func TestGateEvaluationStepWithoutPluginGateLeavesNoRow(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	stubGuard(t, nil)
	t.Run("no plugin gate", func(t *testing.T) {
		c := newEdgeCase(t, 1025710, gateSteps(gate(coreEvidenceGate, "block")))
		c.enter(t, "in_progress")
		dbfx.Exec(t, `UPDATE issue SET status='done' WHERE id=$1`, c.fx.child.ID)
		putIssue(t, c.issueID, map[string]any{"status": "in_review"}).Want(http.StatusOK)
		if rows := evidenceRows(t, c.issueID); len(rows) != 0 {
			t.Fatalf("rows = %+v, want none", rows)
		}
	})
	t.Run("plugin gate off", func(t *testing.T) {
		f := newEvidenceCase(t, 1025711, "block", "off")
		f.childDone(t)
		f.move(t).Want(http.StatusOK)
		if rows := evidenceRows(t, f.issueID); len(rows) != 0 {
			t.Fatalf("rows = %+v, want none", rows)
		}
	})
}

// A marker planted in a comment the guard may read appears in no column of any
// evidence row, and the column set is the allowlist.
func TestGateEvaluationHoldsNoPayload(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const marker = "MARKER-7f3a9c-do-not-store"
	f := newEvidenceCase(t, 1025712, "block", "block")
	f.declare(t, "post_close_work", marker)
	dbfx.Comment(t, f.issueID, "QA: https://example.com/"+marker)
	stub := stubGuard(t, func(int, service.HookInvocation) service.GuardResult { return denyGuard("post_close_work is missing") })

	f.move(t).Want(http.StatusConflict)

	snapshot, _ := json.Marshal(stub.snapshot(1))
	if !strings.Contains(string(snapshot), marker) {
		t.Fatalf("the marker never reached the guard snapshot: %s", snapshot)
	}
	var found int
	err := testPool.QueryRow(context.Background(),
		`SELECT count(*) FROM workflow_gate_evaluation e WHERE e.issue_id = $1 AND strpos(e::text, $2) > 0`, f.issueID, marker).Scan(&found)
	if err != nil {
		t.Fatal(err)
	}
	if found != 0 {
		t.Fatalf("%d evidence rows hold the marker", found)
	}

	rows, err := testPool.Query(context.Background(),
		`SELECT column_name FROM information_schema.columns WHERE table_name = 'workflow_gate_evaluation' AND table_schema = current_schema()`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var columns []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			t.Fatal(err)
		}
		columns = append(columns, c)
	}
	sort.Strings(columns)
	want := []string{"attempt_id", "created_at", "from_status", "gate", "id", "issue_id", "kind", "locked_revision", "mode",
		"plugin_invocation_id", "reason", "snapshot_revision", "status_activity_id", "to_status", "verdict", "workflow_id", "workspace_id", "write_outcome"}
	if strings.Join(columns, ",") != strings.Join(want, ",") {
		t.Fatalf("columns = %v, want the allowlist %v", columns, want)
	}
}

// The whole attempt is written, even when the caller has gone: the flush does not
// ride the request's cancellation.
func TestGateEvaluationFlushSurvivesACancelledRequest(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	f := newEvidenceCase(t, 1025713, "block", "block")
	issue, err := testHandler.Queries.GetIssue(context.Background(), parseUUID(f.issueID))
	if err != nil {
		t.Fatal(err)
	}
	def := testGateDefinition(t, f.workflowID)
	step, _ := def.Step("in_review")
	w := &workflowWrite{prev: issue}
	w.recordGateEvidence(issue, def, step, "in_review", nil, false)
	if w.evidence == nil || len(w.evidence.rows) != 2 {
		t.Fatalf("evidence = %+v, want a row per gate", w.evidence)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	testHandler.flushGateEvaluations(ctx, w, nil)

	if rows := evidenceRows(t, f.issueID); len(rows) != 2 {
		t.Fatalf("rows = %+v, want both written", rows)
	}
}

// The batch write has no pre-transaction guard call: the plugin gate answers
// from the hook's on_error policy, and the row says so rather than naming a verdict.
func TestGateEvaluationBatchWriteLeavesEvidence(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	f := newEvidenceCase(t, 1025716, "block", "block")
	f.childDone(t)
	stub := stubGuard(t, nil)

	w := httptest.NewRecorder()
	testHandler.BatchUpdateIssues(w, newRequestAs(testUserID, "POST", "/api/issues/batch-update?workspace_id="+testWorkspaceID, map[string]any{
		"issue_ids": []string{f.issueID}, "updates": map[string]any{"status": "in_review"}}))
	if w.Code != http.StatusOK {
		t.Fatalf("BatchUpdateIssues: %d %s", w.Code, w.Body.String())
	}

	if stub.count() != 0 {
		t.Fatalf("guard calls = %d, want 0: the batch path makes none", stub.count())
	}
	wantIssueStatus(t, f.issueID, "in_progress")
	rows := evidenceRows(t, f.issueID)
	wantEvidence(t, rows, gateVerdictAllow, gateVerdictError, gateOutcomeRefused)
	for _, r := range rows {
		if r.kind == gateKindPlugin && r.reason == "" {
			t.Fatalf("an error row names why: %+v", r)
		}
	}
}

func TestGateWriteOutcome(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{nil, gateOutcomeCommitted},
		{&EntryGateError{Step: "in_review"}, gateOutcomeRefused},
		{errEntryGateStale, gateOutcomeStale},
		{context.DeadlineExceeded, gateOutcomeError},
	} {
		if got := gateWriteOutcome(tc.err); got != tc.want {
			t.Errorf("gateWriteOutcome(%v) = %s, want %s", tc.err, got, tc.want)
		}
	}
}

func TestBoundedReason(t *testing.T) {
	long := strings.Repeat("é", maxGateEvaluationReason+40)
	if got := boundedReason(long); len([]rune(got)) != maxGateEvaluationReason {
		t.Fatalf("reason has %d runes, want %d", len([]rune(got)), maxGateEvaluationReason)
	}
	if got := boundedReason("bad \xff byte"); strings.ContainsRune(got, '�') || !strings.Contains(got, "bad") {
		t.Fatalf("invalid UTF-8 must be dropped, got %q", got)
	}
}

// compare reads only what the evidence says: pure pairing, no database.
func TestCompareGateAttempts(t *testing.T) {
	at := func(n int) pgtype.Timestamptz {
		return pgtype.Timestamptz{Time: time.Date(2026, 12, 1, 0, 0, n, 0, time.UTC), Valid: true}
	}
	id := func(n byte) pgtype.UUID { return pgtype.UUID{Bytes: [16]byte{n}, Valid: true} }
	row := func(attempt byte, kind, gate, verdict string, sec int) db.WorkflowGateEvaluation {
		return db.WorkflowGateEvaluation{
			ID: id(100 + byte(sec)), AttemptID: id(attempt), IssueID: id(9), Kind: kind, Gate: gate, Verdict: verdict,
			WriteOutcome: gateOutcomeCommitted, CreatedAt: at(sec),
		}
	}
	const core, plugin = "qa_proof", "plugin(com.example.qa, qa-proof)"
	rows := []db.WorkflowGateEvaluation{
		row(1, gateKindCore, core, gateVerdictAllow, 1), row(1, gateKindPlugin, "plugin(com.example.qa,qa-proof)", gateVerdictAllow, 1),
		row(2, gateKindCore, core, gateVerdictDeny, 2), row(2, gateKindPlugin, plugin, gateVerdictAllow, 2),
		row(3, gateKindCore, core, gateVerdictAllow, 3), row(3, gateKindPlugin, plugin, gateVerdictDeny, 3),
		row(4, gateKindCore, core, gateVerdictAllow, 4), row(4, gateKindPlugin, plugin, gateVerdictError, 4),
		row(5, gateKindCore, core, gateVerdictStale, 5), row(5, gateKindPlugin, plugin, gateVerdictStale, 5),
		row(6, gateKindCore, core, gateVerdictAllow, 6),
		row(7, gateKindCore, "pr.ready", gateVerdictAllow, 7), // another gate: not part of this comparison
	}

	got := compareGateAttempts(rows, core, plugin)

	var results []string
	for _, a := range got {
		results = append(results, a.Result)
	}
	if want := "match,mismatch,mismatch,error,stale,error"; strings.Join(results, ",") != want {
		t.Fatalf("results = %v, want %s", results, want)
	}
	if got[5].Note == "" || !strings.Contains(got[5].Note, plugin) {
		t.Fatalf("an attempt with a missing side names it, got %q", got[5].Note)
	}
}

func TestGateEvaluationsRead(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	f := newEvidenceCase(t, 1025714, "block", "block")
	stubGuard(t, nil)
	f.move(t).Want(http.StatusConflict)
	read := func(query string, id string) *testutil.Response {
		req := withURLParam(newRequest(http.MethodGet, "/api/issue-workflows/"+id+"/gate-evaluations"+query, nil), "id", id)
		return testutil.Call(t, testHandler.ListWorkflowGateEvaluations, req)
	}

	var out GateEvaluationsResponse
	read("", f.workflowID).Want(http.StatusOK).JSON(&out)
	if len(out.Evaluations) != 2 || out.Truncated || out.WorkflowID != f.workflowID {
		t.Fatalf("read = %+v, want both rows", out)
	}
	var cut GateEvaluationsResponse
	read("?limit=1", f.workflowID).Want(http.StatusOK).JSON(&cut)
	if len(cut.Evaluations) != 1 || !cut.Truncated {
		t.Fatalf("limit read = %+v, want one row and truncated", cut)
	}
	past := time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339)
	older := time.Now().Add(-24 * time.Hour).UTC().Format(time.RFC3339)
	var none GateEvaluationsResponse
	read("?since="+past+"&until="+older, f.workflowID).Want(http.StatusOK).JSON(&none)
	if len(none.Evaluations) != 0 {
		t.Fatalf("window in the past read %+v, want none", none)
	}
	read("?since=yesterday", f.workflowID).Want(http.StatusBadRequest)
	read("?since="+older+"&until="+past, f.workflowID).Want(http.StatusBadRequest)
	read("?limit=0", f.workflowID).Want(http.StatusBadRequest)
	read("?compare_core=qa_proof", f.workflowID).Want(http.StatusBadRequest)
	read("?compare_core=qa_proof&compare_plugin=pr.ready", f.workflowID).Want(http.StatusBadRequest)
	read("?compare_core="+url.QueryEscape(pluginGateGuard)+"&compare_plugin="+url.QueryEscape(pluginGateGuard), f.workflowID).Want(http.StatusBadRequest)
	read("", "00000000-0000-4000-8000-000000000000").Want(http.StatusNotFound)
}

// A refused attempt of an issue in a project the caller cannot see is not shown.
func TestGateEvaluationsHideIssuesOfHiddenProjects(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	f := newEvidenceCase(t, 1025715, "block", "block")
	stubGuard(t, nil)
	f.move(t).Want(http.StatusConflict)
	var projectID string
	if err := testPool.QueryRow(context.Background(), `SELECT project_id::text FROM issue WHERE id = $1`, f.issueID).Scan(&projectID); err != nil {
		t.Fatal(err)
	}
	other := dbfx.User(t, "Evidence Outsider", "evidence-outsider-"+workflowTestSuffix()+"@example.com")
	dbfx.Member(t, testWorkspaceID, other, "member")
	readAsOutsider := func() GateEvaluationsResponse {
		req := withURLParam(newRequestAsUser(other, http.MethodGet, "/api/issue-workflows/"+f.workflowID+"/gate-evaluations", nil), "id", f.workflowID)
		var out GateEvaluationsResponse
		testutil.Call(t, testHandler.ListWorkflowGateEvaluations, req).Want(http.StatusOK).JSON(&out)
		return out
	}
	if out := readAsOutsider(); len(out.Evaluations) != 2 {
		t.Fatalf("a member reads %+v in a workspace project, want both rows", out.Evaluations)
	}
	// A member who is not in a private project does not see its rows.
	dbfx.Exec(t, `UPDATE project SET visibility='private' WHERE id=$1`, projectID)
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `UPDATE project SET visibility='workspace' WHERE id=$1`, projectID)
	})
	out := readAsOutsider()
	if len(out.Evaluations) != 0 {
		t.Fatalf("an outsider read %+v, want none", out.Evaluations)
	}
}
