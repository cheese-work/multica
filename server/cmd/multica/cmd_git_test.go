package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/broker"
)

func TestGitPushRefusals(t *testing.T) {
	t.Setenv("MULTICA_BROKER_SOCKET", "")
	for name, args := range map[string][]string{
		"force":                      {"--force"},
		"force short":                {"-f"},
		"bare lease no tracking ref": {"--force-with-lease"},
		"lease other branch":         {"--force-with-lease=main:" + strings.Repeat("a", 40)},
		"other remote":               {"https://github.com/x/y.git"},
		"delete refspec":             {"origin", ":main"},
		"no broker":                  {"origin", "HEAD"},
	} {
		t.Run(name, func(t *testing.T) {
			resetPushFlags()
			// Not rootCmd.Execute: it registers a "help" command on the shared root.
			if err := gitPushCmd.ParseFlags(args); err != nil {
				t.Fatal(err)
			}
			err := runGitPush(gitPushCmd, gitPushCmd.Flags().Args())
			if err == nil {
				t.Fatal("push was accepted")
			}
			if name == "no broker" && !strings.Contains(err.Error(), "no push broker") {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

// cobra keeps flag values between parses.
func resetPushFlags() {
	for _, f := range []string{"force", "f"} {
		_ = gitPushCmd.Flags().Set(f, "false")
	}
	_ = gitPushCmd.Flags().Set("force-with-lease", "")
}

// A well-formed lease for the checked-out branch passes flag handling and then
// stops where a run without a broker stops.
func TestGitPushLeaseReachesBroker(t *testing.T) {
	t.Setenv("MULTICA_BROKER_SOCKET", "")
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".git", "HEAD"), []byte("ref: refs/heads/agent/x/t1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	resetPushFlags()
	if err := gitPushCmd.ParseFlags([]string{"--force-with-lease=agent/x/t1:" + strings.Repeat("a", 40)}); err != nil {
		t.Fatal(err)
	}
	if err := runGitPush(gitPushCmd, nil); err == nil || !strings.Contains(err.Error(), "no push broker") {
		t.Fatalf("err = %v, want the no-broker stop", err)
	}
}

func TestGitPRNoBroker(t *testing.T) {
	t.Setenv("MULTICA_BROKER_SOCKET", "")
	if err := runGitPR(gitPRCmd, []string{"create"}); err == nil || !strings.Contains(err.Error(), "no push broker") {
		t.Fatalf("pr without a broker: %v", err)
	}
}

func TestGitReadTokenNoBroker(t *testing.T) {
	t.Setenv("MULTICA_BROKER_SOCKET", "")
	_ = gitReadTokenCmd.Flags().Set("gh-args", "false")
	if err := gitReadTokenCmd.RunE(gitReadTokenCmd, nil); err == nil || !strings.Contains(err.Error(), "no push broker") {
		t.Fatalf("read-token without a broker: %v", err)
	}
}

func TestGitReadTokenLiteralGHArgsAndCWDRemote(t *testing.T) {
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git")
	}
	t.Setenv("MULTICA_GUARD_REAL_GIT", realGit)

	sockDir, err := os.MkdirTemp("", "cgt-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "b.sock")
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer apiSrv.Close()

	b, err := broker.NewUnpinned(broker.UnpinnedConfig{
		Task: "task-cli",
		Tokens: &broker.Tokens{
			APIBase: apiSrv.URL,
			Source:  fakeCLIServerTokenSource{},
		},
		Launch: broker.LaunchAuthority{
			TaskID:       "task-cli",
			AllowedRepos: map[string]int64{"o/a": 42, "o/b": 43},
		},
	}, sock, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	// Unexpected positional args without --gh-args are refused.
	t.Setenv("MULTICA_BROKER_SOCKET", sock)
	_ = gitReadTokenCmd.Flags().Set("gh-args", "false")
	if err := gitReadTokenCmd.RunE(gitReadTokenCmd, []string{"o/a"}); err == nil || !strings.Contains(err.Error(), "--gh-args") {
		t.Fatalf("positional args without --gh-args = %v, want refusal", err)
	}

	// Literal --gh-args forwards -R o/a and selects repo 42.
	work := t.TempDir()
	t.Chdir(work)
	var out strings.Builder
	gitReadTokenCmd.SetContext(context.Background())
	gitReadTokenCmd.SetOut(&out)
	defer gitReadTokenCmd.SetOut(nil)
	if err := gitReadTokenCmd.ParseFlags([]string{"--gh-args", "--", "pr", "view", "1", "-R", "o/a"}); err != nil {
		t.Fatal(err)
	}
	if err := gitReadTokenCmd.RunE(gitReadTokenCmd, gitReadTokenCmd.Flags().Args()); err != nil {
		t.Fatalf("read-token --gh-args -R o/a failed: %v", err)
	}
	if strings.TrimSpace(out.String()) != "tok-42" {
		t.Fatalf("got token %q, want tok-42", out.String())
	}

	// CWD remote fallback picks o/b without --repo/-R.
	repoDir := filepath.Join(work, "repo-b")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if co, cerr := exec.Command(realGit, "-C", repoDir, "init", "-q").CombinedOutput(); cerr != nil {
		t.Fatalf("git init: %v\n%s", cerr, co)
	}
	if co, cerr := exec.Command(realGit, "-C", repoDir, "remote", "add", "origin", "https://github.com/o/b.git").CombinedOutput(); cerr != nil {
		t.Fatalf("git remote add: %v\n%s", cerr, co)
	}
	t.Chdir(repoDir)
	out.Reset()
	if err := gitReadTokenCmd.ParseFlags([]string{"--gh-args", "--", "pr", "view", "1"}); err != nil {
		t.Fatal(err)
	}
	if err := gitReadTokenCmd.RunE(gitReadTokenCmd, gitReadTokenCmd.Flags().Args()); err != nil {
		t.Fatalf("read-token cwd remote failed: %v", err)
	}
	if strings.TrimSpace(out.String()) != "tok-43" {
		t.Fatalf("got token %q, want tok-43", out.String())
	}

	// Ambiguous cwd remotes (origin=o/b, upstream=o/a) fail closed.
	if co, cerr := exec.Command(realGit, "-C", repoDir, "remote", "add", "upstream", "https://github.com/o/a.git").CombinedOutput(); cerr != nil {
		t.Fatalf("git remote add upstream: %v\n%s", cerr, co)
	}
	if err := gitReadTokenCmd.RunE(gitReadTokenCmd, gitReadTokenCmd.Flags().Args()); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("ambiguous cwd remotes = %v, want refusal", err)
	}
}

type fakeCLIServerTokenSource struct{}

func (fakeCLIServerTokenSource) Mint(_ context.Context, repoID int64, _ map[string]string) (string, time.Time, broker.GitIdentity, error) {
	return "tok-" + map[int64]string{42: "42", 43: "43"}[repoID], time.Now().Add(time.Hour), broker.GitIdentity{Name: "app[bot]", Email: "app[bot]@users.noreply.github.com"}, nil
}
