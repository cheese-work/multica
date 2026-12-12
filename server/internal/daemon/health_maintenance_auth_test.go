package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Gate 4 (CHE-12509): the upstream daemon-wide maintenance routes POST /gc and
// POST /storage/clean must sit behind the owner maintenance window token, and
// must never be reachable from the task listener.

func postMaintenanceRoute(t *testing.T, srv *httptest.Server, path, token, body string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srv.URL+path, bytes.NewReader([]byte(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set(maintenanceTokenHeader, token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestMaintenanceRoutes_RefuseDestructiveRequestsWithoutWindowToken(t *testing.T) {
	d, _ := newMaintenanceTestDaemon()
	srv := httptest.NewServer(d.healthMux(time.Now()))
	defer srv.Close()

	routes := []struct {
		path string
		body string
	}{
		{"/gc", `{}`},
		{"/gc", ``},
		{"/gc", `{"max_bytes":1,"has_max_bytes":true}`},
		{"/storage/clean", `{}`},
		{"/storage/clean", `{"mode":"delete","paths":["/tmp/anything"],"force":true}`},
		{"/storage/clean", `{"mode":"repo_cache"}`},
	}
	for _, rt := range routes {
		// No window, no token: refused before the handler runs.
		if code, out := postMaintenanceRoute(t, srv, rt.path, "", rt.body); code != http.StatusUnauthorized || out["error"] != string(errMaintenanceTokenRequired) {
			t.Fatalf("%s %q without token: %d %v", rt.path, rt.body, code, out)
		}
		// A token for a window that is not held is refused too.
		if code, out := postMaintenanceRoute(t, srv, rt.path, "deadbeef", rt.body); code != http.StatusConflict || out["error"] != string(errMaintenanceNotHeld) {
			t.Fatalf("%s %q with stale token: %d %v", rt.path, rt.body, code, out)
		}
	}

	tok := mustAcquire(t, d)
	for _, rt := range routes {
		// A held window still refuses a caller without its token.
		if code, out := postMaintenanceRoute(t, srv, rt.path, "", rt.body); code != http.StatusUnauthorized {
			t.Fatalf("%s %q without token while held: %d %v", rt.path, rt.body, code, out)
		}
		if code, out := postMaintenanceRoute(t, srv, rt.path, tok+"x", rt.body); code != http.StatusForbidden || out["error"] != string(errMaintenanceTokenMismatch) {
			t.Fatalf("%s %q with wrong token while held: %d %v", rt.path, rt.body, code, out)
		}
	}
	if err := d.releaseMaintenance(tok); err != nil {
		t.Fatalf("release: %v", err)
	}
}

func TestMaintenanceRoutes_RejectNonPost(t *testing.T) {
	d, _ := newMaintenanceTestDaemon()
	srv := httptest.NewServer(d.healthMux(time.Now()))
	defer srv.Close()
	for _, path := range []string{"/gc", "/storage/clean"} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("GET %s: %d, want 405", path, resp.StatusCode)
		}
	}
}

func TestRequireMaintenanceToken_AdmitsHeldWindowTokenAndPreservesBody(t *testing.T) {
	d, _ := newMaintenanceTestDaemon()
	var calls int
	var gotBody string
	next := func(w http.ResponseWriter, r *http.Request) {
		calls++
		raw, _ := io.ReadAll(r.Body)
		gotBody = string(raw)
		w.WriteHeader(http.StatusOK)
	}
	srv := httptest.NewServer(d.requireMaintenanceToken(next))
	defer srv.Close()

	tok := mustAcquire(t, d)
	body := `{"mode":"artifacts","paths":["a"]}`
	if code, _ := postMaintenanceRoute(t, srv, "/", tok, body); code != http.StatusOK || calls != 1 {
		t.Fatalf("held window token: code=%d calls=%d", code, calls)
	}
	if gotBody != body {
		t.Fatalf("handler body = %q, want %q", gotBody, body)
	}

	// Once an authorized shutdown froze the window, destructive work is refused.
	if err := d.authorizeShutdown(tok); err != nil {
		t.Fatalf("authorize shutdown: %v", err)
	}
	if code, out := postMaintenanceRoute(t, srv, "/", tok, body); code != http.StatusConflict || out["error"] != string(errMaintenanceClosing) || calls != 1 {
		t.Fatalf("closing window: code=%d out=%v calls=%d", code, out, calls)
	}
}

func TestRequireMaintenanceToken_DryRunPreviewNeedsNoToken(t *testing.T) {
	d, _ := newMaintenanceTestDaemon()
	var calls int
	next := func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusOK)
	}
	srv := httptest.NewServer(d.requireMaintenanceToken(next))
	defer srv.Close()

	if code, _ := postMaintenanceRoute(t, srv, "/", "", `{"dry_run":true}`); code != http.StatusOK || calls != 1 {
		t.Fatalf("dry run without token: code=%d calls=%d", code, calls)
	}
	// A presented token must still be valid, even for a preview.
	if code, _ := postMaintenanceRoute(t, srv, "/", "bogus", `{"dry_run":true}`); code != http.StatusConflict || calls != 1 {
		t.Fatalf("dry run with stale token: code=%d calls=%d", code, calls)
	}
	// dry_run:false is destructive.
	if code, _ := postMaintenanceRoute(t, srv, "/", "", `{"dry_run":false}`); code != http.StatusUnauthorized || calls != 1 {
		t.Fatalf("dry_run false without token: code=%d calls=%d", code, calls)
	}
	// Malformed JSON cannot smuggle a destructive request past the probe.
	if code, _ := postMaintenanceRoute(t, srv, "/", "", `{"dry_run":true`); code != http.StatusBadRequest || calls != 1 {
		t.Fatalf("malformed body: code=%d calls=%d", code, calls)
	}
}

func TestRequireMaintenanceToken_BoundsBody(t *testing.T) {
	d, _ := newMaintenanceTestDaemon()
	srv := httptest.NewServer(d.requireMaintenanceToken(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("oversized body reached the handler")
	}))
	defer srv.Close()
	big := `{"dry_run":true,"pad":"` + string(bytes.Repeat([]byte("a"), maintenanceRouteBodyLimit)) + `"}`
	if code, _ := postMaintenanceRoute(t, srv, "/", "", big); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body: code=%d, want 413", code)
	}
}

func TestTaskMux_DoesNotServeMaintenanceRoutes(t *testing.T) {
	d, _ := newMaintenanceTestDaemon()
	srv := httptest.NewServer(d.taskMux(time.Now()))
	defer srv.Close()
	for _, path := range []string{"/gc", "/storage/clean", "/disk-usage", "/shutdown", "/maintenance/acquire"} {
		code, _ := postMaintenanceRoute(t, srv, path, "", `{"dry_run":true}`)
		if code != http.StatusNotFound {
			t.Fatalf("task listener %s: %d, want 404", path, code)
		}
	}
}

func TestAuthorizeMaintenanceRoute(t *testing.T) {
	d, _ := newMaintenanceTestDaemon()
	if err := d.authorizeMaintenanceRoute(""); !errors.Is(err, errMaintenanceTokenRequired) {
		t.Fatalf("empty token: %v", err)
	}
	if err := d.authorizeMaintenanceRoute("x"); !errors.Is(err, errMaintenanceNotHeld) {
		t.Fatalf("no window: %v", err)
	}
	tok, _, err := d.acquireMaintenance(context.Background(), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.authorizeMaintenanceRoute(tok); err != nil {
		t.Fatalf("held window token: %v", err)
	}
	if err := d.authorizeMaintenanceRoute("y"); !errors.Is(err, errMaintenanceTokenMismatch) {
		t.Fatalf("wrong token: %v", err)
	}
	_ = d.releaseMaintenance(tok)
	if err := d.authorizeMaintenanceRoute(tok); !errors.Is(err, errMaintenanceNotHeld) {
		t.Fatalf("released window: %v", err)
	}
}
