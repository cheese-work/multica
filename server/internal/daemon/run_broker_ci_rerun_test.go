package daemon

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/broker"
	"github.com/multica-ai/multica/server/internal/daemon/gatesuite"
	"github.com/multica-ai/multica/server/internal/daemon/repocache"
	"github.com/multica-ai/multica/server/internal/daemon/sandbox"
)

// CHE-12698: the daemon builds the broker's CIRerunConfig from the server's
// shared-budget and receipt endpoints and sets it on the pin.

type ciServerCall struct {
	Path string
	Auth string
	Body map[string]any
}

// ciRerunServer records every call and answers like the server endpoints of
// CHE-12696 (budget) and CHE-12697 (receipts).
type ciRerunServer struct {
	mu    sync.Mutex
	calls []ciServerCall
	// reserve and receipt, when set, answer instead of the success reply.
	reserve func(w http.ResponseWriter)
	receipt func(w http.ResponseWriter, phase string)
}

func (s *ciRerunServer) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		call := ciServerCall{Path: r.URL.Path, Auth: r.Header.Get("Authorization")}
		_ = json.Unmarshal(raw, &call.Body)
		s.mu.Lock()
		s.calls = append(s.calls, call)
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/github-budget/reservations"):
			if s.reserve != nil {
				s.reserve(w)
				return
			}
			_, _ = w.Write([]byte(`{"reservation_id":"rsv-1","installation_id":9,"cost":6}`))
		case strings.HasSuffix(r.URL.Path, "/ci-rerun-receipts"):
			phase, _ := call.Body["phase"].(string)
			if s.receipt != nil {
				s.receipt(w, phase)
				return
			}
			_, _ = w.Write([]byte(`{"state":"` + phase + `"}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	})
}

func (s *ciRerunServer) paths() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, c := range s.calls {
		out = append(out, c.Path)
	}
	return out
}

func ciRerunClient(t *testing.T, s *ciRerunServer) *Client {
	t.Helper()
	srv := httptest.NewServer(s.handler(t))
	t.Cleanup(srv.Close)
	c := NewClient(srv.URL)
	c.SetToken("daemon-token")
	return c
}

func TestCIRerunBudgetReservesRechecksCompletesAndReleases(t *testing.T) {
	s := &ciRerunServer{}
	cfg := ciRerunClient(t, s).BrokerCIRerun("task-1", "acme")
	if cfg == nil || cfg.Budget == nil || cfg.Receipt == nil {
		t.Fatalf("CIRerunConfig = %+v, want a budget and a receipt store", cfg)
	}
	ctx := context.Background()
	rsv, err := cfg.Budget.Reserve(ctx, 6)
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if err := rsv.Recheck(ctx); err != nil {
		t.Fatalf("Recheck: %v", err)
	}
	h := http.Header{}
	h.Set("X-RateLimit-Remaining", "4000")
	h.Set("X-RateLimit-Reset", "1799999999")
	h.Set("Authorization", "must not be forwarded")
	if err := rsv.Complete(ctx, h); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if err := rsv.Release(ctx); err != nil {
		t.Fatalf("Release: %v", err)
	}

	base := "/api/daemon/tasks/task-1/github-budget/reservations"
	want := []string{base, base + "/rsv-1/recheck", base + "/rsv-1/complete", base + "/rsv-1/release"}
	got := s.paths()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("paths = %v, want %v", got, want)
	}
	if s.calls[0].Body["account_login"] != "acme" || s.calls[0].Body["cost"] != float64(6) {
		t.Fatalf("reserve body = %v, want account_login Acme and cost 6", s.calls[0].Body)
	}
	if _, has := s.calls[0].Body["installation_id"]; has {
		t.Fatalf("reserve body names an installation the daemon cannot know: %v", s.calls[0].Body)
	}
	hdrs, _ := s.calls[2].Body["headers"].(map[string]any)
	if len(hdrs) != 2 || hdrs["X-RateLimit-Remaining"] != "4000" || hdrs["X-RateLimit-Reset"] != "1799999999" {
		t.Fatalf("complete headers = %v, want only the two rate-limit headers", hdrs)
	}
	for _, c := range s.calls {
		if c.Auth != "Bearer daemon-token" {
			t.Fatalf("call %s auth = %q, want the daemon credential", c.Path, c.Auth)
		}
	}
}

func TestCIRerunBudgetCompleteWithoutHeaders(t *testing.T) {
	s := &ciRerunServer{}
	cfg := ciRerunClient(t, s).BrokerCIRerun("task-1", "acme")
	rsv, err := cfg.Budget.Reserve(context.Background(), 6)
	if err != nil {
		t.Fatal(err)
	}
	if err := rsv.Complete(context.Background(), nil); err != nil {
		t.Fatalf("Complete(nil): %v", err)
	}
}

func TestCIRerunBudgetRefusalIsAnError(t *testing.T) {
	s := &ciRerunServer{reserve: func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":"deferred","code":"github_budget_deferred","due_at":"2026-12-16T10:00:00Z"}`))
	}}
	cfg := ciRerunClient(t, s).BrokerCIRerun("task-1", "acme")
	_, err := cfg.Budget.Reserve(context.Background(), 6)
	if err == nil || !strings.Contains(err.Error(), "github_budget_deferred") {
		t.Fatalf("Reserve err = %v, want the server's deferral", err)
	}
}

func TestCIRerunReceiptPostsEveryPhase(t *testing.T) {
	s := &ciRerunServer{}
	cfg := ciRerunClient(t, s).BrokerCIRerun("task-1", "acme")
	rc := broker.CIRerunReceipt{
		Phase: "refused", Task: "task-1", Repo: "acme/widgets", PR: 7, HeadSHA: "abc", RunID: 99, Attempt: 2,
		Outcome: "refused", Reason: "GitHub refused", Time: time.Now(),
	}
	if err := cfg.Receipt(context.Background(), rc); err != nil {
		t.Fatalf("Receipt: %v", err)
	}
	if got := s.paths(); len(got) != 1 || got[0] != "/api/daemon/tasks/task-1/ci-rerun-receipts" {
		t.Fatalf("paths = %v", got)
	}
	b := s.calls[0].Body
	if b["phase"] != "refused" || b["repo"] != "acme/widgets" || b["pr"] != float64(7) || b["head_sha"] != "abc" ||
		b["run_id"] != float64(99) || b["attempt"] != float64(2) || b["outcome"] != "refused" || b["reason"] != "GitHub refused" {
		t.Fatalf("receipt body = %v", b)
	}
}

// A receipt the server did not store must come back as an error: the broker
// then sends no rerun ("no receipt, no rerun").
func TestCIRerunReceiptRefusalIsAnError(t *testing.T) {
	s := &ciRerunServer{receipt: func(w http.ResponseWriter, _ string) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"code":"receipt_already_claimed"}`))
	}}
	cfg := ciRerunClient(t, s).BrokerCIRerun("task-1", "acme")
	err := cfg.Receipt(context.Background(), broker.CIRerunReceipt{Phase: "started", Repo: "acme/w", PR: 1, HeadSHA: "a", RunID: 2, Attempt: 2})
	if err == nil || !strings.Contains(err.Error(), "receipt_already_claimed") {
		t.Fatalf("Receipt err = %v, want the server's refusal", err)
	}
}

func TestCIRerunConfigNeedsAClientAndTask(t *testing.T) {
	var c *Client
	if cfg := c.BrokerCIRerun("task-1", "acme"); cfg != nil {
		t.Fatalf("nil client built %+v", cfg)
	}
	if cfg := NewClient("http://x").BrokerCIRerun("", "acme"); cfg != nil {
		t.Fatalf("empty task built %+v", cfg)
	}
}

func TestCIRerunOwner(t *testing.T) {
	for in, want := range map[string]string{
		"https://github.com/Acme/widgets.git": "acme",
		"https://GITHUB.COM/o/r.git":          "o",
		"https://github.com/acme/widgets":     "acme",
		"git@github.com:acme/widgets.git":     "acme",
		"https://example.com/x":               "",
	} {
		if got := ciRerunOwner(in); got != want {
			t.Errorf("ciRerunOwner(%q) = %q, want %q", in, got, want)
		}
	}
}

// ciRerunSocketCall posts to the broker's /ci-rerun and returns status and body.
func ciRerunSocketCall(t *testing.T, socket string) (int, string) {
	t.Helper()
	hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}}
	resp, err := hc.Post("http://broker/ci-rerun", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("POST /ci-rerun: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// ciRerunGitHub fronts the gatesuite GitHub (token mint and revoke) with the
// pull request and workflow-run endpoints of one failed run on PR 5.
func ciRerunGitHub(t *testing.T, gh *gatesuite.GitHub, reran *atomic.Int32) *httptest.Server {
	t.Helper()
	upstream, err := url.Parse(gh.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	pr := `{"number":5,"html_url":"https://github.com/o/r/pull/5","state":"open","head":{"ref":"agent/x/t1","sha":"s1","repo":{"id":42}}}`
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/o/r/pulls", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("[" + pr + "]")) })
	mux.HandleFunc("GET /repos/o/r/pulls/5", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(pr)) })
	mux.HandleFunc("GET /repos/o/r/actions/runs", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"workflow_runs":[{"id":1001,"name":"ci","head_sha":"s1","status":"completed","conclusion":"failure","run_attempt":1}]}`))
	})
	mux.HandleFunc("POST /repos/o/r/actions/runs/1001/rerun-failed-jobs", func(w http.ResponseWriter, _ *http.Request) {
		reran.Add(1)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("{}"))
	})
	mux.Handle("/", proxy)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// startRunBrokerForCI launches a run broker over a fake GitHub that holds one
// failed run on PR 5, then pins it through the production checkout hook
// (Daemon.startRunBroker) on a real checkout of o/r. tokenSource is the
// daemon's configured token source; client is its server client.
func startRunBrokerForCI(t *testing.T, client *Client, tokenSource string, reran *atomic.Int32) *runBroker {
	t.Helper()
	realGit := "/usr/bin/git" // not PATH's git: a host wrapper may need credentials
	if _, err := os.Stat(realGit); err != nil {
		t.Skip("no /usr/bin/git")
	}
	gh := gatesuite.NewGitHub(t, gatesuite.GitHubOptions{Repos: map[string]int64{"o/r": 42}})
	bc := brokerTestConfig(t, gh)
	bc.APIBase = ciRerunGitHub(t, gh, reran).URL
	brokerFakeTools(t)
	multicaExe = func() (string, error) { return "/bin/true", nil }
	t.Cleanup(func() { multicaExe = os.Executable })

	root := t.TempDir()
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command(realGit, args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@x", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@x")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	bare, work := filepath.Join(root, "cache.git"), filepath.Join(root, "work")
	run(root, "init", "--bare", "-b", "main", bare)
	run(root, "clone", bare, work)
	run(work, "commit", "--allow-empty", "-m", "base")
	run(work, "push", "origin", "main")
	run(work, "checkout", "-b", "agent/x/t1")

	rb, err := applyRunBroker(sandbox.ModeOn, true, bc, nil, Task{ID: "t1"}, "", map[string]string{}, quietLog())
	if err != nil || rb == nil {
		t.Fatalf("applyRunBroker: rb=%v err=%v", rb, err)
	}
	t.Cleanup(rb.Close)
	t.Setenv("PATH", filepath.Dir(realGit)) // gitOut finds the real git
	d := &Daemon{logger: quietLog(), client: client, repoCache: fixedBare{bare: bare},
		cfg: Config{Broker: &BrokerConfig{TokenSource: tokenSource}}}
	task := activeRepoCheckoutTask{TaskID: "t1", Broker: rb, IssueIdentifier: "CHE-12698"}
	// An upper-case host: the pin's identity is lower-cased, and so must the owner be.
	req := repoCheckoutRequest{URL: "https://GITHUB.COM/o/r.git", WorkspaceID: "w", TaskID: "t1", AgentName: "E5 Engineer"}
	if err := d.startRunBroker(context.Background(), task, req, &repocache.WorktreeResult{Path: work, BranchName: "agent/x/t1"}); err != nil {
		t.Fatalf("startRunBroker: %v", err)
	}
	if !rb.isPinned("https://github.com/o/r.git") {
		t.Fatal("the checkout did not pin the broker")
	}
	return rb
}

// Without a config the pin refuses with ci_rerun_unavailable (slice 1, inert).
func TestRunBrokerPinWithoutCIRerunRefusesAsUnavailable(t *testing.T) {
	var reran atomic.Int32
	rb := startRunBrokerForCI(t, NewClient("http://127.0.0.1:1"), "", &reran) // a local-key run
	code, body := ciRerunSocketCall(t, rb.Socket)
	if code != http.StatusServiceUnavailable || !strings.Contains(body, "ci_rerun_unavailable") {
		t.Fatalf("POST /ci-rerun = %d %q, want 503 ci_rerun_unavailable", code, body)
	}
}

// The pin carries the config: the broker no longer answers "unavailable" and
// the call reaches the daemon's budget endpoint of the server.
func TestRunBrokerPinCarriesCIRerunConfig(t *testing.T) {
	s := &ciRerunServer{reserve: func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"code":"github_budget_deferred"}`))
	}}
	var reran atomic.Int32
	rb := startRunBrokerForCI(t, ciRerunClient(t, s), "server", &reran)
	code, body := ciRerunSocketCall(t, rb.Socket)
	if strings.Contains(body, "ci_rerun_unavailable") || code != http.StatusTooManyRequests {
		t.Fatalf("POST /ci-rerun = %d %q, want the budget refusal (429), not unavailable", code, body)
	}
	if got := s.paths(); len(got) != 1 || got[0] != "/api/daemon/tasks/t1/github-budget/reservations" {
		t.Fatalf("server calls = %v, want one reserve", got)
	}
}

// The whole path: a failed run of the task's PR is rerun through the broker, the
// shared budget is reserved, rechecked and settled, and the receipt is stored
// as started and then completed, all by calls to the server.
func TestRunBrokerCIRerunWritesReceiptAndSettlesBudget(t *testing.T) {
	s := &ciRerunServer{}
	var reran atomic.Int32
	rb := startRunBrokerForCI(t, ciRerunClient(t, s), "server", &reran)
	code, body := ciRerunSocketCall(t, rb.Socket)
	if code != http.StatusOK {
		t.Fatalf("POST /ci-rerun = %d %s, want 200", code, body)
	}
	if reran.Load() != 1 {
		t.Fatalf("GitHub saw %d reruns, want 1", reran.Load())
	}
	base := "/api/daemon/tasks/t1"
	want := []string{
		base + "/github-budget/reservations",
		base + "/github-budget/reservations/rsv-1/recheck",
		base + "/ci-rerun-receipts",
		base + "/ci-rerun-receipts",
		base + "/github-budget/reservations/rsv-1/complete",
	}
	if got := s.paths(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("server calls = %v, want %v", got, want)
	}
	started, completed := s.calls[2].Body, s.calls[3].Body
	if started["phase"] != "started" || completed["phase"] != "completed" || completed["outcome"] != "rerun" {
		t.Fatalf("receipts = %v then %v", started, completed)
	}
	for _, b := range []map[string]any{started, completed} {
		if b["repo"] != "o/r" || b["pr"] != float64(5) || b["head_sha"] != "s1" || b["run_id"] != float64(1001) || b["attempt"] != float64(2) {
			t.Fatalf("receipt body = %v", b)
		}
	}
}

// A receipt the server refuses stops the rerun: nothing reaches GitHub, and the
// reservation is released.
func TestRunBrokerCIRerunSendsNothingWithoutAReceipt(t *testing.T) {
	s := &ciRerunServer{receipt: func(w http.ResponseWriter, _ string) {
		w.WriteHeader(http.StatusInternalServerError)
	}}
	var reran atomic.Int32
	rb := startRunBrokerForCI(t, ciRerunClient(t, s), "server", &reran)
	code, body := ciRerunSocketCall(t, rb.Socket)
	if code == http.StatusOK || reran.Load() != 0 {
		t.Fatalf("POST /ci-rerun = %d %s with %d reruns, want a refusal and none", code, body, reran.Load())
	}
}

// The daemon hands a server-token run the config and a local-key run none.
func TestDaemonCIRerunConfigFollowsTokenSource(t *testing.T) {
	d := &Daemon{client: NewClient("http://x"), cfg: Config{Broker: &BrokerConfig{TokenSource: "server"}}}
	if d.ciRerunConfig("t1", "https://github.com/o/r.git") == nil {
		t.Fatal("a server token source run got no CIRerunConfig")
	}
	d.cfg.Broker = &BrokerConfig{}
	if d.ciRerunConfig("t1", "https://github.com/o/r.git") != nil {
		t.Fatal("a local-key run got a CIRerunConfig the server cannot back")
	}
	d.cfg.Broker = nil
	if d.ciRerunConfig("t1", "https://github.com/o/r.git") != nil {
		t.Fatal("a run with no broker got a CIRerunConfig")
	}
}
