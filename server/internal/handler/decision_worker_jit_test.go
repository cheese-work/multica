package handler

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

var errRecordedQuery = errors.New("recorded query")

type decisionJITRecordingTx struct {
	pgx.Tx
	statements []string
	queryErr   error
}

func (tx *decisionJITRecordingTx) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	tx.statements = append(tx.statements, sql)
	return pgconn.NewCommandTag("SET"), nil
}

func (tx *decisionJITRecordingTx) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, tx.queryErr
}

func (tx *decisionJITRecordingTx) Commit(context.Context) error   { return nil }
func (tx *decisionJITRecordingTx) Rollback(context.Context) error { return nil }

type decisionJITRecordingStarter struct{ tx *decisionJITRecordingTx }

func (s decisionJITRecordingStarter) Begin(context.Context) (pgx.Tx, error) { return s.tx, nil }

func TestListDecisionWakeCandidatesDisablesJITInQueryTransaction(t *testing.T) {
	tx := &decisionJITRecordingTx{queryErr: errRecordedQuery}
	_, err := listDecisionWakeCandidates(context.Background(), decisionJITRecordingStarter{tx}, db.New(tx), 10)
	if !errors.Is(err, errRecordedQuery) {
		t.Fatalf("listDecisionWakeCandidates error = %v, want recorded query error", err)
	}
	if len(tx.statements) != 1 || tx.statements[0] != "SET LOCAL jit = off" {
		t.Fatalf("transaction statements = %#v, want transaction-local JIT setting before query", tx.statements)
	}
}
