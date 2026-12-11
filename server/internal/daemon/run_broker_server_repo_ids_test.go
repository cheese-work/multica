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
