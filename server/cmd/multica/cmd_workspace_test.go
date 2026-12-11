package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/multica-ai/multica/server/internal/cli"
)

// newWorkspaceSwitchTestCmd builds a standalone cobra command with the flags
// runWorkspaceSwitch reads. We can't reuse the real workspaceSwitchCmd because
// it has no parent root carrying --workspace-id / --profile / --server-url.
func newWorkspaceSwitchTestCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "switch"}
	cmd.Flags().String("workspace-id", "", "")
	cmd.Flags().String("profile", "", "")
	cmd.Flags().String("server-url", "", "")
	return cmd
}

func newWorkspaceCreateTestCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "create"}
	cmd.Flags().String("workspace-id", "", "")
	cmd.Flags().String("profile", "", "")
	cmd.Flags().String("server-url", "", "")
	cmd.Flags().String("name", "", "")
	cmd.Flags().String("slug", "", "")
	cmd.Flags().String("description", "", "")
	cmd.Flags().Bool("description-stdin", false, "")
	cmd.Flags().String("context", "", "")
	cmd.Flags().Bool("context-stdin", false, "")
	cmd.Flags().String("issue-prefix", "", "")
	cmd.Flags().String("output", "json", "")
	return cmd
}

// decodeWorkspaceCreateBody mirrors the real POST /api/workspaces contract:
// it rejects a body missing name or slug with 400 (as CreateWorkspace does) so
// a CLI regression that drops slug surfaces as a failing request instead of
// being masked by a mock that fabricates the field.
func decodeWorkspaceCreateBody(t *testing.T, w http.ResponseWriter, r *http.Request) (map[string]any, bool) {
	t.Helper()
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		t.Fatalf("decode request body: %v", err)
	}
	name, _ := body["name"].(string)
	slug, _ := body["slug"].(string)
	if strings.TrimSpace(name) == "" || strings.TrimSpace(slug) == "" {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": "name and slug are required"})
		return nil, false
	}
	return body, true
}

func TestRunWorkspaceCreatePostsWorkspaceAndDoesNotSwitchDefault(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/workspaces" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("X-Workspace-ID") != "" {
			t.Fatalf("X-Workspace-ID = %q, want empty for workspace creation", r.Header.Get("X-Workspace-ID"))
		}
		body, ok := decodeWorkspaceCreateBody(t, w, r)
		if !ok {
			return
		}
		gotBody = body
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{
			"id":           "33333333-3333-3333-3333-333333333333",
			"name":         "Growth Team",
			"slug":         "growth-team",
			"description":  "Handles GTM work",
			"context":      "Launch notes",
			"issue_prefix": "GRO",
		})
	}))
	defer srv.Close()

	redirectTestHome(t, t.TempDir())
	t.Setenv("MULTICA_SERVER_URL", srv.URL)
	t.Setenv("MULTICA_TOKEN", "test-token")
	t.Setenv("MULTICA_WORKSPACE_ID", "existing-workspace")
	if err := cli.SaveCLIConfig(cli.CLIConfig{WorkspaceID: "existing-workspace"}); err != nil {
		t.Fatalf("seed config: %v", err)
	}

	cmd := newWorkspaceCreateTestCmd()
	for name, value := range map[string]string{
		"name":         "Growth Team",
		"slug":         "growth-team",
		"description":  `Handles\nGTM work`,
		"context":      "Launch notes",
		"issue-prefix": "GRO",
	} {
		if err := cmd.Flags().Set(name, value); err != nil {
			t.Fatalf("set --%s: %v", name, err)
		}
	}

	out, err := captureStdout(t, func() error {
		return runWorkspaceCreate(cmd, nil)
	})
	if err != nil {
		t.Fatalf("runWorkspaceCreate: %v", err)
	}

	if gotBody["name"] != "Growth Team" {
		t.Errorf("name = %v, want Growth Team", gotBody["name"])
	}
	if gotBody["slug"] != "growth-team" {
		t.Errorf("slug = %v, want growth-team", gotBody["slug"])
	}
	if gotBody["description"] != `Handles\nGTM work` {
		t.Errorf("description = %q, want literal backslashes", gotBody["description"])
	}
	if gotBody["context"] != "Launch notes" {
		t.Errorf("context = %v, want Launch notes", gotBody["context"])
	}
	if gotBody["issue_prefix"] != "GRO" {
		t.Errorf("issue_prefix = %v, want GRO", gotBody["issue_prefix"])
	}

	var printed map[string]any
	if err := json.Unmarshal([]byte(out), &printed); err != nil {
		t.Fatalf("decode stdout JSON %q: %v", out, err)
	}
	if printed["id"] != "33333333-3333-3333-3333-333333333333" {
		t.Errorf("printed id = %v, want created workspace id", printed["id"])
	}

	cfg, err := cli.LoadCLIConfig()
	if err != nil {
		t.Fatalf("LoadCLIConfig: %v", err)
	}
	if cfg.WorkspaceID != "existing-workspace" {
		t.Errorf("workspace_id = %q, want existing-workspace (create must not auto-switch)", cfg.WorkspaceID)
	}
}

func TestRunWorkspaceCreateRequiresName(t *testing.T) {
	cmd := newWorkspaceCreateTestCmd()
	err := runWorkspaceCreate(cmd, nil)
	if err == nil {
		t.Fatal("expected missing --name error")
	}
	if !strings.Contains(err.Error(), "--name is required") {
		t.Fatalf("error = %q, want --name is required", err)
	}
}

func TestRunWorkspaceCreateRequiresSlug(t *testing.T) {
	cmd := newWorkspaceCreateTestCmd()
	if err := cmd.Flags().Set("name", "Growth Team"); err != nil {
		t.Fatalf("set --name: %v", err)
	}
	err := runWorkspaceCreate(cmd, nil)
	if err == nil {
		t.Fatal("expected missing --slug error")
	}
	if !strings.Contains(err.Error(), "--slug is required") {
		t.Fatalf("error = %q, want --slug is required", err)
	}
}

func TestRunWorkspaceCreateRejectsDualStdin(t *testing.T) {
	cmd := newWorkspaceCreateTestCmd()
	for name, value := range map[string]string{
		"name":              "Growth Team",
		"slug":              "growth-team",
		"description-stdin": "true",
		"context-stdin":     "true",
	} {
		if err := cmd.Flags().Set(name, value); err != nil {
			t.Fatalf("set --%s: %v", name, err)
		}
	}
	_, err := buildWorkspaceCreateBody(cmd)
	if err == nil {
		t.Fatal("expected mutually-exclusive stdin error")
	}
	if !strings.Contains(err.Error(), "cannot be combined") {
		t.Fatalf("error = %q, want stdin combination rejection", err)
	}
}

func TestRunWorkspaceCreateReadsDescriptionFromStdin(t *testing.T) {
	cmd := newWorkspaceCreateTestCmd()
	for name, value := range map[string]string{
		"name":              "Growth Team",
		"slug":              "growth-team",
		"description-stdin": "true",
	} {
		if err := cmd.Flags().Set(name, value); err != nil {
			t.Fatalf("set --%s: %v", name, err)
		}
	}

	var got map[string]any
	pipeStdin(t, "line1\nline2\n", func() {
		b, err := buildWorkspaceCreateBody(cmd)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		got = b
	})
	if got["description"] != "line1\nline2" {
		t.Errorf("description = %q, want stdin content", got["description"])
	}
	if got["slug"] != "growth-team" {
		t.Errorf("slug = %v, want growth-team (must still be sent)", got["slug"])
	}
}

func TestRunWorkspaceCreatePrintsTable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/workspaces" {
			http.NotFound(w, r)
			return
		}
		if _, ok := decodeWorkspaceCreateBody(t, w, r); !ok {
			return
		}
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{
			"id":          "44444444-4444-4444-4444-444444444444",
			"name":        "Support Team",
			"slug":        "support-team",
			"description": "A workspace for support operations",
			"context":     "Customer support workflows",
		})
	}))
	defer srv.Close()

	redirectTestHome(t, t.TempDir())
	t.Setenv("MULTICA_SERVER_URL", srv.URL)
	t.Setenv("MULTICA_TOKEN", "test-token")

	cmd := newWorkspaceCreateTestCmd()
	_ = cmd.Flags().Set("name", "Support Team")
	_ = cmd.Flags().Set("slug", "support-team")
	_ = cmd.Flags().Set("output", "table")

	out, err := captureStdout(t, func() error {
		return runWorkspaceCreate(cmd, nil)
	})
	if err != nil {
		t.Fatalf("runWorkspaceCreate: %v", err)
	}

	for _, want := range []string{"ID", "NAME", "SLUG", "Support Team", "support-team"} {
		if !strings.Contains(out, want) {
			t.Errorf("table output %q does not contain %q", out, want)
		}
	}
}

func TestRunWorkspaceSwitch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/workspaces" {
			http.NotFound(w, r)
			return
		}
		json.NewEncoder(w).Encode([]map[string]any{
			{"id": "11111111-1111-1111-1111-111111111111", "name": "Alpha", "slug": "alpha"},
			{"id": "22222222-2222-2222-2222-222222222222", "name": "Beta", "slug": "beta"},
		})
	}))
	defer srv.Close()

	// Isolate HOME so the test never touches the developer's ~/.multica.
	redirectTestHome(t, t.TempDir())
	t.Setenv("MULTICA_SERVER_URL", srv.URL)
	t.Setenv("MULTICA_TOKEN", "test-token")
	t.Setenv("MULTICA_WORKSPACE_ID", "")

	t.Run("switches by slug and persists workspace_id", func(t *testing.T) {
		cmd := newWorkspaceSwitchTestCmd()
		if err := runWorkspaceSwitch(cmd, []string{"beta"}); err != nil {
			t.Fatalf("runWorkspaceSwitch: %v", err)
		}
		cfg, err := cli.LoadCLIConfig()
		if err != nil {
			t.Fatalf("LoadCLIConfig: %v", err)
		}
		if cfg.WorkspaceID != "22222222-2222-2222-2222-222222222222" {
			t.Errorf("workspace_id = %q, want Beta's id", cfg.WorkspaceID)
		}
	})

	t.Run("rejects unknown workspace and leaves config untouched", func(t *testing.T) {
		// Seed a known workspace_id so we can verify it is NOT clobbered on
		// failure — the issue's acceptance criteria explicitly call this out.
		if err := cli.SaveCLIConfig(cli.CLIConfig{WorkspaceID: "11111111-1111-1111-1111-111111111111"}); err != nil {
			t.Fatalf("seed config: %v", err)
		}

		cmd := newWorkspaceSwitchTestCmd()
		err := runWorkspaceSwitch(cmd, []string{"does-not-exist"})
		if err == nil {
			t.Fatal("expected error for unknown workspace")
		}

		cfg, _ := cli.LoadCLIConfig()
		if cfg.WorkspaceID != "11111111-1111-1111-1111-111111111111" {
			t.Errorf("workspace_id = %q, expected it to stay on Alpha's id when switch fails", cfg.WorkspaceID)
		}
	})

	t.Run("isolates by profile", func(t *testing.T) {
		cmd := newWorkspaceSwitchTestCmd()
		_ = cmd.Flags().Set("profile", "staging")
		if err := runWorkspaceSwitch(cmd, []string{"alpha"}); err != nil {
			t.Fatalf("runWorkspaceSwitch: %v", err)
		}

		// The staging profile picked up Alpha; the default profile (touched
		// earlier in this test) must remain unaffected.
		stagingCfg, err := cli.LoadCLIConfigForProfile("staging")
		if err != nil {
			t.Fatalf("load staging config: %v", err)
		}
		if stagingCfg.WorkspaceID != "11111111-1111-1111-1111-111111111111" {
			t.Errorf("staging workspace_id = %q, want Alpha's id", stagingCfg.WorkspaceID)
		}

		// Verify the staging profile config landed in the expected path.
		path, _ := cli.CLIConfigPathForProfile("staging")
		wantSuffix := filepath.Join(".multica", "profiles", "staging", "config.json")
		if !strings.HasSuffix(path, wantSuffix) {
			t.Errorf("staging config path = %q, want suffix %q", path, wantSuffix)
		}
		if _, err := os.Stat(path); err != nil {
			t.Errorf("expected staging config file at %s, got %v", path, err)
		}
	})
}

func TestRunWorkspaceSwitchFailsClosedInTaskContext(t *testing.T) {
	redirectTestHome(t, t.TempDir())
	t.Setenv("MULTICA_AGENT_ID", "agent-test")
	t.Setenv("MULTICA_TASK_ID", "task-test")
	t.Setenv("MULTICA_TOKEN", "mat_task_sentinel")
	t.Setenv("MULTICA_SERVER_URL", "https://task.invalid")
	t.Setenv("MULTICA_WORKSPACE_ID", "task-workspace")
	t.Setenv("MULTICA_TASK_CONFIG_ROOT", filepath.Join(t.TempDir(), "task-multica"))

	err := runWorkspaceSwitch(newWorkspaceSwitchTestCmd(), []string{"target"})
	if err == nil || !strings.Contains(err.Error(), "not available inside a daemon-managed task") {
		t.Fatalf("runWorkspaceSwitch error = %v, want task-context guard before API or profile access", err)
	}
}

func TestFetchWorkspacesExplainsPortOnlyFailClosedContext(t *testing.T) {
	t.Chdir(t.TempDir())
	redirectTestHome(t, t.TempDir())
	t.Setenv("MULTICA_AGENT_ID", "")
	t.Setenv("MULTICA_TASK_ID", "")
	t.Setenv(cli.TaskConfigRootEnv, "")
	t.Setenv("MULTICA_DAEMON_PORT", "20032")
	t.Setenv("MULTICA_SERVER_URL", "https://api.example.test")
	t.Setenv("MULTICA_TOKEN", "")
	if err := cli.SaveCLIConfig(cli.CLIConfig{Token: "mul_owner_pat"}); err != nil {
		t.Fatalf("seed config: %v", err)
	}

	_, err := fetchWorkspaces(t.Context(), newWorkspaceSwitchTestCmd())
	if err == nil || !strings.Contains(err.Error(), "MULTICA_DAEMON_PORT") || !strings.Contains(err.Error(), "remove") {
		t.Fatalf("fetchWorkspaces error = %v, want stale port recovery guidance", err)
	}
}

func TestResolveWorkspaceByIDOrSlug(t *testing.T) {
	workspaces := []workspaceSummary{
		{ID: "11111111-1111-1111-1111-111111111111", Name: "Alpha", Slug: "alpha"},
		{ID: "22222222-2222-2222-2222-222222222222", Name: "Beta", Slug: "beta"},
	}

	t.Run("matches by exact UUID", func(t *testing.T) {
		ws, err := resolveWorkspaceByIDOrSlug(workspaces, "22222222-2222-2222-2222-222222222222")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if ws.Name != "Beta" {
			t.Errorf("got %q, want Beta", ws.Name)
		}
	})

	t.Run("matches by slug", func(t *testing.T) {
		ws, err := resolveWorkspaceByIDOrSlug(workspaces, "alpha")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if ws.ID != "11111111-1111-1111-1111-111111111111" {
			t.Errorf("got id %q, want alpha's id", ws.ID)
		}
	})

	t.Run("slug match is case-insensitive", func(t *testing.T) {
		ws, err := resolveWorkspaceByIDOrSlug(workspaces, "ALPHA")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if ws.Slug != "alpha" {
			t.Errorf("got %q, want alpha", ws.Slug)
		}
	})

	t.Run("unknown target returns access-style error", func(t *testing.T) {
		_, err := resolveWorkspaceByIDOrSlug(workspaces, "gamma")
		if err == nil {
			t.Fatal("expected error for unknown workspace")
		}
		// The error should hint at running 'workspace list' so the user has an
		// actionable next step. We treat it as a soft contract because it is
		// the message users see when they typo a slug.
		if !strings.Contains(err.Error(), "workspace list") {
			t.Errorf("error %q should reference 'workspace list'", err)
		}
	})

	t.Run("empty target is rejected", func(t *testing.T) {
		_, err := resolveWorkspaceByIDOrSlug(workspaces, "   ")
		if err == nil {
			t.Fatal("expected error for empty target")
		}
	})

	t.Run("whitespace-padded target is trimmed", func(t *testing.T) {
		ws, err := resolveWorkspaceByIDOrSlug(workspaces, "  beta  ")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if ws.Name != "Beta" {
			t.Errorf("got %q, want Beta", ws.Name)
		}
	})

	t.Run("matches unique short UUID prefix", func(t *testing.T) {
		ws, err := resolveWorkspaceByIDOrSlug(workspaces, "2222")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if ws.Name != "Beta" {
			t.Errorf("got %q, want Beta", ws.Name)
		}
	})

	t.Run("short UUID prefix with dashes is accepted", func(t *testing.T) {
		ws, err := resolveWorkspaceByIDOrSlug(workspaces, "1111-11")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if ws.Name != "Alpha" {
			t.Errorf("got %q, want Alpha", ws.Name)
		}
	})

	t.Run("ambiguous prefix lists all matches", func(t *testing.T) {
		ambiguous := []workspaceSummary{
			{ID: "ab123456-0000-0000-0000-000000000001", Name: "First", Slug: "first"},
			{ID: "ab129999-0000-0000-0000-000000000002", Name: "Second", Slug: "second"},
		}
		_, err := resolveWorkspaceByIDOrSlug(ambiguous, "ab12")
		if err == nil {
			t.Fatal("expected ambiguous prefix error")
		}
		if !strings.Contains(err.Error(), "ambiguous") {
			t.Errorf("error = %q, want it to mention 'ambiguous'", err)
		}
		// Both candidate IDs must surface so the user can disambiguate without
		// re-running `workspace list`.
		if !strings.Contains(err.Error(), "ab123456") || !strings.Contains(err.Error(), "ab129999") {
			t.Errorf("error = %q, want both candidate IDs", err)
		}
	})

	t.Run("slug wins over colliding UUID prefix", func(t *testing.T) {
		// If a workspace's slug equals another workspace's UUID prefix, the
		// slug must take priority — that's the value users actually see in
		// `workspace list`.
		collision := []workspaceSummary{
			{ID: "deadbeef-0000-0000-0000-000000000001", Name: "Hex", Slug: "hex"},
			{ID: "feedface-0000-0000-0000-000000000002", Name: "Decoy", Slug: "deadbeef"},
		}
		ws, err := resolveWorkspaceByIDOrSlug(collision, "deadbeef")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if ws.Name != "Decoy" {
			t.Errorf("got %q, want Decoy (slug match should beat UUID prefix)", ws.Name)
		}
	})

	t.Run("non-hex unknown target falls through to not-found", func(t *testing.T) {
		// 'gamma' has letters outside the hex range, so it cannot reach the
		// prefix branch — must surface the not-found error pointing the user
		// at `workspace list`.
		_, err := resolveWorkspaceByIDOrSlug(workspaces, "gamma")
		if err == nil {
			t.Fatal("expected error for unknown workspace")
		}
		if !strings.Contains(err.Error(), "workspace list") {
			t.Errorf("error = %q, want it to reference 'workspace list'", err)
		}
	})

	t.Run("prefix shorter than 4 hex chars is rejected", func(t *testing.T) {
		// Too-short prefixes would collide with random hex substrings; the
		// resolver must surface the not-found error rather than silently
		// returning a wrong workspace.
		_, err := resolveWorkspaceByIDOrSlug(workspaces, "11")
		if err == nil {
			t.Fatal("expected error for 2-char prefix")
		}
		if !strings.Contains(err.Error(), "workspace list") {
			t.Errorf("error = %q, want it to reference 'workspace list'", err)
		}
	})
}

// resetWorkspaceUpdateFlags clears every flag on workspaceUpdateCmd and marks
// each as not-Changed. The cobra.Command instance is a process-wide singleton,
// so previous subtests leak state into the next one without this guard.
func resetWorkspaceUpdateFlags(t *testing.T) {
	t.Helper()
	flags := workspaceUpdateCmd.Flags()
	for _, name := range []string{"name", "description", "context", "context-file", "issue-prefix", "expected-before-digest", "compact-prompt-file", "idle-guard-mode", "idle-guard-after-hours", "time-wakeup-skip-mode", "auto-close-mode", "blocked-run-skip-mode", "run-guard-mode", "run-budget-mode", "wakeup-live-join-mode", "ask-guard-mode", "commit-author-app", "load-smoothing-ceiling-enabled", "compact-agent", "merge-queue-routing", "merge-queue-bindings", "merge-queue-watch-issue", "routing-agent", "routing-fallback-agent", "routing-statuses", "routing-overrides"} {
		_ = flags.Set(name, "")
		if f := flags.Lookup(name); f != nil {
			f.Changed = false
		}
	}
	for _, name := range []string{"description-stdin", "context-stdin"} {
		_ = flags.Set(name, "false")
		if f := flags.Lookup(name); f != nil {
			f.Changed = false
		}
	}
}

func setStringFlag(t *testing.T, name, value string) {
	t.Helper()
	if err := workspaceUpdateCmd.Flags().Set(name, value); err != nil {
		t.Fatalf("set --%s: %v", name, err)
	}
}

func setBoolFlag(t *testing.T, name string, value bool) {
	t.Helper()
	v := "false"
	if value {
		v = "true"
	}
	if err := workspaceUpdateCmd.Flags().Set(name, v); err != nil {
		t.Fatalf("set --%s: %v", name, err)
	}
}

func TestBuildWorkspaceUpdateBody(t *testing.T) {
	t.Run("only changed flags appear in body", func(t *testing.T) {
		resetWorkspaceUpdateFlags(t)
		setStringFlag(t, "name", "Acme Eng")

		body, err := buildWorkspaceUpdateBody(workspaceUpdateCmd)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if got, _ := body["name"].(string); got != "Acme Eng" {
			t.Errorf("name = %v, want Acme Eng", body["name"])
		}
		for _, key := range []string{"description", "context", "issue_prefix"} {
			if _, present := body[key]; present {
				t.Errorf("%s should not appear when its flag was not set, got %v", key, body)
			}
		}
	})

	t.Run("multiple fields combine into one PATCH body", func(t *testing.T) {
		resetWorkspaceUpdateFlags(t)
		setStringFlag(t, "name", "Acme")
		setStringFlag(t, "description", `line1\nline2`)
		setStringFlag(t, "issue-prefix", "ENG")

		body, err := buildWorkspaceUpdateBody(workspaceUpdateCmd)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if body["name"] != "Acme" {
			t.Errorf("name = %v, want Acme", body["name"])
		}
		// Inline text retains literal backslashes.
		if body["description"] != `line1\nline2` {
			t.Errorf("description = %q, want literal backslashes", body["description"])
		}
		if body["issue_prefix"] != "ENG" {
			t.Errorf("issue_prefix = %v, want ENG", body["issue_prefix"])
		}
	})

	t.Run("inline + stdin is rejected for description", func(t *testing.T) {
		resetWorkspaceUpdateFlags(t)
		setStringFlag(t, "description", "inline")
		setBoolFlag(t, "description-stdin", true)

		if _, err := buildWorkspaceUpdateBody(workspaceUpdateCmd); err == nil {
			t.Fatalf("expected mutually-exclusive error for --description and --description-stdin")
		}
	})

	t.Run("context-stdin reads from stdin", func(t *testing.T) {
		resetWorkspaceUpdateFlags(t)
		setBoolFlag(t, "context-stdin", true)

		stdinBody := "first\nsecond line with literal \\n\n"
		var got map[string]any
		pipeStdin(t, stdinBody, func() {
			b, err := buildWorkspaceUpdateBody(workspaceUpdateCmd)
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			got = b
		})
		want := "first\nsecond line with literal \\n"
		if got["context"] != want {
			t.Errorf("context = %q, want %q", got["context"], want)
		}
	})

	t.Run("empty issue-prefix is rejected", func(t *testing.T) {
		resetWorkspaceUpdateFlags(t)
		setStringFlag(t, "issue-prefix", "")
		// Force Changed=true so the flag is treated as "explicitly passed".
		if f := workspaceUpdateCmd.Flags().Lookup("issue-prefix"); f != nil {
			f.Changed = true
		}

		_, err := buildWorkspaceUpdateBody(workspaceUpdateCmd)
		if err == nil {
			t.Fatalf("expected error when --issue-prefix is empty")
		}
		if !strings.Contains(err.Error(), "cannot be empty") {
			t.Errorf("error = %q, want it to mention 'cannot be empty'", err)
		}
	})

	t.Run("whitespace-only issue-prefix is rejected", func(t *testing.T) {
		resetWorkspaceUpdateFlags(t)
		setStringFlag(t, "issue-prefix", "   ")
		if f := workspaceUpdateCmd.Flags().Lookup("issue-prefix"); f != nil {
			f.Changed = true
		}
		if _, err := buildWorkspaceUpdateBody(workspaceUpdateCmd); err == nil {
			t.Fatalf("expected error when --issue-prefix is whitespace-only")
		}
	})

	t.Run("no flags set produces empty body", func(t *testing.T) {
		resetWorkspaceUpdateFlags(t)
		body, err := buildWorkspaceUpdateBody(workspaceUpdateCmd)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if len(body) != 0 {
			t.Errorf("body = %v, want empty", body)
		}
	})
}

func newWorkspaceMemberInviteTestCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "invite"}
	cmd.Flags().String("server-url", "", "")
	cmd.Flags().String("workspace-id", "", "")
	cmd.Flags().String("profile", "", "")
	cmd.Flags().String("role", "member", "")
	cmd.Flags().String("output", "json", "")
	return cmd
}

func TestRunWorkspaceMemberInvitePostsInvitation(t *testing.T) {
	redirectTestHome(t, t.TempDir())
	t.Setenv("MULTICA_TOKEN", "test-token")
	t.Setenv("MULTICA_WORKSPACE_ID", "workspace-123")

	var gotMethod, gotPath string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		if r.Header.Get("X-Workspace-ID") != "workspace-123" {
			t.Fatalf("X-Workspace-ID = %q, want workspace-123", r.Header.Get("X-Workspace-ID"))
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"invitee_email": "alice@example.com",
			"role":          "member",
			"status":        "pending",
		})
	}))
	defer srv.Close()
	t.Setenv("MULTICA_SERVER_URL", srv.URL)

	cmd := newWorkspaceMemberInviteTestCmd()
	// A mixed-case email should be lowercased before it is sent.
	if err := runWorkspaceMemberInvite(cmd, []string{"Alice@Example.com"}); err != nil {
		t.Fatalf("runWorkspaceMemberInvite: %v", err)
	}
	if gotMethod != http.MethodPost {
		t.Fatalf("method = %s, want POST", gotMethod)
	}
	if gotPath != "/api/workspaces/workspace-123/members" {
		t.Fatalf("path = %q, want /api/workspaces/workspace-123/members", gotPath)
	}
	if gotBody["email"] != "alice@example.com" {
		t.Fatalf("body email = %v, want alice@example.com", gotBody["email"])
	}
	if gotBody["role"] != "member" {
		t.Fatalf("body role = %v, want member (default)", gotBody["role"])
	}
}

func TestRunWorkspaceMemberInviteUsesWorkspaceArgAndRoleFlag(t *testing.T) {
	redirectTestHome(t, t.TempDir())
	t.Setenv("MULTICA_TOKEN", "test-token")

	const wsUUID = "11111111-1111-1111-1111-111111111111"
	var gotPath string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"invitee_email": "bob@example.com", "role": "admin", "status": "pending"})
	}))
	defer srv.Close()
	t.Setenv("MULTICA_SERVER_URL", srv.URL)

	cmd := newWorkspaceMemberInviteTestCmd()
	_ = cmd.Flags().Set("role", "admin")
	// A full UUID positional is forwarded as-is, without a /api/workspaces lookup.
	if err := runWorkspaceMemberInvite(cmd, []string{"bob@example.com", wsUUID}); err != nil {
		t.Fatalf("runWorkspaceMemberInvite: %v", err)
	}
	if gotPath != "/api/workspaces/"+wsUUID+"/members" {
		t.Fatalf("path = %q, want /api/workspaces/%s/members", gotPath, wsUUID)
	}
	if gotBody["role"] != "admin" {
		t.Fatalf("body role = %v, want admin", gotBody["role"])
	}
}

func TestRunWorkspaceMemberInviteRejectsOwnerRole(t *testing.T) {
	redirectTestHome(t, t.TempDir())
	t.Setenv("MULTICA_TOKEN", "test-token")
	t.Setenv("MULTICA_WORKSPACE_ID", "workspace-123")

	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
	}))
	defer srv.Close()
	t.Setenv("MULTICA_SERVER_URL", srv.URL)

	cmd := newWorkspaceMemberInviteTestCmd()
	_ = cmd.Flags().Set("role", "owner")
	if err := runWorkspaceMemberInvite(cmd, []string{"alice@example.com"}); err == nil {
		t.Fatal("expected error for --role owner, got nil")
	}
	if called {
		t.Fatal("owner role should be rejected client-side without an HTTP call")
	}
}

func TestRunWorkspaceMemberInviteRejectsUnknownRole(t *testing.T) {
	redirectTestHome(t, t.TempDir())
	t.Setenv("MULTICA_TOKEN", "test-token")
	t.Setenv("MULTICA_WORKSPACE_ID", "workspace-123")

	cmd := newWorkspaceMemberInviteTestCmd()
	_ = cmd.Flags().Set("role", "superuser")
	if err := runWorkspaceMemberInvite(cmd, []string{"alice@example.com"}); err == nil {
		t.Fatal("expected error for unknown --role, got nil")
	}
}

// ── CHE-789: digest-mode conditional updates ───────────────────────────────

const testDigestHex = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func setWorkspaceUpdateServerEnv(t *testing.T, serverURL string) {
	t.Helper()
	t.Chdir(t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("MULTICA_SERVER_URL", serverURL)
	t.Setenv("MULTICA_WORKSPACE_ID", "ws-1")
	t.Setenv("MULTICA_TOKEN", "test-token")
	t.Setenv("MULTICA_AGENT_ID", "")
	t.Setenv("MULTICA_TASK_ID", "")
	t.Setenv("MULTICA_DAEMON_PORT", "")
}

const testWorkspaceUUID = "f2b734e0-b6de-4414-8a27-a2f69b0ef843"

func TestBuildWorkspaceUpdateDigestBody(t *testing.T) {
	t.Run("builds single-field body with context and digest", func(t *testing.T) {
		resetWorkspaceUpdateFlags(t)
		setStringFlag(t, "context-file", writeCASFile(t, "new context text"))
		setStringFlag(t, "expected-before-digest", testDigestHex)

		body, err := buildWorkspaceUpdateDigestBody(workspaceUpdateCmd)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if len(body) != 2 {
			t.Fatalf("body = %v, want exactly 2 keys (context, expected_before_digest)", body)
		}
		if body["context"] != "new context text" {
			t.Errorf("context = %v, want new context text", body["context"])
		}
		if body["expected_before_digest"] != testDigestHex {
			t.Errorf("expected_before_digest = %v, want %v", body["expected_before_digest"], testDigestHex)
		}
	})

	t.Run("malformed digest rejected client-side", func(t *testing.T) {
		resetWorkspaceUpdateFlags(t)
		setStringFlag(t, "context-file", writeCASFile(t, "new context text"))
		setStringFlag(t, "expected-before-digest", "not-a-digest")

		_, err := buildWorkspaceUpdateDigestBody(workspaceUpdateCmd)
		if err == nil || !strings.Contains(err.Error(), "64 hex characters") {
			t.Fatalf("err = %v, want malformed digest rejection", err)
		}
	})

	t.Run("missing context is rejected", func(t *testing.T) {
		resetWorkspaceUpdateFlags(t)
		setStringFlag(t, "expected-before-digest", testDigestHex)

		_, err := buildWorkspaceUpdateDigestBody(workspaceUpdateCmd)
		if err == nil || !strings.Contains(err.Error(), "requires the new context") {
			t.Fatalf("err = %v, want missing-context rejection", err)
		}
	})

	t.Run("conflicting flag rejected client-side", func(t *testing.T) {
		resetWorkspaceUpdateFlags(t)
		setStringFlag(t, "context-file", writeCASFile(t, "new context text"))
		setStringFlag(t, "expected-before-digest", testDigestHex)
		setStringFlag(t, "name", "New Name")

		_, err := buildWorkspaceUpdateDigestBody(workspaceUpdateCmd)
		if err == nil || !strings.Contains(err.Error(), "--name") {
			t.Fatalf("err = %v, want conflicting --name rejection", err)
		}
	})

	t.Run("context-file participates in mutual exclusion with context-stdin", func(t *testing.T) {
		resetWorkspaceUpdateFlags(t)
		path := filepath.Join(t.TempDir(), "context.txt")
		if err := os.WriteFile(path, []byte("file content"), 0o600); err != nil {
			t.Fatalf("write context file: %v", err)
		}
		setBoolFlag(t, "context-stdin", true)
		setStringFlag(t, "context-file", path)
		setStringFlag(t, "expected-before-digest", testDigestHex)

		_, err := buildWorkspaceUpdateDigestBody(workspaceUpdateCmd)
		if err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
			t.Fatalf("err = %v, want mutually exclusive context/context-file rejection", err)
		}
	})
}

func TestResolveWorkspaceContextLosslessReadsFileVerbatim(t *testing.T) {
	resetWorkspaceUpdateFlags(t)
	want := "line one\n\nno trailing newline trimming: literal \\n stays\n"
	path := filepath.Join(t.TempDir(), "context.md")
	if err := os.WriteFile(path, []byte(want), 0o600); err != nil {
		t.Fatalf("write context file: %v", err)
	}
	setStringFlag(t, "context-file", path)

	got, ok, err := resolveWorkspaceContextLossless(workspaceUpdateCmd)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if !ok {
		t.Fatal("expected ok=true")
	}
	if got != want {
		t.Errorf("context = %q, want byte-for-byte %q", got, want)
	}
}

func TestResolveWorkspaceContextLosslessReadsStdinVerbatim(t *testing.T) {
	resetWorkspaceUpdateFlags(t)
	setBoolFlag(t, "context-stdin", true)

	want := "first\nsecond line with literal \\n and trailing newline\n"
	var got string
	pipeStdin(t, want, func() {
		v, ok, err := resolveWorkspaceContextLossless(workspaceUpdateCmd)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !ok {
			t.Fatal("expected ok=true")
		}
		got = v
	})
	if got != want {
		t.Errorf("context = %q, want byte-for-byte (no trailing-newline trim) %q", got, want)
	}
}

func TestResolveWorkspaceContextLosslessRejectsInvalidUTF8(t *testing.T) {
	resetWorkspaceUpdateFlags(t)
	path := filepath.Join(t.TempDir(), "bad.txt")
	if err := os.WriteFile(path, []byte{0xff, 0xfe}, 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	setStringFlag(t, "context-file", path)

	_, _, err := resolveWorkspaceContextLossless(workspaceUpdateCmd)
	if err == nil || !strings.Contains(err.Error(), "valid UTF-8") {
		t.Fatalf("err = %v, want invalid UTF-8 rejection", err)
	}
}

func TestResolveWorkspaceContextLosslessRejectsInvalidUTF8Inline(t *testing.T) {
	resetWorkspaceUpdateFlags(t)
	setStringFlag(t, "context", string([]byte{0xff, 0xfe}))

	_, _, err := resolveWorkspaceContextLossless(workspaceUpdateCmd)
	if err == nil || !strings.Contains(err.Error(), "valid UTF-8") {
		t.Fatalf("err = %v, want invalid UTF-8 rejection", err)
	}
}

func TestRunWorkspaceUpdateDigestModeRejectsInvalidUTF8FileWithoutHTTPCall(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
	}))
	defer srv.Close()
	setWorkspaceUpdateServerEnv(t, srv.URL)

	resetWorkspaceUpdateFlags(t)
	setStringFlag(t, "context-file", writeCASFile(t, string([]byte{0xff, 0xfe})))
	setStringFlag(t, "expected-before-digest", testDigestHex)

	err := runWorkspaceUpdate(workspaceUpdateCmd, []string{testWorkspaceUUID})
	if err == nil || !strings.Contains(err.Error(), "valid UTF-8") {
		t.Fatalf("err = %v, want invalid UTF-8 rejection", err)
	}
	if called {
		t.Fatal("invalid UTF-8 must be rejected client-side without an HTTP call")
	}
}

func TestRunWorkspaceUpdateDigestModeBuildsSingleFieldBody(t *testing.T) {
	var gotBody map[string]any
	var gotMethod string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		if r.URL.Path != "/api/workspaces/"+testWorkspaceUUID {
			http.NotFound(w, r)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"workspace":     map[string]any{"id": testWorkspaceUUID, "context": gotBody["context"]},
			"before_digest": "before123",
			"after_digest":  "after456",
		})
	}))
	defer srv.Close()
	setWorkspaceUpdateServerEnv(t, srv.URL)

	resetWorkspaceUpdateFlags(t)
	setStringFlag(t, "context-file", writeCASFile(t, "hermes-applied context"))
	setStringFlag(t, "expected-before-digest", testDigestHex)
	setStringFlag(t, "output", "json")

	out, err := captureStdout(t, func() error {
		return runWorkspaceUpdate(workspaceUpdateCmd, []string{testWorkspaceUUID})
	})
	if err != nil {
		t.Fatalf("runWorkspaceUpdate: %v", err)
	}
	if gotMethod != http.MethodPatch {
		t.Fatalf("method = %s, want PATCH", gotMethod)
	}
	if len(gotBody) != 2 {
		t.Fatalf("request body = %v, want exactly context + expected_before_digest", gotBody)
	}
	if gotBody["context"] != "hermes-applied context" {
		t.Errorf("context = %v, want hermes-applied context", gotBody["context"])
	}
	if gotBody["expected_before_digest"] != testDigestHex {
		t.Errorf("expected_before_digest = %v, want %v", gotBody["expected_before_digest"], testDigestHex)
	}

	var printed map[string]any
	if err := json.Unmarshal([]byte(out), &printed); err != nil {
		t.Fatalf("decode stdout JSON %q: %v", out, err)
	}
	if printed["before_digest"] != "before123" || printed["after_digest"] != "after456" {
		t.Errorf("printed digests = %v, want before123/after456", printed)
	}
}

func TestRunWorkspaceUpdateDigestModeRejectsMalformedDigestWithSlugTargetWithoutHTTPCall(t *testing.T) {
	// Regression for CHE-789 finding 2: when args[0] isn't a raw UUID,
	// resolveWorkspaceArg falls back to resolveWorkspaceRef, which issues a
	// real GET /api/workspaces to resolve the slug/prefix. Digest-mode
	// client-side validation must run and reject BEFORE that lookup, so a
	// malformed digest must never trigger the slug-resolution GET either.
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
	}))
	defer srv.Close()
	setWorkspaceUpdateServerEnv(t, srv.URL)

	resetWorkspaceUpdateFlags(t)
	setStringFlag(t, "context-file", writeCASFile(t, "new context"))
	setStringFlag(t, "expected-before-digest", "too-short")

	slugTarget := "my-workspace-slug"
	if uuidRegexp.MatchString(slugTarget) {
		t.Fatal("test target must not match uuidRegexp, or it would skip the slug-resolution path")
	}

	err := runWorkspaceUpdate(workspaceUpdateCmd, []string{slugTarget})
	if err == nil || !strings.Contains(err.Error(), "64 hex characters") {
		t.Fatalf("err = %v, want malformed digest rejection", err)
	}
	if called {
		t.Fatal("malformed digest must be rejected client-side before any HTTP call, including slug resolution")
	}
}

func TestRunWorkspaceUpdateDigestModeRejectsMalformedDigestWithoutHTTPCall(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
	}))
	defer srv.Close()
	setWorkspaceUpdateServerEnv(t, srv.URL)

	resetWorkspaceUpdateFlags(t)
	setStringFlag(t, "context-file", writeCASFile(t, "new context"))
	setStringFlag(t, "expected-before-digest", "too-short")

	err := runWorkspaceUpdate(workspaceUpdateCmd, []string{testWorkspaceUUID})
	if err == nil || !strings.Contains(err.Error(), "64 hex characters") {
		t.Fatalf("err = %v, want malformed digest rejection", err)
	}
	if called {
		t.Fatal("malformed digest must be rejected client-side without an HTTP call")
	}
}

func TestRunWorkspaceUpdateDigestModeRejectsConflictingFlagWithoutHTTPCall(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
	}))
	defer srv.Close()
	setWorkspaceUpdateServerEnv(t, srv.URL)

	resetWorkspaceUpdateFlags(t)
	setStringFlag(t, "context-file", writeCASFile(t, "new context"))
	setStringFlag(t, "expected-before-digest", testDigestHex)
	setStringFlag(t, "name", "conflicting name")

	err := runWorkspaceUpdate(workspaceUpdateCmd, []string{testWorkspaceUUID})
	if err == nil || !strings.Contains(err.Error(), "--name") {
		t.Fatalf("err = %v, want conflicting --name rejection", err)
	}
	if called {
		t.Fatal("conflicting flag combination must be rejected client-side without an HTTP call")
	}
}

func TestRunWorkspaceUpdateDigestModeSurfaces403WithoutRetry(t *testing.T) {
	callCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCount++
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": "actor is not permitted to write this field"})
	}))
	defer srv.Close()
	setWorkspaceUpdateServerEnv(t, srv.URL)

	resetWorkspaceUpdateFlags(t)
	setStringFlag(t, "context-file", writeCASFile(t, "attempted context"))
	setStringFlag(t, "expected-before-digest", testDigestHex)

	err := runWorkspaceUpdate(workspaceUpdateCmd, []string{testWorkspaceUUID})
	if err == nil {
		t.Fatal("expected error surfaced from 403 response")
	}
	var httpErr *cli.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("err = %v, want *cli.HTTPError", err)
	}
	if httpErr.StatusCode != http.StatusForbidden {
		t.Errorf("StatusCode = %d, want 403", httpErr.StatusCode)
	}
	if callCount != 1 {
		t.Errorf("server called %d times, want exactly 1 (no retry)", callCount)
	}
}

func TestRunWorkspaceUpdateDigestModeSurfaces409WithoutRetry(t *testing.T) {
	callCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCount++
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": "expected_before_digest is stale"})
	}))
	defer srv.Close()
	setWorkspaceUpdateServerEnv(t, srv.URL)

	resetWorkspaceUpdateFlags(t)
	setStringFlag(t, "context-file", writeCASFile(t, "attempted context"))
	setStringFlag(t, "expected-before-digest", testDigestHex)

	err := runWorkspaceUpdate(workspaceUpdateCmd, []string{testWorkspaceUUID})
	if err == nil {
		t.Fatal("expected error surfaced from 409 response")
	}
	var httpErr *cli.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("err = %v, want *cli.HTTPError", err)
	}
	if httpErr.StatusCode != http.StatusConflict {
		t.Errorf("StatusCode = %d, want 409", httpErr.StatusCode)
	}
	if callCount != 1 {
		t.Errorf("server called %d times, want exactly 1 (no retry)", callCount)
	}
}

func TestRunWorkspaceUpdateNonDigestModeUnchanged(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": testWorkspaceUUID, "name": gotBody["name"]})
	}))
	defer srv.Close()
	setWorkspaceUpdateServerEnv(t, srv.URL)

	resetWorkspaceUpdateFlags(t)
	setStringFlag(t, "name", "Plain Update")
	setStringFlag(t, "output", "json")

	if err := runWorkspaceUpdate(workspaceUpdateCmd, []string{testWorkspaceUUID}); err != nil {
		t.Fatalf("runWorkspaceUpdate: %v", err)
	}
	if gotBody["name"] != "Plain Update" {
		t.Errorf("name = %v, want Plain Update", gotBody["name"])
	}
	if _, present := gotBody["expected_before_digest"]; present {
		t.Errorf("expected_before_digest must not appear when --expected-before-digest was not set, got %v", gotBody)
	}
}

// CHE-1612: --compact-prompt-file sends only compact_prompt; "null" resets it.
func TestBuildWorkspaceUpdateBodyCompactPrompt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "compact.md")
	prompt := "Keep exact SHAs.\n\\n stays literal.\n"
	if err := os.WriteFile(path, []byte(prompt), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, testCase := range []struct {
		value string
		want  any
	}{{path, prompt}, {"null", nil}} {
		resetWorkspaceUpdateFlags(t)
		setStringFlag(t, "compact-prompt-file", testCase.value)
		body, err := buildWorkspaceUpdateBody(workspaceUpdateCmd)
		if err != nil {
			t.Fatalf("%s: %v", testCase.value, err)
		}
		value, present := body["compact_prompt"]
		if !present || value != testCase.want || len(body) != 1 {
			t.Errorf("%s: body = %#v, want only compact_prompt = %#v", testCase.value, body, testCase.want)
		}
	}
	resetWorkspaceUpdateFlags(t)
	setStringFlag(t, "compact-prompt-file", filepath.Join(t.TempDir(), "missing.md"))
	if _, err := buildWorkspaceUpdateBody(workspaceUpdateCmd); err == nil {
		t.Fatal("expected an error for a missing prompt file")
	}
}

// CHE-1612 review: digest mode updates context only, so the compact prompt
// flag must be rejected, not silently dropped.
func TestWorkspaceUpdateDigestRejectsCompactPromptFile(t *testing.T) {
	resetWorkspaceUpdateFlags(t)
	t.Cleanup(func() { resetWorkspaceUpdateFlags(t) })
	path := filepath.Join(t.TempDir(), "prompt.md")
	if err := os.WriteFile(path, []byte("New value"), 0o600); err != nil {
		t.Fatal(err)
	}
	setStringFlag(t, "context-file", path)
	setStringFlag(t, "expected-before-digest", strings.Repeat("0", 64))
	setStringFlag(t, "compact-prompt-file", path)
	_, err := buildWorkspaceUpdateDigestBody(workspaceUpdateCmd)
	if err == nil || !strings.Contains(err.Error(), "--compact-prompt-file") {
		t.Fatalf("err = %v, want a conflict naming --compact-prompt-file", err)
	}
}

// CHE-3296: the idle guard flags send only idle_started_guard, and only the
// fields the caller set.
func TestBuildWorkspaceUpdateBodyIdleGuard(t *testing.T) {
	for _, testCase := range []struct {
		flags map[string]string
		want  map[string]any
	}{
		{map[string]string{"idle-guard-mode": "shadow"}, map[string]any{"mode": "shadow"}},
		{map[string]string{"idle-guard-after-hours": "6"}, map[string]any{"after_hours": 6}},
		{map[string]string{"idle-guard-mode": "act", "idle-guard-after-hours": "72"}, map[string]any{"mode": "act", "after_hours": 72}},
	} {
		resetWorkspaceUpdateFlags(t)
		for name, value := range testCase.flags {
			setStringFlag(t, name, value)
		}
		body, err := buildWorkspaceUpdateBody(workspaceUpdateCmd)
		if err != nil {
			t.Fatalf("%v: %v", testCase.flags, err)
		}
		if !reflect.DeepEqual(body, map[string]any{"idle_started_guard": testCase.want}) {
			t.Errorf("%v: body = %#v, want only idle_started_guard = %#v", testCase.flags, body, testCase.want)
		}
	}
	for _, mode := range []string{"on", "", "ACT"} {
		resetWorkspaceUpdateFlags(t)
		setStringFlag(t, "idle-guard-mode", mode)
		if _, err := buildWorkspaceUpdateBody(workspaceUpdateCmd); err == nil {
			t.Errorf("mode %q: expected an error", mode)
		}
	}
	for _, hours := range []string{"0", "73"} {
		resetWorkspaceUpdateFlags(t)
		setStringFlag(t, "idle-guard-after-hours", hours)
		if _, err := buildWorkspaceUpdateBody(workspaceUpdateCmd); err == nil {
			t.Errorf("hours %q: expected an error", hours)
		}
	}
}

// CHE-5987: --time-wakeup-skip-mode sends only time_wakeup_skip.mode.
func TestBuildWorkspaceUpdateBodyTimeWakeupSkip(t *testing.T) {
	for _, mode := range []string{"off", "warn", "block"} {
		resetWorkspaceUpdateFlags(t)
		setStringFlag(t, "time-wakeup-skip-mode", mode)
		body, err := buildWorkspaceUpdateBody(workspaceUpdateCmd)
		if err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
		if want := map[string]any{"time_wakeup_skip": map[string]any{"mode": mode}}; !reflect.DeepEqual(body, want) {
			t.Errorf("%s: body = %#v, want %#v", mode, body, want)
		}
	}
	for _, mode := range []string{"on", "", "WARN"} {
		resetWorkspaceUpdateFlags(t)
		setStringFlag(t, "time-wakeup-skip-mode", mode)
		if _, err := buildWorkspaceUpdateBody(workspaceUpdateCmd); err == nil {
			t.Errorf("mode %q: expected an error", mode)
		}
	}
}

// CHE-5987 review F1: --time-wakeup-skip-mode patches settings.time_wakeup_skip
// alone, so combining it with any other update flag is refused and names both.
func TestBuildWorkspaceUpdateBodyTimeWakeupSkipConflicts(t *testing.T) {
	for _, other := range []struct{ flag, value string }{
		{"idle-guard-mode", "shadow"},
		{"idle-guard-after-hours", "6"},
		{"name", "x"},
		{"issue-prefix", "ABC"},
		{"routing-agent", "a1"},
	} {
		resetWorkspaceUpdateFlags(t)
		setStringFlag(t, "time-wakeup-skip-mode", "warn")
		setStringFlag(t, other.flag, other.value)
		_, err := buildWorkspaceUpdateBody(workspaceUpdateCmd)
		if err == nil || !strings.Contains(err.Error(), "--time-wakeup-skip-mode") || !strings.Contains(err.Error(), "--"+other.flag) {
			t.Errorf("%s: err = %v, want a conflict naming both flags", other.flag, err)
		}
	}
}

// CHE-6123: --ask-guard-mode sends only ask_guard_mode.
func TestBuildWorkspaceUpdateBodyAskGuardMode(t *testing.T) {
	for _, mode := range []string{"off", "warn", "block"} {
		resetWorkspaceUpdateFlags(t)
		setStringFlag(t, "ask-guard-mode", mode)
		body, err := buildWorkspaceUpdateBody(workspaceUpdateCmd)
		if err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
		if want := map[string]any{"ask_guard_mode": mode}; !reflect.DeepEqual(body, want) {
			t.Errorf("%s: body = %#v, want %#v", mode, body, want)
		}
	}
	for _, mode := range []string{"on", "", "BLOCK"} {
		resetWorkspaceUpdateFlags(t)
		setStringFlag(t, "ask-guard-mode", mode)
		if _, err := buildWorkspaceUpdateBody(workspaceUpdateCmd); err == nil {
			t.Errorf("mode %q: expected an error", mode)
		}
	}
}

// CHE-6969: --auto-close-mode sends only auto_close.mode and refuses any other flag.
func TestBuildWorkspaceUpdateBodyAutoCloseMode(t *testing.T) {
	for _, mode := range []string{"off", "warn", "block"} {
		resetWorkspaceUpdateFlags(t)
		setStringFlag(t, "auto-close-mode", mode)
		body, err := buildWorkspaceUpdateBody(workspaceUpdateCmd)
		if err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
		if want := map[string]any{"auto_close": map[string]any{"mode": mode}}; !reflect.DeepEqual(body, want) {
			t.Errorf("%s: body = %#v, want %#v", mode, body, want)
		}
	}
	for _, mode := range []string{"on", "", "BLOCK"} {
		resetWorkspaceUpdateFlags(t)
		setStringFlag(t, "auto-close-mode", mode)
		if _, err := buildWorkspaceUpdateBody(workspaceUpdateCmd); err == nil {
			t.Errorf("mode %q: expected an error", mode)
		}
	}
	for _, other := range []string{"time-wakeup-skip-mode", "ask-guard-mode", "name"} {
		resetWorkspaceUpdateFlags(t)
		setStringFlag(t, "auto-close-mode", "warn")
		setStringFlag(t, other, "warn")
		if _, err := buildWorkspaceUpdateBody(workspaceUpdateCmd); err == nil || !strings.Contains(err.Error(), "--auto-close-mode") {
			t.Errorf("with --%s: err = %v, want a conflict naming --auto-close-mode", other, err)
		}
	}
}

// CHE-6123: --ask-guard-mode patches one settings key, so combining it with
// any other update flag, including the other single-key mode flag, is refused.
func TestBuildWorkspaceUpdateBodyAskGuardModeConflicts(t *testing.T) {
	for _, other := range []struct{ flag, value string }{
		{"idle-guard-mode", "shadow"},
		{"idle-guard-after-hours", "6"},
		{"time-wakeup-skip-mode", "warn"},
		{"name", "x"},
		{"issue-prefix", "ABC"},
		{"routing-agent", "a1"},
	} {
		resetWorkspaceUpdateFlags(t)
		setStringFlag(t, "ask-guard-mode", "warn")
		setStringFlag(t, other.flag, other.value)
		_, err := buildWorkspaceUpdateBody(workspaceUpdateCmd)
		if err == nil || !strings.Contains(err.Error(), "--ask-guard-mode") || !strings.Contains(err.Error(), "--"+other.flag) {
			t.Errorf("%s: err = %v, want a conflict naming both flags", other.flag, err)
		}
	}
}

func TestWorkspaceUpdateDigestRejectsAskGuardMode(t *testing.T) {
	resetWorkspaceUpdateFlags(t)
	setStringFlag(t, "expected-before-digest", strings.Repeat("0", 64))
	setStringFlag(t, "ask-guard-mode", "warn")
	_, err := buildWorkspaceUpdateDigestBody(workspaceUpdateCmd)
	if err == nil || !strings.Contains(err.Error(), "--ask-guard-mode") {
		t.Fatalf("err = %v, want a conflict naming --ask-guard-mode", err)
	}
}

func TestBuildWorkspaceUpdateBodyCommitAuthorApp(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{"true", true},
		{"on", true},
		{"false", false},
		{"off", false},
	} {
		resetWorkspaceUpdateFlags(t)
		if err := workspaceUpdateCmd.Flags().Set("commit-author-app", tc.raw); err != nil {
			t.Fatalf("set --commit-author-app=%s: %v", tc.raw, err)
		}
		body, err := buildWorkspaceUpdateBody(workspaceUpdateCmd)
		if err != nil {
			t.Fatalf("%s: %v", tc.raw, err)
		}
		if want := map[string]any{"commit_author_app": tc.want}; !reflect.DeepEqual(body, want) {
			t.Errorf("%s: body = %#v, want %#v", tc.raw, body, want)
		}
	}
	for _, bad := range []string{"", "yes", "1", "TRUE"} {
		resetWorkspaceUpdateFlags(t)
		if err := workspaceUpdateCmd.Flags().Set("commit-author-app", bad); err != nil {
			t.Fatalf("set --commit-author-app=%s: %v", bad, err)
		}
		if _, err := buildWorkspaceUpdateBody(workspaceUpdateCmd); err == nil {
			t.Errorf("value %q: expected an error", bad)
		}
	}
	resetWorkspaceUpdateFlags(t)
	if err := workspaceUpdateCmd.Flags().Set("commit-author-app", "true"); err != nil {
		t.Fatalf("set --commit-author-app: %v", err)
	}
	setStringFlag(t, "name", "x")
	if _, err := buildWorkspaceUpdateBody(workspaceUpdateCmd); err == nil || !strings.Contains(err.Error(), "--commit-author-app") {
		t.Errorf("conflict err = %v, want --commit-author-app named", err)
	}

	resetWorkspaceUpdateFlags(t)
	setStringFlag(t, "expected-before-digest", strings.Repeat("0", 64))
	if err := workspaceUpdateCmd.Flags().Set("commit-author-app", "true"); err != nil {
		t.Fatalf("set --commit-author-app: %v", err)
	}
	if _, err := buildWorkspaceUpdateDigestBody(workspaceUpdateCmd); err == nil || !strings.Contains(err.Error(), "--commit-author-app") {
		t.Errorf("digest conflict err = %v, want --commit-author-app named", err)
	}
}

func TestBuildWorkspaceUpdateBodyLoadSmoothingCeilingEnabled(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{"true", true},
		{"on", true},
		{"false", false},
		{"off", false},
	} {
		resetWorkspaceUpdateFlags(t)
		if err := workspaceUpdateCmd.Flags().Set("load-smoothing-ceiling-enabled", tc.raw); err != nil {
			t.Fatalf("set --load-smoothing-ceiling-enabled=%s: %v", tc.raw, err)
		}
		body, err := buildWorkspaceUpdateBody(workspaceUpdateCmd)
		if err != nil {
			t.Fatalf("%s: %v", tc.raw, err)
		}
		if want := map[string]any{"load_smoothing_ceiling_enabled": tc.want}; !reflect.DeepEqual(body, want) {
			t.Errorf("%s: body = %#v, want %#v", tc.raw, body, want)
		}
	}
	for _, bad := range []string{"", "yes", "1", "TRUE"} {
		resetWorkspaceUpdateFlags(t)
		if err := workspaceUpdateCmd.Flags().Set("load-smoothing-ceiling-enabled", bad); err != nil {
			t.Fatalf("set --load-smoothing-ceiling-enabled=%s: %v", bad, err)
		}
		if _, err := buildWorkspaceUpdateBody(workspaceUpdateCmd); err == nil {
			t.Errorf("value %q: expected an error", bad)
		}
	}
	resetWorkspaceUpdateFlags(t)
	if err := workspaceUpdateCmd.Flags().Set("load-smoothing-ceiling-enabled", "false"); err != nil {
		t.Fatalf("set --load-smoothing-ceiling-enabled: %v", err)
	}
	setStringFlag(t, "name", "x")
	if _, err := buildWorkspaceUpdateBody(workspaceUpdateCmd); err == nil || !strings.Contains(err.Error(), "--load-smoothing-ceiling-enabled") {
		t.Errorf("conflict err = %v, want --load-smoothing-ceiling-enabled named", err)
	}
}

// The digest-mode update changes exactly one field, so the new flag conflicts
// with it like --idle-guard-mode does.
func TestWorkspaceUpdateDigestRejectsTimeWakeupSkip(t *testing.T) {
	resetWorkspaceUpdateFlags(t)
	setStringFlag(t, "expected-before-digest", strings.Repeat("0", 64))
	setStringFlag(t, "time-wakeup-skip-mode", "warn")
	_, err := buildWorkspaceUpdateDigestBody(workspaceUpdateCmd)
	if err == nil || !strings.Contains(err.Error(), "--time-wakeup-skip-mode") {
		t.Fatalf("err = %v, want a conflict naming --time-wakeup-skip-mode", err)
	}
}

func TestMergeRoutingFlagsKeepsUnnamedFields(t *testing.T) {
	resetWorkspaceUpdateFlags(t)
	current := map[string]any{"agent_id": "a1", "fallback_agent_id": "f1", "statuses": []any{"todo"}, "overrides": map[string]any{"todo": "o1"}}
	setStringFlag(t, "routing-agent", "a2")
	next, err := mergeRoutingFlags(workspaceUpdateCmd, current)
	if err != nil {
		t.Fatal(err)
	}
	if next["agent_id"] != "a2" || next["fallback_agent_id"] != "f1" || len(next["statuses"].([]any)) != 1 || next["overrides"].(map[string]any)["todo"] != "o1" {
		t.Fatalf("merge = %v", next)
	}

	resetWorkspaceUpdateFlags(t)
	setStringFlag(t, "routing-fallback-agent", "none")
	setStringFlag(t, "routing-statuses", "todo,blocked")
	setStringFlag(t, "routing-overrides", "todo=o2, blocked=o3")
	next, err = mergeRoutingFlags(workspaceUpdateCmd, current)
	if err != nil {
		t.Fatal(err)
	}
	overrides := next["overrides"].(map[string]string)
	if next["fallback_agent_id"] != "" || len(next["statuses"].([]string)) != 2 || overrides["todo"] != "o2" || overrides["blocked"] != "o3" {
		t.Fatalf("merge = %v", next)
	}

	resetWorkspaceUpdateFlags(t)
	setStringFlag(t, "routing-overrides", "todo")
	if _, err := mergeRoutingFlags(workspaceUpdateCmd, current); err == nil {
		t.Fatal("malformed override accepted")
	}
}

// CHE-4116: the --routing-* flags write the routing job through the
// background-agents body and leave the other jobs as they are.
func TestRoutingAliasBodyWritesTheRoutingJob(t *testing.T) {
	current := map[string]bgChain{
		"dm_title": {"agent_id": "d1"},
		"routing":  {"agent_id": "a1", "fallback_agent_id": "f1", "statuses": []any{"todo"}},
	}
	resetWorkspaceUpdateFlags(t)
	setStringFlag(t, "routing-agent", "a2")
	body, err := routingAliasBody(workspaceUpdateCmd, current)
	if err != nil {
		t.Fatal(err)
	}
	routing, _ := body["routing"].(map[string]any)
	if routing["agent_id"] != "a2" || routing["fallback_agent_id"] != "f1" || !reflect.DeepEqual(body["dm_title"], bgChain{"agent_id": "d1"}) {
		t.Fatalf("body = %v", body)
	}

	resetWorkspaceUpdateFlags(t)
	setStringFlag(t, "routing-agent", "none")
	body, err = routingAliasBody(workspaceUpdateCmd, current)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := body["routing"]; ok || body["dm_title"] == nil {
		t.Fatalf("routing off left body = %v", body)
	}
}

// CHE-6973: --blocked-run-skip-mode sends only blocked_run_skip.mode and refuses any other flag.
func TestBuildWorkspaceUpdateBodyBlockedRunSkipMode(t *testing.T) {
	for _, mode := range []string{"off", "warn", "block"} {
		resetWorkspaceUpdateFlags(t)
		setStringFlag(t, "blocked-run-skip-mode", mode)
		body, err := buildWorkspaceUpdateBody(workspaceUpdateCmd)
		if err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
		if want := map[string]any{"blocked_run_skip": map[string]any{"mode": mode}}; !reflect.DeepEqual(body, want) {
			t.Errorf("%s: body = %#v, want %#v", mode, body, want)
		}
	}
	for _, mode := range []string{"on", "", "BLOCK"} {
		resetWorkspaceUpdateFlags(t)
		setStringFlag(t, "blocked-run-skip-mode", mode)
		if _, err := buildWorkspaceUpdateBody(workspaceUpdateCmd); err == nil {
			t.Errorf("mode %q: expected an error", mode)
		}
	}
	for _, other := range []string{"auto-close-mode", "time-wakeup-skip-mode", "name"} {
		resetWorkspaceUpdateFlags(t)
		setStringFlag(t, "blocked-run-skip-mode", "warn")
		setStringFlag(t, other, "warn")
		if _, err := buildWorkspaceUpdateBody(workspaceUpdateCmd); err == nil || !strings.Contains(err.Error(), "--blocked-run-skip-mode") {
			t.Errorf("with --%s: err = %v, want a conflict naming --blocked-run-skip-mode", other, err)
		}
	}
}

// CHE-9026: --run-guard-mode and --run-budget-mode each send only their own
// settings key and refuse any other update flag.
func TestBuildWorkspaceUpdateBodyRunModes(t *testing.T) {
	for flag, key := range map[string]string{"run-guard-mode": "run_guard", "run-budget-mode": "run_budget", "wakeup-live-join-mode": "wakeup_live_join"} {
		for _, mode := range []string{"off", "warn", "block"} {
			resetWorkspaceUpdateFlags(t)
			setStringFlag(t, flag, mode)
			body, err := buildWorkspaceUpdateBody(workspaceUpdateCmd)
			if err != nil {
				t.Fatalf("%s %s: %v", flag, mode, err)
			}
			if want := map[string]any{key: map[string]any{"mode": mode}}; !reflect.DeepEqual(body, want) {
				t.Errorf("%s %s: body = %#v, want %#v", flag, mode, body, want)
			}
		}
		for _, mode := range []string{"on", "", "WARN"} {
			resetWorkspaceUpdateFlags(t)
			setStringFlag(t, flag, mode)
			if _, err := buildWorkspaceUpdateBody(workspaceUpdateCmd); err == nil {
				t.Errorf("%s %q: expected an error", flag, mode)
			}
		}
		for _, other := range []string{"ask-guard-mode", "name"} {
			resetWorkspaceUpdateFlags(t)
			setStringFlag(t, flag, "warn")
			setStringFlag(t, other, "warn")
			if _, err := buildWorkspaceUpdateBody(workspaceUpdateCmd); err == nil || !strings.Contains(err.Error(), "--"+flag) {
				t.Errorf("--%s with --%s: err = %v, want a conflict naming --%s", flag, other, err, flag)
			}
		}
	}
}

// CHE-9026: the owner rollout is one command, so the two run-limit flags may be
// given together. Each still sends only its own key, and a third update flag is
// refused with the pair.
func TestBuildWorkspaceUpdateBodyRunModesTogether(t *testing.T) {
	resetWorkspaceUpdateFlags(t)
	setStringFlag(t, "run-guard-mode", "warn")
	setStringFlag(t, "run-budget-mode", "warn")
	body, err := buildWorkspaceUpdateBody(workspaceUpdateCmd)
	want := map[string]any{"run_guard": map[string]any{"mode": "warn"}, "run_budget": map[string]any{"mode": "warn"}}
	if err != nil || !reflect.DeepEqual(body, want) {
		t.Fatalf("pair: body = %#v, err %v, want %#v", body, err, want)
	}

	resetWorkspaceUpdateFlags(t)
	setStringFlag(t, "run-guard-mode", "off")
	setStringFlag(t, "run-budget-mode", "block")
	body, err = buildWorkspaceUpdateBody(workspaceUpdateCmd)
	want = map[string]any{"run_guard": map[string]any{"mode": "off"}, "run_budget": map[string]any{"mode": "block"}}
	if err != nil || !reflect.DeepEqual(body, want) {
		t.Fatalf("pair with different modes: body = %#v, err %v, want %#v", body, err, want)
	}

	for _, bad := range [][2]string{{"on", "warn"}, {"warn", "on"}, {"", "warn"}} {
		resetWorkspaceUpdateFlags(t)
		setStringFlag(t, "run-guard-mode", bad[0])
		setStringFlag(t, "run-budget-mode", bad[1])
		if _, err := buildWorkspaceUpdateBody(workspaceUpdateCmd); err == nil {
			t.Errorf("pair %q/%q: expected an error", bad[0], bad[1])
		}
	}
	for _, other := range []string{"ask-guard-mode", "name"} {
		resetWorkspaceUpdateFlags(t)
		setStringFlag(t, "run-guard-mode", "warn")
		setStringFlag(t, "run-budget-mode", "warn")
		setStringFlag(t, other, "warn")
		if _, err := buildWorkspaceUpdateBody(workspaceUpdateCmd); err == nil {
			t.Errorf("pair with --%s: expected a conflict", other)
		}
	}
}

// CHE-7408: the --merge-queue-* flags send only their own settings keys, may be
// combined with each other, and are refused with any other update flag. The
// server validates the values (routing block included), so the CLI passes them on.
func TestBuildWorkspaceUpdateBodyMergeQueueFlags(t *testing.T) {
	resetWorkspaceUpdateFlags(t)
	setStringFlag(t, "merge-queue-routing", "warn")
	body, err := buildWorkspaceUpdateBody(workspaceUpdateCmd)
	if err != nil || !reflect.DeepEqual(body, map[string]any{"merge_queue_dequeue_routing": "warn"}) {
		t.Fatalf("routing: body = %#v, err %v", body, err)
	}

	resetWorkspaceUpdateFlags(t)
	setStringFlag(t, "merge-queue-routing", "off")
	setStringFlag(t, "merge-queue-bindings", `{"agents":["bot"],"people":["me"]}`)
	setStringFlag(t, "merge-queue-watch-issue", "01a1f14c-4bf5-7a02-9021-decf51944c61")
	body, err = buildWorkspaceUpdateBody(workspaceUpdateCmd)
	want := map[string]any{
		"merge_queue_dequeue_routing": "off",
		"merge_queue_actor_bindings":  map[string]any{"agents": []any{"bot"}, "people": []any{"me"}},
		"merge_queue_watch_issue":     "01a1f14c-4bf5-7a02-9021-decf51944c61",
	}
	if err != nil || !reflect.DeepEqual(body, want) {
		t.Fatalf("combined: body = %#v, err %v, want %#v", body, err, want)
	}

	resetWorkspaceUpdateFlags(t)
	setStringFlag(t, "merge-queue-watch-issue", "none")
	body, err = buildWorkspaceUpdateBody(workspaceUpdateCmd)
	if err != nil || !reflect.DeepEqual(body, map[string]any{"merge_queue_watch_issue": ""}) {
		t.Fatalf("clear: body = %#v, err %v", body, err)
	}

	// The server is the one place that refuses block; the CLI sends it on.
	resetWorkspaceUpdateFlags(t)
	setStringFlag(t, "merge-queue-routing", "block")
	if body, err = buildWorkspaceUpdateBody(workspaceUpdateCmd); err != nil || body["merge_queue_dequeue_routing"] != "block" {
		t.Fatalf("block: body = %#v, err %v", body, err)
	}

	resetWorkspaceUpdateFlags(t)
	setStringFlag(t, "merge-queue-bindings", "not json")
	if _, err = buildWorkspaceUpdateBody(workspaceUpdateCmd); err == nil || !strings.Contains(err.Error(), "--merge-queue-bindings") {
		t.Errorf("bad bindings JSON: err = %v, want one naming --merge-queue-bindings", err)
	}

	for _, other := range []string{"name", "ask-guard-mode", "time-wakeup-skip-mode", "issue-prefix"} {
		resetWorkspaceUpdateFlags(t)
		setStringFlag(t, "merge-queue-routing", "warn")
		setStringFlag(t, other, "x")
		if _, err = buildWorkspaceUpdateBody(workspaceUpdateCmd); err == nil || !strings.Contains(err.Error(), "--merge-queue-routing") || !strings.Contains(err.Error(), "--"+other) {
			t.Errorf("with --%s: err = %v, want a conflict naming both flags", other, err)
		}
	}
	// And the existing single-key flags refuse a merge-queue flag.
	resetWorkspaceUpdateFlags(t)
	setStringFlag(t, "ask-guard-mode", "warn")
	setStringFlag(t, "merge-queue-routing", "warn")
	if _, err = buildWorkspaceUpdateBody(workspaceUpdateCmd); err == nil || !strings.Contains(err.Error(), "--ask-guard-mode") {
		t.Errorf("ask-guard-mode with a merge-queue flag: err = %v", err)
	}
	// Digest mode forbids them too.
	resetWorkspaceUpdateFlags(t)
	setStringFlag(t, "expected-before-digest", strings.Repeat("a", 64))
	setStringFlag(t, "merge-queue-routing", "warn")
	if _, err = buildWorkspaceUpdateDigestBody(workspaceUpdateCmd); err == nil || !strings.Contains(err.Error(), "--merge-queue-routing") {
		t.Errorf("digest mode with a merge-queue flag: err = %v", err)
	}
}

// CHE-7666: `workspace capability-routing` prints only the capability_routing setting.
const capWS = "44444444-4444-4444-8444-444444444444"

func TestRunWorkspaceCapabilityRoutingPrintsTheSetting(t *testing.T) {
	table := map[string]any{"feat": map[string]any{"author": "a1", "reviewers": []any{"r1"}}}
	for name, settings := range map[string]map[string]any{
		"set":   {"capability_routing": table, "compact_prompt": "x"},
		"unset": {"compact_prompt": "x"},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/api/workspaces/"+capWS {
					http.NotFound(w, r)
					return
				}
				json.NewEncoder(w).Encode(map[string]any{"id": "ws-1", "settings": settings})
			}))
			defer srv.Close()
			redirectTestHome(t, t.TempDir())
			t.Setenv("MULTICA_SERVER_URL", srv.URL)
			t.Setenv("MULTICA_TOKEN", "mat_test-token")
			t.Setenv("MULTICA_WORKSPACE_ID", "ws-1")

			cmd := newWorkspaceCreateTestCmd()
			out, err := captureStdout(t, func() error { return runWorkspaceCapabilityRouting(cmd, []string{capWS}) })
			if err != nil {
				t.Fatal(err)
			}
			var printed map[string]any
			if err := json.Unmarshal([]byte(out), &printed); err != nil {
				t.Fatalf("stdout %q: %v", out, err)
			}
			want := map[string]any{}
			if v, ok := settings["capability_routing"].(map[string]any); ok {
				want = v
			}
			if !reflect.DeepEqual(printed, want) {
				t.Fatalf("printed %v, want %v", printed, want)
			}
		})
	}
}
