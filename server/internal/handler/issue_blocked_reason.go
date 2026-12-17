package handler

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/issuestatus"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

// Reason-coded blocked (CHE-13181). `multica issue status <id> blocked
// --reason-code <code>` names why an issue is blocked from a closed set, and
// the server routes the move without a Leader run where the code allows it:
//
//	human, access -> need_decision, no run
//	dependency    -> stays blocked with the owner; needs a blocked_on ref and
//	                 the owner's live wakeup on it, which links the entry so no
//	                 run starts; refused otherwise
//	review_gate   -> agent_review with a reviewer of a lab absent from every
//	                 author of the issue, else need_decision
//	obsolete      -> cancelled
//	host, other   -> stays blocked
//
// Whatever run a code still starts is capped at one per 24 hours per
// (issue, code); see blockedReasonOnDispatch.
const (
	blockedReasonMetadataKey = "blocked_reason_code"
	// activityBlockedReasonRecorded is the event row of every coded move.
	activityBlockedReasonRecorded = "blocked_reason_recorded"
	activityBlockedReasonRunPre   = "blocked_reason_run:"
	activityBlockedReasonLoop     = "blocked_reason_loop_breaker"
	activityBlockedReasonUnbound  = "blocked_reason_dependency_unbound"
	// blockedReasonRunWindow is the loop-breaker window.
	blockedReasonRunWindow = 24 * time.Hour

	blockedReasonDependencyRefusal = "reason_code dependency requires blocked_on: name what the issue waits for (" + blockedOnForms + ")"
	// blockedReasonUnboundRefusal refuses a dependency whose owner has no
	// wakeup on the ref: nothing would wake the issue when the ref holds, so the
	// move would only start a recovery run.
	blockedReasonUnboundRefusal = "reason_code dependency requires a live condition wakeup of the issue's agent owner on the blocked_on ref (an enabled wakeup that runs on timeout and ends within 7 days); create it first with the matching multica issue wakeup create flag, then repeat the move"
)

// blockedReasonCodes is the validated enum, in the order the CLI lists it.
var blockedReasonCodes = []string{"human", "dependency", "host", "access", "review_gate", "obsolete", "other"}

// blockedReasonFacts is what the router reads about the issue and its workflow.
type blockedReasonFacts struct {
	HasBlockedOn bool
	// DependencyBound is whether the issue's agent owner has a live wakeup on
	// the blocked_on ref.
	DependencyBound bool
	// BlockedHandsOff is whether the workflow's blocked step hands the issue to
	// a handler, which a dependency move must not let take it from the owner.
	BlockedHandsOff       bool
	NeedDecisionAvailable bool
	CancelledAvailable    bool
	AgentReviewAvailable  bool
	// ReviewerFound is whether the independent-reviewer pick found one.
	ReviewerFound bool
}

// blockedReasonRoute is the routing decision. An empty Status keeps the issue
// blocked.
type blockedReasonRoute struct {
	Status       string
	SuppressRun  bool
	PickReviewer bool
	// KeepOwner keeps the current assignee through the blocked handoff.
	KeepOwner bool
	Note      string
	Refusal   string
}

// routeBlockedReason is the deterministic router: no model, no I/O.
func routeBlockedReason(code string, f blockedReasonFacts) blockedReasonRoute {
	switch code {
	case "human", "access":
		if f.NeedDecisionAvailable {
			return blockedReasonRoute{Status: idleGuardNeedDecision, SuppressRun: true}
		}
	case "dependency":
		if !f.HasBlockedOn {
			return blockedReasonRoute{Refusal: blockedReasonDependencyRefusal}
		}
		if !f.DependencyBound {
			return blockedReasonRoute{Refusal: blockedReasonUnboundRefusal}
		}
		return blockedReasonRoute{KeepOwner: f.BlockedHandsOff}
	case "review_gate":
		if f.AgentReviewAvailable && f.ReviewerFound {
			return blockedReasonRoute{Status: statusAgentReview, PickReviewer: true}
		}
		if f.NeedDecisionAvailable {
			return blockedReasonRoute{Status: idleGuardNeedDecision, SuppressRun: true, Note: reviewGateDiversityNotSatisfiable}
		}
	case "obsolete":
		if f.CancelledAvailable {
			return blockedReasonRoute{Status: issuestatus.Cancelled, SuppressRun: true}
		}
	}
	return blockedReasonRoute{}
}

// parseBlockedReason validates the request's reason_code. It returns "" when
// the field is absent. The code is refused on any move that does not end in
// blocked and when it is outside the enum.
func parseBlockedReason(w http.ResponseWriter, req *UpdateIssueRequest, rawFields map[string]json.RawMessage, statusKey string) (string, bool) {
	if _, present := rawFields["reason_code"]; !present {
		return "", true
	}
	if statusKey != issuestatus.Blocked {
		writeError(w, http.StatusBadRequest, "reason_code is only accepted on a move to blocked")
		return "", false
	}
	if req.ReasonCode != nil && slices.Contains(blockedReasonCodes, *req.ReasonCode) {
		return *req.ReasonCode, true
	}
	writeError(w, http.StatusBadRequest, "reason_code must be one of: "+strings.Join(blockedReasonCodes, ", "))
	return "", false
}

// blockedReasonPlan is a routing decision applied to one write.
type blockedReasonPlan struct {
	code     string
	route    blockedReasonRoute
	reviewer pgtype.UUID
	// owner is the issue's agent assignee, kept through a dependency move.
	owner pgtype.UUID
}

// planBlockedReason reads the facts and routes. It is read-only, so a refusal
// leaves the issue unchanged.
func (h *Handler) planBlockedReason(ctx context.Context, prev db.Issue, code, blockedOn string) (blockedReasonPlan, error) {
	plan := blockedReasonPlan{code: code}
	facts := blockedReasonFacts{HasBlockedOn: blockedOn != ""}
	available := func(status string, into *bool) error {
		ok, err := statusAvailableToIssue(ctx, h.Queries, prev, status)
		*into = ok
		return err
	}
	switch code {
	case "human", "access":
		if err := available(idleGuardNeedDecision, &facts.NeedDecisionAvailable); err != nil {
			return plan, err
		}
	case "dependency":
		if blockedOn != "" && prev.AssigneeType.String == "agent" && prev.AssigneeID.Valid {
			bound, err := h.dependencyBound(ctx, prev, blockedOn)
			if err != nil {
				return plan, err
			}
			facts.DependencyBound, plan.owner = bound, prev.AssigneeID
		}
		def, _, err := issueworkflow.ForIssue(ctx, h.Queries, prev.WorkspaceID, prev.WorkflowID, prev.ProjectID)
		if err != nil {
			return plan, err
		}
		if def != nil {
			step, ok := def.Step(issuestatus.Blocked)
			facts.BlockedHandsOff = ok && step.HandsOff()
		}
	case "obsolete":
		if err := available(issuestatus.Cancelled, &facts.CancelledAvailable); err != nil {
			return plan, err
		}
	case "review_gate":
		if err := available(idleGuardNeedDecision, &facts.NeedDecisionAvailable); err != nil {
			return plan, err
		}
		if err := available(statusAgentReview, &facts.AgentReviewAvailable); err != nil {
			return plan, err
		}
		if facts.AgentReviewAvailable {
			guard, err := h.loadReviewerGuard(ctx, h.Queries, prev.ID)
			if err != nil {
				return plan, err
			}
			if prev.Status == statusAgentReview && prev.AssigneeType.String == "agent" {
				// The reviewer asking for a re-pick is not handed the review again.
				current := prev.AssigneeID
				guard.admit = func(_ context.Context, agent db.Agent) bool { return agent.ID != current }
			}
			picked, found, refusal := h.pickReviewer(ctx, h.Queries, prev.WorkspaceID, prev.Title, prev.ParentIssueID, guard)
			var notIndependent *ReviewIndependenceError
			if refusal != nil && !errors.As(refusal, &notIndependent) {
				return plan, refusal
			}
			facts.ReviewerFound, plan.reviewer = found, picked
		}
	}
	plan.route = routeBlockedReason(code, facts)
	if plan.route.Note != "" {
		plan.route.Note = reviewGateDiversityNotSatisfiable
	}
	return plan, nil
}

// dependencyBound reports whether the issue's agent owner has a live wakeup on
// ref that the blocked entry can link to: the wakeup the dispatch hook links.
func (h *Handler) dependencyBound(ctx context.Context, issue db.Issue, ref string) (bool, error) {
	candidates, err := h.Queries.ListBlockedEntryLinkCandidates(ctx, db.ListBlockedEntryLinkCandidatesParams{IssueID: issue.ID, AgentID: issue.AssigneeID})
	if err != nil {
		return false, err
	}
	for _, w := range candidates {
		if blockedOnMatches(ref, w) {
			return service.WakeupRunAdmitted(ctx, h.Queries, issue.ID, issue.AssigneeID), nil
		}
	}
	return false, nil
}

// recordBlockedReason runs in the status write's transaction. It stores the
// code in metadata while the issue is blocked, removes a stale one otherwise,
// and writes the event row of a coded move. It returns the issue to publish.
func recordBlockedReason(ctx context.Context, q *db.Queries, issue db.Issue, from, code, note string) (db.Issue, error) {
	had := metadataString(issue.Metadata, blockedReasonMetadataKey) != ""
	switch {
	case issue.Status == issuestatus.Blocked && code != "":
		if _, err := setIssueMetadataValue(ctx, q, issue.WorkspaceID, issue.ID, blockedReasonMetadataKey, code); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			// No row: a repeat of the same code changes nothing.
			return issue, err
		}
	case had:
		if _, err := q.DeleteIssueMetadataKey(ctx, db.DeleteIssueMetadataKeyParams{WorkspaceID: issue.WorkspaceID, ID: issue.ID, Key: blockedReasonMetadataKey}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return issue, err
		}
	default:
		if code == "" {
			return issue, nil
		}
	}
	if code != "" {
		details := map[string]string{"reason_code": code, "from": from, "to": issue.Status}
		if note != "" {
			details["note"] = note
		}
		raw, _ := json.Marshal(details)
		if _, err := q.CreateActivity(ctx, db.CreateActivityParams{
			ID: dbid.NewV7(), WorkspaceID: issue.WorkspaceID, IssueID: issue.ID,
			ActorType: strToText("system"), Action: activityBlockedReasonRecorded, Details: raw,
		}); err != nil {
			return issue, err
		}
	}
	return q.GetIssue(ctx, issue.ID)
}

// blockedReasonOnDispatch runs for a blocked entry before its run starts.
//   - dependency: an owner's live wakeup on the blocked_on ref links the entry
//     in any blocked_run_skip mode, so no run starts. Without one the entry
//     keeps its run, so nothing is stranded, and an activity row says why.
//   - every code: at most one run per 24 hours per (issue, code). A repeat
//     starts no run.
//
// It returns skip = true when no run may start, else a func the caller runs
// with whether a run started.
func (h *Handler) blockedReasonOnDispatch(ctx context.Context, issue db.Issue, agentID, intentID pgtype.UUID) (skip bool, after func(started bool)) {
	code := metadataString(issue.Metadata, blockedReasonMetadataKey)
	if code == "" || issue.Status != issuestatus.Blocked {
		return false, nil
	}
	if code == "dependency" {
		_, details, linked, err := h.linkBlockedEntryInTx(ctx, h.Queries, issue, agentID)
		if err != nil {
			h.logBlockedReason("dependency link not recorded; the run starts", issue, err)
		} else if linked {
			h.recordReviewActivity(ctx, issue.ID, "system", "", activityBlockedEntryLinked, details)
			h.skipHandoffIntent(ctx, intentID, "blocked_entry_linked")
			return true, nil
		} else {
			h.recordReviewActivity(ctx, issue.ID, "system", "", activityBlockedReasonUnbound, map[string]string{"blocked_on": metadataString(issue.Metadata, blockedOnMetadataKey)})
		}
	}
	prior, err := h.Queries.GetLatestIssueActivityByAction(ctx, db.GetLatestIssueActivityByActionParams{IssueID: issue.ID, Action: activityBlockedReasonRunPre + code})
	switch {
	case err == nil && time.Since(prior.CreatedAt.Time) < blockedReasonRunWindow:
		h.recordReviewActivity(ctx, issue.ID, "system", "", activityBlockedReasonLoop, map[string]string{"reason_code": code})
		h.skipHandoffIntent(ctx, intentID, "blocked_reason_loop_breaker")
		return true, nil
	case err != nil && !errors.Is(err, pgx.ErrNoRows):
		h.logBlockedReason("loop-breaker read failed; the run starts", issue, err)
		return false, nil
	}
	return false, func(started bool) {
		if started {
			h.recordReviewActivity(ctx, issue.ID, "system", "", activityBlockedReasonRunPre+code, map[string]string{"reason_code": code})
		}
	}
}

func (h *Handler) logBlockedReason(msg string, issue db.Issue, err error) {
	slog.Warn("blocked reason: "+msg, "err", err, "issue_id", uuidToString(issue.ID))
}

// blockedReasonPreview is how a coded move to blocked changes a handoff
// preview: the status the move lands on, who the route hands it to, and
// whether it enters that step again.
type blockedReasonPreview struct {
	status   string
	assignee *HandoffAssigneeRequest
	reenter  bool
	// suppressRun is whether the write assigns without starting a run.
	suppressRun bool
}

// previewBlockedReason routes the reason_code and blocked_on of a handoff
// preview exactly as the status write does, so the confirmation names the
// handler the write resolves (CHE-13188). It returns ok = false after writing
// the refusal the write would give. Without a code it changes nothing.
func (h *Handler) previewBlockedReason(w http.ResponseWriter, r *http.Request, issue db.Issue, statusKey string) (blockedReasonPreview, bool) {
	query := r.URL.Query()
	var req UpdateIssueRequest
	rawFields := map[string]json.RawMessage{}
	if query.Has("blocked_on") {
		ref := query.Get("blocked_on")
		req.BlockedOn = &ref
		rawFields["blocked_on"] = nil
	}
	if query.Has("reason_code") {
		code := query.Get("reason_code")
		req.ReasonCode = &code
		rawFields["reason_code"] = nil
	}
	blockedOn, ok := h.parseBlockedOn(r.Context(), w, &req, rawFields, issue.WorkspaceID, statusKey)
	if !ok {
		return blockedReasonPreview{}, false
	}
	code, ok := parseBlockedReason(w, &req, rawFields, statusKey)
	if !ok {
		return blockedReasonPreview{}, false
	}
	out := blockedReasonPreview{status: statusKey}
	if code == "" {
		return out, true
	}
	plan, err := h.planBlockedReason(r.Context(), issue, code, blockedOn)
	if err != nil {
		slog.Error("handoff preview: route blocked reason", "error", err, "issue_id", uuidToString(issue.ID))
		writeError(w, http.StatusInternalServerError, "failed to route reason_code")
		return blockedReasonPreview{}, false
	}
	if plan.route.Refusal != "" {
		writeError(w, http.StatusBadRequest, plan.route.Refusal)
		return blockedReasonPreview{}, false
	}
	if plan.route.Status != "" {
		out.status = plan.route.Status
	}
	out.suppressRun = plan.route.SuppressRun
	if plan.route.PickReviewer && plan.reviewer.Valid {
		out.assignee = &HandoffAssigneeRequest{Type: "agent", ID: uuidToString(plan.reviewer)}
		out.reenter = issue.Status == statusAgentReview
	}
	if plan.route.KeepOwner && issue.Status != issuestatus.Blocked {
		out.assignee = &HandoffAssigneeRequest{Type: "agent", ID: uuidToString(plan.owner)}
	}
	return out, true
}
