package service

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// CHE-12223: a wakeup whose every pending fire was deferred as unchanged waits
// for its declared inputs to move. Each scheduler pass used to re-run the whole
// dispatch for it: a transaction, row locks, the run lookups and the input
// fingerprint, to reach the same deferral. The gate remembers what the last
// deferral saw and, while that is still true, answers with one read-only
// signature check and no transaction work, locks or writes. Any change in the
// rule row, its pending fires, its settings mode or its declared inputs, or an
// elapsed expiry, makes the signature differ and the rule dispatches at once.

const deferredGateMax = 20000

type deferredGate struct {
	mu      sync.Mutex
	sig     map[pgtype.UUID]string
	proven  map[pgtype.UUID]string
	skipped atomic.Int64
}

// prove stores the signature a deferral transaction evaluated; it is only
// trusted after that transaction commits and dispatch reports success.
func (g *deferredGate) prove(id pgtype.UUID, sig string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.proven == nil || len(g.proven) >= deferredGateMax {
		g.proven = map[pgtype.UUID]string{}
	}
	g.proven[id] = sig
}

// take removes and returns the proven signature of a rule.
func (g *deferredGate) take(id pgtype.UUID) (string, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	v, ok := g.proven[id]
	delete(g.proven, id)
	return v, ok
}

func (g *deferredGate) get(id pgtype.UUID) (string, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	v, ok := g.sig[id]
	return v, ok
}

func (g *deferredGate) set(id pgtype.UUID, sig string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.sig == nil || len(g.sig) >= deferredGateMax {
		g.sig = map[pgtype.UUID]string{}
	}
	g.sig[id] = sig
}

func (g *deferredGate) forget(id pgtype.UUID) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.sig, id)
}

// deferredSignature is what a deferral depends on, or false when the rule is
// not in a pure deferred hold (nothing pending, or a pending fire that is not
// deferred, or inputs that cannot be read).
func (s *IssueWakeupService) deferredSignature(ctx context.Context, w db.IssueWakeup) (string, bool) {
	if len(w.WatchInputs) == 0 || w.SystemRule.Valid || w.DefaultRuleKey.Valid || !w.SourceTaskID.Valid {
		return "", false
	}
	if w.ExpiresAt.Valid && !w.ExpiresAt.Time.After(time.Now()) {
		return "", false
	}
	tx, err := s.Tasks.TxStarter.Begin(ctx)
	if err != nil {
		return "", false
	}
	defer tx.Rollback(ctx)
	var pending, deferred int
	var maxID string
	if err := tx.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE payload ? 'deferred_at'), COALESCE(max(id::text),'')
		FROM issue_wakeup_receipt WHERE wakeup_id=$1 AND processed_at IS NULL`, w.ID).Scan(&pending, &deferred, &maxID); err != nil || pending == 0 || pending != deferred {
		return "", false
	}
	fp, err := declaredInputsFingerprint(ctx, tx, w.IssueID, w.WatchInputs, int32(w.Revision), w.Instruction)
	if err != nil || fp == "" {
		return "", false
	}
	mode := timeWakeupSkipMode(ctx, s.Tasks.Queries, w.WorkspaceID)
	return deferredSigString(fp, pending, maxID, mode, w.Enabled, w.NextFireAt, w.ExpiresAt), true
}

func deferredSigString(fp string, pending int, maxID, mode string, enabled bool, next, expires pgtype.Timestamptz) string {
	return fmt.Sprintf("%s|%d|%s|%s|%v|%v|%v", fp, pending, maxID, mode, enabled, next.Time.UnixMicro(), expires.Time.UnixMicro())
}

// proveDeferral runs inside the deferral transaction, after the fires were
// stamped deferred and before commit. It records the signature of exactly the
// state that transaction evaluated: its fingerprint, its receipts and the row
// values it writes. Nothing is re-read after the commit, so an input change
// that lands later is never mistaken for the evaluated state.
func (s *IssueWakeupService) proveDeferral(ctx context.Context, tx rowQuerier, w db.IssueWakeup, fp, mode string, enabled bool, next pgtype.Timestamptz) {
	if fp == "" || w.SystemRule.Valid || w.DefaultRuleKey.Valid || !w.SourceTaskID.Valid || len(w.WatchInputs) == 0 {
		return
	}
	var pending, deferred int
	var maxID string
	if err := tx.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE payload ? 'deferred_at'), COALESCE(max(id::text),'')
		FROM issue_wakeup_receipt WHERE wakeup_id=$1 AND processed_at IS NULL`, w.ID).Scan(&pending, &deferred, &maxID); err != nil || pending == 0 || pending != deferred {
		return
	}
	s.deferredGate.prove(w.ID, deferredSigString(fp, pending, maxID, mode, enabled, next, w.ExpiresAt))
}

// deferredHeld reports whether the rule is still in the deferral the gate
// remembered; it forgets a deferral that no longer holds.
func (s *IssueWakeupService) deferredHeld(ctx context.Context, w db.IssueWakeup) bool {
	want, ok := s.deferredGate.get(w.ID)
	if !ok {
		return false
	}
	if got, ok := s.deferredSignature(ctx, w); ok && got == want {
		s.deferredGate.skipped.Add(1)
		return true
	}
	s.deferredGate.forget(w.ID)
	return false
}

// rememberDeferral caches the signature the committed deferral proved, and
// forgets the rule when the dispatch did not end in such a deferral.
func (s *IssueWakeupService) rememberDeferral(w db.IssueWakeup) {
	if sig, ok := s.deferredGate.take(w.ID); ok {
		s.deferredGate.set(w.ID, sig)
		return
	}
	s.deferredGate.forget(w.ID)
}
