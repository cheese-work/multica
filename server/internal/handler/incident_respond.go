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
	incidentWaitingKey = "incident_waiting"       // issue IDs already told that their run waits
	incidentRetriedKey = "incident_retried"       // run IDs whose close retry has a final outcome
	incidentOutcomeKey = "incident_retry_outcome" // JSON string of incident.RetryOutcome, kept until the close comment
	incidentMovedKey   = "incident_moved"         // number of issues moved so far, written after each committed move
	incidentDMDueKey   = "incident_dm_due"        // the one DM has not been composed and sent yet
	// incidentRetryPatience is how long a close retry may wait for the shared admission to stop pacing it.
	incidentRetryPatience = 6 * time.Hour
)

// incidentResponse is the read-only plan for one incident class, then what the moves committed.
type incidentResponse struct {
	// affected is the detector's view of the class: the failed runs, issues and agents the plan was made for.
	affected incident.Incident
	plan     incident.ReroutePlan
	// moved are the moves that committed. failed holds the moves that errored: their work stays where it was.
	moved  []incident.Move
	failed []string
}

// staying counts the issues that stay put: planned waits and moves that failed.
func (r *incidentResponse) staying() int { return len(r.plan.Waits) + len(r.failed) }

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
		return &incidentResponse{affected: incident.Incident{Class: class}}, nil
	}
	affected := incident.Incident{Class: class, Runs: runs}
	issueSeen := map[string]bool{}
	for _, r := range runs {
		if !issueSeen[r.IssueID] {
			issueSeen[r.IssueID] = true
			affected.Issues = append(affected.Issues, r.IssueID)
		}
	}
	slices.Sort(affected.Issues)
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
	return &incidentResponse{affected: affected, plan: incident.PlanReroute(work, candidates, affected, affectedLabs)}, nil
}

// executeIncidentMoves performs the planned moves and keeps what committed in resp. A move that lost a race
// (another path owns the work now) is neither moved nor failed. The one DM and the incident comment report
// these outcomes, not the plan.
func (handler *Handler) executeIncidentMoves(ctx context.Context, workspaceID, incidentID pgtype.UUID, resp *incidentResponse) error {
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
			// Kept on the incident right away: the DM states committed moves, and a later sweep must still know them.
			failures = errors.Join(failures, handler.countIncidentMove(ctx, incidentID))
		}
	}
	return failures
}

// countIncidentMove adds one committed move to the incident issue's counter, as a number (primitive metadata).
func (handler *Handler) countIncidentMove(ctx context.Context, incidentID pgtype.UUID) error {
	tx, err := handler.TxStarter.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `UPDATE issue SET metadata = metadata || jsonb_build_object($2::text, COALESCE((metadata ->> $2::text)::int, 0) + 1) WHERE id = $1`, incidentID, incidentMovedKey); err != nil {
		return err
	}
	return tx.Commit(ctx)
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

// incidentScalar reads a string value from issue metadata, which holds primitive values only.
func incidentScalar(metadata []byte, key string) string {
	var m map[string]any
	if json.Unmarshal(metadata, &m) != nil {
		return ""
	}
	v, _ := m[key].(string)
	return v
}

// incidentNumber reads a number value from issue metadata.
func incidentNumber(metadata []byte, key string) int {
	var m map[string]any
	if json.Unmarshal(metadata, &m) != nil {
		return 0
	}
	v, _ := m[key].(float64)
	return int(v)
}

// incidentList reads a comma-separated list of IDs from issue metadata.
func incidentList(metadata []byte, key string) []string {
	raw := incidentScalar(metadata, key)
	if raw == "" {
		return nil
	}
	return strings.Split(raw, ",")
}

func incidentJoin(items []string) string { return strings.Join(items, ",") }

// retryOnIncidentClose starts each failed run of the class once more, through the native retry path with the
// incident options (RetryFailedRunForIncident), and returns the report for the close comment. A run is retried
// only after a verified recovery on the provider and model recorded on the run, and only while nothing else owns its
// work (incident.PlanRetry). The service rechecks that state under the parent lock and yields to a native retry.
//
// A run the shared admission only paces is left pending: done is false, the incident stays open, and a later
// sweep asks again. Final outcomes are saved on the incident as they are reached, so a retried close neither
// repeats a run nor loses the report.
func (handler *Handler) retryOnIncidentClose(ctx context.Context, workspaceID pgtype.UUID, issue db.Issue, class string) (report string, done bool, err error) {
	var prior incident.RetryOutcome
	if raw := incidentScalar(issue.Metadata, incidentOutcomeKey); raw != "" {
		_ = json.Unmarshal([]byte(raw), &prior)
	}
	if prior.Done {
		return incident.RetryReport(prior), true, nil
	}
	since := issue.CreatedAt.Time.Add(-incident.Window)
	rows, err := handler.Queries.ListIncidentFailedRunsSince(ctx, db.ListIncidentFailedRunsSinceParams{
		WorkspaceID: workspaceID, Since: pgtype.Timestamptz{Time: since, Valid: true},
	})
	if err != nil {
		return "", false, err
	}
	var runIDs []pgtype.UUID
	keyOf := map[string]string{}
	failedAt := map[string]time.Time{}
	lastFailure := map[string]time.Time{}
	var newest time.Time
	for _, row := range rows {
		if incident.Classify(row.Error.String) != class {
			continue
		}
		id := uuidToString(row.ID)
		key := incident.RecoveryKey(class, uuidToString(row.AgentID), row.Provider, row.Model)
		runIDs = append(runIDs, row.ID)
		keyOf[id], failedAt[id] = key, row.CompletedAt.Time
		if row.CompletedAt.Time.After(lastFailure[key]) {
			lastFailure[key] = row.CompletedAt.Time
		}
		if row.CompletedAt.Time.After(newest) {
			newest = row.CompletedAt.Time
		}
	}
	if len(runIDs) == 0 {
		return "", true, nil
	}
	states, err := handler.Queries.ListIncidentRetryState(ctx, db.ListIncidentRetryStateParams{WorkspaceID: workspaceID, RunIds: runIDs})
	if err != nil {
		return "", false, err
	}
	successes, err := handler.Queries.ListIncidentSuccesses(ctx, db.ListIncidentSuccessesParams{
		WorkspaceID: workspaceID, Since: pgtype.Timestamptz{Time: since, Valid: true},
	})
	if err != nil {
		return "", false, err
	}
	// A success is evidence on both key forms: the provider and model, and the same with its agent.
	successAt := map[string]time.Time{}
	for _, s := range successes {
		agent := uuidToString(s.AgentID)
		for _, form := range []string{"", incident.ClassQuota} {
			if key := incident.RecoveryKey(form, agent, s.Provider, s.Model); s.LastSuccessAt.Time.After(successAt[key]) {
				successAt[key] = s.LastSuccessAt.Time
			}
		}
	}
	recovered := map[string]bool{}
	for key, failed := range lastFailure {
		recovered[key] = key != "" && successAt[key].After(failed)
	}
	finals := incidentList(issue.Metadata, incidentRetriedKey)
	work := make([]incident.FailedWork, 0, len(states))
	for _, s := range states {
		id := uuidToString(s.RunID)
		work = append(work, incident.FailedWork{
			RunID: id, IssueID: uuidToString(s.IssueID), AgentID: uuidToString(s.AgentID), RecoveryKey: keyOf[id],
			FailedAt: failedAt[id], IssueOpen: s.IssueOpen, StillAssigned: s.StillAssigned, Latest: s.IsLatest,
			Busy: s.Busy, Retried: slices.Contains(finals, id),
		})
	}
	slices.SortFunc(work, func(a, b incident.FailedWork) int { return a.FailedAt.Compare(b.FailedAt) })
	plan := incident.PlanRetry(work, recovered)

	out := incident.RetryOutcome{}
	for _, sk := range plan.Skip {
		if sk.Reason != incident.SkipRetried { // those already have their outcome in prior
			out.Skipped = append(out.Skipped, sk)
		}
	}
	var paced []incident.FailedWork
	for _, r := range plan.Retry {
		runID, perr := util.ParseUUID(r.RunID)
		if perr != nil {
			out.Failed = append(out.Failed, fmt.Sprintf("%s run %s: %v", r.IssueID, r.RunID, perr))
			finals = append(finals, r.RunID)
			continue
		}
		_, result, detail, rerr := handler.TaskService.RetryFailedRunForIncident(ctx, runID)
		switch {
		case rerr != nil:
			slog.Warn("incident_response: retry failed", "issue_id", r.IssueID, "run_id", r.RunID, "error", rerr)
			out.Failed = append(out.Failed, fmt.Sprintf("%s run %s: %v", r.IssueID, r.RunID, rerr))
		case result == service.IncidentRetryStarted:
			out.Started = append(out.Started, r)
		case result == service.IncidentRetryYielded:
			out.Yielded = append(out.Yielded, r)
		case result == service.IncidentRetryRefused:
			out.Failed = append(out.Failed, fmt.Sprintf("%s run %s: the shared recovery admission refused it (%s)", r.IssueID, r.RunID, detail))
		default: // paced: nothing was decided
			paced = append(paced, r)
			continue
		}
		finals = append(finals, r.RunID)
	}
	if len(paced) > 0 && time.Since(newest) > incidentRetryPatience {
		for _, r := range paced {
			out.Failed = append(out.Failed, fmt.Sprintf("%s run %s: the shared recovery admission still paced it after %d hours", r.IssueID, r.RunID, int(incidentRetryPatience.Hours())))
			finals = append(finals, r.RunID)
		}
		paced = nil
	}
	out.Done = len(paced) == 0
	merged := prior.Merge(out)
	raw, merr := json.Marshal(merged)
	if merr != nil {
		return "", false, merr
	}
	// Saved before the close moves the issue, so a failed move keeps the committed outcomes.
	if err := handler.writeIncidentMetadata(ctx, issue.ID, map[string]any{incidentRetriedKey: incidentJoin(finals), incidentOutcomeKey: string(raw)}); err != nil {
		return "", false, err
	}
	if len(paced) > 0 {
		slog.Info("incident_response: close retry paced, the incident stays open", "issue_id", uuidToString(issue.ID), "paced", len(paced))
	}
	return incident.RetryReport(merged), merged.Done, nil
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
