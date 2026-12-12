package service

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/reviewindependence"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
)

// CHE-10267: VerifiedSigners reads who signed a PASS on the exact head, from
// comments an agent run wrote and nobody edited. Every test builds the fixture
// of the merge PASS tests: an Anthropic PR author bound by the workspace.

func protectionOn() bool  { return true }
func protectionOff() bool { return false }

func (m *mergeFix) readErr(t *testing.T, protection CommentProtection) (VerifiedSignersResult, error) {
	t.Helper()
	tx, err := m.f.Pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	return VerifiedSigners(context.Background(), tx, m.f.q, MergeCandidate{
		WorkspaceID: parseTestUUID(t, m.f.WorkspaceID), IssueID: m.issue, Owner: "fixture", Repo: "merge", Number: 9, HeadSHA: "a",
	}, protection)
}

func (m *mergeFix) read(t *testing.T, protection CommentProtection) VerifiedSignersResult {
	t.Helper()
	got, err := m.readErr(t, protection)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func verdictBy(word, head, reviewer string) string {
	return fmt.Sprintf("**Verdict: %s** — PR #9, head `%s`.\n\nReviewer: %s.", word, head, reviewer)
}

func (m *mergeFix) wantSigners(t *testing.T, want ...string) VerifiedSignersResult {
	t.Helper()
	got := m.read(t, protectionOn)
	if len(got.Signers) != len(want) {
		t.Fatalf("signers = %+v, want agents %v", got.Signers, want)
	}
	have := map[string]bool{}
	for _, s := range got.Signers {
		have[s.AgentID] = true
	}
	for _, id := range want {
		if !have[id] {
			t.Fatalf("signers = %+v, missing %s", got.Signers, id)
		}
	}
	return got
}

// One agent that writes two PASS comments under different Reviewer names is one
// signer (root done-when 1).
func TestVerifiedSignersOneAgentWithTwoReviewerNamesIsOneSigner(t *testing.T) {
	m := passFixture(t)
	terra := m.signer(t, "terra", "gpt-6.1-terra")
	m.say(t, "agent", terra, verdictBy("PASS", "a", "reviewer-one"), m.clock.Add(-2*time.Hour))
	m.say(t, "agent", terra, verdictBy("PASS", "a", "reviewer-two"), m.clock.Add(-time.Hour))
	got := m.wantSigners(t, terra)
	if got.Signers[0].Lab != "openai" || got.Signers[0].AgentName == "" || got.Signers[0].CommentID == "" {
		t.Fatalf("signer = %+v, want a named openai signer with its comment", got.Signers[0])
	}
}

// Two agents are two signers (root done-when 2); the newest PASS time is each
// signer's comment time.
func TestVerifiedSignersTwoAgentsAreTwoSigners(t *testing.T) {
	m := passFixture(t)
	terra, sol := m.signer(t, "terra", "gpt-6.1-terra"), m.signer(t, "sol", "gpt-6.1-sol")
	at := m.clock.Add(-time.Hour).UTC()
	m.say(t, "agent", terra, verdictBy("PASS", "a", "reviewer-one"), m.clock.Add(-2*time.Hour))
	id := m.say(t, "agent", sol, verdictBy("PASS", "a", "reviewer-two"), at)
	got := m.wantSigners(t, terra, sol)
	for _, s := range got.Signers {
		if s.AgentID == sol && (s.CommentID != id || !s.VerdictAt.Equal(at)) {
			t.Fatalf("sol signer = %+v, want comment %s at %s", s, id, at)
		}
	}
}

func TestVerifiedSignersAcceptsAuthenticatedMultilinePASS(t *testing.T) {
	m := passFixture(t)
	signer := m.signer(t, "sol", "gpt-6.1-sol")
	var name string
	if err := m.f.Pool.QueryRow(context.Background(), "SELECT name FROM agent WHERE id=$1", signer).Scan(&name); err != nil {
		t.Fatal(err)
	}
	content := fmt.Sprintf("Verdict: PASS (code review)\nReviewer: %s (OpenAI)\nReviewed head: a\nSigned: 2026-12-04 12:04 ICT", name)
	m.say(t, "agent", signer, content, m.clock.Add(-time.Hour))
	m.wantSigners(t, signer)
}

func TestVerifiedSignersRejectsMultilinePASSWithWrongReviewer(t *testing.T) {
	m := passFixture(t)
	signer := m.signer(t, "sol", "gpt-6.1-sol")
	content := "Verdict: PASS\nReviewer: another-agent\nReviewed head: a\nSigned: 2026-12-04 12:04 ICT"
	m.say(t, "agent", signer, content, m.clock.Add(-time.Hour))
	m.wantSigners(t)
}

func TestVerifiedSignersEditedPassDoesNotCount(t *testing.T) {
	m := passFixture(t)
	id := m.say(t, "agent", m.signer(t, "terra", "gpt-6.1-terra"), verdictBy("PASS", "a", "reviewer-one"), m.clock.Add(-2*time.Hour))
	m.edit(t, id, verdictBy("PASS", "a", "reviewer-one")+"\nTypo fixed.")
	m.wantSigners(t)
}

func TestVerifiedSignersAFailEditedIntoPassDoesNotCount(t *testing.T) {
	m := passFixture(t)
	id := m.say(t, "agent", m.signer(t, "terra", "gpt-6.1-terra"), verdictBy("FAIL", "a", "reviewer-one"), m.clock.Add(-2*time.Hour))
	m.edit(t, id, verdictBy("PASS", "a", "reviewer-one"))
	m.wantSigners(t)
}

func TestVerifiedSignersNeedsTheTaskOfTheSameAgent(t *testing.T) {
	m := passFixture(t)
	terra := m.signer(t, "terra", "gpt-6.1-terra")
	m.sayFrom(t, "agent", terra, verdictBy("PASS", "a", "reviewer-one"), m.clock.Add(-time.Hour), nil)
	m.wantSigners(t)
	sol := m.signer(t, "sol", "gpt-6.1-sol")
	solTask := m.f.Task(t, sol, testutil.Cols{"issue_id": util.UUIDToString(m.issue), "status": "completed", "completed_at": testutil.Raw("now()")})
	m.sayFrom(t, "agent", terra, verdictBy("PASS", "a", "reviewer-one"), m.clock.Add(-time.Hour), solTask)
	m.wantSigners(t)
}

func TestVerifiedSignersIgnoresWhatIsNotAnAgentVerdictOnTheHead(t *testing.T) {
	m := passFixture(t)
	terra := m.signer(t, "terra", "gpt-6.1-terra")
	m.say(t, "agent", terra, "**Verdict: PASS**, signed by reviewer-two. PR #9, head `a`.", m.clock.Add(-time.Hour))
	m.say(t, "agent", terra, verdictBy("PASS", "z", "x"), m.clock.Add(-time.Hour))
	m.say(t, "agent", terra, "Notes.\n"+verdictBy("PASS", "a", "x"), m.clock.Add(-time.Hour))
	m.say(t, "member", m.f.UserID, verdictBy("PASS", "a", "x"), m.clock.Add(-time.Hour))
	gone := m.say(t, "agent", terra, verdictBy("PASS", "a", "x"), m.clock.Add(-time.Hour))
	m.f.Exec(t, "UPDATE comment SET deleted_at=now() WHERE id=$1", gone)
	m.wantSigners(t)
}

func TestVerifiedSignersANewerFailWithdrawsThePass(t *testing.T) {
	m := passFixture(t)
	terra, sol := m.signer(t, "terra", "gpt-6.1-terra"), m.signer(t, "sol", "gpt-6.1-sol")
	m.say(t, "agent", terra, verdictBy("PASS", "a", "x"), m.clock.Add(-3*time.Hour))
	m.say(t, "agent", terra, verdictBy("FAIL", "a", "x"), m.clock.Add(-2*time.Hour))
	m.say(t, "agent", sol, verdictBy("FAIL", "a", "x"), m.clock.Add(-3*time.Hour))
	m.say(t, "agent", sol, verdictBy("PASS", "a", "x"), m.clock.Add(-2*time.Hour))
	m.wantSigners(t, sol)
}

func TestVerifiedSignersChangesRequestedWithdrawsThePass(t *testing.T) {
	m := passFixture(t)
	terra := m.signer(t, "terra", "gpt-6.1-terra")
	m.say(t, "agent", terra, verdictBy("PASS", "a", "x"), m.clock.Add(-2*time.Hour))
	m.say(t, "agent", terra, verdictBy("CHANGES REQUESTED", "a", "x"), m.clock.Add(-time.Hour))

	got := m.read(t, protectionOn)
	if len(got.Signers) != 0 {
		t.Fatalf("signers = %+v, want the withdrawn PASS removed", got.Signers)
	}
	if len(got.Reviewers) != 1 || got.Reviewers[0].LatestVerdict != "CHANGES REQUESTED" || !got.Reviewers[0].WithdrewPass {
		t.Fatalf("reviewers = %+v, want raw CHANGES REQUESTED with withdrew_pass=true", got.Reviewers)
	}
}

func TestVerifiedSignersExposesTheLatestReviewerVerdict(t *testing.T) {
	m := passFixture(t)
	terra := m.signer(t, "terra", "gpt-6.1-terra")
	m.say(t, "agent", terra, verdictBy("PASS", "a", "x"), m.clock.Add(-2*time.Hour))
	m.say(t, "agent", terra, verdictBy("FAIL", "a", "x"), m.clock.Add(-time.Hour))

	got := m.read(t, protectionOn)
	if len(got.Reviewers) != 1 {
		t.Fatalf("reviewers = %+v, want one reviewer verdict", got.Reviewers)
	}
	reviewer := got.Reviewers[0]
	if reviewer.AgentID != terra || reviewer.LatestVerdict != "FAIL" || !reviewer.WithdrewPass {
		t.Fatalf("reviewer = %+v, want FAIL with withdrew_pass=true", reviewer)
	}
	if len(got.Signers) != 0 {
		t.Fatalf("signers = %+v, want the withdrawn PASS removed", got.Signers)
	}
}

func TestVerifiedSignersKeepsPassFactsAndIgnoresOlderHeads(t *testing.T) {
	m := passFixture(t)
	terra := m.signer(t, "terra", "gpt-6.1-terra")
	m.say(t, "agent", terra, verdictBy("FAIL", "old-head", "x"), m.clock.Add(-2*time.Hour))
	commentID := m.say(t, "agent", terra, verdictBy("PASS", "a", "x"), m.clock.Add(-time.Hour))

	got := m.read(t, protectionOn)
	if len(got.Reviewers) != 1 || got.Reviewers[0].LatestVerdict != "PASS" || got.Reviewers[0].WithdrewPass {
		t.Fatalf("reviewers = %+v, want current-head PASS with withdrew_pass=false", got.Reviewers)
	}
	if len(got.Signers) != 1 || got.Signers[0].CommentID != commentID {
		t.Fatalf("signers = %+v, want the current-head PASS comment %s", got.Signers, commentID)
	}
}

func TestVerifiedSignersAnEditedFailStillWithdraws(t *testing.T) {
	m := passFixture(t)
	terra := m.signer(t, "terra", "gpt-6.1-terra")
	m.say(t, "agent", terra, verdictBy("PASS", "a", "x"), m.clock.Add(-3*time.Hour))
	id := m.say(t, "agent", terra, verdictBy("PASS", "a", "x"), m.clock.Add(-2*time.Hour))
	m.edit(t, id, verdictBy("FAIL", "a", "x"))
	m.wantSigners(t)
}

// An edit can only withdraw. A FAIL edited into notes (the head kept or not)
// must still end the signer's earlier PASS, or an edit would restore it.
func TestVerifiedSignersAFailEditedIntoNotesStillWithdraws(t *testing.T) {
	for name, notes := range map[string]string{
		"head kept":    "Notes only, no verdict. Looked at head `a` again.",
		"head removed": "Notes only, no verdict.",
	} {
		t.Run(name, func(t *testing.T) {
			m := passFixture(t)
			terra := m.signer(t, "terra", "gpt-6.1-terra")
			m.say(t, "agent", terra, verdictBy("PASS", "a", "x"), m.clock.Add(-3*time.Hour))
			id := m.say(t, "agent", terra, verdictBy("FAIL", "a", "x"), m.clock.Add(-2*time.Hour))
			m.wantSigners(t)
			m.edit(t, id, notes)
			m.wantSigners(t)
		})
	}
}

// An edited comment from before the PASS cannot have been a newer verdict, so it
// does not withdraw the PASS.
func TestVerifiedSignersAnEditedNoteOlderThanThePassDoesNotWithdraw(t *testing.T) {
	m := passFixture(t)
	terra := m.signer(t, "terra", "gpt-6.1-terra")
	id := m.say(t, "agent", terra, "Working notes.", m.clock.Add(-3*time.Hour))
	m.edit(t, id, "Working notes, tidied.")
	m.say(t, "agent", terra, verdictBy("PASS", "a", "x"), m.clock.Add(-2*time.Hour))
	m.wantSigners(t, terra)
}

func TestVerifiedSignersNeverCountsThePRAuthor(t *testing.T) {
	m := passFixture(t)
	m.say(t, "agent", m.author, verdictBy("PASS", "a", "x"), m.clock.Add(-time.Hour))
	got := m.read(t, protectionOn)
	if len(got.Signers) != 0 {
		t.Fatalf("signers = %+v, want none: the PR author cannot sign", got.Signers)
	}
	if got.PRAuthor == nil || got.PRAuthor.AgentID != m.author || got.PRAuthor.Lab != "anthropic" {
		t.Fatalf("pr_author = %+v, want the bound anthropic author %s", got.PRAuthor, m.author)
	}
}

func TestVerifiedSignersKeepsASignerWhoseLabIsUnknown(t *testing.T) {
	m := passFixture(t)
	mystery := m.signer(t, "mystery", "some-local-model")
	m.say(t, "agent", mystery, verdictBy("PASS", "a", "x"), m.clock.Add(-time.Hour))
	got := m.wantSigners(t, mystery)
	if got.Signers[0].Lab != "" {
		t.Fatalf("lab = %q, want empty for an unknown lab", got.Signers[0].Lab)
	}
}

func TestVerifiedSignersPRAuthorIsNilWhenUnknown(t *testing.T) {
	m := passFixture(t)
	m.f.Exec(t, "UPDATE workspace SET settings=settings - 'github_review_authors' WHERE id=$1", m.f.WorkspaceID)
	if got := m.read(t, protectionOn); got.PRAuthor != nil {
		t.Fatalf("pr_author = %+v, want nil when the PR author is unknown", got.PRAuthor)
	}
}

// A lookup fault must not read as an unknown author: with the author unknown the
// author's own PASS could count as a signer.
func TestVerifiedSignersAuthorLookupFaultReturnsNoSignerFacts(t *testing.T) {
	m := passFixture(t)
	m.f.Exec(t, `UPDATE workspace SET settings = jsonb_set(settings, '{github_review_authors}', '"unreadable"') WHERE id=$1`, m.f.WorkspaceID)
	got, err := m.readErr(t, protectionOn)
	if err == nil {
		t.Fatalf("err = nil, want the lookup error; got %+v", got)
	}
	if len(got.Signers) != 0 || got.PRAuthor != nil {
		t.Fatalf("result = %+v, want no facts on a lookup error", got)
	}
}

func TestVerifiedSignersReportsCommentProtection(t *testing.T) {
	m := passFixture(t)
	for name, c := range map[string]struct {
		probe CommentProtection
		want  bool
	}{"on": {protectionOn, true}, "off": {protectionOff, false}, "no probe": {nil, false}} {
		if got := m.read(t, c.probe).CommentProtection; got != c.want {
			t.Fatalf("%s: comment_protection = %v, want %v", name, got, c.want)
		}
	}
}

// CHE-11863: VerifiedSigners exposes the full contributor author set (author_labs,
// author_agent_ids, author_evidence, author_source) and excludes every contributor
// agent in author_agent_ids from signers.
func (m *mergeFix) workTask(t *testing.T, agentID, model string) string {
	t.Helper()
	var runtimeID string
	if err := m.f.Pool.QueryRow(context.Background(), "SELECT runtime_id FROM agent WHERE id=$1", agentID).Scan(&runtimeID); err != nil {
		t.Fatal(err)
	}
	taskID := m.f.Task(t, agentID, testutil.Cols{
		"issue_id":     util.UUIDToString(m.issue),
		"runtime_id":   runtimeID,
		"status":       "completed",
		"completed_at": testutil.Raw("now()"),
	})
	if model != "" {
		m.f.Exec(t, "UPDATE agent_task_queue SET applied_model=$2 WHERE id=$1", taskID, model)
	}
	m.f.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, action, details) VALUES ($1, $2, 'system', 'workflow_role', jsonb_build_object('task_id', $3::text, 'role', 'agent', 'status', 'in_progress'))`,
		m.f.WorkspaceID, util.UUIDToString(m.issue), taskID)
	return taskID
}

func TestVerifiedSignersSinglePRAuthorSet(t *testing.T) {
	m := passFixture(t)
	got := m.read(t, protectionOn)
	if !slices.Equal(got.AuthorLabs, []string{"anthropic"}) {
		t.Fatalf("author_labs = %v, want [anthropic]", got.AuthorLabs)
	}
	if !slices.Equal(got.AuthorAgentIDs, []string{m.author}) {
		t.Fatalf("author_agent_ids = %v, want [%s]", got.AuthorAgentIDs, m.author)
	}
	if got.AuthorSource != "pr_author" {
		t.Fatalf("author_source = %q, want pr_author", got.AuthorSource)
	}
	if ev := got.AuthorEvidence["anthropic"]; len(ev) == 0 || ev[0] != "pr_author "+shortID(m.author) {
		t.Fatalf("author_evidence = %v, want pr_author evidence for anthropic", got.AuthorEvidence)
	}
}

func TestVerifiedSignersIncludesWorkStepRunsWhenReviewIndependenceUnset(t *testing.T) {
	m := passFixture(t)
	codexAuthor := m.signer(t, "codex-author", "gpt-6.1-terra")
	codexTask := m.workTask(t, codexAuthor, "gpt-6.1-terra")
	// Contributor agent cannot pass as a signer even if it posts a PASS verdict.
	m.sayFrom(t, "agent", codexAuthor, verdictBy("PASS", "a", "codex-author"), m.clock.Add(-time.Hour), codexTask)

	// An independent Google reviewer still counts as a signer.
	googleReviewer := m.signer(t, "google-reviewer", "gemini-4-carbon-high")
	m.say(t, "agent", googleReviewer, verdictBy("PASS", "a", "google-reviewer"), m.clock.Add(-30*time.Minute))

	got := m.read(t, protectionOn)
	if !slices.Equal(got.AuthorLabs, []string{"anthropic", "openai"}) {
		t.Fatalf("author_labs = %v, want [anthropic openai]", got.AuthorLabs)
	}
	wantIDs := []string{m.author, codexAuthor}
	slices.Sort(wantIDs)
	if !slices.Equal(got.AuthorAgentIDs, wantIDs) {
		t.Fatalf("author_agent_ids = %v, want %v", got.AuthorAgentIDs, wantIDs)
	}
	if got.AuthorSource != "work_step_runs" {
		t.Fatalf("author_source = %q, want work_step_runs", got.AuthorSource)
	}
	if len(got.AuthorEvidence["openai"]) == 0 || got.AuthorEvidence["openai"][0] != "run "+shortID(codexTask) {
		t.Fatalf("author_evidence[openai] = %v, want run evidence", got.AuthorEvidence["openai"])
	}
	if len(got.Signers) != 1 || got.Signers[0].AgentID != googleReviewer {
		t.Fatalf("signers = %+v, want only independent google reviewer %s (contributor %s excluded)", got.Signers, googleReviewer, codexAuthor)
	}
}

func TestVerifiedSignersUsesCommitIdentitiesAndFallsBackWhenMissingOrStale(t *testing.T) {
	byX := reviewindependence.PRCommit{SHA: "1111111111111111", AuthorEmail: "a@vendor-x.example", CommitterEmail: "a@vendor-x.example"}
	byY := reviewindependence.PRCommit{SHA: "2222222222222222", AuthorEmail: "b@vendor-y.example", CommitterEmail: "b@vendor-y.example"}

	t.Run("configured with head-matched commits", func(t *testing.T) {
		m := passFixture(t)
		m.setProvider(t, m.author, "prov-a")
		m.commitSetting(t)
		m.storeCommits(t, "a", byX, byY)
		// Run by prov-c is not on commits; commit_identities takes precedence.
		other := m.signer(t, "other", "gpt-6.1-terra")
		m.setProvider(t, other, "prov-c")
		m.workTask(t, other, "gpt-6.1-terra")

		got := m.read(t, protectionOn)
		if !slices.Equal(got.AuthorLabs, []string{"x", "y"}) {
			t.Fatalf("author_labs = %v, want [x y]", got.AuthorLabs)
		}
		if got.AuthorSource != "commit_identities" {
			t.Fatalf("author_source = %q, want commit_identities", got.AuthorSource)
		}
		if !slices.Contains(got.AuthorEvidence["y"], "commit 222222222222") {
			t.Fatalf("author_evidence = %v, want commit evidence for y", got.AuthorEvidence)
		}
		if !slices.Equal(got.AuthorAgentIDs, []string{m.author}) {
			t.Fatalf("author_agent_ids = %v, want only pr_author [%s]", got.AuthorAgentIDs, m.author)
		}
	})

	for name, storedHead := range map[string]string{
		"missing stored commits": "",
		"stale stored commits":   "stale-head",
	} {
		t.Run(name, func(t *testing.T) {
			m := passFixture(t)
			m.setProvider(t, m.author, "prov-a")
			m.commitSetting(t)
			if storedHead != "" {
				m.storeCommits(t, storedHead, byX, byY)
			}
			other := m.signer(t, "other", "gpt-6.1-terra")
			m.setProvider(t, other, "prov-b")
			m.workTask(t, other, "gpt-6.1-terra")

			got := m.read(t, protectionOn)
			if !slices.Equal(got.AuthorLabs, []string{"x", "y"}) {
				t.Fatalf("author_labs = %v, want [x y] from work-step run fallback", got.AuthorLabs)
			}
			if got.AuthorSource != "work_step_runs" {
				t.Fatalf("author_source = %q, want work_step_runs on fallback", got.AuthorSource)
			}
			wantIDs := []string{m.author, other}
			slices.Sort(wantIDs)
			if !slices.Equal(got.AuthorAgentIDs, wantIDs) {
				t.Fatalf("author_agent_ids = %v, want %v", got.AuthorAgentIDs, wantIDs)
			}
		})
	}
}

func TestVerifiedSignersUnknownLabAuthorHandling(t *testing.T) {
	m := passFixture(t)
	mystery := m.signer(t, "mystery-author", "some-local-model")
	m.workTask(t, mystery, "some-local-model")
	// Also test unknown PR author lab when PR author is unmapped/archived.
	m.f.Exec(t, "UPDATE agent SET model='some-local-model' WHERE id=$1", m.author)
	// Clear runtime provider to ensure LabOf returns "".
	m.f.Exec(t, "UPDATE agent_runtime SET provider='unknown-provider' WHERE id IN (SELECT runtime_id FROM agent WHERE id IN ($1,$2))", m.author, mystery)

	got := m.read(t, protectionOn)
	if !slices.Equal(got.AuthorLabs, []string{LabUnknown}) {
		t.Fatalf("author_labs = %v, want [%s]", got.AuthorLabs, LabUnknown)
	}
	wantIDs := []string{m.author, mystery}
	slices.Sort(wantIDs)
	if !slices.Equal(got.AuthorAgentIDs, wantIDs) {
		t.Fatalf("author_agent_ids = %v, want %v", got.AuthorAgentIDs, wantIDs)
	}
	if got.AuthorSource != "work_step_runs" {
		t.Fatalf("author_source = %q, want work_step_runs", got.AuthorSource)
	}
	// Ensure JSON marshaling never produces null for author fields.
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"author_labs", "author_agent_ids", "author_evidence", "author_source"} {
		if decoded[key] == nil {
			t.Fatalf("%s marshaled as nil in %s", key, string(raw))
		}
	}
}
