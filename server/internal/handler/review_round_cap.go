package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/decisiontx"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

// The review-round cap (CHE-6192) stops a review loop at its third round,
// whichever way the reviewer hands the work back. A status move into
// agent_review is counted in reviewRoundsCapped; a reviewer's wakeup to the
// author (agent_review step 4b) leaves the issue in agent_review, so it is
// counted here. Either way the issue goes to need_decision and one decision
// card carries the round count.

const (
	activityHandoffWakeup = "review_handoff_wakeup"
	// reviewRoundsFingerprint prefixes the card's fingerprint; the cap's own
	// activity id follows, so each cap opens one card.
	reviewRoundsFingerprint = serverDecisionFingerprint + "review_rounds:"
)

// roundsCap is a cap a write recorded: how many rounds ran out and the
// activity that marks it.
type roundsCap struct {
	rounds     int
	activityID pgtype.UUID
}

// recordRoundsCap stores the cap marker, which restarts the count.
func recordRoundsCap(ctx context.Context, q *db.Queries, issue db.Issue, agentID pgtype.UUID) (pgtype.UUID, error) {
	row, err := q.CreateActivity(ctx, db.CreateActivityParams{
		ID: dbid.NewV7(), WorkspaceID: issue.WorkspaceID, IssueID: issue.ID, ActorType: strToText("agent"),
		ActorID: agentID, Action: activityRoundsCapped, Details: []byte(`{}`),
	})
	return row.ID, err
}

// openCappedCard opens the card for a write that capped the issue, after its
// commit.
func (h *Handler) openCappedCard(ctx context.Context, issue db.Issue, wf *workflowWrite) {
	if wf == nil || wf.capped == nil {
		return
	}
	h.ensureReviewRoundsCard(ctx, issue, *wf.capped)
}

const reviewRoundsCardAttempts = 3

// errNoCardRecipient means the issue has no owner or asking agent to ask.
var errNoCardRecipient = errors.New("review rounds: nobody to ask")
var errReviewRoundsHeld = errors.New("review rounds: issue or parent delivery stop is active")

// ensureReviewRoundsCard opens the cap's card. The issue is already in
// need_decision, so a failed attempt is retried, and when every attempt fails
// the issue gets a system comment that says the card is missing: need_decision
// never lacks its card silently.
func (h *Handler) ensureReviewRoundsCard(ctx context.Context, issue db.Issue, c roundsCap) {
	var err error
	for attempt := 1; attempt <= reviewRoundsCardAttempts; attempt++ {
		if held, holdErr := reviewRoundsHeld(ctx, h.Queries, issue); holdErr != nil {
			err = holdErr
			break
		} else if held {
			return
		}
		if err = h.openReviewRoundsCard(ctx, issue, c); err == nil || errors.Is(err, errNoCardRecipient) || errors.Is(err, errReviewRoundsHeld) {
			break
		}
		slog.Warn("review rounds: decision card not opened", "err", err, "attempt", attempt, "issue_id", uuidToString(issue.ID))
	}
	if err == nil || errors.Is(err, errReviewRoundsHeld) {
		return
	}
	slog.Error("review rounds: decision card missing", "err", err, "issue_id", uuidToString(issue.ID))
	if _, cerr := h.Queries.CreateComment(ctx, db.CreateCommentParams{
		ID: dbid.NewV7(), IssueID: issue.ID, WorkspaceID: issue.WorkspaceID,
		AuthorType: "system", AuthorID: pgtype.UUID{Valid: true}, Type: "system",
		Content: fmt.Sprintf("Review round limit: this issue has had %d review rounds without a PASS and is in need_decision, but the platform could not open its decision card. The issue owner decides: split the work or accept the current head.", c.rounds),
	}); cerr != nil {
		slog.Error("review rounds: missing-card notice not posted", "err", cerr, "issue_id", uuidToString(issue.ID))
	}
}

func reviewRoundsHeld(ctx context.Context, q *db.Queries, issue db.Issue) (bool, error) {
	stopped := func(metadata []byte) bool {
		var values map[string]json.RawMessage
		if json.Unmarshal(metadata, &values) != nil {
			return false
		}
		var value string
		if json.Unmarshal(values["delivery_stop"], &value) == nil && value == "stopped" {
			return true
		}
		var state struct {
			State string `json:"state"`
		}
		return json.Unmarshal(values["delivery_stop"], &state) == nil && state.State == "stopped"
	}
	if stopped(issue.Metadata) {
		return true, nil
	}
	if !issue.ParentIssueID.Valid {
		return false, nil
	}
	parent, err := q.GetIssue(ctx, issue.ParentIssueID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	return err == nil && stopped(parent.Metadata), nil
}

// openReviewRoundsCard opens the cap's decision request to the issue's owner.
func (h *Handler) openReviewRoundsCard(ctx context.Context, issue db.Issue, c roundsCap) error {
	var results []decisionRequestResult
	err := h.withPgxTx(ctx, func(tx pgx.Tx) error {
		q := h.Queries.WithTx(tx)
		held, err := reviewRoundsHeld(ctx, q, issue)
		if err != nil {
			return err
		}
		if held {
			return errReviewRoundsHeld
		}
		recipients, err := runBudgetRecipients(ctx, q, issue)
		if err != nil {
			return err
		}
		owners, err := runBudgetCardRecipients(ctx, q, issue, recipients)
		if err != nil {
			return err
		}
		plan, err := h.planRunBudgetDecisions(ctx, q, issue, owners)
		if err != nil {
			return err
		}
		if len(plan.lanes) == 0 {
			return errNoCardRecipient
		}
		// The comment takes the issue lock, after the decision locks.
		notice, err := q.CreateComment(ctx, db.CreateCommentParams{
			ID: dbid.NewV7(), IssueID: issue.ID, WorkspaceID: issue.WorkspaceID,
			AuthorType: "system", AuthorID: pgtype.UUID{Valid: true}, Type: "system",
			Content: fmt.Sprintf("Review round limit: this issue has had %d review rounds without a PASS. The platform did not start another round and moved the issue to need_decision. One decision request asks: split the work or accept the current head.", c.rounds),
		})
		if err != nil {
			return err
		}
		ask := reviewRoundsAsk(issue, c.rounds)
		ask.SourceCommentID = uuidToString(notice.ID)
		results, err = h.openRunBudgetAsk(ctx, q, issue, ask, reviewRoundsFingerprint+uuidToString(c.activityID), plan)
		return err
	})
	if err != nil {
		return err
	}
	h.publishRunBudgetDecisions(issue, results)
	return nil
}

func reviewRoundsAsk(issue db.Issue, rounds int) decisiontx.Ask {
	return decisiontx.Ask{
		ContextELI10:  fmt.Sprintf("%q has had %d review rounds without a PASS. The platform stopped the loop and moved the issue to Need Decision.", issue.Title, rounds),
		AgentDid:      fmt.Sprintf("The review recorded %d CHANGES verdicts. The platform stopped another review round so the coordinator can inspect the latest verdict and findings.", rounds),
		Decision:      "After checking the latest verdict and its open findings, should the work be split or should the issue return for another review?",
		StakesIfWrong: "Splitting too early adds work. Returning a candidate with unresolved blocking findings can repeat the same review loop.",
		Options: []decisiontx.AskOption{
			{Label: "Split the work", WhatHappens: "The same issue and session go on with less work: the part you name is removed from this issue and filed as one backlog issue that keeps its existing behavior. The round count so far, the exact candidate and the open findings carry over.", Pros: []string{"The reviewer's findings stay open on the same candidate", "The work that stays is smaller, so a review can settle it"}, Cons: []string{"The round count does not reset", "The removed work waits in the backlog"}, CostOrTime: "One backlog issue and the rounds still to run"},
			{Label: "Accept the current head", WhatHappens: "You accept the PR as it stands. The open findings are recorded as accepted risk and the issue goes on.", Pros: []string{"No more review runs"}, Cons: []string{"The findings stay in the code"}, CostOrTime: "Free"},
		},
		Recommendation:   "Coordinator: inspect the latest recorded verdict and open findings first, then recommend the next step.",
		DefaultIfNoReply: "No action. The issue stays in Need Decision and nothing runs on it.",
		SourceIssueID:    uuidToString(issue.ID),
	}
}

// reviewHandoffWakeup judges a new wakeup an agent makes: whether it is a
// reviewer's CHANGES handoff, a run at agent_review waking another agent on
// the issue that sits in agent_review. It returns the run, and false for any
// other wakeup.
func (h *Handler) reviewHandoffWakeup(ctx context.Context, issue db.Issue, source pgtype.UUID, in service.WakeupInput) (db.AgentTaskQueue, bool) {
	if !source.Valid || issue.Status != statusAgentReview {
		return db.AgentTaskQueue{}, false
	}
	run, err := h.Queries.GetAgentTask(ctx, source)
	if err != nil || run.IssueID != issue.ID || run.WorkflowStep.String != statusAgentReview || in.AgentID == uuidToString(run.AgentID) {
		return db.AgentTaskQueue{}, false
	}
	def, _, err := issueworkflow.ForIssue(ctx, h.Queries, issue.WorkspaceID, issue.WorkflowID, issue.ProjectID)
	if err != nil || def == nil || !def.Has(statusAgentReview) || !def.Has(statusNeedDecision) {
		return db.AgentTaskQueue{}, false
	}
	return run, true
}

// recordReviewHandoff counts the wakeup the reviewer made.
func (h *Handler) recordReviewHandoff(ctx context.Context, issue db.Issue, run db.AgentTaskQueue, wakeup db.IssueWakeup) {
	prID, head := runReviewHead(&run)
	details, _ := json.Marshal(map[string]string{"wakeup_id": uuidToString(wakeup.ID), "agent_id": uuidToString(wakeup.AgentID), "pull_request_id": prID, "head_sha": head})
	if _, err := h.Queries.CreateActivity(ctx, db.CreateActivityParams{
		ID: dbid.NewV7(), WorkspaceID: issue.WorkspaceID, IssueID: issue.ID, ActorType: strToText("agent"),
		ActorID: run.AgentID, Action: activityHandoffWakeup, Details: details,
	}); err != nil {
		slog.Warn("review rounds: handoff not recorded", "err", err, "issue_id", uuidToString(issue.ID))
	}
}
