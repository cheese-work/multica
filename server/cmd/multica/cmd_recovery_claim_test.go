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

const rcClaims = `{"next_cursor":"page2","claims":[
 {"id":"c1","state":"ambiguous","mode":"fresh_replay","issue_id":"i1","failed_task_id":"t1","successor_task_id":null,"claimed_at":"2026-12-10T10:00:00Z","age_seconds":3700,"stale":true,"live":false,"paced":true},
 {"id":"c2","state":"submitted","mode":"native_resume","issue_id":null,"failed_task_id":"t2","successor_task_id":"t3","claimed_at":"2026-12-10T10:00:00Z","age_seconds":90,"stale":false,"live":true,"paced":false}]}`

const rcSecondPage = `{"next_cursor":null,"claims":[
 {"id":"c9","state":"claimed","mode":"fresh_replay","issue_id":"i9","failed_task_id":"t9","successor_task_id":null,"claimed_at":"2026-12-10T10:00:00Z","age_seconds":7200,"stale":true,"live":false}]}`

func resetRecoveryClaimListFlags() {
	for _, name := range []string{"limit", "output", "cursor", "all"} {
		f := recoveryClaimListCmd.Flags().Lookup(name)
		_ = f.Value.Set(f.DefValue)
		f.Changed = false
	}
}

func rcServer(t *testing.T) (query *string, body *string) {
	t.Helper()
	var q, b string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/workspaces/"+rcWS+"/recovery-claims":
			q = r.URL.RawQuery
			if r.URL.Query().Get("cursor") == "page2" {
				w.Write([]byte(rcSecondPage))
				return
			}
			w.Write([]byte(rcClaims))
		case r.Method == "POST" && r.URL.Path == "/api/workspaces/"+rcWS+"/recovery-claims/reconcile":
			raw, _ := io.ReadAll(r.Body)
			b = string(raw)
			if strings.Contains(b, "more") {
				w.Write([]byte(`{"reconciled":200,"more":true}`))
				return
			}
			w.Write([]byte(`{"reconciled":2,"more":false}`))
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
	resetRecoveryClaimListFlags()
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
	for _, want := range []string{"CLAIM", "SLOT", "paced", "exempt", "ambiguous", "i1", "t1", "1h 1m", "stale", "t3", "live"} {
		if !strings.Contains(out, want) {
			t.Errorf("table missing %q:\n%s", want, out)
		}
	}
}

func TestRecoveryClaimListPointsAtTheNextPage(t *testing.T) {
	q, _ := rcServer(t)
	resetRecoveryClaimListFlags()
	out, err := captureStdout(t, func() error { return recoveryClaimListCmd.RunE(recoveryClaimListCmd, nil) })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "--cursor page2") || strings.Contains(out, "c9") {
		t.Errorf("first page should name the next cursor and not show page two:\n%s", out)
	}
	resetRecoveryClaimListFlags()
	if err := recoveryClaimListCmd.Flags().Set("cursor", "page2"); err != nil {
		t.Fatal(err)
	}
	out, err = captureStdout(t, func() error { return recoveryClaimListCmd.RunE(recoveryClaimListCmd, nil) })
	if err != nil {
		t.Fatal(err)
	}
	if *q != "cursor=page2" || !strings.Contains(out, "c9") || strings.Contains(out, "--cursor") {
		t.Errorf("second page query=%q, want cursor=page2 and the last claim with no further cursor:\n%s", *q, out)
	}
}

func TestRecoveryClaimListAllFollowsEveryPage(t *testing.T) {
	rcServer(t)
	resetRecoveryClaimListFlags()
	if err := recoveryClaimListCmd.Flags().Set("all", "true"); err != nil {
		t.Fatal(err)
	}
	out, err := captureStdout(t, func() error { return recoveryClaimListCmd.RunE(recoveryClaimListCmd, nil) })
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"c1", "c2", "c9"} {
		if !strings.Contains(out, want) {
			t.Errorf("--all output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "--cursor") {
		t.Errorf("--all should not leave a cursor hint:\n%s", out)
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

func TestRecoveryClaimReconcileSaysWhenMoreMayRemain(t *testing.T) {
	rcServer(t)
	for _, name := range []string{"claim-id", "output"} {
		f := recoveryClaimReconcileCmd.Flags().Lookup(name)
		_ = f.Value.Set(f.DefValue)
		f.Changed = false
	}
	// The fake server answers more=true when the request names this claim.
	if err := recoveryClaimReconcileCmd.Flags().Set("claim-id", "more"); err != nil {
		t.Fatal(err)
	}
	out, err := captureStdout(t, func() error { return recoveryClaimReconcileCmd.RunE(recoveryClaimReconcileCmd, nil) })
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"reconciled 200 recovery claim(s)", "More stale claims may remain", "Run reconcile again"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}
