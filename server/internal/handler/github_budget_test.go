package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/ghbudget"
	"github.com/multica-ai/multica/server/internal/testutil"
)

// CHE-12696: the broker reaches the shared GitHub API budget over four daemon
// endpoints. These tests need Postgres.

type budgetFetcher struct{ snap ghbudget.Snapshot }

func (f *budgetFetcher) RateLimit(context.Context, int64) (ghbudget.Snapshot, error) {
	return f.snap, nil
}

var budgetInstSeq atomic.Int64

type budgetFixture struct {
	t       *testing.T
	taskID  string
	inst    int64 // an installation of the task's workspace
	foreign int64 // an installation bound to no workspace
	fetch   *budgetFetcher
}

func newBudgetFixture(t *testing.T) *budgetFixture {
	t.Helper()
	if testHandler == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	base := time.Now().UnixNano()%1_000_000_000*100 + budgetInstSeq.Add(2)
	f := &budgetFixture{t: t, inst: base, foreign: base + 1,
		fetch: &budgetFetcher{snap: ghbudget.Snapshot{Remaining: 5000, ResetAt: time.Now().Add(50 * time.Minute)}}}
	runtimeID := createClaimReclaimRuntime(t, ctx, "Budget runtime")
	agentID, issueID := createClaimReclaimAgentAndIssue(t, ctx, runtimeID, "Budget agent")
	f.taskID = dbfx.Task(t, agentID, testutil.Cols{"status": "running", "runtime_id": runtimeID, "issue_id": issueID, "started_at": testutil.Raw("now()")})
	dbfx.Exec(t, `INSERT INTO github_installation (workspace_id, installation_id, account_login, account_type) VALUES ($1, $2, 'che12696', 'User')`, testWorkspaceID, f.inst)
	previous := testHandler.ghBudget
	testHandler.ghBudget = ghbudget.New(testPool, f.fetch)
	t.Cleanup(func() {
		testHandler.ghBudget = previous
		for _, inst := range []int64{f.inst, f.foreign} {
			testPool.Exec(ctx, `DELETE FROM gh_budget_reservation WHERE installation_id=$1`, inst)
			testPool.Exec(ctx, `DELETE FROM gh_installation_budget WHERE installation_id=$1`, inst)
		}
		testPool.Exec(ctx, `DELETE FROM github_installation WHERE installation_id=$1`, f.inst)
	})
	return f
}

func (f *budgetFixture) path(rest string) string {
	return "/api/daemon/tasks/" + f.taskID + "/github-budget/reservations" + rest
}

func (f *budgetFixture) reserve(body any) *testutil.Response {
	req := withURLParam(newOwnerDaemonRequest("POST", f.path(""), body), "taskId", f.taskID)
	return testutil.Call(f.t, testHandler.ReserveTaskGitHubBudget, req)
}

func (f *budgetFixture) act(h http.HandlerFunc, verb, id string, body any) *testutil.Response {
	req := withURLParams(newOwnerDaemonRequest("POST", f.path("/"+id+"/"+verb), body), "taskId", f.taskID, "reservationId", id)
	return testutil.Call(f.t, h, req)
}

func (f *budgetFixture) mustReserve(cost int) string {
	f.t.Helper()
	var out struct {
		ReservationID string `json:"reservation_id"`
		Cost          int    `json:"cost"`
	}
	f.reserve(map[string]any{"installation_id": f.inst, "cost": cost}).Want(http.StatusOK).JSON(&out)
	if out.ReservationID == "" || out.Cost != cost {
		f.t.Fatalf("reserve answered %+v", out)
	}
	return out.ReservationID
}

func (f *budgetFixture) rows(inst int64) int {
	return countRows(f.t, `SELECT count(*) FROM gh_budget_reservation WHERE installation_id=$1`, inst)
}

func TestBudgetReserveSucceedsAndRefusesBadInput(t *testing.T) {
	f := newBudgetFixture(t)
	id := f.mustReserve(5)
	if f.rows(f.inst) != 1 {
		t.Fatalf("reservation rows = %d, want 1 for %s", f.rows(f.inst), id)
	}
	f.reserve(map[string]any{"installation_id": f.inst, "cost": 0}).Want(http.StatusBadRequest)
	f.reserve(map[string]any{"installation_id": f.inst, "cost": 101}).Want(http.StatusBadRequest)
	f.reserve(map[string]any{"cost": 5}).Want(http.StatusBadRequest)
	// An installation of no workspace of this task is refused before the ledger is touched.
	f.reserve(map[string]any{"installation_id": f.foreign, "cost": 5}).Want(http.StatusForbidden)
	if f.rows(f.foreign) != 0 {
		t.Fatal("a refused installation must leave no reservation")
	}
}

// CHE-12698: the daemon names the installation by the repository owner.
func TestBudgetReserveByAccountLogin(t *testing.T) {
	f := newBudgetFixture(t)
	var out struct {
		ReservationID  string `json:"reservation_id"`
		InstallationID int64  `json:"installation_id"`
	}
	f.reserve(map[string]any{"account_login": "CHE12696", "cost": 5}).Want(http.StatusOK).JSON(&out) // case-insensitive
	if out.ReservationID == "" || out.InstallationID != f.inst || f.rows(f.inst) != 1 {
		t.Fatalf("reserve by account answered %+v (rows %d), want a reservation on %d", out, f.rows(f.inst), f.inst)
	}
	// An account with no installation in this workspace is refused, and so is a blank one.
	f.reserve(map[string]any{"account_login": "someone-else", "cost": 5}).Want(http.StatusForbidden)
	f.reserve(map[string]any{"account_login": "  ", "cost": 5}).Want(http.StatusBadRequest)
	if f.rows(f.inst) != 1 {
		t.Fatalf("rows = %d, want only the first reservation", f.rows(f.inst))
	}
}

func TestBudgetReserveBelowFloorAnswers429WithDueAt(t *testing.T) {
	f := newBudgetFixture(t)
	f.fetch.snap = ghbudget.Snapshot{Remaining: ghbudget.Floor, ResetAt: time.Now().Add(20 * time.Minute)}
	resp := f.reserve(map[string]any{"installation_id": f.inst, "cost": 5}).Want(http.StatusTooManyRequests)
	var out struct {
		Code   string    `json:"code"`
		Reason string    `json:"reason"`
		DueAt  time.Time `json:"due_at"`
	}
	resp.JSON(&out)
	if out.Code != "github_budget_deferred" || out.Reason != string(ghbudget.ReasonBelowFloor) || !out.DueAt.After(time.Now()) {
		t.Fatalf("deferred body = %+v", out)
	}
	if n, err := strconv.Atoi(resp.Header().Get("Retry-After")); err != nil || n < 1 {
		t.Fatalf("Retry-After = %q, want a positive number of seconds", resp.Header().Get("Retry-After"))
	}
	if f.rows(f.inst) != 0 {
		t.Fatal("a deferred reserve must hold nothing")
	}
}

func TestBudgetEndpointsRefuseWhenTheLedgerIsNotConfigured(t *testing.T) {
	f := newBudgetFixture(t)
	testHandler.ghBudget = nil
	f.reserve(map[string]any{"installation_id": f.inst, "cost": 5}).Want(http.StatusForbidden)
	f.act(testHandler.ReleaseTaskGitHubBudget, "release", "00000000-0000-4000-8000-000000000001", nil).Want(http.StatusForbidden)
}

func TestBudgetRecheck(t *testing.T) {
	f := newBudgetFixture(t)
	id := f.mustReserve(5)
	f.act(testHandler.RecheckTaskGitHubBudget, "recheck", id, nil).Want(http.StatusOK)
	f.act(testHandler.RecheckTaskGitHubBudget, "recheck", id, nil).Want(http.StatusOK) // read-only: repeats

	// Unknown, malformed, and another installation's reservation all read as not found.
	f.act(testHandler.RecheckTaskGitHubBudget, "recheck", "00000000-0000-4000-8000-000000000001", nil).Want(http.StatusNotFound)
	f.act(testHandler.RecheckTaskGitHubBudget, "recheck", "not-a-uuid", nil).Want(http.StatusNotFound)
	other := f.foreignReservation(7)
	f.act(testHandler.RecheckTaskGitHubBudget, "recheck", other, nil).Want(http.StatusNotFound)
	if f.rows(f.foreign) != 1 {
		t.Fatal("a refused recheck must not touch the other installation's reservation")
	}

	dbfx.Exec(t, `UPDATE gh_budget_reservation SET expires_at = now() - interval '1 minute' WHERE id=$1::uuid`, id)
	var out struct {
		Code string `json:"code"`
	}
	f.act(testHandler.RecheckTaskGitHubBudget, "recheck", id, nil).Want(http.StatusGone).JSON(&out)
	if out.Code != "github_budget_reservation_expired" {
		t.Fatalf("code = %q", out.Code)
	}
}

// foreignReservation reserves on an installation the task's workspace does not own.
func (f *budgetFixture) foreignReservation(cost int) string {
	f.t.Helper()
	r, err := testHandler.ghBudget.Reserve(context.Background(), f.foreign, cost)
	if err != nil {
		f.t.Fatal(err)
	}
	return r.ID()
}

func TestBudgetCompleteWithHeadersMergesThenRefusesASecondComplete(t *testing.T) {
	f := newBudgetFixture(t)
	id := f.mustReserve(5)
	// Later than the fixture's snapshot reset (+50m): an older window is ignored.
	reset := strconv.FormatInt(time.Now().Add(55*time.Minute).Unix(), 10)
	body := map[string]any{"headers": map[string]string{"x-ratelimit-remaining": "4800", "X-RateLimit-Reset": reset, "Authorization": "ignored"}}
	f.act(testHandler.CompleteTaskGitHubBudget, "complete", id, body).Want(http.StatusOK)
	if f.rows(f.inst) != 0 {
		t.Fatal("complete with headers must delete the reservation")
	}
	var remaining int
	dbfx.QueryRow(t, `SELECT remaining FROM gh_installation_budget WHERE installation_id=$1`, f.inst).Scan(&remaining)
	if remaining > 4800 {
		t.Fatalf("ledger remaining = %d, want at most the observed 4800", remaining)
	}
	f.act(testHandler.CompleteTaskGitHubBudget, "complete", id, body).Want(http.StatusNotFound) // double complete
}

func TestBudgetCompleteWithoutHeadersKeepsTheCostOnceAndRefusesASecondComplete(t *testing.T) {
	f := newBudgetFixture(t)
	id := f.mustReserve(5)
	f.act(testHandler.CompleteTaskGitHubBudget, "complete", id, nil).Want(http.StatusOK)
	if f.rows(f.inst) != 1 {
		t.Fatalf("rows = %d, want the one uncertain cost", f.rows(f.inst))
	}
	f.act(testHandler.CompleteTaskGitHubBudget, "complete", id, map[string]any{"headers": map[string]string{}}).Want(http.StatusNotFound)
	if f.rows(f.inst) != 1 {
		t.Fatalf("rows = %d after a second complete, want still 1 (never counted twice)", f.rows(f.inst))
	}
	var cost int
	dbfx.QueryRow(t, `SELECT sum(cost) FROM gh_budget_reservation WHERE installation_id=$1`, f.inst).Scan(&cost)
	if cost != 5 {
		t.Fatalf("held cost = %d, want 5", cost)
	}
	// A body that is not JSON is a client error, and settles nothing.
	id2 := f.mustReserve(3)
	req := withURLParams(newOwnerDaemonRequest("POST", f.path("/"+id2+"/complete"), "not an object"), "taskId", f.taskID, "reservationId", id2)
	testutil.Call(t, testHandler.CompleteTaskGitHubBudget, req).Want(http.StatusBadRequest)
	f.act(testHandler.RecheckTaskGitHubBudget, "recheck", id2, nil).Want(http.StatusOK)
	f.act(testHandler.CompleteTaskGitHubBudget, "complete", "00000000-0000-4000-8000-000000000001", nil).Want(http.StatusNotFound)
}

func TestBudgetReleaseDeletesOnceAndRefusesTheRest(t *testing.T) {
	f := newBudgetFixture(t)
	id := f.mustReserve(5)
	f.act(testHandler.ReleaseTaskGitHubBudget, "release", id, nil).Want(http.StatusOK)
	if f.rows(f.inst) != 0 {
		t.Fatal("release must delete the reservation")
	}
	f.act(testHandler.ReleaseTaskGitHubBudget, "release", id, nil).Want(http.StatusNotFound) // double release
	f.act(testHandler.ReleaseTaskGitHubBudget, "release", "00000000-0000-4000-8000-000000000001", nil).Want(http.StatusNotFound)
	other := f.foreignReservation(7)
	f.act(testHandler.ReleaseTaskGitHubBudget, "release", other, nil).Want(http.StatusNotFound)
	if f.rows(f.foreign) != 1 {
		t.Fatal("a refused release must not delete the other installation's reservation")
	}
}

// Complete and release race on one id: exactly one answers 200, the other 404,
// and the ledger ends consistent (never a released reservation back as a cost).
func TestBudgetConcurrentCompleteAndReleaseHaveOneWinner(t *testing.T) {
	f := newBudgetFixture(t)
	for round := 0; round < 5; round++ {
		id := f.mustReserve(5)
		verbs := []struct {
			verb string
			h    http.HandlerFunc
		}{
			{"complete", testHandler.CompleteTaskGitHubBudget},
			{"release", testHandler.ReleaseTaskGitHubBudget},
			{"complete", testHandler.CompleteTaskGitHubBudget},
			{"release", testHandler.ReleaseTaskGitHubBudget},
		}
		codes := make([]int, len(verbs))
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i, v := range verbs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				req := withURLParams(newOwnerDaemonRequest("POST", f.path("/"+id+"/"+v.verb), nil), "taskId", f.taskID, "reservationId", id)
				rec := httptest.NewRecorder()
				v.h(rec, req)
				codes[i] = rec.Code
			}()
		}
		close(start)
		wg.Wait()
		ok, notFound := 0, 0
		for _, c := range codes {
			switch c {
			case http.StatusOK:
				ok++
			case http.StatusNotFound:
				notFound++
			}
		}
		if ok != 1 || notFound != len(verbs)-1 {
			t.Fatalf("round %d: codes = %v, want one 200 and the rest 404", round, codes)
		}
		if rows := f.rows(f.inst); rows > 1 {
			t.Fatalf("round %d: %d ledger rows after one settlement, want at most 1", round, rows)
		}
		// Reset: remove what this round left, so each round starts clean.
		dbfx.Exec(t, `DELETE FROM gh_budget_reservation WHERE installation_id=$1`, f.inst)
	}
}
