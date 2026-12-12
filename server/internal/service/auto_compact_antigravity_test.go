package service

import (
	"reflect"
	"testing"
)

// CHE-12082: an Antigravity run gets the compaction limit as env at claim time,
// from the same auto_compact setting Claude and the DM use. The default is
// 400000 tokens; a saved threshold_tokens_1m (max 400000) overrides it; a
// disabled rule or the agent's own env key leaves the run without one.
func TestAntigravityCompactEnv(t *testing.T) {
	ws := func(s string) []byte { return []byte(`{"auto_compact":` + s + `}`) }
	const key = "MULTICA_ANTIGRAVITY_AUTO_COMPACT_TOKENS"
	for _, tc := range []struct {
		name             string
		provider         string
		workspace, agent []byte
		userEnv          map[string]string
		want             map[string]string
	}{
		{"default is 400k", "antigravity", nil, nil, nil, map[string]string{key: "400000"}},
		{"other provider gets nothing", "claude", nil, nil, nil, nil},
		{"codex gets nothing", "codex", nil, nil, nil, nil},
		{"workspace token limit", "antigravity", ws(`{"threshold_tokens_1m":300000}`), nil, nil, map[string]string{key: "300000"}},
		{"agent overrides workspace", "antigravity", ws(`{"threshold_tokens_1m":300000}`), ws(`{"threshold_tokens_1m":250000}`), nil, map[string]string{key: "250000"}},
		{"agent null inherits workspace", "antigravity", ws(`{"threshold_tokens_1m":300000}`), ws(`{"threshold_tokens_1m":null}`), nil, map[string]string{key: "300000"}},
		{"saved percent keeps the 400k default", "antigravity", ws(`{"threshold_pct":80}`), nil, nil, map[string]string{key: "400000"}},
		{"200k token field does not move it", "antigravity", ws(`{"threshold_tokens_200k":150000}`), nil, nil, map[string]string{key: "400000"}},
		{"above 400k is ignored", "antigravity", ws(`{"threshold_tokens_1m":500000}`), nil, nil, map[string]string{key: "400000"}},
		{"disabled", "antigravity", ws(`{"enabled":false}`), nil, nil, nil},
		{"agent disables", "antigravity", nil, ws(`{"enabled":false}`), nil, nil},
		{"agent env wins", "antigravity", nil, nil, map[string]string{"multica_antigravity_auto_compact_tokens": "123"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := AntigravityCompactEnv(tc.provider, tc.workspace, tc.agent, tc.userEnv); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("AntigravityCompactEnv = %v, want %v", got, tc.want)
			}
		})
	}
}
