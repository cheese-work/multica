package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/pflag"

	"github.com/multica-ai/multica/server/internal/cli"
)

// The raw token below is a fixture. The tests assert it reaches the --out file
// and nothing else.
const testRawToken = "mul_fixturetokenvalue0123456789abcdef"

// resetAuthTokenFlags returns every flag under `auth token` to its default.
// cobra keeps flag values on the package-level commands between Execute calls.
func resetAuthTokenFlags() {
	for _, c := range []interface{ Flags() *pflag.FlagSet }{
		authTokenCreateCmd, authTokenListCmd, authTokenRevokeCmd,
	} {
		c.Flags().VisitAll(func(f *pflag.Flag) {
			if sv, ok := f.Value.(pflag.SliceValue); ok {
				_ = sv.Replace(nil)
			} else {
				_ = f.Value.Set(f.DefValue)
			}
			f.Changed = false
		})
	}
}

// tokenServer is a fake /api/tokens endpoint. It records requests and answers
// create with the given status.
type tokenServer struct {
	*httptest.Server
	mu           sync.Mutex
	requests     []string
	lastCreate   map[string]any
	lastAuth     string
	deleteStatus int
}

func newTokenServer(t *testing.T, createStatus int, createBody string) *tokenServer {
	t.Helper()
	ts := &tokenServer{}
	ts.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ts.mu.Lock()
		ts.requests = append(ts.requests, r.Method+" "+r.URL.Path)
		ts.lastAuth = r.Header.Get("Authorization")
		ts.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/tokens":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			ts.mu.Lock()
			ts.lastCreate = body
			ts.mu.Unlock()
			w.WriteHeader(createStatus)
			fmt.Fprint(w, createBody)
		case r.Method == http.MethodGet && r.URL.Path == "/api/tokens":
			fmt.Fprint(w, `[{"id":"11111111-1111-1111-1111-111111111111","name":"ci-read","token_prefix":"mul_fixture0","expires_at":"2027-03-01T00:00:00Z","last_used_at":null,"created_at":"2026-12-01T00:00:00Z","scopes":["issues:read"]},{"id":"22222222-2222-2222-2222-222222222222","name":"cli-login","token_prefix":"mul_login000","expires_at":null,"last_used_at":"2026-12-02T03:04:05Z","created_at":"2026-11-01T00:00:00Z","scopes":[]}]`)
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/tokens/"):
			ts.mu.Lock()
			delStatus := ts.deleteStatus
			ts.mu.Unlock()
			if delStatus == 0 {
				delStatus = http.StatusNoContent
			}
			w.WriteHeader(delStatus)
			if delStatus >= 400 {
				fmt.Fprint(w, `{"error":"revoke failed"}`)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(ts.Close)
	return ts
}

func createdBody(token string) string {
	return fmt.Sprintf(`{"id":"11111111-1111-1111-1111-111111111111","name":"ci-read","token_prefix":"mul_fixture0","expires_at":"2027-03-01T00:00:00Z","last_used_at":null,"created_at":"2026-12-01T00:00:00Z","scopes":["issues:read"],"token":%q}`, token)
}

// runAuthToken runs `multica auth token <args>` through the real root command
// and returns what it wrote to stdout and stderr, plus the formatted error the
// top-level handler would print.
func runAuthToken(t *testing.T, serverURL string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	t.Setenv("MULTICA_TOKEN", "mul_loginfixture_for_tests")
	t.Setenv("MULTICA_SERVER_URL", serverURL)
	t.Setenv("LC_ALL", "C")
	resetAuthTokenFlags()
	t.Cleanup(func() { rootCmd.SetArgs(nil); resetAuthTokenFlags() })

	errCap := captureStderr(t)
	defer errCap.restore()

	var runErr error
	out, _ := captureStdout(t, func() error {
		var cobraOut bytes.Buffer
		rootCmd.SetOut(&cobraOut)
		rootCmd.SetErr(&cobraOut)
		rootCmd.SetArgs(append([]string{"auth", "token"}, args...))
		runErr = rootCmd.Execute()
		// cobra usage/help text goes to cobraOut; fold it into stdout so the
		// leak assertions cover it too.
		_, _ = io.WriteString(os.Stdout, cobraOut.String())
		return nil
	})
	errCap.restore()
	stderr = errCap.read()
	if runErr != nil {
		// What main() prints for a failing command.
		stderr += cli.FormatError(runErr, false)
	}
	return out, stderr, runErr
}

func TestAuthTokenCreateWritesTokenOnlyToFile(t *testing.T) {
	srv := newTokenServer(t, http.StatusCreated, createdBody(testRawToken))
	outPath := filepath.Join(t.TempDir(), "issues-read.token")

	stdout, stderr, err := runAuthToken(t, srv.URL, "create",
		"--name", "ci-read", "--scope", "issues:read", "--expires-in-days", "90", "--out", outPath)
	if err != nil {
		t.Fatalf("create: %v\nstderr: %s", err, stderr)
	}

	if strings.Contains(stdout, testRawToken) || strings.Contains(stderr, testRawToken) {
		t.Fatalf("raw token leaked\nstdout: %q\nstderr: %q", stdout, stderr)
	}
	got, readErr := os.ReadFile(outPath)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if strings.TrimSpace(string(got)) != testRawToken {
		t.Fatalf("token file = %q, want the raw token", got)
	}
	if runtime.GOOS != "windows" {
		info, _ := os.Stat(outPath)
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("token file mode = %o, want 0600", info.Mode().Perm())
		}
	}
	for _, want := range []string{"11111111-1111-1111-1111-111111111111", "mul_fixture0", "issues:read", "2027-03-01T00:00:00Z", outPath} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout missing %q:\n%s", want, stdout)
		}
	}

	srv.mu.Lock()
	defer srv.mu.Unlock()
	if srv.lastCreate["name"] != "ci-read" {
		t.Errorf("request name = %v", srv.lastCreate["name"])
	}
	if d, _ := srv.lastCreate["expires_in_days"].(float64); d != 90 {
		t.Errorf("request expires_in_days = %v, want 90", srv.lastCreate["expires_in_days"])
	}
	scopes, _ := srv.lastCreate["scopes"].([]any)
	if len(scopes) != 1 || scopes[0] != "issues:read" {
		t.Errorf("request scopes = %v", srv.lastCreate["scopes"])
	}
}

func TestAuthTokenCreateRepeatableScope(t *testing.T) {
	srv := newTokenServer(t, http.StatusCreated, createdBody(testRawToken))
	outPath := filepath.Join(t.TempDir(), "t")
	_, stderr, err := runAuthToken(t, srv.URL, "create", "--name", "n",
		"--scope", "issues:read", "--scope", "decisions:read", "--expires-in-days", "30", "--out", outPath)
	if err != nil {
		t.Fatalf("create: %v\n%s", err, stderr)
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	scopes, _ := srv.lastCreate["scopes"].([]any)
	if len(scopes) != 2 || scopes[0] != "issues:read" || scopes[1] != "decisions:read" {
		t.Fatalf("request scopes = %v, want both scopes in order", srv.lastCreate["scopes"])
	}
}

func TestAuthTokenCreateRefusesExistingOutFile(t *testing.T) {
	srv := newTokenServer(t, http.StatusCreated, createdBody(testRawToken))
	outPath := filepath.Join(t.TempDir(), "existing.token")
	const original = "do not overwrite me\n"
	if err := os.WriteFile(outPath, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, err := runAuthToken(t, srv.URL, "create",
		"--name", "n", "--scope", "issues:read", "--expires-in-days", "90", "--out", outPath)
	if err == nil {
		t.Fatalf("expected an error for an existing --out file\nstdout: %s", stdout)
	}
	if !strings.Contains(stderr, "already exists") {
		t.Errorf("error should say the file already exists, got: %q", stderr)
	}
	got, _ := os.ReadFile(outPath)
	if string(got) != original {
		t.Fatalf("existing file changed: %q", got)
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	for _, r := range srv.requests {
		if r == "POST /api/tokens" {
			t.Fatalf("a token was minted although the output file was refused: %v", srv.requests)
		}
	}
}

func TestAuthTokenCreateServerErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"unknown scope", http.StatusBadRequest, `{"error":"unknown scope: bogus:scope"}`, "unknown scope: bogus:scope"},
		{"machine credential", http.StatusForbidden, `{"error":"this action requires a human account"}`, "this action requires a human account"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTokenServer(t, tc.status, tc.body)
			outPath := filepath.Join(t.TempDir(), "t")
			stdout, stderr, err := runAuthToken(t, srv.URL, "create",
				"--name", "n", "--scope", "bogus:scope", "--expires-in-days", "90", "--out", outPath)
			if err == nil {
				t.Fatalf("expected an error\nstdout: %s", stdout)
			}
			if !strings.Contains(stderr, tc.want) {
				t.Errorf("error should show the server message %q, got: %q", tc.want, stderr)
			}
			if _, statErr := os.Stat(outPath); !os.IsNotExist(statErr) {
				t.Errorf("a failed mint must not leave a token file behind (stat err = %v)", statErr)
			}
		})
	}
}

func TestAuthTokenCreateRefusesNonPositiveExpiry(t *testing.T) {
	for _, days := range []string{"0", "-1"} {
		t.Run(days, func(t *testing.T) {
			srv := newTokenServer(t, http.StatusCreated, createdBody(testRawToken))
			outPath := filepath.Join(t.TempDir(), "t")
			_, stderr, err := runAuthToken(t, srv.URL, "create",
				"--name", "n", "--scope", "issues:read", "--expires-in-days", days, "--out", outPath)
			if err == nil {
				t.Fatal("expected --expires-in-days " + days + " to be refused")
			}
			if !strings.Contains(stderr, "--expires-in-days") {
				t.Errorf("error should name the flag, got: %q", stderr)
			}
			if _, statErr := os.Stat(outPath); !os.IsNotExist(statErr) {
				t.Errorf("no file may be created (stat err = %v)", statErr)
			}
			srv.mu.Lock()
			defer srv.mu.Unlock()
			if len(srv.requests) != 0 {
				t.Errorf("no request may reach the server, got %v", srv.requests)
			}
		})
	}
}

func TestAuthTokenCreateRequiresOutAndName(t *testing.T) {
	srv := newTokenServer(t, http.StatusCreated, createdBody(testRawToken))
	_, stderr, err := runAuthToken(t, srv.URL, "create", "--name", "n", "--scope", "issues:read")
	if err == nil || !strings.Contains(stderr, "out") {
		t.Fatalf("--out is required; err=%v stderr=%q", err, stderr)
	}
	_, stderr, err = runAuthToken(t, srv.URL, "create", "--scope", "issues:read", "--out", filepath.Join(t.TempDir(), "t"))
	if err == nil || !strings.Contains(stderr, "name") {
		t.Fatalf("--name is required; err=%v stderr=%q", err, stderr)
	}
}

func TestAuthTokenListPrintsColumnsWithoutSecrets(t *testing.T) {
	srv := newTokenServer(t, http.StatusCreated, createdBody(testRawToken))
	stdout, stderr, err := runAuthToken(t, srv.URL, "list")
	if err != nil {
		t.Fatalf("list: %v\n%s", err, stderr)
	}
	for _, want := range []string{
		"ID", "NAME", "PREFIX", "SCOPES", "EXPIRES", "LAST USED",
		"11111111-1111-1111-1111-111111111111", "ci-read", "mul_fixture0", "issues:read", "2027-03-01T00:00:00Z",
		"22222222-2222-2222-2222-222222222222", "never", "2026-12-02T03:04:05Z",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("list output missing %q:\n%s", want, stdout)
		}
	}
}

func TestAuthTokenRevokeCallsDelete(t *testing.T) {
	srv := newTokenServer(t, http.StatusCreated, createdBody(testRawToken))
	const id = "22222222-2222-2222-2222-222222222222"
	stdout, stderr, err := runAuthToken(t, srv.URL, "revoke", id)
	if err != nil {
		t.Fatalf("revoke: %v\n%s", err, stderr)
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if len(srv.requests) != 1 || srv.requests[0] != "DELETE /api/tokens/"+id {
		t.Fatalf("requests = %v", srv.requests)
	}
	if !strings.Contains(stdout+stderr, id) {
		t.Errorf("revoke should confirm the id, got stdout=%q stderr=%q", stdout, stderr)
	}
}

func TestAuthTokenRevokeRequiresID(t *testing.T) {
	srv := newTokenServer(t, http.StatusCreated, createdBody(testRawToken))
	if _, _, err := runAuthToken(t, srv.URL, "revoke"); err == nil {
		t.Fatal("revoke without an id must fail")
	}
}

func TestAuthTokenFailsClosedInTaskContext(t *testing.T) {
	srv := newTokenServer(t, http.StatusCreated, createdBody(testRawToken))
	t.Setenv("MULTICA_AGENT_ID", "agent-test")
	t.Setenv("MULTICA_TASK_ID", "task-test")
	t.Setenv("MULTICA_TASK_CONFIG_ROOT", filepath.Join(t.TempDir(), "task-multica"))
	outPath := filepath.Join(t.TempDir(), "t")
	_, stderr, err := runAuthToken(t, srv.URL, "create",
		"--name", "n", "--scope", "issues:read", "--expires-in-days", "90", "--out", outPath)
	if err == nil || !strings.Contains(stderr, "not available inside a daemon-managed task") {
		t.Fatalf("expected task-context refusal, err=%v stderr=%q", err, stderr)
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if len(srv.requests) != 0 {
		t.Fatalf("no request may be sent from a task context, got %v", srv.requests)
	}
}

func TestAuthTokenProfileFlagSelectsStoredCredential(t *testing.T) {
	srv := newTokenServer(t, http.StatusCreated, createdBody(testRawToken))
	redirectTestHome(t, t.TempDir())
	profile := "token-test-profile"
	cfg := cli.CLIConfig{ServerURL: srv.URL, Token: "mul_profilefixture_for_tests"}
	if err := cli.SaveCLIConfigForProfile(cfg, profile); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MULTICA_TOKEN", "")
	t.Setenv("MULTICA_SERVER_URL", "")
	resetAuthTokenFlags()
	t.Cleanup(func() { rootCmd.SetArgs(nil); resetAuthTokenFlags() })
	errCap := captureStderr(t)
	defer errCap.restore()
	_, _ = captureStdout(t, func() error {
		rootCmd.SetArgs([]string{"auth", "token", "list", "--profile", profile})
		return rootCmd.Execute()
	})
	errCap.restore()

	srv.mu.Lock()
	defer srv.mu.Unlock()
	if srv.lastAuth != "Bearer mul_profilefixture_for_tests" {
		t.Fatalf("--profile credential not used; Authorization = %q", srv.lastAuth)
	}
}

func TestAuthTokenCreateWriteFailureRollsBack(t *testing.T) {
	for _, tc := range []struct {
		name         string
		deleteStatus int
		wantErrText  string
	}{
		{
			name:         "revoke succeeds",
			deleteStatus: http.StatusNoContent,
			wantErrText:  "the new token was revoked",
		},
		{
			name:         "revoke fails",
			deleteStatus: http.StatusInternalServerError,
			wantErrText:  "could not revoke token 11111111-1111-1111-1111-111111111111",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTokenServer(t, http.StatusCreated, createdBody(testRawToken))
			srv.deleteStatus = tc.deleteStatus

			origWrite := writeAuthTokenFile
			t.Cleanup(func() { writeAuthTokenFile = origWrite })
			writeAuthTokenFile = func(f *os.File, _ string) error {
				_, _ = f.WriteString("mul_partial")
				return errors.New("simulated disk full")
			}

			outPath := filepath.Join(t.TempDir(), "rollback.token")
			stdout, stderr, err := runAuthToken(t, srv.URL, "create",
				"--name", "ci-read", "--scope", "issues:read", "--expires-in-days", "90", "--out", outPath)
			if err == nil {
				t.Fatalf("expected write failure error\nstdout: %s", stdout)
			}
			if strings.Contains(stdout, testRawToken) || strings.Contains(stderr, testRawToken) {
				t.Fatalf("raw token leaked on rollback\nstdout: %q\nstderr: %q", stdout, stderr)
			}
			for _, want := range []string{"simulated disk full", tc.wantErrText} {
				if !strings.Contains(stderr, want) {
					t.Errorf("stderr missing %q, got: %q", want, stderr)
				}
			}
			if _, statErr := os.Stat(outPath); !os.IsNotExist(statErr) {
				t.Errorf("partial token file must be removed after write failure (stat err = %v)", statErr)
			}

			srv.mu.Lock()
			reqs := append([]string(nil), srv.requests...)
			srv.mu.Unlock()
			const wantDelete = "DELETE /api/tokens/11111111-1111-1111-1111-111111111111"
			if len(reqs) != 2 || reqs[0] != "POST /api/tokens" || reqs[1] != wantDelete {
				t.Fatalf("requests = %v, want [POST /api/tokens %s]", reqs, wantDelete)
			}
		})
	}
}
