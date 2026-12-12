package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/testutil"
)

type ciRerunFixture struct {
	daemon  string
	agentID string
	issueID string
	runtime string
}

func newCIRerunFixture(t *testing.T) ciRerunFixture {
	t.Helper()
	if testHandler == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	daemon := "ci-rerun-daemon-" + uuid.NewString()
	runtimeID := dbfx.Runtime(t, "ci-rerun runtime", testutil.Cols{"daemon_id": daemon})
	return ciRerunFixture{
		daemon: daemon, runtime: runtimeID,
		agentID: dbfx.Agent(t, "ci-rerun agent "+uuid.NewString(), runtimeID),
		issueID: dbfx.Issue(t, "ci rerun issue"),
	}
}

func (f ciRerunFixture) task(t *testing.T, status string) string {
	t.Helper()
	return dbfx.Task(t, f.agentID, testutil.Cols{"issue_id": f.issueID, "runtime_id": f.runtime, "status": status})
}

func (f ciRerunFixture) write(t *testing.T, taskID string, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	req := newDaemonTokenRequest("POST", "/api/daemon/tasks/"+taskID+"/ci-rerun-receipts", body, testWorkspaceID, f.daemon)
	req = withURLParam(req, "id", taskID)
	w := httptest.NewRecorder()
	testHandler.WriteCIRerunReceipt(w, req)
	return w
}

func ciReceipt(phase string, runID int64, extra map[string]any) map[string]any {
	b := map[string]any{"phase": phase, "repo": "cheese-work/multica", "pr": 2680, "head_sha": "488d6d2", "run_id": runID, "attempt": 2}
	for k, v := range extra {
		b[k] = v
	}
	return b
}

func (f ciRerunFixture) list(t *testing.T) []CIRerunReceiptResponse {
	t.Helper()
	req := newRequest("GET", "/api/issues/"+f.issueID+"/ci-rerun-receipts", nil)
	req = withURLParam(req, "id", f.issueID)
	w := httptest.NewRecorder()
	testHandler.ListCIRerunReceipts(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("list: %d %s", w.Code, w.Body.String())
	}
	var out struct {
		Receipts []CIRerunReceiptResponse `json:"receipts"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out.Receipts
}

func wantCIReceiptStatus(t *testing.T, w *httptest.ResponseRecorder, want int, code string) {
	t.Helper()
	if w.Code != want || (code != "" && !strings.Contains(w.Body.String(), code)) {
		t.Fatalf("status %d body %s; want %d %q", w.Code, w.Body.String(), want, code)
	}
}

// Each receipt state is stored and read back, and the refusal reason survives.
func TestCIRerunReceiptStates(t *testing.T) {
	f := newCIRerunFixture(t)
	cases := []struct {
		name    string
		runID   int64
		close   map[string]any
		state   string
		outcome string
		reason  string
	}{
		{"completed", 9001, ciReceipt("completed", 9001, map[string]any{"outcome": "rerun"}), "completed", "rerun", ""},
		{"refused", 9002, ciReceipt("refused", 9002, map[string]any{"outcome": "refused", "reason": "GitHub refused the rerun: run is not failed"}), "refused", "refused", "GitHub refused the rerun: run is not failed"},
		{"unknown", 9003, ciReceipt("unknown", 9003, map[string]any{"outcome": "unknown", "reason": "context deadline exceeded"}), "unknown", "unknown", "context deadline exceeded"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			task := f.task(t, "running")
			wantCIReceiptStatus(t, f.write(t, task, ciReceipt("started", c.runID, nil)), http.StatusOK, `"state":"started"`)
			wantCIReceiptStatus(t, f.write(t, task, c.close), http.StatusOK, `"state":"`+c.state+`"`)
			var got *CIRerunReceiptResponse
			for _, r := range f.list(t) {
				if r.RunID == c.runID {
					got = &r
				}
			}
			if got == nil {
				t.Fatalf("receipt for run %d not listed", c.runID)
			}
			if got.State != c.state || got.Outcome != c.outcome || got.Reason != c.reason || got.ClosedAt == nil ||
				got.Repo != "cheese-work/multica" || got.PR != 2680 || got.HeadSHA != "488d6d2" || got.Attempt != 2 ||
				got.TaskID == nil || *got.TaskID != task || got.IssueID != f.issueID {
				t.Fatalf("receipt = %+v", got)
			}
		})
	}
}

func TestCIRerunReceiptStartedIsListedOpen(t *testing.T) {
	f := newCIRerunFixture(t)
	task := f.task(t, "running")
	wantCIReceiptStatus(t, f.write(t, task, ciReceipt("started", 9010, nil)), http.StatusOK, "")
	got := f.list(t)
	if len(got) != 1 || got[0].State != "started" || got[0].ClosedAt != nil || got[0].Outcome != "" {
		t.Fatalf("receipts = %+v", got)
	}
}

// A run attempt is claimed once: the same task asking again, open or closed,
// is refused so the broker never sends a second rerun.
func TestCIRerunReceiptSameTaskClaimsOnce(t *testing.T) {
	f := newCIRerunFixture(t)
	task := f.task(t, "running")
	wantCIReceiptStatus(t, f.write(t, task, ciReceipt("started", 9020, nil)), http.StatusOK, "")
	wantCIReceiptStatus(t, f.write(t, task, ciReceipt("started", 9020, nil)), http.StatusConflict, "receipt_already_claimed")
	closeBody := ciReceipt("refused", 9020, map[string]any{"outcome": "refused", "reason": "nope"})
	wantCIReceiptStatus(t, f.write(t, task, closeBody), http.StatusOK, "")
	wantCIReceiptStatus(t, f.write(t, task, closeBody), http.StatusOK, "") // a repeated close is a no-op
	wantCIReceiptStatus(t, f.write(t, task, ciReceipt("started", 9020, nil)), http.StatusConflict, "receipt_already_claimed")
	if got := f.list(t); len(got) != 1 || got[0].State != "refused" || got[0].Reason != "nope" {
		t.Fatalf("receipts = %+v", got)
	}
}

func TestCIRerunReceiptCloseOnce(t *testing.T) {
	f := newCIRerunFixture(t)
	task := f.task(t, "running")
	wantCIReceiptStatus(t, f.write(t, task, ciReceipt("started", 9030, nil)), http.StatusOK, "")
	wantCIReceiptStatus(t, f.write(t, task, ciReceipt("completed", 9030, map[string]any{"outcome": "rerun"})), http.StatusOK, "")
	wantCIReceiptStatus(t, f.write(t, task, ciReceipt("unknown", 9030, map[string]any{"outcome": "unknown", "reason": "late"})), http.StatusConflict, "receipt_closed")
	if got := f.list(t); got[0].State != "completed" {
		t.Fatalf("receipt state = %s, want completed", got[0].State)
	}
}

func TestCIRerunReceiptCloseNeedsStarted(t *testing.T) {
	f := newCIRerunFixture(t)
	task := f.task(t, "running")
	wantCIReceiptStatus(t, f.write(t, task, ciReceipt("completed", 9040, map[string]any{"outcome": "rerun"})), http.StatusConflict, "receipt_not_started")
}

// A second task cannot take a run attempt the first task holds, and cannot close it.
func TestCIRerunReceiptOneTaskPerRunAttempt(t *testing.T) {
	f := newCIRerunFixture(t)
	first, second := f.task(t, "running"), f.task(t, "running")
	wantCIReceiptStatus(t, f.write(t, first, ciReceipt("started", 9050, nil)), http.StatusOK, "")
	wantCIReceiptStatus(t, f.write(t, second, ciReceipt("started", 9050, nil)), http.StatusConflict, "receipt_already_claimed")
	wantCIReceiptStatus(t, f.write(t, second, ciReceipt("completed", 9050, map[string]any{"outcome": "rerun"})), http.StatusConflict, "receipt_not_started")
	if got := f.list(t); len(got) != 1 || got[0].State != "started" || *got[0].TaskID != first {
		t.Fatalf("receipts = %+v", got)
	}
}

func TestCIRerunReceiptStartNeedsRunningTask(t *testing.T) {
	f := newCIRerunFixture(t)
	task := f.task(t, "queued")
	wantCIReceiptStatus(t, f.write(t, task, ciReceipt("started", 9060, nil)), http.StatusConflict, "task_not_running")
}

func TestCIRerunReceiptRefusesBadInput(t *testing.T) {
	f := newCIRerunFixture(t)
	task := f.task(t, "running")
	for name, body := range map[string]map[string]any{
		"unknown phase":          ciReceipt("finished", 9070, nil),
		"started with outcome":   ciReceipt("started", 9070, map[string]any{"outcome": "rerun"}),
		"completed wrong result": ciReceipt("completed", 9070, map[string]any{"outcome": "refused"}),
		"refused without reason": ciReceipt("refused", 9070, map[string]any{"outcome": "refused"}),
		"no repo":                ciReceipt("started", 9070, map[string]any{"repo": ""}),
		"no head":                ciReceipt("started", 9070, map[string]any{"head_sha": ""}),
		"no pr":                  ciReceipt("started", 9070, map[string]any{"pr": 0}),
		"no run":                 ciReceipt("started", 0, nil),
		"first attempt":          ciReceipt("started", 9070, map[string]any{"attempt": 1}),
	} {
		t.Run(name, func(t *testing.T) {
			wantCIReceiptStatus(t, f.write(t, task, body), http.StatusBadRequest, "invalid_receipt")
		})
	}
	if got := f.list(t); len(got) != 0 {
		t.Fatalf("refused input stored receipts: %+v", got)
	}
}

func TestCIRerunReceiptTruncatesLongReason(t *testing.T) {
	f := newCIRerunFixture(t)
	task := f.task(t, "running")
	wantCIReceiptStatus(t, f.write(t, task, ciReceipt("started", 9080, nil)), http.StatusOK, "")
	wantCIReceiptStatus(t, f.write(t, task, ciReceipt("refused", 9080, map[string]any{"outcome": "refused", "reason": strings.Repeat("x", 5000)})), http.StatusOK, "")
	if got := f.list(t); len(got[0].Reason) != ciRerunMaxReason {
		t.Fatalf("reason length = %d, want %d", len(got[0].Reason), ciRerunMaxReason)
	}
}

// Daemon credential only, and only for a task of the caller's workspace.
func TestCIRerunReceiptNeedsDaemonCredentialAndKnownTask(t *testing.T) {
	f := newCIRerunFixture(t)
	task := f.task(t, "running")

	req := newRequest("POST", "/x", ciReceipt("started", 9090, nil)) // a user credential
	req = withURLParam(req, "id", task)
	w := httptest.NewRecorder()
	testHandler.WriteCIRerunReceipt(w, req)
	wantCIReceiptStatus(t, w, http.StatusForbidden, "daemon_credential_required")

	other := uuid.NewString()
	req = newDaemonTokenRequest("POST", "/x", ciReceipt("started", 9090, nil), testWorkspaceID, f.daemon)
	req = withURLParam(req, "id", other)
	w = httptest.NewRecorder()
	testHandler.WriteCIRerunReceipt(w, req)
	wantCIReceiptStatus(t, w, http.StatusNotFound, "")
	if got := f.list(t); len(got) != 0 {
		t.Fatalf("receipts = %+v", got)
	}
}
