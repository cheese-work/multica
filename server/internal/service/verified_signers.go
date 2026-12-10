package service

import (
	"context"
	"errors"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// CommentProtection reports whether agent runs are barred from editing another
// agent's comment. The server wires the real check; a nil one reads as false.
type CommentProtection func() bool

// VerifiedAgent is an agent identity with its lab from LabOf ("" when unknown).
type VerifiedAgent struct {
	AgentID   string `json:"agent_id"`
	AgentName string `json:"agent_name"`
	Lab       string `json:"lab"`
}

// VerifiedSigner is an agent whose trusted PASS stands on the exact head.
type VerifiedSigner struct {
	VerifiedAgent
	CommentID string    `json:"comment_id"`
	VerdictAt time.Time `json:"verdict_at"`
}

// Verdict values VerifiedReviewer.Verdict takes besides the word an agent
// wrote. Only VerdictPass is a pass; every other value holds readiness.
const (
	VerdictPass = "PASS"
	// VerdictUntrusted is a PASS that does not count: edited, written outside
	// the agent's own run, or naming another reviewer.
	VerdictUntrusted = "UNTRUSTED"
	// VerdictWithdrawn is a later comment of the agent that was edited and no
	// longer reads as a verdict on this head. The edit store keeps no prior
	// text, so it may have been a FAIL; it ends the agent's earlier PASS.
	VerdictWithdrawn = "WITHDRAWN"
)

// VerifiedReviewer is the latest verdict of one agent on the exact head
// (CHE-12334). Verdict is VerdictPass, VerdictUntrusted, VerdictWithdrawn or the
// upper-cased word the agent wrote (FAIL, CHANGES, BLOCKED, ...). WithdrewPass is
// true when that agent had a trusted PASS on this head that a later verdict
// ended. Unlike Signers, a non-PASS agent appears here, so a caller can hold
// readiness on a negative verdict without parsing comments itself.
type VerifiedReviewer struct {
	VerifiedAgent
	Verdict      string    `json:"verdict"`
	WithdrewPass bool      `json:"withdrew_pass"`
	CommentID    string    `json:"comment_id"`
	VerdictAt    time.Time `json:"verdict_at"`
}

// VerifiedSignersResult holds facts only. Any merge rule lives in the consumer.
type VerifiedSignersResult struct {
	CommentProtection bool               `json:"comment_protection"`
	PRAuthor          *VerifiedAgent     `json:"pr_author"`
	Signers           []VerifiedSigner   `json:"signers"`
	Reviewers         []VerifiedReviewer `json:"reviewers"`
}

// VerifiedSigners reads the distinct agents whose trusted PASS stands on c's
// exact head, the PR author, and whether comment protection is on (CHE-10267).
// The author comes from the workspace binding or the task that opened the PR,
// as the merge facts read it. An author that does not exist (no rows) is nil;
// any other lookup error is returned, with no signer facts. It reads one
// transaction and calls no network.
func VerifiedSigners(ctx context.Context, tx pgx.Tx, q *db.Queries, c MergeCandidate, protection CommentProtection) (VerifiedSignersResult, error) {
	var authorID pgtype.UUID
	if q != nil {
		pull, err := q.GetGitHubPullRequest(ctx, db.GetGitHubPullRequestParams{WorkspaceID: c.WorkspaceID, RepoOwner: c.Owner, RepoName: c.Repo, PrNumber: c.Number})
		switch {
		case err == nil:
			author, aerr := GitHubPullRequestAuthor(ctx, q, pull)
			switch {
			case aerr == nil:
				authorID = author.ID
			case !errors.Is(aerr, pgx.ErrNoRows):
				// A lookup fault is not an unknown author: counting signers without
				// the author could count the author as a signer.
				return VerifiedSignersResult{}, aerr
			}
		case !errors.Is(err, pgx.ErrNoRows):
			return VerifiedSignersResult{}, err
		}
	}
	out, err := verifiedSigners(ctx, tx, c.WorkspaceID, c.IssueID, c.HeadSHA, authorID)
	if err != nil {
		return VerifiedSignersResult{}, err
	}
	out.CommentProtection = protection != nil && protection()
	return out, nil
}

// A verdict takes effect when it was written or last edited, whichever is
// later (comment_content_edit), so editing an old comment cannot reorder it
// behind a newer one. An edited verdict is never a PASS, but it still ends the
// signer's earlier PASS: an edit can only withdraw, never grant. That holds when
// the edit removes the verdict line or the head too: a comment edited after the
// PASS was written, no longer a verdict on this head, also ends that PASS.
//
// The trust rests on where a comment came from: author_id is stamped from the
// task token, and source_task_id must name a task of that same agent. A member's
// comment, an agent comment with no task, or one whose task belongs to another
// agent is not an agent run's verdict.
func verifiedSigners(ctx context.Context, tx pgx.Tx, workspaceID, issueID pgtype.UUID, head string, authorID pgtype.UUID) (VerifiedSignersResult, error) {
	out := VerifiedSignersResult{Signers: []VerifiedSigner{}, Reviewers: []VerifiedReviewer{}}
	if authorID.Valid {
		if a, found, err := agentIdentity(ctx, tx, workspaceID, authorID); err != nil {
			return out, err
		} else if found {
			out.PRAuthor = &a
		}
	}
	rows, err := tx.Query(ctx, `SELECT c.id, c.author_id, c.content, c.created_at, COALESCE(e.edited_at, c.created_at) AS effective_at,
			e.comment_id IS NOT NULL AS edited,
			c.source_task_id IS NOT NULL AND EXISTS (SELECT 1 FROM agent_task_queue t WHERE t.id = c.source_task_id AND t.agent_id = c.author_id) AS from_own_task,
			COALESCE(a.name, '') AS signer_name
		FROM comment c LEFT JOIN comment_content_edit e ON e.comment_id = c.id
		LEFT JOIN agent a ON a.id = c.author_id AND a.workspace_id = c.workspace_id
		WHERE c.workspace_id=$1 AND c.issue_id=$2 AND c.author_type='agent' AND c.type='comment' AND c.deleted_at IS NULL AND (position($3 in c.content) > 0 OR e.comment_id IS NOT NULL)
		ORDER BY effective_at, c.id`, workspaceID, issueID, head)
	if err != nil {
		return out, err
	}
	type latest struct {
		pass      bool
		verdict   string
		hadPass   bool // a trusted PASS stood earlier on this head
		commentID pgtype.UUID
		at        time.Time
	}
	bySigner := map[pgtype.UUID]latest{}
	for rows.Next() {
		var id, signer pgtype.UUID
		var content string
		var created, effective time.Time
		var edited, ownTask bool
		var signerName string
		if err := rows.Scan(&id, &signer, &content, &created, &effective, &edited, &ownTask, &signerName); err != nil {
			rows.Close()
			return out, err
		}
		if word, h, reviewer, ok := ParseVerdictAttestation(content); h == head && (word != "" && word != "PASS" || ok) {
			prev := bySigner[signer]
			pass := word == "PASS" && (reviewer == "" || reviewer == signerName) && ownTask && !edited
			verdict := word
			switch {
			case pass:
				verdict = VerdictPass
			case word == "PASS" || word == "":
				verdict = VerdictUntrusted
			}
			bySigner[signer] = latest{pass: pass, verdict: verdict, hadPass: prev.hadPass || prev.pass, commentID: id, at: created}
		} else if prev, seen := bySigner[signer]; edited && seen && prev.pass && created.After(prev.at) {
			// The edit store keeps no prior text, so an edited comment that no
			// longer reads as a verdict on this head may have been a FAIL when it
			// was posted. Written after the PASS, it withdraws it.
			bySigner[signer] = latest{verdict: VerdictWithdrawn, hadPass: true, commentID: id, at: created}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
	}
	for signer, v := range bySigner {
		if signer == authorID {
			continue
		}
		a, found, err := agentIdentity(ctx, tx, workspaceID, signer)
		if err != nil {
			return out, err
		}
		if !found {
			a = VerifiedAgent{AgentID: util.UUIDToString(signer)}
		}
		commentID := util.UUIDToString(v.commentID)
		out.Reviewers = append(out.Reviewers, VerifiedReviewer{VerifiedAgent: a, Verdict: v.verdict, WithdrewPass: v.hadPass && !v.pass, CommentID: commentID, VerdictAt: v.at})
		if v.pass {
			out.Signers = append(out.Signers, VerifiedSigner{VerifiedAgent: a, CommentID: commentID, VerdictAt: v.at})
		}
	}
	sort.Slice(out.Signers, func(i, j int) bool { return out.Signers[i].AgentID < out.Signers[j].AgentID })
	sort.Slice(out.Reviewers, func(i, j int) bool { return out.Reviewers[i].AgentID < out.Reviewers[j].AgentID })
	return out, nil
}

// agentIdentity names an agent and its lab. An archived agent keeps its name
// and has no lab, as before: it is neither a signer nor an author the merge
// evaluator accepts. found is false for an agent this workspace does not have.
func agentIdentity(ctx context.Context, tx pgx.Tx, workspaceID, agentID pgtype.UUID) (VerifiedAgent, bool, error) {
	var name, model, provider string
	var archived bool
	err := tx.QueryRow(ctx, `SELECT a.name, COALESCE(a.model,''), COALESCE(r.provider,''), a.archived_at IS NOT NULL FROM agent a LEFT JOIN agent_runtime r ON r.id=a.runtime_id
		WHERE a.id=$1 AND a.workspace_id=$2`, agentID, workspaceID).Scan(&name, &model, &provider, &archived)
	if errors.Is(err, pgx.ErrNoRows) {
		return VerifiedAgent{}, false, nil
	}
	if err != nil {
		return VerifiedAgent{}, false, err
	}
	a := VerifiedAgent{AgentID: util.UUIDToString(agentID), AgentName: name}
	if !archived {
		a.Lab = LabOf(model, provider)
	}
	return a, true, nil
}
