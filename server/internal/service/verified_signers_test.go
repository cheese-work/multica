package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/reviewindependence"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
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

// seedAuthorTask creates a completed work-step (in_progress) run on m.issue for
// agentID with appliedModel, plus its workflow_role activity row.
func (m *mergeFix) seedAuthorTask(t *testing.T, agentID, appliedModel string) string {
	t.Helper()
	var runtimeID string
	if err := m.f.Pool.QueryRow(context.Background(), "SELECT runtime_id FROM agent WHERE id=$1", agentID).Scan(&runtimeID); err != nil {
		t.Fatal(err)
	}
	task := m.f.Task(t, agentID, testutil.Cols{
		"issue_id":     util.UUIDToString(m.issue),
		"runtime_id":   runtimeID,
		"status":       "completed",
		"completed_at": testutil.Raw("now()"),
	})
	if appliedModel != "" {
		m.f.Exec(t, "UPDATE agent_task_queue SET applied_model=$2 WHERE id=$1", task, appliedModel)
	}
	m.f.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, action, details)
		VALUES ($1, $2, 'agent', 'workflow_role', jsonb_build_object('task_id', $3::text, 'agent_id', $4::text, 'role', 'author', 'status', 'in_progress'))`,
		m.f.WorkspaceID, util.UUIDToString(m.issue), task, agentID)
	return task
}

func TestVerifiedSignersSinglePRAuthorPopulatesAuthorSet(t *testing.T) {
	m := passFixture(t)
	got := m.read(t, protectionOn)
	if got.AuthorSource != AuthorSourcePRAuthor {
		t.Fatalf("author_source = %q, want %q", got.AuthorSource, AuthorSourcePRAuthor)
	}
	if !slices.Equal(got.AuthorLabs, []string{"anthropic"}) {
		t.Fatalf("author_labs = %v, want [anthropic]", got.AuthorLabs)
	}
	if !slices.Equal(got.AuthorAgentIDs, []string{m.author}) {
		t.Fatalf("author_agent_ids = %v, want [%s]", got.AuthorAgentIDs, m.author)
	}
	wantEv := "pr_author " + shortID(m.author)
	if !slices.Equal(got.AuthorEvidence["anthropic"], []string{wantEv}) {
		t.Fatalf("author_evidence = %v, want anthropic:[%s]", got.AuthorEvidence, wantEv)
	}
}

func TestVerifiedSignersMultiAgentWorkStepRunsWithoutReviewIndependence(t *testing.T) {
	m := passFixture(t)
	coAuthorOpenAI := m.signer(t, "coauthor-openai", "gpt-6.1-terra")
	coAuthorGoogle := m.signer(t, "coauthor-google", "gemini-4-carbon-high")
	reviewer := m.signer(t, "independent-reviewer", "grok-composer-2.5-fast")

	task1 := m.seedAuthorTask(t, m.author, "claude-sonnet-5-5")
	task2 := m.seedAuthorTask(t, coAuthorOpenAI, "gpt-6.1-terra")
	task3 := m.seedAuthorTask(t, coAuthorGoogle, "gemini-4-carbon-high")
	// Reviewer run on agent_review must NOT enter the author set.
	m.say(t, "agent", reviewer, verdictBy("PASS", "a", "independent-reviewer"), m.clock.Add(-time.Hour))

	got := m.read(t, protectionOn)
	if got.AuthorSource != AuthorSourceIssueRuns {
		t.Fatalf("author_source = %q, want %q", got.AuthorSource, AuthorSourceIssueRuns)
	}
	wantLabs := []string{"anthropic", "google", "openai"}
	if !slices.Equal(got.AuthorLabs, wantLabs) {
		t.Fatalf("author_labs = %v, want %v", got.AuthorLabs, wantLabs)
	}
	wantIDs := []string{m.author, coAuthorOpenAI, coAuthorGoogle}
	slices.Sort(wantIDs)
	if !slices.Equal(got.AuthorAgentIDs, wantIDs) {
		t.Fatalf("author_agent_ids = %v, want %v", got.AuthorAgentIDs, wantIDs)
	}
	if !slices.Contains(got.AuthorEvidence["anthropic"], "run "+shortID(task1)) ||
		!slices.Contains(got.AuthorEvidence["anthropic"], "pr_author "+shortID(m.author)) ||
		!slices.Equal(got.AuthorEvidence["openai"], []string{"run " + shortID(task2)}) ||
		!slices.Equal(got.AuthorEvidence["google"], []string{"run " + shortID(task3)}) {
		t.Fatalf("author_evidence = %v, missing expected run/pr_author provenance", got.AuthorEvidence)
	}
	if len(got.Signers) != 1 || got.Signers[0].AgentID != reviewer {
		t.Fatalf("signers = %+v, want only independent reviewer %s", got.Signers, reviewer)
	}
}

func TestVerifiedSignersExcludesEveryContributorInAuthorAgentIDsFromSigners(t *testing.T) {
	m := passFixture(t)
	coAuthor := m.signer(t, "coauthor-openai", "gpt-6.1-terra")
	reviewer := m.signer(t, "reviewer-google", "gemini-4-carbon-high")

	// coAuthor worked on the issue during in_progress, then later posted a PASS on agent_review.
	m.seedAuthorTask(t, coAuthor, "gpt-6.1-terra")
	m.say(t, "agent", coAuthor, verdictBy("PASS", "a", "coauthor-openai"), m.clock.Add(-2*time.Hour))
	m.say(t, "agent", reviewer, verdictBy("PASS", "a", "reviewer-google"), m.clock.Add(-time.Hour))

	got := m.read(t, protectionOn)
	if !slices.Contains(got.AuthorAgentIDs, coAuthor) {
		t.Fatalf("author_agent_ids = %v, expected coAuthor %s", got.AuthorAgentIDs, coAuthor)
	}
	if len(got.Signers) != 1 || got.Signers[0].AgentID != reviewer {
		t.Fatalf("signers = %+v, want only %s (co-author %s must not pass as signer)", got.Signers, reviewer, coAuthor)
	}
}

func TestVerifiedSignersUsesStoredCommitIdentitiesAndFallsBackFailClosed(t *testing.T) {
	byX := reviewindependence.PRCommit{SHA: "111111111111aaaa", AuthorEmail: "a@vendor-x.example", CommitterEmail: "a@vendor-x.example"}
	byY := reviewindependence.PRCommit{SHA: "222222222222bbbb", AuthorEmail: "b@vendor-y.example", CommitterEmail: "b@vendor-y.example"}
	unmapped := reviewindependence.PRCommit{SHA: "333333333333cccc", AuthorEmail: "c@unmapped.example", CommitterEmail: "c@unmapped.example"}

	t.Run("head-matched mapped commits use commit_identities", func(t *testing.T) {
		m := passFixture(t)
		m.setProvider(t, m.author, "prov-a")
		m.commitSetting(t)
		m.storeCommits(t, "a", byX, byY)

		got := m.read(t, protectionOn)
		if got.AuthorSource != AuthorSourceCommitIdentities {
			t.Fatalf("author_source = %q, want %q", got.AuthorSource, AuthorSourceCommitIdentities)
		}
		if !slices.Equal(got.AuthorLabs, []string{"x", "y"}) {
			t.Fatalf("author_labs = %v, want [x y]", got.AuthorLabs)
		}
		if !slices.Equal(got.AuthorAgentIDs, []string{m.author}) {
			t.Fatalf("author_agent_ids = %v, want [%s]", got.AuthorAgentIDs, m.author)
		}
		if !slices.Contains(got.AuthorEvidence["x"], "commit 111111111111") || !slices.Equal(got.AuthorEvidence["y"], []string{"commit 222222222222"}) {
			t.Fatalf("author_evidence = %v, want commit provenance for x and y", got.AuthorEvidence)
		}
	})

	for name, setup := range map[string]func(*testing.T, *mergeFix){
		"missing stored commits": func(t *testing.T, m *mergeFix) {},
		"stale stored commits": func(t *testing.T, m *mergeFix) {
			m.storeCommits(t, "stale-head", byX, byY)
		},
		"unmapped stored commit": func(t *testing.T, m *mergeFix) {
			m.storeCommits(t, "a", byX, unmapped)
		},
	} {
		t.Run(name+" falls back fail-closed to work-step runs", func(t *testing.T) {
			m := passFixture(t)
			coAuthorZ := m.signer(t, "coauthor-z", "model-z")
			m.setProvider(t, m.author, "prov-a")
			m.setProvider(t, coAuthorZ, "prov-c")
			m.commitSetting(t)
			runZ := m.seedAuthorTask(t, coAuthorZ, "model-z")
			setup(t, m)

			got := m.read(t, protectionOn)
			if got.AuthorSource != AuthorSourceIssueRuns {
				t.Fatalf("author_source = %q, want %q", got.AuthorSource, AuthorSourceIssueRuns)
			}
			if !slices.Equal(got.AuthorLabs, []string{"x", "z"}) {
				t.Fatalf("author_labs = %v, want [x z]", got.AuthorLabs)
			}
			wantIDs := []string{m.author, coAuthorZ}
			slices.Sort(wantIDs)
			if !slices.Equal(got.AuthorAgentIDs, wantIDs) {
				t.Fatalf("author_agent_ids = %v, want %v", got.AuthorAgentIDs, wantIDs)
			}
			if !slices.Equal(got.AuthorEvidence["z"], []string{"run " + shortID(runZ)}) {
				t.Fatalf("author_evidence = %v, want run provenance for z", got.AuthorEvidence)
			}
		})
	}
}

func TestVerifiedSignersUnknownLabAndEmptyAuthorHandling(t *testing.T) {
	t.Run("unknown-lab PR author and work-step run report unknown lab", func(t *testing.T) {
		m := passFixture(t)
		m.f.Exec(t, "UPDATE agent SET model='some-local-model' WHERE id=$1", m.author)
		m.setProvider(t, m.author, "custom-local")
		mystery := m.signer(t, "mystery-worker", "another-local-model")
		m.setProvider(t, mystery, "custom-local")
		task := m.seedAuthorTask(t, mystery, "another-local-model")

		got := m.read(t, protectionOn)
		if got.AuthorSource != AuthorSourceIssueRuns {
			t.Fatalf("author_source = %q, want %q", got.AuthorSource, AuthorSourceIssueRuns)
		}
		if !slices.Equal(got.AuthorLabs, []string{LabUnknown}) {
			t.Fatalf("author_labs = %v, want [%s]", got.AuthorLabs, LabUnknown)
		}
		if !slices.Contains(got.AuthorEvidence[LabUnknown], "run "+shortID(task)) ||
			!slices.Contains(got.AuthorEvidence[LabUnknown], "pr_author "+shortID(m.author)) {
			t.Fatalf("author_evidence = %v, want unknown evidence for run and pr_author", got.AuthorEvidence)
		}
	})

	t.Run("no PR author and no runs serializes non-null empty author set", func(t *testing.T) {
		m := passFixture(t)
		m.f.Exec(t, "UPDATE workspace SET settings=settings - 'github_review_authors' WHERE id=$1", m.f.WorkspaceID)
		got := m.read(t, protectionOn)
		if got.PRAuthor != nil || got.AuthorSource != AuthorSourceNone {
			t.Fatalf("pr_author=%+v author_source=%q, want nil and %q", got.PRAuthor, got.AuthorSource, AuthorSourceNone)
		}
		if len(got.AuthorLabs) != 0 || len(got.AuthorAgentIDs) != 0 || len(got.AuthorEvidence) != 0 {
			t.Fatalf("author set = %+v, want empty collections", got)
		}
		raw, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatal(err)
		}
		for _, field := range []string{"author_labs", "author_agent_ids", "author_evidence"} {
			if body[field] == nil {
				t.Fatalf("JSON %s = null in %s, want non-null empty collection", field, string(raw))
			}
		}
	})
}

func TestPullRequestSignersChecksLinkageAndReturnsContributorAuthorSet(t *testing.T) {
	m := passFixture(t)
	coAuthor := m.signer(t, "pr-signers-coauthor", "gpt-6.1-terra")
	m.seedAuthorTask(t, coAuthor, "gpt-6.1-terra")

	ctx := context.Background()
	tx, err := m.f.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := db.New(tx)
	wsID := parseTestUUID(t, m.f.WorkspaceID)

	_, err = PullRequestSigners(ctx, tx, q, MergeCandidate{
		WorkspaceID: wsID, IssueID: m.issue, Owner: "fixture", Repo: "merge", Number: 9999, HeadSHA: "a",
	}, protectionOn)
	if !errors.Is(err, ErrSignersPRNotStored) {
		t.Fatalf("unstored PR err = %v, want ErrSignersPRNotStored", err)
	}

	otherIssue := m.f.Insert(t, "issue", testutil.Cols{
		"workspace_id": m.f.WorkspaceID, "title": "unlinked", "status": "todo", "priority": "none",
		"creator_type": "member", "creator_id": m.f.UserID, "number": 90099,
	})
	_, err = PullRequestSigners(ctx, tx, q, MergeCandidate{
		WorkspaceID: wsID, IssueID: parseTestUUID(t, otherIssue), Owner: "fixture", Repo: "merge", Number: 9, HeadSHA: "a",
	}, protectionOn)
	if !errors.Is(err, ErrSignersIssueNotLinked) {
		t.Fatalf("unlinked issue err = %v, want ErrSignersIssueNotLinked", err)
	}

	got, err := PullRequestSigners(ctx, tx, q, MergeCandidate{
		WorkspaceID: wsID, IssueID: m.issue, Owner: "fixture", Repo: "merge", Number: 9, HeadSHA: "a",
	}, protectionOn)
	if err != nil {
		t.Fatal(err)
	}
	if got.AuthorSource != AuthorSourceIssueRuns || !slices.Equal(got.AuthorLabs, []string{"anthropic", "openai"}) {
		t.Fatalf("PullRequestSigners author set = %+v, want issue_runs with [anthropic openai]", got)
	}
}
