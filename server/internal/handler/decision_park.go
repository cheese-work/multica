package handler

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/pkg/dbid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/issuestatus"
	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// decisionPark is the issue_decision_park record of a park: what the issue was
// before a decision request parked it, so the answer can put it back. It lives
// in its own table because issue.metadata holds primitive values only.
type decisionPark struct {
	Status string `json:"status"`
	// To is the waiting status the park wrote.
	To string `json:"to"`
	// ReadinessID, Readiness and Set drain legacy park rows that mutated a custom property before unpark.
	ReadinessID string          `json:"readiness_id,omitempty"`
	Readiness   json.RawMessage `json:"readiness,omitempty"`
	Set         json.RawMessage `json:"set,omitempty"`
}

// parkIssueForDecision moves an issue that opened a decision request to its
// waiting status (need_decision, else blocked) and records what it replaced.
// It runs in the request transaction, under the issue lock. It leaves a
// terminal or already waiting issue, and one whose workflow lists neither
// status, as it is.
func parkIssueForDecision(ctx context.Context, queries *db.Queries, issue db.Issue) (db.Issue, *db.ActivityLog, error) {
	category, err := issuestatus.CategoryWithError(ctx, queries, issue.WorkspaceID, issue.Status)
	if err != nil || category == issuestatus.CategoryDone || category == issuestatus.CategoryClosed {
		return issue, nil, err
	}
	target, err := decisionParkTarget(ctx, queries, issue)
	if err != nil {
		return issue, nil, err
	}
	// An issue already `blocked` with no need_decision step to move to still gets
	// a park record, so the answer can resume it (CHE-5239). A record already
	// there keeps the prior state of the first card.
	staysBlocked := target == issuestatus.Blocked && issue.Status == target
	if target == "" || issue.Status == target && !staysBlocked {
		return issue, nil, nil
	}
	if staysBlocked {
		if _, err := queries.GetIssueDecisionPark(ctx, db.GetIssueDecisionParkParams{IssueID: issue.ID, WorkspaceID: issue.WorkspaceID}); err == nil {
			return issue, nil, nil
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return issue, nil, err
		}
	}
	if err := writeDecisionPark(ctx, queries, issue, issue.Status, target); err != nil {
		return issue, nil, err
	}
	if staysBlocked {
		return issue, nil, nil
	}
	updated, err := queries.UpdateIssueStatus(ctx, db.UpdateIssueStatusParams{ID: issue.ID, Status: target, WorkspaceID: issue.WorkspaceID})
	if err != nil {
		return issue, nil, err
	}
	recorded, err := recordSystemStatusChange(ctx, queries, issue, updated, service.StatusCauseDecision, nil)
	return updated, recorded, err
}

// decisionParkTarget is the waiting status a park writes: need_decision, else
// blocked, whichever the issue's workflow lists. Empty when it lists neither.
func decisionParkTarget(ctx context.Context, queries *db.Queries, issue db.Issue) (string, error) {
	for _, candidate := range []string{idleGuardNeedDecision, issuestatus.Blocked} {
		available, err := statusAvailableToIssue(ctx, queries, issue, candidate)
		if err != nil {
			return "", err
		}
		if available {
			return candidate, nil
		}
	}
	return "", nil
}

// writeDecisionPark inserts the park record of an issue that waits in target;
// priorStatus is what the answer restores.
func writeDecisionPark(ctx context.Context, queries *db.Queries, issue db.Issue, priorStatus, target string) error {
	return queries.InsertIssueDecisionPark(ctx, db.InsertIssueDecisionParkParams{
		IssueID: issue.ID, WorkspaceID: issue.WorkspaceID, PriorStatus: priorStatus, ToStatus: target,
	})
}

// unparkIssueAfterDecision puts a parked issue back once its last open
// decision request is closed and every answer is delivered. `delivering` lists
// the answers the caller is delivering now. Run it under the issue lock. An issue someone
// moved on in the meantime keeps its status; only the record goes.
func unparkIssueAfterDecision(ctx context.Context, queries *db.Queries, issue db.Issue, delivering []db.DecisionAnswer) (db.Issue, *db.ActivityLog, error) {
	row, err := queries.GetIssueDecisionPark(ctx, db.GetIssueDecisionParkParams{IssueID: issue.ID, WorkspaceID: issue.WorkspaceID})
	if errors.Is(err, pgx.ErrNoRows) {
		return issue, nil, nil
	}
	if err != nil {
		return issue, nil, err
	}
	park := decisionPark{Status: row.PriorStatus, To: row.ToStatus, ReadinessID: row.ReadinessID.String, Readiness: row.PriorReadiness, Set: row.SetValue}
	requests, err := queries.ListDecisionRequestsByIssue(ctx, db.ListDecisionRequestsByIssueParams{WorkspaceID: issue.WorkspaceID, IssueID: issue.ID})
	if err != nil {
		return issue, nil, err
	}
	for _, request := range requests {
		if request.Status == "open" {
			return issue, nil, nil
		}
		if request.Status != "answered" || slices.ContainsFunc(delivering, func(answer db.DecisionAnswer) bool { return answer.DecisionRequestID == request.ID }) {
			continue
		}
		// An answered request holds the park until its answer is delivered.
		answer, err := queries.LockDecisionLiveAnswer(ctx, db.LockDecisionLiveAnswerParams{WorkspaceID: issue.WorkspaceID, ID: request.ID})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return issue, nil, err
		}
		if err == nil && !answer.WokenAt.Valid {
			return issue, nil, nil
		}
	}
	var recorded *db.ActivityLog
	if issue.Status == park.To {
		if park.ReadinessID != "" && readinessUnchanged(issue, park) {
			if len(park.Readiness) == 0 {
				_, err = queries.DeleteIssuePropertyValue(ctx, db.DeleteIssuePropertyValueParams{WorkspaceID: issue.WorkspaceID, ID: issue.ID, Key: park.ReadinessID})
			} else {
				_, err = queries.SetIssuePropertyValue(ctx, db.SetIssuePropertyValueParams{WorkspaceID: issue.WorkspaceID, ID: issue.ID, Key: park.ReadinessID, Value: park.Readiness})
			}
			if err != nil {
				return issue, nil, err
			}
		}
		previous := issue
		target := park.Status
		if len(delivering) > 0 { // an answer starts a run; a cancellation does not
			if target, err = unparkTarget(ctx, queries, issue, park); err != nil {
				return previous, nil, err
			}
		}
		var engineer pgtype.UUID // set when the Router must give way to a resolved author
		if target != issue.Status && issue.AssigneeType.String == issueworkflow.HandlerAgent && routerHoldsAuthorStep(ctx, queries, issue, target) {
			// The Router routes, it does not implement (CHE-12075): resolve the
			// eligible author and hand the step to it; when none resolves the
			// move is refused visibly and the issue keeps its routing status.
			humans, herr := authorHumans(ctx, queries, issue.WorkspaceID, subjectOf(issue))
			if herr == nil && humans.AuthorID.Valid && !routerAgentSet(ctx, queries, issue.WorkspaceID, routerScope(ctx, queries, issue.WorkspaceID, issue.WorkflowID, issue.ProjectID))(humans.AuthorID) {
				engineer = humans.AuthorID
			} else {
				// Every card is answered and the resume is refused: the issue must not
				// sit in the waiting status with nothing left to wait for (CHE-12570).
				// It lands in blocked, with the refusal on record, when its workflow
				// lists that status; otherwise it keeps its status.
				landing := issue.Status
				if landing != issuestatus.Blocked {
					if available, aerr := statusAvailableToIssue(ctx, queries, issue, issuestatus.Blocked); aerr != nil {
						return previous, nil, aerr
					} else if available {
						landing = issuestatus.Blocked
					}
				}
				scope := routerScope(ctx, queries, issue.WorkspaceID, issue.WorkflowID, issue.ProjectID)
				content := "Decision answered, but the resume to `" + target + "` is refused: " + newRouterHasNoAuthorError(ctx, queries, issue.WorkspaceID, scope, issue.Title, issue.AssigneeID).Reason() + ". "
				if landing != issue.Status {
					content += "The issue moves to `" + landing + "` so it does not wait on a decision nobody can act on."
				} else {
					content += "The issue stays in `" + issue.Status + "`."
				}
				if _, cerr := queries.CreateComment(ctx, db.CreateCommentParams{
					ID: dbid.NewV7(), IssueID: issue.ID, WorkspaceID: issue.WorkspaceID,
					AuthorType: "system", AuthorID: pgtype.UUID{Valid: true}, Type: "system",
					Content: content,
				}); cerr != nil {
					return previous, nil, cerr
				}
				target = landing
			}
		}
		if engineer.Valid {
			if issue, err = queries.UpdateIssue(ctx, db.UpdateIssueParams{
				ID: issue.ID, Status: pgtype.Text{String: target, Valid: true},
				AssigneeType: pgtype.Text{String: issueworkflow.HandlerAgent, Valid: true}, AssigneeID: engineer,
				PreserveProject: pgtype.Bool{Bool: true, Valid: true},
			}); err != nil {
				return previous, nil, err
			}
		} else if target != issue.Status {
			if issue, err = queries.UpdateIssueStatus(ctx, db.UpdateIssueStatusParams{ID: issue.ID, Status: target, WorkspaceID: issue.WorkspaceID}); err != nil {
				return previous, nil, err
			}
		}
		// Runs stamped with a step either side of the park follow the system move,
		// or their next status write is refused as stale.
		if err := queries.RestampActiveTasksWorkflowStep(ctx, db.RestampActiveTasksWorkflowStepParams{IssueID: issue.ID, ToStep: pgtype.Text{String: target, Valid: true}, FromSteps: []string{park.To, park.Status}}); err != nil {
			return previous, nil, err
		}
		if previous.Status != issue.Status {
			if recorded, err = recordSystemStatusChange(ctx, queries, previous, issue, service.StatusCauseDecision, nil); err != nil {
				return previous, nil, err
			}
		}
	}
	if err := queries.DeleteIssueDecisionPark(ctx, db.DeleteIssueDecisionParkParams{IssueID: issue.ID, WorkspaceID: issue.WorkspaceID}); err != nil {
		return issue, nil, err
	}
	return issue, recorded, nil
}

// unparkTarget is the status a parked issue returns to. An issue parked from
// `blocked` whose only blocker was the card has nothing left to wait for, so it
// resumes in `in_progress`; an armed wait elsewhere keeps it `blocked` (CHE-5239).
func unparkTarget(ctx context.Context, queries *db.Queries, issue db.Issue, park decisionPark) (string, error) {
	if park.Status != issuestatus.Blocked {
		return park.Status, nil
	}
	waiting, err := queries.IssueHasOpenWait(ctx, issue.ID)
	if err != nil || waiting {
		return park.Status, err
	}
	available, err := statusAvailableToIssue(ctx, queries, issue, issuestatus.InProgress)
	if err != nil || !available {
		return park.Status, err
	}
	return issuestatus.InProgress, nil
}

// readinessUnchanged reports whether Readiness still holds the value the park set.
func readinessUnchanged(issue db.Issue, park decisionPark) bool {
	var values map[string]json.RawMessage
	return json.Unmarshal(issue.Properties, &values) == nil && string(values[park.ReadinessID]) == string(park.Set)
}

// publishDecisionStatusChange announces a park or restore, after the commit.
func (handler *Handler) publishDecisionStatusChange(ctx context.Context, previous, updated db.Issue, recorded *db.ActivityLog, source string) {
	handler.publishSystemStatusChange(uuidToString(updated.WorkspaceID), recorded, map[string]any{
		"issue":            handler.issueResponseWithCategory(ctx, updated),
		"assignee_changed": false,
		"status_changed":   true,
		"prev_status":      previous.Status,
		"creator_type":     previous.CreatorType,
		"creator_id":       uuidToString(previous.CreatorID),
		"source":           source,
	})
}

// routerHoldsAuthorStep reports whether moving the issue to target would leave
// the workspace's Router as assignee of a non-routing (author) step.
func routerHoldsAuthorStep(ctx context.Context, queries *db.Queries, issue db.Issue, target string) bool {
	if !routerAgentSet(ctx, queries, issue.WorkspaceID, routerScope(ctx, queries, issue.WorkspaceID, issue.WorkflowID, issue.ProjectID))(issue.AssigneeID) {
		return false
	}
	cfg, err := loadRoutingAgent(ctx, queries, issue.WorkspaceID)
	if err != nil {
		return false
	}
	return !slices.Contains(cfg.Statuses, target)
}
