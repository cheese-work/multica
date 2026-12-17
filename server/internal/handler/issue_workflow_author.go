package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/capabilityrouting"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// The author handler (CHE-7677) resolves an issue's author in this order: the
// sticky row under issueworkflow.AuthorStepKey, then the agent that already
// worked the issue as its author, then capability_routing for the issue's type
// (else its "default" entry, for an untyped or unlisted title), then nobody. The first resolution is written back as the
// sticky row, so a later change to the table keeps the author; a person who
// reassigns the issue while it sits in an author step replaces it.

// errNoEligibleRuntime refuses a move into an author step when the issue's
// capability labels (needs:<cap>, host:<name>) match no author agent in the
// capability routing entry: the issue keeps its status instead of going to an
// incapable host (CHE-12747).
var errNoEligibleRuntime = errors.New("capability routing")

// workflowSubject is the issue a handler resolves for. ID is invalid for an
// issue that does not exist yet (a create), which has no sticky author.
type workflowSubject struct {
	ID    pgtype.UUID
	Title string
	// The rest is what a same_as step reads: the workflow the issue follows,
	// its status and its assignee.
	WorkflowID, ProjectID, ParentIssueID pgtype.UUID
	Status                               string
	AssigneeType                         string
	AssigneeID                           pgtype.UUID
	// PassSigner is the agent whose write is itself the PASS verdict for the
	// move being decided; invalid otherwise.
	PassSigner pgtype.UUID
	// PassRunOffHead is set when the write is itself a PASS whose run did not
	// review the exact head of every linked PR. No older PASS stands in for it:
	// passSignerHumans refuses, so the issue is not handed to a stale signer.
	PassRunOffHead bool
	// Pre-lock external PR commit snapshot carried from decideIssueWorkflowWith to verify.
	prSnapshot     *service.ExternalPREvidenceSnapshot
	prSnapshotOnly bool
	prSnapshotOut  **service.ExternalPREvidenceSnapshot
}

func subjectOf(issue db.Issue) workflowSubject {
	return workflowSubject{
		ID: issue.ID, Title: issue.Title, WorkflowID: issue.WorkflowID, ProjectID: issue.ProjectID, ParentIssueID: issue.ParentIssueID,
		Status: issue.Status, AssigneeType: issue.AssigneeType.String, AssigneeID: issue.AssigneeID,
	}
}

// projectOr is the subject's project, else the given one: an issue being
// created has no project of its own yet.
func (s workflowSubject) projectOr(project db.Project) pgtype.UUID {
	if s.ProjectID.Valid {
		return s.ProjectID
	}
	return project.ID
}

// authorHumans fills Humans.Author for an author step. A failed read is an
// error, so the write fails instead of leaving the issue unassigned; a missing
// row or table entry is not.
func authorHumans(ctx context.Context, q *db.Queries, workspaceID pgtype.UUID, subject workflowSubject) (issueworkflow.Humans, error) {
	// The Router never implements (CHE-12075): a sticky or live-executor Router
	// falls through to capability routing.
	isRouter := routerAgentSet(ctx, q, workspaceID, routerScope(ctx, q, workspaceID, subject.WorkflowID, subject.ProjectID))
	if subject.ID.Valid {
		sticky, err := issueworkflow.StickyStepAssignee(ctx, q, workspaceID, subject.ID, issueworkflow.AuthorStepKey)
		if err != nil {
			return issueworkflow.Humans{}, err
		}
		if sticky != nil && !(sticky.Type == issueworkflow.HandlerAgent && isRouter(sticky.ID)) {
			return issueworkflow.Humans{AuthorType: sticky.Type, AuthorID: sticky.ID}, nil
		}
	}
	if subject.ID.Valid {
		executor, err := liveExecutor(ctx, q, workspaceID, subject.ID)
		if err != nil {
			return issueworkflow.Humans{}, err
		}
		if executor.Valid && !isRouter(executor) {
			return issueworkflow.Humans{AuthorType: issueworkflow.HandlerAgent, AuthorID: executor}, nil
		}
	}
	typ, _ := issueworkflow.TitleType(subject.Title)
	row, err := q.GetWorkspace(ctx, workspaceID)
	if err != nil {
		return issueworkflow.Humans{}, err
	}
	var settings map[string]any
	_ = json.Unmarshal(row.Settings, &settings)
	entry, ok := capabilityrouting.FromSettings(settings).For(typ)
	if !ok {
		return issueworkflow.Humans{}, nil
	}
	// A needs:<cap> or host:<name> label restricts the author to a runtime
	// that has the capability (CHE-12747); an unmet one refuses (fail closed).
	var needs []string
	if subject.ID.Valid {
		labels, err := q.ListLabelsByIssue(ctx, db.ListLabelsByIssueParams{IssueID: subject.ID, WorkspaceID: workspaceID})
		if err != nil {
			return issueworkflow.Humans{}, err
		}
		names := make([]string, len(labels))
		for i, l := range labels {
			names[i] = l.Name
		}
		needs = capabilityrouting.NeedsFromLabels(names)
	}
	authorID, err := entry.AuthorFor(needs)
	if err != nil {
		return issueworkflow.Humans{}, fmt.Errorf("%w: %v", errNoEligibleRuntime, err)
	}
	id, err := util.ParseUUID(authorID)
	if err != nil {
		return issueworkflow.Humans{}, nil
	}
	return issueworkflow.Humans{AuthorType: issueworkflow.HandlerAgent, AuthorID: id}, nil
}

// liveExecutor is the agent that most recently worked an issue as its author,
// from the task evidence, when it can still take work. An issue already in
// flight keeps it when it has no sticky author row (CHE-9318). Invalid when
// there is none.
func liveExecutor(ctx context.Context, q *db.Queries, workspaceID, issueID pgtype.UUID) (pgtype.UUID, error) {
	authors, err := service.IssueAuthors(ctx, q, issueID, nil)
	if err != nil {
		return pgtype.UUID{}, err
	}
	for i := len(authors) - 1; i >= 0; i-- {
		id, err := util.ParseUUID(authors[i].AgentID)
		if err != nil {
			continue
		}
		agent, err := q.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: id, WorkspaceID: workspaceID})
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && agent.ArchivedAt.Valid) {
			continue
		}
		if err != nil {
			return pgtype.UUID{}, err
		}
		return id, nil
	}
	return pgtype.UUID{}, nil
}

// recordAuthor keeps the issue's author in the transaction that moves it: the
// assignee an author step handed the issue to, or the one a person or an agent
// (a leader, a reviewer) gave the issue while it sits in an author step
// (CHE-12408). The Router is never recorded: it never implements (CHE-12075).
func (w *workflowWrite) recordAuthor(ctx context.Context, q *db.Queries, moved db.Issue) error {
	if w == nil || !moved.AssigneeID.Valid || !moved.AssigneeType.Valid {
		return nil
	}
	switch {
	case w.handoff != nil && holdsReviewerRule(w.handoff.step):
		return w.recordOutgoingAuthor(ctx, q, moved)
	case w.handoff != nil:
		if w.handoff.step.Handler.Type != issueworkflow.HandlerAuthor {
			return nil
		}
	case w.assigneeTouched &&
		(moved.AssigneeType != w.prev.AssigneeType || moved.AssigneeID != w.prev.AssigneeID):
		def, _, err := issueworkflow.ForIssue(ctx, q, moved.WorkspaceID, moved.WorkflowID, moved.ProjectID)
		if err != nil || def == nil {
			return err
		}
		if step, ok := def.Step(moved.Status); !ok || step.Handler.Type != issueworkflow.HandlerAuthor {
			return nil
		}
	default:
		return nil
	}
	return w.setAuthor(ctx, q, moved)
}

// recordOutgoingAuthor keeps the author of an issue that an author step hands
// to a review step (CHE-12408). The agent that holds the issue on the author
// step and makes the move itself is the author; recording it here lets a later
// return to the author step reach it, whether or not a sticky row existed. Only
// that mover is recorded: a run of another agent (a reviewer's comment run)
// that finishes later never replaces the author. The Router is never recorded.
func (w *workflowWrite) recordOutgoingAuthor(ctx context.Context, q *db.Queries, moved db.Issue) error {
	prev := w.prev
	if !w.caller.agent || w.entry.actorType != issueworkflow.HandlerAgent ||
		!prev.AssigneeID.Valid || prev.AssigneeType.String != issueworkflow.HandlerAgent ||
		w.entry.actorID != util.UUIDToString(prev.AssigneeID) {
		return nil
	}
	def, _, err := issueworkflow.ForIssue(ctx, q, moved.WorkspaceID, moved.WorkflowID, moved.ProjectID)
	if err != nil || def == nil {
		return err
	}
	if step, ok := def.Step(prev.Status); !ok || step.Handler.Type != issueworkflow.HandlerAuthor {
		return nil
	}
	if routerAgentSet(ctx, q, moved.WorkspaceID, routerScope(ctx, q, moved.WorkspaceID, moved.WorkflowID, moved.ProjectID))(prev.AssigneeID) {
		return nil
	}
	author := issueworkflow.StepAssignee{Type: issueworkflow.HandlerAgent, ID: prev.AssigneeID}
	return issueworkflow.SetStepAssignee(ctx, q, moved.WorkspaceID, moved.ID, issueworkflow.AuthorStepKey, author, w.entry.actorType, prev.AssigneeID)
}

func (w *workflowWrite) setAuthor(ctx context.Context, q *db.Queries, moved db.Issue) error {
	if moved.AssigneeType.String == issueworkflow.HandlerAgent && routerAgentSet(ctx, q, moved.WorkspaceID, routerScope(ctx, q, moved.WorkspaceID, moved.WorkflowID, moved.ProjectID))(moved.AssigneeID) {
		return nil
	}
	var setBy pgtype.UUID
	if id, err := util.ParseUUID(w.entry.actorID); err == nil {
		setBy = id
	}
	author := issueworkflow.StepAssignee{Type: moved.AssigneeType.String, ID: moved.AssigneeID}
	return issueworkflow.SetStepAssignee(ctx, q, moved.WorkspaceID, moved.ID, issueworkflow.AuthorStepKey, author, w.entry.actorType, setBy)
}

// namedAuthorEligible is the check behind IssueCreateParams.KeepNamedAuthor
// (CHE-12527): an agent the creator named takes an author step unless it is
// retired or is the Router, which never implements (CHE-12075). The gates on
// who may be assigned have already run on the named assignee.
func (h *Handler) namedAuthorEligible(workspaceID pgtype.UUID) func(context.Context, pgtype.Text, pgtype.UUID, string) bool {
	return func(ctx context.Context, assigneeType pgtype.Text, assigneeID pgtype.UUID, workflowScope string) bool {
		if assigneeType.String != issueworkflow.HandlerAgent || !assigneeID.Valid ||
			h.handoffTargetRetired(ctx, h.Queries, workspaceID, assigneeType.String, assigneeID) {
			return false
		}
		return !routerAgentSet(ctx, h.Queries, workspaceID, workflowScope)(assigneeID)
	}
}
