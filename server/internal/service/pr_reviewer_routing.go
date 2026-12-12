package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/multica-ai/multica/server/internal/agentrolescope"
	"github.com/multica-ai/multica/server/internal/bgagents"
	"github.com/multica-ai/multica/server/internal/capabilityrouting"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Reviewer routing for a pull request (CHE-12340, part 2 of CHE-12334): the
// server names the reviewer agents to request, so a caller such as
// request_verdicts.py only posts the request. A reviewer is of a value (the lab
// while review_independence is absent) other than the PR author's (RGS-1).

// ErrProviderDiversityNotSatisfiable means no reachable reviewer of another lab
// than the PR author's is routed. The text is the review-gate blocker phrase.
var ErrProviderDiversityNotSatisfiable = errors.New("review-gate: provider diversity not satisfiable")

// ProviderDiversityError carries the reason a PR has no cross-lab reviewer.
type ProviderDiversityError struct{ Reason string }

func (e *ProviderDiversityError) Error() string {
	return ErrProviderDiversityNotSatisfiable.Error() + ": " + e.Reason
}

func (e *ProviderDiversityError) Unwrap() error { return ErrProviderDiversityNotSatisfiable }

// ReviewerCandidate is a routed reviewer agent with its resolved lab ("" when
// the lab is unknown).
type ReviewerCandidate struct {
	AgentID   string `json:"agent_id"`
	AgentName string `json:"agent_name"`
	Lab       string `json:"lab"`
}

// SelectCrossLabReviewers keeps, in the given routing order, the candidates that
// are not the author, have a known lab, and differ from authorLab. When none is
// left, or the author's lab is unknown, it returns a *ProviderDiversityError.
func SelectCrossLabReviewers(authorID, authorLab string, ordered []ReviewerCandidate) ([]ReviewerCandidate, error) {
	if authorLab == "" {
		return nil, &ProviderDiversityError{Reason: "the PR author's lab is unknown"}
	}
	out := []ReviewerCandidate{}
	seen := map[string]bool{}
	for _, c := range ordered {
		if c.AgentID == authorID || c.Lab == "" || c.Lab == authorLab || seen[c.AgentID] {
			continue
		}
		seen[c.AgentID] = true
		out = append(out, c)
	}
	if len(out) == 0 {
		return nil, &ProviderDiversityError{Reason: fmt.Sprintf("no reachable reviewer of a lab other than %q is routed", authorLab)}
	}
	return out, nil
}

// PullRequestReviewersResult is the routing fact for one PR.
type PullRequestReviewersResult struct {
	Attribute string              `json:"attribute"`
	PRAuthor  *VerifiedAgent      `json:"pr_author"`
	Reviewers []ReviewerCandidate `json:"reviewers"`
}

// ErrReviewersNoAuthor means the PR author cannot be told, so independence
// cannot be judged.
var ErrReviewersNoAuthor = &ProviderDiversityError{Reason: "the PR author is unknown"}

// PullRequestReviewers routes reviewers for a stored PR that c.IssueID is
// linked to. Candidates come from the workspace capability_routing table: the
// issue type's entry, then "default", then the other entries in key order.
// Archived and unreachable agents are skipped; fallback entries also honour
// agent_role_scope, as issue reviewer routing does. It calls no network.
func PullRequestReviewers(ctx context.Context, q *db.Queries, c MergeCandidate) (PullRequestReviewersResult, error) {
	pull, err := q.GetGitHubPullRequest(ctx, db.GetGitHubPullRequestParams{WorkspaceID: c.WorkspaceID, RepoOwner: c.Owner, RepoName: c.Repo, PrNumber: c.Number})
	if errors.Is(err, pgx.ErrNoRows) {
		return PullRequestReviewersResult{}, ErrSignersPRNotStored
	}
	if err != nil {
		return PullRequestReviewersResult{}, err
	}
	linked, err := q.ListIssueIDsForPullRequest(ctx, pull.ID)
	if err != nil {
		return PullRequestReviewersResult{}, err
	}
	if !slices.Contains(linked, c.IssueID) {
		return PullRequestReviewersResult{}, ErrSignersIssueNotLinked
	}
	ws, err := q.GetWorkspace(ctx, c.WorkspaceID)
	if err != nil {
		return PullRequestReviewersResult{}, err
	}
	values := ReviewValuesFromSettings(ws.Settings)
	out := PullRequestReviewersResult{Attribute: values.Attribute(), Reviewers: []ReviewerCandidate{}}

	valueOf := func(agent db.Agent) string {
		if agent.ArchivedAt.Valid || !agent.RuntimeID.Valid {
			return ""
		}
		rt, err := q.GetAgentRuntime(ctx, agent.RuntimeID)
		if err != nil {
			return ""
		}
		return values.AgentValue(rt.Provider, agent.Model.String)
	}

	var authorID, authorValue string
	author, err := GitHubPullRequestAuthor(ctx, q, pull)
	switch {
	case err == nil:
		authorID, authorValue = util.UUIDToString(author.ID), valueOf(author)
		out.PRAuthor = &VerifiedAgent{AgentID: authorID, AgentName: author.Name, Lab: authorValue}
	case !errors.Is(err, pgx.ErrNoRows):
		return out, err
	}
	if out.PRAuthor == nil {
		return out, ErrReviewersNoAuthor
	}

	issue, err := q.GetIssue(ctx, c.IssueID)
	if err != nil {
		return out, err
	}
	var settings map[string]any
	_ = json.Unmarshal(ws.Settings, &settings)
	table := capabilityrouting.FromSettings(settings)
	typ, _ := issueworkflow.TitleType(issue.Title)
	if _, listed := table.For(typ); !listed {
		return out, &ProviderDiversityError{Reason: fmt.Sprintf("the workspace routes no reviewer for type %q and has no %q routing entry", typ, capabilityrouting.DefaultKey)}
	}
	roleScope := agentrolescope.FromSettings(settings)
	parentIdent := ""
	if issue.ParentIssueID.Valid {
		if parent, err := q.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{ID: issue.ParentIssueID, WorkspaceID: c.WorkspaceID}); err == nil {
			parentIdent = fmt.Sprintf("%s-%d", ws.IssuePrefix, parent.Number)
		}
	}
	reviewClass := roleScope.ReviewClassOf(issue.Title, parentIdent)

	var ordered []ReviewerCandidate
	add := func(id string, checkScope bool) {
		agentID, err := util.ParseUUID(id)
		if err != nil {
			return
		}
		agent, err := q.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: agentID, WorkspaceID: c.WorkspaceID})
		if err != nil || agent.ArchivedAt.Valid || !BackgroundAgentReachable(ctx, q, bgagents.Routing, c.WorkspaceID, id) {
			return
		}
		if checkScope {
			if _, scoped := roleScope.Scope(id); scoped && !roleScope.Allows(id, reviewClass) {
				return
			}
		}
		ordered = append(ordered, ReviewerCandidate{AgentID: id, AgentName: agent.Name, Lab: valueOf(agent)})
	}
	entry, _ := table.For(typ)
	for _, id := range entry.Reviewers {
		add(id, false)
	}
	if typ != "" && typ != capabilityrouting.DefaultKey {
		if def, ok := table[capabilityrouting.DefaultKey]; ok {
			for _, id := range def.Reviewers {
				add(id, true)
			}
		}
	}
	for _, key := range slices.Sorted(maps.Keys(table)) {
		if key == typ || key == capabilityrouting.DefaultKey {
			continue
		}
		for _, id := range table[key].Reviewers {
			add(id, true)
		}
	}
	reviewers, err := SelectCrossLabReviewers(authorID, authorValue, ordered)
	if err != nil {
		return out, err
	}
	out.Reviewers = reviewers
	return out, nil
}
