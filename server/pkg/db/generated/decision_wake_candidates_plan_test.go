package db

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestListDecisionWakeCandidatesPlanWithC00RequestCount(t *testing.T) {
	ctx, tx := oracleTx(t)
	for _, statement := range []string{
		`CREATE TEMP TABLE decision_request AS SELECT * FROM public.decision_request WHERE false`,
		`CREATE UNIQUE INDEX decision_request_plan_pkey ON decision_request (id)`,
		`CREATE TEMP TABLE issue (id uuid PRIMARY KEY, workspace_id uuid)`,
		`CREATE TEMP TABLE decision_answer (decision_request_id uuid, disclaimed_at timestamptz, woken_at timestamptz, wake_at timestamptz)`,
		`CREATE TEMP TABLE decision_wait (request_ids uuid[], closed_at timestamptz)`,
		`CREATE TEMP TABLE decision_intent (id uuid PRIMARY KEY, workspace_id uuid, group_woken_at timestamptz, sealed_at timestamptz)`,
		`CREATE INDEX IF NOT EXISTS decision_request_live_intent_idx ON decision_request (decision_intent_id) WHERE status <> 'cancelled'`,
		`INSERT INTO issue VALUES ('00000000-0000-0000-0000-000000000001', '00000000-0000-0000-0000-000000000010')`,
		`INSERT INTO decision_intent
		 SELECT ('00000000-0000-0000-0000-' || lpad((g + 20)::text, 12, '0'))::uuid,
		        '00000000-0000-0000-0000-000000000010', NULL, now()
		 FROM generate_series(1, 79) g`,
		`INSERT INTO decision_request (id, issue_id, workspace_id, authority, kind, status, decision_intent_id)
		 SELECT ('00000000-0000-0000-0001-' || lpad(g::text, 12, '0'))::uuid,
		        '00000000-0000-0000-0000-000000000001', '00000000-0000-0000-0000-000000000010',
		        'human', 'decision', CASE WHEN g = 1 THEN 'answered' ELSE 'open' END,
		        ('00000000-0000-0000-0000-' || lpad((((g - 1) % 79) + 21)::text, 12, '0'))::uuid
		 FROM generate_series(1, 6800) g`,
		`UPDATE decision_request SET status = 'answered' WHERE id IN (
		 SELECT ('00000000-0000-0000-0001-' || lpad(g::text, 12, '0'))::uuid FROM generate_series(1, 79) g)`,
		`INSERT INTO decision_answer
		 SELECT ('00000000-0000-0000-0001-' || lpad(g::text, 12, '0'))::uuid,
		        NULL, NULL, clock_timestamp() - interval '1 minute'
		 FROM generate_series(1, 79) g`,
		`ANALYZE decision_request`,
		`ANALYZE issue`,
		`ANALYZE decision_answer`,
		`ANALYZE decision_wait`,
		`ANALYZE decision_intent`,
	} {
		if _, err := tx.Exec(ctx, statement); err != nil {
			t.Fatalf("fixture: %v\n%s", err, statement)
		}
	}

	if _, err := tx.Exec(ctx, `SET LOCAL jit = off`); err != nil {
		t.Fatal(err)
	}
	var raw []byte
	if err := tx.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, TIMING OFF, FORMAT JSON) "+listDecisionWakeCandidates, int32(100)).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var plans []struct {
		ExecutionTime float64 `json:"Execution Time"`
		Plan          struct {
			Plans []struct {
				Plans []struct {
					IndexName string `json:"Index Name"`
				} `json:"Plans"`
			} `json:"Plans"`
		} `json:"Plan"`
	}
	if err := json.Unmarshal(raw, &plans); err != nil || len(plans) != 1 {
		t.Fatalf("read execution plan: %v", err)
	}
	t.Logf("6,800 decision_request fixture execution: %.3f ms", plans[0].ExecutionTime)
	if !strings.Contains(string(raw), "decision_request_live_intent_idx") {
		t.Fatalf("plan does not use decision_request_live_intent_idx")
	}
	if plans[0].ExecutionTime >= 50 {
		t.Fatalf("ListDecisionWakeCandidates took %.1f ms, want under 50 ms; plan:\n%s", plans[0].ExecutionTime, raw)
	}
	if strings.Contains(string(raw), `"JIT"`) {
		t.Fatalf("decision candidate plan unexpectedly invoked JIT\n%s", raw)
	}
}
