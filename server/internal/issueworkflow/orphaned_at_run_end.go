package issueworkflow

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/issuestatus"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

const OrphanedAtRunEndPilotProject = "Multica Sync"

// OrphanedAtRunEndFacts are the read-only facts used to scope the shadow hook.
type OrphanedAtRunEndFacts struct {
	ProjectName      string
	ProjectStatus    string
	ProjectArchived  bool
	StepHandler      string
	IssueStatus      string
	TerminalStatus   bool
	TaskStatus       string
	RetryPending     bool
	HasActiveRun     bool
	HasEnabledWakeup bool
	HasOpenDecision  bool
}

// OrphanedAtRunEndEligible reports whether terminal task telemetry qualifies
// for the pilot's log-only orphan observation.
func OrphanedAtRunEndEligible(f OrphanedAtRunEndFacts) bool {
	return orphanedAtRunEndEligibleFor(f, OrphanedAtRunEndPilotProject)
}

func orphanedAtRunEndEligibleFor(f OrphanedAtRunEndFacts, projectName string) bool {
	activeProject := f.ProjectStatus == "planned" || f.ProjectStatus == "in_progress"
	return projectName != "" && f.ProjectName == projectName && activeProject && !f.ProjectArchived &&
		(f.StepHandler == HandlerAgent || f.StepHandler == HandlerSquad || f.StepHandler == HandlerAuthor || f.StepHandler == HandlerReviewer || f.StepHandler == HandlerSameAs) &&
		f.IssueStatus != "in_review" && f.IssueStatus != "need_decision" && !f.TerminalStatus &&
		(f.TaskStatus == "completed" || f.TaskStatus == "failed") && !f.RetryPending &&
		!f.HasActiveRun && !f.HasEnabledWakeup && !f.HasOpenDecision
}

// RegisterOrphanedAtRunEndListener subscribes a bounded, log-only observer to
// terminal task events. MULTICA_ORPHANED_AT_RUN_END_PROJECT_NAME scopes the
// pilot to a configured project name and defaults to Multica Sync.
func RegisterOrphanedAtRunEndListener(bus *events.Bus, queries *db.Queries) {
	projectName := strings.TrimSpace(os.Getenv("MULTICA_ORPHANED_AT_RUN_END_PROJECT_NAME"))
	if projectName == "" {
		projectName = OrphanedAtRunEndPilotProject
	}
	for _, eventType := range []string{protocol.EventTaskCompleted, protocol.EventTaskFailed} {
		bus.Subscribe(eventType, func(e events.Event) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			ObserveOrphanedAtRunEnd(ctx, queries, projectName, e)
		})
	}
}

// ObserveOrphanedAtRunEnd reads eligibility facts and emits one structured
// log entry. It does not write issue, task, wakeup, decision, or run state.
func ObserveOrphanedAtRunEnd(ctx context.Context, queries *db.Queries, projectName string, e events.Event) {
	if e.Type != protocol.EventTaskCompleted && e.Type != protocol.EventTaskFailed {
		return
	}
	payload, ok := e.Payload.(map[string]any)
	if !ok {
		return
	}
	taskID, _ := payload["task_id"].(string)
	issueID, _ := payload["issue_id"].(string)
	taskStatus, _ := payload["status"].(string)
	retryPending, _ := payload["retry_pending"].(bool)
	if taskID == "" || issueID == "" || e.WorkspaceID == "" {
		return
	}
	taskUUID, err := util.ParseUUID(taskID)
	if err != nil {
		return
	}
	issueUUID, err := util.ParseUUID(issueID)
	if err != nil {
		return
	}
	workspaceUUID, err := util.ParseUUID(e.WorkspaceID)
	if err != nil {
		return
	}
	task, err := queries.GetAgentTask(ctx, taskUUID)
	if err != nil {
		slog.Warn("orphaned_at_run_end observation skipped", "task_id", taskID, "error", err)
		return
	}
	if task.Status != taskStatus || (e.Type == protocol.EventTaskCompleted && taskStatus != "completed") || (e.Type == protocol.EventTaskFailed && taskStatus != "failed") {
		return
	}
	if !task.IssueID.Valid || task.IssueID != issueUUID {
		return
	}
	issue, err := queries.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{ID: issueUUID, WorkspaceID: workspaceUUID})
	if err != nil {
		slog.Warn("orphaned_at_run_end observation skipped", "issue_id", issueID, "task_id", taskID, "error", err)
		return
	}
	def, project, err := ForIssue(ctx, queries, issue.WorkspaceID, issue.WorkflowID, issue.ProjectID)
	if err != nil {
		slog.Warn("orphaned_at_run_end observation skipped", "issue_id", issueID, "task_id", taskID, "error", err)
		return
	}
	if def == nil {
		return
	}
	facts := OrphanedAtRunEndFacts{
		ProjectName: project.Title, ProjectStatus: project.Status,
		ProjectArchived: project.ArchivedAt.Valid, IssueStatus: issue.Status,
		TaskStatus: taskStatus, RetryPending: retryPending,
	}
	terminalStatusKeys, err := queries.ListIssueStatusKeysByCategories(ctx, db.ListIssueStatusKeysByCategoriesParams{
		WorkspaceID: issue.WorkspaceID,
		Categories:  []string{issuestatus.CategoryDone, issuestatus.CategoryClosed},
	})
	if err != nil {
		slog.Warn("orphaned_at_run_end observation skipped", "issue_id", issueID, "task_id", taskID, "error", err)
		return
	}
	for _, key := range terminalStatusKeys {
		if issue.Status == key {
			facts.TerminalStatus = true
			break
		}
	}
	for _, step := range def.Steps {
		if step.StatusKey == issue.Status {
			facts.StepHandler = step.Handler.Type
			break
		}
	}
	facts.HasActiveRun, err = queries.HasActiveTaskForIssue(ctx, issueUUID)
	if err != nil {
		slog.Warn("orphaned_at_run_end observation skipped", "issue_id", issueID, "task_id", taskID, "error", err)
		return
	}
	facts.HasEnabledWakeup, err = queries.HasEnabledActiveWakeupForIssue(ctx, db.HasEnabledActiveWakeupForIssueParams{WorkspaceID: issue.WorkspaceID, IssueID: issueUUID})
	if err != nil {
		slog.Warn("orphaned_at_run_end observation skipped", "issue_id", issueID, "task_id", taskID, "error", err)
		return
	}
	facts.HasOpenDecision, err = queries.HasOpenDecisionRequestCoveringIssue(ctx, db.HasOpenDecisionRequestCoveringIssueParams{WorkspaceID: issue.WorkspaceID, IssueID: issueUUID})
	if err != nil {
		slog.Warn("orphaned_at_run_end observation skipped", "issue_id", issueID, "task_id", taskID, "error", err)
		return
	}
	if orphanedAtRunEndEligibleFor(facts, projectName) {
		slog.Info("orphaned_at_run_end", "event", "orphaned_at_run_end", "issue_id", issueID, "status", issue.Status, "task_id", taskID, "task_status", taskStatus)
	}
}
