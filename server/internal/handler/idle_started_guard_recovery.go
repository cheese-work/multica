package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

const (
	idleGuardRecoveryProtocol = "idle_guard_recovery_v1"

	recoveryOutcomeClaimed        = "claimed"
	recoveryOutcomeMonitoringTask = "monitoring_task"
	recoveryOutcomeHeld           = "held"
	recoveryOutcomeSuperseded     = "superseded"

	recoveryTransportDeadline = 2 * time.Minute
	recoveryRefreshTimeout    = 30 * time.Second
	recoveryMaxProofAge       = 30 * time.Minute

	recoveryReasonFencedUnchangedHead      = "recovery-fenced-unchanged-head"
	recoveryReasonFencedConsumedOccurrence = "recovery-fenced-consumed-occurrence"
	recoveryReasonNoContinuation           = "recovery-ended-without-continuation"
	recoveryReasonProofUnavailable         = "continuation-proof-unavailable"
	recoveryReasonMissingAuthor            = "recovery-missing-author"
	recoveryReasonMissingHandler           = "recovery-missing-handler"
	recoveryReasonDiversityBlocked         = reviewGateDiversityNotSatisfiable
	recoveryReasonAdmissionRefused         = "recovery-admission-refused"
	recoveryReasonExitForbidden            = "recovery-hold-exit-forbidden"

	edgeSourceIdleGuardRecovery     = "idle_guard_recovery"
	edgeSourceIdleGuardRecoveryHold = "idle_guard_recovery_hold"
	recoveryHandoffWrite            = "watchdog:recover"
)

var errRecoveryProtectedSkip = errors.New("idle guard recovery: protected continuation or stop")

type errRecoveryPreIntentRefusal struct {
	reason             string
	existingRecoveryID pgtype.UUID
}

func (e *errRecoveryPreIntentRefusal) Error() string {
	return "idle guard recovery fenced: " + e.reason
}

// recoveryTrigger names what asked for a recovery. Completion fires from a
// terminal CompleteTask and needs no idle age; elapsed fires from the idle
// sweep once the step_watchdog threshold has passed.
type recoveryTrigger struct {
	Kind string
	// Task is the run that just completed; set only for completion triggers.
	Task db.AgentTaskQueue
}

const (
	recoveryTriggerKindCompletion = "completion"
	recoveryTriggerKindElapsed    = "elapsed"
)

var recoveryTriggerElapsed = recoveryTrigger{Kind: recoveryTriggerKindElapsed}

func (t recoveryTrigger) isCompletion() bool { return t.Kind == recoveryTriggerKindCompletion }

type correctedStepWatchdogFinding struct {
	WorkspaceID pgtype.UUID
	IssueID     pgtype.UUID
	Status      string
	IdleSince   time.Time
	CanMutate   bool
}

type recoveryHeadEntry struct {
	PRID    string `json:"pr_id"`
	HeadSHA string `json:"head_sha"`
}

type recoveryTarget struct {
	Type string `json:"type,omitempty"`
	ID   string `json:"id,omitempty"`
}

type recoveryLedgerDetails struct {
	Protocol                   string              `json:"protocol"`
	State                      string              `json:"state"`
	OccurrenceKey              string              `json:"occurrence_key"`
	OriginalOccurrence         string              `json:"original_occurrence"`
	SourceOccurrence           string              `json:"source_occurrence"`
	CurrentOccurrence          string              `json:"current_occurrence"`
	PredecessorOccurrence      string              `json:"predecessor_occurrence,omitempty"`
	Provenance                 string              `json:"provenance"`
	SourceTerminalTaskID       string              `json:"source_terminal_task_id,omitempty"`
	HeadVector                 []recoveryHeadEntry `json:"head_vector"`
	Reason                     string              `json:"reason,omitempty"`
	OldTarget                  *recoveryTarget     `json:"old_target,omitempty"`
	NewTarget                  *recoveryTarget     `json:"new_target,omitempty"`
	Owner                      *recoveryTarget     `json:"owner,omitempty"`
	AuthorUnion                []string            `json:"author_union,omitempty"`
	IntentID                   string              `json:"intent_id,omitempty"`
	TaskID                     string              `json:"task_id,omitempty"`
	StatusActivityID           string              `json:"status_activity_id,omitempty"`
	ResultingStatus            string              `json:"resulting_status,omitempty"`
	ClaimCommentID             string              `json:"claim_comment_id,omitempty"`
	TerminalCommentID          string              `json:"terminal_comment_id,omitempty"`
	FirstRefusedAt             string              `json:"first_refused_at,omitempty"`
	EligibilityDeadlineAt      string              `json:"eligibility_deadline_at,omitempty"`
	DeliveryDeadlineAt         string              `json:"delivery_deadline_at,omitempty"`
	OrdinaryProgressAnchor     string              `json:"ordinary_progress_anchor,omitempty"`
	QuiescenceAnchorAt         string              `json:"quiescence_anchor_at,omitempty"`
	FirstObservedMissingAt     string              `json:"first_observed_missing_at,omitempty"`
	TaskTerminalStatus         string              `json:"task_terminal_status,omitempty"`
	TaskCompletedAt            string              `json:"task_completed_at,omitempty"`
	TerminalHoldDueAt          string              `json:"terminal_hold_due_at,omitempty"`
	TerminalOutcome            string              `json:"terminal_outcome,omitempty"`
	SettledAt                  string              `json:"settled_at,omitempty"`
	ProofRefreshed             bool                `json:"proof_refreshed,omitempty"`
	ActiveContinuationObserved bool                `json:"active_continuation_observed,omitempty"`
	SupersedingActivityID      string              `json:"superseding_activity_id,omitempty"`
}

type recoveryDispatchPlan struct {
	ToStatus              string
	Target                recoveryTarget
	Reason                string
	RefusalReason         string
	IdleSince             time.Time
	EligibilityDeadlineAt time.Time
	AfterWriteHook        func(ctx context.Context, q *db.Queries, updated db.Issue) error
	// ProofBound marks a plan classified on PR proof: ProofFingerprint is the
	// PR state it read, compared again under the workflow locks. ProofRefreshed
	// carries the one bounded refresh into delivery.
	ProofBound       bool
	ProofFingerprint string
	ProofRefreshed   bool
}

type recoveryResult struct {
	Outcome    string
	RecoveryID pgtype.UUID
	IntentID   pgtype.UUID
	TaskID     pgtype.UUID
	CommentID  pgtype.UUID
	Reason     string
	Status     string
}

type recoveryOccurrence struct {
	Key        string
	Provenance string
	ActivityID pgtype.UUID
}

type recoveryLedgerAssessment struct {
	PredecessorOccurrence string
	ExistingSameOcc       *db.IssueStepWatchdogAction
	RefusalReason         string
}

// recoveryBeforeMoveHook runs between reading issue state and acquiring write
// locks. Tests use it to inject concurrent edits or protected-fact races.
var recoveryBeforeMoveHook = func() {}

// stepWatchdogAgentStepScope reports whether issue sits in an active
// agent-handled workflow step without a description stop prefix, self/parent
// delivery stop, or unconfirmed stop gate.
func stepWatchdogAgentStepScope(ctx context.Context, q *db.Queries, issue db.Issue) (bool, error) {
	firstLine := strings.SplitN(issue.Description.String, "\n", 2)[0]
	if strings.HasPrefix(strings.TrimSpace(firstLine), cheeseStopPrefix) {
		return false, nil
	}
	held, err := reviewRoundsHeld(ctx, q, issue)
	if err != nil {
		return false, err
	}
	if held {
		return false, nil
	}
	var notConfirmed *service.StopNotConfirmedError
	err = service.StopGate(ctx, q, issue.ID)
	if errors.As(err, &notConfirmed) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	def, _, err := issueworkflow.ForIssue(ctx, q, issue.WorkspaceID, issue.WorkflowID, issue.ProjectID)
	if err != nil {
		if errors.Is(err, issueworkflow.ErrOverrideMissing) {
			return false, nil
		}
		return false, err
	}
	if def == nil {
		return false, nil
	}
	step, ok := def.Step(issue.Status)
	if !ok || !step.HandsOff() {
		return false, nil
	}
	switch step.Handler.Type {
	case issueworkflow.HandlerMember, issueworkflow.HandlerProjectLead, issueworkflow.HandlerCreator, issueworkflow.HandlerHumanByRole, issueworkflow.HandlerHumanInCharge:
		return false, nil
	case issueworkflow.HandlerAuthor, issueworkflow.HandlerReviewer, issueworkflow.HandlerSameAs:
		return issue.AssigneeType.String == "agent" || issue.AssigneeType.String == "squad", nil
	}
	return true, nil
}

// checkCorrectedStepWatchdogIssues runs the distinct corrected candidate query
// under live idle-guard ownership gated by step_watchdog policy. Off returns
// nothing; shadow returns read-only findings (CanMutate=false); only explicit
// on permits mutation (CanMutate=true).
func (h *Handler) checkCorrectedStepWatchdogIssues(ctx context.Context, workspaceID pgtype.UUID, settings []byte) ([]correctedStepWatchdogFinding, stepWatchdogPolicy, error) {
	policy := stepWatchdogPolicyFromSettings(settings)
	if policy.Mode == stepWatchdogOff {
		return nil, policy, nil
	}
	rows, err := h.Queries.ListCorrectedIdleStartedGuardIssues(ctx, correctedCandidateParams(workspaceID, policy, stepWatchdogCursor{}, 0))
	if err != nil {
		return nil, policy, err
	}
	var findings []correctedStepWatchdogFinding
	for _, row := range rows {
		finding, ok, err := h.correctedFinding(ctx, policy, row)
		if err != nil {
			return nil, policy, err
		}
		if ok {
			findings = append(findings, finding)
		}
	}
	return findings, policy, nil
}

// correctedCandidateParams builds the corrected candidate query arguments.
// A zero cursor and zero limit read the whole set; otherwise the query returns
// at most limit rows strictly after the (idle_since, issue_id) cursor.
func correctedCandidateParams(workspaceID pgtype.UUID, policy stepWatchdogPolicy, after stepWatchdogCursor, limit int32) db.ListCorrectedIdleStartedGuardIssuesParams {
	params := db.ListCorrectedIdleStartedGuardIssuesParams{
		WorkspaceID: workspaceID, Statuses: idleGuardDefaultStatuses, AfterSeconds: policy.Threshold().Seconds(),
		StopPrefix: cheeseStopPrefix + "%",
	}
	if !after.isZero() {
		params.AfterIdleSince = pgtype.Timestamptz{Time: after.idleSince, Valid: true}
		params.AfterID = after.issueID
	}
	if limit > 0 {
		params.PageLimit = pgtype.Int4{Int32: limit, Valid: true}
	}
	return params
}

// correctedFinding applies the agent-step scope gate to one candidate row.
func (h *Handler) correctedFinding(ctx context.Context, policy stepWatchdogPolicy, row db.ListCorrectedIdleStartedGuardIssuesRow) (correctedStepWatchdogFinding, bool, error) {
	issue, err := h.Queries.GetIssue(ctx, row.ID)
	if err != nil {
		return correctedStepWatchdogFinding{}, false, err
	}
	inScope, err := stepWatchdogAgentStepScope(ctx, h.Queries, issue)
	if err != nil || !inScope {
		return correctedStepWatchdogFinding{}, false, err
	}
	return correctedStepWatchdogFinding{
		WorkspaceID: row.WorkspaceID,
		IssueID:     row.ID,
		Status:      row.Status,
		IdleSince:   row.IdleSince.Time,
		CanMutate:   policy.CanMutate(),
	}, true, nil
}

func resolveRecoveryOccurrence(ctx context.Context, q *db.Queries, issue db.Issue) (recoveryOccurrence, error) {
	row, err := q.GetLatestOrdinaryIssueStatusChange(ctx, issue.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return recoveryOccurrence{
			Key:        "created:" + util.UUIDToString(issue.ID),
			Provenance: "issue_created",
		}, nil
	}
	if err != nil {
		return recoveryOccurrence{}, err
	}
	provenance := "status_changed"
	var parsed struct {
		Trigger *struct {
			Cause *struct {
				Kind string `json:"kind"`
			} `json:"cause"`
		} `json:"trigger"`
	}
	if json.Unmarshal(row.Details, &parsed) == nil && parsed.Trigger != nil && parsed.Trigger.Cause != nil && parsed.Trigger.Cause.Kind != "" {
		provenance = "status_changed:" + parsed.Trigger.Cause.Kind
	}
	return recoveryOccurrence{
		Key:        util.UUIDToString(row.ID),
		Provenance: provenance,
		ActivityID: row.ID,
	}, nil
}

func sortedOpenPRHeadVector(ctx context.Context, q *db.Queries, issueID pgtype.UUID) ([]recoveryHeadEntry, error) {
	prs, err := q.ListEdgePullRequests(ctx, []pgtype.UUID{issueID})
	if err != nil {
		return nil, err
	}
	entries := make([]recoveryHeadEntry, 0)
	seen := make(map[string]bool)
	for _, pr := range prs {
		if pr.State != "open" && pr.State != "draft" {
			continue
		}
		head := strings.TrimSpace(pr.PrHeadSha)
		if head == "" {
			head = strings.TrimSpace(pr.HeadSha)
		}
		if head == "" {
			continue
		}
		prID := util.UUIDToString(pr.PrID)
		key := prID + "|" + head
		if seen[key] {
			continue
		}
		seen[key] = true
		entries = append(entries, recoveryHeadEntry{PRID: prID, HeadSHA: head})
	}
	slices.SortFunc(entries, func(a, b recoveryHeadEntry) int {
		if a.PRID != b.PRID {
			return strings.Compare(a.PRID, b.PRID)
		}
		return strings.Compare(a.HeadSHA, b.HeadSHA)
	})
	return entries, nil
}

func resolveRecoverySourceTaskID(ctx context.Context, q *db.Queries, issueID pgtype.UUID) string {
	row, err := q.GetLatestRecoverySourceTask(ctx, issueID)
	if err != nil {
		return ""
	}
	return util.UUIDToString(row.ID)
}

func resolveAuthorUnion(ctx context.Context, q *db.Queries, issue db.Issue) []string {
	authors, err := service.IssueAuthors(ctx, q, issue.ID, nil)
	if err != nil {
		return nil
	}
	seen := make(map[string]bool)
	var out []string
	for _, a := range authors {
		if a.AgentID == "" || seen[a.AgentID] {
			continue
		}
		seen[a.AgentID] = true
		out = append(out, a.AgentID)
	}
	slices.Sort(out)
	return out
}

func headVectorsEqual(a, b []recoveryHeadEntry) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	return slices.Equal(a, b)
}

func assessRecoveryLedger(actions []db.IssueStepWatchdogAction, occKey string, headVector []recoveryHeadEntry) recoveryLedgerAssessment {
	var out recoveryLedgerAssessment
	var historicalSameOcc bool
	var headFenced bool
	for i := range actions {
		row := actions[i]
		if row.Action == "would_act" {
			continue
		}
		if row.Action == "recover" {
			if row.OccurrenceKey == occKey {
				copyRow := row
				out.ExistingSameOcc = &copyRow
			} else {
				out.PredecessorOccurrence = row.OccurrenceKey
			}
		} else if row.OccurrenceKey == occKey {
			historicalSameOcc = true
		}

		var det struct {
			HeadVector []recoveryHeadEntry `json:"head_vector"`
			TaskID     string              `json:"task_id"`
			Reason     string              `json:"reason"`
		}
		if len(row.Details) > 0 && json.Unmarshal(row.Details, &det) == nil && headVectorsEqual(det.HeadVector, headVector) {
			skipUnstartedPreDelivery := row.Action == "recover" && row.Outcome == recoveryOutcomeSuperseded &&
				det.TaskID == "" && (det.Reason == "stopped" || det.Reason == "protected_continuation")
			if !skipUnstartedPreDelivery && (row.Action != "recover" || row.OccurrenceKey != occKey) {
				headFenced = true
			}
		}
	}
	switch {
	case out.ExistingSameOcc != nil:
		out.RefusalReason = recoveryReasonFencedConsumedOccurrence
	case headFenced:
		out.RefusalReason = recoveryReasonFencedUnchangedHead
	case historicalSameOcc:
		out.RefusalReason = recoveryReasonFencedConsumedOccurrence
	}
	return out
}

func revalidateRecoveryEligibilityInTx(ctx context.Context, q *db.Queries, trigger recoveryTrigger, workspaceID, issueID pgtype.UUID, expectedRevision *int64, allowOffMode bool) (db.Issue, stepWatchdogPolicy, error) {
	locked, err := q.LockIssueForDescriptionUpdate(ctx, db.LockIssueForDescriptionUpdateParams{
		ID:          issueID,
		WorkspaceID: workspaceID,
	})
	if err != nil {
		return db.Issue{}, stepWatchdogPolicy{}, err
	}
	if expectedRevision != nil && locked.Revision != *expectedRevision {
		return db.Issue{}, stepWatchdogPolicy{}, fmt.Errorf("idle guard recovery: issue changed since read: %w", pgx.ErrNoRows)
	}
	ws, err := q.GetWorkspace(ctx, workspaceID)
	if err != nil {
		return db.Issue{}, stepWatchdogPolicy{}, err
	}
	policy := stepWatchdogPolicyFromSettings(ws.Settings)
	if !allowOffMode && !policy.CanMutate() {
		return db.Issue{}, policy, errRecoveryProtectedSkip
	}
	inScope, err := stepWatchdogAgentStepScope(ctx, q, locked)
	if err != nil {
		return db.Issue{}, policy, err
	}
	if !inScope {
		return db.Issue{}, policy, errRecoveryProtectedSkip
	}
	afterSeconds := policy.Threshold().Seconds()
	if trigger.isCompletion() {
		ok, err := completionRunIsStepHandler(ctx, q, locked, trigger.Task)
		if err != nil {
			return db.Issue{}, policy, err
		}
		if !ok {
			return db.Issue{}, policy, errRecoveryProtectedSkip
		}
		afterSeconds = 0
	}
	still, err := q.ListCorrectedIdleStartedGuardIssues(ctx, db.ListCorrectedIdleStartedGuardIssuesParams{
		WorkspaceID:  workspaceID,
		IssueID:      issueID,
		Statuses:     idleGuardDefaultStatuses,
		AfterSeconds: afterSeconds,
		Episode:      pgtype.Bool{Bool: true, Valid: true},
		StopPrefix:   cheeseStopPrefix + "%",
	})
	if err != nil {
		return db.Issue{}, policy, err
	}
	if len(still) == 0 {
		return db.Issue{}, policy, errRecoveryProtectedSkip
	}
	return locked, policy, nil
}

func (h *Handler) executeStepWatchdogRecovery(ctx context.Context, trigger recoveryTrigger, issue db.Issue, plan recoveryDispatchPlan) (recoveryResult, error) {
	const maxAttempts = 2
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			reloaded, err := h.Queries.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{
				WorkspaceID: issue.WorkspaceID,
				ID:          issue.ID,
			})
			if err != nil {
				return recoveryResult{}, err
			}
			if reloaded.Status != issue.Status {
				// A concurrent recovery or a person moved the issue: the plan was
				// made for another status, so the caller classifies again.
				return recoveryResult{}, errRecoveryPlanStale
			}
			issue = reloaded
		}
		res, retry, err := h.tryExecuteStepWatchdogRecoveryOnce(ctx, trigger, issue, plan)
		if retry {
			continue
		}
		return res, err
	}
	return recoveryResult{}, nil
}

func (h *Handler) tryExecuteStepWatchdogRecoveryOnce(ctx context.Context, trigger recoveryTrigger, issue db.Issue, plan recoveryDispatchPlan) (res recoveryResult, retry bool, err error) {
	ws, err := h.Queries.GetWorkspace(ctx, issue.WorkspaceID)
	if err != nil {
		return recoveryResult{}, false, err
	}
	policy := stepWatchdogPolicyFromSettings(ws.Settings)
	if !policy.CanMutate() {
		return recoveryResult{}, false, nil
	}
	inScope, err := stepWatchdogAgentStepScope(ctx, h.Queries, issue)
	if err != nil {
		return recoveryResult{}, false, err
	}
	if !inScope {
		return recoveryResult{}, false, nil
	}

	headVector, err := sortedOpenPRHeadVector(ctx, h.Queries, issue.ID)
	if err != nil {
		return recoveryResult{}, false, err
	}
	occ, err := resolveRecoveryOccurrence(ctx, h.Queries, issue)
	if err != nil {
		return recoveryResult{}, false, err
	}
	actions, err := h.Queries.ListIssueStepWatchdogActionsForIssue(ctx, issue.ID)
	if err != nil {
		return recoveryResult{}, false, err
	}
	sourceTaskID := resolveRecoverySourceTaskID(ctx, h.Queries, issue.ID)
	authorUnion := resolveAuthorUnion(ctx, h.Queries, issue)

	recoveryBeforeMoveHook()

	assessed := assessRecoveryLedger(actions, occ.Key, headVector)
	if trigger.isCompletion() && assessed.RefusalReason != "" {
		// A completion on an occurrence that already has a recover row is the
		// recovery run (or a later run) ending: the monitor owns settlement.
		return recoveryResult{}, false, nil
	}
	if plan.RefusalReason != "" || assessed.RefusalReason != "" {
		holdReason := plan.RefusalReason
		if assessed.RefusalReason != "" {
			holdReason = assessed.RefusalReason
		}
		var existingID pgtype.UUID
		if assessed.ExistingSameOcc != nil {
			existingID = assessed.ExistingSameOcc.ID
		}
		holdRes, holdErr := h.settleRecoveryTasklessHold(ctx, recoveryHoldRequest{
			IssueID:               issue.ID,
			WorkspaceID:           issue.WorkspaceID,
			ExistingRecoveryID:    existingID,
			Reason:                holdReason,
			PreferredOwner:        &plan.Target,
			SourceTerminalTaskID:  sourceTaskID,
			HeadVector:            headVector,
			AuthorUnion:           authorUnion,
			IdleSince:             plan.IdleSince,
			EligibilityDeadlineAt: plan.EligibilityDeadlineAt,
			RequireIdleThreshold:  true,
			ProofBound:            plan.ProofBound,
			ProofFingerprint:      plan.ProofFingerprint,
		})
		if errors.Is(holdErr, errRecoveryPlanStale) {
			return recoveryResult{}, false, holdErr
		}
		if errors.Is(holdErr, errRecoveryProtectedSkip) || isStaleMove(holdErr) {
			return recoveryResult{}, false, nil
		}
		return holdRes, false, holdErr
	}

	toStatus := plan.ToStatus
	if toStatus == "" {
		toStatus = issue.Status
	}
	targetID, err := util.ParseUUID(plan.Target.ID)
	if err != nil || (plan.Target.Type != "agent" && plan.Target.Type != "squad") {
		holdRes, holdErr := h.settleRecoveryTasklessHold(ctx, recoveryHoldRequest{
			IssueID:               issue.ID,
			WorkspaceID:           issue.WorkspaceID,
			Reason:                recoveryReasonMissingHandler,
			SourceTerminalTaskID:  sourceTaskID,
			HeadVector:            headVector,
			AuthorUnion:           authorUnion,
			IdleSince:             plan.IdleSince,
			EligibilityDeadlineAt: plan.EligibilityDeadlineAt,
			RequireIdleThreshold:  true,
			ProofBound:            plan.ProofBound,
			ProofFingerprint:      plan.ProofFingerprint,
		})
		if errors.Is(holdErr, errRecoveryPlanStale) {
			return recoveryResult{}, false, holdErr
		}
		if errors.Is(holdErr, errRecoveryProtectedSkip) || isStaleMove(holdErr) {
			return recoveryResult{}, false, nil
		}
		return holdRes, false, holdErr
	}

	stepHandsOff := false
	if def, _, werr := issueworkflow.ForIssue(ctx, h.Queries, issue.WorkspaceID, issue.WorkflowID, issue.ProjectID); werr == nil && def != nil {
		if step, ok := def.Step(toStatus); ok && step.HandsOff() {
			stepHandsOff = true
		}
	}
	stepAssignee := issueworkflow.StepAssignee{Type: plan.Target.Type, ID: targetID}
	var caller workflowCaller
	var forceAssignee *issueworkflow.StepAssignee
	if stepHandsOff {
		caller = workflowCaller{handoffAssignee: &stepAssignee, enterCurrent: toStatus == issue.Status}
	} else {
		forceAssignee = &stepAssignee
	}

	var (
		claimComment   db.Comment
		claimRow       db.IssueStepWatchdogAction
		committedIssue db.Issue
	)
	guard := func(ctx context.Context, q *db.Queries, params *db.UpdateIssueParams) error {
		locked, _, err := revalidateRecoveryEligibilityInTx(ctx, q, trigger, issue.WorkspaceID, issue.ID, &params.ExpectedRevision.Int64, false)
		if err != nil {
			return err
		}
		lockedActions, err := q.ListIssueStepWatchdogActionsForUpdate(ctx, issue.ID)
		if err != nil {
			return err
		}
		lockedOcc, err := resolveRecoveryOccurrence(ctx, q, locked)
		if err != nil {
			return err
		}
		lockedHead, err := sortedOpenPRHeadVector(ctx, q, issue.ID)
		if err != nil {
			return err
		}
		recheck := assessRecoveryLedger(lockedActions, lockedOcc.Key, lockedHead)
		if recheck.RefusalReason != "" {
			var existingID pgtype.UUID
			if recheck.ExistingSameOcc != nil {
				existingID = recheck.ExistingSameOcc.ID
			}
			return &errRecoveryPreIntentRefusal{reason: recheck.RefusalReason, existingRecoveryID: existingID}
		}
		if plan.ProofBound {
			fingerprint, err := currentRecoveryProofFingerprint(ctx, q, issue.ID)
			if err != nil {
				return err
			}
			if fingerprint != plan.ProofFingerprint {
				return errRecoveryPlanStale
			}
		}
		if toStatus == statusAgentReview && plan.Target.Type == "agent" {
			// The system caller is exempt from the agent-only scope check of the
			// workflow writer, so a recovery pick is judged here (CHE-9192).
			if err := h.checkReviewerScope(ctx, q, locked, locked.Title, stepAssignee, true); err != nil {
				return err
			}
		}
		occ = lockedOcc
		headVector = lockedHead
		assessed = recheck

		created, err := q.CreateComment(ctx, db.CreateCommentParams{
			ID:          dbid.NewV7(),
			IssueID:     locked.ID,
			WorkspaceID: locked.WorkspaceID,
			AuthorType:  "system",
			AuthorID:    pgtype.UUID{Valid: true},
			Content:     formatRecoveryClaimComment(locked.Status, toStatus, plan.Target, plan.Reason, headVector),
			Type:        "system",
		})
		if err != nil {
			return err
		}
		claimComment = created.Comment()

		current, err := q.LockIssueForDescriptionUpdate(ctx, db.LockIssueForDescriptionUpdateParams{
			ID:          locked.ID,
			WorkspaceID: locked.WorkspaceID,
		})
		if err != nil {
			return err
		}
		params.ExpectedRevision = pgtype.Int8{Int64: current.Revision, Valid: true}
		return nil
	}

	afterWrite := func(ctx context.Context, q *db.Queries, updated db.Issue, activity *db.ActivityLog, intentID pgtype.UUID) error {
		if !intentID.Valid {
			return errors.New("idle guard recovery: missing durable handoff intent")
		}
		if plan.AfterWriteHook != nil {
			if err := plan.AfterWriteHook(ctx, q, updated); err != nil {
				return err
			}
		}
		oldTarget := recoveryTargetFromIssue(issue)
		newTarget := &recoveryTarget{Type: updated.AssigneeType.String, ID: uuidToString(updated.AssigneeID)}
		now := time.Now().UTC()
		deliveryDeadline := now.Add(recoveryTransportDeadline)
		eligDeadline := plan.EligibilityDeadlineAt
		if eligDeadline.IsZero() {
			eligDeadline = deliveryDeadline
		}
		var progressAnchor string
		if !plan.IdleSince.IsZero() {
			progressAnchor = plan.IdleSince.UTC().Format(time.RFC3339Nano)
		}
		details := recoveryLedgerDetails{
			Protocol:               idleGuardRecoveryProtocol,
			State:                  recoveryOutcomeClaimed,
			OccurrenceKey:          occ.Key,
			OriginalOccurrence:     occ.Key,
			SourceOccurrence:       occ.Key,
			CurrentOccurrence:      occ.Key,
			PredecessorOccurrence:  assessed.PredecessorOccurrence,
			Provenance:             occ.Provenance,
			SourceTerminalTaskID:   sourceTaskID,
			HeadVector:             headVector,
			Reason:                 plan.Reason,
			OldTarget:              oldTarget,
			NewTarget:              newTarget,
			Owner:                  newTarget,
			AuthorUnion:            authorUnion,
			IntentID:               util.UUIDToString(intentID),
			StatusActivityID:       uuidToString(activityID(activity)),
			ResultingStatus:        updated.Status,
			ClaimCommentID:         util.UUIDToString(claimComment.ID),
			EligibilityDeadlineAt:  eligDeadline.UTC().Format(time.RFC3339Nano),
			DeliveryDeadlineAt:     deliveryDeadline.UTC().Format(time.RFC3339Nano),
			OrdinaryProgressAnchor: progressAnchor,
			ProofRefreshed:         plan.ProofRefreshed,
		}
		rawDetails, err := json.Marshal(details)
		if err != nil {
			return err
		}
		inserted, err := q.ClaimStepWatchdogRecovery(ctx, db.ClaimStepWatchdogRecoveryParams{
			ID:            dbid.NewV7(),
			WorkspaceID:   updated.WorkspaceID,
			IssueID:       updated.ID,
			OccurrenceKey: occ.Key,
			Outcome:       recoveryOutcomeClaimed,
			Details:       rawDetails,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return &errRecoveryPreIntentRefusal{reason: recoveryReasonFencedConsumedOccurrence}
		}
		if err != nil {
			return err
		}
		claimRow = inserted
		committedIssue = updated
		return writeRecoveryIdleGuardProjection(ctx, q, updated, issue.Status, plan.IdleSince, claimComment.ID, pgtype.UUID{})
	}

	hook := &edgeRecoveryHook{
		intentSeed: &handoffIntentSeed{
			actorType:  "system",
			commentIDs: []pgtype.UUID{},
			write:      recoveryHandoffWrite,
		},
		forceAssignee: forceAssignee,
		afterWrite:    afterWrite,
	}
	extra := map[string]any{"recovery_reason": plan.Reason}
	moved, _, move, moveErr := h.tryMoveIssueOnEdgeWithRecovery(
		withIssueMoveGuard(ctx, guard),
		issue,
		toStatus,
		edgeSourceIdleGuardRecovery,
		extra,
		true,
		caller,
		nil,
		hook,
	)
	var preRefusal *errRecoveryPreIntentRefusal
	var revIndErr *ReviewIndependenceError
	var outOfScope *AgentOutOfScopeError
	switch {
	case errors.As(moveErr, &preRefusal):
		holdRes, holdErr := h.settleRecoveryTasklessHold(ctx, recoveryHoldRequest{
			IssueID:               issue.ID,
			WorkspaceID:           issue.WorkspaceID,
			ExistingRecoveryID:    preRefusal.existingRecoveryID,
			Reason:                preRefusal.reason,
			PreferredOwner:        &plan.Target,
			SourceTerminalTaskID:  sourceTaskID,
			HeadVector:            headVector,
			AuthorUnion:           authorUnion,
			IdleSince:             plan.IdleSince,
			EligibilityDeadlineAt: plan.EligibilityDeadlineAt,
			RequireIdleThreshold:  true,
			ProofBound:            plan.ProofBound,
			ProofFingerprint:      plan.ProofFingerprint,
		})
		if errors.Is(holdErr, errRecoveryPlanStale) {
			return recoveryResult{}, false, holdErr
		}
		if errors.Is(holdErr, errRecoveryProtectedSkip) || isStaleMove(holdErr) {
			return recoveryResult{}, false, nil
		}
		return holdRes, false, holdErr
	case errors.As(moveErr, &revIndErr):
		reason := recoveryReasonDiversityBlocked
		if revIndErr.Reason != "" && !strings.Contains(revIndErr.Reason, reviewGateDiversityNotSatisfiable) {
			reason = recoveryReasonDiversityBlocked + ":" + revIndErr.Reason
		}
		holdRes, holdErr := h.settleRecoveryTasklessHold(ctx, recoveryHoldRequest{
			IssueID:               issue.ID,
			WorkspaceID:           issue.WorkspaceID,
			Reason:                reason,
			PreferredOwner:        &plan.Target,
			SourceTerminalTaskID:  sourceTaskID,
			HeadVector:            headVector,
			AuthorUnion:           authorUnion,
			IdleSince:             plan.IdleSince,
			EligibilityDeadlineAt: plan.EligibilityDeadlineAt,
			RequireIdleThreshold:  true,
			ProofBound:            plan.ProofBound,
			ProofFingerprint:      plan.ProofFingerprint,
		})
		if errors.Is(holdErr, errRecoveryPlanStale) {
			return recoveryResult{}, false, holdErr
		}
		if errors.Is(holdErr, errRecoveryProtectedSkip) || isStaleMove(holdErr) {
			return recoveryResult{}, false, nil
		}
		return holdRes, false, holdErr
	case errors.Is(moveErr, errRecoveryPlanStale), errors.Is(moveErr, errHandoffAssigneeNotApplicable):
		// The writer re-read the issue under its locks and found it no longer
		// where the plan started (a concurrent recovery or move won): classify again.
		return recoveryResult{}, false, errRecoveryPlanStale
	case errors.As(moveErr, &outOfScope):
		holdRes, holdErr := h.settleRecoveryTasklessHold(ctx, recoveryHoldRequest{
			IssueID:               issue.ID,
			WorkspaceID:           issue.WorkspaceID,
			Reason:                recoveryReasonReviewerOutOfScope,
			PreferredOwner:        &plan.Target,
			SourceTerminalTaskID:  sourceTaskID,
			HeadVector:            headVector,
			AuthorUnion:           authorUnion,
			IdleSince:             plan.IdleSince,
			EligibilityDeadlineAt: plan.EligibilityDeadlineAt,
			RequireIdleThreshold:  true,
			ProofBound:            plan.ProofBound,
			ProofFingerprint:      plan.ProofFingerprint,
		})
		if errors.Is(holdErr, errRecoveryPlanStale) {
			return recoveryResult{}, false, holdErr
		}
		if errors.Is(holdErr, errRecoveryProtectedSkip) || isStaleMove(holdErr) {
			return recoveryResult{}, false, nil
		}
		return holdRes, false, holdErr
	case errors.Is(moveErr, errRecoveryProtectedSkip):
		return recoveryResult{}, false, nil
	case moveErr != nil && isStaleMove(moveErr):
		return recoveryResult{}, true, nil
	case moveErr != nil:
		return recoveryResult{}, false, moveErr
	case !moved:
		return recoveryResult{}, false, nil
	}

	h.publishIdleGuardComment(ctx, committedIssue.WorkspaceID, committedIssue.ID, claimComment)

	// Deliver the committed durable intent outside the claim transaction.
	settled, dispatchErr := h.dispatchHandoffIntent(ctx, move.IntentID)
	if dispatchErr != nil {
		slog.Warn("idle_guard_recovery: handoff dispatch failed; leaving intent pending",
			"issue_id", uuidToString(committedIssue.ID),
			"intent_id", uuidToString(move.IntentID),
			"error", dispatchErr)
		return recoveryResult{
			Outcome:    recoveryOutcomeClaimed,
			RecoveryID: claimRow.ID,
			IntentID:   move.IntentID,
			CommentID:  claimComment.ID,
			Reason:     plan.Reason,
			Status:     committedIssue.Status,
		}, false, dispatchErr
	}

	if settled.State == handoffDispatched && settled.TaskID.Valid {
		if err := h.linkRecoveryMonitoringTask(ctx, committedIssue.ID, claimRow.ID, settled.TaskID); err != nil {
			return recoveryResult{}, false, err
		}
		return recoveryResult{
			Outcome:    recoveryOutcomeMonitoringTask,
			RecoveryID: claimRow.ID,
			IntentID:   move.IntentID,
			TaskID:     settled.TaskID,
			CommentID:  claimComment.ID,
			Reason:     plan.Reason,
			Status:     committedIssue.Status,
		}, false, nil
	}

	skipReason := settled.SkipReason.String
	if skipReason == "superseded" || skipReason == "assignee_changed" {
		return recoveryResult{
			Outcome:    settled.State,
			RecoveryID: claimRow.ID,
			IntentID:   move.IntentID,
			CommentID:  claimComment.ID,
			Reason:     skipReason,
			Status:     committedIssue.Status,
		}, false, nil
	}

	holdRes, holdErr := h.settleRecoveryTasklessHold(ctx, recoveryHoldRequest{
		IssueID:              committedIssue.ID,
		WorkspaceID:          committedIssue.WorkspaceID,
		ExistingRecoveryID:   claimRow.ID,
		Reason:               admissionRefusalReason(skipReason),
		PreferredOwner:       &plan.Target,
		SourceTerminalTaskID: sourceTaskID,
		HeadVector:           headVector,
		AuthorUnion:          authorUnion,
		IdleSince:            plan.IdleSince,
	})
	if errors.Is(holdErr, errRecoveryPlanStale) {
		return recoveryResult{}, false, holdErr
	}
	if errors.Is(holdErr, errRecoveryProtectedSkip) || isStaleMove(holdErr) {
		return recoveryResult{}, false, nil
	}
	return holdRes, false, holdErr
}

func (h *Handler) linkRecoveryMonitoringTask(ctx context.Context, issueID, recoveryID, taskID pgtype.UUID) error {
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	q := h.Queries.WithTx(tx)
	row, err := q.LockStepWatchdogRecoveryByID(ctx, db.LockStepWatchdogRecoveryByIDParams{
		ID:      recoveryID,
		IssueID: issueID,
	})
	if err != nil {
		return err
	}
	if row.Outcome == recoveryOutcomeHeld {
		return nil
	}
	var det recoveryLedgerDetails
	if err := json.Unmarshal(row.Details, &det); err != nil {
		return err
	}
	det.State = recoveryOutcomeMonitoringTask
	det.TaskID = util.UUIDToString(taskID)
	raw, err := json.Marshal(det)
	if err != nil {
		return err
	}
	if _, err := q.UpdateStepWatchdogRecovery(ctx, db.UpdateStepWatchdogRecoveryParams{
		ID:      row.ID,
		Outcome: recoveryOutcomeMonitoringTask,
		Details: raw,
	}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func admissionRefusalReason(skipReason string) string {
	if skipReason == "" {
		return recoveryReasonAdmissionRefused
	}
	return recoveryReasonAdmissionRefused + ":" + skipReason
}

func recoveryTargetFromIssue(issue db.Issue) *recoveryTarget {
	if !issue.AssigneeID.Valid || !issue.AssigneeType.Valid {
		return nil
	}
	return &recoveryTarget{Type: issue.AssigneeType.String, ID: uuidToString(issue.AssigneeID)}
}

func formatRecoveryHeadVector(hv []recoveryHeadEntry) string {
	if len(hv) == 0 {
		return "none"
	}
	parts := make([]string, 0, len(hv))
	for _, entry := range hv {
		parts = append(parts, entry.PRID+"@"+entry.HeadSHA)
	}
	return strings.Join(parts, ", ")
}

func formatRecoveryClaimComment(fromStatus, toStatus string, target recoveryTarget, reason string, hv []recoveryHeadEntry) string {
	ownerLabel := "unassigned"
	if target.Type != "" && target.ID != "" {
		ownerLabel = target.Type + ":" + target.ID
	}
	return fmt.Sprintf("Continuation recovery: %s -> %s, target %s (%s; prs=%s).",
		fromStatus, toStatus, ownerLabel, reason, formatRecoveryHeadVector(hv))
}

// completionRunIsStepHandler reports whether task is a run of the issue's
// current step handler inside the current status occurrence: its agent is the
// assignee (or the assigned squad's leader) and it started at or after the
// occurrence's status change.
func completionRunIsStepHandler(ctx context.Context, q *db.Queries, issue db.Issue, task db.AgentTaskQueue) (bool, error) {
	if !task.IssueID.Valid || task.IssueID != issue.ID || !task.AgentID.Valid || !task.StartedAt.Valid {
		return false, nil
	}
	switch issue.AssigneeType.String {
	case "agent":
		if issue.AssigneeID != task.AgentID {
			return false, nil
		}
	case "squad":
		squad, err := q.GetSquadInWorkspace(ctx, db.GetSquadInWorkspaceParams{ID: issue.AssigneeID, WorkspaceID: issue.WorkspaceID})
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if squad.LeaderID != task.AgentID {
			return false, nil
		}
	default:
		return false, nil
	}
	row, err := q.GetLatestOrdinaryIssueStatusChange(ctx, issue.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return !task.StartedAt.Time.Before(row.CreatedAt.Time), nil
}

// maybeRecoverOnCompletion is the T1 trigger: after a run completes, recover
// the issue at once when nothing continues it. Best effort; it never changes
// the completion response.
func (h *Handler) maybeRecoverOnCompletion(ctx context.Context, task *db.AgentTaskQueue) {
	if task == nil || !task.IssueID.Valid {
		return
	}
	issue, err := h.Queries.GetIssue(ctx, task.IssueID)
	if err != nil {
		return
	}
	trigger := recoveryTrigger{Kind: recoveryTriggerKindCompletion, Task: *task}
	// The completion request must not wait on a GitHub refresh: unknown proof is
	// left to the next sweep, which refreshes once and holds.
	if err := h.recoverRouted(ctx, trigger, issue, "run-ended-without-continuation", time.Now(), false); err != nil {
		slog.Warn("step_watchdog: completion recovery failed", "issue_id", uuidToString(issue.ID), "task_id", uuidToString(task.ID), "error", err)
	}
}

// recoverRouted classifies issue, then executes the routed plan. When the PR
// facts change between classification and the locked claim, it classifies again
// outside the locks, at most three times; the next tick retries after that.
func (h *Handler) recoverRouted(ctx context.Context, trigger recoveryTrigger, issue db.Issue, reason string, idleSince time.Time, allowRefresh bool) error {
	// Mode gate before any classification: with the policy absent, off or shadow
	// no PR proof, contributor read or GitHub call may run. The writer checks
	// the mode again under its locks.
	ws, err := h.Queries.GetWorkspace(ctx, issue.WorkspaceID)
	if err != nil {
		return err
	}
	if !stepWatchdogPolicyFromSettings(ws.Settings).CanMutate() {
		return nil
	}
	const maxPlans = 3
	for attempt := 0; attempt < maxPlans; attempt++ {
		if attempt > 0 {
			reloaded, err := h.Queries.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{WorkspaceID: issue.WorkspaceID, ID: issue.ID})
			if err != nil {
				return err
			}
			issue = reloaded
		}
		base := recoveryDispatchPlan{ToStatus: issue.Status, Reason: reason, IdleSince: idleSince}
		if t := recoveryTargetFromIssue(issue); t != nil {
			base.Target = *t
		}
		plan, skip, err := h.planRecoveryRoute(ctx, issue, base, time.Now(), allowRefresh)
		if err != nil || skip {
			return err
		}
		_, err = h.executeStepWatchdogRecovery(ctx, trigger, issue, plan)
		if !errors.Is(err, errRecoveryPlanStale) {
			return err
		}
	}
	return nil
}

// Recovery sweep bounds (CHE-11670). A sweep examines at most
// stepWatchdogSweepBatch candidates: the oldest stepWatchdogSweepOldest first
// (deadline first), then one keyset page of the rest after a durable
// (idle_since, issue_id) cursor. Every examined row advances the cursor
// whether it acted or was skipped, so a saturated set of retained rows cannot
// hold a later due candidate back. The cursor lives in the scheduler's own
// execution row (see scheduler.IdleStartedGuardJob); an empty cursor starts at
// the oldest row, so a lost cursor only repeats a pass.
const (
	stepWatchdogSweepBatch  = 40
	stepWatchdogSweepOldest = 20
)

// stepWatchdogCursor is the last examined (idle_since, issue_id) key. The zero
// value means "from the start".
type stepWatchdogCursor struct {
	idleSince time.Time
	issueID   pgtype.UUID
}

func (c stepWatchdogCursor) isZero() bool { return c.idleSince.IsZero() || !c.issueID.Valid }

// String encodes the cursor for the scheduler's execution row.
func (c stepWatchdogCursor) String() string {
	if c.isZero() {
		return ""
	}
	return c.idleSince.UTC().Format(time.RFC3339Nano) + "|" + uuidToString(c.issueID)
}

// parseStepWatchdogCursor decodes String. Anything malformed means "from the
// start": a bad cursor must never stop the sweep.
func parseStepWatchdogCursor(raw string) stepWatchdogCursor {
	stamp, id, ok := strings.Cut(raw, "|")
	if !ok {
		return stepWatchdogCursor{}
	}
	t, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil {
		return stepWatchdogCursor{}
	}
	u, err := util.ParseUUID(id)
	if err != nil {
		return stepWatchdogCursor{}
	}
	return stepWatchdogCursor{idleSince: t, issueID: u}
}

type stepWatchdogCandidate struct {
	row    db.ListCorrectedIdleStartedGuardIssuesRow
	policy stepWatchdogPolicy
}

func (c stepWatchdogCandidate) cursor() stepWatchdogCursor {
	return stepWatchdogCursor{idleSince: c.row.IdleSince.Time, issueID: c.row.ID}
}

func candidateBefore(a, b stepWatchdogCandidate) bool {
	if !a.row.IdleSince.Time.Equal(b.row.IdleSince.Time) {
		return a.row.IdleSince.Time.Before(b.row.IdleSince.Time)
	}
	return uuidToString(a.row.ID) < uuidToString(b.row.ID)
}

// stepWatchdogPage reads at most limit candidates after the cursor from every
// on workspace and keeps the first limit of the merged set. Per-workspace
// reads are bounded by the same limit, so no read is unbounded.
func (h *Handler) stepWatchdogPage(ctx context.Context, workspaces []db.ListStepWatchdogOnWorkspacesRow, after stepWatchdogCursor, limit int) ([]stepWatchdogCandidate, error) {
	var failures error
	var merged []stepWatchdogCandidate
	for _, ws := range workspaces {
		policy := stepWatchdogPolicyFromSettings(ws.Settings)
		if !policy.CanMutate() {
			continue
		}
		rows, err := h.Queries.ListCorrectedIdleStartedGuardIssues(ctx, correctedCandidateParams(ws.ID, policy, after, int32(limit)))
		if err != nil {
			failures = errors.Join(failures, err)
			continue
		}
		for _, row := range rows {
			merged = append(merged, stepWatchdogCandidate{row: row, policy: policy})
		}
	}
	sort.SliceStable(merged, func(i, j int) bool { return candidateBefore(merged[i], merged[j]) })
	if len(merged) > limit {
		merged = merged[:limit]
	}
	return merged, failures
}

// sweepStepWatchdogRecovery is the T2 trigger: for every workspace with
// step_watchdog.mode=on, recover issues that stayed idle past the threshold.
// An occurrence that already has a recover row belongs to the recovery
// monitor, so the sweep leaves it alone. Mode is read again at claim and
// admission, so a workspace turned off after planning gets no mutation.
// It returns the cursor for the next sweep.
func (h *Handler) sweepStepWatchdogRecovery(ctx context.Context, cursor stepWatchdogCursor) (stepWatchdogCursor, error) {
	workspaces, err := h.Queries.ListStepWatchdogOnWorkspaces(ctx)
	if err != nil {
		return cursor, err
	}
	oldest, failures := h.stepWatchdogPage(ctx, workspaces, stepWatchdogCursor{}, stepWatchdogSweepOldest)
	after := cursor
	if after.isZero() && len(oldest) == stepWatchdogSweepOldest {
		after = oldest[len(oldest)-1].cursor() // the first window starts past the deadline-first rows
	}
	windowSize := stepWatchdogSweepBatch - stepWatchdogSweepOldest
	window, err := h.stepWatchdogPage(ctx, workspaces, after, windowSize)
	failures = errors.Join(failures, err)
	next := stepWatchdogCursor{} // a short page means the set is exhausted: wrap to the start
	if len(window) == windowSize {
		next = window[len(window)-1].cursor()
	}
	seen := map[string]bool{}
	for _, candidate := range append(oldest, window...) {
		id := uuidToString(candidate.row.ID)
		if seen[id] {
			continue
		}
		seen[id] = true
		if ctx.Err() != nil {
			return cursor, errors.Join(failures, ctx.Err())
		}
		finding, ok, err := h.correctedFinding(ctx, candidate.policy, candidate.row)
		if err != nil {
			failures = errors.Join(failures, err)
			continue
		}
		if ok && finding.CanMutate {
			failures = errors.Join(failures, h.recoverIdleFinding(ctx, finding))
		}
	}
	return next, failures
}

func (h *Handler) recoverIdleFinding(ctx context.Context, finding correctedStepWatchdogFinding) error {
	issue, err := h.Queries.GetIssue(ctx, finding.IssueID)
	if err != nil {
		return err
	}
	occ, err := resolveRecoveryOccurrence(ctx, h.Queries, issue)
	if err != nil {
		return err
	}
	actions, err := h.Queries.ListIssueStepWatchdogActionsForIssue(ctx, issue.ID)
	if err != nil {
		return err
	}
	for _, a := range actions {
		if a.Action == "recover" && a.OccurrenceKey == occ.Key {
			return nil
		}
	}
	return h.recoverRouted(ctx, recoveryTriggerElapsed, issue, "idle-without-continuation", finding.IdleSince, true)
}
