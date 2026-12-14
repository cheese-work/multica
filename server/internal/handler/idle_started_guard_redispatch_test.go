package handler

import "testing"

// redispatchFixture is an idle in_progress issue owned by an agent, with no
// person to wait for, under idle_started_guard {mode: act, action: redispatch,
// after_minutes: 30}.
func newRedispatchFixture(test *testing.T) idleActFixture {
	test.Helper()
	fixture := newIdleActFixture(test, 2)
	idleGuardSetting(test, `{"mode":"act","action":"redispatch","after_minutes":30}`)
	// The base fixture's last comment waits on a person; this one does not.
	dbfx.Exec(test, `UPDATE comment SET content = 'working on it' WHERE issue_id = $1`, fixture.issue)
	return fixture
}

func (fixture idleActFixture) activity(test *testing.T, action string) int {
	test.Helper()
	return dbfx.Count(test, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = $2`, fixture.issue, action)
}

func (fixture idleActFixture) queuedRuns(test *testing.T) int {
	test.Helper()
	return dbfx.Count(test, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND status IN ('queued','dispatched','running')`, fixture.issue)
}

func (fixture idleActFixture) stalledLabel(test *testing.T) bool {
	test.Helper()
	return dbfx.Count(test, `SELECT count(*) FROM issue_to_label il JOIN issue_label l ON l.id = il.label_id WHERE il.issue_id = $1 AND l.name = 'stalled'`, fixture.issue) == 1
}

// makeIdleAgain ages the redispatched run and its record, so the issue is idle
// past the threshold again; hoursAgo says when the redispatch happened.
func (fixture idleActFixture) makeIdleAgain(test *testing.T, hoursAgo float64) {
	test.Helper()
	dbfx.Exec(test, `UPDATE agent_task_queue SET status = 'completed', created_at = now() - make_interval(secs => $2), completed_at = now() - make_interval(secs => $2) WHERE issue_id = $1 AND status IN ('queued','dispatched','running')`, fixture.issue, hoursAgo*3600)
	dbfx.Exec(test, `UPDATE activity_log SET created_at = now() - make_interval(secs => $2) WHERE issue_id = $1 AND action = 'idle_redispatch'`, fixture.issue, hoursAgo*3600)
}

func TestIdleGuardRedispatchFirstHitStartsOneRunAndMovesNothing(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	fixture := newRedispatchFixture(t)
	fixture.sweep(t)
	if got := fixture.status(t); got != "in_progress" {
		t.Fatalf("issue moved to %s; a redispatch leaves the status alone", got)
	}
	if got := fixture.queuedRuns(t); got != 1 {
		t.Fatalf("runs after the first hit = %d, want 1", got)
	}
	if got := fixture.activity(t, "idle_redispatch"); got != 1 {
		t.Fatalf("idle_redispatch records = %d, want 1", got)
	}
	// A second sweep while the run is live starts nothing.
	fixture.sweep(t)
	if got := fixture.queuedRuns(t); got != 1 {
		t.Fatalf("runs after a second sweep = %d, want 1", got)
	}
	if fixture.stalledLabel(t) {
		t.Fatal("stalled after the first hit")
	}
}

func TestIdleGuardRedispatchSecondHitInADayStampsStalledAndStartsNoRun(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	fixture := newRedispatchFixture(t)
	fixture.sweep(t)
	fixture.makeIdleAgain(t, 1)
	fixture.sweep(t)
	if !fixture.stalledLabel(t) {
		t.Fatal("second hit in 24h did not stamp stalled")
	}
	if got := fixture.queuedRuns(t); got != 0 {
		t.Fatalf("runs after the second hit = %d, want 0", got)
	}
	if got := fixture.status(t); got != "in_progress" {
		t.Fatalf("issue moved to %s on the stalled stamp", got)
	}
	// Idempotent: another sweep neither re-stamps nor logs again.
	before := fixture.activity(t, "idle_stalled")
	fixture.sweep(t)
	if after := fixture.activity(t, "idle_stalled"); after != before || before != 1 {
		t.Fatalf("idle_stalled records = %d then %d, want 1 and unchanged", before, after)
	}
}

func TestIdleGuardRedispatchHitAfterADayStartsAgain(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	fixture := newRedispatchFixture(t)
	fixture.sweep(t)
	fixture.makeIdleAgain(t, 25)
	fixture.sweep(t)
	if got := fixture.queuedRuns(t); got != 1 {
		t.Fatalf("runs for a hit more than 24h after the last = %d, want 1", got)
	}
	if fixture.stalledLabel(t) {
		t.Fatal("stalled for a hit more than 24h after the last")
	}
}

func TestIdleGuardRedispatchKeepsTheMoveWhenAPersonIsTheWait(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	fixture := newIdleActFixture(t, 2) // its last comment mentions a member
	idleGuardSetting(t, `{"mode":"act","action":"redispatch","after_minutes":30}`)
	fixture.sweep(t)
	if got := fixture.status(t); got != "blocked" {
		t.Fatalf("status = %s, want blocked: a person is the wait, so the guard moves as before", got)
	}
	// The move's own leader alert may queue a run; the redispatch must not.
	if got := fixture.activity(t, "idle_redispatch"); got != 0 {
		t.Fatalf("idle_redispatch records = %d, want 0", got)
	}
}
