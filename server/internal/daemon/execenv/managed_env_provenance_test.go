package execenv

import (
	"os"
	"path/filepath"
	"testing"
)

// TestPrepareManagedIssueEnvWritesProvenance verifies Prepare drops the
// reuse-eligibility marker for a normal (non-local) issue env, carrying the
// owning workspace/issue/agent. This is the artifact shouldReusePriorWorkdir
// keys off so a follow-up claimed before .gc_meta.json is written can still
// prove the workdir is a safe reuse target (MUL-4886).
func TestPrepareManagedIssueEnvWritesProvenance(t *testing.T) {
	root := t.TempDir()
	env, err := Prepare(PrepareParams{
		WorkspacesRoot: root,
		WorkspaceID:    "ws-prov-001",
		TaskID:         "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
		AgentName:      "Prov Agent",
		Task: TaskContextForEnv{
			IssueID: "issue-prov-1",
			AgentID: "agent-prov-1",
		},
	}, testLogger())
	if err != nil {
		t.Fatalf("Prepare failed: %v", err)
	}
	defer env.Cleanup(true)

	prov, err := ReadManagedEnvProvenance(env.RootDir)
	if err != nil {
		t.Fatalf("read managed env provenance: %v", err)
	}
	if prov.ManagedBy != ManagedEnvProvenanceManagedBy {
		t.Fatalf("managed_by = %q, want %q", prov.ManagedBy, ManagedEnvProvenanceManagedBy)
	}
	if prov.WorkspaceID != "ws-prov-001" || prov.IssueID != "issue-prov-1" || prov.AgentID != "agent-prov-1" {
		t.Fatalf("provenance owner mismatch: %+v", prov)
	}
}

// TestPrepareLocalDirectoryWritesNoProvenance pins the local_directory branch:
// a task bound to a user-supplied path must NOT get a managed-env provenance
// marker, so a squad leader can never treat the user's directory as a reusable
// managed workdir. Absence of the marker is the fail-closed signal.
func TestPrepareLocalDirectoryWritesNoProvenance(t *testing.T) {
	root := t.TempDir()
	localDir := t.TempDir()
	env, err := Prepare(PrepareParams{
		WorkspacesRoot: root,
		WorkspaceID:    "ws-prov-local",
		TaskID:         "bbbbbbbb-cccc-dddd-eeee-ffffffffffff",
		AgentName:      "Local Agent",
		LocalWorkDir:   localDir,
		Task: TaskContextForEnv{
			IssueID: "issue-prov-local",
			AgentID: "agent-prov-local",
		},
	}, testLogger())
	if err != nil {
		t.Fatalf("Prepare failed: %v", err)
	}
	defer env.Cleanup(true)

	if _, err := ReadManagedEnvProvenance(env.RootDir); !os.IsNotExist(err) {
		t.Fatalf("local_directory Prepare must not write managed env provenance; got err = %v", err)
	}
	// The user's own directory must never receive the marker either.
	if _, err := os.Stat(filepath.Join(localDir, managedEnvProvenanceFile)); !os.IsNotExist(err) {
		t.Fatal("managed env provenance leaked into the user's local directory")
	}
}

// TestPrepareManagedChatEnvWritesProvenance confirms chat reuse has the same
// ownership proof as issue reuse while remaining scoped to its conversation.
func TestPrepareManagedChatEnvWritesProvenance(t *testing.T) {
	root := t.TempDir()
	env, err := Prepare(PrepareParams{
		WorkspacesRoot: root,
		WorkspaceID:    "ws-prov-chat",
		TaskID:         "cccccccc-dddd-eeee-ffff-000000000000",
		AgentName:      "Chat Agent",
		Task: TaskContextForEnv{
			ChatSessionID: "chat-1",
			AgentID:       "agent-chat",
		},
	}, testLogger())
	if err != nil {
		t.Fatalf("Prepare failed: %v", err)
	}
	defer env.Cleanup(true)

	prov, err := ReadManagedEnvProvenance(env.RootDir)
	if err != nil {
		t.Fatalf("read chat managed env provenance: %v", err)
	}
	if prov.WorkspaceID != "ws-prov-chat" || prov.ChatSessionID != "chat-1" || prov.AgentID != "agent-chat" || prov.IssueID != "" {
		t.Fatalf("chat provenance owner mismatch: %+v", prov)
	}
}

// TestPrepareStampsScopedResumeBinding verifies a scoped-sandbox Prepare records
// the runtime/profile/mode/provider that built the env, and that an ordinary
// Prepare records none (CHE-12814).
func TestPrepareStampsScopedResumeBinding(t *testing.T) {
	prepare := func(binding *ScopedResumeBinding) *ManagedEnvProvenance {
		t.Helper()
		env, err := Prepare(PrepareParams{
			WorkspacesRoot: t.TempDir(),
			WorkspaceID:    "ws-scoped-1",
			TaskID:         "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
			AgentName:      "Scoped Agent",
			ScopedResume:   binding,
			Task:           TaskContextForEnv{IssueID: "issue-s-1", AgentID: "agent-s-1"},
		}, testLogger())
		if err != nil {
			t.Fatalf("Prepare failed: %v", err)
		}
		defer env.Cleanup(true)
		prov, err := ReadManagedEnvProvenance(env.RootDir)
		if err != nil {
			t.Fatalf("read provenance: %v", err)
		}
		return prov
	}

	want := ScopedResumeBinding{RuntimeID: "rt-1", ProfileID: "prof-1", Mode: "on", Provider: "claude"}
	if got := prepare(&want); got.ScopedResume == nil || *got.ScopedResume != want {
		t.Fatalf("scoped binding = %+v, want %+v", got.ScopedResume, want)
	}
	if got := prepare(nil); got.ScopedResume != nil {
		t.Fatalf("ordinary env must carry no scoped binding, got %+v", got.ScopedResume)
	}
}
