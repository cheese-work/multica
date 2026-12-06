package main

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

// cardRefTestToken is a throwaway value for the test router only; it is not a secret.
var cardRefTestToken = strings.Repeat("p", 40)

// The doop pin channel is reachable through the real router, behind its bearer
// token, and reads and writes the real card_ref table (CHE-7538).
func TestCardRefRoutesMountedOnRouter(t *testing.T) {
	if testServer == nil {
		t.Skip("no database connection")
	}
	ctx := context.Background()
	const id = "che7538-route-card"
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM card_ref WHERE card_request_id LIKE 'che7538-route-%'`)
	})
	if _, err := testPool.Exec(ctx, `INSERT INTO card_ref (card_request_id, status) VALUES ($1, 'open') ON CONFLICT (card_request_id) DO UPDATE SET status='open'`, id); err != nil {
		t.Fatal(err)
	}
	call := func(method, path, auth string) (int, string) {
		req, err := http.NewRequest(method, testServer.URL+path, strings.NewReader(""))
		if err != nil {
			t.Fatal(err)
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, strings.TrimSpace(string(body))
	}
	bearer := "Bearer " + cardRefTestToken
	base := "/api/service/card-refs/"

	if code, _ := call("GET", base+id+"/status", ""); code != http.StatusUnauthorized {
		t.Fatalf("no token: status=%d, want 401", code)
	}
	if code, _ := call("GET", base+id+"/status", "Bearer "+strings.Repeat("x", 40)); code != http.StatusUnauthorized {
		t.Fatalf("wrong token: status=%d, want 401", code)
	}
	if code, body := call("GET", base+id+"/status", bearer); code != 200 || body != `{"status":"open"}` {
		t.Fatalf("ref_status: %d %s", code, body)
	}
	if code, body := call("GET", base+"che7538-route-none/status", bearer); code != 200 || body != `{"status":"missing"}` {
		t.Fatalf("ref_status missing: %d %s", code, body)
	}
	// A2 leaves an open card alone and says so.
	if code, body := call("POST", base+id+"/abort-if-pending", bearer); code != 200 || body != `{"status":"open","notAborted":true}` {
		t.Fatalf("abort_if_pending on open: %d %s", code, body)
	}
	// A2 on a missing card writes the void tombstone.
	if code, body := call("POST", base+"che7538-route-ghost/abort-if-pending", bearer); code != 200 || body != `{"status":"void","notAborted":false}` {
		t.Fatalf("abort_if_pending on missing: %d %s", code, body)
	}
	var s string
	if err := testPool.QueryRow(ctx, `SELECT status FROM card_ref WHERE card_request_id='che7538-route-ghost'`).Scan(&s); err != nil || s != "void" {
		t.Fatalf("tombstone row: %q %v", s, err)
	}
}
