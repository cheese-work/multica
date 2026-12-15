package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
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

// incidentResponse is the read-only plan for one incident class, then what the moves committed.
type incidentResponse struct {
	plan incident.ReroutePlan
	// moved are the moves that committed. failed holds the moves that errored: their work stays where it was.
	moved  []incident.Move
	failed []string
}

// counts reports committed outcomes: issues that moved, and issues that stay put (waits and failed moves).
func (r *incidentResponse) counts() (moved, waiting int) {
	if r == nil {
		return 0, 0
	}
	return len(r.moved), len(r.plan.Waits) + len(r.failed)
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
			IssueID: uuidToString(row.IssueID), AgentID: uuidToString(row.AssigneeID), Role: incident.RoleOfStep(row.Status), Status: row.Status,
			Skills: holder.Skills, OwnerID: uuidToString(holder.OwnerID), Queued: queued, TaskID: uuidToString(row.TaskID),
		})
	}
	return &incidentResponse{plan: incident.PlanReroute(work, candidates, affected, affectedLabs)}, nil
}

// executeIncidentMoves performs the planned moves and keeps what committed in resp. A move that lost a race
// (another path owns the work now) is neither moved nor failed. The one DM and the incident comment report
// these outcomes, not the plan.
func (handler *Handler) executeIncidentMoves(ctx context.Context, workspaceID pgtype.UUID, resp *incidentResponse) error {
	if resp == nil {
		return nil
	}
	var failures error
	for _, move := range resp.plan.Moves {
		ok, err := handler.applyIncidentMove(ctx, workspaceID, move)
		if err != nil {
			slog.Warn("incident_response: reroute failed", "issue_id", move.IssueID, "to_agent_id", move.To, "error", err)
			resp.failed = append(resp.failed, fmt.Sprintf("%s: not moved (%v)", move.IssueID, err))
			failures = errors.Join(failures, fmt.Errorf("reroute %s: %w", move.IssueID, err))
			continue
		}
		if ok {
			resp.moved = append(resp.moved, move)
		}
	}
	return failures
}

// recordIncidentResponse tells each newly waiting issue once and writes what committed on the incident issue.
// noted holds the issues that were already told.
func (handler *Handler) recordIncidentResponse(ctx context.Context, workspaceID, incidentID pgtype.UUID, class string, resp *incidentResponse, noted []string) error {
	if resp == nil {
		return nil
	}
	var fresh []incident.Wait
	for _, wait := range resp.plan.Waits {
		if !slices.Contains(noted, wait.IssueID) {
			fresh = append(fresh, wait)
		}
	}
	if len(resp.moved) == 0 && len(fresh) == 0 {
		return nil
	}
	var failures error
	for _, wait := range fresh {
		issueID, err := util.ParseUUID(wait.IssueID)
		if err != nil {
			continue
		}
		failures = errors.Join(failures, handler.createIncidentComment(ctx, workspaceID, issueID, incident.WaitNote(class, wait.Reason)))
		noted = append(noted, wait.IssueID)
	}
	failures = errors.Join(failures, handler.createIncidentComment(ctx, workspaceID, incidentID, incident.RerouteBody(resp.moved, fresh, resp.failed)))
	tx, err := handler.TxStarter.Begin(ctx)
	if err != nil {
		return errors.Join(failures, err)
	}
	defer tx.Rollback(ctx)
	// issue.metadata holds primitive values only, so the list of told issues is one comma-separated string.
	if err := writeIssueMetadata(ctx, tx, incidentID, map[string]any{incidentWaitingKey: incidentJoin(noted)}); err != nil {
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
		res, err = handler.TaskService.ReassignQueuedIssueTaskAtStep(ctx, issue, taskID, toAgent,
			service.TaskCancellationActor{Type: "system", Name: "Incident response"}, move.Status)
		if incidentMoveSuperseded(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	} else {
		runID, err := util.ParseUUID(move.TaskID)
		if err != nil {
			return false, err
		}
		moved, err := handler.TaskService.RerouteFailedIssueRun(ctx, issue, fromAgent, toAgent, runID, move.Status)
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

// incidentList reads a comma-separated list from issue metadata, which holds primitive values only.
func incidentList(metadata []byte, key string) []string {
	var m map[string]any
	if json.Unmarshal(metadata, &m) != nil {
		return nil
	}
	raw, _ := m[key].(string)
	if raw == "" {
		return nil
	}
	return strings.Split(raw, ",")
}

func incidentJoin(items []string) string { return strings.Join(items, ",") }

// incidentReportMax bounds the stored retry report; the full report is posted in the closing comment.
const incidentReportMax = 4000

// retryOnIncidentClose starts each failed run of the class once more, through the native retry path with the
// incident options (RetryFailedRunForIncident), and returns the report for the close comment. A run is retried
// only after a verified recovery of its lane and only while nothing else owns its work (incident.PlanRetry).
// The service rechecks that state under the parent lock and yields to a native retry. The runs are recorded
// before they start, so a run is never retried twice. The report states what committed.
func (handler *Handler) retryOnIncidentClose(ctx context.Context, workspaceID pgtype.UUID, issue db.Issue, class string) (string, error) {
	if report := incidentList(issue.Metadata, incidentReportKey); len(report) == 1 {
		return report[0], nil // an earlier close wrote the report and its move to done failed
	}
	since := issue.CreatedAt.Time.Add(-incident.Window)
	rows, err := handler.Queries.ListIncidentFailedRunsSince(ctx, db.ListIncidentFailedRunsSinceParams{
		WorkspaceID: workspaceID, Since: pgtype.Timestamptz{Time: since, Valid: true},
	})
	if err != nil {
		return "", err
	}
	agents, err := handler.Queries.ListIncidentAgents(ctx, workspaceID)
	if err != nil {
		return "", err
	}
	laneOf := map[string]string{}
	for _, a := range agents {
		laneOf[uuidToString(a.ID)] = a.Provider + "|" + a.Model
	}
	var runIDs []pgtype.UUID
	failedAt := map[string]time.Time{}
	lastByLane := map[string]time.Time{}
	for _, row := range rows {
		if incident.Classify(row.Error.String) != class {
			continue
		}
		runIDs = append(runIDs, row.ID)
		failedAt[uuidToString(row.ID)] = row.CompletedAt.Time
		if lane := laneOf[uuidToString(row.AgentID)]; row.CompletedAt.Time.After(lastByLane[lane]) {
			lastByLane[lane] = row.CompletedAt.Time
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
	// A lane has recovered when any agent on it finished a model run after the lane's last failure of the class.
	recovered := map[string]bool{}
	for _, s := range successes {
		if lane := laneOf[uuidToString(s.AgentID)]; s.LastSuccessAt.Time.After(lastByLane[lane]) {
			recovered[lane] = true
		}
	}
	done := incidentList(issue.Metadata, incidentRetriedKey)
	work := make([]incident.FailedWork, 0, len(states))
	for _, s := range states {
		id := uuidToString(s.RunID)
		work = append(work, incident.FailedWork{
			RunID: id, IssueID: uuidToString(s.IssueID), AgentID: uuidToString(s.AgentID), Lane: laneOf[uuidToString(s.AgentID)],
			FailedAt: failedAt[id], IssueOpen: s.IssueOpen, StillAssigned: s.StillAssigned, Latest: s.IsLatest,
			Busy: s.Busy, Retried: slices.Contains(done, id),
		})
	}
	slices.SortFunc(work, func(a, b incident.FailedWork) int { return a.FailedAt.Compare(b.FailedAt) })
	plan := incident.PlanRetry(work, recovered)

	retried := slices.Clone(done)
	for _, r := range plan.Retry {
		retried = append(retried, r.RunID)
	}
	if err := handler.writeIncidentMetadata(ctx, issue.ID, map[string]any{incidentRetriedKey: incidentJoin(retried)}); err != nil {
		return "", err
	}
	out := incident.RetryOutcome{Skipped: plan.Skip}
	for _, r := range plan.Retry {
		runID, err := util.ParseUUID(r.RunID)
		if err != nil {
			out.Failed = append(out.Failed, fmt.Sprintf("%s run %s: %v", r.IssueID, r.RunID, err))
			continue
		}
		child, err := handler.TaskService.RetryFailedRunForIncident(ctx, runID)
		switch {
		case err != nil:
			slog.Warn("incident_response: retry failed", "issue_id", r.IssueID, "run_id", r.RunID, "error", err)
			out.Failed = append(out.Failed, fmt.Sprintf("%s run %s: %v", r.IssueID, r.RunID, err))
		case child == nil:
			out.Yielded = append(out.Yielded, r)
		default:
			out.Started = append(out.Started, r)
		}
	}
	report := incident.RetryReport(out)
	stored := report
	if len(stored) > incidentReportMax {
		stored = stored[:incidentReportMax]
	}
	// A failed write of the report is not fatal: the runs are recorded, and the close comment still carries it.
	if err := handler.writeIncidentMetadata(ctx, issue.ID, map[string]any{incidentReportKey: stored}); err != nil {
		slog.Warn("incident_response: retry report not stored", "issue_id", uuidToString(issue.ID), "error", err)
	}
	return report, nil
}

// writeIncidentMetadata merges primitive values into the incident issue's metadata in one transaction.
func (handler *Handler) writeIncidentMetadata(ctx context.Context, issueID pgtype.UUID, values map[string]any) error {
	tx, err := handler.TxStarter.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := writeIssueMetadata(ctx, tx, issueID, values); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
