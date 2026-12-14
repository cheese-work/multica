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
	root := t.TempDir()
	workDir := filepath.Join(root, "workdir")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "home", ".claude", "projects"), 0o700); err != nil {
		t.Fatal(err)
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
		if reason := verifyScopedResumeBinding(scopedWant(), scopedResumeFixture(t, scopedWant())); reason != "" {
			t.Fatalf("reason = %q, want resume allowed", reason)
		}
	})
	t.Run("unscoped run is never gated here", func(t *testing.T) {
		if reason := verifyScopedResumeBinding(nil, ""); reason != "" {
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
			if got := verifyScopedResumeBinding(scopedWant(), scopedResumeFixture(t, stamped)); got != reason {
				t.Fatalf("reason = %q, want %q", got, reason)
			}
		})
	}
	t.Run("env built outside a scoped profile", func(t *testing.T) {
		if got := verifyScopedResumeBinding(scopedWant(), scopedResumeFixture(t, nil)); got != "unbound_env" {
			t.Fatalf("reason = %q, want unbound_env", got)
		}
	})
	t.Run("no prior env", func(t *testing.T) {
		if got := verifyScopedResumeBinding(scopedWant(), ""); got != "no_prior_env" {
			t.Fatalf("reason = %q, want no_prior_env", got)
		}
	})
	t.Run("corrupt provenance", func(t *testing.T) {
		workDir := scopedResumeFixture(t, scopedWant())
		if err := os.WriteFile(filepath.Join(filepath.Dir(workDir), ".managed_env.json"), []byte("{not json"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := verifyScopedResumeBinding(scopedWant(), workDir); got != "provenance_unreadable" {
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
		if got := verifyScopedResumeBinding(scopedWant(), workDir); got != "home_invalid" {
			t.Fatalf("reason = %q, want home_invalid", got)
		}
	})
	t.Run("claude session store missing", func(t *testing.T) {
		workDir := scopedResumeFixture(t, scopedWant())
		if err := os.RemoveAll(filepath.Join(filepath.Dir(workDir), "home", ".claude")); err != nil {
			t.Fatal(err)
		}
		if got := verifyScopedResumeBinding(scopedWant(), workDir); got != "session_store_missing" {
			t.Fatalf("reason = %q, want session_store_missing", got)
		}
	})
}
