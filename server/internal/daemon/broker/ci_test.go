package broker

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
)

type fakeBudget struct {
	mu        sync.Mutex
	reserved  []int
	deferErr  error
	recheck   error
	completed int
	released  int
	// lastHdr is the header the latest Complete was settled with.
	lastHdr http.Header
}

func (b *fakeBudget) Reserve(_ context.Context, cost int) (CIReservation, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.deferErr != nil {
		return nil, b.deferErr
	}
	b.reserved = append(b.reserved, cost)
	return &fakeReservation{b}, nil
}

type fakeReservation struct{ b *fakeBudget }

func (r *fakeReservation) Recheck(context.Context) error { return r.b.recheck }
func (r *fakeReservation) Complete(_ context.Context, h http.Header) error {
	r.b.mu.Lock()
	defer r.b.mu.Unlock()
	r.b.completed++
	r.b.lastHdr = h
	return nil
}
func (r *fakeReservation) Release(context.Context) error {
	r.b.mu.Lock()
	defer r.b.mu.Unlock()
	r.b.released++
	return nil
}

type fakeReceipts struct {
	mu   sync.Mutex
	got  []CIRerunReceipt
	fail error
}

func (s *fakeReceipts) record(_ context.Context, rc CIRerunReceipt) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail != nil {
		return s.fail
	}
	s.got = append(s.got, rc)
	return nil
}

func (s *fakeReceipts) phases() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, rc := range s.got {
		out = append(out, rc.Phase)
	}
	return out
}

func ciRig(t testing.TB) (*rig, *fakeGitHub, *fakeBudget, *fakeReceipts) {
	t.Helper()
	bud, rec := &fakeBudget{}, &fakeReceipts{}
	r, f, _ := tokenRig(t, func(p *Pin) {
		p.CIRerun = &CIRerunConfig{Budget: bud, Receipt: rec.record}
	})
	return r, f, bud, rec
}

func (r *rig) ciRerun(t testing.TB, body string) (int, string) {
	t.Helper()
	c := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", r.socket)
	}}}
	resp, err := c.Post("http://broker/ci-rerun", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var sb strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := resp.Body.Read(buf)
		sb.Write(buf[:n])
		if err != nil {
			break
		}
	}
	return resp.StatusCode, sb.String()
}

func TestCIRerunReRunsFailedRunOfOwnPR(t *testing.T) {
	t.Parallel()
	r, f, bud, rec := ciRig(t)
	pr := f.addPR(r.branch, 42)
	run := f.addRun(f.headSHA(pr), "failure", 1)
	code, body := r.ciRerun(t, `{}`) // no number: the PR of the task branch
	if code != 200 {
		t.Fatalf("status %d: %s", code, body)
	}
	var res CIRerunResult
	if err := json.Unmarshal([]byte(body), &res); err != nil {
		t.Fatal(err)
	}
	if res.PR != pr.Number || res.HeadSHA != f.headSHA(pr) || len(res.Runs) != 1 || res.Runs[0].RunID != run.ID || res.Runs[0].Attempt != 2 {
		t.Fatalf("result %+v", res)
	}
	if run.Reran != 1 {
		t.Fatalf("rerun-failed-jobs landed %d times, want 1", run.Reran)
	}
	// One-shot token: one repository, actions:write, nothing else writable.
	if len(f.mints) != 1 {
		t.Fatalf("mints %+v", f.mints)
	}
	want := mintReq{RepositoryIDs: []int64{42}, Permissions: map[string]string{"actions": "write", "pull_requests": "read", "metadata": "read"}}
	if !reflect.DeepEqual(f.mints[0], want) {
		t.Fatalf("mint %+v, want %+v", f.mints[0], want)
	}
	if !reflect.DeepEqual(f.revoked, f.minted) || f.liveCount() != 0 {
		t.Fatalf("minted %v revoked %v", f.minted, f.revoked)
	}
	if len(bud.reserved) != 1 || bud.completed != 1 || bud.released != 0 {
		t.Fatalf("budget reserved %v completed %d released %d", bud.reserved, bud.completed, bud.released)
	}
	if got := rec.phases(); !reflect.DeepEqual(got, []string{"started", "completed"}) {
		t.Fatalf("receipt phases %v", got)
	}
	if rc := rec.got[1]; rc.PR != pr.Number || rc.HeadSHA != f.headSHA(pr) || rc.RunID != run.ID || rc.Outcome != "rerun" {
		t.Fatalf("receipt %+v", rc)
	}
}

func TestCIRerunSiblingTaskBranchOfSameIssue(t *testing.T) {
	t.Parallel()
	r, f, _, _ := ciRig(t)
	sibling := strings.TrimSuffix(r.branch, r.branch[strings.LastIndex(r.branch, "-")+1:]) + "othertask"
	if !sameIssueBranch(r.branch, sibling) {
		t.Skipf("rig branch %q has no sibling form", r.branch)
	}
	pr := f.addPR(sibling, 42)
	f.addRun(f.headSHA(pr), "failure", 1)
	if code, body := r.ciRerun(t, `{"pr":1}`); code != 200 {
		t.Fatalf("status %d: %s", code, body)
	}
}

func TestCIRerunRefusals(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		setup func(r *rig, f *fakeGitHub)
		body  string
		code  int
		reply string // substring of the refusal
	}{
		"foreign branch": {func(r *rig, f *fakeGitHub) {
			p := f.addPR("agent/y/other-task", 42)
			f.addRun(f.headSHA(p), "failure", 1)
		}, `{"pr":1}`, 403, "ci_pr_not_owned"},
		"other repository": {func(r *rig, f *fakeGitHub) {
			p := f.addPR(r.branch, 99)
			f.addRun(f.headSHA(p), "failure", 1)
		}, `{"pr":1}`, 403, "ci_pr_not_owned"},
		"closed PR": {func(r *rig, f *fakeGitHub) {
			p := f.addPR(r.branch, 42)
			p.Closed = true
			f.addRun(f.headSHA(p), "failure", 1)
		}, `{"pr":1}`, 403, "ci_pr_not_owned"},
		"no PR for branch": {func(r *rig, f *fakeGitHub) {}, `{}`, 404, "ci_no_pr"},
		"run on stale head": {func(r *rig, f *fakeGitHub) {
			f.addPR(r.branch, 42)
			f.addRun("older-sha", "failure", 1)
		}, `{"pr":1}`, 409, "ci_no_failed_run"},
		"run succeeded": {func(r *rig, f *fakeGitHub) {
			p := f.addPR(r.branch, 42)
			f.addRun(f.headSHA(p), "success", 1)
		}, `{"pr":1}`, 409, "ci_no_failed_run"},
		"run cancelled": {func(r *rig, f *fakeGitHub) {
			p := f.addPR(r.branch, 42)
			f.addRun(f.headSHA(p), "cancelled", 1)
		}, `{"pr":1}`, 409, "ci_no_failed_run"},
		"run still going": {func(r *rig, f *fakeGitHub) {
			p := f.addPR(r.branch, 42)
			f.addRun(f.headSHA(p), "", 1)
		}, `{"pr":1}`, 409, "ci_no_failed_run"},
		"already reran once": {func(r *rig, f *fakeGitHub) {
			p := f.addPR(r.branch, 42)
			f.addRun(f.headSHA(p), "failure", 2)
		}, `{"pr":1}`, 409, "ci_already_reran"},
		"negative number": {func(r *rig, f *fakeGitHub) {}, `{"pr":-1}`, 400, ""},
		"unknown field":   {func(r *rig, f *fakeGitHub) {}, `{"run_id":5}`, 400, ""},
	} {
		t.Run(name, func(t *testing.T) {
			r, f, bud, rec := ciRig(t)
			c.setup(r, f)
			code, body := r.ciRerun(t, c.body)
			if code != c.code || !strings.Contains(body, c.reply) {
				t.Fatalf("status %d (%s), want %d containing %q", code, body, c.code, c.reply)
			}
			if w := f.writeCalls(); len(w) != 0 {
				t.Fatalf("GitHub was written: %v", w)
			}
			if f.liveCount() != 0 {
				t.Fatal("a token outlived a refused operation")
			}
			for _, run := range f.runs {
				if run.Reran != 0 {
					t.Fatalf("run %d was rerun", run.ID)
				}
			}
			if bud.completed+bud.released != len(bud.reserved) {
				t.Fatalf("reservation leaked: reserved %v completed %d released %d", bud.reserved, bud.completed, bud.released)
			}
			for _, ph := range rec.phases() {
				if ph == "started" {
					t.Fatalf("a refused request wrote a started receipt: %v", rec.phases())
				}
			}
		})
	}
}

func TestCIRerunFailsClosedWithoutBudgetOrReceipt(t *testing.T) {
	t.Parallel()
	for name, mut := range map[string]func(*Pin){
		"no config":  func(p *Pin) {},
		"no budget":  func(p *Pin) { p.CIRerun = &CIRerunConfig{Receipt: (&fakeReceipts{}).record} },
		"no receipt": func(p *Pin) { p.CIRerun = &CIRerunConfig{Budget: &fakeBudget{}} },
	} {
		t.Run(name, func(t *testing.T) {
			r, f, _ := tokenRig(t, mut)
			p := f.addPR(r.branch, 42)
			f.addRun(f.headSHA(p), "failure", 1)
			code, body := r.ciRerun(t, `{"pr":1}`)
			if code != http.StatusServiceUnavailable || !strings.Contains(body, "ci_rerun_unavailable") {
				t.Fatalf("status %d (%s)", code, body)
			}
			if len(f.minted) != 0 || len(f.writeCalls()) != 0 {
				t.Fatalf("minted %v wrote %v", f.minted, f.writeCalls())
			}
		})
	}
}

func TestCIRerunBudgetDeferredMintsNothing(t *testing.T) {
	t.Parallel()
	r, f, bud, _ := ciRig(t)
	bud.deferErr = errors.New("below floor")
	p := f.addPR(r.branch, 42)
	f.addRun(f.headSHA(p), "failure", 1)
	code, body := r.ciRerun(t, `{"pr":1}`)
	if code != http.StatusTooManyRequests || !strings.Contains(body, "ci_budget_deferred") {
		t.Fatalf("status %d (%s)", code, body)
	}
	if len(f.minted) != 0 {
		t.Fatalf("minted %v", f.minted)
	}
}

func TestCIRerunBudgetRecheckFailureStopsBeforeWrite(t *testing.T) {
	t.Parallel()
	r, f, bud, rec := ciRig(t)
	bud.recheck = errors.New("budget moved")
	p := f.addPR(r.branch, 42)
	run := f.addRun(f.headSHA(p), "failure", 1)
	code, body := r.ciRerun(t, `{"pr":1}`)
	if code != http.StatusTooManyRequests || !strings.Contains(body, "ci_budget_deferred") {
		t.Fatalf("status %d (%s)", code, body)
	}
	if run.Reran != 0 || len(f.writeCalls()) != 0 {
		t.Fatalf("rerun landed despite failed recheck")
	}
	if bud.completed != 1 { // the GETs went out, so the reservation is settled, not released
		t.Fatalf("completed %d released %d", bud.completed, bud.released)
	}
	if f.liveCount() != 0 || len(rec.got) != 0 {
		t.Fatalf("live %d receipts %v", f.liveCount(), rec.phases())
	}
}

func TestCIRerunNoReceiptNoWrite(t *testing.T) {
	t.Parallel()
	r, f, _, rec := ciRig(t)
	rec.fail = errors.New("disk full")
	p := f.addPR(r.branch, 42)
	run := f.addRun(f.headSHA(p), "failure", 1)
	code, body := r.ciRerun(t, `{"pr":1}`)
	if code != http.StatusServiceUnavailable || !strings.Contains(body, "ci_receipt_unavailable") {
		t.Fatalf("status %d (%s)", code, body)
	}
	if run.Reran != 0 || len(f.writeCalls()) != 0 || f.liveCount() != 0 {
		t.Fatal("the rerun was sent without a durable receipt")
	}
}

func TestCIRerunGitHubRefusalIsReportedAndReceipted(t *testing.T) {
	t.Parallel()
	r, f, bud, rec := ciRig(t)
	f.rerunStatus = http.StatusForbidden
	p := f.addPR(r.branch, 42)
	run := f.addRun(f.headSHA(p), "failure", 1)
	code, body := r.ciRerun(t, `{"pr":1}`)
	if code != http.StatusBadGateway || !strings.Contains(body, "ci_rerun_refused") {
		t.Fatalf("status %d (%s)", code, body)
	}
	if run.Reran != 0 || f.liveCount() != 0 || bud.completed != 1 {
		t.Fatalf("reran %d live %d completed %d", run.Reran, f.liveCount(), bud.completed)
	}
	if got := rec.phases(); !reflect.DeepEqual(got, []string{"started", "refused"}) {
		t.Fatalf("receipt phases %v", got)
	}
}

func TestCIRerunHeadMovedBetweenLookupAndWrite(t *testing.T) {
	t.Parallel()
	r, f, _, _ := ciRig(t)
	p := f.addPR(r.branch, 42)
	p.MoveAfter = 1 // the first GET sees sha-1, every later one sees a newer head
	run := f.addRun(f.headSHA(p), "failure", 1)
	code, body := r.ciRerun(t, `{"pr":1}`)
	if code != http.StatusConflict || !strings.Contains(body, "ci_head_moved") {
		t.Fatalf("status %d (%s)", code, body)
	}
	if run.Reran != 0 || len(f.writeCalls()) != 0 || f.liveCount() != 0 {
		t.Fatal("rerun landed on a head that moved")
	}
}

func TestCIRerunRespectsElevationFence(t *testing.T) {
	t.Parallel()
	bud, rec := &fakeBudget{}, &fakeReceipts{}
	auth := &fakeAuthority{}
	r, f, _ := tokenRig(t, func(p *Pin) {
		p.CIRerun = &CIRerunConfig{Budget: bud, Receipt: rec.record}
		p.Elevation = &Elevation{Authority: auth, Scope: "s"}
	})
	p := f.addPR(r.branch, 42)
	run := f.addRun(f.headSHA(p), "failure", 1)
	if code, body := r.ciRerun(t, `{"pr":1}`); code != 200 {
		t.Fatalf("status %d: %s", code, body)
	}
	if run.Reran != 1 || !reflect.DeepEqual(auth.results(), []string{"completed"}) {
		t.Fatalf("reran %d authority %v", run.Reran, auth.results())
	}
}

// The reservation must cover every request of the default path: the PR list,
// the PR, the run list, the head recheck, and one rerun per run.
func TestCIRerunReservationCoversTheDefaultPath(t *testing.T) {
	t.Parallel()
	r, f, bud, _ := ciRig(t)
	p := f.addPR(r.branch, 42)
	f.addRun(f.headSHA(p), "failure", 1)
	if code, body := r.ciRerun(t, `{}`); code != http.StatusOK {
		t.Fatalf("status %d: %s", code, body)
	}
	calls := len(f.calls)
	if len(bud.reserved) != 1 || bud.reserved[0] < calls-1+ciMaxRuns {
		t.Fatalf("reserved %v for %d requests (1 rerun sent), want the 4 reads plus %d reruns", bud.reserved, calls, ciMaxRuns)
	}
}

// A rerun that got no answer must settle the reservation without the headers of
// an earlier request: the uncertain POST may have spent a call the old count
// does not include.
func TestCIRerunNoAnswerSettlesWithoutOldHeaders(t *testing.T) {
	t.Parallel()
	r, f, bud, rec := ciRig(t)
	f.rerunDrop = true
	p := f.addPR(r.branch, 42)
	f.addRun(f.headSHA(p), "failure", 1)
	code, body := r.ciRerun(t, `{}`)
	if code != http.StatusBadGateway || !strings.Contains(body, "ci_rerun_unknown") {
		t.Fatalf("status %d (%s)", code, body)
	}
	if bud.completed != 1 || bud.lastHdr != nil {
		t.Fatalf("completed %d with header %v, want one settlement with no header", bud.completed, bud.lastHdr)
	}
	if got := rec.phases(); !reflect.DeepEqual(got, []string{"started", "unknown"}) {
		t.Fatalf("receipt phases %v", got)
	}
}

// With an answer, the settlement carries that answer's headers.
func TestCIRerunSettlesWithTheLastAnswerHeaders(t *testing.T) {
	t.Parallel()
	r, f, bud, _ := ciRig(t)
	p := f.addPR(r.branch, 42)
	f.addRun(f.headSHA(p), "failure", 1)
	if code, body := r.ciRerun(t, `{}`); code != http.StatusOK {
		t.Fatalf("status %d: %s", code, body)
	}
	if bud.lastHdr.Get("X-RateLimit-Remaining") != "4000" {
		t.Fatalf("settled with %v, want the last answer's headers", bud.lastHdr)
	}
}
