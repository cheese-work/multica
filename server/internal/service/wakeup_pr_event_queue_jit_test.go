package service

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

type jitRecordingTx struct {
	pgx.Tx
	statements []string
}

func (tx *jitRecordingTx) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	tx.statements = append(tx.statements, sql)
	return pgconn.NewCommandTag("UPDATE 0"), nil
}

func (tx *jitRecordingTx) Commit(context.Context) error   { return nil }
func (tx *jitRecordingTx) Rollback(context.Context) error { return nil }

type jitRecordingStarter struct{ tx *jitRecordingTx }

func (s jitRecordingStarter) Begin(context.Context) (pgx.Tx, error) { return s.tx, nil }

func TestMarkStartedPREventsDeliveredDisablesJITInQueryTransaction(t *testing.T) {
	tx := &jitRecordingTx{}
	err := markStartedPREventsDelivered(context.Background(), jitRecordingStarter{tx}, db.New(tx), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tx.statements) != 2 || tx.statements[0] != "SET LOCAL jit = off" || len(tx.statements[1]) == 0 {
		t.Fatalf("transaction statements = %#v, want JIT setting then query in one transaction", tx.statements)
	}
}
