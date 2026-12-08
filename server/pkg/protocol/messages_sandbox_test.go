package protocol

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestRuntimeInfoDaemonSandboxSerialization(t *testing.T) {
	t.Run("includes optional per-runtime daemon_sandbox", func(t *testing.T) {
		payload := DaemonRegisterPayload{
			DaemonID: "daemon-mixed",
			AgentID:  "agent-1",
			DaemonSandbox: &DaemonSandboxState{
				Mode:             "off",
				Isolated:         false,
				Broker:           "off",
				UnsandboxedPaths: []string{},
			},
			Runtimes: []RuntimeInfo{
				{
					Type:    "antigravity",
					Version: "1.5.26",
					Status:  "online",
					DaemonSandbox: &DaemonSandboxState{
						Mode:             "off",
						Isolated:         false,
						Broker:           "off",
						UnsandboxedPaths: []string{},
					},
				},
				{
					Type:    "claude",
					Version: "2.1.318",
					Status:  "online",
					DaemonSandbox: &DaemonSandboxState{
						Mode:             "on",
						Isolated:         true,
						Broker:           "ready",
						UnsandboxedPaths: []string{},
					},
				},
			},
		}

		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		var decoded DaemonRegisterPayload
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("unmarshal payload: %v", err)
		}
		if !reflect.DeepEqual(decoded, payload) {
			t.Fatalf("roundtrip = %+v, want %+v", decoded, payload)
		}
	})

	t.Run("omits daemon_sandbox when nil for legacy compatibility", func(t *testing.T) {
		raw, err := json.Marshal(RuntimeInfo{
			Type:    "claude",
			Version: "2.1.318",
			Status:  "online",
		})
		if err != nil {
			t.Fatalf("marshal runtime info: %v", err)
		}
		var got map[string]any
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("unmarshal map: %v", err)
		}
		if _, exists := got["daemon_sandbox"]; exists {
			t.Fatalf("expected daemon_sandbox omitted when nil, got %s", raw)
		}
	})
}
