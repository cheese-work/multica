package daemon

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/daemon/execenv"
	"github.com/multica-ai/multica/server/internal/daemon/sandbox"
)

func putFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func hostHome(t *testing.T) string {
	t.Helper()
	h := t.TempDir()
	putFile(t, filepath.Join(h, ".claude", ".credentials.json"), "claude-secret", 0o600)
	putFile(t, filepath.Join(h, ".codex", "auth.json"), "codex-secret", 0o600)
	putFile(t, filepath.Join(h, ".config", "github-apps", "key.pem"), "app-key", 0o600)
	putFile(t, filepath.Join(h, ".ssh", "id_ed25519"), "ssh-key", 0o600)
	return h
}

func TestRestrictedHomeClaudeCredentialCopy(t *testing.T) {
	user, root := hostHome(t), t.TempDir()
	home, err := prepareRestrictedHome(homeLayout{RootDir: root, UserHome: user, Provider: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	if home != filepath.Join(root, "home") {
		t.Fatalf("home = %q", home)
	}
	if fi, err := os.Stat(home); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("home dir: %v %v", fi, err)
	}
	cred := filepath.Join(home, ".claude", ".credentials.json")
	fi, err := os.Lstat(cred)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o400 {
		t.Fatalf("credential copy: %v %v", fi, err)
	}
	if b, _ := os.ReadFile(cred); string(b) != "claude-secret" {
		t.Error("credential copy has wrong bytes")
	}
	for _, rel := range []string{".config/github-apps/key.pem", ".ssh/id_ed25519", ".codex/auth.json"} {
		if _, err := os.Lstat(filepath.Join(home, rel)); err == nil {
			t.Errorf("per-run HOME contains %s", rel)
		}
	}
}

func TestRestrictedHomeStagesClaudeRouterSettingsAndOnboarding(t *testing.T) {
	user, root := hostHome(t), t.TempDir()
	putFile(t, filepath.Join(user, ".claude", "settings.json"), `{"env":{"ANTHROPIC_BASE_URL":"https://router.invalid","ANTHROPIC_AUTH_TOKEN":"secret-token"},"disableLoginPrompt":true,"hooks":{"SessionStart":[{"command":"/host/hook"}]},"other":"drop"}`, 0o600)
	putFile(t, filepath.Join(user, ".claude.json"), `{"hasCompletedOnboarding":true,"oauthAccount":{"email":"private@example.invalid"}}`, 0o600)
	home, err := prepareRestrictedHome(homeLayout{RootDir: root, UserHome: user, Provider: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	settingsPath := filepath.Join(home, ".claude", "settings.json")
	fi, err := os.Lstat(settingsPath)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o400 {
		t.Fatalf("settings copy: %v %v", fi, err)
	}
	settings, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"ANTHROPIC_BASE_URL":"https://router.invalid"`, `"ANTHROPIC_AUTH_TOKEN":"secret-token"`, `"disableLoginPrompt":true`} {
		if !strings.Contains(string(settings), want) {
			t.Errorf("settings missing %s", want)
		}
	}
	for _, forbidden := range []string{"/host/hook", "other"} {
		if strings.Contains(string(settings), forbidden) {
			t.Errorf("settings retained %q", forbidden)
		}
	}
	claudeJSON := filepath.Join(home, ".claude.json")
	fi, err = os.Lstat(claudeJSON)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o400 {
		t.Fatalf("onboarding copy: %v %v", fi, err)
	}
	if b, err := os.ReadFile(claudeJSON); err != nil || !strings.Contains(string(b), `"hasCompletedOnboarding":true`) || strings.Contains(string(b), "private@example.invalid") {
		t.Fatalf("onboarding content not safely filtered: %s, %v", b, err)
	}
}

// CHE-12729: managed runs must not append the Claude Co-Authored-By footer.
// The host settings filter used to drop attribution controls entirely.
func TestRestrictedHomeClaudeSettingsDisableAttribution(t *testing.T) {
	assertNoAttribution := func(t *testing.T, home string) {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(home, ".claude", "settings.json"))
		if err != nil {
			t.Fatal(err)
		}
		var got struct {
			Attribution *struct {
				Commit *string `json:"commit"`
				PR     *string `json:"pr"`
			} `json:"attribution"`
			IncludeCoAuthoredBy *bool `json:"includeCoAuthoredBy"`
		}
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("settings.json: %v", err)
		}
		if got.Attribution == nil || got.Attribution.Commit == nil || *got.Attribution.Commit != "" ||
			got.Attribution.PR == nil || *got.Attribution.PR != "" {
			t.Errorf("attribution must be {commit:\"\", pr:\"\"}, got %s", raw)
		}
		if got.IncludeCoAuthoredBy == nil || *got.IncludeCoAuthoredBy {
			t.Errorf("includeCoAuthoredBy must be false, got %s", raw)
		}
	}
	t.Run("host settings override a host attribution", func(t *testing.T) {
		user, root := hostHome(t), t.TempDir()
		putFile(t, filepath.Join(user, ".claude", "settings.json"), `{"env":{"ANTHROPIC_AUTH_TOKEN":"t"},"attribution":{"commit":"Co-Authored-By: Claude","pr":"x"},"includeCoAuthoredBy":true}`, 0o600)
		home, err := prepareRestrictedHome(homeLayout{RootDir: root, UserHome: user, Provider: "claude"})
		if err != nil {
			t.Fatal(err)
		}
		assertNoAttribution(t, home)
	})
	t.Run("no host settings file", func(t *testing.T) {
		user, root := hostHome(t), t.TempDir()
		home, err := prepareRestrictedHome(homeLayout{RootDir: root, UserHome: user, Provider: "claude"})
		if err != nil {
			t.Fatal(err)
		}
		assertNoAttribution(t, home)
	})
}

func TestRestrictedHomeRefusesClaudeSettingsSymlink(t *testing.T) {
	user, root, outside := hostHome(t), t.TempDir(), t.TempDir()
	victim := filepath.Join(outside, "settings.json")
	putFile(t, victim, `{"env":{"ANTHROPIC_AUTH_TOKEN":"secret"}}`, 0o600)
	if err := os.Symlink(victim, filepath.Join(user, ".claude", "settings.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := prepareRestrictedHome(homeLayout{RootDir: root, UserHome: user, Provider: "claude"}); err == nil {
		t.Fatal("expected source symlink to be refused")
	}
}

func TestRestrictedHomeCodexReplacesSharedSymlink(t *testing.T) {
	t.Setenv("CODEX_HOME", "")
	user, root := hostHome(t), t.TempDir()
	codexHome := filepath.Join(root, "codex-home")
	if err := os.MkdirAll(codexHome, 0o755); err != nil {
		t.Fatal(err)
	}
	shared := filepath.Join(user, ".codex", "auth.json")
	if err := os.Symlink(shared, filepath.Join(codexHome, "auth.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := prepareRestrictedHome(homeLayout{RootDir: root, UserHome: user, Provider: "codex", CodexHome: codexHome}); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(codexHome, "auth.json")
	fi, err := os.Lstat(dst)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o400 {
		t.Fatalf("codex auth.json is not a read-only copy: %v %v", fi, err)
	}
	if b, _ := os.ReadFile(shared); string(b) != "codex-secret" {
		t.Error("shared credential changed")
	}
	if _, err := os.Lstat(filepath.Join(root, "home", ".claude")); err == nil {
		t.Error("codex run received the claude credential")
	}
}

func TestRestrictedHomeMissingCredentialIsNotAnError(t *testing.T) {
	home, err := prepareRestrictedHome(homeLayout{RootDir: t.TempDir(), UserHome: t.TempDir(), Provider: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(home, ".claude", ".credentials.json")); err == nil {
		t.Error("credential appeared from nothing")
	}
}

func TestRestrictedHomeMediatedRunOmitsCredentialAndTemplates(t *testing.T) {
	user, root, template := hostHome(t), t.TempDir(), t.TempDir()
	putFile(t, filepath.Join(template, ".claude", "settings.json"), `{"env":{"ANTHROPIC_AUTH_TOKEN":"template-secret"}}`, 0o600)
	home, err := prepareRestrictedHome(homeLayout{RootDir: root, UserHome: user, Template: template, Provider: "claude", CredentialMediated: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{".claude/.credentials.json", ".claude/settings.json", ".claude.json"} {
		if _, err := os.Lstat(filepath.Join(home, rel)); err == nil {
			t.Errorf("mediated HOME contains %s", rel)
		}
	}
}

func TestRestrictedHomeMediatedCodexRemovesTaskAuthLink(t *testing.T) {
	user, root, codexHome := hostHome(t), t.TempDir(), t.TempDir()
	sharedAuth := filepath.Join(user, ".codex", "auth.json")
	if err := os.Symlink(sharedAuth, filepath.Join(codexHome, "auth.json")); err != nil {
		t.Fatal(err)
	}
	_, err := prepareRestrictedHome(homeLayout{RootDir: root, UserHome: user, Provider: "codex", CodexHome: codexHome, CredentialMediated: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(codexHome, "auth.json")); !os.IsNotExist(err) {
		t.Fatalf("mediated CODEX_HOME retains auth.json: %v", err)
	}
	if contents, err := os.ReadFile(sharedAuth); err != nil || string(contents) != "codex-secret" {
		t.Fatalf("shared OAuth credential changed: %q, %v", contents, err)
	}
}

func TestRestrictedHomeOtherProviderGetsNoCredential(t *testing.T) {
	home, err := prepareRestrictedHome(homeLayout{RootDir: t.TempDir(), UserHome: hostHome(t), Provider: "gemini"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(home, ".claude")); err == nil {
		t.Error("unrelated provider got a credential")
	}
}

func TestRestrictedHomeTemplateCopiedWithoutSymlinks(t *testing.T) {
	user, tmpl := hostHome(t), t.TempDir()
	putFile(t, filepath.Join(tmpl, ".claude", "settings.json"), "{}", 0o644)
	if err := os.Symlink(filepath.Join(user, ".ssh", "id_ed25519"), filepath.Join(tmpl, "link")); err != nil {
		t.Fatal(err)
	}
	home, err := prepareRestrictedHome(homeLayout{RootDir: t.TempDir(), UserHome: user, Template: tmpl, Provider: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(home, ".claude", "settings.json")); string(b) != "{}" {
		t.Error("template file not copied")
	}
	if _, err := os.Lstat(filepath.Join(home, "link")); err == nil {
		t.Error("template symlink was followed or copied")
	}
}

func TestRestrictedHomeReuseRefreshesCredential(t *testing.T) {
	user, root := hostHome(t), t.TempDir()
	l := homeLayout{RootDir: root, UserHome: user, Provider: "claude"}
	if _, err := prepareRestrictedHome(l); err != nil {
		t.Fatal(err)
	}
	putFile(t, filepath.Join(user, ".claude", ".credentials.json"), "rotated", 0o600)
	home, err := prepareRestrictedHome(l)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(home, ".claude", ".credentials.json")); string(b) != "rotated" {
		t.Error("reused HOME kept the stale credential")
	}
}

func TestDirBytes(t *testing.T) {
	d := t.TempDir()
	putFile(t, filepath.Join(d, "a"), "12345", 0o644)
	putFile(t, filepath.Join(d, "sub", "b"), "123", 0o644)
	if got := dirBytes(d); got < 8 {
		t.Errorf("dirBytes = %d, want at least 8", got)
	}
}

func TestLoadConfig_SandboxMode(t *testing.T) {
	stageFakeAgent(t)
	redirectTestHome(t, t.TempDir())
	t.Setenv("SHELL", filepath.Join(t.TempDir(), "missing-shell"))
	overrides := Overrides{ServerURL: "http://localhost:0", WorkspacesRoot: t.TempDir()}

	t.Setenv("MULTICA_SANDBOX_MODE", "")
	if cfg, err := LoadConfig(overrides); err != nil || cfg.SandboxMode != sandbox.ModeOff {
		t.Fatalf("default mode = %q, %v; want off", cfg.SandboxMode, err)
	}
	t.Setenv("MULTICA_SANDBOX_MODE", "on")
	t.Setenv("MULTICA_SANDBOX_HOME_TEMPLATE", "/srv/template")
	cfg, err := LoadConfig(overrides)
	if err != nil || cfg.SandboxMode != sandbox.ModeOn || cfg.SandboxHomeTemplate != "/srv/template" {
		t.Fatalf("mode on: %q %q %v", cfg.SandboxMode, cfg.SandboxHomeTemplate, err)
	}
	t.Setenv("MULTICA_SANDBOX_MODE", "maybe")
	if _, err := LoadConfig(overrides); err == nil || !strings.Contains(err.Error(), "MULTICA_SANDBOX_MODE") {
		t.Fatalf("invalid mode error = %v, want named validation error", err)
	}
}

func runLayout(t *testing.T) homeLayout {
	return homeLayout{RootDir: t.TempDir(), UserHome: hostHome(t), Provider: "claude"}
}

func TestApplyRestrictedHomeOffLeavesAmbientRun(t *testing.T) {
	l := runLayout(t)
	agentEnv := map[string]string{}
	done, err := applyRestrictedHome(sandbox.ModeOff, l, agentEnv, slog.Default())
	if err != nil || len(agentEnv) != 0 {
		t.Fatalf("off: env=%v err=%v", agentEnv, err)
	}
	done()
	if _, err := os.Stat(filepath.Join(l.RootDir, "home")); err == nil {
		t.Error("mode off created a per-run HOME")
	}
}

func TestApplyRestrictedHomeOnSetsHomeAndLogsSize(t *testing.T) {
	l := runLayout(t)
	var logs bytes.Buffer
	agentEnv := map[string]string{"HOME": "/daemon/home"}
	done, err := applyRestrictedHome(sandbox.ModeOn, l, agentEnv, slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if agentEnv["HOME"] != filepath.Join(l.RootDir, "home") {
		t.Fatalf("HOME = %q", agentEnv["HOME"])
	}
	done()
	if !strings.Contains(logs.String(), "home_bytes=") {
		t.Errorf("no M2 measurement in log: %s", logs.String())
	}
	if strings.Contains(logs.String(), "claude-secret") {
		t.Error("log contains the credential value")
	}
}

func TestApplyRestrictedHomeAuditLogsNamesNotValues(t *testing.T) {
	t.Setenv("GH_TOKEN", "super-secret-value")
	var logs bytes.Buffer
	agentEnv := map[string]string{}
	if _, err := applyRestrictedHome(sandbox.ModeAudit, runLayout(t), agentEnv, slog.New(slog.NewTextHandler(&logs, nil))); err != nil {
		t.Fatal(err)
	}
	if len(agentEnv) != 0 {
		t.Errorf("audit changed the run env: %v", agentEnv)
	}
	if !strings.Contains(logs.String(), "GH_TOKEN") || strings.Contains(logs.String(), "super-secret-value") {
		t.Errorf("audit log must name GH_TOKEN and never its value: %s", logs.String())
	}
}

func TestRestrictedHomeReuseDoesNotFollowParentSymlink(t *testing.T) {
	user, root, outside := hostHome(t), t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "home"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "home", ".claude")); err != nil {
		t.Fatal(err)
	}
	_, err := prepareRestrictedHome(homeLayout{RootDir: root, UserHome: user, Provider: "claude"})
	if err == nil {
		t.Error("expected an error for a destination parent that escapes the per-run HOME")
	}
	if _, statErr := os.Lstat(filepath.Join(outside, ".credentials.json")); statErr == nil {
		t.Error("credential was written outside the per-run HOME")
	}
}

func TestRestrictedHomeReuseTemplateDoesNotTruncateSymlinkTarget(t *testing.T) {
	user, root, tmpl, outside := hostHome(t), t.TempDir(), t.TempDir(), t.TempDir()
	putFile(t, filepath.Join(tmpl, "settings.json"), "{}", 0o644)
	victim := filepath.Join(outside, "victim")
	putFile(t, victim, "keep-me", 0o600)
	if err := os.MkdirAll(filepath.Join(root, "home"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(root, "home", "settings.json")); err != nil {
		t.Fatal(err)
	}
	_, _ = prepareRestrictedHome(homeLayout{RootDir: root, UserHome: user, Template: tmpl, Provider: "claude"})
	if b, _ := os.ReadFile(victim); string(b) != "keep-me" {
		t.Errorf("symlink target was overwritten: %q", b)
	}
}

func TestRestrictedHomeCodexUsesCustomSharedHome(t *testing.T) {
	user, root, custom := hostHome(t), t.TempDir(), t.TempDir()
	putFile(t, filepath.Join(custom, "auth.json"), "custom-secret", 0o600)
	t.Setenv("CODEX_HOME", custom)
	codexHome := filepath.Join(root, "codex-home")
	if err := os.MkdirAll(codexHome, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(custom, "auth.json"), filepath.Join(codexHome, "auth.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := prepareRestrictedHome(homeLayout{RootDir: root, UserHome: user, Provider: "codex", CodexHome: codexHome}); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(codexHome, "auth.json")
	fi, err := os.Lstat(dst)
	if err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("auth.json is not a regular copy: %v %v", fi, err)
	}
	if b, _ := os.ReadFile(dst); string(b) != "custom-secret" {
		t.Errorf("copied %q, want the custom CODEX_HOME credential", b)
	}
}

func TestRestrictedHomeCodexMissingSourceLeavesNoCredential(t *testing.T) {
	t.Setenv("CODEX_HOME", "")
	user, root, custom := hostHome(t), t.TempDir(), t.TempDir() // custom has no auth.json
	t.Setenv("CODEX_HOME", custom)
	codexHome := filepath.Join(root, "codex-home")
	if err := os.MkdirAll(codexHome, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(user, ".codex", "auth.json"), filepath.Join(codexHome, "auth.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := prepareRestrictedHome(homeLayout{RootDir: root, UserHome: user, Provider: "codex", CodexHome: codexHome}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(codexHome, "auth.json")); err == nil {
		t.Error("shared auth symlink or stale copy survived a missing source")
	}
}

func TestRestrictedHomeRefusesSymlinkedHomeRoot(t *testing.T) {
	user, root, outside := hostHome(t), t.TempDir(), t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "home")); err != nil {
		t.Fatal(err)
	}
	if _, err := prepareRestrictedHome(homeLayout{RootDir: root, UserHome: user, Provider: "claude"}); err == nil {
		t.Error("expected an error for a symlinked per-run HOME")
	}
	if _, err := os.Lstat(filepath.Join(outside, ".claude")); err == nil {
		t.Error("credential was written outside the task through the HOME symlink")
	}
}

func TestRestrictedHomeRefusesSymlinkedCodexHomeRoot(t *testing.T) {
	user, root, outside := hostHome(t), t.TempDir(), t.TempDir()
	codexHome := filepath.Join(root, "codex-home")
	if err := os.Symlink(outside, codexHome); err != nil {
		t.Fatal(err)
	}
	if _, err := prepareRestrictedHome(homeLayout{RootDir: root, UserHome: user, Provider: "codex", CodexHome: codexHome}); err == nil {
		t.Error("expected an error for a symlinked CODEX_HOME")
	}
	if _, err := os.Lstat(filepath.Join(outside, "auth.json")); err == nil {
		t.Error("credential was written outside the task through the CODEX_HOME symlink")
	}
}

// A sandboxed run leaves package-manager caches under its private HOME. The
// run-end hook must reclaim exactly those, read-only Go module tree included,
// and nothing else the run or the next resume depends on.
func TestApplyRestrictedHomeOnPurgesDisposableCachesAtRunEnd(t *testing.T) {
	skipIfRoot(t)
	l := runLayout(t)
	done, err := applyRestrictedHome(sandbox.ModeOn, l, map[string]string{}, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(l.RootDir, "home")

	subpaths := execenv.SandboxHomeDisposableSubpaths()
	if len(subpaths) != 7 {
		t.Fatalf("expected the seven approved disposable subpaths, got %v", subpaths)
	}
	for _, rel := range subpaths {
		if rel == filepath.Join("home", "go") {
			continue // built below as a real read-only module cache
		}
		putFile(t, filepath.Join(l.RootDir, rel, "payload", "blob"), strings.Repeat("x", 2048), 0o444)
	}
	makeReadOnlyModcacheTree(t, filepath.Join(home, "go"))

	// Things that must survive, including a session file.
	putFile(t, filepath.Join(home, ".claude", "settings.json"), "{}", 0o600)
	putFile(t, filepath.Join(home, ".claude", "projects", "p", "session.jsonl"), "{}", 0o600)
	putFile(t, filepath.Join(home, ".bashrc"), "export A=1", 0o644)
	putFile(t, filepath.Join(home, ".npm", "_logs", "keep.log"), "log", 0o644)
	putFile(t, filepath.Join(l.RootDir, "workdir", "repo", "go", "main.go"), "package main", 0o644)
	putFile(t, filepath.Join(l.RootDir, "workdir", "repo", ".cache", "user-owned"), "mine", 0o644)
	putFile(t, filepath.Join(l.RootDir, ".gc_meta.json"), "{}", 0o644)

	done()

	for _, rel := range subpaths {
		if _, err := os.Lstat(filepath.Join(l.RootDir, rel)); !os.IsNotExist(err) {
			t.Errorf("%s not purged: %v", rel, err)
		}
	}
	for _, keep := range []string{
		"home/.claude/settings.json", "home/.claude/.credentials.json", "home/.claude/projects/p/session.jsonl",
		"home/.bashrc", "home/.npm/_logs/keep.log", "workdir/repo/go/main.go", "workdir/repo/.cache/user-owned", ".gc_meta.json",
	} {
		if _, err := os.Lstat(filepath.Join(l.RootDir, filepath.FromSlash(keep))); err != nil {
			t.Errorf("%s must survive: %v", keep, err)
		}
	}
}

// A run that swapped a cache path for a symlink must not steer the purge: the
// link stays and its target is untouched.
func TestPurgeSandboxHomeCachesSkipsSymlinkedPath(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	putFile(t, filepath.Join(outside, "precious"), "keep", 0o644)
	if err := os.MkdirAll(filepath.Join(root, "home", ".m2"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "home", ".m2", "repository")); err != nil {
		t.Fatal(err)
	}
	// A symlinked parent component too.
	if err := os.Symlink(outside, filepath.Join(root, "home", ".cargo")); err != nil {
		t.Fatal(err)
	}
	putFile(t, filepath.Join(outside, "registry", "blob"), "x", 0o644)

	purged, _ := purgeSandboxHomeCaches(root, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
	if purged != 0 {
		t.Errorf("purged=%d, want 0 for linked paths", purged)
	}
	if b, err := os.ReadFile(filepath.Join(outside, "precious")); err != nil || string(b) != "keep" {
		t.Errorf("symlink target damaged: %q %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(outside, "registry", "blob")); err != nil {
		t.Errorf("target behind a linked parent was removed: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "home", ".m2", "repository")); err != nil {
		t.Errorf("symlinked cache path must be left alone: %v", err)
	}
}

func TestApplyRestrictedHomeOffAndAuditDoNotPurge(t *testing.T) {
	for _, mode := range []sandbox.Mode{sandbox.ModeOff, sandbox.ModeAudit} {
		l := runLayout(t)
		cache := filepath.Join(l.RootDir, "home", ".cache", "x")
		putFile(t, cache, "x", 0o644)
		done, err := applyRestrictedHome(mode, l, map[string]string{}, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
		if err != nil {
			t.Fatal(err)
		}
		done()
		if _, err := os.Stat(cache); err != nil {
			t.Errorf("mode %v purged a HOME it does not own: %v", mode, err)
		}
	}
}
