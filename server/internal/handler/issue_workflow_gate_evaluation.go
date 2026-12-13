package handler

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

// Gate evaluation evidence (CHE-10255, CHE-9779 step 5).
//
// When a status write moves an issue into a step that names a plugin gate,
// every entry gate of that step leaves one workflow_gate_evaluation row for the
// attempt: the verdict of the core gates and of the plugin gate side by side,
// so a rule that moves from a core gate to a plugin can be compared with its
// own past. checkEntry fills the evidence under the issue lock; the rows are
// written once the write has ended (commit, refusal, 409 or error), on their
// own, because a refusal rolls the transaction back and the refused attempt is
// the row that matters most (the pattern of flushRefusedIntakeCall).
//
// What a row holds is an allowlist, see the migration: no snapshot, header,
// signature, token or comment text. reason is the gate's own answer.

const (
	gateKindCore   = "core"
	gateKindPlugin = "plugin"

	gateVerdictAllow = "allow"
	gateVerdictDeny  = "deny"
	gateVerdictError = "error"
	gateVerdictStale = "stale"

	gateOutcomeCommitted = "committed"
	gateOutcomeRefused   = "refused"
	gateOutcomeStale     = "stale"
	gateOutcomeError     = "error"

	maxGateEvaluationReason = 500
)

// gateEvaluationRow is one gate's verdict in one attempt.
type gateEvaluationRow struct {
	gate, kind, mode, verdict, reason string
	invocationID                      pgtype.UUID
}

// gateEvidence is what one checkEntry saw, waiting for the write to end.
type gateEvidence struct {
	workflowID       pgtype.UUID
	issueID          pgtype.UUID
	workspaceID      pgtype.UUID
	from, to         string
	snapshotRevision int64
	lockedRevision   int64
	rows             []gateEvaluationRow
}

// recordGateEvidence keeps the verdicts of the step's entry gates for the flush.
// A step with no plugin gate in a mode other than off leaves no evidence; a
// stale attempt gave no verdict, so every gate of it reads stale.
func (w *workflowWrite) recordGateEvidence(locked db.Issue, def *issueworkflow.Definition, step issueworkflow.Step, to string, failed []issueworkflow.EntryFailure, stale bool) {
	if !def.ID.Valid || len(pluginGuardGates(step)) == 0 {
		return
	}
	snapshot := w.prev.Revision
	if w.guard != nil {
		snapshot = w.guard.revision
	}
	byGuard := map[string]issueworkflow.EntryFailure{}
	for _, f := range failed {
		if _, seen := byGuard[f.Guard]; !seen {
			byGuard[f.Guard] = f
		}
	}
	ev := &gateEvidence{
		workflowID: def.ID, issueID: locked.ID, workspaceID: locked.WorkspaceID,
		from: locked.Status, to: to, snapshotRevision: snapshot, lockedRevision: locked.Revision,
	}
	for _, e := range step.Entry {
		if e.Mode == issueworkflow.EntryModeOff {
			continue
		}
		g, err := issueworkflow.ParseGuard(e.Guard)
		if err != nil || g.Kind == issueworkflow.GuardUpstreamChecked {
			continue // EvaluateEntry skips them too
		}
		row := gateEvaluationRow{gate: e.Guard, kind: gateKindCore, mode: e.Mode}
		if g.Kind == issueworkflow.GuardPlugin {
			row.kind = gateKindPlugin
		}
		failure, denied := byGuard[e.Guard]
		switch {
		case stale:
			row.verdict, row.reason = gateVerdictStale, errEntryGateStale.Error()
		case g.Kind == issueworkflow.GuardPlugin:
			call, called := pluginGateCall{}, false
			if w.guard != nil {
				call, called = w.guard.calls[issueworkflow.PluginGateKey(g)]
			}
			switch {
			case !called || !call.answered || call.failed:
				// No plugin answer: the hook's on_error policy decided, or nothing did.
				row.verdict = gateVerdictError
				row.reason = firstNonEmpty(failure.Fact, call.failure, "no guard call was made for this write")
			case denied:
				row.verdict, row.reason = gateVerdictDeny, failure.Fact
			default:
				row.verdict = gateVerdictAllow
			}
			row.invocationID = call.invocationID
		case denied:
			row.verdict, row.reason = gateVerdictDeny, failure.Fact
		default:
			row.verdict = gateVerdictAllow
		}
		row.reason = boundedReason(row.reason)
		ev.rows = append(ev.rows, row)
	}
	w.evidence = ev
}

// boundedReason keeps a reason within the column's limit and valid UTF-8.
func boundedReason(s string) string {
	s = strings.ToValidUTF8(s, "")
	if utf8.RuneCountInString(s) <= maxGateEvaluationReason {
		return s
	}
	return string([]rune(s)[:maxGateEvaluationReason])
}

// gateWriteOutcome is how the write ended, from the error it returned.
func gateWriteOutcome(writeErr error) string {
	var gated *EntryGateError
	switch {
	case writeErr == nil:
		return gateOutcomeCommitted
	case errors.As(writeErr, &gated):
		return gateOutcomeRefused
	case errors.Is(writeErr, errEntryGateStale):
		return gateOutcomeStale
	}
	return gateOutcomeError
}

// flushGateEvaluations writes the evidence of a write that has ended. It runs
// on its own context: the caller's request may already be gone, and the row is
// what shows the attempt. A failed insert is logged and never changes the
// response.
func (h *Handler) flushGateEvaluations(ctx context.Context, w *workflowWrite, writeErr error) {
	if w == nil || w.evidence == nil {
		return
	}
	ev := w.evidence
	w.evidence = nil
	attempt := w.attemptID
	w.attemptID = pgtype.UUID{}
	if !attempt.Valid {
		attempt = dbid.NewV7()
	}
	outcome := gateWriteOutcome(writeErr)
	// A committed move names its own status_changed row, so the compare can tell
	// which move has evidence and which has none.
	var statusActivity pgtype.UUID
	if outcome == gateOutcomeCommitted {
		if rec := statusRecordFrom(ctx); rec != nil && rec.activity != nil {
			statusActivity = rec.activity.ID
		}
	}
	flushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	for _, row := range ev.rows {
		err := h.Queries.CreateWorkflowGateEvaluation(flushCtx, db.CreateWorkflowGateEvaluationParams{
			WorkspaceID: ev.workspaceID, WorkflowID: ev.workflowID, AttemptID: attempt, IssueID: ev.issueID,
			FromStatus: ev.from, ToStatus: ev.to,
			SnapshotRevision: ev.snapshotRevision, LockedRevision: ev.lockedRevision,
			Gate: row.gate, Kind: row.kind, Mode: row.mode, Verdict: row.verdict, Reason: row.reason,
			PluginInvocationID: row.invocationID, StatusActivityID: statusActivity, WriteOutcome: outcome,
		})
		if err != nil {
			slog.Warn("gate evaluation not recorded", "issue_id", uuidToString(ev.issueID), "gate", row.gate, "err", err)
			return
		}
	}
}
