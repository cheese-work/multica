package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// fakePolicyServer stores one workspace's policies and records every call.
type fakePolicyServer struct {
	policies map[string][]string
	calls    []string
	deny     int // when set, every write answers with this status
}

func newFakePolicyServer(t *testing.T, stored map[string][]string) *fakePolicyServer {
	t.Helper()
	f := &fakePolicyServer{policies: stored}
	initial := []string{".github/**", "**/AGENTS.md"}
	view := func(name string) map[string]any {
		if p, ok := f.policies[name]; ok {
			return map[string]any{"name": name, "patterns": p, "source": "workspace"}
		}
		return map[string]any{"name": name, "patterns": initial, "source": "initial"}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.calls = append(f.calls, r.Method+" "+r.URL.Path)
		const base = "/api/workspaces/ws-1/protected-path-policies"
		if r.URL.Path != base && !strings.HasPrefix(r.URL.Path, base+"/") {
			http.NotFound(w, r)
			return
		}
		name := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, base), "/")
		if r.Method != http.MethodGet && f.deny != 0 {
			http.Error(w, `{"error":"only a person can write a protected-path policy"}`, f.deny)
			return
		}
		switch {
		case r.Method == http.MethodGet && name == "":
			_ = json.NewEncoder(w).Encode(map[string]any{"policies": []any{view("default")}})
		case r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(view(name))
		case r.Method == http.MethodPut:
			var body struct {
				Patterns []string `json:"patterns"`
			}
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
			f.policies[name] = body.Patterns
			_ = json.NewEncoder(w).Encode(view(name))
		case r.Method == http.MethodDelete:
			if _, ok := f.policies[name]; !ok {
				http.NotFound(w, r)
				return
			}
			delete(f.policies, name)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("MULTICA_SERVER_URL", srv.URL)
	t.Setenv("MULTICA_WORKSPACE_ID", "ws-1")
	t.Setenv("MULTICA_TOKEN", "mat_test-token")
	return f
}

func protectedPathsTestCmd(name string) *cobra.Command {
	c := &cobra.Command{Use: "protected-paths"}
	c.Flags().String("name", name, "")
	c.Flags().String("output", "json", "")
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
	for _, c := range f.calls {
		if strings.HasPrefix(c, "PUT") || strings.HasPrefix(c, "DELETE") {
			t.Fatalf("refused remove sent a write: %v", f.calls)
		}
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
}

func TestProtectedPathsRejectsBadNameBeforeAnyCall(t *testing.T) {
	f := newFakePolicyServer(t, map[string][]string{})
	_, err := captureStdout(t, func() error { return runProtectedPathsSet(protectedPathsTestCmd("a b"), []string{"x/**"}) })
	if err == nil || len(f.calls) != 0 {
		t.Fatalf("err = %v, calls = %v; want a refusal with no request", err, f.calls)
	}
}
