package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// ActivityWorkflowFailover is the insert-only activity row recorded in the same
// transaction as a durable workflow failover decision (CHE-11539). It exists
// even when no task follows (no-start, blocked review).
const ActivityWorkflowFailover = "workflow_failover"

// WorkflowFailoverContextKey is the agent_task_queue.context key that carries
// the versioned failover provenance of a task.
const WorkflowFailoverContextKey = "workflow_failover"

// WorkflowFailoverContextVersion is the current shape of the context object.
const WorkflowFailoverContextVersion = 1

// FailoverRefusalEvidence is the normalized extra evidence of the typed
// reviewer-exhaustion outcome: a stable code and the candidate universe the
// refusal applied to. It never carries prompts, credentials or raw errors.
type FailoverRefusalEvidence struct {
	RefusalCode    string `json:"refusal_code,omitempty"`
	CandidateScope string `json:"candidate_scope,omitempty"`
}

// failoverCandidateEvidence is the stored candidate_evidence document.
type failoverCandidateEvidence struct {
	Candidates []FailoverCandidateEvidence `json:"candidates"`
	FailoverRefusalEvidence
	Fingerprint FailoverSelectionFingerprint `json:"fingerprint"`
}

// WorkflowFailoverTaskContext is the additive, versioned object merged into a
// task's context under the "workflow_failover" key.
type WorkflowFailoverTaskContext struct {
	Version            int    `json:"version"`
	DispatchDecisionID string `json:"dispatch_decision_id"`
	OriginalAgentID    string `json:"original_agent_id"`
	OriginalProvider   string `json:"original_provider"`
	SelectedAgentID    string `json:"selected_agent_id"`
	SelectedProvider   string `json:"selected_provider"`
	BreakerState       string `json:"breaker_state"`
	FailoverReason     string `json:"failover_reason"`
	Step               string `json:"step"`
}

// WorkflowFailoverRecord is what one persisted decision returns to its writer.
type WorkflowFailoverRecord struct {
	Decision db.WorkflowDispatchDecision
}

// ID is the decision's UUID in text form.
func (r WorkflowFailoverRecord) ID() string { return util.UUIDToString(r.Decision.ID) }

// FailoverDecisionRecordable reports whether the selector's result must be
// stored: a closed or unmatched route leaves no decision (the baseline stays).
func FailoverDecisionRecordable(dec FailoverDecision) bool {
	return dec.Reason != FailoverReasonNone
}

// PersistWorkflowFailoverDecision inserts the durable decision of the handoff
// committed at issue.Revision and its workflow_failover activity, through the
// caller's transaction. Any error is returned: the caller's transaction rolls
// back, so no alternate assignment exists without its decision.
func PersistWorkflowFailoverDecision(ctx context.Context, q *db.Queries, issue db.Issue, dec FailoverDecision, step string, refusal FailoverRefusalEvidence, actorType string, actorID pgtype.UUID) (WorkflowFailoverRecord, error) {
	if !FailoverDecisionRecordable(dec) {
		return WorkflowFailoverRecord{}, errors.New("workflow failover: no decision to record")
	}
	evidence, err := json.Marshal(failoverCandidateEvidence{
		Candidates:              nonNilCandidates(dec.Candidates),
		FailoverRefusalEvidence: refusal,
		Fingerprint:             dec.Fingerprint,
	})
	if err != nil {
		return WorkflowFailoverRecord{}, fmt.Errorf("workflow failover: encode evidence: %w", err)
	}
	selectedProvider := pgtype.Text{String: dec.SelectedProvider, Valid: dec.SelectedProvider != ""}
	row, err := q.InsertWorkflowDispatchDecision(ctx, db.InsertWorkflowDispatchDecisionParams{
		WorkspaceID:       issue.WorkspaceID,
		IssueID:           issue.ID,
		HandoffRevision:   issue.Revision,
		OriginalAgentID:   dec.OriginalAgentID,
		SelectedAgentID:   dec.SelectedAgentID,
		SelectedRuntimeID: dec.SelectedRuntimeID,
		OriginalProvider:  dec.OriginalProvider,
		SelectedProvider:  selectedProvider,
		Step:              step,
		Reason:            string(dec.Reason),
		BreakerState:      dec.BreakerState,
		ObservedAt:        pgtype.Timestamptz{Time: dec.ObservedAt, Valid: true},
		ConfigDigest:      dec.ConfigDigest,
		CandidateEvidence: evidence,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		// The guarded insert wrote nothing: a named issue, agent or runtime is
		// not in this workspace. Never persist an orphaned reference.
		return WorkflowFailoverRecord{}, errors.New("workflow failover: decision names an identity outside the workspace")
	}
	if err != nil {
		return WorkflowFailoverRecord{}, fmt.Errorf("workflow failover: insert decision: %w", err)
	}
	details := map[string]any{
		"dispatch_decision_id": util.UUIDToString(row.ID),
		"handoff_revision":     issue.Revision,
		"step":                 step,
		"reason":               string(dec.Reason),
		"breaker_state":        dec.BreakerState,
		"original_agent_id":    util.UUIDToString(dec.OriginalAgentID),
		"selected_agent_id":    util.UUIDToString(dec.SelectedAgentID),
		"selected_runtime_id":  util.UUIDToString(dec.SelectedRuntimeID),
		"original_provider":    dec.OriginalProvider,
		"selected_provider":    dec.SelectedProvider,
		"config_digest":        dec.ConfigDigest,
		"candidates":           nonNilCandidates(dec.Candidates),
	}
	// A pending run that already holds the selected agent's slot keeps its own
	// attribution (the enqueue coalesces onto it); say so here, under the issue
	// lock, instead of rewriting that run to look as if this decision made it.
	if dec.SelectedAgentID.Valid {
		pending, perr := q.PendingAssignmentTaskForAgent(ctx, db.PendingAssignmentTaskForAgentParams{IssueID: issue.ID, AgentID: dec.SelectedAgentID})
		switch {
		case perr == nil:
			details["deduplicated"] = true
			details["existing_task_id"] = util.UUIDToString(pending)
		case !errors.Is(perr, pgx.ErrNoRows):
			return WorkflowFailoverRecord{}, fmt.Errorf("workflow failover: read pending run: %w", perr)
		}
	}
	if refusal.RefusalCode != "" {
		details["refusal_code"] = refusal.RefusalCode
		details["candidate_scope"] = refusal.CandidateScope
	}
	raw, err := json.Marshal(details)
	if err != nil {
		return WorkflowFailoverRecord{}, fmt.Errorf("workflow failover: encode activity: %w", err)
	}
	params := db.CreateActivityParams{
		WorkspaceID: issue.WorkspaceID, IssueID: issue.ID,
		Action: ActivityWorkflowFailover, Details: raw,
	}
	if actorID.Valid && actorType != "" {
		params.ActorType = pgtype.Text{String: actorType, Valid: true}
		params.ActorID = actorID
	}
	if _, err := q.CreateActivity(ctx, params); err != nil {
		return WorkflowFailoverRecord{}, fmt.Errorf("workflow failover: write activity: %w", err)
	}
	return WorkflowFailoverRecord{Decision: row}, nil
}

func nonNilCandidates(in []FailoverCandidateEvidence) []FailoverCandidateEvidence {
	if in == nil {
		return []FailoverCandidateEvidence{}
	}
	return in
}

// workflowFailoverTaskContext builds the task context object of a decision.
func workflowFailoverTaskContext(row db.WorkflowDispatchDecision) WorkflowFailoverTaskContext {
	return WorkflowFailoverTaskContext{
		Version:            WorkflowFailoverContextVersion,
		DispatchDecisionID: util.UUIDToString(row.ID),
		OriginalAgentID:    util.UUIDToString(row.OriginalAgentID),
		OriginalProvider:   row.OriginalProvider,
		SelectedAgentID:    util.UUIDToString(row.SelectedAgentID),
		SelectedProvider:   row.SelectedProvider.String,
		BreakerState:       row.BreakerState,
		FailoverReason:     row.Reason,
		Step:               row.Step,
	}
}

// failoverContextForHandoff returns the JSON of the decision that belongs to
// this exact handoff: the issue's committed revision and the agent actually
// being enqueued. A wrong revision or another agent yields nil, never a
// borrowed decision.
func failoverContextForHandoff(ctx context.Context, q *db.Queries, issue db.Issue, agentID pgtype.UUID) ([]byte, error) {
	if !issue.ID.Valid || !agentID.Valid {
		return nil, nil
	}
	row, err := q.GetWorkflowDispatchDecisionForHandoff(ctx, db.GetWorkflowDispatchDecisionForHandoffParams{
		IssueID: issue.ID, HandoffRevision: issue.Revision, SelectedAgentID: agentID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("workflow failover: read decision: %w", err)
	}
	raw, err := json.Marshal(workflowFailoverTaskContext(row))
	if err != nil {
		return nil, fmt.Errorf("workflow failover: encode task context: %w", err)
	}
	return raw, nil
}

// FailoverDecisionIDFromTaskContext reads the decision ID stamped on a task, or
// "" when the task has none.
func FailoverDecisionIDFromTaskContext(taskContext []byte) string {
	if len(taskContext) == 0 {
		return ""
	}
	var doc struct {
		Failover *struct {
			DispatchDecisionID string `json:"dispatch_decision_id"`
		} `json:"workflow_failover"`
	}
	if json.Unmarshal(taskContext, &doc) != nil || doc.Failover == nil {
		return ""
	}
	return doc.Failover.DispatchDecisionID
}
