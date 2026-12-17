package capability

import (
	"testing"

	"github.com/multica-ai/multica/server/pkg/taskfailure"
)

func TestOldDaemonTable(t *testing.T) {
	row, ok := OldDaemonBehavior(ProviderClaude)
	if !ok || row != (OldDaemonRow{Subagents: KnownOn, Teams: Unknown}) {
		t.Errorf("claude = %+v ok=%v", row, ok)
	}
	row, ok = OldDaemonBehavior(ProviderCodex)
	if !ok || row != (OldDaemonRow{Subagents: Unknown, Teams: NotApplicable}) {
		t.Errorf("codex = %+v ok=%v", row, ok)
	}
	if _, ok := OldDaemonBehavior(ProviderAntigravity); ok {
		t.Error("antigravity has no old-daemon row")
	}
}

func TestOldDaemonRefusal(t *testing.T) {
	stamp := func(v Value) Stamp { return Stamp{Subagents: Subagents{Value: v}, Teams: ValueOff} }
	// Claude, any stamp: refuse. Codex on or off: refuse.
	for _, p := range []Provider{ProviderClaude, ProviderCodex} {
		for _, v := range []Value{ValueOn, ValueOff} {
			if !OldDaemonRefusal(p, stamp(v)) {
				t.Errorf("%s %s: want refusal", p, v)
			}
		}
	}
	// A provider without a stamp field is never refused.
	for _, p := range []Provider{ProviderAntigravity, "hermes"} {
		if OldDaemonRefusal(p, stamp(ValueInherit)) {
			t.Errorf("%s inherit: want no refusal", p)
		}
	}
}

func TestOldDaemonMessage(t *testing.T) {
	want := "This run needs a capability policy that the daemon that claimed it cannot enforce. Update the daemon."
	if OldDaemonMessage != want {
		t.Errorf("message = %q", OldDaemonMessage)
	}
	if OldDaemonFailureReason != taskfailure.ReasonEnvironmentPrepareFailed {
		t.Errorf("reason = %q", OldDaemonFailureReason)
	}
}
