package guard

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestRepositoryAccessBeforeToolExecution(t *testing.T) {
	for _, tc := range []struct {
		name, tool string
		args       []string
		deny       bool
	}{
		{"denied comment", "gh", []string{"pr", "comment", "7", "-R", "tevo-studio/sa041-downloader-5", "--body", "x"}, true},
		{"denied create", "gh", []string{"pr", "create", "-R", "tevo-studio/sa041-downloader-5", "--title", "fix: x"}, true},
		{"denied push URL", "git", []string{"push", "https://github.com/tevo-studio/sa041-downloader-5.git", "HEAD"}, true},
		{"denied push SSH", "git", []string{"push", "git@github.com:tevo-studio/sa041-downloader-5.git", "HEAD"}, true},
		{"allowed comment", "gh", []string{"pr", "comment", "7", "-R", "TEVO-STUDIO/SA039-ASTROLOGY", "--body", "x"}, false},
		{"other organization", "gh", []string{"pr", "comment", "7", "-R", "cheese-work/multica", "--body", "x"}, false},
		{"read allowed", "gh", []string{"pr", "view", "7", "-R", "tevo-studio/sa041-downloader-5"}, false},
		{"attached repo", "gh", []string{"pr", "comment", "7", "-Rtevo-studio/sa041-downloader-5", "--body", "x"}, true},
		{"URL overrides repo", "gh", []string{"pr", "comment", "https://github.com/tevo-studio/sa041-downloader-5/pull/7", "-R", "tevo-studio/sa039-astrology", "--body", "x"}, true},
		{"global repo flag", "gh", []string{"-Rtevo-studio/sa041-downloader-5", "pr", "comment", "7", "--body", "x"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := DefaultPolicy()
			// Decode through the existing public policy shape so the initial red
			// measures an actual unchecked write, rather than a missing symbol.
			if err := json.Unmarshal([]byte(`{"repository_allowlist":{"tevo-studio":["sa039-astrology"]}}`), p); err != nil {
				t.Fatal(err)
			}
			f := newFake()
			var out, errs, log bytes.Buffer
			e := Engine{Policy: p, Runner: repositoryRunner{f}, Out: &out, Err: &errs, Log: &log}
			code, err := e.Exec(context.Background(), tc.tool, tc.args)
			if err != nil {
				t.Fatal(err)
			}
			if tc.deny {
				if code != 2 || len(f.streamed) != 0 || len(f.prs) != 0 || !strings.Contains(errs.String(), "allowlist") {
					t.Fatalf("denied repo executed: code=%d streamed=%v PRs=%d stderr=%q", code, f.streamed, len(f.prs), errs.String())
				}
				if !strings.Contains(log.String(), `"action":"refused"`) {
					t.Fatalf("missing refusal evidence: %s", &log)
				}
			} else if code != 0 || len(f.streamed) != 1 {
				t.Fatalf("allowed call refused: code=%d stderr=%q", code, errs.String())
			}
		})
	}
}

func TestCanonicalRepositoryPolicy(t *testing.T) {
	raw, err := os.ReadFile("testdata/repository_allowlist.json")
	if err != nil {
		t.Fatal(err)
	}
	p, err := ParsePolicy(raw)
	if err != nil {
		t.Fatal(err)
	}
	for repo, allowed := range map[string]bool{"example-org/app-one": true, "example-org/app-template": true, "example-org/app-three": true, "example-org/not-listed": false} {
		if got := p.Resolve(Target{Repo: repo}).CheckRepository(repo) == nil; got != allowed {
			t.Errorf("%s allowed=%v", repo, got)
		}
	}
}

// Use real, local Git config resolution; Stream still records instead of pushing.
type repositoryRunner struct{ *fakeEnv }

func (r repositoryRunner) Run(ctx context.Context, tool string, args ...string) (Result, error) {
	return r.RunEnv(ctx, nil, tool, args...)
}

func (r repositoryRunner) RunEnv(ctx context.Context, env []string, tool string, args ...string) (Result, error) {
	if tool == "git" {
		return (ExecRunner{Real: func(string) string { return os.Getenv("MULTICA_GUARD_REAL_GIT") }}).RunEnv(ctx, env, tool, args...)
	}
	return r.fakeEnv.Run(ctx, tool, args...)
}

// A global includeIf that matches only the guard's throwaway repository must
// not change the verdict. The source repository does not match it, so the
// denied URL stays denied. Before the fix, the throwaway repository read the
// rewrite and the guard allowed a push the real push would send to the denied repo.
func TestExplicitPushURLIgnoresScratchGlobalConfig(t *testing.T) {
	base := t.TempDir()
	t.Setenv("TMPDIR", base)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	rules := filepath.Join(base, "rules.gitconfig")
	if err := os.WriteFile(rules, []byte("[url \"https://github.com/example-org/app-one.git\"]\n\tpushInsteadOf = https://github.com/example-org/app-two.git\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	global := filepath.Join(base, "global.gitconfig")
	if err := os.WriteFile(global, []byte(fmt.Sprintf("[includeIf \"gitdir:%s/guard-push-url-*/\"]\n\tpath = %s\n", base, rules)), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	dir := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", "https://github.com/tevo-studio/sa039-astrology.git"}} {
		if b, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s: %v", args, b, err)
		}
	}
	f := newFake()
	p := DefaultPolicy()
	p.RepositoryAllowlist = map[string][]string{"tevo-studio": {"sa039-astrology"}, "example-org": {"app-one"}}
	var out, errs bytes.Buffer
	e := Engine{Policy: p, Runner: repositoryRunner{f}, Out: &out, Err: &errs}
	code, err := e.Exec(context.Background(), "git", []string{"-C", dir, "push", "https://github.com/example-org/app-two.git", "HEAD"})
	if err != nil || code != 2 || len(f.streamed) != 0 {
		t.Fatalf("denied URL reached the push: code=%d err=%v streamed=%v stderr=%s", code, err, f.streamed, &errs)
	}
}

func TestPushUsesEffectiveDestination(t *testing.T) {
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	for _, tc := range []struct {
		name   string
		config [][2]string
		args   []string
		deny   bool
	}{
		{"allowed origin", nil, []string{"push", "origin", "HEAD"}, false},
		{"pushurl", [][2]string{{"remote.origin.pushurl", "https://github.com/tevo-studio/sa041-downloader-5.git"}}, []string{"push", "origin"}, true},
		{"multiple pushurls", [][2]string{{"remote.origin.pushurl", "https://github.com/tevo-studio/sa039-astrology.git"}, {"remote.origin.pushurl", "https://github.com/tevo-studio/sa041-downloader-5.git"}}, []string{"push"}, true},
		{"pushremote", [][2]string{{"remote.other.url", "git@github.com:tevo-studio/sa041-downloader-5.git"}, {"remote.pushDefault", "other"}}, []string{"push"}, true},
		{"rewrite", [][2]string{{"url.https://github.com/tevo-studio/sa041-downloader-5.git.pushInsteadOf", "https://github.com/tevo-studio/sa039-astrology.git"}}, []string{"push", "origin"}, true},
		{"explicit rewrite", [][2]string{{"url.https://github.com/tevo-studio/sa041-downloader-5.git.pushInsteadOf", "approved:"}}, []string{"push", "approved:"}, true},
		{"command config", nil, []string{"-c", "remote.origin.pushurl=https://github.com/tevo-studio/sa041-downloader-5.git", "push", "origin"}, true},
		{"repo option plus positional", nil, []string{"push", "--repo=origin", "https://github.com/tevo-studio/sa041-downloader-5.git"}, true},
		// Explicit URLs (no remote name). Git 2.43 cannot read a remote defined
		// only with -c, so these must still resolve through a real config.
		{"explicit allowed URL", nil, []string{"push", "https://github.com/example-org/app-one.git", "HEAD"}, false},
		{"explicit denied URL", nil, []string{"push", "https://github.com/example-org/app-two.git", "HEAD"}, true},
		{"explicit URL with allowed pushInsteadOf", [][2]string{{"url.https://github.com/example-org/app-one.git.pushInsteadOf", "https://github.com/example-org/app-two.git"}}, []string{"push", "https://github.com/example-org/app-two.git", "HEAD"}, false},
		{"explicit URL with denied pushInsteadOf", [][2]string{{"url.https://github.com/example-org/app-two.git.pushInsteadOf", "https://github.com/example-org/app-one.git"}}, []string{"push", "https://github.com/example-org/app-one.git", "HEAD"}, true},
		{"explicit URL with denied insteadOf", [][2]string{{"url.https://github.com/example-org/app-two.git.insteadOf", "https://github.com/example-org/app-one.git"}}, []string{"push", "https://github.com/example-org/app-one.git", "HEAD"}, true},
		{"explicit unresolvable destination", nil, []string{"push", "bogus:thing", "HEAD"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			git := func(args ...string) {
				cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
				if b, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git config: %s: %v", b, err)
				}
			}
			git("init", "-q")
			git("remote", "add", "origin", "https://github.com/tevo-studio/sa039-astrology.git")
			for _, c := range tc.config {
				git("config", "--add", c[0], c[1])
			}
			f := newFake()
			p := DefaultPolicy()
			p.RepositoryAllowlist = map[string][]string{"tevo-studio": {"sa039-astrology"}}
			p.RepositoryAllowlist["example-org"] = []string{"app-one"}
			var out, errs bytes.Buffer
			e := Engine{Policy: p, Runner: repositoryRunner{f}, Out: &out, Err: &errs}
			code, err := e.Exec(context.Background(), "git", append([]string{"-C", dir}, tc.args...))
			if err != nil || (code == 2) != tc.deny || (len(f.streamed) == 0) != tc.deny {
				t.Fatalf("code=%d err=%v streamed=%v stderr=%s", code, err, f.streamed, &errs)
			}
		})
	}
}

// gh stack is the github/gh-stack extension, never a built-in. Only
// `gh stack link` is allowed. The extension acts on the clone's repository and
// takes only the PR number from a URL, so the clone's repository must pass the
// allowlist and every PR URL must name it. Branch-like arguments, which gh
// pushes, are refused (CHE-10757).
func TestStackLinkRepositoryAccess(t *testing.T) {
	const (
		ok1    = "https://github.com/example-org/app-one/pull/184"
		ok2    = "https://github.com/example-org/app-one/pull/185"
		denied = "https://github.com/example-org/not-listed/pull/9"
		other  = "https://github.com/other-org/tool/pull/9"
	)
	for _, tc := range []struct {
		name      string
		args      []string
		clone     string // repository `gh repo view` reports for the clone; default app-one
		repoFails bool
		aliases   map[string]string
		deny      bool
	}{
		{name: "link URLs in an allowed repo", args: []string{"stack", "link", "--base", "main", ok1, ok2}},
		{name: "link URLs, --base=value and --open", args: []string{"stack", "link", "--base=main", "--open", ok1, ok2}},
		{name: "repository name case differs", args: []string{"stack", "link", ok1, "https://github.com/EXAMPLE-ORG/App-One/pull/186"}},
		{name: "unrestricted owner, URLs match the clone", args: []string{"stack", "link", other, other + "1"}, clone: "other-org/tool"},
		{name: "bare gh stack", args: []string{"stack"}},
		{name: "gh stack --help", args: []string{"stack", "--help"}},
		{name: "gh stack link --help", args: []string{"stack", "link", "-h"}},

		{name: "allowed URLs from a denied clone", args: []string{"stack", "link", ok1, ok2}, clone: "example-org/not-listed", deny: true},
		{name: "allowed URLs from an unrelated clone", args: []string{"stack", "link", ok1, ok2}, clone: "other-org/tool", deny: true},
		{name: "link URLs in a denied repo", args: []string{"stack", "link", denied, denied + "0"}, clone: "example-org/not-listed", deny: true},
		{name: "denied URLs from an allowed clone", args: []string{"stack", "link", denied, denied + "0"}, deny: true},
		{name: "one denied URL among allowed", args: []string{"stack", "link", ok1, denied}, deny: true},
		{name: "URLs in two repositories", args: []string{"stack", "link", ok1, other}, deny: true},
		{name: "clone repository unresolvable", args: []string{"stack", "link", ok1, ok2}, repoFails: true, deny: true},
		{name: "PR numbers may be local branches", args: []string{"stack", "link", "7", "8"}, deny: true},
		{name: "stack number plus URL", args: []string{"stack", "link", "7", ok1}, deny: true},
		{name: "link with no arguments", args: []string{"stack", "link"}, deny: true},
		{name: "link with flags only", args: []string{"stack", "link", "--base", "main"}, deny: true},
		{name: "branch names push to a remote", args: []string{"stack", "link", "auth-layer", "api-routes"}, deny: true},
		{name: "branch name among URLs", args: []string{"stack", "link", ok1, "api-routes"}, deny: true},
		{name: "remote flag", args: []string{"stack", "link", "--remote", "evil", ok1, ok2}, deny: true},
		{name: "remote flag attached", args: []string{"stack", "link", "--remote=evil", ok1, ok2}, deny: true},
		{name: "base flag without value", args: []string{"stack", "link", ok1, ok2, "--base"}, deny: true},
		{name: "non-GitHub URL", args: []string{"stack", "link", "https://example.com/example-org/app-one/pull/1", ok1}, deny: true},
		{name: "URL that is not a PR", args: []string{"stack", "link", "https://github.com/example-org/app-one/issues/1", ok1}, deny: true},
		{name: "stack push", args: []string{"stack", "push"}, deny: true},
		{name: "stack submit", args: []string{"stack", "submit"}, deny: true},
		{name: "stack with a shell alias of that name", args: []string{"stack", "link", ok1, ok2}, aliases: map[string]string{"stack": "!echo hi"}, deny: true},
		{name: "other extension stays refused", args: []string{"other-ext", "run"}, deny: true},
		{name: "other unknown word stays refused", args: []string{"stackk", "link", ok1, ok2}, deny: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := DefaultPolicy()
			if err := json.Unmarshal([]byte(`{"repository_allowlist":{"example-org":["app-one"]}}`), p); err != nil {
				t.Fatal(err)
			}
			f := newFake()
			f.defaultRepo = "example-org/app-one"
			if tc.clone != "" {
				f.defaultRepo = tc.clone
			}
			f.repoViewFails = tc.repoFails
			for k, v := range tc.aliases {
				f.aliases[k] = v
			}
			var out, errs, log bytes.Buffer
			e := Engine{Policy: p, Runner: repositoryRunner{f}, Out: &out, Err: &errs, Log: &log}
			code, err := e.Exec(context.Background(), "gh", tc.args)
			if err != nil {
				t.Fatal(err)
			}
			if tc.deny {
				if code != 2 || len(f.streamed) != 0 || !strings.Contains(errs.String(), "allowlist") {
					t.Fatalf("denied call ran: code=%d streamed=%v stderr=%q", code, f.streamed, errs.String())
				}
				if !strings.Contains(log.String(), `"action":"refused"`) {
					t.Fatalf("missing refusal evidence: %s", &log)
				}
			} else if code != 0 || len(f.streamed) != 1 {
				t.Fatalf("allowed call refused: code=%d stderr=%q", code, errs.String())
			}
		})
	}
}
