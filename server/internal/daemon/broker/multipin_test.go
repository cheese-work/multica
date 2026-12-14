package broker

import (
	"context"
	"io"
	"reflect"
	"sort"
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

// A PR operation that names a second pinned repository mints its token for that
// repository, never the first pin's; an unpinned repository mints nothing.
func TestPRActsOnTheNamedPinnedRepository(t *testing.T) {
	t.Parallel()
	a := newRig(t)
	f := newFakeGitHub(t, a.remote)
	b := newRig(t)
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
	if err := br.Pin(a.pin); err != nil {
		t.Fatal(err)
	}
	if err := br.Pin(b.pin); err != nil {
		t.Fatal(err)
	}
	// o/b has no routes in the fake GitHub, so the call itself fails; the token
	// minted before it shows which repository the broker acted on.
	a.pr(t, `{"op":"comment","number":1,"body":"x","repo":"o/b"}`)
	if len(f.mints) != 1 || !reflect.DeepEqual(f.mints[0].RepositoryIDs, []int64{43}) {
		t.Fatalf("mints %+v, want one token for repository 43", f.mints)
	}
	if code, body := a.pr(t, `{"op":"comment","number":1,"body":"x","repo":"o/c"}`); code != 403 {
		t.Fatalf("unpinned repository: status %d (%s), want 403", code, body)
	}
	if len(f.mints) != 1 {
		t.Fatalf("a refused request minted a token: %+v", f.mints)
	}
}
