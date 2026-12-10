package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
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
