package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

const (
	// ActivityRuntimeRecoveryWake is the timeline action written when a runtime
	// recovery wakes (or declines to wake) a blocked issue.
	ActivityRuntimeRecoveryWake = wakeupActivityRuntimeRecovery

	// RuntimeRecoveryMinOutage is the shortest offline window that counts as
	// an outage worth a recovery wake.
	RuntimeRecoveryMinOutage = 2 * time.Minute
	// RuntimeRecoveryMaxFanout bounds the issues one recovery event may wake.
	RuntimeRecoveryMaxFanout = 25

	RuntimeRecoveryBrokerReady = "broker_ready"
	RuntimeRecoveryCLIUpgrade  = "cli_commit"
	RuntimeRecoveryOnline      = "online"
)

// RuntimeRecoveryBaseline is a runtime row as it stood before a registration
// rewrote it.
type RuntimeRecoveryBaseline struct {
	Status     string
	LastSeenAt time.Time
	Metadata   []byte
}

// RuntimeRecoveryTransition names the recovery a registration completed, if
// any. The key is stable for one transition and differs between transitions,
// so it is the dedup identity together with the issue and the runtime. A
// missing baseline (first registration) or a runtime that is not online yields
// nothing.
func RuntimeRecoveryTransition(prev *RuntimeRecoveryBaseline, newStatus string, newMetadata []byte, now time.Time) (kind, key string, ok bool) {
	if prev == nil || newStatus != "online" {
		return "", "", false
	}
	oldMeta, newMeta := parseRuntimeRecoveryMetadata(prev.Metadata), parseRuntimeRecoveryMetadata(newMetadata)
	stamp := strconv.FormatInt(prev.LastSeenAt.UnixNano(), 10)
	switch oldMeta.Broker {
	case "missing", "error", "down":
		if newMeta.Broker == "ready" {
			return RuntimeRecoveryBrokerReady, RuntimeRecoveryBrokerReady + ":" + stamp, true
		}
	}
	if oldMeta.CLICommit != "" && newMeta.CLICommit != "" && oldMeta.CLICommit != newMeta.CLICommit {
		return RuntimeRecoveryCLIUpgrade, RuntimeRecoveryCLIUpgrade + ":" + newMeta.CLICommit, true
	}
	if prev.Status == "offline" {
		return RuntimeRecoveryOfflineKey(prev.LastSeenAt, true, now)
	}
	return "", "", false
}

// RuntimeRecoveryOfflineKey reports an offline → online recovery after an
// outage of at least RuntimeRecoveryMinOutage, keyed by the last beat before it.
func RuntimeRecoveryOfflineKey(lastSeen time.Time, valid bool, now time.Time) (kind, key string, ok bool) {
	if !valid || now.Sub(lastSeen) < RuntimeRecoveryMinOutage {
		return "", "", false
	}
	return RuntimeRecoveryOnline, RuntimeRecoveryOnline + ":" + strconv.FormatInt(lastSeen.UnixNano(), 10), true
}

type runtimeRecoveryMetadata struct {
	CLICommit string
	Broker    string
}

func parseRuntimeRecoveryMetadata(raw []byte) runtimeRecoveryMetadata {
	var m struct {
		CLICommit     string `json:"cli_commit"`
		DaemonSandbox struct {
			Broker string `json:"broker"`
		} `json:"daemon_sandbox"`
	}
	if json.Unmarshal(raw, &m) != nil {
		return runtimeRecoveryMetadata{}
	}
	return runtimeRecoveryMetadata{CLICommit: m.CLICommit, Broker: m.DaemonSandbox.Broker}
}

// WakeBlockedIssuesForRuntime enqueues one bounded recovery run for each
// eligible blocked issue stranded on a runtime that just recovered. Held,
// parked, decision-waiting, dependency-blocked and running issues are never
// selected, and the enqueue guards (loop breaker, run budget, paused project)
// still apply. Each (issue, runtime, key) wakes at most once. It returns the
// number of runs enqueued. An issue whose first description line starts with
// stopPrefix is held and never woken.
func (s *TaskService) WakeBlockedIssuesForRuntime(ctx context.Context, workspaceID, runtimeID pgtype.UUID, kind, key, stopPrefix string) (int, error) {
	ids, err := s.Queries.ListRuntimeRecoveryWakeCandidates(ctx, db.ListRuntimeRecoveryWakeCandidatesParams{
		WorkspaceID: workspaceID, RuntimeID: runtimeID, TransitionKey: key,
		StopPrefix: stopPrefix + "%", PageLimit: RuntimeRecoveryMaxFanout,
	})
	if err != nil {
		return 0, fmt.Errorf("list runtime recovery candidates: %w", err)
	}
	woken := 0
	for _, id := range ids {
		claim, err := s.Queries.ClaimRuntimeRecoveryWake(ctx, db.ClaimRuntimeRecoveryWakeParams{
			WorkspaceID: workspaceID, RuntimeID: runtimeID, IssueID: id, TransitionKey: key,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return woken, fmt.Errorf("claim runtime recovery wake: %w", err)
		}
		issue, err := s.Queries.GetIssue(ctx, id)
		if err != nil {
			slog.Warn("runtime recovery wake: load issue failed", "issue_id", util.UUIDToString(id), "error", err)
			continue
		}
		task, err := s.EnqueueTaskForIssue(ctx, issue)
		if err != nil {
			slog.Info("runtime recovery wake refused", "issue_id", util.UUIDToString(id), "error", err)
			s.recordRuntimeRecoveryWake(ctx, issue, runtimeID, kind, pgtype.UUID{}, err.Error())
			continue
		}
		if err := s.Queries.SetRuntimeRecoveryWakeTask(ctx, db.SetRuntimeRecoveryWakeTaskParams{ID: claim, TaskID: task.ID}); err != nil {
			slog.Warn("runtime recovery wake: task link failed", "issue_id", util.UUIDToString(id), "error", err)
		}
		s.recordRuntimeRecoveryWake(ctx, issue, runtimeID, kind, task.ID, "")
		woken++
	}
	return woken, nil
}

func (s *TaskService) recordRuntimeRecoveryWake(ctx context.Context, issue db.Issue, runtimeID pgtype.UUID, kind string, taskID pgtype.UUID, refusal string) {
	d := map[string]any{"runtime_id": util.UUIDToString(runtimeID), "transition": kind, "outcome": "woke"}
	if taskID.Valid {
		d["task_id"] = util.UUIDToString(taskID)
	}
	if refusal != "" {
		d["outcome"], d["reason"] = "skipped", refusal
	}
	s.recordSystemWakeActivity(ctx, issue, ActivityRuntimeRecoveryWake, d)
}

// recordSystemWakeActivity writes a system timeline entry for a wake and
// publishes it live.
func (s *TaskService) recordSystemWakeActivity(ctx context.Context, issue db.Issue, action string, d map[string]any) {
	details, _ := json.Marshal(d)
	row, err := s.Queries.CreateActivity(ctx, db.CreateActivityParams{
		ID: dbid.NewV7(), WorkspaceID: issue.WorkspaceID, IssueID: issue.ID,
		ActorType: pgtype.Text{String: "system", Valid: true}, Action: action, Details: details,
	})
	if err != nil {
		slog.Warn("system wake timeline entry failed", "action", action, "issue_id", util.UUIDToString(issue.ID), "error", err)
		return
	}
	if s.Bus != nil {
		s.Bus.Publish(events.Event{Type: protocol.EventActivityCreated, WorkspaceID: util.UUIDToString(issue.WorkspaceID), ActorType: "system", Payload: map[string]any{
			"issue_id": util.UUIDToString(issue.ID),
			"entry":    map[string]any{"type": "activity", "id": util.UUIDToString(row.ID), "actor_type": "system", "action": row.Action, "details": json.RawMessage(details), "created_at": row.CreatedAt.Time.UTC().Format("2006-01-02T15:04:05.999999999Z07:00")},
		}})
	}
}
