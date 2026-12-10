package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const rcWS = "00000000-0000-0000-0000-0000000000rc"

const rcClaims = `{"claims":[
 {"id":"c1","state":"ambiguous","mode":"fresh_replay","issue_id":"i1","failed_task_id":"t1","successor_task_id":null,"claimed_at":"2026-12-10T10:00:00Z","age_seconds":3700,"stale":true,"live":false},
 {"id":"c2","state":"submitted","mode":"fresh_replay","issue_id":null,"failed_task_id":"t2","successor_task_id":"t3","claimed_at":"2026-12-10T10:00:00Z","age_seconds":90,"stale":false,"live":true}]}`

func rcServer(t *testing.T) (query *string, body *string) {
	t.Helper()
	var q, b string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/workspaces/"+rcWS+"/recovery-claims":
			q = r.URL.RawQuery
			w.Write([]byte(rcClaims))
		case r.Method == "POST" && r.URL.Path == "/api/workspaces/"+rcWS+"/recovery-claims/reconcile":
			raw, _ := io.ReadAll(r.Body)
			b = string(raw)
			w.Write([]byte(`{"reconciled":2}`))
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("MULTICA_SERVER_URL", srv.URL)
	t.Setenv("MULTICA_TOKEN", "mat_test-token")
	t.Setenv("MULTICA_WORKSPACE_ID", rcWS)
	return &q, &b
}

func TestRecoveryClaimListTable(t *testing.T) {
	q, _ := rcServer(t)
	for _, name := range []string{"limit", "output"} {
		f := recoveryClaimListCmd.Flags().Lookup(name)
		_ = f.Value.Set(f.DefValue)
		f.Changed = false
	}
	if err := recoveryClaimListCmd.Flags().Set("limit", "25"); err != nil {
		t.Fatal(err)
	}
	out, err := captureStdout(t, func() error { return recoveryClaimListCmd.RunE(recoveryClaimListCmd, nil) })
	if err != nil {
		t.Fatal(err)
	}
	if *q != "limit=25" {
		t.Errorf("query = %q, want limit=25", *q)
	}
	for _, want := range []string{"CLAIM", "ambiguous", "i1", "t1", "1h 1m", "stale", "t3", "live"} {
		if !strings.Contains(out, want) {
			t.Errorf("table missing %q:\n%s", want, out)
		}
	}
}

func TestRecoveryClaimReconcileSendsClaimID(t *testing.T) {
	_, body := rcServer(t)
	for _, name := range []string{"claim-id", "output"} {
		f := recoveryClaimReconcileCmd.Flags().Lookup(name)
		_ = f.Value.Set(f.DefValue)
		f.Changed = false
	}
	if err := recoveryClaimReconcileCmd.Flags().Set("claim-id", "c1"); err != nil {
		t.Fatal(err)
	}
	if err := recoveryClaimReconcileCmd.Flags().Set("output", "json"); err != nil {
		t.Fatal(err)
	}
	out, err := captureStdout(t, func() error { return recoveryClaimReconcileCmd.RunE(recoveryClaimReconcileCmd, nil) })
	if err != nil {
		t.Fatal(err)
	}
	var sent map[string]string
	if err := json.Unmarshal([]byte(*body), &sent); err != nil || sent["claim_id"] != "c1" {
		t.Fatalf("request body = %q, want claim_id c1", *body)
	}
	if !strings.Contains(out, `"reconciled": 2`) {
		t.Errorf("output = %s, want reconciled count", out)
	}
}
