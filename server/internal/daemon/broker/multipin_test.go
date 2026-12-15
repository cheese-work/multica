package broker

import (
	"context"
	"fmt"
	"io"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// multiRig starts one unpinned broker whose launch authority allows repos a
// and b (a project with two attached repositories) and returns a rig per
// repository. rigs[i].work has an origin named after its slug, so the client
// can tell the broker which repository a push is for.
func multiRig(t *testing.T, slugs map[string]int64, repos map[string]string) (*Broker, map[string]*rig) {
	t.Helper()
	rigs := map[string]*rig{}
	var first *rig
	order := make([]string, 0, len(repos))
	for slug := range repos {
		order = append(order, slug)
	}
	sort.Strings(order) // the first slug owns the broker socket
	for _, slug := range order {
		idStr := repos[slug]
		r := newRig(t)
		r.pin.Repo = idStr
		r.pin.Slug = slug
		r.pin.Bases = []string{"main"}
		git(t, r.work, "remote", "add", "origin", "https://github.com/"+slug+".git")
		rigs[slug] = r
		if first == nil {
			first = r
		}
	}
	b, err := NewUnpinned(UnpinnedConfig{Task: "task-1", Launch: LaunchAuthority{TaskID: "task-1", AllowedRepos: slugs}}, first.socket, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })
	return b, rigs
}

func TestPushSecondProjectRepository(t *testing.T) {
	t.Parallel()
	b, rigs := multiRig(t,
		map[string]int64{"o/a": 42, "o/b": 43},
		map[string]string{"o/a": "42", "o/b": "43"})
	a, bb := rigs["o/a"], rigs["o/b"]
	if err := b.Pin(a.pin); err != nil {
		t.Fatalf("pin first repository: %v", err)
	}
	if err := b.Pin(bb.pin); err != nil {
		t.Fatalf("pin second repository: %v", err)
	}
	bb.commits(t, 2)
	a.commits(t, 1)
	sock := a.socket // one broker socket per run
	if err := Push(context.Background(), sock, bb.work, io.Discard); err != nil {
		t.Fatalf("push to second repository: %v", err)
	}
	if got, want := bb.remoteRef(t, bb.pin.Ref), git(t, bb.work, "rev-parse", "HEAD"); got != want {
		t.Fatalf("second remote %s = %q, want %q", bb.pin.Ref, got, want)
	}
	if got := a.remoteRef(t, a.pin.Ref); got != "" {
		t.Fatalf("first remote got the second repository's push: %q", got)
	}
	if err := Push(context.Background(), sock, a.work, io.Discard); err != nil {
		t.Fatalf("push to first repository: %v", err)
	}
	if got, want := a.remoteRef(t, a.pin.Ref), git(t, a.work, "rev-parse", "HEAD"); got != want {
		t.Fatalf("first remote %s = %q, want %q", a.pin.Ref, got, want)
	}
}

func TestPinRefusesRepositoryOutsideLaunchAuthority(t *testing.T) {
	t.Parallel()
	b, rigs := multiRig(t,
		map[string]int64{"o/a": 42},
		map[string]string{"o/a": "42", "o/c": "44"})
	if err := b.Pin(rigs["o/a"].pin); err != nil {
		t.Fatalf("pin first repository: %v", err)
	}
	err := b.Pin(rigs["o/c"].pin)
	if err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("pin of an unrelated repository = %v, want a refusal", err)
	}
	c := rigs["o/c"]
	c.commits(t, 1)
	if err := Push(context.Background(), rigs["o/a"].socket, c.work, io.Discard); err == nil {
		t.Fatal("push of an unpinned repository succeeded")
	}
	if got := c.remoteRef(t, c.pin.Ref); got != "" {
		t.Fatalf("unrelated remote was written: %q", got)
	}
}

func TestPinRepeatKeepsFirstPin(t *testing.T) {
	t.Parallel()
	b, rigs := multiRig(t,
		map[string]int64{"o/a": 42},
		map[string]string{"o/a": "42"})
	a := rigs["o/a"]
	if err := b.Pin(a.pin); err != nil {
		t.Fatal(err)
	}
	moved := a.pin
	moved.Ref = "refs/heads/agent/x/other"
	if err := b.Pin(moved); err != nil {
		t.Fatalf("repeat pin of the same repository must be a no-op: %v", err)
	}
	if got, _ := b.snapshotPin(); got.Ref != a.pin.Ref {
		t.Fatalf("pin moved to %q", got.Ref)
	}
}

// PR create and edit act on the pin of the repository the request names: the
// token is minted for that repository, the PR opens from that pin's branch, and
// the other repository sees no write.
func TestPRCreateAndEditActOnTheNamedPinnedRepository(t *testing.T) {
	t.Parallel()
	a := newRig(t)
	f := newFakeGitHub(t, a.remote)
	f.repoIDs = map[string]int64{"o/r": 42, "o/b": 43}
	b := newRig(t)
	b.branch = "agent/x/task-1-b"
	b.pin.Ref = "refs/heads/" + b.branch
	for slug, r := range map[string]*rig{"o/r": a, "o/b": b} {
		r.pin.RemoteURL = f.srv.URL + "/git/remote.git"
		r.pin.Tokens = f.tokens()
		r.pin.Slug = slug
		r.pin.Bases = []string{"main"}
	}
	b.pin.Repo = "43"
	br, err := NewUnpinned(UnpinnedConfig{Task: "task-1", Tokens: f.tokens(),
		Launch: LaunchAuthority{TaskID: "task-1", AllowedRepos: map[string]int64{"o/r": 42, "o/b": 43}}}, a.socket, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { br.Close() })
	for _, r := range []*rig{a, b} {
		if err := br.Pin(r.pin); err != nil {
			t.Fatal(err)
		}
	}

	mustPR := func(body string) {
		t.Helper()
		if code, out := a.pr(t, body); code != 200 {
			t.Fatalf("%s: status %d: %s", body, code, out)
		}
	}
	mustPR(`{"op":"create","title":"B","base":"main","repo":"o/b"}`) // PR 1, repository B
	mustPR(`{"op":"create","title":"A","base":"main"}`)              // PR 2, no repo: the first pin
	if p := f.prs[1]; p == nil || p.HeadRef != b.branch || p.RepoID != 43 {
		t.Fatalf("PR 1 = %+v, want head %s in repository 43", p, b.branch)
	}
	if p := f.prs[2]; p == nil || p.HeadRef != a.branch || p.RepoID != 42 {
		t.Fatalf("PR 2 = %+v, want head %s in repository 42", p, a.branch)
	}
	mustPR(`{"op":"edit","number":1,"title":"B2","repo":"o/b"}`)
	if got := f.prs[1].Title; got != "B2 [squash]" {
		t.Fatalf("PR 1 title %q after edit", got)
	}
	if got := f.prs[2].Title; got != "A [squash]" {
		t.Fatalf("PR 2 title %q, edit of B touched A", got)
	}
	// B's pin cannot reach A's PR, and an unpinned repository is refused outright.
	if code, out := a.pr(t, `{"op":"edit","number":2,"title":"x","repo":"o/b"}`); code != 403 {
		t.Fatalf("edit of A's PR through B's pin: status %d (%s), want 403", code, out)
	}
	if code, out := a.pr(t, `{"op":"comment","number":1,"body":"x","repo":"o/c"}`); code != 403 {
		t.Fatalf("unpinned repository: status %d (%s), want 403", code, out)
	}
	var wantMints []int64
	for _, m := range f.mints {
		wantMints = append(wantMints, m.RepositoryIDs...)
	}
	if !reflect.DeepEqual(wantMints, []int64{43, 42, 43, 43}) {
		t.Fatalf("tokens minted for repositories %v, want [43 42 43 43] (create B, create A, edit B, the refused edit's read)", wantMints)
	}
	var onB, onA int
	for _, c := range f.writeCalls() {
		switch {
		case strings.Contains(c, "/repos/o/b/"):
			onB++
		case strings.Contains(c, "/repos/o/r/"):
			onA++
		}
	}
	if onB != 2 || onA != 1 {
		t.Fatalf("writes on B = %d, on A = %d, want 2 and 1: %v", onB, onA, f.writeCalls())
	}
	if f.liveCount() != 0 {
		t.Fatalf("%d tokens left live", f.liveCount())
	}
}

// The launch allowlist is the only bound: ten allowed repositories all pin.
func TestPinAcceptsEveryAllowedRepository(t *testing.T) {
	t.Parallel()
	allowed := map[string]int64{}
	repos := map[string]string{}
	for i := 0; i < 10; i++ {
		slug := fmt.Sprintf("o/r%02d", i)
		allowed[slug] = int64(100 + i)
		repos[slug] = strconv.Itoa(100 + i)
	}
	b, rigs := multiRig(t, allowed, repos)
	for slug, r := range rigs {
		if err := b.Pin(r.pin); err != nil {
			t.Fatalf("pin %s: %v", slug, err)
		}
	}
	for slug, r := range rigs {
		if p, ok := b.pinForSlug(slug); !ok || p.Repo != r.pin.Repo {
			t.Fatalf("pin for %s = %+v, %v", slug, p, ok)
		}
	}
}
