package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/repocache"
	"github.com/multica-ai/multica/server/internal/daemon/sandbox"
)

// serverRepoIDsFixture serves the two daemon routes the broker uses: the
// workspace repos route (which carries the server-resolved github_repo_ids) and
// the per-task GitHub token route.
type serverRepoIDsFixture struct {
	srv *httptest.Server

	mu          sync.Mutex
	repoIDs     map[string]int64
	reposStatus int
	mintedRepos []int64
}

func newServerRepoIDsFixture(t *testing.T, repoIDs map[string]int64) *serverRepoIDsFixture {
	t.Helper()
	f := &serverRepoIDsFixture{repoIDs: repoIDs, reposStatus: http.StatusOK}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/daemon/workspaces/ws-1/repos":
			if f.reposStatus != http.StatusOK {
				http.Error(w, `{"error":"boom"}`, f.reposStatus)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"workspace_id": "ws-1", "github_repo_ids": f.repoIDs})
		case r.Method == http.MethodPost && r.URL.Path == "/api/daemon/tasks/task-1/github/token":
			var body struct {
				RepoID int64 `json:"repo_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.mintedRepos = append(f.mintedRepos, body.RepoID)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token": "ghs_test", "expires_at": time.Now().Add(time.Hour).UTC(), "bot_login": "multica-test[bot]",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *serverRepoIDsFixture) minted() []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int64(nil), f.mintedRepos...)
}

func serverRepoIDsDaemon(t *testing.T, f *serverRepoIDsFixture, localRepoIDs map[string]int64) (*Daemon, *taskRemoteAuthProvider) {
	t.Helper()
	d := &Daemon{
		cfg:    Config{Broker: &BrokerConfig{TokenSource: "server", RepoIDs: localRepoIDs}},
		client: NewClient(f.srv.URL),
		logger: quietLog(),
	}
	workDir := t.TempDir()
	p := &taskRemoteAuthProvider{daemon: d, activeTask: activeRepoCheckoutTask{
		WorkspaceID: "ws-1", TaskID: "task-1", WorkDir: workDir, DaemonToken: "mdt_test",
	}}
	return d, p
}

func TestAuthorizeRemoteReadResolvesRepoAbsentFromLocalConfigViaServerMap(t *testing.T) {
	f := newServerRepoIDsFixture(t, map[string]int64{"acme/widgets": 777})
	_, p := serverRepoIDsDaemon(t, f, map[string]int64{"acme/other": 1})

	grant, err := p.AuthorizeRemoteRead(context.Background(), "https://github.com/Acme/Widgets.git")
	if err != nil {
		t.Fatalf("AuthorizeRemoteRead: %v", err)
	}
	if grant.Token != "ghs_test" {
		t.Fatalf("grant token = %q, want the minted token", grant.Token)
	}
	if got := f.minted(); len(got) != 1 || got[0] != 777 {
		t.Fatalf("minted repo ids = %v, want [777] from the server map", got)
	}
}

func TestAuthorizeRemoteReadFailsClosedWhenRepoIsInNeitherSource(t *testing.T) {
	f := newServerRepoIDsFixture(t, map[string]int64{"acme/widgets": 777})
	_, p := serverRepoIDsDaemon(t, f, map[string]int64{"acme/other": 1})

	_, err := p.AuthorizeRemoteRead(context.Background(), "https://github.com/acme/unknown.git")
	if !errors.Is(err, repocache.ErrRemoteAuthUnavailable) || !strings.Contains(err.Error(), "no GitHub repository ID configured") {
		t.Fatalf("AuthorizeRemoteRead error = %v, want fail-closed no GitHub repository ID configured", err)
	}
	if got := f.minted(); len(got) != 0 {
		t.Fatalf("a token was minted for an unmapped repo: %v", got)
	}
}

func TestAuthorizeRemoteReadFailsClosedWhenServerMapIsUnreachable(t *testing.T) {
	f := newServerRepoIDsFixture(t, map[string]int64{"acme/widgets": 777})
	f.reposStatus = http.StatusInternalServerError
	_, p := serverRepoIDsDaemon(t, f, map[string]int64{"acme/other": 1})

	_, err := p.AuthorizeRemoteRead(context.Background(), "https://github.com/acme/widgets.git")
	if !errors.Is(err, repocache.ErrRemoteAuthUnavailable) {
		t.Fatalf("AuthorizeRemoteRead error = %v, want ErrRemoteAuthUnavailable", err)
	}
	if got := f.minted(); len(got) != 0 {
		t.Fatalf("a token was minted without a repo id: %v", got)
	}
}

func TestAuthorizeRemoteReadLocalOverrideStillWins(t *testing.T) {
	f := newServerRepoIDsFixture(t, map[string]int64{"acme/widgets": 777})
	_, p := serverRepoIDsDaemon(t, f, map[string]int64{"acme/widgets": 42})

	if _, err := p.AuthorizeRemoteRead(context.Background(), "https://github.com/acme/widgets.git"); err != nil {
		t.Fatalf("AuthorizeRemoteRead: %v", err)
	}
	if got := f.minted(); len(got) != 1 || got[0] != 42 {
		t.Fatalf("minted repo ids = %v, want [42] from the local override", got)
	}
}

func TestAuthorizeRemoteReadLocalOnlyConfigNeedsNoServerMap(t *testing.T) {
	f := newServerRepoIDsFixture(t, nil)
	f.reposStatus = http.StatusNotFound // an older server without the field or route
	_, p := serverRepoIDsDaemon(t, f, map[string]int64{"acme/widgets": 42})

	if _, err := p.AuthorizeRemoteRead(context.Background(), "https://github.com/acme/widgets.git"); err != nil {
		t.Fatalf("AuthorizeRemoteRead with a local mapping: %v", err)
	}
}

func TestResolveBrokerConfigMergesServerMapUnderLocalOverrides(t *testing.T) {
	f := newServerRepoIDsFixture(t, map[string]int64{"acme/widgets": 777, "acme/gadgets": 888, "acme/bad": 0, "acme/neg": -3})
	d, _ := serverRepoIDsDaemon(t, f, map[string]int64{"acme/widgets": 42})

	cfg := d.resolveBrokerConfig(context.Background(), "ws-1")
	want := map[string]int64{"acme/widgets": 42, "acme/gadgets": 888}
	if len(cfg.RepoIDs) != len(want) {
		t.Fatalf("merged repo ids = %v, want %v", cfg.RepoIDs, want)
	}
	for slug, id := range want {
		if cfg.RepoIDs[slug] != id {
			t.Fatalf("merged repo ids = %v, want %v", cfg.RepoIDs, want)
		}
	}
	if len(d.cfg.Broker.RepoIDs) != 1 {
		t.Fatalf("resolveBrokerConfig mutated the shared daemon config: %v", d.cfg.Broker.RepoIDs)
	}
	launch := launchAuthorityForTask(Task{ID: "task-1"}, cfg)
	if launch.AllowedRepos["acme/gadgets"] != 888 {
		t.Fatalf("launch authority allowed repos = %v, want the server-resolved repo", launch.AllowedRepos)
	}
}

func TestResolveBrokerConfigLeavesLocalSourceUntouched(t *testing.T) {
	f := newServerRepoIDsFixture(t, map[string]int64{"acme/widgets": 777})
	d, _ := serverRepoIDsDaemon(t, f, nil)
	d.cfg.Broker = &BrokerConfig{TokenSource: "local", RepoIDs: map[string]int64{"o/r": 1}}

	if got := d.resolveBrokerConfig(context.Background(), "ws-1"); got != d.cfg.Broker {
		t.Fatalf("local token source config was replaced: %+v", got)
	}
}

func TestLoadBrokerConfigServerSourceAllowsEmptyRepoIDs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "broker.json")
	if err := os.WriteFile(path, []byte(`{"token_source":"server"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadBrokerConfig(path)
	if err != nil || cfg == nil || cfg.TokenSource != "server" {
		t.Fatalf("LoadBrokerConfig = (%+v, %v), want a server config that relies on server-resolved repo ids", cfg, err)
	}
}

// launchWiring runs the per-run broker and read-proxy launch the way runTask
// does, with a server token source whose repo IDs come from the fixture.
func launchWiring(t *testing.T, d *Daemon, pinnedRepo, profile string) (*runBroker, *runReadProxy, error) {
	t.Helper()
	brokerFakeTools(t)
	multicaExe = func() (string, error) { return "/bin/true", nil }
	t.Cleanup(func() { multicaExe = os.Executable })
	task := Task{ID: "task-1", WorkspaceID: "ws-1", IssueID: "issue-1", Epoch: 1, Profile: profile, PinnedRepo: pinnedRepo}
	policy := resolvedRunSandboxPolicy{Mode: sandbox.ModeOn, Isolated: true}
	rb, rp, err := d.launchRunBroker(context.Background(), policy, task, t.TempDir(), map[string]string{}, nil, quietLog())
	if rb != nil {
		t.Cleanup(rb.Close)
	}
	if rp != nil {
		t.Cleanup(rp.Close)
	}
	return rb, rp, err
}

func pinWidgets(rb *runBroker, repoURL string) error {
	return rb.start(brokerCheckout{TaskID: "task-1", RepoURL: repoURL, Branch: "agent/x/task-1",
		Base: strings.Repeat("a", 40), Objects: os.TempDir(), Bases: []string{"main"}})
}

// The launch wiring (not only the resolver) must hand the broker the server
// map: a repo absent from the local config pins, and an elevated run gets its
// read proxy. Reverting launchRunBroker to the raw local config fails both.
func TestLaunchRunBrokerPinsAndProxiesRepoFromServerMap(t *testing.T) {
	f := newServerRepoIDsFixture(t, map[string]int64{"acme/widgets": 777})
	d, _ := serverRepoIDsDaemon(t, f, map[string]int64{"acme/other": 1})

	rb, rp, err := launchWiring(t, d, "https://github.com/acme/widgets.git", "elevated")
	if err != nil || rb == nil {
		t.Fatalf("launchRunBroker = (%v, %v), want a broker for a repo only the server maps", rb, err)
	}
	if rp == nil {
		t.Fatal("an elevated run whose repo only the server maps got no read proxy")
	}
	if err := pinWidgets(rb, "https://github.com/acme/widgets.git"); err != nil || !rb.isPinned("https://github.com/acme/widgets.git") {
		t.Fatalf("pin acme/widgets = %v (pinned=%v), want pinned through the server map", err, rb.isPinned("https://github.com/acme/widgets.git"))
	}
}

func TestLaunchRunBrokerRefusesRepoInNeitherSource(t *testing.T) {
	f := newServerRepoIDsFixture(t, map[string]int64{"acme/widgets": 777})
	d, _ := serverRepoIDsDaemon(t, f, map[string]int64{"acme/other": 1})

	// Elevated: the read proxy refuses an unmapped pinned repo and the launch fails.
	rb, rp, err := launchWiring(t, d, "https://github.com/acme/unknown.git", "elevated")
	if err == nil || !strings.Contains(err.Error(), "no GitHub repository ID configured") || rp != nil || rb != nil {
		t.Fatalf("elevated launch = (%v, %v, %v), want a fail-closed no GitHub repository ID configured error", rb, rp, err)
	}

	// Not elevated: the broker starts, but pinning the unmapped repo is refused.
	rb, rp, err = launchWiring(t, d, "https://github.com/acme/unknown.git", "")
	if err != nil || rb == nil || rp != nil {
		t.Fatalf("restricted launch = (%v, %v, %v), want a broker and no proxy", rb, rp, err)
	}
	if err := pinWidgets(rb, "https://github.com/acme/unknown.git"); err == nil || !strings.Contains(err.Error(), "no GitHub repository ID configured") || rb.isPinned("https://github.com/acme/unknown.git") {
		t.Fatalf("pin of an unmapped repo = %v (pinned=%v), want fail-closed", err, rb.isPinned("https://github.com/acme/unknown.git"))
	}
	if got := f.minted(); len(got) != 0 {
		t.Fatalf("a token was minted for an unmapped repo: %v", got)
	}
}

func TestLaunchRunBrokerKeepsLocalOverride(t *testing.T) {
	f := newServerRepoIDsFixture(t, map[string]int64{"acme/widgets": 777})
	d, _ := serverRepoIDsDaemon(t, f, map[string]int64{"acme/widgets": 42})

	rb, rp, err := launchWiring(t, d, "https://github.com/acme/widgets.git", "elevated")
	if err != nil || rb == nil || rp == nil {
		t.Fatalf("launchRunBroker = (%v, %v, %v), want broker and proxy", rb, rp, err)
	}
	if got := rb.cfg.RepoIDs["acme/widgets"]; got != 42 {
		t.Fatalf("broker repo id for acme/widgets = %d, want the local override 42", got)
	}
	if err := pinWidgets(rb, "https://github.com/acme/widgets.git"); err != nil {
		t.Fatalf("pin with a local override: %v", err)
	}
	if d.cfg.Broker.RepoIDs["acme/widgets"] != 42 || len(d.cfg.Broker.RepoIDs) != 1 {
		t.Fatalf("daemon config changed: %v", d.cfg.Broker.RepoIDs)
	}
}

func TestLaunchAuthorityCarriesAgentBranchSegment(t *testing.T) {
	cfg := &BrokerConfig{RepoIDs: map[string]int64{"o/r": 1}}
	got := launchAuthorityForTask(Task{ID: "t", Agent: &AgentData{Name: "E5 Software Leader"}}, cfg)
	if got.AgentSegment != "e5-software-leader" {
		t.Fatalf("AgentSegment = %q, want the branch form of the agent name", got.AgentSegment)
	}
	if got.AllowedRepos["o/r"] != 1 {
		t.Fatalf("allowed repos lost: %v", got.AllowedRepos)
	}
	if got := launchAuthorityForTask(Task{ID: "t"}, cfg); got.AgentSegment != "" {
		t.Fatalf("a task with no agent got segment %q", got.AgentSegment)
	}
	// An elevated run keeps its segment too, though it never merges.
	if got := launchAuthorityForTask(Task{ID: "t", Agent: &AgentData{Name: "A"}, Profile: "elevated"}, cfg); !got.Elevated {
		t.Fatalf("elevated lost: %+v", got)
	}
}
