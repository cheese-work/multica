package broker

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const mergeSHA = "0123456789abcdef0123456789abcdef01234567"

func (r *rig) merge(t testing.TB, body string) (int, string) {
	t.Helper()
	c := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", r.socket)
	}}}
	resp, err := c.Post("http://broker/pr/merge", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	buf.ReadFrom(resp.Body)
	return resp.StatusCode, buf.String()
}

// guards installs the merge guards the daemon would: the merging run is
// agent-x, authors maps a PR number to its recorded author agents, and
// denied repos fail the workspace allowlist.
func guards(b *Broker, authors map[int][]string, denied ...string) {
	b.SetMergeGuards(MergeGuards{
		Authors: func(_ context.Context, repo string, number int, head string) (PRAuthors, error) {
			if a, ok := authors[number]; ok {
				return PRAuthors{MergerAgentID: "agent-x", AuthorAgentIDs: a}, nil
			}
			return PRAuthors{}, errors.New("no such PR record")
		},
		RepoAllowed: func(_ context.Context, repo string) error {
			if slices.Contains(denied, repo) {
				return errors.New("not approved by the workspace repository allowlist")
			}
			return nil
		},
	})
}

// mergeable adds an open, ready PR from another agent's task branch.
func mergeable(f *fakeGitHub, head string) *fakePR {
	p := f.addPR(head, 42)
	f.mu.Lock()
	p.HeadSHA, p.Title = mergeSHA, "feat: thing [squash]"
	f.mu.Unlock()
	return p
}

func TestPRMergeNonAuthorSquash(t *testing.T) {
	t.Parallel()
	r, f, _ := tokenRig(t, nil)
	guards(r.b, map[int][]string{1: {"agent-y"}})
	p := mergeable(f, "agent/y/che-5-abc")
	code, body := r.merge(t, `{"number":1,"match_head":"`+mergeSHA+`","method":"squash"}`)
	if code != 200 {
		t.Fatalf("status %d: %s", code, body)
	}
	if !p.Merged || p.MergeMethod != "squash" {
		t.Fatalf("PR %+v, want merged by squash", p)
	}
	want := mintReq{RepositoryIDs: []int64{42}, Permissions: map[string]string{"contents": "write", "pull_requests": "write"}}
	if len(f.mints) != 1 || !reflect.DeepEqual(f.mints[0], want) {
		t.Fatalf("mint %+v, want %+v", f.mints, want)
	}
	if !reflect.DeepEqual(f.revoked, f.minted) || f.liveCount() != 0 {
		t.Fatalf("minted %v revoked %v", f.minted, f.revoked)
	}
}

func TestPRMergeMethodFromTitleTagOrFlag(t *testing.T) {
	t.Parallel()
	r, f, _ := tokenRig(t, nil)
	guards(r.b, map[int][]string{1: {"agent-y"}, 2: {"agent-y"}, 3: {"agent-y"}})
	p := mergeable(f, "agent/y/che-5-abc")
	// no method: the PR title's [squash] tag decides
	if code, body := r.merge(t, `{"number":1,"match_head":"`+mergeSHA+`"}`); code != 200 || p.MergeMethod != "squash" {
		t.Fatalf("status %d %s method %q", code, body, p.MergeMethod)
	}
	q := mergeable(f, "agent/y/che-6-abc")
	f.mu.Lock()
	q.Title = "sync [merge]"
	f.mu.Unlock()
	if code, body := r.merge(t, `{"number":2,"match_head":"`+mergeSHA+`"}`); code != 200 || q.MergeMethod != "merge" {
		t.Fatalf("status %d %s method %q", code, body, q.MergeMethod)
	}
	n := mergeable(f, "agent/y/che-7-abc")
	f.mu.Lock()
	n.Title = "no tag"
	f.mu.Unlock()
	if code, _ := r.merge(t, `{"number":3,"match_head":"`+mergeSHA+`"}`); code != 400 || n.Merged {
		t.Fatalf("untagged title with no method: status %d merged %v, want 400 and not merged", code, n.Merged)
	}
}

func TestPRMergeRefusals(t *testing.T) {
	t.Parallel()
	r, f, _ := tokenRig(t, nil)
	guards(r.b, map[int][]string{1: {"agent-y"}, 2: {"agent-y"}, 3: {"agent-y"}, 4: {"agent-y"}, 5: {"agent-y"}, 6: {"agent-y", "agent-x"}, 7: {}})
	other := "0000000000000000000000000000000000000000"
	mergeable(f, "agent/y/che-5-abc") // 1: fine
	draft := mergeable(f, "agent/y/che-6-abc")
	closed := mergeable(f, "agent/y/che-7-abc")
	merged := mergeable(f, "agent/y/che-8-abc")
	mergeable(f, "agent/x/che-9-abc")  // 5: this run's own agent's branch
	mergeable(f, "agent/y/che-10-abc") // 6: another agent's branch this run's agent continued
	mergeable(f, "agent/y/che-11-abc") // 7: no recorded author
	f.mu.Lock()
	draft.Draft, closed.Closed, merged.Merged = true, true, true
	f.mu.Unlock()
	sha := `"match_head":"` + mergeSHA + `","method":"squash"`
	cases := map[string]struct {
		body string
		code int
	}{
		"no match head":       {`{"number":1}`, 400},
		"short match head":    {`{"number":1,"match_head":"0123456"}`, 400},
		"non hex match head":  {`{"number":1,"match_head":"zzzz456789abcdef0123456789abcdef01234567"}`, 400},
		"no number":           {`{"match_head":"` + mergeSHA + `"}`, 400},
		"rebase":              {`{"number":1,"match_head":"` + mergeSHA + `","method":"rebase"}`, 400},
		"unknown field":       {`{"number":1,"match_head":"` + mergeSHA + `","admin":true}`, 400},
		"head moved":          {`{"number":1,"match_head":"` + other + `","method":"squash"}`, 409},
		"draft":               {`{"number":2,` + sha + `}`, 409},
		"closed":              {`{"number":3,` + sha + `}`, 409},
		"already merged":      {`{"number":4,` + sha + `}`, 409},
		"own agent branch":    {`{"number":5,` + sha + `}`, 403},
		"continued by merger": {`{"number":6,` + sha + `}`, 403},
		"no recorded author":  {`{"number":7,` + sha + `}`, 403},
		"repo not configured": {`{"number":1,"repo":"other/repo",` + sha + `}`, 403},
		"no such PR":          {`{"number":99,` + sha + `}`, 502},
	}
	for name, c := range cases {
		code, body := r.merge(t, c.body)
		if code != c.code {
			t.Errorf("%s: status %d (%s), want %d", name, code, body, c.code)
		}
	}
	for n, p := range f.prs {
		if p.Merged && n != 4 {
			t.Errorf("PR %d was merged by a refused call", n)
		}
	}
	for _, c := range f.writeCalls() {
		if strings.HasPrefix(c, "PUT ") || strings.Contains(c, "graphql") {
			t.Errorf("a refused call reached GitHub's merge or queue: %v", f.writeCalls())
		}
	}
	if !reflect.DeepEqual(f.revoked, f.minted) || f.liveCount() != 0 {
		t.Fatalf("minted %v revoked %v", f.minted, f.revoked)
	}
}

// A continued branch is refused on both merge paths, before the queue is asked.
func TestPRMergeContinuedBranchRefusedDirectAndQueued(t *testing.T) {
	t.Parallel()
	r, f, _ := tokenRig(t, nil)
	guards(r.b, map[int][]string{1: {"agent-y", "agent-x"}, 2: {"agent-y", "agent-x"}})
	mergeable(f, "agent/y/che-5-abc")
	q := mergeable(f, "agent/y/che-6-abc")
	f.mu.Lock()
	q.Queue = true
	f.mu.Unlock()
	for _, n := range []string{"1", "2"} {
		if code, body := r.merge(t, `{"number":`+n+`,"match_head":"`+mergeSHA+`","method":"squash"}`); code != 403 {
			t.Fatalf("PR %s: status %d (%s), want 403", n, code, body)
		}
	}
	for _, c := range f.writeCalls() {
		t.Errorf("a refused merge wrote to GitHub: %s", c)
	}
}

func TestPRMergeAuthorLookupFailureRefuses(t *testing.T) {
	t.Parallel()
	r, f, _ := tokenRig(t, nil)
	mergeable(f, "agent/y/che-5-abc")
	r.b.SetMergeGuards(MergeGuards{
		Authors: func(context.Context, string, int, string) (PRAuthors, error) {
			return PRAuthors{}, errors.New("server down")
		},
		RepoAllowed: func(context.Context, string) error { return nil },
	})
	if code, body := r.merge(t, `{"number":1,"match_head":"`+mergeSHA+`","method":"squash"}`); code != 502 || f.prs[1].Merged {
		t.Fatalf("status %d (%s) merged %v, want 502 and not merged", code, body, f.prs[1].Merged)
	}
	// Merger identity unknown to the server: refused too.
	r.b.SetMergeGuards(MergeGuards{
		Authors: func(context.Context, string, int, string) (PRAuthors, error) {
			return PRAuthors{AuthorAgentIDs: []string{"agent-y"}}, nil
		},
		RepoAllowed: func(context.Context, string) error { return nil },
	})
	if code, _ := r.merge(t, `{"number":1,"match_head":"`+mergeSHA+`","method":"squash"}`); code != 403 || f.prs[1].Merged {
		t.Fatalf("unknown merger: status %d merged %v", code, f.prs[1].Merged)
	}
}

// A repository the workspace allowlist excludes is refused with no GitHub call at all.
func TestPRMergeRepositoryPolicyRefuses(t *testing.T) {
	t.Parallel()
	r, f, _ := tokenRig(t, nil)
	guards(r.b, map[int][]string{1: {"agent-y"}}, "o/r")
	mergeable(f, "agent/y/che-5-abc")
	for _, body := range []string{
		`{"number":1,"match_head":"` + mergeSHA + `","method":"squash"}`,
		`{"number":1,"repo":"o/r","match_head":"` + mergeSHA + `","method":"merge"}`,
	} {
		if code, out := r.merge(t, body); code != 403 || !strings.Contains(out, "allowlist") {
			t.Fatalf("status %d (%s), want 403 naming the allowlist", code, out)
		}
	}
	if len(f.minted) != 0 || len(f.calls) != 0 {
		t.Fatalf("policy refusal made GitHub calls: minted %v calls %v", f.minted, f.calls)
	}
}

func TestPRMergeWithoutGuardsRefuses(t *testing.T) {
	t.Parallel()
	r, f, _ := tokenRig(t, nil)
	mergeable(f, "agent/y/che-5-abc")
	if code, _ := r.merge(t, `{"number":1,"match_head":"`+mergeSHA+`","method":"squash"}`); code != 403 || len(f.minted) != 0 {
		t.Fatalf("status %d minted %v, want 403 and no token", code, f.minted)
	}
}

func TestPRMergeAllowsNonAgentBranchWithRecordedAuthor(t *testing.T) {
	t.Parallel()
	r, f, _ := tokenRig(t, nil)
	guards(r.b, map[int][]string{1: {"agent-y"}})
	p := mergeable(f, "contrib/feature")
	if code, body := r.merge(t, `{"number":1,"match_head":"`+mergeSHA+`","method":"squash"}`); code != 200 || !p.Merged {
		t.Fatalf("status %d (%s) merged %v", code, body, p.Merged)
	}
}

func TestPRMergeQueueEnqueuesWithExpectedHead(t *testing.T) {
	t.Parallel()
	r, f, _ := tokenRig(t, nil)
	guards(r.b, map[int][]string{1: {"agent-y"}})
	p := mergeable(f, "agent/y/che-5-abc")
	f.mu.Lock()
	p.Queue = true
	f.mu.Unlock()
	code, body := r.merge(t, `{"number":1,"match_head":"`+mergeSHA+`","method":"squash"}`)
	if code != 200 || !p.Enqueued || p.Merged {
		t.Fatalf("status %d %s: enqueued %v merged %v, want enqueued only", code, body, p.Enqueued, p.Merged)
	}
	if !strings.Contains(body, `"queued":true`) {
		t.Fatalf("body %s lacks queued:true", body)
	}
}

func TestPRMergeNeedsGitHubAccessAndPin(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.start(t) // no tokens
	if code, _ := r.merge(t, `{"number":1,"match_head":"`+mergeSHA+`","method":"squash"}`); code != 501 {
		t.Fatalf("status %d, want 501", code)
	}
}

func TestPRMergeClient(t *testing.T) {
	t.Parallel()
	r, f, _ := tokenRig(t, nil)
	guards(r.b, map[int][]string{1: {"agent-y"}})
	p := mergeable(f, "agent/y/che-5-abc")
	res, err := Merge(context.Background(), r.socket, MergeRequest{Number: 1, MatchHead: mergeSHA, Method: "merge"})
	if err != nil || res.Number != 1 || res.Method != "merge" || !p.Merged {
		t.Fatalf("Merge = (%+v, %v), PR %+v", res, err, p)
	}
	if _, err := Merge(context.Background(), r.socket, MergeRequest{Number: 1, MatchHead: mergeSHA}); err == nil {
		t.Fatal("merging a merged PR succeeded")
	}
}

func TestParseGHPRMerge(t *testing.T) {
	t.Parallel()
	read := func(string) (string, error) { return "", nil }
	ok := map[string]MergeRequest{
		"pr merge 7 --squash --match-head-commit " + mergeSHA:           {Number: 7, MatchHead: mergeSHA, Method: "squash"},
		"-R o/r pr merge #7 --merge --match-head-commit=" + mergeSHA:    {Number: 7, Repo: "o/r", MatchHead: mergeSHA, Method: "merge"},
		"pr merge 7 --match-head-commit " + mergeSHA:                    {Number: 7, MatchHead: mergeSHA},
		"pr merge 7 -s --match-head-commit " + mergeSHA + " --repo o/r": {Number: 7, Repo: "o/r", MatchHead: mergeSHA, Method: "squash"},
	}
	for line, want := range ok {
		got, err := ParseGHMergeArgs(strings.Fields(line), read)
		if err != nil || got != want {
			t.Errorf("%q = (%+v, %v), want %+v", line, got, err, want)
		}
	}
	bad := []string{
		"pr merge 7 --squash", // no head match
		"pr merge 7 --squash=false --match-head-commit " + mergeSHA,
		"pr merge 7 --merge=false --match-head-commit " + mergeSHA,
		"pr merge 7 --squash=true --match-head-commit " + mergeSHA,
		"pr merge --squash --match-head-commit " + mergeSHA,   // no number
		"pr merge 7 --admin --match-head-commit " + mergeSHA,  // admin bypass
		"pr merge 7 --auto --match-head-commit " + mergeSHA,   // auto-merge
		"pr merge 7 --rebase --match-head-commit " + mergeSHA, // rebase
		"pr merge 7 --squash --merge --match-head-commit " + mergeSHA,
		"pr merge 7 --delete-branch --match-head-commit " + mergeSHA,
		"pr merge https://github.com/o/r/pull/7 --squash --match-head-commit " + mergeSHA,
		"pr view 7",
	}
	for _, line := range bad {
		if got, err := ParseGHMergeArgs(strings.Fields(line), read); err == nil {
			t.Errorf("%q accepted as %+v", line, got)
		}
	}
}

// With passing guards installed, only the missing pin refuses the merge: no
// token is minted and GitHub is not called. Pinning the same broker then lets
// the merge through.
func TestPRMergeNeedsOwnedCheckout(t *testing.T) {
	t.Parallel()
	r, f, b := unpinnedRig(t, LaunchAuthority{TaskID: "task-1", AgentSegment: "x", AllowedRepos: map[string]int64{"o/r": 42}})
	guards(b, map[int][]string{1: {"agent-y"}})
	p := mergeable(f, "agent/y/che-5-abc")
	body := `{"number":1,"repo":"o/r","match_head":"` + mergeSHA + `","method":"squash"}`
	code, out := r.merge(t, body)
	if code != 403 || !strings.Contains(out, "broker_unpinned") {
		t.Fatalf("unpinned merge: status %d (%s), want 403 broker_unpinned", code, out)
	}
	if len(f.minted) != 0 || len(f.calls) != 0 || p.Merged {
		t.Fatalf("unpinned merge reached GitHub: minted %v calls %v merged %v", f.minted, f.calls, p.Merged)
	}
	if err := b.Pin(r.pin); err != nil {
		t.Fatal(err)
	}
	if code, out := r.merge(t, body); code != 200 || !p.Merged {
		t.Fatalf("pinned merge: status %d (%s) merged %v", code, out, p.Merged)
	}
}

// A repository the run is allowed to read but has no owned checkout of is not
// merged in, even though it is in the launch allowlist.
func TestPRMergeNeedsACheckoutOfThatRepository(t *testing.T) {
	t.Parallel()
	r, f, b := unpinnedRig(t, LaunchAuthority{TaskID: "task-1", AgentSegment: "x", AllowedRepos: map[string]int64{"o/r": 42, "o/s": 43}})
	guards(b, map[int][]string{1: {"agent-y"}})
	if err := b.Pin(r.pin); err != nil { // pins o/r only
		t.Fatal(err)
	}
	mergeable(f, "agent/y/che-5-abc")
	code, out := r.merge(t, `{"number":1,"repo":"o/s","match_head":"`+mergeSHA+`","method":"squash"}`)
	if code != 403 || !strings.Contains(out, "owned checkout") {
		t.Fatalf("status %d (%s), want 403 naming the missing checkout", code, out)
	}
	if len(f.minted) != 0 || len(f.calls) != 0 {
		t.Fatalf("a merge in an unpinned repository reached GitHub: minted %v calls %v", f.minted, f.calls)
	}
}
