package migrations

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestJevAnswerSchema(test *testing.T) {
	databaseURL := os.Getenv("DATABASE_URL")
	if databaseURL == "" {
		test.Skip("DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		test.Fatal(err)
	}
	test.Cleanup(pool.Close)
	newID := func() pgtype.UUID { return pgtype.UUID{Bytes: uuid.New(), Valid: true} }
	soon := pgtype.Timestamptz{Time: time.Now(), Valid: true}

	begin := func(test *testing.T) (pgx.Tx, *db.Queries, db.DecisionRequest) {
		tx, err := pool.Begin(ctx)
		if err != nil {
			test.Fatal(err)
		}
		test.Cleanup(func() { _ = tx.Rollback(ctx) })
		queries := db.New(tx)
		workspaceID, issueID, agentID, humanID, sessionID := newID(), newID(), newID(), newID(), newID()
		intent, err := queries.CreateDecisionIntent(ctx, db.CreateDecisionIntentParams{WorkspaceID: workspaceID, IssueID: issueID, TaskID: newID(), AgentID: agentID, CommentID: newID()})
		if err != nil {
			test.Fatal(err)
		}
		request, err := queries.CreateDecisionRequest(ctx, db.CreateDecisionRequestParams{WorkspaceID: workspaceID, IssueID: issueID, AskingAgentID: agentID, HumanUserID: humanID, ChatSessionID: sessionID, PingMessageID: newID(), Ask: "Question", EscalationClass: "reversible", Origin: "asked", DecisionIntentID: intent.ID})
		if err != nil {
			test.Fatal(err)
		}
		return tx, queries, request
	}
	expectCheck := func(test *testing.T, err error) {
		test.Helper()
		var pgError *pgconn.PgError
		if !errors.As(err, &pgError) || pgError.Code != "23514" {
			test.Fatalf("want check violation, got %v", err)
		}
	}

	test.Run("jev_answer_round_trip", func(test *testing.T) {
		_, queries, request := begin(test)
		answer, err := queries.CreateDecisionAnswer(ctx, db.CreateDecisionAnswerParams{
			DecisionRequestID: request.ID,
			AnsweredByTaskID:  newID(),
			AnswerSource:      pgtype.Text{String: "jev", Valid: true},
			ChatMessageIds:    []pgtype.UUID{},
			ContentSnapshot:   "Option A",
			EffectiveAt:       soon,
			WakeAt:            soon,
			ChosenOptionIndex: pgtype.Int4{Int32: 0, Valid: true},
			JevConfidence:     pgtype.Float8{Float64: 0.85, Valid: true},
		})
		if err != nil {
			test.Fatal(err)
		}
		if answer.AnswerSource != "jev" || answer.AnsweredByUserID.Valid || !answer.JevConfidence.Valid || answer.JevConfidence.Float64 != 0.85 {
			test.Fatalf("unexpected jev answer: %+v", answer)
		}
	})

	test.Run("jev_answer_rejects_invalid_sources_and_confidence", func(test *testing.T) {
		for name, statement := range map[string]string{
			"with_user":          `INSERT INTO decision_answer (decision_request_id, answered_by_user_id, answer_source, chat_message_ids, content_snapshot, effective_at, jev_confidence) VALUES ($1, gen_random_uuid(), 'jev', '{}', 'x', now(), 0.8)`,
			"with_chat_session":  `INSERT INTO decision_answer (decision_request_id, source_chat_session_id, answer_source, chat_message_ids, content_snapshot, effective_at, jev_confidence) VALUES ($1, gen_random_uuid(), 'jev', '{}', 'x', now(), 0.8)`,
			"with_chat_messages": `INSERT INTO decision_answer (decision_request_id, answer_source, chat_message_ids, content_snapshot, effective_at, jev_confidence) VALUES ($1, 'jev', ARRAY[gen_random_uuid()], 'x', now(), 0.8)`,
			"with_comment":       `INSERT INTO decision_answer (decision_request_id, source_comment_id, answer_source, chat_message_ids, content_snapshot, effective_at, jev_confidence) VALUES ($1, gen_random_uuid(), 'jev', '{}', 'x', now(), 0.8)`,
			"null_confidence":    `INSERT INTO decision_answer (decision_request_id, answer_source, chat_message_ids, content_snapshot, effective_at) VALUES ($1, 'jev', '{}', 'x', now())`,
			"zero_confidence":    `INSERT INTO decision_answer (decision_request_id, answer_source, chat_message_ids, content_snapshot, effective_at, jev_confidence) VALUES ($1, 'jev', '{}', 'x', now(), 0)`,
			"high_confidence":    `INSERT INTO decision_answer (decision_request_id, answer_source, chat_message_ids, content_snapshot, effective_at, jev_confidence) VALUES ($1, 'jev', '{}', 'x', now(), 1.01)`,
			"card_with_conf":     `INSERT INTO decision_answer (decision_request_id, answered_by_user_id, answer_source, chat_message_ids, content_snapshot, effective_at, jev_confidence) VALUES ($1, gen_random_uuid(), 'card', '{}', 'x', now(), 0.8)`,
		} {
			test.Run(name, func(test *testing.T) {
				tx, _, request := begin(test)
				_, err := tx.Exec(ctx, statement, request.ID)
				expectCheck(test, err)
			})
		}
	})
}
