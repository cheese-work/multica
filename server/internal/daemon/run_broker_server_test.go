package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/broker"
)

func TestServerTokenSourceRequestsTaskScopedToken(t *testing.T) {
	expires := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	var gotPath, gotAuth string
	var gotBody struct {
		TaskID        string                `json:"task_id"`
		LaunchPath    string                `json:"launch_path"`
		RepoID        int64                 `json:"repo_id"`
		Permissions   map[string]string     `json:"permissions"`
		DaemonSandbox daemonSandboxMetadata `json:"daemon_sandbox"`
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth = r.URL.Path, r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"token": "installation-token", "expires_at": expires, "bot_login": "c00-multicado[bot]"})
	}))
	defer server.Close()
	client := &Client{baseURL: server.URL, client: server.Client()}
	source := &serverTokenSource{client: client, daemonToken: "daemon-token", taskID: "task/one"}
	source.launchPath = "/runs/task-one/worktree"
	source.daemonSandbox = daemonSandboxMetadata{Mode: "on", Isolated: true, Broker: "ready", UnsandboxedPaths: []string{}}
	permissions := map[string]string{"contents": "write", "pull_requests": "write"}
	token, actualExpiry, botLogin, err := source.Mint(context.Background(), 42, permissions)
	if err != nil {
		t.Fatal(err)
	}
	if token != "installation-token" || !actualExpiry.Equal(expires) {
		t.Fatalf("Mint = (%q, %v), want token and expiry from server", token, actualExpiry)
	}
	wantIdentity := broker.GitIdentity{Name: "c00-multicado[bot]", Email: "c00-multicado[bot]@users.noreply.github.com"}
	if botLogin != wantIdentity {
		t.Fatalf("Mint Git identity = %+v, want %+v", botLogin, wantIdentity)
	}
	if gotPath != "/api/daemon/tasks/task/one/github/token" || gotAuth != "Bearer daemon-token" {
		t.Fatalf("request path/auth = %q / %q", gotPath, gotAuth)
	}
	if gotBody.TaskID != "task/one" || gotBody.LaunchPath != "/runs/task-one/worktree" || gotBody.RepoID != 42 || !reflect.DeepEqual(gotBody.Permissions, permissions) {
		t.Fatalf("request body = %+v", gotBody)
	}
	wantSandbox := daemonSandboxMetadata{Mode: "on", Isolated: true, Broker: "ready", UnsandboxedPaths: []string{}}
	if !reflect.DeepEqual(gotBody.DaemonSandbox, wantSandbox) {
		t.Fatalf("daemon_sandbox = %+v, want %+v", gotBody.DaemonSandbox, wantSandbox)
	}
}

func TestServerTokenSourceReturnsServerRefusalWithoutFallback(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "sandbox metadata is not ready", http.StatusForbidden)
	}))
	defer server.Close()
	source := &serverTokenSource{client: &Client{baseURL: server.URL, client: server.Client()}, daemonToken: "daemon-token", taskID: "task"}
	source.launchPath = "/runs/task/worktree"
	source.daemonSandbox = daemonSandboxMetadata{Mode: "on", Isolated: true, Broker: "ready", UnsandboxedPaths: []string{}}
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
				launchPath: "/runs/task/worktree", daemonSandbox: daemonSandboxMetadata{Mode: "on", Isolated: true, Broker: "ready"}}
			if _, _, _, err := source.Mint(context.Background(), 42, map[string]string{"contents": "read"}); err == nil || !strings.Contains(err.Error(), "bot login") {
				t.Fatalf("Mint error = %v, want missing or invalid bot login refusal", err)
			}
		})
	}
}

func TestServerTokenSourceConcurrentLaunchPathAndMint(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"token": "installation-token", "expires_at": time.Now().Add(time.Hour), "bot_login": "c00-multicado[bot]"})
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
