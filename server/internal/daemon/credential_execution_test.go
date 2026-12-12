package daemon

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/pkg/credentialexec"
)

func TestCredentialExclusiveDaemonRefusesBeforePreparation(test *testing.T) {
	task := Task{
		ID: "00000000-0000-4000-8000-000000000001", WorkspaceID: "00000000-0000-4000-8000-000000000002",
		AgentID: "00000000-0000-4000-8000-000000000005", Agent: &AgentData{ID: "00000000-0000-4000-8000-000000000005"},
		RequireCredentialIsolation: true,
	}
	daemon := &Daemon{}
	if _, err := daemon.runTask(context.Background(), task, "codex", 0, nil); err == nil || !strings.Contains(err.Error(), "authenticated") {
		test.Fatalf("missing binding: %v", err)
	}
	task.CredentialExecutionBinding = &credentialexec.Binding{TaskID: task.ID, WorkspaceID: task.WorkspaceID, OwnerID: "00000000-0000-4000-8000-000000000003"}
	if _, err := daemon.runTask(context.Background(), task, "claude", 0, nil); err == nil || !strings.Contains(err.Error(), "require sandbox enforcement") {
		test.Fatalf("unenforced mediated path: %v", err)
	}
	task.CredentialExecutionBinding.TaskID = "00000000-0000-4000-8000-000000000004"
	if _, err := daemon.runTask(context.Background(), task, "claude", 0, nil); err == nil || !strings.Contains(err.Error(), "authenticated") {
		test.Fatalf("forged binding: %v", err)
	}
}

func TestPrepareTaskCredentialBoundaryRemovesKeysAndSelectsCredential(t *testing.T) {
	for _, tc := range []struct {
		provider, keyName, route string
		env                      map[string]string
		bearer                   bool
	}{
		{"codex", "OPENAI_API_KEY", "/v1/responses", map[string]string{"OPENAI_API_KEY": "raw-openai"}, false},
		{"claude", "ANTHROPIC_AUTH_TOKEN", "/v1/messages", map[string]string{"ANTHROPIC_AUTH_TOKEN": "raw-bearer"}, true},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			root := t.TempDir()
			forwarded := make(chan string, 1)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				forwarded <- r.URL.Path + " " + r.Header.Get("Authorization") + " " + r.Header.Get("X-Api-Key")
				w.WriteHeader(http.StatusNoContent)
			}))
			defer upstream.Close()
			baseURL := upstream.URL + "/custom"
			env := tc.env
			env[map[string]string{"codex": "OPENAI_BASE_URL", "claude": "ANTHROPIC_BASE_URL"}[tc.provider]] = baseURL
			self, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			exe := self
			binding := credentialexec.Binding{TaskID: "00000000-0000-4000-8000-000000000001", WorkspaceID: "00000000-0000-4000-8000-000000000002", OwnerID: "00000000-0000-4000-8000-000000000003"}
			boundary, err := prepareTaskCredentialBoundary(context.Background(), root, tc.provider, exe, self, binding, env)
			if err != nil {
				if errors.Is(err, credentialexec.ErrUnavailable) && strings.Contains(err.Error(), "bubblewrap missing") {
					t.Skip("credential boundary integration NOT-RUN: bubblewrap is unavailable")
				}
				t.Fatal(err)
			}
			defer boundary.Close()
			for key, value := range env {
				if (key == "OPENAI_API_KEY" || key == "ANTHROPIC_API_KEY" || key == "ANTHROPIC_AUTH_TOKEN") && value != "" && value != credentialexec.NativePlaceholder {
					t.Errorf("raw credential %s retained", key)
				}
			}
			if got := env["OPENAI_API_KEY"]; got != credentialexec.NativePlaceholder {
				t.Errorf("placeholder=%q", got)
			}
			got := boundary.GatewayEnvironment()
			if got["OPENAI_API_KEY"] != credentialexec.NativePlaceholder {
				t.Fatalf("missing gateway placeholder: %v", got)
			}
			baseName := map[string]string{"codex": "OPENAI_BASE_URL", "claude": "ANTHROPIC_BASE_URL"}[tc.provider]
			if gotBase, wantBase := env[baseName], boundary.GatewayEnvironment()[baseName]; gotBase != wantBase {
				t.Errorf("gateway URL = %q, want pinned %q", gotBase, wantBase)
			}
			transport := &http.Transport{Proxy: nil, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", boundary.GatewaySocket())
			}}
			defer transport.CloseIdleConnections()
			req, _ := http.NewRequest(http.MethodPost, "http://gateway:3129"+tc.route, nil)
			if tc.provider == "codex" {
				req.Header.Set("Authorization", "Bearer "+credentialexec.NativePlaceholder)
			} else {
				req.Header.Set("X-Api-Key", credentialexec.NativePlaceholder)
			}
			resp, err := (&http.Client{Transport: transport}).Do(req)
			if err != nil {
				t.Fatal(err)
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent {
				t.Fatalf("gateway status=%d", resp.StatusCode)
			}
			gotForward := <-forwarded
			wantAuth := "Bearer raw-openai"
			if tc.bearer {
				wantAuth = "Bearer raw-bearer"
			}
			wantAPI := ""
			if gotForward != "/custom"+tc.route+" "+wantAuth+" "+wantAPI {
				t.Errorf("upstream receipt=%q", gotForward)
			}
		})
	}
}
