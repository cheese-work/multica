package guard

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	strongAgent = "aaaaaaaa-1111-4111-8111-aaaaaaaaaaaa"
	cheapAgent  = "bbbbbbbb-2222-4222-8222-bbbbbbbbbbbb"
)

func routePolicy(action string, targets ...string) *Policy {
	return &Policy{Version: 1, Plugins: []Plugin{
		{Name: "wakeup-create", Match: Match{Tool: "multica", Subcommand: []string{"issue", "wakeup", "create"}},
			Action: action, Builtin: "wakeup-route", Targets: targets},
		{Name: "wakeup-update", Match: Match{Tool: "multica", Subcommand: []string{"issue", "wakeup", "update"}},
			Action: action, Builtin: "wakeup-route", Targets: targets},
	}}
}

// routeWake runs one guarded multica call as agent under pol.
func routeWake(t *testing.T, f *fakeMultica, pol *Policy, agent string, args ...string) (int, string, string) {
	t.Helper()
	var out, errb, log bytes.Buffer
	e := &Engine{Policy: pol, Agent: agent, Runner: f, Log: &log, Out: &out, Err: &errb}
	code, err := e.Exec(context.Background(), "multica", args)
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	return code, errb.String(), log.String()
}

func statusWake(verb string, extra ...string) []string {
	return append([]string{"issue", "wakeup", verb, "CHE-1", "--after", "10m"}, extra...)
}

func TestRouteShadowLogsOneHitAndRunsTheCall(t *testing.T) {
	f := &fakeMultica{}
	code, errs, log := routeWake(t, f, routePolicy(ActionShadow, cheapAgent), strongAgent, statusWake("create")...)
	if code != 0 || len(f.streamed) != 1 || errs != "" {
		t.Fatalf("shadow must run the call silently: exit %d streamed %v errs %q", code, f.streamed, errs)
	}
	if hits(log) != 1 || !strings.Contains(log, strongAgent) || !strings.Contains(log, `"issue":"CHE-1"`) {
		t.Errorf("want one hit naming the creator and issue, got %q", log)
	}
}

func TestRouteDenyExitsTwoAndDoesNotStream(t *testing.T) {
	f := &fakeMultica{}
	code, errs, log := routeWake(t, f, routePolicy(ActionDeny, cheapAgent), strongAgent, statusWake("create")...)
	if code != 2 || len(f.streamed) != 0 {
		t.Fatalf("deny must refuse: exit %d streamed %v", code, f.streamed)
	}
	if want := "guard: " + wakeupRouteLine + "\n"; errs != want {
		t.Errorf("stderr = %q, want %q", errs, want)
	}
	if !strings.Contains(log, `"action":"refused"`) {
		t.Errorf("log %q", log)
	}
}

func TestRouteMessageOverridesTheLine(t *testing.T) {
	pol := routePolicy(ActionDeny, cheapAgent)
	pol.Plugins[0].Message = "use the cheap agent"
	f := &fakeMultica{}
	code, errs, _ := routeWake(t, f, pol, strongAgent, statusWake("create")...)
	if code != 2 || errs != "guard: use the cheap agent\n" {
		t.Errorf("exit %d stderr %q", code, errs)
	}
}

func TestRouteAgentIDFlag(t *testing.T) {
	for name, tc := range map[string]struct {
		args []string
		hit  bool
	}{
		"in targets":         {statusWake("create", "--agent-id", cheapAgent), false},
		"in targets (=form)": {statusWake("create", "--agent-id="+cheapAgent), false},
		"not in targets":     {statusWake("create", "--agent-id", strongAgent), true},
	} {
		f := &fakeMultica{}
		code, _, log := routeWake(t, f, routePolicy(ActionShadow, cheapAgent), strongAgent, tc.args...)
		if code != 0 || len(f.streamed) != 1 || (hits(log) == 1) != tc.hit {
			t.Errorf("%s: exit %d streamed %v log %q", name, code, f.streamed, log)
		}
	}
}

func TestRouteCreatorInTargetsPasses(t *testing.T) {
	f := &fakeMultica{}
	_, _, log := routeWake(t, f, routePolicy(ActionDeny, cheapAgent), cheapAgent, statusWake("create")...)
	if len(f.streamed) != 1 || hits(log) != 0 {
		t.Errorf("streamed %v log %q", f.streamed, log)
	}
}

func TestRouteJudgmentLine(t *testing.T) {
	for name, tc := range map[string]struct {
		instruction string
		pass        bool
	}{
		"reason":               {"Judgment: needs the author's context", true},
		"reason on later line": {"Check the PR.\nJudgment: keep the thread\nDone.", true},
		"crlf":                 {"Judgment: reason\r\n", true},
		"no reason":            {"Judgment:", false},
		"blank reason":         {"Judgment:   \nnext", false},
		"not at line start":    {"see Judgment: reason", false},
		"no judgment":          {"Check the PR.", false},
	} {
		f := &fakeMultica{}
		code, _, log := routeWake(t, f, routePolicy(ActionDeny, cheapAgent), strongAgent,
			statusWake("create", "--instruction", tc.instruction)...)
		if tc.pass != (code == 0 && len(f.streamed) == 1) {
			t.Errorf("%s: pass=%v but exit %d streamed %v log %q", name, tc.pass, code, f.streamed, log)
		}
	}
}

func TestRouteInstructionFile(t *testing.T) {
	dir := t.TempDir()
	ok := filepath.Join(dir, "ok.md")
	bad := filepath.Join(dir, "bad.md")
	if err := os.WriteFile(ok, []byte("Check.\nJudgment: reason\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bad, []byte("Check.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pol := routePolicy(ActionDeny, cheapAgent)

	f := &fakeMultica{}
	if code, _, _ := routeWake(t, f, pol, strongAgent, statusWake("create", "--instruction-file", ok)...); code != 0 || len(f.streamed) != 1 {
		t.Errorf("file with a Judgment line: exit %d streamed %v", code, f.streamed)
	}
	f = &fakeMultica{}
	if code, _, _ := routeWake(t, f, pol, strongAgent, statusWake("create", "--instruction-file", bad)...); code != 2 || len(f.streamed) != 0 {
		t.Errorf("file without one: exit %d streamed %v", code, f.streamed)
	}
	f = &fakeMultica{}
	code, errs, log := routeWake(t, f, pol, strongAgent, statusWake("create", "--instruction-file", filepath.Join(dir, "missing.md"))...)
	if code != 0 || len(f.streamed) != 1 || errs != "" || !strings.Contains(log, `"action":"plugin-error"`) || !strings.Contains(log, "unreadable") {
		t.Errorf("unreadable file must pass with a note: exit %d errs %q log %q", code, errs, log)
	}
}

func TestRouteUpdateChecksOnlyWithAgentID(t *testing.T) {
	pol := routePolicy(ActionDeny, cheapAgent)
	f := &fakeMultica{}
	if code, _, log := routeWake(t, f, pol, strongAgent, statusWake("update")...); code != 0 || len(f.streamed) != 1 || log != "" && hits(log) != 0 {
		t.Errorf("update without --agent-id: exit %d streamed %v log %q", code, f.streamed, log)
	}
	f = &fakeMultica{}
	if code, _, _ := routeWake(t, f, pol, strongAgent, statusWake("update", "--agent-id", strongAgent)...); code != 2 || len(f.streamed) != 0 {
		t.Errorf("update to a non-target: exit %d streamed %v", code, f.streamed)
	}
	f = &fakeMultica{}
	if code, _, _ := routeWake(t, f, pol, strongAgent, statusWake("update", "--agent-id", cheapAgent)...); code != 0 || len(f.streamed) != 1 {
		t.Errorf("update to a target: exit %d streamed %v", code, f.streamed)
	}
}

func TestRouteEmptyTargetsNeverHits(t *testing.T) {
	f := &fakeMultica{}
	code, errs, log := routeWake(t, f, routePolicy(ActionDeny), strongAgent, statusWake("create")...)
	if code != 0 || len(f.streamed) != 1 || errs != "" || hits(log) != 0 {
		t.Errorf("exit %d streamed %v errs %q log %q", code, f.streamed, errs, log)
	}
}

func TestRoutePassStillRunsTheMemberWaitCheck(t *testing.T) {
	f := &fakeMultica{decisions: []fakeDecision{{"answered", "2026-11-12T06:09:49Z", cheese}}}
	args := memberWait("create", "CHE-5188", cheese)
	args = append(args, "--agent-id", cheapAgent)
	code, _, log := routeWake(t, f, routePolicy(ActionDeny, cheapAgent), strongAgent, args...)
	if code != 0 || len(f.streamed) != 1 || f.lists != 1 || hits(log) != 1 || !strings.Contains(log, "wait on a member") {
		t.Errorf("exit %d streamed %v lists %d log %q", code, f.streamed, f.lists, log)
	}
}

func TestRouteMemberWaitStaysQuietWhenRouteHits(t *testing.T) {
	// A route hit is the call's one decision; the member-wait lookup is skipped.
	f := &fakeMultica{}
	_, _, log := routeWake(t, f, routePolicy(ActionShadow, cheapAgent), strongAgent, memberWait("create", "CHE-5188", cheese)...)
	if hits(log) != 1 || f.lists != 0 {
		t.Errorf("lists %d log %q", f.lists, log)
	}
}

func TestParsePolicyTargets(t *testing.T) {
	plugin := func(builtin, targets string) []byte {
		return []byte(`{"version":1,"plugins":[{"name":"p","match":{"tool":"multica","subcommand":["issue","wakeup","create"]},` +
			`"action":"shadow","builtin":"` + builtin + `","targets":` + targets + `}]}`)
	}
	if _, err := ParsePolicy(plugin("wakeup-route", `["a","b"]`)); err != nil {
		t.Errorf("valid targets: %v", err)
	}
	for name, raw := range map[string][]byte{
		"other builtin": plugin("multica-wakeup", `["a"]`),
		"duplicate":     plugin("wakeup-route", `["a","a"]`),
		"empty entry":   plugin("wakeup-route", `["a",""]`),
		"blank entry":   plugin("wakeup-route", `["  "]`),
	} {
		if _, err := ParsePolicy(raw); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestPolicyRoutesWakeups(t *testing.T) {
	load := func(s string) *Policy {
		t.Helper()
		p, err := ParsePolicy([]byte(s))
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	route := func(extra string) string {
		return `{"version":1,"plugins":[{"name":"r","match":{"tool":"multica","subcommand":["issue","wakeup","create"]},"action":"deny","builtin":"wakeup-route"` + extra + `}]}`
	}
	if load(route(`,"targets":["a"]`)).RoutesWakeups() != true {
		t.Error("targets set: want true")
	}
	if load(route(``)).RoutesWakeups() {
		t.Error("no targets: want false")
	}
	if DefaultPolicy().RoutesWakeups() {
		t.Error("default policy: want false")
	}
	if (*Policy)(nil).RoutesWakeups() {
		t.Error("nil policy: want false")
	}
}
