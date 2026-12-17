package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/issuestatus"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// PR merge automation (MUL-7429, MUL-7726).
//
// The whole rule, as users see it:
//
//   - A PR whose title or branch name carries an issue identifier is linked to
//     that issue, and so is one whose title or body puts it after a closing
//     keyword ("Closes MUL-1"). A member can also link or remove a PR by hand.
//     GitHub body references ("Refs" / "Part of") remain visible but are not
//     delivery links. A title, branch, or closing keyword takes precedence.
//   - The workspace picks what a merge does: move the issue to one status (Done
//     by default, or any started or done status, custom ones included) or leave
//     it alone. When every delivery PR linked to an issue is merged, the issue moves to
//     that status, unless someone turned the automation off for that one issue.
//
// The decision is evaluated only when a PR event touches the issue: a linked PR
// merges, a PR is linked, or a link is removed. Changing a setting, reopening an
// issue, or accepting it from Triage is not a PR event, so it never moves an
// issue by itself. That is what keeps a reopened issue open until new work
// lands, without any hidden per-issue switch.

// Decision states, shared with the issue page (see prAutoCompleteResponse).
// The names predate the configurable target and stay for installed clients.
const (
	prAutoCompleteNone              = "none"               // no linked PR
	prAutoCompleteWorkspaceDisabled = "workspace_disabled" // workspace leaves status alone
	prAutoCompleteIssueDisabled     = "issue_disabled"     // turned off for this issue
	prAutoCompleteTerminal          = "terminal"           // already done / cancelled
	prAutoCompleteTriage            = "triage"             // not accepted yet
	prAutoCompleteNotInWorkflow     = "not_in_workflow"    // project workflow does not list the target
	prAutoCompleteAtTarget          = "at_target"          // already in the target status
	prAutoCompleteWaiting           = "waiting"            // some PRs still open / draft
	prAutoCompleteNotMerged         = "not_merged"         // some PRs closed without merging
	prAutoCompleteAllMerged         = "all_merged"         // every linked PR merged
)

// Workspace settings keys. pr_auto_complete_enabled is the switch desktop
// clients before MUL-7726 still show and write; prMergeStatusFromSettings
// reads it when pr_merge_status is absent, and reconcilePRMergeSettings keeps
// the two in step on every write.
const (
	prMergeStatusKey        = "pr_merge_status"
	prAutoCompleteLegacyKey = "pr_auto_complete_enabled"
	// prMergeStatusNone is the value that leaves an issue's status alone.
	prMergeStatusNone = "none"
)

type prAutoCompleteDecision struct {
	State string
	// Target is the status a merge moves the issue to, or "" when the
	// workspace leaves status alone (or its choice no longer resolves).
	Target string
	// PRs the state is about: still open for waiting, closed-unmerged for
	// not_merged, every linked PR for all_merged (the merged ones under
	// include_child_prs).
	PRs []db.ListIssueLinkedPullRequestStatesRow
	// IssueDisabled is reported independently of State so the issue menu can
	// show the right toggle label even when another state wins.
	IssueDisabled bool
	// IncludeChildPRs is the issue's workflow flag: the PRs are the issue's and
	// its children's, and the children's own status is not checked (CHE-5242).
	IncludeChildPRs bool
	// BlockedReason and BlockedMessage say why an all_merged decision has not
	// moved the issue, when a recorded failure or an open child explains it.
	// Both are empty when nothing is known to block the move (CHE-12800).
	BlockedReason  string
	BlockedMessage string
}

// Reasons an all_merged decision has not moved the issue.
const (
	// prAutoCompleteBlockedFailed: the last attempt to move the issue failed
	// and the owed decision still waits for a retry; the message is its error.
	prAutoCompleteBlockedFailed = "transition_failed"
	// prAutoCompleteBlockedChildren: a child issue is not done or cancelled, and
	// the workflow does not count child PRs, so the merge waits for the child.
	prAutoCompleteBlockedChildren = "open_children"
	// prAutoCompleteBlockedOutcome: the target step's outcome_measured gate
	// refuses a system move until the outcome evidence is recorded. The merge
	// owes no retry: the reason clears when the evidence is there.
	prAutoCompleteBlockedOutcome = "outcome_evidence_missing"
)

// prMergeBlock names why every-PR-merged has not moved an issue. A recorded
// failure wins over open children because it is what the last attempt hit; an
// open child comes before the outcome gate because the move is not tried until
// the children close.
func prMergeBlock(target, failure string, openChildren int, outcomeRefusal string) (reason, message string) {
	switch {
	case failure != "":
		return prAutoCompleteBlockedFailed, fmt.Sprintf("Every linked PR is merged, but moving the issue to %q failed and will be retried: %s", target, failure)
	case openChildren > 0:
		return prAutoCompleteBlockedChildren, fmt.Sprintf("Every linked PR is merged, but %d child issue(s) are not done or cancelled, so the issue stays until they close.", openChildren)
	case outcomeRefusal != "":
		return prAutoCompleteBlockedOutcome, fmt.Sprintf("Every linked PR is merged, but the %q step needs outcome evidence first, so the issue stays: %s", target, outcomeRefusal)
	}
	return "", ""
}

// prMergeStatusSetting reads the workspace's choice: "none", or the key of the
// status a merge moves an issue to. An unreadable settings blob means none:
// the setting authorizes a status write, so it must not default to the
// permissive side.
func prMergeStatusSetting(ws db.Workspace) string {
	if len(ws.Settings) == 0 {
		return issuestatus.Done
	}
	var s map[string]any
	if err := json.Unmarshal(ws.Settings, &s); err != nil {
		return prMergeStatusNone
	}
	return prMergeStatusFromSettings(s)
}

// prMergeStatusFromSettings is prMergeStatusSetting on decoded settings.
// Without pr_merge_status it follows the retired switch (a pod or client from
// before MUL-7726 may have written only that): off means none, else Done.
func prMergeStatusFromSettings(s map[string]any) string {
	raw, ok := s[prMergeStatusKey]
	if !ok || raw == nil {
		if prAutoCompleteLegacyOn(s) {
			return issuestatus.Done
		}
		return prMergeStatusNone
	}
	value, ok := raw.(string)
	if !ok {
		return prMergeStatusNone
	}
	if key := strings.ToLower(strings.TrimSpace(value)); key != "" {
		return key
	}
	return prMergeStatusNone
}

// prAutoCompleteLegacyOn reads the retired switch the way releases before
// MUL-7726 did: absent means on, anything but a boolean means off.
func prAutoCompleteLegacyOn(s map[string]any) bool {
	raw, ok := s[prAutoCompleteLegacyKey]
	if !ok || raw == nil {
		return true
	}
	on, ok := raw.(bool)
	return ok && on
}

// reconcilePRMergeSettings adjusts a settings write so desktop clients from
// before MUL-7726 keep working. Those clients show and flip only the retired
// switch, and send back the rest of the settings they hold. A flip of that
// switch becomes a choice here (off → none, on → Done). Every write then
// mirrors the switch from the effective choice, so an old client shows it
// correctly. stored may be nil when the current settings could not be read.
func reconcilePRMergeSettings(stored, incoming map[string]any) {
	if _, sent := incoming[prAutoCompleteLegacyKey]; sent && prAutoCompleteLegacyOn(incoming) != prAutoCompleteLegacyOn(stored) {
		if prAutoCompleteLegacyOn(incoming) {
			incoming[prMergeStatusKey] = issuestatus.Done
		} else {
			incoming[prMergeStatusKey] = prMergeStatusNone
		}
	}
	if prMergeStatusFromSettings(incoming) == prMergeStatusNone {
		incoming[prAutoCompleteLegacyKey] = false
	} else {
		delete(incoming, prAutoCompleteLegacyKey)
	}
}

// resolvePRMergeTarget returns the status a merge moves issues to in this
// workspace, or "" to leave status alone. The chosen key must still name a
// live started or done status other than Blocked; anything else (an archived
// custom status, a failed catalog read) fails closed to no write. It shares
// the delivery's resolver, so a built-in target costs no catalog read.
func (h *Handler) resolvePRMergeTarget(ctx context.Context, ws db.Workspace, resolver *issuestatus.Resolver) string {
	key := prMergeStatusSetting(ws)
	if key == prMergeStatusNone || key == issuestatus.Blocked {
		return ""
	}
	switch resolver.WritableCategory(ctx, h.issueStatusCatalog(), key) {
	case issuestatus.CategoryStarted, issuestatus.CategoryDone:
		return key
	}
	return ""
}

// decidePRAutoComplete computes the decision for one issue. resolver may be
// shared across one delivery so a webhook touching many issues reads the
// workspace status catalog at most once; nil builds a fresh one.
func (h *Handler) decidePRAutoComplete(ctx context.Context, ws db.Workspace, issue db.Issue, resolver *issuestatus.Resolver) (prAutoCompleteDecision, error) {
	def, err := h.issueWorkflowDef(ctx, issue)
	if err != nil {
		return prAutoCompleteDecision{}, err
	}
	include := def != nil && def.IncludeChildPRs
	prs, err := prMergeDeliveryPRs(ctx, h.Queries, issue.ID, include)
	if err != nil {
		return prAutoCompleteDecision{}, err
	}
	disabled, err := h.Queries.GetIssuePRAutoCompleteDisabled(ctx, issue.ID)
	if err != nil {
		return prAutoCompleteDecision{}, err
	}
	if resolver == nil {
		resolver = issuestatus.NewResolver(issue.WorkspaceID)
	}
	d := prAutoCompleteDecision{IssueDisabled: disabled, IncludeChildPRs: include, Target: h.resolvePRMergeTarget(ctx, ws, resolver)}
	if len(prs) == 0 {
		d.State = prAutoCompleteNone
		return d, nil
	}
	// Only the literal built-in done and cancelled are terminal. Custom
	// statuses, whatever their category (agent_accepted, approved), still move
	// on merge; Effective would fold them into done or cancelled (CHE-1990).
	// The guards that make a merge change nothing come first, so the issue page
	// only speaks when a merge would move the issue.
	switch {
	case issue.Status == issuestatus.Done || issue.Status == issuestatus.Cancelled:
		d.State = prAutoCompleteTerminal
		return d, nil
	case issue.TriageState.Valid:
		d.State = prAutoCompleteTriage
		return d, nil
	case d.Target == "":
		d.State = prAutoCompleteWorkspaceDisabled
		return d, nil
	case disabled:
		d.State = prAutoCompleteIssueDisabled
		return d, nil
	}
	// A merge writes only a status the issue's workflow lists (its own, else its
	// project's), the same rule a manual status change follows
	// (applyIssueWorkflow). Default and issues outside any workflow accept every
	// status. The issue page shows nothing for this state: the issue just stays
	// where it is.
	switch {
	case issueworkflow.CheckStatus(def, d.Target) != nil:
		d.State = prAutoCompleteNotInWorkflow
		return d, nil
	case issue.Status == d.Target:
		d.State = prAutoCompleteAtTarget
		return d, nil
	}
	d.State, d.PRs = classifyDeliveryPRs(prs, include)
	if d.State == prAutoCompleteAllMerged {
		if err := h.fillPRMergeBlock(ctx, issue, &d); err != nil {
			return prAutoCompleteDecision{}, err
		}
	}
	return d, nil
}

// issueWorkflowDef is the workflow the issue follows: its own, else its
// project's. Nil means none, or an override whose workflow is gone, which
// limits nothing.
func (h *Handler) issueWorkflowDef(ctx context.Context, issue db.Issue) (*issueworkflow.Definition, error) {
	def, _, err := issueworkflow.ForIssue(ctx, h.Queries, issue.WorkspaceID, issue.WorkflowID, issue.ProjectID)
	if err != nil && !errors.Is(err, issueworkflow.ErrOverrideMissing) {
		return nil, err
	}
	return def, nil
}

// prMergeHandsOff reports whether the issue's workflow has a step for target
// with a handler: the merge then hands the issue to it, as a pr.merged edge does.
func (h *Handler) prMergeHandsOff(ctx context.Context, issue db.Issue, target string) (bool, error) {
	def, err := h.issueWorkflowDef(ctx, issue)
	if err != nil || def == nil {
		return false, err
	}
	step, ok := def.Step(target)
	return ok && step.HandsOff(), nil
}

// prStatusRefs is the structured form of the PRs that moved an issue.
func prStatusRefs(prs []db.ListIssueLinkedPullRequestStatesRow) []service.StatusPRRef {
	refs := make([]service.StatusPRRef, 0, len(prs))
	for _, pr := range prs {
		refs = append(refs, service.StatusPRRef{RepoOwner: pr.RepoOwner, RepoName: pr.RepoName, PRNumber: int(pr.PrNumber), MergeCommitSHA: pr.MergeCommitSha})
	}
	return refs
}

// maybeAutoCompleteIssue is autoCompleteIssue for callers that carry no owed
// row of their own (a child reached a new status; no PR event announces it).
// It runs through the owed fence: a success settles any row an earlier failure
// left, and a failure lands on the row (written if absent), so the scheduler
// retries it and the pull-requests read model shows it, instead of the move
// being lost with a log line.
func (h *Handler) maybeAutoCompleteIssue(ctx context.Context, workspaceID, issueID pgtype.UUID, resolver *issuestatus.Resolver) {
	err := h.runPRMergeOwed(ctx, workspaceID, issueID, func(ctx context.Context) error {
		return h.autoCompleteIssue(ctx, workspaceID, issueID, resolver)
	})
	if err == nil {
		return
	}
	slog.Warn("pr auto-complete failed", "err", err, "issue_id", uuidToString(issueID))
	if _, gerr := h.Queries.GetPRMergeOwedGeneration(ctx, issueID); errors.Is(gerr, pgx.ErrNoRows) {
		h.owePRMergeRetry(ctx, workspaceID, issueID, err)
	}
}

// owePRMergeRetry persists a failed attempt that had no owed row: it writes the
// row and settles that generation with cause, so the row carries the backoff and
// the error without a second decision.
func (h *Handler) owePRMergeRetry(ctx context.Context, workspaceID, issueID pgtype.UUID, cause error) {
	if err := upsertPRMergeOwed(ctx, h.Queries, workspaceID, issueID); err != nil {
		slog.Warn("pr auto-complete: record owed retry failed", "err", err, "issue_id", uuidToString(issueID))
		return
	}
	_ = h.runPRMergeOwed(ctx, workspaceID, issueID, func(context.Context) error { return cause })
}

// autoCompleteIssue runs the decision for one issue after a PR event and
// moves it to the workspace's target status when every delivery PR is merged.
// It returns the failures a retry can fix (database reads and writes).
// Safe to call for any issue: every guard lives in decidePRAutoComplete, and
// the status write is conditional on the status the decision saw, so
// concurrent merges move the issue once. A target step with a handler gets the
// handoff and its run (handOffPRMerge); any other target starts no run.
func (h *Handler) autoCompleteIssue(ctx context.Context, workspaceID, issueID pgtype.UUID, resolver *issuestatus.Resolver) error {
	settledPreMerge, err := h.settlePreMergeDecisionsOnPRMerge(ctx, workspaceID, issueID)
	if settledPreMerge {
		defer h.DecisionWorker.Notify()
	}
	if err != nil {
		return fmt.Errorf("settle pre-merge decisions: %w", err)
	}
	issue, err := h.Queries.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{ID: issueID, WorkspaceID: workspaceID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("load issue: %w", err)
	}
	ws, err := h.Queries.GetWorkspace(ctx, workspaceID)
	if err != nil {
		return fmt.Errorf("load workspace: %w", err)
	}
	d, err := h.decidePRAutoComplete(ctx, ws, issue, resolver)
	if err != nil {
		return fmt.Errorf("decision: %w", err)
	}
	if d.State != prAutoCompleteAllMerged {
		return nil
	}
	// include_child_prs counts the children's PRs instead of their status.
	if open, err := h.openChildCount(ctx, issue, d.IncludeChildPRs); err != nil {
		return err
	} else if open > 0 {
		return nil
	}

	if d.Target == statusMerged {
		if closed, err := h.tryAutoCloseMergedIssue(ctx, issue, d); err != nil {
			return err
		} else if closed {
			return nil
		}
	}

	handsOff, err := h.prMergeHandsOff(ctx, issue, d.Target)
	if err != nil {
		return fmt.Errorf("workflow: %w", err)
	}
	if handsOff {
		return h.handOffPRMerge(ctx, issue, d)
	}

	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback(ctx)
	qtx := h.Queries.WithTx(tx)
	if d.IncludeChildPRs {
		// The write's own-links guard cannot see the children's PRs: apply the
		// rule here, in the write's transaction.
		if ready, err := prMergeStillReady(ctx, qtx, issue.ID, true); err != nil {
			return fmt.Errorf("status write: %w", err)
		} else if !ready {
			return nil
		}
	}
	// A merge that targets a step with an outcome_measured block gate (done)
	// leaves the issue where it is until the evidence is recorded (CHE-12607).
	if err := h.guardOutcomeMove(ctx, qtx, issue, d.Target); err != nil {
		slog.Info("pr merge: the target step's outcome gate refuses; the issue stays", "issue_id", uuidToString(issue.ID), "target", d.Target, "reason", err.Error())
		return nil
	}
	updated, err := qtx.MoveIssueFromPullRequests(ctx, db.MoveIssueFromPullRequestsParams{
		ID:             issue.ID,
		WorkspaceID:    issue.WorkspaceID,
		TargetStatus:   d.Target,
		ExpectedStatus: issue.Status,
		TreeChecked:    d.IncludeChildPRs,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		// Someone changed the status since the decision; their write wins.
		return nil
	}
	var cancelledWakeups []db.AgentTaskQueue
	var recorded *db.ActivityLog
	if err == nil {
		var retired []db.AgentTaskQueue
		if retired, err = service.RetireOutgoingStepWakeups(ctx, qtx, issue.Status, updated); err == nil {
			cancelledWakeups = append(cancelledWakeups, retired...)
		}
	}
	if err == nil {
		// A no-op unless the target closes the issue.
		var stopped []db.AgentTaskQueue
		if stopped, err = service.StopClosedIssueWakeups(ctx, qtx, updated); err == nil {
			cancelledWakeups = append(cancelledWakeups, stopped...)
		}
	}
	if err == nil {
		trigger := service.BackgroundStatusTrigger(service.StatusCausePRMerged, service.StatusCauseActor{Type: "system"}, map[string]string{"pr": prNumberList(d.PRs)})
		trigger.Cause.PRs = prStatusRefs(d.PRs)
		var row db.ActivityLog
		if row, err = service.RecordStatusChange(ctx, qtx, updated, issue.Status, updated.Status, trigger, nil); err == nil {
			recorded = &row
		}
	}
	if err == nil {
		err = tx.Commit(ctx)
	}
	if err != nil {
		return fmt.Errorf("status write: %w", err)
	}
	h.broadcastCancelledWakeups(ctx, updated.WorkspaceID, cancelledWakeups)
	// A merged PR is the most common way a sub-issue reaches done; the parent
	// hears about it on the same path as a manual status change.
	if updated.ParentIssueID.Valid {
		h.processChildEvents(ctx, updated.ParentIssueID)
	}

	prefix := h.getIssuePrefix(ctx, issue.WorkspaceID)
	resp := issueToResponse(updated, prefix)
	h.fillStatusCategory(ctx, updated.WorkspaceID, projectaccess.Hidden{}, &resp)
	payload := map[string]any{
		"issue":          resp,
		"status_changed": true,
		"prev_status":    issue.Status,
		"creator_type":   issue.CreatorType,
		"creator_id":     uuidToString(issue.CreatorID),
		"source":         "pr_automation",
		"pull_requests":  prNumberList(d.PRs),
		// Moving out of cancelled clears a duplicate mark (MUL-7349); carry
		// both ends so the activity log and clients see the mark go.
		"duplicate_of_issue_id":      liveDuplicateMark(updated.Status, updated.DuplicateOfIssueID),
		"prev_duplicate_of_issue_id": liveDuplicateMark(issue.Status, issue.DuplicateOfIssueID),
	}
	h.publishSystemStatusChange(uuidToString(workspaceID), recorded, payload)
	return nil
}

// openChildCount counts the children that keep a merged issue open: those not
// done or cancelled, unless the workflow counts the children's PRs instead.
func (h *Handler) openChildCount(ctx context.Context, issue db.Issue, includeChildPRs bool) (int, error) {
	children, err := h.Queries.ListChildIssues(ctx, issue.ID)
	if err != nil {
		return 0, fmt.Errorf("list children: %w", err)
	}
	if len(children) == 0 || includeChildPRs {
		return 0, nil
	}
	effective := h.childStatusResolver(ctx)
	open := 0
	for _, child := range children {
		status, err := effective(child)
		if err != nil {
			return 0, fmt.Errorf("child status: %w", err)
		}
		if !isTerminalChildStatus(status) {
			open++
		}
	}
	return open, nil
}

// fillPRMergeBlock records on an all_merged decision why the issue has not
// moved: the failure the owed decision last recorded, else open children, else
// a refusal by the target step's outcome gate.
func (h *Handler) fillPRMergeBlock(ctx context.Context, issue db.Issue, d *prAutoCompleteDecision) error {
	failure, err := h.Queries.GetPRMergeOwedLastError(ctx, issue.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("read recorded failure: %w", err)
	}
	open, err := h.openChildCount(ctx, issue, d.IncludeChildPRs)
	if err != nil {
		return err
	}
	// The outcome gate is read only when nothing else explains the wait, and
	// without a retry: the move is refused in its own transaction and logged.
	outcome := ""
	if failure == "" && open == 0 {
		if f := h.outcomeFailure(ctx, h.Queries, issue, d.Target, false); f != nil {
			outcome = f.Fact
		}
	}
	d.BlockedReason, d.BlockedMessage = prMergeBlock(d.Target, failure, open, outcome)
	return nil
}

// handOffPRMerge moves the issue into the workflow step the merge targets and
// hands it to that step's handler, with its run, as a pr.merged edge does. The
// move re-reads the linked PRs in its own transaction, so a PR linked since the
// decision keeps the issue open; a concurrent writer that changed the issue
// first wins.
func (h *Handler) handOffPRMerge(ctx context.Context, issue db.Issue, d prAutoCompleteDecision) error {
	extra := map[string]any{"pull_requests": prNumberList(d.PRs), "pr_refs": prStatusRefs(d.PRs)}
	moved, _, err := h.tryMoveIssueOnEdgeSettle(ctx, issue, d.Target, "pr_automation", extra, true,
		func(ctx context.Context, q *db.Queries) (bool, error) {
			if d.IncludeChildPRs {
				return prMergeStillReady(ctx, q, issue.ID, true)
			}
			return q.IssuePullRequestsAllMerged(ctx, issue.ID)
		}, h.settlePRMergedReceipts(issue.ID, d.PRs))
	// A concurrent writer, seen by the revision or by the workflow re-check
	// under the lock, may have beaten the move. That writer wins only when it
	// moved the issue or changed what the decision rests on; a writer that
	// merely edited the issue (a title, a label) must not cost the merge its
	// move, so the debt stays and the attempt fails.
	if err != nil && !errors.Is(err, pgx.ErrNoRows) && !errors.Is(err, errWorkflowChanged) {
		return fmt.Errorf("status write: %w", err)
	}
	if moved {
		return nil
	}
	return h.recheckMissedPRMerge(ctx, issue)
}

// errPRMergeMoveMissed is what a missed move records on the owed row, so the
// API, CLI and issue page say why the issue has not moved yet.
var errPRMergeMoveMissed = errors.New("the issue changed while the merge move was in flight; the move will be retried")

// recheckMissedPRMerge decides what a move that wrote nothing means: nil when
// the issue moved on, is gone, or no longer qualifies (a PR changed, a child
// opened); errPRMergeMoveMissed when it still sits where the decision saw it
// and still qualifies, so the caller keeps the retry.
func (h *Handler) recheckMissedPRMerge(ctx context.Context, prev db.Issue) error {
	cur, err := h.Queries.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{ID: prev.ID, WorkspaceID: prev.WorkspaceID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("recheck issue: %w", err)
	}
	if cur.Status != prev.Status {
		return nil
	}
	ws, err := h.Queries.GetWorkspace(ctx, cur.WorkspaceID)
	if err != nil {
		return fmt.Errorf("recheck workspace: %w", err)
	}
	d, err := h.decidePRAutoComplete(ctx, ws, cur, nil)
	if err != nil {
		return fmt.Errorf("recheck decision: %w", err)
	}
	open := 0
	if d.State == prAutoCompleteAllMerged {
		if open, err = h.openChildCount(ctx, cur, d.IncludeChildPRs); err != nil {
			return err
		}
	}
	if prMergeMoveStillOwed(prev, cur, d.State, open) {
		return errPRMergeMoveMissed
	}
	return nil
}

// prMergeMoveStillOwed reports whether a move that wrote nothing is still
// owed: the issue is where the decision saw it, every delivery PR is still
// merged, and no child keeps it open.
func prMergeMoveStillOwed(prev, cur db.Issue, state string, openChildren int) bool {
	return cur.Status == prev.Status && state == prAutoCompleteAllMerged && openChildren == 0
}

// mergedPRInputKey carries the webhook's merged-PR wake input to the handoff,
// so a receipt captured there has the facts the later wake would have (CHE-5241).
type mergedPRInputKey struct{}

func withMergedPRInput(ctx context.Context, in service.PullRequestWakeupInput) context.Context {
	return context.WithValue(ctx, mergedPRInputKey{}, in)
}

// settlePRMergedReceipts reserves the pr_merged receipts of the merged GitHub
// PRs to the handler run the handoff inserted, in the handoff's transaction. It
// captures a PR's receipt first when the wake has not delivered it yet. When the
// run was refused or the transaction rolls back, nothing is reserved (CHE-5241).
func (h *Handler) settlePRMergedReceipts(issueID pgtype.UUID, prs []db.ListIssueLinkedPullRequestStatesRow) edgeRunSettle {
	return func(ctx context.Context, tx pgx.Tx, taskID pgtype.UUID) (func(context.Context), error) {
		fromWebhook, _ := ctx.Value(mergedPRInputKey{}).(service.PullRequestWakeupInput)
		var inputs []service.PullRequestWakeupInput
		for _, pr := range prs {
			if pr.Provider != "github" || pr.State != "merged" {
				continue
			}
			in := fromWebhook
			if !strings.EqualFold(in.RepoOwner, pr.RepoOwner) || !strings.EqualFold(in.RepoName, pr.RepoName) || in.Number != pr.PrNumber {
				row, err := h.Queries.WithTx(tx).GetGitHubPullRequestByID(ctx, pr.ID)
				if err != nil {
					return nil, fmt.Errorf("load merged PR: %w", err)
				}
				in = service.PullRequestWakeupInput{
					RepoOwner: pr.RepoOwner, RepoName: pr.RepoName, Number: pr.PrNumber, URL: row.HtmlUrl,
					MergeCommit: pr.MergeCommitSha, HeadSHA: row.HeadSha, HeadBranch: row.Branch.String, BaseBranch: row.SnapshotBaseRef.String,
				}
			}
			inputs = append(inputs, in)
		}
		wakeup := service.IssueWakeupService{Tasks: h.TaskService}
		return wakeup.SettlePRMergedReceiptsTx(ctx, tx, issueID, taskID, inputs)
	}
}

// prNumberList renders "#12, #15" for the activity entry.
func prNumberList(prs []db.ListIssueLinkedPullRequestStatesRow) string {
	parts := make([]string, 0, len(prs))
	for _, pr := range prs {
		parts = append(parts, fmt.Sprintf("#%d", pr.PrNumber))
	}
	return strings.Join(parts, ", ")
}

// ── Issue page read model ───────────────────────────────────────────────────

type prAutoCompleteResponse struct {
	State string `json:"state"`
	// PR ids the state refers to (see prAutoCompleteDecision.PRs).
	PullRequestIDs []string `json:"pull_request_ids"`
	IssueDisabled  bool     `json:"issue_disabled"`
	// WorkspaceEnabled is true when a merge moves issues at all.
	WorkspaceEnabled bool `json:"workspace_enabled"`
	// TargetStatus is the status key a merge moves the issue to, or "none".
	TargetStatus string `json:"target_status"`
	// BlockedReason is set when state is all_merged but the issue has not moved:
	// transition_failed (the retried move recorded an error) or open_children.
	// BlockedMessage says it in words. Absent when nothing is known to block it.
	BlockedReason  string `json:"blocked_reason,omitempty"`
	BlockedMessage string `json:"blocked_message,omitempty"`
}

func prAutoCompleteToResponse(d prAutoCompleteDecision) prAutoCompleteResponse {
	ids := make([]string, 0, len(d.PRs))
	for _, pr := range d.PRs {
		ids = append(ids, uuidToString(pr.ID))
	}
	target := d.Target
	if target == "" {
		target = prMergeStatusNone
	}
	return prAutoCompleteResponse{
		State:            d.State,
		PullRequestIDs:   ids,
		IssueDisabled:    d.IssueDisabled,
		WorkspaceEnabled: d.Target != "",
		TargetStatus:     target,
		BlockedReason:    d.BlockedReason,
		BlockedMessage:   d.BlockedMessage,
	}
}

// prLinkSource explains how a PR came to be linked: "manual", or the text the
// webhook matched ("title" / "branch"). "auto" covers the rest: a closing
// keyword in the body (which is not stored) or a link whose text changed since.
func prLinkSource(linkedByType, identifier, title, branch string) string {
	if linkedByType == "member" {
		return "manual"
	}
	if containsIdentifier(title, identifier) {
		return "title"
	}
	if containsIdentifier(branch, identifier) {
		return "branch"
	}
	return "auto"
}

func containsIdentifier(text, identifier string) bool {
	for _, id := range extractIdentifiers(text) {
		if strings.EqualFold(id, identifier) {
			return true
		}
	}
	return false
}

// ── Manual link / unlink ────────────────────────────────────────────────────

type LinkIssuePullRequestRequest struct {
	// Either a pasted PR URL or the id of an already-listed PR (undo of a
	// removal).
	URL           string `json:"url"`
	PullRequestID string `json:"pull_request_id"`
}

// prURLPattern keeps scheme://host/owner/repo/(pull|pulls|-/merge_requests)/N
// and drops anything after it (/files, ?query, #fragment).
var prURLPattern = regexp.MustCompile(`^(https?://[^/?#]+/.+?/(?:pull|pulls|merge_requests)/\d+)(?:[/?#].*)?$`)

func normalizePullRequestURL(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", false
	}
	m := prURLPattern.FindStringSubmatch(u.Scheme + "://" + u.Host + u.EscapedPath())
	if m == nil {
		return "", false
	}
	return strings.ToLower(strings.TrimRight(m[1], "/")), true
}

// linkedPR is a PR resolved from either provider table.
type linkedPR struct {
	ID        pgtype.UUID
	Provider  string // "github" or the VCS provider name
	Number    int32
	RepoOwner string
	RepoName  string
	URL       string
	github    bool
}

func (pr linkedPR) activityDetails() map[string]any {
	details := map[string]any{
		"pr_number":  strconv.Itoa(int(pr.Number)),
		"repo_owner": pr.RepoOwner,
		"repo_name":  pr.RepoName,
	}
	if pr.URL != "" {
		details["url"] = pr.URL
	}
	return details
}

func (h *Handler) findPullRequestForLink(ctx context.Context, workspaceID pgtype.UUID, req LinkIssuePullRequestRequest) (linkedPR, bool, error) {
	if req.PullRequestID != "" {
		id, err := util.ParseUUID(req.PullRequestID)
		if err != nil {
			return linkedPR{}, false, nil
		}
		return h.findPullRequestByID(ctx, workspaceID, id)
	}
	normalized, ok := normalizePullRequestURL(req.URL)
	if !ok {
		return linkedPR{}, false, nil
	}
	if pr, err := h.Queries.FindGitHubPullRequestByURL(ctx, db.FindGitHubPullRequestByURLParams{WorkspaceID: workspaceID, HtmlUrl: normalized}); err == nil {
		return linkedPR{ID: pr.ID, Provider: "github", Number: pr.PrNumber, RepoOwner: pr.RepoOwner, RepoName: pr.RepoName, URL: pr.HtmlUrl, github: true}, true, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return linkedPR{}, false, err
	}
	if pr, err := h.Queries.FindVCSPullRequestByURL(ctx, db.FindVCSPullRequestByURLParams{WorkspaceID: workspaceID, HtmlUrl: normalized}); err == nil {
		return linkedPR{ID: pr.ID, Provider: pr.Provider, Number: pr.PrNumber, RepoOwner: pr.RepoOwner, RepoName: pr.RepoName, URL: pr.HtmlUrl}, true, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return linkedPR{}, false, err
	}
	return linkedPR{}, false, nil
}

func (h *Handler) findPullRequestByID(ctx context.Context, workspaceID, id pgtype.UUID) (linkedPR, bool, error) {
	if pr, err := h.Queries.GetGitHubPullRequestInWorkspace(ctx, db.GetGitHubPullRequestInWorkspaceParams{ID: id, WorkspaceID: workspaceID}); err == nil {
		return linkedPR{ID: pr.ID, Provider: "github", Number: pr.PrNumber, RepoOwner: pr.RepoOwner, RepoName: pr.RepoName, URL: pr.HtmlUrl, github: true}, true, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return linkedPR{}, false, err
	}
	if pr, err := h.Queries.GetVCSPullRequestInWorkspace(ctx, db.GetVCSPullRequestInWorkspaceParams{ID: id, WorkspaceID: workspaceID}); err == nil {
		return linkedPR{ID: pr.ID, Provider: pr.Provider, Number: pr.PrNumber, RepoOwner: pr.RepoOwner, RepoName: pr.RepoName, URL: pr.HtmlUrl}, true, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return linkedPR{}, false, err
	}
	return linkedPR{}, false, nil
}

// attemptOwedAfterLink runs the fenced inline attempt for a manual link or
// unlink; a failure leaves the row for the scheduler.
func (h *Handler) attemptOwedAfterLink(ctx context.Context, workspaceID pgtype.UUID, owed []pgtype.UUID) {
	for _, err := range h.attemptPRMergeOwed(ctx, workspaceID, owed, nil) {
		slog.Warn("pr auto-complete failed", "err", err)
	}
}

// LinkIssuePullRequest (POST /api/issues/{id}/pull-requests) links a PR the
// workspace already mirrors. Linking is a PR event for the issue, so it can
// complete the issue when every linked PR is merged and one of them closes it.
// A manual link carries no close intent of its own; the PR text decides that.
func (h *Handler) LinkIssuePullRequest(w http.ResponseWriter, r *http.Request) {
	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}
	issue, ok := h.loadIssueForUser(w, r, chi.URLParam(r, "id"))
	if !ok {
		return
	}
	var req LinkIssuePullRequestRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if strings.TrimSpace(req.URL) == "" && req.PullRequestID == "" {
		writeError(w, http.StatusBadRequest, "url is required")
		return
	}
	pr, found, err := h.findPullRequestForLink(r.Context(), issue.WorkspaceID, req)
	if err != nil {
		slog.Warn("link pull request: lookup failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to link pull request")
		return
	}
	if !found {
		writeError(w, http.StatusNotFound, "pull request not found; it appears here once its repository is connected and the PR has been synced")
		return
	}
	workspaceID := uuidToString(issue.WorkspaceID)
	actorType, actorID := h.resolveActor(r, userID, workspaceID)
	linkedBy := pgtype.UUID{}
	if parsed, err := util.ParseUUID(actorID); err == nil {
		linkedBy = parsed
	}
	tx, err := h.TxStarter.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to link pull request")
		return
	}
	defer tx.Rollback(r.Context())
	qtx := h.Queries.WithTx(tx)
	var rows int64
	if pr.github {
		rows, err = qtx.LinkIssueToPullRequestManually(r.Context(), db.LinkIssueToPullRequestManuallyParams{
			IssueID: issue.ID, PullRequestID: pr.ID, LinkedByID: linkedBy,
		})
	} else {
		rows, err = qtx.LinkIssueToVCSPullRequestManually(r.Context(), db.LinkIssueToVCSPullRequestManuallyParams{
			IssueID: issue.ID, PullRequestID: pr.ID, LinkedByID: linkedBy,
		})
	}
	if err == nil {
		err = qtx.DeletePullRequestExclusion(r.Context(), db.DeletePullRequestExclusionParams{IssueID: issue.ID, PullRequestID: pr.ID})
	}
	// The decision the link owes commits with it (CHE-5244).
	var owed []pgtype.UUID
	if err == nil && rows > 0 {
		owed, err = h.owePRMerge(r.Context(), qtx, issue.WorkspaceID, []pgtype.UUID{issue.ID})
	}
	if err == nil {
		err = tx.Commit(r.Context())
	}
	if err != nil {
		slog.Warn("link pull request failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to link pull request")
		return
	}
	if rows > 0 {
		h.recordIssueActivity(r.Context(), issue.WorkspaceID, issue.ID, actorType, actorID, "pr_linked", pr.activityDetails())
	}
	h.attemptOwedAfterLink(r.Context(), issue.WorkspaceID, owed)
	if pr.github && rows > 0 {
		if row, err := h.Queries.GetGitHubPullRequestByID(r.Context(), pr.ID); err == nil {
			h.closeSupersededDraftPRs(r.Context(), row, []pgtype.UUID{issue.ID})
		}
	}
	h.publishIssuePullRequestsChanged(workspaceID, issue.ID)
	h.ListPullRequestsForIssue(w, r)
}

// UnlinkIssuePullRequest (DELETE /api/issues/{id}/pull-requests/{prId})
// removes a link and remembers the choice, so the next webhook for that PR does
// not link it again from its title or branch.
func (h *Handler) UnlinkIssuePullRequest(w http.ResponseWriter, r *http.Request) {
	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}
	issue, ok := h.loadIssueForUser(w, r, chi.URLParam(r, "id"))
	if !ok {
		return
	}
	prID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "prId"), "pull request id")
	if !ok {
		return
	}
	pr, found, err := h.findPullRequestByID(r.Context(), issue.WorkspaceID, prID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to unlink pull request")
		return
	}
	if !found {
		writeError(w, http.StatusNotFound, "pull request not found")
		return
	}
	workspaceID := uuidToString(issue.WorkspaceID)
	actorType, actorID := h.resolveActor(r, userID, workspaceID)
	excludedBy := pgtype.UUID{}
	if parsed, err := util.ParseUUID(actorID); err == nil {
		excludedBy = parsed
	}

	tx, err := h.TxStarter.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to unlink pull request")
		return
	}
	defer tx.Rollback(r.Context())
	qtx := h.Queries.WithTx(tx)
	var rows int64
	if pr.github {
		rows, err = qtx.UnlinkIssueFromPullRequest(r.Context(), db.UnlinkIssueFromPullRequestParams{IssueID: issue.ID, PullRequestID: pr.ID})
	} else {
		rows, err = qtx.UnlinkIssueFromVCSPullRequest(r.Context(), db.UnlinkIssueFromVCSPullRequestParams{IssueID: issue.ID, PullRequestID: pr.ID})
	}
	if err == nil {
		err = qtx.ExcludePullRequestFromIssue(r.Context(), db.ExcludePullRequestFromIssueParams{
			IssueID:        issue.ID,
			PullRequestID:  pr.ID,
			WorkspaceID:    issue.WorkspaceID,
			ExcludedByType: strToText(actorType),
			ExcludedByID:   excludedBy,
		})
	}
	// Removing the last unmerged PR can leave only merged ones behind; the
	// decision that owes commits with the unlink (CHE-5244).
	var owed []pgtype.UUID
	if err == nil && rows > 0 {
		owed, err = h.owePRMerge(r.Context(), qtx, issue.WorkspaceID, []pgtype.UUID{issue.ID})
	}
	if err == nil {
		err = tx.Commit(r.Context())
	}
	if err != nil {
		slog.Warn("unlink pull request failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to unlink pull request")
		return
	}
	if rows > 0 {
		h.recordIssueActivity(r.Context(), issue.WorkspaceID, issue.ID, actorType, actorID, "pr_unlinked", pr.activityDetails())
	}
	h.attemptOwedAfterLink(r.Context(), issue.WorkspaceID, owed)
	h.publishIssuePullRequestsChanged(workspaceID, issue.ID)
	h.ListPullRequestsForIssue(w, r)
}

type SetIssuePRAutoCompleteRequest struct {
	Disabled *bool `json:"disabled"`
}

// SetIssuePRAutoComplete (PUT /api/issues/{id}/pr-auto-complete) turns PR
// auto-complete off (or back on) for one issue — for work that needs review or
// a release after the merge. Turning it back on does not complete the issue by
// itself; the next PR event does.
func (h *Handler) SetIssuePRAutoComplete(w http.ResponseWriter, r *http.Request) {
	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}
	issue, ok := h.loadIssueForUser(w, r, chi.URLParam(r, "id"))
	if !ok {
		return
	}
	var req SetIssuePRAutoCompleteRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Disabled == nil {
		writeError(w, http.StatusBadRequest, "disabled is required")
		return
	}
	workspaceID := uuidToString(issue.WorkspaceID)
	actorType, actorID := h.resolveActor(r, userID, workspaceID)
	actorUUID := pgtype.UUID{}
	if parsed, err := util.ParseUUID(actorID); err == nil {
		actorUUID = parsed
	}
	before, err := h.Queries.GetIssuePRAutoCompleteDisabled(r.Context(), issue.ID)
	if err == nil {
		err = h.Queries.SetIssuePRAutoCompleteDisabled(r.Context(), db.SetIssuePRAutoCompleteDisabledParams{
			IssueID:              issue.ID,
			WorkspaceID:          issue.WorkspaceID,
			AutoCompleteDisabled: *req.Disabled,
			UpdatedByType:        strToText(actorType),
			UpdatedByID:          actorUUID,
		})
	}
	if err != nil {
		slog.Warn("set issue pr auto-complete failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to update pull request automation")
		return
	}
	if before != *req.Disabled {
		h.recordPRAutoCompleteActivity(r.Context(), issue, actorType, actorID, *req.Disabled)
	}
	h.publishIssuePullRequestsChanged(workspaceID, issue.ID)
	h.ListPullRequestsForIssue(w, r)
}

func (h *Handler) recordPRAutoCompleteActivity(ctx context.Context, issue db.Issue, actorType, actorID string, disabled bool) {
	details, _ := json.Marshal(map[string]bool{"disabled": disabled})
	activity, err := h.Queries.CreateActivity(ctx, db.CreateActivityParams{
		ID:          dbid.NewV7(),
		WorkspaceID: issue.WorkspaceID,
		IssueID:     issue.ID,
		ActorType:   strToText(actorType),
		ActorID:     optionalActorUUID(actorID),
		Action:      "pr_auto_complete_changed",
		Details:     details,
	})
	if err != nil {
		slog.Warn("record pr auto-complete activity failed", "err", err)
		return
	}
	h.publish(protocol.EventActivityCreated, uuidToString(issue.WorkspaceID), actorType, actorID, map[string]any{
		"issue_id": uuidToString(issue.ID),
		"entry": map[string]any{
			"type":       "activity",
			"id":         uuidToString(activity.ID),
			"actor_type": actorType,
			"actor_id":   actorID,
			"action":     activity.Action,
			"details":    json.RawMessage(details),
			"created_at": timestampToString(activity.CreatedAt),
		},
	})
}

func optionalActorUUID(id string) pgtype.UUID {
	parsed, err := util.ParseUUID(id)
	if err != nil {
		return pgtype.UUID{}
	}
	return parsed
}

// publishIssuePullRequestsChanged makes open issue pages refetch their PR list.
func (h *Handler) publishIssuePullRequestsChanged(workspaceID string, issueID pgtype.UUID) {
	h.publish(protocol.EventPullRequestUpdated, workspaceID, "system", "", map[string]any{
		"issue_id":         uuidToString(issueID),
		"linked_issue_ids": []string{uuidToString(issueID)},
	})
}
