package handler

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
)

// The real `multica` binary against the real handlers and Postgres, with the
// owner's browser played by the test (CHE-13172). Only the auth middleware is
// replaced: a bearer word picks the actor source the real middleware would stamp.

func cliActorSources(owner string) func(http.Handler) http.Handler {
	sources := map[string]string{"Bearer pat": "pat", "Bearer session": "interactive_jwt", "Bearer mat_task": "task_token"}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.Header.Del("X-Actor-Source")
			if source, ok := sources[r.Header.Get("Authorization")]; ok {
				r.Header.Set("X-Actor-Source", source)
				r.Header.Set("X-User-ID", owner)
			}
			next.ServeHTTP(w, r)
		})
	}
}

func (p pendingChange) cliServer() *httptest.Server {
	router := chi.NewRouter()
	router.Use(cliActorSources(p.owner))
	h := p.handler
	base := "/api/workspaces/{id}"
	router.Get(base+"/protected-path-policies/{name}", h.GetProtectedPathPolicy)
	router.Post(base+"/protected-path-policies/{name}/changes", h.OpenProtectedPathPolicyChange)
	router.Get(base+"/protected-path-policy-changes/{changeId}", h.GetProtectedPathPolicyChange)
	router.Post(base+"/protected-path-policy-changes/{changeId}/cancel", h.CancelProtectedPathPolicyChange)
	server := httptest.NewServer(router)
	p.test.Cleanup(server.Close)
	return server
}

func buildCLI(test *testing.T) string {
	test.Helper()
	binary := filepath.Join(test.TempDir(), "multica")
	build := exec.Command("go", "build", "-o", binary, "../../cmd/multica")
	if out, err := build.CombinedOutput(); err != nil {
		test.Fatalf("build the CLI: %v\n%s", err, out)
	}
	return binary
}

// runCLI starts `multica guard protected-paths <args>` with a clean environment.
func (p pendingChange) runCLI(binary, serverURL, token string, args ...string) (*exec.Cmd, *strings.Builder) {
	p.test.Helper()
	cmd := exec.Command(binary, append([]string{"guard", "protected-paths"}, args...)...)
	home := p.test.TempDir()
	cmd.Dir = home // away from any agent task marker above the repository
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + home, "MULTICA_SERVER_URL=" + serverURL,
		"MULTICA_WORKSPACE_ID=" + p.workspace, "MULTICA_TOKEN=" + token, "MULTICA_APP_URL=https://app.example.test",
	}
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		p.test.Fatal(err)
	}
	return cmd, &out
}

// pendingFor waits for the change the CLI opened, as the owner's browser would see it listed.
func (p pendingChange) pendingFor(name string, cli *strings.Builder) changeView {
	p.test.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		var id string
		dbfx.QueryRow(p.test, `SELECT COALESCE((SELECT id::text FROM protected_path_policy_change WHERE workspace_id = $1 AND name = $2 AND status = 'pending' ORDER BY created_at DESC LIMIT 1), '')`, p.workspace, name).Scan(&id)
		if id != "" {
			return p.poll(id, "pat")
		}
		time.Sleep(50 * time.Millisecond)
	}
	p.test.Fatalf("the CLI never opened a change; its output:\n%s", cli)
	return changeView{}
}

func waitExit(test *testing.T, cmd *exec.Cmd) error {
	test.Helper()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case <-time.After(30 * time.Second):
		_ = cmd.Process.Kill()
		test.Fatal("the CLI did not exit")
		return nil
	}
}

func TestProtectedPathsCLIWaitsForTheOwnerInTheBrowser(test *testing.T) {
	if testing.Short() {
		test.Skip("builds the CLI")
	}
	binary := buildCLI(test)

	test.Run("owner signs", func(test *testing.T) {
		p := newPendingChange(test)
		server := p.cliServer()
		cmd, out := p.runCLI(binary, server.URL, "pat", "set", "--output", "json", "--timeout", "30s", ".github/**", "skills/**")
		change := p.pendingFor("default", out)
		if got := p.stored("default"); got != "" {
			test.Fatalf("stored = %q before the owner signed", got)
		}
		time.Sleep(300 * time.Millisecond)
		if cmd.ProcessState != nil {
			test.Fatalf("the CLI exited before the owner signed:\n%s", out)
		}
		p.signAndApprove(change.ID, http.StatusOK)
		if err := waitExit(test, cmd); err != nil {
			test.Fatalf("CLI after a signed change: %v\n%s", err, out)
		}
		if got := p.stored("default"); got != ".github/**,skills/**" {
			test.Fatalf("stored = %q, want the signed patterns", got)
		}
		mustContain(test, out.String(), change.ID)
		test.Logf("CLI output after the owner signed:\n%s", out)
	})

	test.Run("owner rejects", func(test *testing.T) {
		p := newPendingChange(test)
		server := p.cliServer()
		cmd, out := p.runCLI(binary, server.URL, "pat", "set", "--timeout", "30s", ".github/**")
		change := p.pendingFor("default", out)
		p.callChange(p.handler.RejectProtectedPathPolicyChange, http.MethodPost, change.ID, "/reject", p.owner, "interactive_jwt", nil, http.StatusOK)
		if err := waitExit(test, cmd); err == nil {
			test.Fatalf("CLI exited 0 after a rejection:\n%s", out)
		}
		mustContain(test, out.String(), "rejected")
		if got := p.stored("default"); got != "" {
			test.Fatalf("stored = %q, want it untouched", got)
		}
		test.Logf("CLI output after the owner rejected:\n%s", out)
	})

	test.Run("nobody signs in time", func(test *testing.T) {
		p := newPendingChange(test)
		server := p.cliServer()
		cmd, out := p.runCLI(binary, server.URL, "pat", "set", "--timeout", "3s", ".github/**")
		change := p.pendingFor("default", out)
		if err := waitExit(test, cmd); err == nil {
			test.Fatalf("CLI exited 0 after the timeout:\n%s", out)
		}
		mustContain(test, out.String(), "timed out")
		// The server ends the change at the CLI's deadline; the CLI's cancel may land first or second.
		if polled := p.poll(change.ID, "pat"); polled.Status != "cancelled" && polled.Status != "expired" {
			test.Fatalf("change status = %q, want the timed-out change ended", polled.Status)
		}
		// A challenge issued earlier cannot be spent on the cancelled change.
		p.challengeChange(change.ID, http.StatusConflict)
		if got := p.stored("default"); got != "" {
			test.Fatalf("stored = %q, want it untouched", got)
		}
		test.Logf("CLI output after the timeout:\n%s", out)
	})

	test.Run("an agent credential cannot open a change", func(test *testing.T) {
		p := newPendingChange(test)
		server := p.cliServer()
		cmd, out := p.runCLI(binary, server.URL, "mat_task", "set", "--timeout", "3s", ".github/**")
		if err := waitExit(test, cmd); err == nil {
			test.Fatalf("CLI exited 0 with an agent credential:\n%s", out)
		}
		var rows int
		dbfx.QueryRow(test, `SELECT count(*) FROM protected_path_policy_change WHERE workspace_id = $1`, p.workspace).Scan(&rows)
		if rows != 0 || p.stored("default") != "" {
			test.Fatalf("an agent credential opened %d changes, stored %q", rows, p.stored("default"))
		}
		test.Logf("CLI output with an agent credential:\n%s", out)
	})
}
