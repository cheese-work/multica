package service

import (
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
)

// CHE-12167: finish-first claim order. With settings.finish_first.enabled a
// runtime claims, in this order: urgent / starved / human chat, then warm
// continuations (same agent, session finished inside the cache TTL), then
// started issues, then fresh work. Off by default.

const finishFirstOn = `{"finish_first": {"enabled": true}}`

type ffFixture struct{ *wipFixture }

func newFFFixture(t *testing.T, settings string) *ffFixture {
	return &ffFixture{newWIPFixture(t, settings)}
}

// queued queues a run on an issue of the given status, created `age` ago.
func (f *ffFixture) queued(t *testing.T, title, status string, prio int, age string) (issueID, taskID string) {
	t.Helper()
	issueID = f.issue(t, title, status)
	taskID = f.fx.Task(t, util.UUIDToString(f.agentID), testutil.Cols{
		"runtime_id": util.UUIDToString(f.runtimeID), "issue_id": issueID, "status": "queued", "priority": prio,
		"created_at": testutil.Raw("now() - interval '" + age + "'"),
	})
	return issueID, taskID
}

// finished records an earlier completed run with a session on the issue.
func (f *ffFixture) finished(t *testing.T, issueID, ago string) {
	t.Helper()
	f.fx.Task(t, util.UUIDToString(f.agentID), testutil.Cols{
		"runtime_id": util.UUIDToString(f.runtimeID), "issue_id": issueID, "status": "completed",
		"session_id":          "sess-" + issueID,
		"first_dispatched_at": testutil.Raw("now() - interval '" + ago + "'"),
		"started_at":          testutil.Raw("now() - interval '" + ago + "'"),
		"completed_at":        testutil.Raw("now() - interval '" + ago + "'"),
	})
}

func TestFinishFirstOffKeepsPriorityOrder(t *testing.T) {
	for _, settings := range []string{`{}`, `{"finish_first": {"enabled": false}}`} {
		f := newFFFixture(t, settings)
		warmIssue, _ := f.queued(t, "warm", "in_progress", 1, "1 minute")
		f.finished(t, warmIssue, "5 minutes")
		_, fresh := f.queued(t, "fresh high", "todo", 3, "1 minute")
		if got := f.claim(t); got != fresh {
			t.Fatalf("settings %s: claimed %q, want the higher-priority fresh run %s", settings, got, fresh)
		}
	}
}

func TestFinishFirstClaimsWarmContinuationBeforeFreshTodo(t *testing.T) {
	f := newFFFixture(t, finishFirstOn)
	_, fresh := f.queued(t, "fresh high", "todo", 3, "20 minutes")
	warmIssue, warm := f.queued(t, "warm", "in_progress", 1, "1 minute")
	f.finished(t, warmIssue, "10 minutes")
	if got := f.claim(t); got != warm {
		t.Fatalf("claimed %q, want the warm continuation %s ahead of fresh %s", got, warm, fresh)
	}
	if got := f.claim(t); got != fresh {
		t.Fatalf("claimed %q, want the fresh run %s second", got, fresh)
	}
}

func TestFinishFirstWarmBeatsStartedBeatsFresh(t *testing.T) {
	f := newFFFixture(t, finishFirstOn)
	_, fresh := f.queued(t, "fresh", "todo", 2, "30 minutes")
	_, started := f.queued(t, "started, session cold", "in_progress", 2, "20 minutes")
	warmIssue, warm := f.queued(t, "warm", "agent_review", 2, "1 minute")
	f.finished(t, warmIssue, "3 minutes")
	for _, want := range []string{warm, started, fresh} {
		if got := f.claim(t); got != want {
			t.Fatalf("claimed %q, want %s", got, want)
		}
	}
}

func TestFinishFirstExpiredSessionIsNotWarm(t *testing.T) {
	f := newFFFixture(t, finishFirstOn)
	oldIssue, old := f.queued(t, "older todo, session expired", "todo", 2, "40 minutes")
	f.finished(t, oldIssue, "90 minutes")
	_, fresh := f.queued(t, "newer todo", "todo", 2, "1 minute")
	if got := f.claim(t); got != old {
		t.Fatalf("claimed %q, want FIFO %s: a 90 minute old session is past the 55 minute TTL (fresh %s)", got, old, fresh)
	}
}

func TestFinishFirstCacheTTLIsConfigurable(t *testing.T) {
	f := newFFFixture(t, `{"finish_first": {"enabled": true, "cache_ttl_minutes": 120}}`)
	_, fresh := f.queued(t, "fresh high", "todo", 3, "20 minutes")
	warmIssue, warm := f.queued(t, "warm at 90 minutes", "todo", 1, "1 minute")
	f.finished(t, warmIssue, "90 minutes")
	if got := f.claim(t); got != warm {
		t.Fatalf("claimed %q, want %s warm inside the 120 minute TTL (fresh %s)", got, warm, fresh)
	}
}

func TestFinishFirstSessionOfAnotherAgentIsNotWarm(t *testing.T) {
	f := newFFFixture(t, finishFirstOn)
	other := f.fx.Agent(t, "finish-first-other", util.UUIDToString(f.runtimeID), testutil.Cols{"max_concurrent_tasks": 10})
	issue, task := f.queued(t, "todo", "todo", 1, "1 minute")
	f.fx.Task(t, other, testutil.Cols{
		"runtime_id": util.UUIDToString(f.runtimeID), "issue_id": issue, "status": "completed",
		"session_id": "sess-other", "completed_at": testutil.Raw("now() - interval '2 minutes'"),
	})
	_, fresh := f.queued(t, "fresh high", "todo", 3, "5 minutes")
	if got := f.claim(t); got != fresh {
		t.Fatalf("claimed %q, want %s: another agent's session is not this agent's cache (task %s)", got, fresh, task)
	}
}

func TestFinishFirstUrgentBeatsWarm(t *testing.T) {
	f := newFFFixture(t, finishFirstOn)
	warmIssue, warm := f.queued(t, "warm", "in_progress", 2, "5 minutes")
	f.finished(t, warmIssue, "5 minutes")
	_, urgent := f.queued(t, "fresh urgent", "todo", 4, "1 minute")
	if got := f.claim(t); got != urgent {
		t.Fatalf("claimed %q, want the urgent run %s ahead of warm %s", got, urgent, warm)
	}
}

func TestFinishFirstStarvedFreshRunBeatsWarm(t *testing.T) {
	f := newFFFixture(t, finishFirstOn)
	warmIssue, warm := f.queued(t, "warm", "in_progress", 2, "5 minutes")
	f.finished(t, warmIssue, "5 minutes")
	_, starved := f.queued(t, "starved todo", "todo", 0, "3 hours")
	if got := f.claim(t); got != starved {
		t.Fatalf("claimed %q, want the 3 hour old run %s past max_wait ahead of warm %s", got, starved, warm)
	}
}

func TestFinishFirstMaxWaitIsConfigurable(t *testing.T) {
	f := newFFFixture(t, `{"finish_first": {"enabled": true, "max_wait_minutes": 10}}`)
	warmIssue, warm := f.queued(t, "warm", "in_progress", 2, "1 minute")
	f.finished(t, warmIssue, "5 minutes")
	_, waited := f.queued(t, "waited 15 minutes", "todo", 0, "15 minutes")
	if got := f.claim(t); got != waited {
		t.Fatalf("claimed %q, want %s past the 10 minute max wait (warm %s)", got, waited, warm)
	}
}

func TestFinishFirstInvalidSettingsFallBackToDefaults(t *testing.T) {
	f := newFFFixture(t, `{"finish_first": {"enabled": true, "cache_ttl_minutes": "soon", "max_wait_minutes": -5}}`)
	warmIssue, warm := f.queued(t, "warm", "in_progress", 1, "1 minute")
	f.finished(t, warmIssue, "10 minutes")
	_, fresh := f.queued(t, "fresh high", "todo", 3, "5 minutes")
	if got := f.claim(t); got != warm {
		t.Fatalf("claimed %q, want %s: bad values must fall back to the 55 minute TTL (fresh %s)", got, warm, fresh)
	}
}

func TestFinishFirstOrdersAcrossAgentsOnOneRuntime(t *testing.T) {
	f := newFFFixture(t, finishFirstOn)
	other := f.fx.Agent(t, "finish-first-warm-agent", util.UUIDToString(f.runtimeID), testutil.Cols{"max_concurrent_tasks": 10})
	_, fresh := f.queued(t, "fresh high", "todo", 3, "20 minutes")
	issue := f.issue(t, "warm of other agent", "in_progress")
	warm := f.fx.Task(t, other, testutil.Cols{
		"runtime_id": util.UUIDToString(f.runtimeID), "issue_id": issue, "status": "queued", "priority": 1,
	})
	f.fx.Task(t, other, testutil.Cols{
		"runtime_id": util.UUIDToString(f.runtimeID), "issue_id": issue, "status": "completed",
		"session_id": "sess-1", "completed_at": testutil.Raw("now() - interval '5 minutes'"),
	})
	if got := f.claim(t); got != warm {
		t.Fatalf("claimed %q, want the warm run %s of the other agent ahead of fresh %s", got, warm, fresh)
	}
}

func TestFinishFirstHumanChatIsNeverDelayed(t *testing.T) {
	f := newFFFixture(t, finishFirstOn)
	warmIssue, warm := f.queued(t, "warm", "in_progress", 2, "5 minutes")
	f.finished(t, warmIssue, "5 minutes")
	chat := f.fx.Task(t, util.UUIDToString(f.agentID), testutil.Cols{
		"runtime_id": util.UUIDToString(f.runtimeID), "status": "queued", "priority": 0,
		"originator_source": "direct_human",
	})
	if got := f.claim(t); got != chat {
		t.Fatalf("claimed %q, want the human-originated run %s ahead of warm %s", got, chat, warm)
	}
}

// The cap (CHE-12943) holds only runs of unstarted issues. Finish-first orders
// what the cap lets through: with both on, a warm continuation of started work
// is claimed at a full cap, ahead of a fresh run that stays held.
func TestFinishFirstWithCapClaimsStartedWorkAndHoldsFresh(t *testing.T) {
	f := newFFFixture(t, `{"wip_cap": {"limit": 1}, "finish_first": {"enabled": true}}`)
	warmIssue, warm := f.queued(t, "warm", "in_progress", 1, "1 minute")
	f.finished(t, warmIssue, "5 minutes")
	_, fresh := f.queued(t, "fresh high", "todo", 3, "5 minutes")
	if got := f.claim(t); got != warm {
		t.Fatalf("claimed %q, want the warm continuation %s at the cap", got, warm)
	}
	if got := f.claim(t); got != "" {
		t.Fatalf("claimed %q at the cap, want fresh run %s held", got, fresh)
	}
	if f.holdMarker(t, fresh) == nil {
		t.Fatal("fresh run has no wip_hold marker")
	}
}

// A blocked issue is in the started WIP category but is not closer to done: it
// waits on something else, so its run stays in the fresh tier.
func TestFinishFirstBlockedIssueIsNotStartedTier(t *testing.T) {
	f := newFFFixture(t, finishFirstOn)
	_, blocked := f.queued(t, "blocked", "blocked", 2, "1 minute")
	_, fresh := f.queued(t, "fresh older", "todo", 2, "10 minutes")
	if got := f.claim(t); got != fresh {
		t.Fatalf("claimed %q, want FIFO fresh %s: a blocked run is not started tier (blocked %s)", got, fresh, blocked)
	}
}
