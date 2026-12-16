package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

// fakePolicyServer stores one workspace's policies and records every call. A
// write opens a pending change, as the real server does: the fake applies it to
// the stored policy only when the test's owner "signs" (outcome "sign").
type fakePolicyServer struct {
	mu       sync.Mutex // the server handles polls and a cancel on separate goroutines
	policies map[string][]string
	calls    []string
	deny     int    // when set, opening a change answers with this status
	outcome  string // what the owner does: "sign" (default), "reject", "stale", "never"
	pending  map[string]fakeChange
	status   map[string]string
	opened   []map[string]any
	// dropCancel makes every cancel fail with a 500, as a lost request would.
	dropCancel bool
	// signOnCancel makes the owner's signature land just before a cancel arrives.
	signOnCancel bool
}

type fakeChange struct {
	name     string
	patterns []string
	remove   bool
}

func fakeDigest(patterns []string, stored bool) string {
	if !stored {
		return "initial"
	}
	return "sha:" + strings.Join(patterns, ",")
}

func newFakePolicyServer(t *testing.T, stored map[string][]string) *fakePolicyServer {
	t.Helper()
	f := &fakePolicyServer{policies: stored, pending: map[string]fakeChange{}, status: map[string]string{}}
	initial := []string{".github/**", "**/AGENTS.md"}
	view := func(name string) map[string]any {
		if p, ok := f.policies[name]; ok {
			return map[string]any{"name": name, "patterns": p, "source": "workspace", "sha256": fakeDigest(p, true)}
		}
		return map[string]any{"name": name, "patterns": initial, "source": "initial", "sha256": fakeDigest(initial, false)}
	}
	const root = "/api/workspaces/ws-1"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls = append(f.calls, r.Method+" "+r.URL.Path)
		path := strings.TrimPrefix(r.URL.Path, root)
		switch {
		case r.Method == http.MethodGet && path == "/protected-path-policies":
			_ = json.NewEncoder(w).Encode(map[string]any{"policies": []any{view("default")}})
		case r.Method == http.MethodGet && strings.HasPrefix(path, "/protected-path-policies/"):
			_ = json.NewEncoder(w).Encode(view(strings.TrimPrefix(path, "/protected-path-policies/")))
		case r.Method == http.MethodGet && path == "":
			_ = json.NewEncoder(w).Encode(map[string]any{"slug": "acme"})
		case r.Method == http.MethodPost && strings.HasSuffix(path, "/changes"):
			if f.deny != 0 {
				http.Error(w, `{"error":"only a person can change a protected-path policy"}`, f.deny)
				return
			}
			var body map[string]any
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
			f.opened = append(f.opened, body)
			name := strings.TrimSuffix(strings.TrimPrefix(path, "/protected-path-policies/"), "/changes")
			change := fakeChange{name: name, remove: body["delete"] == true}
			if list, ok := body["patterns"].([]any); ok {
				for _, p := range list {
					change.patterns = append(change.patterns, p.(string))
				}
			}
			id := "chg-" + name
			f.pending[id], f.status[id] = change, "pending"
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "status": "pending", "sign_path": "settings?tab=guard&protected_path_change=" + id})
		case r.Method == http.MethodGet && strings.HasPrefix(path, "/protected-path-policy-changes/"):
			id := strings.TrimPrefix(path, "/protected-path-policy-changes/")
			if f.status[id] == "pending" {
				switch f.outcome {
				case "", "sign":
					c := f.pending[id]
					if c.remove {
						delete(f.policies, c.name)
					} else {
						f.policies[c.name] = c.patterns
					}
					f.status[id] = "applied"
				case "reject", "stale":
					f.status[id] = f.outcome + "d"
					if f.outcome == "stale" {
						f.status[id] = "stale"
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "status": f.status[id]})
		case r.Method == http.MethodPost && strings.HasSuffix(path, "/cancel"):
			id := strings.TrimSuffix(strings.TrimPrefix(path, "/protected-path-policy-changes/"), "/cancel")
			if f.dropCancel {
				http.Error(w, `{"error":"unavailable"}`, http.StatusInternalServerError)
				return
			}
			if f.status[id] == "pending" && f.signOnCancel {
				c := f.pending[id]
				f.policies[c.name], f.status[id] = c.patterns, "applied"
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": "change_applied", "status": "applied"})
				return
			}
			if f.status[id] == "pending" {
				f.status[id] = "cancelled"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "status": f.status[id]})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("MULTICA_SERVER_URL", srv.URL)
	t.Setenv("MULTICA_WORKSPACE_ID", "ws-1")
	t.Setenv("MULTICA_TOKEN", "mat_test-token")
	t.Setenv("MULTICA_APP_URL", "https://app.example.test")
	old := protectedPathsPollEvery
	protectedPathsPollEvery = time.Millisecond
	t.Cleanup(func() { protectedPathsPollEvery = old })
	return f
}

// callsTo counts the recorded calls whose "METHOD path" ends with suffix.
func (f *fakePolicyServer) callsTo(method, suffix string) int {
	n := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, method+" ") && strings.HasSuffix(c, suffix) {
			n++
		}
	}
	return n
}

func protectedPathsTestCmd(name string) *cobra.Command {
	c := &cobra.Command{Use: "protected-paths"}
	c.Flags().String("name", name, "")
	c.Flags().String("output", "json", "")
	c.Flags().Duration("timeout", 5*time.Second, "")
	return c
}

func TestProtectedPathsListPrintsPolicies(t *testing.T) {
	newFakePolicyServer(t, map[string][]string{})
	out, err := captureStdout(t, func() error { return runProtectedPathsList(protectedPathsTestCmd("default"), nil) })
	if err != nil {
		t.Fatal(err)
	}
	var rows []protectedPathPolicyRow
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		t.Fatalf("%v in %q", err, out)
	}
	if len(rows) != 1 || rows[0].Name != "default" || rows[0].Source != "initial" || len(rows[0].Patterns) != 2 {
		t.Fatalf("rows = %+v", rows)
	}
}

func TestProtectedPathsSetReplacesPolicy(t *testing.T) {
	f := newFakePolicyServer(t, map[string][]string{"default": {"old/**"}})
	if _, err := captureStdout(t, func() error { return runProtectedPathsSet(protectedPathsTestCmd("default"), []string{"a/**", "b/**"}) }); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(f.policies["default"], []string{"a/**", "b/**"}) {
		t.Fatalf("stored = %v", f.policies["default"])
	}
}

func TestProtectedPathsAddKeepsExistingAndSkipsDuplicates(t *testing.T) {
	f := newFakePolicyServer(t, map[string][]string{"default": {"a/**"}})
	if _, err := captureStdout(t, func() error { return runProtectedPathsAdd(protectedPathsTestCmd("default"), []string{"b/**", "a/**"}) }); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(f.policies["default"], []string{"a/**", "b/**"}) {
		t.Fatalf("stored = %v", f.policies["default"])
	}
}

func TestProtectedPathsAddStartsFromTheInitialPolicy(t *testing.T) {
	f := newFakePolicyServer(t, map[string][]string{})
	if _, err := captureStdout(t, func() error { return runProtectedPathsAdd(protectedPathsTestCmd("default"), []string{"extra/**"}) }); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(f.policies["default"], []string{".github/**", "**/AGENTS.md", "extra/**"}) {
		t.Fatalf("stored = %v, want the initial policy plus the new pattern", f.policies["default"])
	}
}

func TestProtectedPathsRemoveDropsPatterns(t *testing.T) {
	f := newFakePolicyServer(t, map[string][]string{"default": {"a/**", "b/**", "c/**"}})
	if _, err := captureStdout(t, func() error { return runProtectedPathsRemove(protectedPathsTestCmd("default"), []string{"b/**"}) }); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(f.policies["default"], []string{"a/**", "c/**"}) {
		t.Fatalf("stored = %v", f.policies["default"])
	}
}

func TestProtectedPathsRemoveRefusesUnknownPatternAndLastPattern(t *testing.T) {
	f := newFakePolicyServer(t, map[string][]string{"default": {"a/**"}})
	err := func() error {
		_, err := captureStdout(t, func() error { return runProtectedPathsRemove(protectedPathsTestCmd("default"), []string{"zzz/**"}) })
		return err
	}()
	if err == nil || !strings.Contains(err.Error(), "zzz/**") {
		t.Fatalf("unknown pattern: err = %v", err)
	}
	_, err = captureStdout(t, func() error { return runProtectedPathsRemove(protectedPathsTestCmd("default"), []string{"a/**"}) })
	if err == nil || !strings.Contains(err.Error(), "reset") {
		t.Fatalf("last pattern: err = %v, want a refusal that names reset", err)
	}
	if !reflect.DeepEqual(f.policies["default"], []string{"a/**"}) {
		t.Fatalf("refused remove changed the policy: %v", f.policies["default"])
	}
	if len(f.opened) != 0 {
		t.Fatalf("refused remove opened a change: %v", f.opened)
	}
}

func TestProtectedPathsResetDeletesStoredPolicy(t *testing.T) {
	f := newFakePolicyServer(t, map[string][]string{"default": {"a/**"}})
	if _, err := captureStdout(t, func() error { return runProtectedPathsReset(protectedPathsTestCmd("default"), nil) }); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.policies["default"]; ok {
		t.Fatal("reset left the stored policy")
	}
}

func TestProtectedPathsWriteSurfacesServerRefusal(t *testing.T) {
	f := newFakePolicyServer(t, map[string][]string{"default": {"a/**"}})
	f.deny = http.StatusForbidden
	_, err := captureStdout(t, func() error { return runProtectedPathsSet(protectedPathsTestCmd("default"), []string{"b/**"}) })
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("err = %v, want the 403 to reach the caller", err)
	}
	if !reflect.DeepEqual(f.policies["default"], []string{"a/**"}) {
		t.Fatalf("stored = %v, want it untouched", f.policies["default"])
	}
}

func TestProtectedPathsRejectsBadNameBeforeAnyCall(t *testing.T) {
	f := newFakePolicyServer(t, map[string][]string{})
	_, err := captureStdout(t, func() error { return runProtectedPathsSet(protectedPathsTestCmd("a b"), []string{"x/**"}) })
	if err == nil || len(f.calls) != 0 {
		t.Fatalf("err = %v, calls = %v; want a refusal with no request", err, f.calls)
	}
}

// A write completes only after a person signs: the command opens a pending
// change, waits and writes nothing itself (CHE-13172).
func TestProtectedPathsSetWaitsForTheSignatureAndSendsTheBase(t *testing.T) {
	f := newFakePolicyServer(t, map[string][]string{"default": {"old/**"}})
	if _, err := captureStdout(t, func() error { return runProtectedPathsSet(protectedPathsTestCmd("default"), []string{"a/**"}) }); err != nil {
		t.Fatal(err)
	}
	if len(f.opened) != 1 || f.opened[0]["base_sha256"] != "sha:old/**" || !reflect.DeepEqual(f.opened[0]["patterns"], []any{"a/**"}) {
		t.Fatalf("opened = %v, want one change over the version the command read", f.opened)
	}
	if f.callsTo("GET", "/protected-path-policy-changes/chg-default") == 0 {
		t.Fatalf("calls = %v, want the command to poll the change", f.calls)
	}
	for _, c := range f.calls {
		if strings.HasPrefix(c, "PUT ") || strings.HasPrefix(c, "DELETE ") {
			t.Fatalf("the command wrote the policy itself: %v", f.calls)
		}
	}
}

func TestProtectedPathsWriteFailsAndLeavesThePolicyWhenTheOwnerRejects(t *testing.T) {
	for _, outcome := range []string{"reject", "stale"} {
		t.Run(outcome, func(t *testing.T) {
			f := newFakePolicyServer(t, map[string][]string{"default": {"old/**"}})
			f.outcome = outcome
			_, err := captureStdout(t, func() error { return runProtectedPathsSet(protectedPathsTestCmd("default"), []string{"a/**"}) })
			if err == nil || !strings.Contains(err.Error(), "unchanged") {
				t.Fatalf("err = %v, want a failure that says the policy is unchanged", err)
			}
			if !reflect.DeepEqual(f.policies["default"], []string{"old/**"}) {
				t.Fatalf("stored = %v, want it untouched", f.policies["default"])
			}
		})
	}
}

func TestProtectedPathsWriteTimeoutCancelsTheChangeAndFails(t *testing.T) {
	f := newFakePolicyServer(t, map[string][]string{"default": {"old/**"}})
	f.outcome = "never"
	cmd := protectedPathsTestCmd("default")
	_ = cmd.Flags().Set("timeout", "30ms")
	_, err := captureStdout(t, func() error { return runProtectedPathsSet(cmd, []string{"a/**"}) })
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("err = %v, want a timeout", err)
	}
	if f.status["chg-default"] != "cancelled" {
		t.Fatalf("change status = %q, want the timed-out change cancelled so nobody can sign it later", f.status["chg-default"])
	}
	if !reflect.DeepEqual(f.policies["default"], []string{"old/**"}) {
		t.Fatalf("stored = %v, want it untouched", f.policies["default"])
	}
}

func TestProtectedPathsTimeoutFlagIsBounded(t *testing.T) {
	f := newFakePolicyServer(t, map[string][]string{"default": {"old/**"}})
	for _, bad := range []string{"0s", "16m"} {
		cmd := protectedPathsTestCmd("default")
		_ = cmd.Flags().Set("timeout", bad)
		if _, err := captureStdout(t, func() error { return runProtectedPathsSet(cmd, []string{"a/**"}) }); err == nil {
			t.Fatalf("--timeout %s was accepted", bad)
		}
	}
	if len(f.opened) != 0 {
		t.Fatalf("a bad timeout opened a change: %v", f.opened)
	}
}

func TestProtectedPathsResetWaitsForTheSignature(t *testing.T) {
	f := newFakePolicyServer(t, map[string][]string{"default": {"a/**"}})
	f.outcome = "reject"
	if _, err := captureStdout(t, func() error { return runProtectedPathsReset(protectedPathsTestCmd("default"), nil) }); err == nil {
		t.Fatal("a rejected reset reported success")
	}
	if _, ok := f.policies["default"]; !ok {
		t.Fatal("a rejected reset removed the policy")
	}
	f.outcome = "sign"
	if _, err := captureStdout(t, func() error { return runProtectedPathsReset(protectedPathsTestCmd("default"), nil) }); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.policies["default"]; ok {
		t.Fatal("a signed reset left the stored policy")
	}
}

func TestProtectedPathsResetWithNothingStoredOpensNoChange(t *testing.T) {
	f := newFakePolicyServer(t, map[string][]string{})
	if _, err := captureStdout(t, func() error { return runProtectedPathsReset(protectedPathsTestCmd("default"), nil) }); err == nil {
		t.Fatal("reset of the built-in policy reported success")
	}
	if len(f.opened) != 0 {
		t.Fatalf("opened = %v, want no change", f.opened)
	}
}

func TestProtectedPathsOpenAsksTheServerToEndTheChangeAtTheDeadline(t *testing.T) {
	f := newFakePolicyServer(t, map[string][]string{"default": {"old/**"}})
	cmd := protectedPathsTestCmd("default")
	_ = cmd.Flags().Set("timeout", "90s")
	if _, err := captureStdout(t, func() error { return runProtectedPathsSet(cmd, []string{"a/**"}) }); err != nil {
		t.Fatal(err)
	}
	if len(f.opened) != 1 || f.opened[0]["ttl_seconds"] != float64(90) {
		t.Fatalf("opened = %v, want the change to carry the 90 s wait", f.opened)
	}
}

// A cancel that never arrives must not read as success: the change may still be
// signable until the server's own deadline, and the command says so.
func TestProtectedPathsTimeoutWithADroppedCancelFailsAndSaysItMayBePending(t *testing.T) {
	f := newFakePolicyServer(t, map[string][]string{"default": {"old/**"}})
	f.outcome, f.dropCancel = "never", true
	cmd := protectedPathsTestCmd("default")
	_ = cmd.Flags().Set("timeout", "30ms")
	_, err := captureStdout(t, func() error { return runProtectedPathsSet(cmd, []string{"a/**"}) })
	if err == nil || !strings.Contains(err.Error(), "may still be pending") {
		t.Fatalf("err = %v, want a failure that says the change may still be pending", err)
	}
	if got := f.callsTo("POST", "/cancel"); got < 2 {
		t.Fatalf("cancel attempts = %d, want the dropped cancel retried", got)
	}
	if !reflect.DeepEqual(f.policies["default"], []string{"old/**"}) {
		t.Fatalf("stored = %v, want it untouched", f.policies["default"])
	}
}

// The owner signs just as the wait ends: the cancel loses with a 409 and the
// command reports the applied change, not an unchanged policy.
func TestProtectedPathsSignatureThatWinsTheRaceAgainstTheCancelIsSuccess(t *testing.T) {
	f := newFakePolicyServer(t, map[string][]string{"default": {"old/**"}})
	f.outcome, f.signOnCancel = "never", true
	cmd := protectedPathsTestCmd("default")
	_ = cmd.Flags().Set("timeout", "30ms")
	if _, err := captureStdout(t, func() error { return runProtectedPathsSet(cmd, []string{"a/**"}) }); err != nil {
		t.Fatalf("err = %v, want success: the owner signed before the cancel landed", err)
	}
	if !reflect.DeepEqual(f.policies["default"], []string{"a/**"}) {
		t.Fatalf("stored = %v, want the signed patterns", f.policies["default"])
	}
}
