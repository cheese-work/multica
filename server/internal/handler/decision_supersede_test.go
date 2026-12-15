package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func supersedeHTTPRequest(openID string, body map[string]any, actorSource, userID, agentID, taskID string) *http.Request {
	req := newRequest(http.MethodPost, "/api/decisions/"+openID+"/supersede", body)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", openID)
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	req.Header.Set("X-Actor-Source", actorSource)
	if userID != "" {
		req.Header.Set("X-User-ID", userID)
	}
	if agentID != "" {
		req.Header.Set("X-Agent-ID", agentID)
	}
	if taskID != "" {
		req.Header.Set("X-Task-ID", taskID)
	}
	return req
}

func seedAnsweredParentDecision(t *testing.T, workspaceID, issueID, agentID, humanID, class string, answeredByUser *string, disclaimed bool) (requestID, answerID string) {
	t.Helper()
	sessionID := dbfx.ChatSession(t, agentID, testutil.Cols{"creator_id": humanID, "workspace_id": workspaceID})
	commentID := dbfx.Insert(t, "comment", testutil.Cols{
		"workspace_id": workspaceID, "issue_id": issueID,
		"author_type": "agent", "author_id": agentID, "content": "Umbrella question",
	})
	requestID = dbfx.Insert(t, "decision_request", testutil.Cols{
		"workspace_id": workspaceID, "issue_id": issueID, "asking_agent_id": agentID,
		"human_user_id": humanID, "chat_session_id": sessionID, "issue_comment_id": commentID,
		"ask": "Target main for multica PRs", "escalation_class": class,
		"origin": "asked", "status": "answered",
	})
	answerCommentID := dbfx.Insert(t, "comment", testutil.Cols{
		"workspace_id": workspaceID, "issue_id": issueID,
		"author_type": "agent", "author_id": agentID, "content": "Recorded umbrella answer",
	})
	cols := testutil.Cols{
		"decision_request_id": requestID,
		"content_snapshot":    "Target main",
		"effective_at":        time.Now().Add(-time.Minute),
		"issue_comment_id":    answerCommentID,
		"answer_source":       "card",
		"chat_message_ids":    "{}",
	}
	if answeredByUser != nil {
		cols["answered_by_user_id"] = *answeredByUser
	} else {
		cols["answer_source"] = "agent_record"
		cols["source_chat_session_id"] = sessionID
		cols["chat_message_ids"] = "{" + dbfx.Insert(t, "chat_message", testutil.Cols{"chat_session_id": sessionID, "role": "user", "content": "go"}) + "}"
		cols["answered_by_task_id"] = dbfx.Task(t, agentID, testutil.Cols{"issue_id": issueID, "status": "completed", "runtime_id": handlerTestRuntimeID(t)})
	}
	if disclaimed {
		cols["disclaimed_at"] = time.Now()
		cols["disclaim_reason"] = "human"
	}
	answerID = dbfx.Insert(t, "decision_answer", cols)
	return requestID, answerID
}

func TestSupersedeDecisionValidAttestedAnswer(t *testing.T) {
	ensureParkCatalog(t)
	parent := newSingleCallFixture(t)
	child := newSingleCallFixture(t)
	dbfx.Exec(t, `UPDATE member SET role = 'owner' WHERE workspace_id = $1 AND user_id = $2`, testWorkspaceID, child.humanID)
	dbfx.Exec(t, `UPDATE issue SET parent_issue_id = $1, status = 'in_progress' WHERE id = $2`, parent.issueID, child.issueID)
	t.Cleanup(func() { dbfx.Exec(t, `DELETE FROM issue_decision_park WHERE issue_id = $1`, child.issueID) })

	// Open a product_direction card on child (which parks child into need_decision).
	body := child.body()
	body["escalation_class"] = "product_direction"
	var opened map[string]any
	testutil.Call(t, testHandler.RequestDecision, child.call(body)).Want(http.StatusCreated).JSON(&opened)
	openID := opened["id"].(string)

	var parkedStatus string
	dbfx.QueryRow(t, `SELECT status FROM issue WHERE id = $1`, child.issueID).Scan(&parkedStatus)
	if parkedStatus != "need_decision" {
		t.Fatalf("child status after RequestDecision = %q, want need_decision", parkedStatus)
	}

	// Bind a member-reply event wakeup on child to openID.
	wakeupID := dbfx.Insert(t, "issue_wakeup", testutil.Cols{
		"id":                  uuid.NewString(),
		"workspace_id":        testWorkspaceID,
		"issue_id":            child.issueID,
		"agent_id":            child.agentID,
		"created_by":          child.humanID,
		"instruction":         "Resume after decision",
		"kind":                "event",
		"mode":                "once",
		"event_types":         "{comment.created}",
		"filter_actor_type":   "member",
		"filter_actor_id":     child.humanID,
		"decision_request_id": openID,
		"enabled":             true,
	})
	t.Cleanup(func() {
		dbfx.Exec(t, `DELETE FROM issue_wakeup_receipt WHERE wakeup_id = $1`, wakeupID)
		dbfx.Exec(t, `DELETE FROM issue_wakeup WHERE id = $1`, wakeupID)
	})

	// Seed an answered umbrella product_direction card on parent by the same human.
	byID, byAnswerID := seedAnsweredParentDecision(t, testWorkspaceID, parent.issueID, parent.agentID, child.humanID, "product_direction", &child.humanID, false)

	// Coordinator task on parent supersedes child's duplicate open card (task_token without X-User-ID).
	req := supersedeHTTPRequest(openID, map[string]any{
		"by_decision_id": byID,
		"reason":         "Covered by umbrella decision on parent",
	}, "task_token", "", parent.agentID, parent.taskID)
	var updated db.DecisionRequest
	testutil.Call(t, testHandler.SupersedeDecision, req).Want(http.StatusOK).JSON(&updated)

	if updated.Status != "superseded" {
		t.Fatalf("status = %q, want superseded", updated.Status)
	}
	if uuidToString(updated.SupersededByDecisionID) != byID {
		t.Fatalf("superseded_by_decision_id = %s, want %s", uuidToString(updated.SupersededByDecisionID), byID)
	}
	if uuidToString(updated.SupersededByAnswerID) != byAnswerID {
		t.Fatalf("superseded_by_answer_id = %s, want %s", uuidToString(updated.SupersededByAnswerID), byAnswerID)
	}
	if updated.SupersededReason != "Covered by umbrella decision on parent" || !updated.SupersededAt.Valid {
		t.Fatalf("missing supersede metadata: reason=%q at=%v", updated.SupersededReason, updated.SupersededAt)
	}
	// Must never fabricate a decision_answer row for the duplicate card.
	if n := dbfx.Count(t, `SELECT count(*) FROM decision_answer WHERE decision_request_id = $1`, openID); n != 0 {
		t.Fatalf("fabricated %d decision_answer rows on superseded card, want 0", n)
	}
	// Child must unpark out of need_decision back to in_progress.
	var restoredStatus string
	dbfx.QueryRow(t, `SELECT status FROM issue WHERE id = $1`, child.issueID).Scan(&restoredStatus)
	if restoredStatus != "in_progress" {
		t.Fatalf("child status after supersede = %q, want in_progress", restoredStatus)
	}
	if parks := dbfx.Count(t, `SELECT count(*) FROM issue_decision_park WHERE issue_id = $1`, child.issueID); parks != 0 {
		t.Fatalf("issue_decision_park rows = %d, want 0", parks)
	}
	// Decision-bound wakeup must fire with the attested answer_id.
	var payloadJSON []byte
	if err := testPool.QueryRow(context.Background(), `SELECT payload FROM issue_wakeup_receipt WHERE wakeup_id = $1`, wakeupID).Scan(&payloadJSON); err != nil {
		t.Fatalf("expected wakeup receipt for bound wakeup %s: %v", wakeupID, err)
	}
	var payload map[string]any
	if err := json.Unmarshal(payloadJSON, &payload); err != nil {
		t.Fatal(err)
	}
	if payload["decision_answer_id"] != byAnswerID || payload["superseded_by_decision_id"] != byID {
		t.Fatalf("wakeup payload = %+v, want decision_answer_id=%s superseded_by_decision_id=%s", payload, byAnswerID, byID)
	}

	// Idempotent replay returns 200 OK without adding duplicate comments or receipts.
	commentsBefore := dbfx.Count(t, `SELECT count(*) FROM comment WHERE issue_id = $1`, child.issueID)
	replayReq := supersedeHTTPRequest(openID, map[string]any{
		"by_decision_id": byID,
		"reason":         "Covered by umbrella decision on parent",
	}, "task_token", testUserID, parent.agentID, parent.taskID)
	testutil.Call(t, testHandler.SupersedeDecision, replayReq).Want(http.StatusOK)
	if got := dbfx.Count(t, `SELECT count(*) FROM comment WHERE issue_id = $1`, child.issueID); got != commentsBefore {
		t.Fatalf("replay created extra comment: %d -> %d", commentsBefore, got)
	}
}

func TestSupersedeDecisionHigherClassCoversReversible(t *testing.T) {
	parent := newSingleCallFixture(t)
	child := newSingleCallFixture(t)
	dbfx.Exec(t, `UPDATE member SET role = 'owner' WHERE workspace_id = $1 AND user_id = $2`, testWorkspaceID, child.humanID)
	dbfx.Exec(t, `UPDATE issue SET parent_issue_id = $1 WHERE id = $2`, parent.issueID, child.issueID)

	var opened map[string]any
	testutil.Call(t, testHandler.RequestDecision, child.call(child.body())).Want(http.StatusCreated).JSON(&opened)
	openID := opened["id"].(string)

	byID, byAnswerID := seedAnsweredParentDecision(t, testWorkspaceID, parent.issueID, parent.agentID, child.humanID, "product_direction", &child.humanID, false)

	req := supersedeHTTPRequest(openID, map[string]any{
		"by_decision_id": byID,
		"reason":         "Umbrella product_direction covers reversible child ask",
	}, "task_token", testUserID, child.agentID, child.taskID)
	var updated db.DecisionRequest
	testutil.Call(t, testHandler.SupersedeDecision, req).Want(http.StatusOK).JSON(&updated)
	if updated.Status != "superseded" || uuidToString(updated.SupersededByAnswerID) != byAnswerID {
		t.Fatalf("unexpected supersede result: %+v", updated)
	}
}

func TestSupersedeDecisionKeepsNeedDecisionWhenAnotherCardRemainsOpen(t *testing.T) {
	ensureParkCatalog(t)
	parent := newSingleCallFixture(t)
	child := newSingleCallFixture(t)
	dbfx.Exec(t, `UPDATE member SET role = 'owner' WHERE workspace_id = $1 AND user_id = $2`, testWorkspaceID, child.humanID)
	dbfx.Exec(t, `UPDATE issue SET parent_issue_id = $1, status = 'in_progress' WHERE id = $2`, parent.issueID, child.issueID)
	t.Cleanup(func() { dbfx.Exec(t, `DELETE FROM issue_decision_park WHERE issue_id = $1`, child.issueID) })

	body1 := child.body()
	body1["escalation_class"] = "product_direction"
	var card1 map[string]any
	testutil.Call(t, testHandler.RequestDecision, child.call(body1)).Want(http.StatusCreated).JSON(&card1)

	body2 := child.body()
	body2["escalation_class"] = "product_direction"
	body2["ask"] = structuredDecisionAsk(child.issueID, child.sourceID, "Second independent question?")
	var card2 map[string]any
	testutil.Call(t, testHandler.RequestDecision, child.call(body2)).Want(http.StatusCreated).JSON(&card2)

	byID, _ := seedAnsweredParentDecision(t, testWorkspaceID, parent.issueID, parent.agentID, child.humanID, "product_direction", &child.humanID, false)

	// Superseding only card1 must keep issue in need_decision.
	req1 := supersedeHTTPRequest(card1["id"].(string), map[string]any{
		"by_decision_id": byID, "reason": "Duplicate of parent card",
	}, "task_token", testUserID, child.agentID, child.taskID)
	testutil.Call(t, testHandler.SupersedeDecision, req1).Want(http.StatusOK)

	var statusAfterFirst string
	dbfx.QueryRow(t, `SELECT status FROM issue WHERE id = $1`, child.issueID).Scan(&statusAfterFirst)
	if statusAfterFirst != "need_decision" {
		t.Fatalf("status after superseding 1 of 2 open cards = %q, want need_decision", statusAfterFirst)
	}

	// Superseding card2 must unpark the issue back to in_progress.
	req2 := supersedeHTTPRequest(card2["id"].(string), map[string]any{
		"by_decision_id": byID, "reason": "Duplicate of parent card",
	}, "task_token", testUserID, child.agentID, child.taskID)
	testutil.Call(t, testHandler.SupersedeDecision, req2).Want(http.StatusOK)

	var statusAfterSecond string
	dbfx.QueryRow(t, `SELECT status FROM issue WHERE id = $1`, child.issueID).Scan(&statusAfterSecond)
	if statusAfterSecond != "in_progress" {
		t.Fatalf("status after superseding 2 of 2 open cards = %q, want in_progress", statusAfterSecond)
	}
}

func TestSupersedeDecisionClearsManualNeedDecisionWithoutParkRow(t *testing.T) {
	ensureParkCatalog(t)
	parent := newSingleCallFixture(t)
	child := newSingleCallFixture(t)
	dbfx.Exec(t, `UPDATE member SET role = 'owner' WHERE workspace_id = $1 AND user_id = $2`, testWorkspaceID, child.humanID)
	dbfx.Exec(t, `UPDATE issue SET parent_issue_id = $1 WHERE id = $2`, parent.issueID, child.issueID)

	body := child.body()
	body["escalation_class"] = "product_direction"
	var opened map[string]any
	testutil.Call(t, testHandler.RequestDecision, child.call(body)).Want(http.StatusCreated).JSON(&opened)
	// Remove the park row and set need_decision + decision_wait metadata directly to simulate manual need_decision.
	dbfx.Exec(t, `DELETE FROM issue_decision_park WHERE issue_id = $1`, child.issueID)
	dbfx.Exec(t, `UPDATE issue SET status = 'need_decision', metadata = jsonb_set(metadata, '{decision_wait_started_at}', '"2026-12-06T00:00:00Z"') WHERE id = $1`, child.issueID)

	byID, _ := seedAnsweredParentDecision(t, testWorkspaceID, parent.issueID, parent.agentID, child.humanID, "product_direction", &child.humanID, false)
	req := supersedeHTTPRequest(opened["id"].(string), map[string]any{
		"by_decision_id": byID, "reason": "Covered by umbrella decision",
	}, "task_token", testUserID, parent.agentID, parent.taskID)
	testutil.Call(t, testHandler.SupersedeDecision, req).Want(http.StatusOK)

	var status string
	var hasWaitKey bool
	dbfx.QueryRow(t, `SELECT status, (metadata ? 'decision_wait_started_at') FROM issue WHERE id = $1`, child.issueID).Scan(&status, &hasWaitKey)
	if status != "in_progress" || hasWaitKey {
		t.Fatalf("manual need_decision after supersede: status=%q hasWaitKey=%v, want in_progress/false", status, hasWaitKey)
	}
}

func TestSupersedeDecisionRejectsForgedAndUnattestedAttempts(t *testing.T) {
	openChild := func(t *testing.T, class string) (singleCallFixture, string) {
		t.Helper()
		f := newSingleCallFixture(t)
		dbfx.Exec(t, `UPDATE member SET role = 'owner' WHERE workspace_id = $1 AND user_id = $2`, testWorkspaceID, f.humanID)
		body := f.body()
		body["escalation_class"] = class
		var opened map[string]any
		testutil.Call(t, testHandler.RequestDecision, f.call(body)).Want(http.StatusCreated).JSON(&opened)
		return f, opened["id"].(string)
	}

	t.Run("unanswered_by_decision_returns_409", func(t *testing.T) {
		f, openID := openChild(t, "product_direction")
		other := newSingleCallFixture(t)
		dbfx.Exec(t, `UPDATE member SET role = 'owner' WHERE workspace_id = $1 AND user_id = $2`, testWorkspaceID, other.humanID)
		otherBody := other.body()
		otherBody["escalation_class"] = "product_direction"
		otherBody["for"] = f.humanID
		var otherOpen map[string]any
		testutil.Call(t, testHandler.RequestDecision, other.call(otherBody)).Want(http.StatusCreated).JSON(&otherOpen)

		req := supersedeHTTPRequest(openID, map[string]any{
			"by_decision_id": otherOpen["id"].(string), "reason": "Trying unanswered card",
		}, "task_token", testUserID, f.agentID, f.taskID)
		testutil.Call(t, testHandler.SupersedeDecision, req).Want(http.StatusConflict)
		if n := dbfx.Count(t, `SELECT count(*) FROM decision_request WHERE id = $1 AND status = 'open'`, openID); n != 1 {
			t.Fatal("open card was mutated despite 409")
		}
	})

	t.Run("disclaimed_answer_returns_409", func(t *testing.T) {
		f, openID := openChild(t, "product_direction")
		parent := newSingleCallFixture(t)
		byID, _ := seedAnsweredParentDecision(t, testWorkspaceID, parent.issueID, parent.agentID, f.humanID, "product_direction", &f.humanID, true)

		req := supersedeHTTPRequest(openID, map[string]any{
			"by_decision_id": byID, "reason": "Disclaimed answer",
		}, "task_token", testUserID, f.agentID, f.taskID)
		testutil.Call(t, testHandler.SupersedeDecision, req).Want(http.StatusConflict)
	})

	t.Run("unattested_agent_record_without_human_user_id_returns_403", func(t *testing.T) {
		f, openID := openChild(t, "reversible")
		parent := newSingleCallFixture(t)
		byID, _ := seedAnsweredParentDecision(t, testWorkspaceID, parent.issueID, parent.agentID, f.humanID, "reversible", nil, false)

		req := supersedeHTTPRequest(openID, map[string]any{
			"by_decision_id": byID, "reason": "Agent-only record without human click",
		}, "task_token", testUserID, f.agentID, f.taskID)
		testutil.Call(t, testHandler.SupersedeDecision, req).Want(http.StatusForbidden)
	})

	t.Run("different_human_answered_returns_403", func(t *testing.T) {
		f, openID := openChild(t, "product_direction")
		otherHuman := dbfx.User(t, "Other Owner", "other-owner-"+uuid.NewString()+"@test.invalid")
		dbfx.Insert(t, "member", testutil.Cols{"workspace_id": testWorkspaceID, "user_id": otherHuman, "role": "owner"})
		parent := newSingleCallFixture(t)
		byID, _ := seedAnsweredParentDecision(t, testWorkspaceID, parent.issueID, parent.agentID, otherHuman, "product_direction", &otherHuman, false)

		req := supersedeHTTPRequest(openID, map[string]any{
			"by_decision_id": byID, "reason": "Answered by someone else",
		}, "task_token", testUserID, f.agentID, f.taskID)
		testutil.Call(t, testHandler.SupersedeDecision, req).Want(http.StatusForbidden)
	})

	t.Run("lower_escalation_class_returns_403", func(t *testing.T) {
		f, openID := openChild(t, "product_direction")
		parent := newSingleCallFixture(t)
		byID, _ := seedAnsweredParentDecision(t, testWorkspaceID, parent.issueID, parent.agentID, f.humanID, "reversible", &f.humanID, false)

		req := supersedeHTTPRequest(openID, map[string]any{
			"by_decision_id": byID, "reason": "Lower class cannot supersede product_direction",
		}, "task_token", testUserID, f.agentID, f.taskID)
		testutil.Call(t, testHandler.SupersedeDecision, req).Want(http.StatusForbidden)
	})

	t.Run("cross_domain_escalation_class_returns_403", func(t *testing.T) {
		f, openID := openChild(t, "spend")
		parent := newSingleCallFixture(t)
		byID, _ := seedAnsweredParentDecision(t, testWorkspaceID, parent.issueID, parent.agentID, f.humanID, "product_direction", &f.humanID, false)

		req := supersedeHTTPRequest(openID, map[string]any{
			"by_decision_id": byID, "reason": "product_direction cannot supersede spend",
		}, "task_token", testUserID, f.agentID, f.taskID)
		testutil.Call(t, testHandler.SupersedeDecision, req).Want(http.StatusForbidden)
	})

	t.Run("self_supersede_returns_409", func(t *testing.T) {
		f, openID := openChild(t, "product_direction")
		req := supersedeHTTPRequest(openID, map[string]any{
			"by_decision_id": openID, "reason": "Self supersede",
		}, "task_token", testUserID, f.agentID, f.taskID)
		testutil.Call(t, testHandler.SupersedeDecision, req).Want(http.StatusConflict)
	})

	t.Run("cross_workspace_by_decision_returns_404", func(t *testing.T) {
		f, openID := openChild(t, "product_direction")
		otherWS := dbfx.Workspace(t, "Other WS", "other-ws-"+uuid.NewString())
		dbfx.Member(t, otherWS, f.humanID, "owner")
		otherAgent := dbfx.Agent(t, "other-agent", handlerTestRuntimeID(t), testutil.Cols{"workspace_id": otherWS})
		otherIssue := dbfx.Issue(t, "Other WS issue", testutil.Cols{"workspace_id": otherWS})
		foreignByID, _ := seedAnsweredParentDecision(t, otherWS, otherIssue, otherAgent, f.humanID, "product_direction", &f.humanID, false)

		req := supersedeHTTPRequest(openID, map[string]any{
			"by_decision_id": foreignByID, "reason": "Cross workspace",
		}, "task_token", testUserID, f.agentID, f.taskID)
		testutil.Call(t, testHandler.SupersedeDecision, req).Want(http.StatusNotFound)
	})

	t.Run("db_check_constraint_blocks_unattested_superseded_status", func(t *testing.T) {
		_, openID := openChild(t, "product_direction")
		_, err := testPool.Exec(context.Background(), `UPDATE decision_request SET status = 'superseded' WHERE id = $1`, openID)
		var pgErr *pgconn.PgError
		if err == nil || !errors.As(err, &pgErr) || pgErr.Code != "23514" {
			t.Fatalf("expected 23514 check_violation, got %v", err)
		}
	})
}

func TestRequestDecisionRefusesDuplicateParentOpenCard(t *testing.T) {
	parent := newSingleCallFixture(t)
	child := newSingleCallFixture(t)
	dbfx.Exec(t, `UPDATE member SET role = 'owner' WHERE workspace_id = $1 AND user_id = $2`, testWorkspaceID, parent.humanID)
	dbfx.Exec(t, `UPDATE member SET role = 'owner' WHERE workspace_id = $1 AND user_id = $2`, testWorkspaceID, child.humanID)
	dbfx.Exec(t, `UPDATE issue SET parent_issue_id = $1 WHERE id = $2`, parent.issueID, child.issueID)

	// Open product_direction card on parent with an explicit scope_key.
	parentBody := parent.body()
	parentBody["escalation_class"] = "product_direction"
	parentBody["scope_key"] = "repo:cheese-work/multica:pr-base"
	parentBody["ask"] = structuredDecisionAsk(parent.issueID, parent.sourceID, "Target main for multica PRs?")
	var parentCard map[string]any
	testutil.Call(t, testHandler.RequestDecision, parent.call(parentBody)).Want(http.StatusCreated).JSON(&parentCard)

	// Child asking same class + same scope_key must be refused with 409 duplicate_parent_decision.
	childBody := child.body()
	childBody["escalation_class"] = "product_direction"
	childBody["scope_key"] = "repo:cheese-work/multica:pr-base"
	childBody["ask"] = structuredDecisionAsk(child.issueID, child.sourceID, "Which base branch should this child PR use?")
	var refused map[string]any
	testutil.Call(t, testHandler.RequestDecision, child.call(childBody)).Want(http.StatusConflict).JSON(&refused)
	if refused["code"] != duplicateParentDecisionCode {
		t.Fatalf("refusal code = %v, want %s (body=%+v)", refused["code"], duplicateParentDecisionCode, refused)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM decision_request WHERE issue_id = $1`, child.issueID); n != 0 {
		t.Fatalf("duplicate child card was created: %d rows", n)
	}

	// Child asking identical question text without explicit scope_key also matches via SubjectKey.
	parentBody2 := parent.body()
	parentBody2["escalation_class"] = "product_direction"
	parentBody2["ask"] = structuredDecisionAsk(parent.issueID, parent.sourceID, "Hold parallel promotions?")
	testutil.Call(t, testHandler.RequestDecision, parent.call(parentBody2)).Want(http.StatusCreated)

	childBody2 := child.body()
	childBody2["escalation_class"] = "product_direction"
	childBody2["ask"] = structuredDecisionAsk(child.issueID, child.sourceID, "Hold parallel promotions?")
	testutil.Call(t, testHandler.RequestDecision, child.call(childBody2)).Want(http.StatusConflict)

	// Different escalation class on child is allowed.
	diffClassBody := child.body()
	diffClassBody["escalation_class"] = "reversible"
	diffClassBody["scope_key"] = "repo:cheese-work/multica:pr-base"
	diffClassBody["ask"] = structuredDecisionAsk(child.issueID, child.sourceID, "Reversible scope check?")
	testutil.Call(t, testHandler.RequestDecision, child.call(diffClassBody)).Want(http.StatusCreated)

	// Different scope_key on child is allowed.
	diffScopeBody := child.body()
	diffScopeBody["escalation_class"] = "product_direction"
	diffScopeBody["scope_key"] = "unrelated-scope"
	diffScopeBody["ask"] = structuredDecisionAsk(child.issueID, child.sourceID, "Unrelated question?")
	testutil.Call(t, testHandler.RequestDecision, child.call(diffScopeBody)).Want(http.StatusCreated)

	// Once parent card is no longer open, child may open a card for that scope.
	dbfx.Exec(t, `UPDATE decision_request SET status = 'answered' WHERE id = $1`, parentCard["id"].(string))
	testutil.Call(t, testHandler.RequestDecision, child.call(childBody)).Want(http.StatusCreated)
}

func TestRequestDecisionSurfacesCardLinkInActiveDM(t *testing.T) {
	t.Run("followed_active_dm_gets_one_tap_card_link", func(t *testing.T) {
		f := newSingleCallFixture(t)
		dbfx.Exec(t, `UPDATE member SET role = 'owner' WHERE workspace_id = $1 AND user_id = $2`, testWorkspaceID, f.humanID)
		activeDM := dbfx.ChatSession(t, f.agentID, testutil.Cols{"creator_id": f.humanID, "title": "Active working DM"})
		dbfx.InsertNoID(t, "dm_progress_lane", testutil.Cols{"lineage_id": activeDM, "workspace_id": testWorkspaceID, "owner_user_id": f.humanID}, "lineage_id = $1", activeDM)
		dbfx.Insert(t, "dm_progress_follow", testutil.Cols{
			"workspace_id": testWorkspaceID, "issue_id": f.issueID, "lineage_id": activeDM,
			"owner_user_id": f.humanID, "reasons": "{manual}", "state": "active",
			"last_rendered_status": "todo", "reporting_root_id": f.issueID,
		})
		t.Cleanup(func() {
			dbfx.Exec(t, `DELETE FROM dm_progress_follow WHERE issue_id = $1`, f.issueID)
			dbfx.Exec(t, `DELETE FROM dm_progress_lane WHERE lineage_id = $1`, activeDM)
		})

		body := f.body()
		body["escalation_class"] = "product_direction"
		var created map[string]any
		testutil.Call(t, testHandler.RequestDecision, f.call(body)).Want(http.StatusCreated).JSON(&created)

		cardSessionID := created["chat_session_id"].(string)
		pingMsgID := created["ping_message_id"].(string)
		if cardSessionID == activeDM {
			t.Fatalf("expected card to open in separate Decisions topic room, got activeDM %s", activeDM)
		}

		var bannerContent, bannerKind string
		err := testPool.QueryRow(context.Background(), `SELECT content, message_kind FROM chat_message WHERE chat_session_id = $1 AND message_kind = 'decision_reference'`, activeDM).Scan(&bannerContent, &bannerKind)
		if err != nil {
			t.Fatalf("expected 1-tap decision link banner in active DM %s: %v", activeDM, err)
		}
		wantLink := "session=" + cardSessionID + "&message=" + pingMsgID
		if !strings.Contains(bannerContent, "[Open decision card](") || !strings.Contains(bannerContent, wantLink) {
			t.Fatalf("active DM banner = %q, want 1-tap card link containing %q", bannerContent, wantLink)
		}
	})

	t.Run("second_card_on_the_same_issue_adds_no_second_banner", func(t *testing.T) {
		f := newSingleCallFixture(t)
		dbfx.Exec(t, `UPDATE member SET role = 'owner' WHERE workspace_id = $1 AND user_id = $2`, testWorkspaceID, f.humanID)
		activeDM := dbfx.ChatSession(t, f.agentID, testutil.Cols{"creator_id": f.humanID, "title": "Active working DM"})
		dbfx.InsertNoID(t, "dm_progress_lane", testutil.Cols{"lineage_id": activeDM, "workspace_id": testWorkspaceID, "owner_user_id": f.humanID}, "lineage_id = $1", activeDM)
		dbfx.Insert(t, "dm_progress_follow", testutil.Cols{
			"workspace_id": testWorkspaceID, "issue_id": f.issueID, "lineage_id": activeDM,
			"owner_user_id": f.humanID, "reasons": "{manual}", "state": "active",
			"last_rendered_status": "todo", "reporting_root_id": f.issueID,
		})
		t.Cleanup(func() {
			dbfx.Exec(t, `DELETE FROM dm_progress_follow WHERE issue_id = $1`, f.issueID)
			dbfx.Exec(t, `DELETE FROM dm_progress_lane WHERE lineage_id = $1`, activeDM)
		})

		first := f.body()
		first["escalation_class"] = "product_direction"
		first["scope_key"] = "first-scope"
		var firstCard map[string]any
		testutil.Call(t, testHandler.RequestDecision, f.call(first)).Want(http.StatusCreated).JSON(&firstCard)
		second := f.body()
		second["escalation_class"] = "product_direction"
		second["scope_key"] = "second-scope"
		second["ask"] = structuredDecisionAsk(f.issueID, f.sourceID, "A different question?")
		var secondCard map[string]any
		testutil.Call(t, testHandler.RequestDecision, f.call(second)).Want(http.StatusCreated).JSON(&secondCard)

		// Both cards live in one room, so the first banner already opens the room
		// that holds the second card: no second line, and the second card stays
		// reachable after the first is answered.
		if firstCard["chat_session_id"] != secondCard["chat_session_id"] {
			t.Fatalf("cards sit in rooms %v and %v, want one shared room", firstCard["chat_session_id"], secondCard["chat_session_id"])
		}
		if n := dbfx.Count(t, `SELECT count(*) FROM chat_message WHERE chat_session_id = $1 AND message_kind = 'decision_reference'`, activeDM); n != 1 {
			t.Fatalf("DM banners after two open cards = %d, want 1", n)
		}
		dbfx.Exec(t, `UPDATE decision_request SET status = 'answered' WHERE id = $1`, firstCard["id"].(string))
		var banner string
		if err := testPool.QueryRow(context.Background(), `SELECT content FROM chat_message WHERE chat_session_id = $1 AND message_kind = 'decision_reference'`, activeDM).Scan(&banner); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(banner, "session="+secondCard["chat_session_id"].(string)) {
			t.Fatalf("banner %q does not open the room of the still-open second card", banner)
		}
	})

	t.Run("card_in_another_room_gets_its_own_banner", func(t *testing.T) {
		f := newSingleCallFixture(t)
		dbfx.Exec(t, `UPDATE member SET role = 'owner' WHERE workspace_id = $1 AND user_id = $2`, testWorkspaceID, f.humanID)
		activeDM := dbfx.ChatSession(t, f.agentID, testutil.Cols{"creator_id": f.humanID, "title": "Active working DM"})
		dbfx.InsertNoID(t, "dm_progress_lane", testutil.Cols{"lineage_id": activeDM, "workspace_id": testWorkspaceID, "owner_user_id": f.humanID}, "lineage_id = $1", activeDM)
		dbfx.Insert(t, "dm_progress_follow", testutil.Cols{
			"workspace_id": testWorkspaceID, "issue_id": f.issueID, "lineage_id": activeDM,
			"owner_user_id": f.humanID, "reasons": "{manual}", "state": "active",
			"last_rendered_status": "todo", "reporting_root_id": f.issueID,
		})
		t.Cleanup(func() {
			dbfx.Exec(t, `DELETE FROM dm_progress_follow WHERE issue_id = $1`, f.issueID)
			dbfx.Exec(t, `DELETE FROM dm_progress_lane WHERE lineage_id = $1`, activeDM)
		})
		first := f.body()
		first["escalation_class"] = "product_direction"
		var firstCard map[string]any
		testutil.Call(t, testHandler.RequestDecision, f.call(first)).Want(http.StatusCreated).JSON(&firstCard)
		// Move the first card to its own room: the next card then lands elsewhere.
		otherRoom := dbfx.ChatSession(t, f.agentID, testutil.Cols{"creator_id": f.humanID, "title": "Other room"})
		dbfx.Exec(t, `UPDATE decision_request SET chat_session_id = $2 WHERE id = $1`, firstCard["id"].(string), otherRoom)
		second := f.body()
		second["escalation_class"] = "product_direction"
		second["scope_key"] = "other-room-scope"
		second["ask"] = structuredDecisionAsk(f.issueID, f.sourceID, "Another question?")
		testutil.Call(t, testHandler.RequestDecision, f.call(second)).Want(http.StatusCreated)
		if n := dbfx.Count(t, `SELECT count(*) FROM chat_message WHERE chat_session_id = $1 AND message_kind = 'decision_reference'`, activeDM); n != 2 {
			t.Fatalf("DM banners for cards in two rooms = %d, want 2", n)
		}
	})

	t.Run("muted_dm_follow_receives_no_banner", func(t *testing.T) {
		f := newSingleCallFixture(t)
		dbfx.Exec(t, `UPDATE member SET role = 'owner' WHERE workspace_id = $1 AND user_id = $2`, testWorkspaceID, f.humanID)
		mutedDM := dbfx.ChatSession(t, f.agentID, testutil.Cols{"creator_id": f.humanID, "title": "Muted DM"})
		dbfx.InsertNoID(t, "dm_progress_lane", testutil.Cols{"lineage_id": mutedDM, "workspace_id": testWorkspaceID, "owner_user_id": f.humanID}, "lineage_id = $1", mutedDM)
		dbfx.Insert(t, "dm_progress_follow", testutil.Cols{
			"workspace_id": testWorkspaceID, "issue_id": f.issueID, "lineage_id": mutedDM,
			"owner_user_id": f.humanID, "reasons": "{manual}", "state": "active",
			"muted_at": time.Now(), "last_rendered_status": "todo", "reporting_root_id": f.issueID,
		})
		t.Cleanup(func() {
			dbfx.Exec(t, `DELETE FROM dm_progress_follow WHERE issue_id = $1`, f.issueID)
			dbfx.Exec(t, `DELETE FROM dm_progress_lane WHERE lineage_id = $1`, mutedDM)
		})

		body := f.body()
		body["escalation_class"] = "product_direction"
		testutil.Call(t, testHandler.RequestDecision, f.call(body)).Want(http.StatusCreated)
		if n := dbfx.Count(t, `SELECT count(*) FROM chat_message WHERE chat_session_id = $1 AND message_kind = 'decision_reference'`, mutedDM); n != 0 {
			t.Fatalf("muted DM received %d banners, want 0", n)
		}
	})

	t.Run("originating_dm_gets_one_tap_card_link", func(t *testing.T) {
		f := newSingleCallFixture(t)
		dbfx.Exec(t, `UPDATE member SET role = 'owner' WHERE workspace_id = $1 AND user_id = $2`, testWorkspaceID, f.humanID)
		originDM := dbfx.ChatSession(t, f.agentID, testutil.Cols{"creator_id": f.humanID, "title": "Originating DM"})
		originTask := dbfx.Task(t, f.agentID, testutil.Cols{"chat_session_id": originDM, "status": "completed", "runtime_id": handlerTestRuntimeID(t)})
		dbfx.Exec(t, `UPDATE issue SET origin_type = 'agent_create', origin_id = $1 WHERE id = $2`, originTask, f.issueID)

		body := f.body()
		body["escalation_class"] = "product_direction"
		var created map[string]any
		testutil.Call(t, testHandler.RequestDecision, f.call(body)).Want(http.StatusCreated).JSON(&created)

		var bannerContent string
		if err := testPool.QueryRow(context.Background(), `SELECT content FROM chat_message WHERE chat_session_id = $1 AND message_kind = 'decision_reference'`, originDM).Scan(&bannerContent); err != nil {
			t.Fatalf("expected 1-tap decision link banner in originating DM %s: %v", originDM, err)
		}
		if !strings.Contains(bannerContent, "[Open decision card](") || !strings.Contains(bannerContent, created["ping_message_id"].(string)) {
			t.Fatalf("originating DM banner = %q, missing card link", bannerContent)
		}
	})

	t.Run("dm_triggered_card_in_same_dm_does_not_duplicate_banner", func(t *testing.T) {
		f := newDMDecisionFixture(t)
		dbfx.InsertNoID(t, "dm_progress_lane", testutil.Cols{"lineage_id": f.sessionID, "workspace_id": testWorkspaceID, "owner_user_id": f.humanID}, "lineage_id = $1", f.sessionID)
		dbfx.Insert(t, "dm_progress_follow", testutil.Cols{
			"workspace_id": testWorkspaceID, "issue_id": f.issueID, "lineage_id": f.sessionID,
			"owner_user_id": f.humanID, "reasons": "{origin}", "state": "active",
			"last_rendered_status": "todo", "reporting_root_id": f.issueID,
		})
		t.Cleanup(func() {
			dbfx.Exec(t, `DELETE FROM dm_progress_follow WHERE issue_id = $1`, f.issueID)
			dbfx.Exec(t, `DELETE FROM dm_progress_lane WHERE lineage_id = $1`, f.sessionID)
		})

		testutil.Call(t, testHandler.RequestDecision, f.request(f.dmBody())).Want(http.StatusCreated)
		if n := dbfx.Count(t, `SELECT count(*) FROM chat_message WHERE chat_session_id = $1 AND message_kind = 'decision_reference'`, f.sessionID); n != 0 {
			t.Fatalf("same DM received %d duplicate banners, want 0", n)
		}
	})
}
