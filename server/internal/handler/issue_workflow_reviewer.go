package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/agentrolescope"
	"github.com/multica-ai/multica/server/internal/bgagents"
	"github.com/multica-ai/multica/server/internal/capabilityrouting"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/reviewindependence"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// The reviewer handler (CHE-7678, step 13 of CHE-7658) routes a step to a
// reviewer who is independent of every author of the issue: an agent whose
// value is known, differs from every author value, and who is not itself an
// author. Values come from service.ReviewValues, the resolver the merge gate also
// uses: the workspace setting review_independence, else service.LabOf (CHE-9319).
// With the setting present the authors are the values on the linked PRs'
// commits; otherwise they are the agents that ran at a work step (CHE-7676).
// This is routing only: the verdict-time check is a separate step.

const (
	reviewIndependenceCode            = "review_independence"
	reviewGateDiversityNotSatisfiable = "review-gate: provider diversity not satisfiable"
	reasonCodeAllLabsContributed      = "all_labs_contributed"
)

// ReviewIndependenceError refuses a move whose reviewer is not independent of
// the issue's authors. The issue is left unchanged.
type ReviewIndependenceError struct {
	Reason     string
	ReasonCode string
	// Attribute names the compared attribute, for example "lab".
	Attribute string
	// AuthorValues are the distinct author values, sorted; "unknown" when an
	// author has none.
	AuthorValues []string
	// Evidence names, per author value, the commits or runs that made it an
	// author (CHE-9319).
	Evidence map[string][]string
	// ReviewerValue and ReviewerID name the refused reviewer; empty when the
	// refusal is that the table lists no qualified one.
	ReviewerValue string
	ReviewerID    string
	// Fingerprint digests the selector snapshot (route config, breaker state,
	// candidate evidence) behind a breaker-exhaustion cause, so a changed
	// exhaustion is told from an unchanged retry.
	Fingerprint string
	// failover is the selector decision behind a breaker-exhaustion cause, kept
	// to persist with the blocked move (CHE-11539).
	failover *service.FailoverDecision
}

func (e *ReviewIndependenceError) Error() string {
	msg := fmt.Sprintf("review independence: %s (author %s values: %s)", e.Reason, e.Attribute, strings.Join(e.AuthorValues, ", "))
	var parts []string
	for _, value := range e.AuthorValues {
		if ev := e.Evidence[value]; len(ev) > 0 {
			parts = append(parts, value+": "+strings.Join(ev, ", "))
		}
	}
	if len(parts) > 0 {
		msg += "; author evidence: " + strings.Join(parts, "; ")
	}
	return msg
}

// maxEvidence caps the evidence listed per lab in a refusal.
const maxEvidence = 3

func addEvidence(ev map[string][]string, value, what string) {
	if n := len(ev[value]); n < maxEvidence {
		ev[value] = append(ev[value], what)
	} else if n == maxEvidence {
		ev[value] = append(ev[value], "and more")
	}
}

// reviewerGuard is the author history one move is judged against.
type reviewerGuard struct {
	values       service.ReviewValues
	authorIDs    map[string]bool
	authorValues []string
	evidence     map[string][]string
	// issueID and snapshot feed the failover selector's evidence check.
	issueID  pgtype.UUID
	snapshot *service.ExternalPREvidenceSnapshot
	// failover is the last recordable selector decision of this guard's
	// reviewer picks; nil when the last pick left the baseline untouched.
	failover *service.FailoverDecision
	// admit, when set, narrows the reviewers a pick may return to those it
	// accepts. Only continuation recovery sets it, to drop reviewers that are
	// unhealthy or just failed; every other caller leaves it nil.
	admit func(ctx context.Context, agent db.Agent) bool
	// enforceScope applies agent_role_scope to the routing entry's own
	// reviewers too, not only to the cross-entry fallbacks. Recovery sets it.
	enforceScope bool
}

func (g *reviewerGuard) refusal(reason string) *ReviewIndependenceError {
	return &ReviewIndependenceError{Reason: reason, Attribute: g.values.Attribute(), AuthorValues: g.authorValues, Evidence: g.evidence}
}

// prCommits reads the commits of one linked PR: the test seam, else the GitHub
// App client. An error means the commits are unknown.
func (h *Handler) prCommits(ctx context.Context, installationID int64, owner, repo string, number int32) ([]reviewindependence.PRCommit, error) {
	if h.readPRCommits != nil {
		return h.readPRCommits(ctx, installationID, owner, repo, number)
	}
	if !h.PRRefresh.Enabled() {
		return nil, errors.New("github: snapshot API is not configured")
	}
	commits, err := h.PRRefresh.Client().PRCommits(ctx, installationID, owner, repo, number)
	if err != nil {
		return nil, err
	}
	out := make([]reviewindependence.PRCommit, len(commits))
	for i, c := range commits {
		out[i] = reviewindependence.PRCommit(c)
	}
	return out, nil
}

// loadReviewerGuard builds the author history of an issue (CHE-9319) from the
// one author computation the merge gate also uses (service.IssueAuthorSet).
func (h *Handler) loadReviewerGuard(ctx context.Context, q *db.Queries, issueID pgtype.UUID) (*reviewerGuard, error) {
	return h.loadReviewerGuardWithCaller(ctx, q, issueID, workflowCaller{})
}

func (h *Handler) loadReviewerGuardWithCaller(ctx context.Context, q *db.Queries, issueID pgtype.UUID, caller workflowCaller) (*reviewerGuard, error) {
	issue, err := q.GetIssue(ctx, issueID)
	if err != nil {
		return nil, err
	}
	ws, err := q.GetWorkspace(ctx, issue.WorkspaceID)
	if err != nil {
		return nil, err
	}
	rv := service.ReviewValuesFromSettings(ws.Settings)
	var commits []reviewindependence.PRCommit
	var snapshot *service.ExternalPREvidenceSnapshot
	if caller.prSnapshotOnly {
		if err := service.ValidatePRHeadBindingsLocked(ctx, q, issue.WorkspaceID, issueID, caller.prSnapshot); err != nil {
			if errors.Is(err, service.ErrExternalEvidenceMissing) || errors.Is(err, service.ErrExternalEvidenceChanged) {
				return nil, errWorkflowChanged
			}
			return nil, err
		}
		commits = caller.prSnapshot.Commits
		snapshot = caller.prSnapshot
	} else {
		snap := caller.prSnapshot
		if snap == nil {
			snap, err = service.CaptureExternalPREvidence(ctx, q, issue.WorkspaceID, issueID, h.prCommits)
			if err != nil {
				return nil, err
			}
			if caller.prSnapshotOut != nil {
				*caller.prSnapshotOut = snap
			}
		}
		commits = snap.Commits
		snapshot = snap
	}
	set, err := rv.IssueAuthorSet(ctx, q, issueID, commits)
	if err != nil {
		return nil, err
	}
	g := &reviewerGuard{values: rv, authorIDs: set.AgentIDs, authorValues: set.Values, evidence: map[string][]string{}, issueID: issueID, snapshot: snapshot}
	for value, evidence := range set.Evidence {
		for _, e := range evidence {
			addEvidence(g.evidence, value, e)
		}
	}
	return g, nil
}

// check refuses one reviewer, or returns nil when it is independent.
func (g *reviewerGuard) check(ctx context.Context, q *db.Queries, agent db.Agent) *ReviewIndependenceError {
	id := util.UUIDToString(agent.ID)
	refuse := func(value, reason string) *ReviewIndependenceError {
		e := g.refusal(reason)
		e.ReviewerValue, e.ReviewerID = value, id
		return e
	}
	lab := service.LabUnknown
	if agent.RuntimeID.Valid {
		if rt, err := q.GetAgentRuntime(ctx, agent.RuntimeID); err == nil {
			if l := g.values.AgentValue(rt.Provider, agent.Model.String); l != "" {
				lab = l
			}
		}
	}
	attr := g.values.Attribute()
	switch {
	case g.authorIDs[id]:
		return refuse(lab, "the reviewer is an author of this issue")
	case lab == service.LabUnknown:
		return refuse(lab, fmt.Sprintf("the reviewer's %s is unknown", attr))
	case slices.Contains(g.authorValues, service.LabUnknown):
		return refuse(lab, fmt.Sprintf("an author's %s is unknown", attr))
	case slices.Contains(g.authorValues, lab):
		return refuse(lab, fmt.Sprintf("the reviewer is of an author's %s", attr))
	}
	return nil
}

// pickReviewer is the first reachable reviewer of the issue's routing entry
// (its type's, else the "default" entry for an untyped or unlisted title) that
// passes the independence check. When multi-lab authorship excludes every
// reviewer on that entry, it falls back across the remaining configured
// reviewers in capability_routing (default first, then other types in sorted
// key order), skipping any fallback reviewer whose agent_role_scope excludes
// the issue's review class. found is false with a refusal that names the
// blocker when the workspace lists no reviewer for it or none qualifies.
func (h *Handler) pickReviewer(ctx context.Context, q *db.Queries, workspaceID pgtype.UUID, title string, parentID pgtype.UUID, g *reviewerGuard) (id pgtype.UUID, found bool, refusal error) {
	id, found, refusal = h.pickReviewerBaseline(ctx, q, workspaceID, title, parentID, g)
	if !found || refusal != nil {
		return id, found, refusal
	}
	final, exhausted, err := h.failoverReviewerFinal(ctx, q, workspaceID, title, parentID, g, id)
	switch {
	case err != nil:
		return pgtype.UUID{}, false, err
	case exhausted != nil:
		return pgtype.UUID{}, false, exhausted
	}
	return final, true, nil
}

func (h *Handler) pickReviewerBaseline(ctx context.Context, q *db.Queries, workspaceID pgtype.UUID, title string, parentID pgtype.UUID, g *reviewerGuard) (id pgtype.UUID, found bool, refusal error) {
	typ, _ := issueworkflow.TitleType(title)
	ws, err := q.GetWorkspace(ctx, workspaceID)
	if err != nil {
		return pgtype.UUID{}, false, err
	}
	var settings map[string]any
	_ = json.Unmarshal(ws.Settings, &settings)
	table := capabilityrouting.FromSettings(settings)
	entry, listed := table.For(typ)
	if !listed {
		return pgtype.UUID{}, false, g.refusal(fmt.Sprintf("blocker: the workspace routes no reviewer for type %q and has no %q routing entry", typ, capabilityrouting.DefaultKey))
	}
	// A type with its own workflow (workflow_by_type) and no routing entry of its
	// own never falls into the reviewers of unrelated types or of the "default"
	// entry (CHE-12408): they are code reviewers and lack the specialized step's
	// tools. It fails closed and names the missing entry instead.
	_, hasOwnEntry := table[typ]
	specialized := typ != "" && typ != capabilityrouting.DefaultKey && !hasOwnEntry &&
		slices.Contains(issueworkflow.WorkflowTypeKeys(ws.Settings), typ)
	missingEntry := ""
	if specialized {
		entry = capabilityrouting.Entry{}
		missingEntry = fmt.Sprintf("; list a capability_routing entry for type %q: it has its own workflow and does not fall back to other types' reviewers", typ)
	}
	var first *ReviewIndependenceError
	seen := make(map[string]bool, len(entry.Reviewers))
	roleScope := agentrolescope.FromSettings(settings)
	reviewClass := ""
	reviewClassLoaded := false
	resolveReviewClass := func() string {
		if !reviewClassLoaded {
			reviewClassLoaded = true
			parentIdent := ""
			if parentID.Valid {
				if parent, err := q.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{ID: parentID, WorkspaceID: workspaceID}); err == nil {
					parentIdent = fmt.Sprintf("%s-%d", ws.IssuePrefix, parent.Number)
				}
			}
			reviewClass = roleScope.ReviewClassOf(title, parentIdent)
		}
		return reviewClass
	}
	tryCandidate := func(candidate string, checkScope bool) (pgtype.UUID, bool) {
		if seen[candidate] {
			return pgtype.UUID{}, false
		}
		seen[candidate] = true
		agentID, err := util.ParseUUID(candidate)
		if err != nil {
			return pgtype.UUID{}, false
		}
		agent, err := q.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: agentID, WorkspaceID: workspaceID})
		if err != nil || agent.ArchivedAt.Valid || !service.BackgroundAgentReachable(ctx, q, bgagents.Routing, workspaceID, candidate) {
			return pgtype.UUID{}, false
		}
		if checkScope {
			if _, scoped := roleScope.Scope(candidate); scoped && !roleScope.Allows(candidate, resolveReviewClass()) {
				return pgtype.UUID{}, false
			}
		}
		if g.admit != nil && !g.admit(ctx, agent) {
			return pgtype.UUID{}, false
		}
		refused := g.check(ctx, q, agent)
		if refused == nil {
			return agentID, true
		}
		if first == nil {
			first = refused
		}
		return pgtype.UUID{}, false
	}
	for _, candidate := range entry.Reviewers {
		if agentID, ok := tryCandidate(candidate, g.enforceScope); ok {
			return agentID, true, nil
		}
	}
	// Cross-entry fallback (CHE-11315): when a stacked/merged PR combines two
	// author labs and exhausts this type's configured reviewers, route to an
	// eligible configured reviewer from another lab in capability_routing.
	if typ != "" && typ != capabilityrouting.DefaultKey && !specialized {
		if defEntry, ok := table[capabilityrouting.DefaultKey]; ok {
			for _, candidate := range defEntry.Reviewers {
				if agentID, ok := tryCandidate(candidate, true); ok {
					return agentID, true, nil
				}
			}
		}
	}
	for _, key := range slices.Sorted(maps.Keys(table)) {
		if specialized {
			break
		}
		if key == typ || key == capabilityrouting.DefaultKey {
			continue
		}
		for _, candidate := range table[key].Reviewers {
			if agentID, ok := tryCandidate(candidate, true); ok {
				return agentID, true, nil
			}
		}
	}
	if first != nil {
		first.Reason = fmt.Sprintf("blocker: no reachable reviewer of another %s is listed for type %q%s; first candidate refused: %s", g.values.Attribute(), typ, missingEntry, first.Reason)
		if g.allValuesContributed(ctx, q, workspaceID) {
			first.ReasonCode = reasonCodeAllLabsContributed
			first.Reason += " (" + reasonCodeAllLabsContributed + ")"
			if g.values.Attribute() == "lab" && len(g.values.KnownValues()) >= 3 && g.hasCommitEvidence() {
				first.Reason = reviewGateDiversityNotSatisfiable + ": " + first.Reason
			}
		}
		return pgtype.UUID{}, false, first
	}
	refused := g.refusal(fmt.Sprintf("blocker: no reachable reviewer of another %s is listed for type %q%s", g.values.Attribute(), typ, missingEntry))
	if g.allValuesContributed(ctx, q, workspaceID) {
		refused.ReasonCode = reasonCodeAllLabsContributed
		refused.Reason += " (" + reasonCodeAllLabsContributed + ")"
	}
	return pgtype.UUID{}, false, refused
}

// hasCommitEvidence distinguishes a mapped PR head from run-based authorship.
func (g *reviewerGuard) hasCommitEvidence() bool {
	for _, evidence := range g.evidence {
		for _, item := range evidence {
			if strings.HasPrefix(item, "commit ") {
				return true
			}
		}
	}
	return false
}

// allValuesContributed reports whether every configured/default reviewer lab and
// every reachable workspace agent's known lab contributed to the active
// candidate round (CHE-11089).
func (g *reviewerGuard) allValuesContributed(ctx context.Context, q *db.Queries, workspaceID pgtype.UUID) bool {
	if len(g.authorValues) == 0 || slices.Contains(g.authorValues, service.LabUnknown) {
		return false
	}
	known := g.values.KnownValues()
	if len(known) == 0 {
		return false
	}
	for _, v := range known {
		if !slices.Contains(g.authorValues, v) {
			return false
		}
	}
	agents, err := q.ListAgents(ctx, workspaceID)
	if err != nil {
		return false
	}
	for _, a := range agents {
		if a.ArchivedAt.Valid || !a.RuntimeID.Valid || !service.BackgroundAgentReachable(ctx, q, bgagents.Routing, workspaceID, util.UUIDToString(a.ID)) {
			continue
		}
		rt, err := q.GetAgentRuntime(ctx, a.RuntimeID)
		if err != nil {
			continue
		}
		if v := g.values.AgentValue(rt.Provider, a.Model.String); v != "" && v != service.LabUnknown && !slices.Contains(g.authorValues, v) {
			return false
		}
	}
	return true
}

// holdsReviewerRule reports whether the assignee of a step is held to the
// independence rule: a reviewer step, and a same_as step that is the review
// step (agent_review), whose resolved agent could be the author (RGS-1).
func holdsReviewerRule(step issueworkflow.Step) bool {
	return step.Handler.Type == issueworkflow.HandlerReviewer ||
		((step.Handler.Type == issueworkflow.HandlerSameAs || step.Handler.Type == issueworkflow.HandlerAgent) && step.StatusKey == statusAgentReview)
}

// checkReviewerAssignee holds the effective assignee of a reviewer step, after
// override and sticky, to the same rule as the table's pick. A person is
// outside the rule; a squad is judged by its leader.
func (h *Handler) checkReviewerAssignee(ctx context.Context, q *db.Queries, workspaceID pgtype.UUID, g *reviewerGuard, assignee issueworkflow.StepAssignee) error {
	agentID := assignee.ID
	switch assignee.Type {
	case issueworkflow.HandlerMember:
		return nil
	case issueworkflow.HandlerSquad:
		squad, err := q.GetSquadInWorkspace(ctx, db.GetSquadInWorkspaceParams{ID: assignee.ID, WorkspaceID: workspaceID})
		if err != nil {
			return err
		}
		agentID = squad.LeaderID
	}
	agent, err := q.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: agentID, WorkspaceID: workspaceID})
	if err != nil {
		e := g.refusal("the reviewer is not an agent of this workspace")
		e.ReviewerValue = service.LabUnknown
		return e
	}
	if refusal := g.check(ctx, q, agent); refusal != nil {
		return refusal
	}
	return nil
}

// checkTouchedReviewer holds an assignee named in the same write that moves the
// issue into a reviewer step to the independence rule. The write is a person's
// or agent's explicit choice, so no handoff is computed, but it must not put an
// author or a same-lab agent on the review.
func (h *Handler) checkTouchedReviewer(ctx context.Context, q *db.Queries, prev db.Issue, params *db.UpdateIssueParams, def *issueworkflow.Definition, caller workflowCaller) error {
	step, ok := def.Step(params.Status.String)
	if !ok || !holdsReviewerRule(step) || !params.AssigneeType.Valid || !params.AssigneeID.Valid {
		return nil
	}
	guard, err := h.loadReviewerGuardWithCaller(ctx, q, prev.ID, caller)
	if err != nil {
		return err
	}
	assignee := issueworkflow.StepAssignee{Type: params.AssigneeType.String, ID: params.AssigneeID}
	if err := h.checkReviewerAssignee(ctx, q, prev.WorkspaceID, guard, assignee); err != nil {
		return err
	}
	return h.checkReviewerScope(ctx, q, prev, textOr(params.Title, prev.Title), assignee, caller.agent)
}
