package broker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/guard"
)

func (r *rig) pr(t testing.TB, body string) (int, string) {
	t.Helper()
	c := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", r.socket)
	}}}
	resp, err := c.Post("http://broker/pr", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	buf.ReadFrom(resp.Body)
	return resp.StatusCode, buf.String()
}

func TestPRCreateUsesPinnedHeadAndWritePermission(t *testing.T) {
	t.Parallel()
	r, f, _ := tokenRig(t, nil)
	code, body := r.pr(t, `{"op":"create","title":"T","body":"B","base":"main","draft":true}`)
	if code != 200 {
		t.Fatalf("status %d: %s", code, body)
	}
	var out struct {
		Number int
		URL    string
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil || out.Number != 1 || out.URL == "" {
		t.Fatalf("result %q (%v)", body, err)
	}
	if p := f.prs[1]; p == nil || p.HeadRef != r.branch || p.Base != "main" || p.Title != "T [squash]" || !p.Draft {
		t.Fatalf("created %+v, want head %s", p, r.branch)
	}
	want := mintReq{RepositoryIDs: []int64{42}, Permissions: map[string]string{"contents": "write", "pull_requests": "write"}}
	if len(f.mints) != 1 || !reflect.DeepEqual(f.mints[0], want) {
		t.Fatalf("mint %+v, want %+v", f.mints, want)
	}
	if !reflect.DeepEqual(f.revoked, f.minted) || f.liveCount() != 0 {
		t.Fatalf("minted %v revoked %v", f.minted, f.revoked)
	}
}

func TestPRRefusals(t *testing.T) {
	t.Parallel()
	r, f, _ := tokenRig(t, nil)
	cases := map[string]struct {
		body string
		code int
	}{
		"base not allowed":     {`{"op":"create","title":"T","base":"release"}`, 403},
		"head foreign":         {`{"op":"create","title":"T","base":"main","head":"main"}`, 403},
		"head other branch":    {`{"op":"create","title":"T","base":"main","head":"refs/heads/agent/y/other-task"}`, 403},
		"head on edit":         {`{"op":"edit","number":1,"title":"x","head":"main"}`, 400},
		"repo foreign create":  {`{"op":"create","title":"T","base":"main","repo":"other/repo"}`, 403},
		"repo foreign edit":    {`{"op":"edit","number":1,"title":"x","repo":"other/repo"}`, 403},
		"repo foreign ready":   {`{"op":"ready","number":1,"repo":"other/repo"}`, 403},
		"repo foreign comment": {`{"op":"comment","number":1,"body":"x","repo":"other/repo"}`, 403},
		"repo foreign close":   {`{"op":"close","number":1,"repo":"other/repo"}`, 403},
		"merge":                {`{"op":"merge","number":1}`, 400},
		"close no number":      {`{"op":"close"}`, 400},
		"close with title":     {`{"op":"close","number":1,"title":"x"}`, 400},
		"close with body":      {`{"op":"close","number":1,"body":"x"}`, 400},
		"close with base":      {`{"op":"close","number":1,"base":"main"}`, 400},
		"approve":              {`{"op":"approve","number":1}`, 400},
		"edit nothing":         {`{"op":"edit","number":1}`, 400},
		"edit base":            {`{"op":"edit","number":1,"base":"release"}`, 400},
		"create no title":      {`{"op":"create","base":"main"}`, 400},
		"not json":             {`junk`, 400},
		"comment no number":    {`{"op":"comment","body":"x"}`, 400},
		"comment empty body":   {`{"op":"comment","number":1}`, 400},
	}
	f.addPR(r.branch, 42)
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if code, body := r.pr(t, c.body); code != c.code {
				t.Fatalf("status %d (%s), want %d", code, body, c.code)
			}
			if w := f.writeCalls(); len(w) != 0 {
				t.Fatalf("GitHub was written: %v", w)
			}
		})
	}
	if len(f.minted) != 0 {
		t.Fatalf("minted %v for refused requests", f.minted)
	}
}

func TestPROperationsOnOwnPR(t *testing.T) {
	t.Parallel()
	r, f, _ := tokenRig(t, nil)
	own := f.addPR(r.branch, 42)
	for _, body := range []string{
		`{"op":"edit","number":1,"title":"new"}`,
		`{"op":"ready","number":1}`,
		`{"op":"comment","number":1,"body":"hello"}`,
	} {
		if code, out := r.pr(t, body); code != 200 {
			t.Fatalf("%s: status %d: %s", body, code, out)
		}
	}
	if own.Title != "new [squash]" || own.Body != "b" || !own.Ready || !reflect.DeepEqual(own.Comment, []string{"hello"}) {
		t.Fatalf("pr after operations: %+v", own)
	}
	if len(f.minted) != 3 || len(f.revoked) != 3 || f.liveCount() != 0 {
		t.Fatalf("minted %d revoked %d live %d", len(f.minted), len(f.revoked), f.liveCount())
	}
}

func TestPROperationsRefuseForeignPR(t *testing.T) {
	t.Parallel()
	r, f, _ := tokenRig(t, nil)
	other := f.addPR("agent/y/other-task", 42)
	fork := f.addPR(r.branch, 99) // same branch name, different repository
	for _, p := range []*fakePR{other, fork} {
		for _, op := range []string{
			`{"op":"edit","number":N,"title":"x"}`,
			`{"op":"ready","number":N}`,
			`{"op":"comment","number":N,"body":"x"}`,
			`{"op":"close","number":N}`,
		} {
			body := strings.Replace(op, "N", string(rune('0'+p.Number)), 1)
			if code, out := r.pr(t, body); code != 403 {
				t.Fatalf("%s: status %d (%s), want 403", body, code, out)
			}
		}
	}
	if w := f.writeCalls(); len(w) != 0 {
		t.Fatalf("GitHub was written: %v", w)
	}
	if f.liveCount() != 0 {
		t.Fatal("a token outlived a refused operation")
	}
}

func TestPRWithoutGitHubAccess(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.start(t)
	if code, _ := r.pr(t, `{"op":"comment","number":1,"body":"x"}`); code != http.StatusNotImplemented {
		t.Fatalf("status %d, want 501", code)
	}
}

func TestPRClient(t *testing.T) {
	t.Parallel()
	r, f, _ := tokenRig(t, nil)
	title := "from client"
	res, err := PR(context.Background(), r.socket, PRRequest{Op: "create", Title: &title, Base: "main"})
	if err != nil || res.Number != 1 || f.prs[1].Title != title+" [squash]" {
		t.Fatalf("create: %+v, %v", res, err)
	}
	if _, err := PR(context.Background(), r.socket, PRRequest{Op: "merge", Number: 1}); err == nil || !strings.Contains(err.Error(), "400") {
		t.Fatalf("merge: %v, want a 400 refusal", err)
	}
}

// An edit that sets only the body (the `gh pr edit --body-file` case) changes
// the body and leaves the title alone.
func TestPREditBodyOnly(t *testing.T) {
	t.Parallel()
	r, f, _ := tokenRig(t, nil)
	own := f.addPR(r.branch, 42)
	if code, out := r.pr(t, `{"op":"edit","number":1,"body":"new body"}`); code != 200 {
		t.Fatalf("status %d: %s", code, out)
	}
	if own.Body != "new body" || own.Title != "t" {
		t.Fatalf("pr after body edit: %+v", own)
	}
}

func TestPRCloseClosesOwnPRAndNeverMerges(t *testing.T) {
	t.Parallel()
	r, f, _ := tokenRig(t, nil)
	own := f.addPR(r.branch, 42)
	own.Draft = true
	if code, out := r.pr(t, `{"op":"close","number":1}`); code != 200 {
		t.Fatalf("status %d: %s", code, out)
	}
	if !own.Closed {
		t.Fatalf("PR not closed: %+v", own)
	}
	for _, c := range f.writeCalls() {
		if strings.Contains(c, "merge") {
			t.Fatalf("close called %s", c)
		}
	}
	if len(f.minted) != 1 || len(f.revoked) != 1 || f.liveCount() != 0 {
		t.Fatalf("minted %d revoked %d live %d", len(f.minted), len(f.revoked), f.liveCount())
	}
}

func TestPRCreateAddsMergeMethodTagAndGuardAcceptsIt(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ title, want string }{
		"untagged":       {"feat: x", "feat: x [squash]"},
		"already squash": {"feat: x [squash]", "feat: x [squash]"},
		"already merge":  {"sync: x [merge]", "sync: x [merge]"},
		"tag not at end": {"[squash] feat: x", "[squash] feat: x [squash]"},
	} {
		t.Run(name, func(t *testing.T) {
			r, f, _ := tokenRig(t, nil)
			body, _ := json.Marshal(map[string]any{"op": "create", "title": c.title, "base": "main"})
			if code, out := r.pr(t, string(body)); code != 200 {
				t.Fatalf("status %d: %s", code, out)
			}
			got := f.prs[1].Title
			if got != c.want || !guard.HasTag(got) {
				t.Fatalf("title %q, want %q accepted by the guard", got, c.want)
			}
		})
	}
}

func TestPRTagFollowsBranchAndEditKeepsIt(t *testing.T) {
	t.Parallel()
	if got := tagged("t", "refs/heads/sync/upstream-1"); got != "t [merge]" {
		t.Fatalf("sync branch title %q", got)
	}
	r, f, _ := tokenRig(t, nil)
	own := f.addPR(r.branch, 42)
	if code, out := r.pr(t, `{"op":"edit","number":1,"title":"new"}`); code != 200 {
		t.Fatalf("status %d: %s", code, out)
	}
	if own.Title != "new [squash]" {
		t.Fatalf("edited title %q", own.Title)
	}
}

// A same-issue task branch is agent/<name>/<issue>-<task key>. Earlier runs of
// the issue leave draft PRs on sibling branches that a later run may close.
const closeRef = "agent/e5/che-1-bbb222"

func closeRig(t *testing.T) (*rig, *fakeGitHub) {
	t.Helper()
	r, f, _ := tokenRig(t, func(p *Pin) { p.Ref = "refs/heads/" + closeRef })
	return r, f
}

func TestPRCloseSameIssueDraftPR(t *testing.T) {
	t.Parallel()
	r, f := closeRig(t)
	own := f.addPR(closeRef, 42)
	own.Draft = true
	sibling := f.addPR("agent/e5/che-1-aaa111", 42)
	sibling.Draft = true
	for _, p := range []*fakePR{own, sibling} {
		if code, out := r.pr(t, fmt.Sprintf(`{"op":"close","number":%d}`, p.Number)); code != 200 {
			t.Fatalf("close #%d: status %d: %s", p.Number, code, out)
		}
		if !p.Closed {
			t.Fatalf("PR #%d not closed", p.Number)
		}
	}
	for _, c := range f.writeCalls() {
		if strings.Contains(c, "merge") {
			t.Fatalf("close called %s", c)
		}
	}
	if f.liveCount() != 0 {
		t.Fatal("a token outlived the operation")
	}
}

func TestPRCloseRefusals(t *testing.T) {
	t.Parallel()
	r, f := closeRig(t)
	add := func(head string, repo int64, mut func(*fakePR)) int {
		p := f.addPR(head, repo)
		p.Draft = true
		if mut != nil {
			mut(p)
		}
		return p.Number
	}
	cases := map[string]int{
		"other issue draft":           add("agent/e5/che-2-ccc333", 42, nil),
		"other issue, number prefix":  add("agent/e5/che-10-ccc333", 42, nil),
		"other agent, other issue":    add("agent/e6/che-2-ccc333", 42, nil),
		"other agent, empty agent":    add("agent//che-1-ccc333", 42, nil),
		"non-agent branch same key":   add("feature/che-1-ccc333", 42, nil),
		"same issue ready PR":         add("agent/e5/che-1-aaa111", 42, func(p *fakePR) { p.Draft = false }),
		"foreign repo same branch":    add("agent/e5/che-1-aaa111", 99, nil),
		"same issue merged":           add("agent/e5/che-1-aaa111", 42, func(p *fakePR) { p.Merged, p.Closed = true, true }),
		"same issue already closed":   add("agent/e5/che-1-aaa111", 42, func(p *fakePR) { p.Closed = true }),
		"own branch ready PR":         add(closeRef, 42, func(p *fakePR) { p.Draft = false }),
		"own branch merged":           add(closeRef, 42, func(p *fakePR) { p.Merged, p.Closed = true, true }),
		"own branch already closed":   add(closeRef, 42, func(p *fakePR) { p.Closed = true }),
		"unrelated branch":            add("feature/x", 42, nil),
		"nested under same prefix":    add("agent/e5/che-1-aaa/extra", 42, nil),
		"same issue, empty task key":  add("agent/e5/che-1-", 42, nil),
		"own branch family via slash": add("agent/e5/che-1/aaa111", 42, nil),
	}
	for name, n := range cases {
		t.Run(name, func(t *testing.T) {
			if code, out := r.pr(t, fmt.Sprintf(`{"op":"close","number":%d}`, n)); code != 403 {
				t.Fatalf("status %d (%s), want 403", code, out)
			}
		})
	}
	if w := f.writeCalls(); len(w) != 0 {
		t.Fatalf("GitHub was written: %v", w)
	}
	// Edit, ready and comment follow the same same-issue scope as close.
	other := add("agent/e5/che-2-aaa111", 42, nil)
	foreign := add("feature/x", 42, nil)
	for _, n := range []int{other, foreign} {
		for _, op := range []string{
			fmt.Sprintf(`{"op":"edit","number":%d,"title":"x"}`, n),
			fmt.Sprintf(`{"op":"ready","number":%d}`, n),
			fmt.Sprintf(`{"op":"comment","number":%d,"body":"x"}`, n),
		} {
			if code, out := r.pr(t, op); code != 403 {
				t.Fatalf("%s: status %d (%s), want 403", op, code, out)
			}
		}
	}
	// merge and approval are not broker operations at all.
	for _, op := range []string{`{"op":"merge","number":1}`, `{"op":"approve","number":1}`} {
		if code, out := r.pr(t, op); code != 400 {
			t.Fatalf("%s: status %d (%s), want 400", op, code, out)
		}
	}
	if w := f.writeCalls(); len(w) != 0 {
		t.Fatalf("GitHub was written: %v", w)
	}
}

// A follow-up run starts on a new task-branch suffix, and possibly under another
// agent. Every operation but merge reaches the open PRs of the same issue. Each
// operation gets its own draft: the fake keeps Draft set after ready.
func TestPRSameIssueAcrossRuns(t *testing.T) {
	t.Parallel()
	for _, head := range []string{"agent/e5/che-1-aaa111", "agent/e6/che-1-ccc333"} {
		t.Run(head, func(t *testing.T) {
			r, f := closeRig(t)
			draft := func() *fakePR {
				p := f.addPR(head, 42)
				p.Draft = true
				return p
			}
			do := func(p *fakePR, op string) {
				t.Helper()
				if code, out := r.pr(t, fmt.Sprintf(op, p.Number)); code != 200 {
					t.Fatalf("%s: status %d: %s", op, code, out)
				}
			}
			edited, commented, readied, closed := draft(), draft(), draft(), draft()
			do(edited, `{"op":"edit","number":%d,"body":"new body"}`)
			do(commented, `{"op":"comment","number":%d,"body":"hi"}`)
			do(readied, `{"op":"ready","number":%d}`)
			do(closed, `{"op":"close","number":%d}`)
			if edited.Body != "new body" || len(commented.Comment) != 1 || !readied.Ready || !closed.Closed {
				t.Fatalf("effects: body %q, comments %v, ready %v, closed %v", edited.Body, commented.Comment, readied.Ready, closed.Closed)
			}
			for _, c := range f.writeCalls() {
				if strings.Contains(c, "merge") {
					t.Fatalf("called %s", c)
				}
			}
		})
	}
}

// A same-issue PR that is already ready for review still takes edit and
// comment, but ready has nothing to do and close takes drafts only.
func TestPRSameIssueNonDraftSibling(t *testing.T) {
	t.Parallel()
	for _, head := range []string{"agent/e5/che-1-aaa111", "agent/e6/che-1-ccc333"} {
		t.Run(head, func(t *testing.T) {
			r, f := closeRig(t)
			open := func() *fakePR { return f.addPR(head, 42) }
			edited, commented, readied, closed := open(), open(), open(), open()
			for p, op := range map[*fakePR]string{
				edited:    `{"op":"edit","number":%d,"body":"new body"}`,
				commented: `{"op":"comment","number":%d,"body":"hi"}`,
			} {
				if code, out := r.pr(t, fmt.Sprintf(op, p.Number)); code != 200 {
					t.Fatalf("%s: status %d: %s", op, code, out)
				}
			}
			if edited.Body != "new body" || len(commented.Comment) != 1 {
				t.Fatalf("effects: body %q, comments %v", edited.Body, commented.Comment)
			}
			before := len(f.writeCalls())
			for p, op := range map[*fakePR]string{
				readied: `{"op":"ready","number":%d}`,
				closed:  `{"op":"close","number":%d}`,
			} {
				if code, out := r.pr(t, fmt.Sprintf(op, p.Number)); code != 403 {
					t.Fatalf("%s: status %d (%s), want 403", op, code, out)
				}
			}
			if readied.Ready || closed.Closed || len(f.writeCalls()) != before {
				t.Fatal("a refused operation changed the PR")
			}
		})
	}
}

// Edit and comment on a same-issue PR need it open and unmerged; ready needs an
// open, unmerged draft like close.
func TestPRSameIssueStateGuards(t *testing.T) {
	t.Parallel()
	r, f := closeRig(t)
	add := func(mut func(*fakePR)) int {
		p := f.addPR("agent/e5/che-1-aaa111", 42)
		mut(p)
		return p.Number
	}
	merged := add(func(p *fakePR) { p.Draft, p.Merged, p.Closed = true, true, true })
	closed := add(func(p *fakePR) { p.Draft, p.Closed = true, true })
	for _, n := range []int{merged, closed} {
		for _, op := range []string{
			fmt.Sprintf(`{"op":"edit","number":%d,"title":"x"}`, n),
			fmt.Sprintf(`{"op":"ready","number":%d}`, n),
			fmt.Sprintf(`{"op":"comment","number":%d,"body":"x"}`, n),
		} {
			if code, out := r.pr(t, op); code != 403 {
				t.Fatalf("%s: status %d (%s), want 403", op, code, out)
			}
		}
	}
	if w := f.writeCalls(); len(w) != 0 {
		t.Fatalf("GitHub was written: %v", w)
	}
}

func TestPRReadyGate(t *testing.T) {
	t.Parallel()
	req := func(c fakeCheck) fakeCheck { c.Required = true; return c }
	passing := func(n int) (cs []fakeCheck) {
		for i := range n {
			cs = append(cs, req(fakeCheck{Name: fmt.Sprintf("ok-%d", i), Conclusion: "SUCCESS"}))
		}
		return cs
	}
	run := func(conflicting bool, checks ...fakeCheck) (code int, out string, ready bool) {
		t.Helper()
		r, f, _ := tokenRig(t, nil)
		p := f.addPR(r.branch, 42)
		p.Conflicting, p.Checks = conflicting, checks
		code, out = r.pr(t, `{"op":"ready","number":1}`)
		return code, out, p.Ready
	}
	refused := map[string]struct {
		conflicting bool
		checks      []fakeCheck
		want        string
	}{
		"conflicting":                        {true, nil, "CONFLICTING"},
		"required check failed":              {false, []fakeCheck{req(fakeCheck{Name: "go-test", Conclusion: "FAILURE"})}, "go-test"},
		"required check timed out":           {false, []fakeCheck{req(fakeCheck{Name: "e2e", Conclusion: "TIMED_OUT"})}, "e2e"},
		"required status errored":            {false, []fakeCheck{req(fakeCheck{Name: "ci/legacy", State: "ERROR", StatusContext: true})}, "ci/legacy"},
		"failed among passing":               {false, []fakeCheck{req(fakeCheck{Name: "lint", Conclusion: "SUCCESS"}), req(fakeCheck{Name: "build", Conclusion: "FAILURE"})}, "build"},
		"failed check beyond the first page": {false, append(passing(fakePageSize+5), req(fakeCheck{Name: "late-fail", Conclusion: "FAILURE"})), "late-fail"},
		"conflicting and check fail":         {true, []fakeCheck{req(fakeCheck{Name: "x", Conclusion: "FAILURE"})}, "CONFLICTING"},
	}
	for name, c := range refused {
		t.Run("refuse "+name, func(t *testing.T) {
			code, out, ready := run(c.conflicting, c.checks...)
			if code != http.StatusConflict || !strings.Contains(out, "pr_not_ready") || !strings.Contains(out, c.want) || ready {
				t.Fatalf("status %d ready %v (%s), want 409 pr_not_ready naming %q and no ready", code, ready, out, c.want)
			}
		})
	}
	allowed := map[string][]fakeCheck{
		"no checks":                   nil,
		"pending required check":      {req(fakeCheck{Name: "go-test", Conclusion: ""})},
		"passing":                     {req(fakeCheck{Name: "go-test", Conclusion: "SUCCESS"})},
		"failed but not required":     {{Name: "flaky", Conclusion: "FAILURE"}},
		"pending status context":      {req(fakeCheck{Name: "ci/legacy", State: "PENDING", StatusContext: true})},
		"cancelled required (rerun)":  {req(fakeCheck{Name: "go-test", Conclusion: "CANCELLED"})},
		"many passing, several pages": passing(2*fakePageSize + 1),
	}
	for name, checks := range allowed {
		t.Run("allow "+name, func(t *testing.T) {
			if code, out, ready := run(false, checks...); code != 200 || !ready {
				t.Fatalf("status %d ready %v (%s), want 200 and ready", code, ready, out)
			}
		})
	}
}

// A token without statuses: read makes the statusCheckRollup read answer
// FORBIDDEN (CHE-13303). The gate must not answer 502: it falls back to the
// check runs, which checks: read covers, and still refuses a failed required
// check or a conflict. It says that commit statuses were not read.
func TestPRReadyGateFallsBackToCheckRunsWhenStatusesForbidden(t *testing.T) {
	t.Parallel()
	req := func(c fakeCheck) fakeCheck { c.Required = true; return c }
	run := func(mod func(*fakePR), checks ...fakeCheck) (code int, out string, ready bool) {
		t.Helper()
		r, f, _ := tokenRig(t, nil)
		p := f.addPR(r.branch, 42)
		p.StatusesForbidden, p.Checks = true, checks
		if mod != nil {
			mod(p)
		}
		code, out = r.pr(t, `{"op":"ready","number":1}`)
		return code, out, p.Ready
	}
	t.Run("green check runs mark ready and name the unread statuses", func(t *testing.T) {
		code, out, ready := run(nil,
			req(fakeCheck{Name: "go-test", Conclusion: "SUCCESS"}),
			fakeCheck{Name: "flaky", Conclusion: "FAILURE"})
		if code != http.StatusOK || !ready || !strings.Contains(out, "commit statuses were not read") {
			t.Fatalf("status %d ready %v (%s), want 200, ready, and a note that commit statuses were not read", code, ready, out)
		}
	})
	refused := map[string]struct {
		mod    func(*fakePR)
		checks []fakeCheck
		want   string
	}{
		"required check run failed": {nil, []fakeCheck{req(fakeCheck{Name: "go-test", Conclusion: "FAILURE"})}, "go-test"},
		"conflicting":               {func(p *fakePR) { p.Conflicting = true }, nil, "CONFLICTING"},
	}
	for name, c := range refused {
		t.Run("refuse "+name, func(t *testing.T) {
			code, out, ready := run(c.mod, c.checks...)
			if code != http.StatusConflict || !strings.Contains(out, "pr_not_ready") || !strings.Contains(out, c.want) || ready {
				t.Fatalf("status %d ready %v (%s), want 409 pr_not_ready naming %q and no ready", code, ready, out, c.want)
			}
		})
	}
	// Not a confirmed MERGEABLE, or a refusal that is not the status rollup's:
	// a retryable 502 and the PR stays draft.
	notReady := map[string]func(*fakePR){
		"unknown mergeability":            func(p *fakePR) { p.Mergeable = "UNKNOWN" },
		"forbidden on an unrelated field": func(p *fakePR) { p.ForbiddenElsewhere = true },
	}
	for name, mod := range notReady {
		t.Run("stay draft on "+name, func(t *testing.T) {
			code, out, ready := run(mod, req(fakeCheck{Name: "go-test", Conclusion: "SUCCESS"}))
			if code != http.StatusBadGateway || ready || !strings.Contains(out, "retry") {
				t.Fatalf("status %d ready %v (%s), want a retryable 502 and no ready", code, ready, out)
			}
		})
	}
	t.Run("a further page of check suites fails closed", func(t *testing.T) {
		code, out, ready := run(func(p *fakePR) { p.SuitesPaged = true }, req(fakeCheck{Name: "ok", Conclusion: "SUCCESS"}))
		if code != http.StatusBadGateway || ready {
			t.Fatalf("status %d ready %v (%s), want 502 and no ready", code, ready, out)
		}
	})
}

// A gate that cannot finish reading the checks fails closed: 502, no ready, and
// the refusal comes from the paging guard it is meant to test. Every page the
// fake serves is valid, so a pass cannot come from a transport error.
func TestPRReadyGateFailsClosedWhenPagingCannotFinish(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		pager string
		reads int    // reads the gate makes before it refuses
		want  string // text of the refusal
	}{
		"endless pages hit the page limit": {"endless", readyMaxPages, "too many check results"},
		"repeated cursor":                  {"stuck", 2, "could not be paged"},
		"missing cursor":                   {"nocursor", 1, "could not be paged"},
	} {
		t.Run(name, func(t *testing.T) {
			r, f, _ := tokenRig(t, nil)
			p := f.addPR(r.branch, 42)
			p.Pager = c.pager
			for i := range 3 {
				p.Checks = append(p.Checks, fakeCheck{Name: fmt.Sprintf("ok-%d", i), Conclusion: "SUCCESS", Required: true})
			}
			code, out := r.pr(t, `{"op":"ready","number":1}`)
			f.mu.Lock()
			reads, ready := p.Reads, p.Ready
			f.mu.Unlock()
			if code != http.StatusBadGateway || ready || reads != c.reads || !strings.Contains(out, c.want) {
				t.Fatalf("status %d ready %v reads %d (%s), want 502, no ready, %d reads, %q", code, ready, reads, out, c.reads, c.want)
			}
		})
	}
}

// gh --repo/-R and --head/-H that name the pinned repository and task branch
// (any case for the repository, with or without refs/heads/) go through; the
// refused cases above never mint a token.
func TestPRAcceptsPinnedRepoAndHead(t *testing.T) {
	t.Parallel()
	r, f, _ := tokenRig(t, nil)
	slug := strings.ToUpper(r.pin.Slug)
	code, body := r.pr(t, fmt.Sprintf(`{"op":"create","title":"T","base":"main","draft":true,"repo":%q,"head":%q}`, slug, "refs/heads/"+r.branch))
	if code != 200 {
		t.Fatalf("create: status %d: %s", code, body)
	}
	if p := f.prs[1]; p == nil || p.HeadRef != r.branch {
		t.Fatalf("created %+v, want head %s", p, r.branch)
	}
	for _, op := range []string{
		fmt.Sprintf(`{"op":"edit","number":1,"title":"n","repo":%q}`, slug),
		fmt.Sprintf(`{"op":"ready","number":1,"repo":%q}`, slug),
		fmt.Sprintf(`{"op":"comment","number":1,"body":"hi","repo":%q}`, slug),
		fmt.Sprintf(`{"op":"close","number":1,"repo":%q}`, slug),
	} {
		if code, out := r.pr(t, op); code != 200 {
			t.Fatalf("%s: status %d: %s", op, code, out)
		}
	}
	if code, body := r.pr(t, fmt.Sprintf(`{"op":"create","title":"T2","base":"main","head":%q}`, r.branch)); code != 200 {
		t.Fatalf("bare head: status %d: %s", code, body)
	}
}

func TestPRRepoHeadRefusalNamesPinned(t *testing.T) {
	t.Parallel()
	r, f, _ := tokenRig(t, nil)
	slug := r.pin.Slug
	code, body := r.pr(t, `{"op":"edit","number":1,"title":"x","repo":"other/repo"}`)
	if code != 403 || !strings.Contains(body, slug) {
		t.Fatalf("repo mismatch: %d %q, want 403 naming %s", code, body, slug)
	}
	code, body = r.pr(t, `{"op":"create","title":"T","base":"main","head":"somewhere-else"}`)
	if code != 403 || !strings.Contains(body, r.branch) {
		t.Fatalf("head mismatch: %d %q, want 403 naming %s", code, body, r.branch)
	}
	if len(f.minted) != 0 || len(f.writeCalls()) != 0 {
		t.Fatalf("upstream touched: minted %v writes %v", f.minted, f.writeCalls())
	}
}

// ready --undo: a run that resolves a conflict turns the PR back into a draft.
// The same-issue scope is the one of ready, mirrored: it takes an open, unmerged
// PR that is ready for review, whichever agent or run made it.
func TestPRDraftSameIssueAcrossRuns(t *testing.T) {
	t.Parallel()
	for _, head := range []string{"agent/e5/che-1-aaa111", "agent/e6/che-1-ccc333"} {
		t.Run(head, func(t *testing.T) {
			r, f := closeRig(t)
			p := f.addPR(head, 42) // open, ready for review
			if code, out := r.pr(t, fmt.Sprintf(`{"op":"draft","number":%d}`, p.Number)); code != 200 {
				t.Fatalf("status %d: %s", code, out)
			}
			if !p.Draft || p.Ready {
				t.Fatalf("PR not converted to draft: %+v", p)
			}
			for _, c := range f.writeCalls() {
				if strings.Contains(c, "merge") {
					t.Fatalf("called %s", c)
				}
			}
		})
	}
}

func TestPRDraftOwnBranch(t *testing.T) {
	t.Parallel()
	r, f := closeRig(t)
	p := f.addPR(closeRef, 42)
	if code, out := r.pr(t, fmt.Sprintf(`{"op":"draft","number":%d}`, p.Number)); code != 200 {
		t.Fatalf("status %d: %s", code, out)
	}
	if !p.Draft {
		t.Fatalf("own PR not converted: %+v", p)
	}
}

func TestPRDraftRefusals(t *testing.T) {
	t.Parallel()
	r, f := closeRig(t)
	add := func(head string, repo int64, mut func(*fakePR)) int {
		p := f.addPR(head, repo)
		if mut != nil {
			mut(p)
		}
		return p.Number
	}
	cases := map[string]int{
		"other issue":              add("agent/e5/che-2-ccc333", 42, nil),
		"other agent, other issue": add("agent/e6/che-2-ccc333", 42, nil),
		"non-agent branch":         add("feature/che-1-ccc333", 42, nil),
		"foreign repo":             add("agent/e5/che-1-aaa111", 99, nil),
		"same issue already draft": add("agent/e5/che-1-aaa111", 42, func(p *fakePR) { p.Draft = true }),
		"same issue merged":        add("agent/e5/che-1-aaa111", 42, func(p *fakePR) { p.Merged, p.Closed = true, true }),
		"same issue closed":        add("agent/e5/che-1-aaa111", 42, func(p *fakePR) { p.Closed = true }),
		"own branch merged":        add(closeRef, 42, func(p *fakePR) { p.Merged, p.Closed = true, true }),
		"own branch closed":        add(closeRef, 42, func(p *fakePR) { p.Closed = true }),
	}
	for name, n := range cases {
		t.Run(name, func(t *testing.T) {
			if code, out := r.pr(t, fmt.Sprintf(`{"op":"draft","number":%d}`, n)); code != 403 {
				t.Fatalf("status %d (%s), want 403", code, out)
			}
		})
	}
	for _, body := range []string{
		`{"op":"draft"}`,
		`{"op":"draft","number":1,"title":"x"}`,
		`{"op":"draft","number":1,"body":"x"}`,
		`{"op":"draft","number":1,"draft":true}`,
		`{"op":"draft","number":1,"repo":"other/repo"}`,
	} {
		if code, out := r.pr(t, body); code != 400 && code != 403 {
			t.Fatalf("%s: status %d (%s), want 400 or 403", body, code, out)
		}
	}
	if w := f.writeCalls(); len(w) != 0 {
		t.Fatalf("GitHub was written: %v", w)
	}
}
