package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/incident"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

// Reroute and retry while a provider incident is open (CHE-10030). The detector (CHE-9892) opens and
// closes the incident issue; this file reacts to it. It adds no retry loop of its own: a queued run
// moves with ReassignQueuedIssueTask, a failed run moves with RerouteFailedIssueRun, and the one retry
// at close is RerunIssue, started only when no native retry, provider hold or run owns the work.

const (
	incidentWaitingKey = "incident_waiting"      // issue IDs already told that their run waits
	incidentRetriedKey = "incident_retried"      // run IDs the close already retried
	incidentReportKey  = "incident_retry_report" // the retry report, kept until the close comment
)

// incidentResponse is the read-only plan for one incident class.
type incidentResponse struct {
	plan incident.ReroutePlan
}

func (r *incidentResponse) counts() (moved, waiting int) {
	if r == nil {
		return 0, 0
	}
	return len(r.plan.Moves), len(r.plan.Waits)
}

// planIncidentResponse reads the failed runs of the class since `since`, the work that sits on the
// agents behind them and the agents that could take it, and plans the reroute. It writes nothing.
func (handler *Handler) planIncidentResponse(ctx context.Context, workspaceID pgtype.UUID, class string, since time.Time) (*incidentResponse, error) {
	rows, err := handler.Queries.ListIncidentFailedRunsSince(ctx, db.ListIncidentFailedRunsSinceParams{
		WorkspaceID: workspaceID, Since: pgtype.Timestamptz{Time: since, Valid: true},
	})
	if err != nil {
		return nil, err
	}
	var runs []incident.FailedRun
	agentSet := map[string]bool{}
	var agentIDs []pgtype.UUID
	for _, row := range rows {
		if incident.Classify(row.Error.String) != class {
			continue
		}
		runs = append(runs, incident.FailedRun{ID: uuidToString(row.ID), IssueID: uuidToString(row.IssueID), AgentID: uuidToString(row.AgentID), At: row.CompletedAt.Time, Error: row.Error.String})
		if id := uuidToString(row.AgentID); !agentSet[id] {
			agentSet[id] = true
			agentIDs = append(agentIDs, row.AgentID)
		}
	}
	if len(runs) == 0 {
		return &incidentResponse{}, nil
	}
	affected := incident.Incident{Class: class, Runs: runs}
	for id := range agentSet {
		affected.Agents = append(affected.Agents, id)
	}
	slices.Sort(affected.Agents)

	agentRows, err := handler.Queries.ListIncidentAgents(ctx, workspaceID)
	if err != nil {
		return nil, err
	}
	workspace, err := handler.Queries.GetWorkspace(ctx, workspaceID)
	if err != nil {
		return nil, err
	}
	values := service.ReviewValuesFromSettings(workspace.Settings)
	byID := map[string]db.ListIncidentAgentsRow{}
	for _, row := range agentRows {
		byID[uuidToString(row.ID)] = row
	}
	var affectedLabs []string
	for _, id := range affected.Agents {
		if row, ok := byID[id]; ok {
			if lab := values.AgentValue(row.Provider, row.Model); lab != "" && !slices.Contains(affectedLabs, lab) {
				affectedLabs = append(affectedLabs, lab)
			}
		}
	}

	candidates := make([]incident.Candidate, 0, len(agentRows))
	for _, row := range agentRows {
		id := uuidToString(row.ID)
		free := int(row.MaxConcurrentTasks) - int(row.BusyRuns)
		c := incident.Candidate{
			ID: id, Lab: values.AgentValue(row.Provider, row.Model), Skills: row.Skills, FreeSlots: free,
			Public: row.PermissionMode == "public_to", OwnerID: uuidToString(row.OwnerID),
		}
		// The readiness read is the one every trigger path uses: archived, runtime, provider hold and breaker.
		if !agentSet[id] && free > 0 && !row.Paused && row.RuntimeStatus == "online" && c.Lab != "" {
			if agent, err := handler.Queries.GetAgent(ctx, row.ID); err == nil {
				verdict, err := service.AgentReadiness(ctx, service.RuntimeLookup{Queries: handler.Queries, Source: "incident_response"}, agent)
				c.Healthy = err == nil && verdict.Ready()
			}
		}
		candidates = append(candidates, c)
	}

	workRows, err := handler.Queries.ListIncidentWork(ctx, db.ListIncidentWorkParams{WorkspaceID: workspaceID, AgentIds: agentIDs})
	if err != nil {
		return nil, err
	}
	var work []incident.Work
	for _, row := range workRows {
		queued := row.TaskStatus == "queued"
		if !queued && (incident.Classify(row.TaskError) != class || row.CompletedAt.Time.Before(since)) {
			continue // a failed run of another class is not this incident's work
		}
		holder := byID[uuidToString(row.AssigneeID)]
		work = append(work, incident.Work{
			IssueID: uuidToString(row.IssueID), AgentID: uuidToString(row.AssigneeID), Role: incident.RoleOfStep(row.Status),
			Skills: holder.Skills, OwnerID: uuidToString(holder.OwnerID), Queued: queued, TaskID: uuidToString(row.TaskID),
		})
	}
	return &incidentResponse{plan: incident.PlanReroute(work, candidates, affected, affectedLabs)}, nil
}

// applyIncidentResponse moves the planned author work, tells each waiting issue once and records both
// on the incident issue. noted holds the issues that were already told.
func (handler *Handler) applyIncidentResponse(ctx context.Context, workspaceID, incidentID pgtype.UUID, class string, resp *incidentResponse, noted []string) error {
	if resp == nil || (len(resp.plan.Moves) == 0 && len(resp.plan.Waits) == 0) {
		return nil
	}
	var moved []incident.Move
	var failures error
	for _, move := range resp.plan.Moves {
		ok, err := handler.applyIncidentMove(ctx, workspaceID, move)
		if err != nil {
			slog.Warn("incident_response: reroute failed", "issue_id", move.IssueID, "to_agent_id", move.To, "error", err)
			failures = errors.Join(failures, fmt.Errorf("reroute %s: %w", move.IssueID, err))
			continue
		}
		if ok {
			moved = append(moved, move)
		}
	}
	var fresh []incident.Wait
	for _, wait := range resp.plan.Waits {
		if !slices.Contains(noted, wait.IssueID) {
			fresh = append(fresh, wait)
		}
	}
	if len(moved) == 0 && len(fresh) == 0 {
		return failures
	}
	for _, wait := range fresh {
		issueID, err := util.ParseUUID(wait.IssueID)
		if err != nil {
			continue
		}
		failures = errors.Join(failures, handler.createIncidentComment(ctx, workspaceID, issueID, incident.WaitNote(class, wait.Reason)))
		noted = append(noted, wait.IssueID)
	}
	failures = errors.Join(failures, handler.createIncidentComment(ctx, workspaceID, incidentID, incident.RerouteBody(moved, fresh, nil)))
	tx, err := handler.TxStarter.Begin(ctx)
	if err != nil {
		return errors.Join(failures, err)
	}
	defer tx.Rollback(ctx)
	if err := writeIssueMetadata(ctx, tx, incidentID, map[string]any{incidentWaitingKey: noted}); err != nil {
		return errors.Join(failures, err)
	}
	return errors.Join(failures, tx.Commit(ctx))
}

// applyIncidentMove reports false, with no error, when another path owns the work by now.
func (handler *Handler) applyIncidentMove(ctx context.Context, workspaceID pgtype.UUID, move incident.Move) (bool, error) {
	issueID, err := util.ParseUUID(move.IssueID)
	if err != nil {
		return false, err
	}
	toAgent, err := util.ParseUUID(move.To)
	if err != nil {
		return false, err
	}
	fromAgent, err := util.ParseUUID(move.AgentID)
	if err != nil {
		return false, err
	}
	issue, err := handler.Queries.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{WorkspaceID: workspaceID, ID: issueID})
	if err != nil {
		return false, err
	}
	var res *service.ReassignQueuedTaskResult
	if move.Queued {
		taskID, err := util.ParseUUID(move.TaskID)
		if err != nil {
			return false, err
		}
		res, err = handler.TaskService.ReassignQueuedIssueTask(ctx, issue, taskID, toAgent, pgtype.UUID{},
			service.TaskCancellationActor{Type: "system", Name: "Incident response"}, nil)
		if incidentMoveSuperseded(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	} else {
		moved, err := handler.TaskService.RerouteFailedIssueRun(ctx, issue, fromAgent, toAgent)
		if incidentMoveSuperseded(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		res = &service.ReassignQueuedTaskResult{AssigneeUpdated: true, PrevIssue: &moved.Prev, UpdatedIssue: &moved.Updated, Task: moved.Task}
	}
	handler.publishAssigneeReassigned(context.WithoutCancel(ctx), uuidToString(workspaceID), "system", "", res)
	return true, nil
}

// incidentMoveSuperseded: the run or the assignee changed between the plan and the move, so the work is
// someone else's now and the next sweep reads it again.
func incidentMoveSuperseded(err error) bool {
	return errors.Is(err, service.ErrTaskNoLongerQueued) ||
		errors.Is(err, service.ErrReassignTargetPendingSlotTaken) ||
		errors.Is(err, service.ErrReassignSameAgent) ||
		errors.Is(err, service.ErrRerouteNotApplicable)
}

// createIncidentComment adds one system comment, without a mention, to an issue.
func (handler *Handler) createIncidentComment(ctx context.Context, workspaceID, issueID pgtype.UUID, body string) error {
	created, err := handler.Queries.CreateComment(ctx, db.CreateCommentParams{
		ID: dbid.NewV7(), IssueID: issueID, WorkspaceID: workspaceID, AuthorType: "system", AuthorID: pgtype.UUID{Valid: true},
		Content: body, Type: "system",
	})
	if err != nil {
		return err
	}
	handler.publishIdleGuardComment(context.WithoutCancel(ctx), workspaceID, issueID, created.Comment())
	return nil
}

// incidentStrings reads a string array from issue metadata.
func incidentStrings(metadata []byte, key string) []string {
	var m map[string]json.RawMessage
	if json.Unmarshal(metadata, &m) != nil {
		return nil
	}
	var out []string
	_ = json.Unmarshal(m[key], &out)
	return out
}

// retryOnIncidentClose starts each failed run of the class again once, through RerunIssue, and returns the
// report for the close comment. A run is retried only when no native retry, hold or run owns its work
// (incident.PlanRetry). The runs are recorded before they start, so a run is never retried twice.
func (handler *Handler) retryOnIncidentClose(ctx context.Context, workspaceID pgtype.UUID, issue db.Issue, class string) (string, error) {
	if meta := incidentStrings(issue.Metadata, incidentReportKey); len(meta) == 1 {
		return meta[0], nil // an earlier close wrote the report and its move to done failed
	}
	since := issue.CreatedAt.Time.Add(-incident.Window)
	rows, err := handler.Queries.ListIncidentFailedRunsSince(ctx, db.ListIncidentFailedRunsSinceParams{
		WorkspaceID: workspaceID, Since: pgtype.Timestamptz{Time: since, Valid: true},
	})
	if err != nil {
		return "", err
	}
	var runIDs []pgtype.UUID
	failedAt := map[string]time.Time{}
	lastByAgent := map[string]time.Time{}
	for _, row := range rows {
		if incident.Classify(row.Error.String) != class {
			continue
		}
		runIDs = append(runIDs, row.ID)
		failedAt[uuidToString(row.ID)] = row.CompletedAt.Time
		if agent := uuidToString(row.AgentID); row.CompletedAt.Time.After(lastByAgent[agent]) {
			lastByAgent[agent] = row.CompletedAt.Time
		}
	}
	if len(runIDs) == 0 {
		return "", nil
	}
	states, err := handler.Queries.ListIncidentRetryState(ctx, db.ListIncidentRetryStateParams{WorkspaceID: workspaceID, RunIds: runIDs})
	if err != nil {
		return "", err
	}
	successes, err := handler.Queries.ListIncidentRecoveredAgents(ctx, db.ListIncidentRecoveredAgentsParams{
		WorkspaceID: workspaceID, Since: pgtype.Timestamptz{Time: since, Valid: true},
	})
	if err != nil {
		return "", err
	}
	recovered := map[string]bool{}
	for _, s := range successes {
		agent := uuidToString(s.AgentID)
		recovered[agent] = s.LastSuccessAt.Time.After(lastByAgent[agent])
	}
	done := incidentStrings(issue.Metadata, incidentRetriedKey)
	work := make([]incident.FailedWork, 0, len(states))
	for _, s := range states {
		id := uuidToString(s.RunID)
		work = append(work, incident.FailedWork{
			RunID: id, IssueID: uuidToString(s.IssueID), AgentID: uuidToString(s.AgentID), FailedAt: failedAt[id],
			IssueOpen: s.IssueOpen, StillAssigned: s.StillAssigned, Latest: s.IsLatest,
			// The failed run itself is not busy: only a run that came after it is.
			Busy: s.Busy, Retried: slices.Contains(done, id),
		})
	}
	slices.SortFunc(work, func(a, b incident.FailedWork) int { return a.FailedAt.Compare(b.FailedAt) })
	plan := incident.PlanRetry(class, work, recovered)

	retried := slices.Clone(done)
	for _, r := range plan.Retry {
		retried = append(retried, r.RunID)
	}
	tx, err := handler.TxStarter.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	if err := writeIssueMetadata(ctx, tx, issue.ID, map[string]any{incidentRetriedKey: retried}); err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	var failed []string
	for _, r := range plan.Retry {
		issueID, _ := util.ParseUUID(r.IssueID)
		runID, _ := util.ParseUUID(r.RunID)
		if _, err := handler.TaskService.RerunIssue(ctx, issueID, runID, pgtype.UUID{}, pgtype.UUID{}, false, nil); err != nil {
			slog.Warn("incident_response: retry failed", "issue_id", r.IssueID, "run_id", r.RunID, "error", err)
			failed = append(failed, fmt.Sprintf("%s run %s: %v", r.IssueID, r.RunID, err))
		}
	}
	report := incident.RetryReport(plan, failed)
	tx, err = handler.TxStarter.Begin(ctx)
	if err != nil {
		return report, nil
	}
	defer tx.Rollback(ctx)
	if err := writeIssueMetadata(ctx, tx, issue.ID, map[string]any{incidentReportKey: []string{report}}); err == nil {
		_ = tx.Commit(ctx)
	}
	return report, nil
}
