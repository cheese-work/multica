package intakehold

import (
	"context"
	"testing"
	"time"
)

func TestWarningScopeDoesNotBypassBlock(t *testing.T) {
	now := time.Now()
	entry := &Entry{Mode: ModeWarn, StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour)}
	loaded := Loaded{Issue: Issue{ID: "issue", Status: "backlog", CreatedAt: now}, Entry: entry, Now: now}
	ctx := WithWarningScope(context.Background())
	if err := EnforceContext(ctx, loaded, "first", "agent", "a"); err != nil {
		t.Fatal(err)
	}
	entry.Mode = ModeBlock
	if err := EnforceContext(ctx, loaded, "second", "agent", "a"); err == nil {
		t.Fatal("a subsequent block-mode check must refuse")
	}
}
