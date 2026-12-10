package service

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

type qoderIssueChange struct {
	issue    db.Issue
	previous string
	activity wakeupActivity
}

// syncQoderIssue runs inside the task transition transaction. Only a status
// this run took ownership of can advance to review. A revision mismatch also
// protects edits away and back, reassignment, and concurrent human decisions.
func syncQoderIssue(ctx context.Context, q *db.Queries, task db.AgentTaskQueue, completing bool) (*qoderIssueChange, error) {
	if !task.IssueID.Valid || !task.RuntimeID.Valid {
		return nil, nil
	}
	issue, err := q.LockQoderTaskIssue(ctx, task.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	target := "in_progress"
	if completing {
		var marker struct {
			Revision int64 `json:"qoder_issue_revision"`
		}
		if err := json.Unmarshal(task.Context, &marker); err != nil {
			return nil, nil
		}
		if marker.Revision == 0 || marker.Revision != issue.Revision || issue.Status != "in_progress" {
			return nil, nil
		}
		target = "in_review"
	} else {
		// Clear any caller-provided marker before deciding whether to own this run.
		if err := q.SetQoderIssueRevision(ctx, db.SetQoderIssueRevisionParams{TaskID: task.ID, Revision: 0}); err != nil {
			return nil, err
		}
		// Custom workflow columns, triage, review and terminal issues stay untouched.
		if issue.TriageState.Valid || (issue.Status != "todo" && issue.Status != "backlog") {
			return nil, nil
		}
	}
	// Both targets are optional workflow columns: a status outside the issue's
	// effective workflow would move it off its board. Leave it unchanged then.
	inWorkflow, err := workflowHasStatus(ctx, q, issue, target)
	if err != nil || !inWorkflow {
		return nil, err
	}
	updated, err := q.UpdateIssueStatus(ctx, db.UpdateIssueStatusParams{
		ID: issue.ID, WorkspaceID: issue.WorkspaceID, Status: target, SourceTaskID: task.ID,
	})
	if err != nil {
		return nil, err
	}
	if !completing {
		if err := q.SetQoderIssueRevision(ctx, db.SetQoderIssueRevisionParams{TaskID: task.ID, Revision: updated.Revision}); err != nil {
			return nil, err
		}
	}
	by := StatusCauseActor{Type: "agent", ID: util.UUIDToString(task.AgentID)}
	trigger := BackgroundStatusTrigger(StatusCauseQoder, by, map[string]string{"run_id": util.UUIDToString(task.ID)})
	activity, err := RecordStatusChange(ctx, q, updated, issue.Status, target, trigger, nil)
	if err != nil {
		return nil, err
	}
	details := activity.Details
	return &qoderIssueChange{issue: updated, previous: issue.Status, activity: wakeupActivity{row: activity, actorType: "agent", actorID: util.UUIDToString(task.AgentID), details: details}}, nil
}

// workflowHasStatus reports whether status is a column of the workflow the
// issue follows: its own override, else its project's. Default and issues with
// no workflow accept any status, as the manual status writes do.
func workflowHasStatus(ctx context.Context, q *db.Queries, issue db.Issue, status string) (bool, error) {
	def, _, err := issueworkflow.ForIssue(ctx, q, issue.WorkspaceID, issue.WorkflowID, issue.ProjectID)
	if errors.Is(err, issueworkflow.ErrOverrideMissing) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return def == nil || def.IsDefault || def.Has(status), nil
}

func (s *TaskService) publishQoderIssueChange(ctx context.Context, change *qoderIssueChange) {
	if change == nil || s.Bus == nil {
		return
	}
	s.broadcastIssueUpdatedWith(ctx, change.issue, change.previous, map[string]any{"activity_id": util.UUIDToString(change.activity.row.ID)})
	(&IssueWakeupService{Tasks: s}).publishWakeupActivities(change.activity)
	if change.previous == "in_progress" {
		if _, err := s.ReleaseWIPHeld(ctx, change.issue.WorkspaceID); err != nil {
			slog.Warn("release wip held after qoder change failed", "error", err)
		}
	}
}
