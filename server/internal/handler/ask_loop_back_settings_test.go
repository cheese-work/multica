package handler

import "testing"

func TestAskLoopBackGroupedSetting(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{`{"ask_loop_back":"on"}`, true},
		{`{"ask_loop_back":"off"}`, false},
		{`{"ask_loop_back":"on","run_guards":{"ask":"off"}}`, false},
		{`{"ask_loop_back":"off","run_guards":{"ask":"warn"}}`, true},
		{`{"ask_loop_back":"off","run_guards":{"ask":"block"}}`, true},
	} {
		if got := askLoopBackEnabled([]byte(tc.raw)); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.raw, got, tc.want)
		}
	}
}
