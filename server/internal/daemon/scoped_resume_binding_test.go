package daemon

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/multica-ai/multica/server/internal/daemon/execenv"
	"github.com/multica-ai/multica/server/internal/daemon/sandbox"
)

// scopedResumeFixture builds <root>/workdir plus the per-run HOME a scoped
// sandbox run leaves behind, stamped with the given binding.
func scopedResumeFixture(t *testing.T, stamped *execenv.ScopedResumeBinding) string {
	t.Helper()
	return scopedResumeFixtureLayout(t, stamped, false, "")
}

// scopedResumeFixtureLayout is scopedResumeFixture for either Claude store
// layout; a non-empty sessionID also writes that session's transcript.
func scopedResumeFixtureLayout(t *testing.T, stamped *execenv.ScopedResumeBinding, managed bool, sessionID string) string {
	t.Helper()
	root := t.TempDir()
	workDir := filepath.Join(root, "workdir")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "home"), 0o700); err != nil {
		t.Fatal(err)
	}
	store := claudeScopedSessionStore(root, managed)
	if err := os.MkdirAll(store, 0o700); err != nil {
		t.Fatal(err)
	}
	if sessionID != "" {
		dir := filepath.Join(store, encodeTranscriptCwd(workDir))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, sessionID+".jsonl"), []byte("{\"type\":\"user\"}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := execenv.WriteManagedEnvProvenance(root, execenv.ManagedEnvProvenance{
		WorkspaceID: "ws-1", IssueID: "issue-1", AgentID: "ag-1", ScopedResume: stamped,
	}); err != nil {
		t.Fatal(err)
	}
	return workDir
}

func scopedWant() *execenv.ScopedResumeBinding {
	return &execenv.ScopedResumeBinding{RuntimeID: "rt-on", ProfileID: "prof-on", Mode: "on", Provider: "claude"}
}

func TestScopedResumeBindingForOnlyBindsSelectedScopedRuns(t *testing.T) {
	cases := []struct {
		name   string
		policy resolvedRunSandboxPolicy
		want   *execenv.ScopedResumeBinding
	}{
		{"native off", resolvedRunSandboxPolicy{Mode: sandbox.ModeOff, RuntimeID: "rt"}, nil},
		{"daemon-wide on without selected profile", resolvedRunSandboxPolicy{Mode: sandbox.ModeOn, RuntimeID: "rt"}, nil},
		{"selected on", resolvedRunSandboxPolicy{Mode: sandbox.ModeOn, SelectedProfile: true, RuntimeID: "rt-on", ProfileID: "prof-on"}, scopedWant()},
	}
	for _, tc := range cases {
		got := scopedResumeBindingFor(tc.policy, "claude")
		switch {
		case tc.want == nil && got != nil:
			t.Errorf("%s: got %+v, want nil", tc.name, got)
		case tc.want != nil && (got == nil || *got != *tc.want):
			t.Errorf("%s: got %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

func TestVerifyScopedResumeBinding(t *testing.T) {
	t.Run("matching binding resumes", func(t *testing.T) {
		if reason := verifyScopedResumeBinding(scopedWant(), scopedResumeFixture(t, scopedWant()), scopedResumeProbe{}); reason != "" {
			t.Fatalf("reason = %q, want resume allowed", reason)
		}
	})
	t.Run("unscoped run is never gated here", func(t *testing.T) {
		if reason := verifyScopedResumeBinding(nil, "", scopedResumeProbe{}); reason != "" {
			t.Fatalf("reason = %q, want none", reason)
		}
	})
	mismatches := map[string]func(b *execenv.ScopedResumeBinding){
		"runtime_mismatch":  func(b *execenv.ScopedResumeBinding) { b.RuntimeID = "rt-other" },
		"profile_mismatch":  func(b *execenv.ScopedResumeBinding) { b.ProfileID = "prof-other" },
		"mode_mismatch":     func(b *execenv.ScopedResumeBinding) { b.Mode = "audit" },
		"provider_mismatch": func(b *execenv.ScopedResumeBinding) { b.Provider = "codex" },
	}
	for reason, mutate := range mismatches {
		t.Run(reason, func(t *testing.T) {
			stamped := scopedWant()
			mutate(stamped)
			if got := verifyScopedResumeBinding(scopedWant(), scopedResumeFixture(t, stamped), scopedResumeProbe{}); got != reason {
				t.Fatalf("reason = %q, want %q", got, reason)
			}
		})
	}
	t.Run("env built outside a scoped profile", func(t *testing.T) {
		if got := verifyScopedResumeBinding(scopedWant(), scopedResumeFixture(t, nil), scopedResumeProbe{}); got != "unbound_env" {
			t.Fatalf("reason = %q, want unbound_env", got)
		}
	})
	t.Run("no prior env", func(t *testing.T) {
		if got := verifyScopedResumeBinding(scopedWant(), "", scopedResumeProbe{}); got != "no_prior_env" {
			t.Fatalf("reason = %q, want no_prior_env", got)
		}
	})
	t.Run("corrupt provenance", func(t *testing.T) {
		workDir := scopedResumeFixture(t, scopedWant())
		if err := os.WriteFile(filepath.Join(filepath.Dir(workDir), ".managed_env.json"), []byte("{not json"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := verifyScopedResumeBinding(scopedWant(), workDir, scopedResumeProbe{}); got != "provenance_unreadable" {
			t.Fatalf("reason = %q, want provenance_unreadable", got)
		}
	})
	t.Run("home replaced by a symlink", func(t *testing.T) {
		workDir := scopedResumeFixture(t, scopedWant())
		root := filepath.Dir(workDir)
		other := t.TempDir()
		if err := os.RemoveAll(filepath.Join(root, "home")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(other, filepath.Join(root, "home")); err != nil {
			t.Fatal(err)
		}
		if got := verifyScopedResumeBinding(scopedWant(), workDir, scopedResumeProbe{}); got != "home_invalid" {
			t.Fatalf("reason = %q, want home_invalid", got)
		}
	})
	t.Run("claude session store missing", func(t *testing.T) {
		workDir := scopedResumeFixture(t, scopedWant())
		if err := os.RemoveAll(filepath.Join(filepath.Dir(workDir), "home", ".claude")); err != nil {
			t.Fatal(err)
		}
		if got := verifyScopedResumeBinding(scopedWant(), workDir, scopedResumeProbe{}); got != "session_store_missing" {
			t.Fatalf("reason = %q, want session_store_missing", got)
		}
	})
}

// The two Claude store layouts a scoped `on` run can leave behind: the per-run
// HOME (personal profile) and the env's claude-home (managed profile, which
// sets CLAUDE_CONFIG_DIR). A valid follow-up must resume in both.
func TestVerifyScopedResumeBindingClaudeStoreLayouts(t *testing.T) {
	for _, managed := range []bool{false, true} {
		name := "personal HOME store"
		if managed {
			name = "managed claude-home store"
		}
		t.Run(name, func(t *testing.T) {
			workDir := scopedResumeFixtureLayout(t, scopedWant(), managed, "sess-1")
			ok := scopedResumeProbe{ManagedClaude: managed, SessionID: "sess-1"}
			if reason := verifyScopedResumeBinding(scopedWant(), workDir, ok); reason != "" {
				t.Fatalf("reason = %q, want resume allowed", reason)
			}
			// The other layout's probe must not accept this env.
			wrong := scopedResumeProbe{ManagedClaude: !managed, SessionID: "sess-1"}
			if reason := verifyScopedResumeBinding(scopedWant(), workDir, wrong); reason != "session_store_missing" {
				t.Fatalf("wrong layout: reason = %q, want session_store_missing", reason)
			}
		})
	}
}

func TestVerifyScopedResumeBindingRequiresTheSessionTranscript(t *testing.T) {
	workDir := scopedResumeFixtureLayout(t, scopedWant(), false, "sess-1")
	cases := map[string]struct {
		session string
		want    string
	}{
		"other session in the same store": {"sess-2", "transcript_missing"},
		"path-like session id":            {"../sess-1", "session_id_invalid"},
		"dot-dot session id":              {"..", "session_id_invalid"},
	}
	for name, tc := range cases {
		if got := verifyScopedResumeBinding(scopedWant(), workDir, scopedResumeProbe{SessionID: tc.session}); got != tc.want {
			t.Errorf("%s: reason = %q, want %q", name, got, tc.want)
		}
	}
	t.Run("empty transcript", func(t *testing.T) {
		wd := scopedResumeFixtureLayout(t, scopedWant(), false, "sess-1")
		tr := filepath.Join(claudeScopedSessionStore(filepath.Dir(wd), false), encodeTranscriptCwd(wd), "sess-1.jsonl")
		if err := os.WriteFile(tr, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if got := verifyScopedResumeBinding(scopedWant(), wd, scopedResumeProbe{SessionID: "sess-1"}); got != "transcript_missing" {
			t.Fatalf("reason = %q, want transcript_missing", got)
		}
	})
	t.Run("empty projects store is not enough", func(t *testing.T) {
		wd := scopedResumeFixtureLayout(t, scopedWant(), false, "")
		if got := verifyScopedResumeBinding(scopedWant(), wd, scopedResumeProbe{SessionID: "sess-1"}); got != "transcript_missing" {
			t.Fatalf("reason = %q, want transcript_missing", got)
		}
	})
}
