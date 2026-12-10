package service

import (
	"context"
	"errors"
	"slices"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/reviewindependence"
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

// Author-set provenance values for VerifiedSignersResult.AuthorSource.
const (
	AuthorSourceCommitIdentities = "commit_identities"
	AuthorSourceIssueRuns        = "issue_runs"
	AuthorSourcePRAuthor         = "pr_author"
	AuthorSourceNone             = "none"
)

// VerifiedSignersResult holds facts only. Any merge rule lives in the consumer.
type VerifiedSignersResult struct {
	CommentProtection bool                `json:"comment_protection"`
	PRAuthor          *VerifiedAgent      `json:"pr_author"`
	AuthorLabs        []string            `json:"author_labs"`
	AuthorAgentIDs    []string            `json:"author_agent_ids"`
	AuthorEvidence    map[string][]string `json:"author_evidence"`
	AuthorSource      string              `json:"author_source"`
	Signers           []VerifiedSigner    `json:"signers"`
}

// VerifiedSigners reads the distinct agents whose trusted PASS stands on c's
// exact head, the PR author, the full contributor author set, and whether
// comment protection is on (CHE-10267, CHE-11863).
// The PR author comes from the workspace binding or the task that opened the PR,
// as the merge facts read it. An author that does not exist (no rows) is nil;
// any other lookup error is returned, with no signer facts. Every contributor
// agent in author_agent_ids is excluded from signers. It reads one transaction
// and calls no network.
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
	authors, source, err := contributorAuthorSet(ctx, tx, c, authorID)
	if err != nil {
		return VerifiedSignersResult{}, err
	}
	out, err := verifiedSignersWithAuthors(ctx, tx, c.WorkspaceID, c.IssueID, c.HeadSHA, authorID, authors.AgentIDs)
	if err != nil {
		return VerifiedSignersResult{}, err
	}
	out.AuthorLabs = nonNilStrings(authors.Values)
	out.AuthorAgentIDs = sortedMapKeys(authors.AgentIDs)
	out.AuthorEvidence = nonNilEvidenceMap(authors.Evidence)
	out.AuthorSource = source
	out.CommentProtection = protection != nil && protection()
	return out, nil
}

// contributorAuthorSet computes the complete contributor author set for a PR
// head and linked issue using ReviewValues, stored commit_identities (when
// review_independence is configured and head-matched commits map completely),
// IssueAuthorSet / IssueAuthors work-step runs (even when review_independence
// is absent), and the resolved PRAuthor. Any author whose lab/value cannot be
// resolved records LabUnknown ("unknown") fail-closed.
func contributorAuthorSet(ctx context.Context, tx pgx.Tx, c MergeCandidate, authorID pgtype.UUID) (AuthorSet, string, error) {
	rv, err := ReviewValuesForWorkspace(ctx, tx, c.WorkspaceID)
	if err != nil {
		return AuthorSet{}, "", err
	}
	var commits []reviewindependence.PRCommit
	if rv.Configured() && c.Owner != "" && c.Repo != "" && c.Number > 0 && c.HeadSHA != "" {
		commits, err = linkedPRStoredCommits(ctx, tx, c)
		if err != nil {
			return AuthorSet{}, "", err
		}
	}
	_, commitOK := rv.CommitAuthorValues(commits)
	set := AuthorSet{Evidence: map[string][]string{}, AgentIDs: map[string]bool{}}
	if c.IssueID.Valid {
		set, err = rv.IssueAuthorSet(ctx, db.New(tx), c.IssueID, commits)
		if err != nil {
			return AuthorSet{}, "", err
		}
	}
	hasRuns := !commitOK && (len(set.AgentIDs) > 0 || len(set.Values) > 0)
	source := AuthorSourceNone
	switch {
	case commitOK:
		source = AuthorSourceCommitIdentities
	case hasRuns:
		source = AuthorSourceIssueRuns
	case authorID.Valid:
		source = AuthorSourcePRAuthor
	}
	if authorID.Valid {
		authorIDStr := util.UUIDToString(authorID)
		set.AgentIDs[authorIDStr] = true
		val, err := agentLab(ctx, tx, rv, c.WorkspaceID, authorID)
		if err != nil {
			return AuthorSet{}, "", err
		}
		if val == "" {
			val = LabUnknown
		}
		if !slices.Contains(set.Values, val) {
			set.Values = append(set.Values, val)
			slices.Sort(set.Values)
		}
		ev := "pr_author " + shortID(authorIDStr)
		if !slices.Contains(set.Evidence[val], ev) {
			set.Evidence[val] = append(set.Evidence[val], ev)
		}
	}
	return set, source, nil
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

func sortedMapKeys(m map[string]bool) []string {
	if len(m) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(m))
	for k, ok := range m {
		if ok {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

func nonNilEvidenceMap(in map[string][]string) map[string][]string {
	out := make(map[string][]string, len(in))
	for k, v := range in {
		out[k] = nonNilStrings(v)
	}
	return out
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
	return verifiedSignersWithAuthors(ctx, tx, workspaceID, issueID, head, authorID, nil)
}

func verifiedSignersWithAuthors(ctx context.Context, tx pgx.Tx, workspaceID, issueID pgtype.UUID, head string, authorID pgtype.UUID, excludeAuthors map[string]bool) (VerifiedSignersResult, error) {
	out := VerifiedSignersResult{
		AuthorLabs:     []string{},
		AuthorAgentIDs: []string{},
		AuthorEvidence: map[string][]string{},
		Signers:        []VerifiedSigner{},
	}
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
			bySigner[signer] = latest{pass: word == "PASS" && (reviewer == "" || reviewer == signerName) && ownTask && !edited, commentID: id, at: created}
		} else if prev, seen := bySigner[signer]; edited && seen && prev.pass && created.After(prev.at) {
			// The edit store keeps no prior text, so an edited comment that no
			// longer reads as a verdict on this head may have been a FAIL when it
			// was posted. Written after the PASS, it withdraws it.
			bySigner[signer] = latest{pass: false, commentID: id, at: created}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
	}
	for signer, v := range bySigner {
		if !v.pass || signer == authorID || excludeAuthors[util.UUIDToString(signer)] {
			continue
		}
		a, found, err := agentIdentity(ctx, tx, workspaceID, signer)
		if err != nil {
			return out, err
		}
		if !found {
			a = VerifiedAgent{AgentID: util.UUIDToString(signer)}
		}
		out.Signers = append(out.Signers, VerifiedSigner{VerifiedAgent: a, CommentID: util.UUIDToString(v.commentID), VerdictAt: v.at})
	}
	sort.Slice(out.Signers, func(i, j int) bool { return out.Signers[i].AgentID < out.Signers[j].AgentID })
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
