package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRegisterResponseScopedSandboxAckContract(t *testing.T) {
	t.Run("new server acknowledgement decodes true (C2)", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"runtimes":           []map[string]any{{"id": "rt-1", "name": "Claude", "provider": "claude", "status": "online"}},
				"repos":              []any{},
				"repos_version":      "v1",
				"scoped_sandbox_ack": true,
			})
		}))
		defer srv.Close()

		c := NewClient(srv.URL)
		resp, err := c.Register(context.Background(), map[string]any{"workspace_id": "ws-1", "daemon_id": "d-1"})
		if err != nil {
			t.Fatalf("Register: %v", err)
		}
		if !resp.ScopedSandboxAck {
			t.Fatalf("ScopedSandboxAck = false, want true")
		}
	})

	t.Run("old server omitting ack decodes false for C3 skewed-upgrade refusal", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"runtimes":      []map[string]any{{"id": "rt-1", "name": "Claude", "provider": "claude", "status": "online"}},
				"repos":         []any{},
				"repos_version": "v1",
			})
		}))
		defer srv.Close()

		c := NewClient(srv.URL)
		resp, err := c.Register(context.Background(), map[string]any{"workspace_id": "ws-1", "daemon_id": "d-1"})
		if err != nil {
			t.Fatalf("Register: %v", err)
		}
		if resp.ScopedSandboxAck {
			t.Fatalf("ScopedSandboxAck = true, want false when omitted by old server")
		}
	})
}
