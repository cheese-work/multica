package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/broker"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestServerTokenSourceRequestsTaskScopedToken(t *testing.T) {
	expires := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	var gotPath, gotAuth string
	var gotBody struct {
		TaskID        string                      `json:"task_id"`
		LaunchPath    string                      `json:"launch_path"`
		RepoID        int64                       `json:"repo_id"`
		Permissions   map[string]string           `json:"permissions"`
		DaemonSandbox protocol.DaemonSandboxState `json:"daemon_sandbox"`
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth = r.URL.Path, r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"token": "installation-token", "expires_at": expires, "bot_login": "multica-test-app[bot]"})
	}))
	defer server.Close()
	client := &Client{baseURL: server.URL, client: server.Client()}
	source := &serverTokenSource{client: client, daemonToken: "daemon-token", taskID: "task/one"}
	source.launchPath = "/runs/task-one/worktree"
	source.daemonSandbox = protocol.DaemonSandboxState{Mode: "on", Isolated: true, Broker: "ready", UnsandboxedPaths: []string{"background", "script"}}
	permissions := map[string]string{"contents": "write", "pull_requests": "write"}
	token, actualExpiry, botLogin, err := source.Mint(context.Background(), 42, permissions)
	if err != nil {
		t.Fatal(err)
	}
	if token != "installation-token" || !actualExpiry.Equal(expires) {
		t.Fatalf("Mint = (%q, %v), want token and expiry from server", token, actualExpiry)
	}
	wantIdentity := broker.GitIdentity{Name: "multica-test-app[bot]", Email: "multica-test-app[bot]@users.noreply.github.com"}
	if botLogin != wantIdentity {
		t.Fatalf("Mint Git identity = %+v, want %+v", botLogin, wantIdentity)
	}
	if gotPath != "/api/daemon/tasks/task/one/github/token" || gotAuth != "Bearer daemon-token" {
		t.Fatalf("request path/auth = %q / %q", gotPath, gotAuth)
	}
	if gotBody.TaskID != "task/one" || gotBody.LaunchPath != "/runs/task-one/worktree" || gotBody.RepoID != 42 || !reflect.DeepEqual(gotBody.Permissions, permissions) {
		t.Fatalf("request body = %+v", gotBody)
	}
	wantSandbox := protocol.DaemonSandboxState{Mode: "on", Isolated: true, Broker: "ready", UnsandboxedPaths: []string{"background", "script"}}
	if !reflect.DeepEqual(gotBody.DaemonSandbox, wantSandbox) {
		t.Fatalf("daemon_sandbox = %+v, want %+v", gotBody.DaemonSandbox, wantSandbox)
	}
}

func TestBrokerTokenSourceUsesDaemonRegistrationSandboxSnapshot(t *testing.T) {
	want := protocol.DaemonSandboxState{
		Mode: "on", Isolated: true, Broker: "ready",
		UnsandboxedPaths: []string{"background", "script"},
	}
	d := &Daemon{
		cfg:          Config{Broker: &BrokerConfig{TokenSource: "server"}},
		client:       &Client{},
		sandboxState: want,
	}
	source, ok := d.brokerTokenSource(Task{}).(*serverTokenSource)
	if !ok {
		t.Fatal("brokerTokenSource() did not return a server token source")
	}
	if got := source.daemonSandbox; !reflect.DeepEqual(got, protocol.DaemonSandboxState{
		Mode: want.Mode, Isolated: want.Isolated, Broker: want.Broker,
		UnsandboxedPaths: want.UnsandboxedPaths,
	}) {
		t.Fatalf("mint daemon_sandbox = %+v, want registration snapshot %+v", got, want)
	}
}

func TestServerTokenSourceReturnsServerRefusalWithoutFallback(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "sandbox metadata is not ready", http.StatusForbidden)
	}))
	defer server.Close()
	source := &serverTokenSource{client: &Client{baseURL: server.URL, client: server.Client()}, daemonToken: "daemon-token", taskID: "task"}
	source.launchPath = "/runs/task/worktree"
	source.daemonSandbox = protocol.DaemonSandboxState{Mode: "on", Isolated: true, Broker: "ready", UnsandboxedPaths: []string{"background", "script"}}
	_, _, _, err := source.Mint(context.Background(), 42, map[string]string{"contents": "write"})
	if err == nil || !strings.Contains(err.Error(), "sandbox metadata is not ready") {
		t.Fatalf("Mint error = %v, want the server refusal reason", err)
	}
}

func TestServerTokenSourceRequiresValidBotLogin(t *testing.T) {
	for _, login := range []string{"", "github-actions", "App Name[bot]", "a/b[bot]", "-bad[bot]"} {
		t.Run(login, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{"token": "installation-token", "expires_at": time.Now().Add(time.Hour), "bot_login": login})
			}))
			defer server.Close()
			source := &serverTokenSource{client: &Client{baseURL: server.URL, client: server.Client()}, daemonToken: "daemon-token", taskID: "task",
				launchPath: "/runs/task/worktree", daemonSandbox: protocol.DaemonSandboxState{Mode: "on", Isolated: true, Broker: "ready"}}
			if _, _, _, err := source.Mint(context.Background(), 42, map[string]string{"contents": "read"}); err == nil || !strings.Contains(err.Error(), "bot login") {
				t.Fatalf("Mint error = %v, want missing or invalid bot login refusal", err)
			}
		})
	}
}

func TestServerTokenSourceConcurrentLaunchPathAndMint(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"token": "installation-token", "expires_at": time.Now().Add(time.Hour), "bot_login": "multica-test-app[bot]"})
	}))
	defer server.Close()
	source := &serverTokenSource{
		client:      &Client{baseURL: server.URL, client: server.Client()},
		daemonToken: "daemon-token", taskID: "task",
	}
	source.setLaunchPath("/runs/initial")
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		for i := 0; i < 1000; i++ {
			source.setLaunchPath(fmt.Sprintf("/runs/%d", i))
		}
	}()
	go func() {
		defer wg.Done()
		<-start
		for i := 0; i < 100; i++ {
			if _, _, _, err := source.Mint(context.Background(), 42, map[string]string{"contents": "write"}); err != nil {
				t.Errorf("Mint: %v", err)
				return
			}
		}
	}()
	close(start)
	wg.Wait()
}

// The server answers 429 + Retry-After while the shared GitHub quota is below
// the floor. The token source must hand the broker a throttle with that wait,
// not a generic mint failure.
func TestServerTokenSourceCarriesQuotaThrottleRetryAfter(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "75")
		http.Error(w, "GitHub App quota is below the write-headroom floor", http.StatusTooManyRequests)
	}))
	defer server.Close()
	source := &serverTokenSource{client: &Client{baseURL: server.URL, client: server.Client()}, daemonToken: "daemon-token", taskID: "task",
		launchPath: "/runs/task/worktree", daemonSandbox: protocol.DaemonSandboxState{Mode: "on", Isolated: true, Broker: "ready"}}
	_, _, _, err := source.Mint(context.Background(), 42, map[string]string{"contents": "read"})
	var throttled *broker.ThrottledError
	if !errors.As(err, &throttled) || throttled.RetryAfter != 75*time.Second {
		t.Fatalf("Mint error = %v, want a *broker.ThrottledError with RetryAfter 75s", err)
	}
}

// A server that refuses a mint over GitHub's rate limit or a permission must
// reach the run as that cause, with the reset time or GitHub's message, not as
// a bare 403 or 502.
func TestServerTokenSourceRefusalKeepsUpstreamCause(t *testing.T) {
	reset := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	for name, c := range map[string]struct {
		body         string
		wantStatus   int
		wantContains []string
		wantAbsent   string
	}{
		"rate limit": {
			body:         `{"error":"GitHub App token mint failed (mint_stage=mint, upstream_status=403, upstream_reason=rate_limit)","upstream":{"status":403,"reason":"rate_limit","message":"API rate limit exceeded for installation ID 1.","reset":"` + reset.Format(time.RFC3339) + `"}}`,
			wantStatus:   http.StatusTooManyRequests,
			wantContains: []string{"github_rate_limited", reset.Format(time.RFC3339), "API rate limit exceeded"},
			wantAbsent:   "github_forbidden",
		},
		"rate limit from an older server": {
			body:         `{"error":"GitHub App token mint failed (mint_stage=mint, upstream_op=mint, upstream_status=403, upstream_reason=rate_limit)"}`,
			wantStatus:   http.StatusTooManyRequests,
			wantContains: []string{"github_rate_limited"},
			wantAbsent:   "github_forbidden",
		},
		"permission": {
			body:         `{"error":"GitHub App token mint failed (mint_stage=mint, upstream_status=403)","upstream":{"status":403,"message":"Resource not accessible by integration"}}`,
			wantStatus:   http.StatusForbidden,
			wantContains: []string{"github_forbidden", "Resource not accessible by integration"},
			wantAbsent:   "github_rate_limited",
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(c.body))
			}))
			defer srv.Close()
			source := &serverTokenSource{client: &Client{baseURL: srv.URL, client: srv.Client()}, daemonToken: "daemon-token", taskID: "task",
				launchPath: "/runs/task/worktree", daemonSandbox: protocol.DaemonSandboxState{Mode: "on", Isolated: true, Broker: "ready"}}
			dir, err := os.MkdirTemp("", "mbr-")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(dir)
			objects := filepath.Join(dir, "objects")
			sock := filepath.Join(dir, "b.sock")
			b, err := broker.New(broker.Pin{
				Repo: "42", Ref: "refs/heads/agent/x/t1", Base: "0000000000000000000000000000000000000000",
				RemoteURL: "https://github.com/o/r.git", Objects: objects, Task: "t1",
				Tokens: &broker.Tokens{Source: source}, Slug: "o/r", Bases: []string{"main"},
			}, sock, quietLog())
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()
			title := "t"
			_, err = broker.PR(context.Background(), sock, broker.PRRequest{Op: "create", Title: &title, Base: "main"})
			if err == nil {
				t.Fatal("create succeeded against a refusing server")
			}
			msg := err.Error()
			if !strings.Contains(msg, fmt.Sprintf("(%d)", c.wantStatus)) {
				t.Fatalf("error %q, want status %d", msg, c.wantStatus)
			}
			for _, want := range c.wantContains {
				if !strings.Contains(msg, want) {
					t.Fatalf("error %q, want it to contain %q", msg, want)
				}
			}
			if strings.Contains(msg, c.wantAbsent) {
				t.Fatalf("error %q must not contain %q", msg, c.wantAbsent)
			}
		})
	}
}
