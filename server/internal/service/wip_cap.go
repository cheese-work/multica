package service

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// WIP cap (CHE-12093). workspace.settings.wip_cap bounds the issues that hold
// an execution slot, so agents finish started work before they start more:
//
//	{"wip_cap": {"limit": 8, "exclude_coordinators": true, "urgent_bypass": true}}
//
// limit 0 or an absent key is off, the default. exclude_coordinators and
// urgent_bypass default to true.
//
// Admission happens at claim time and only on the todo path: a queued run of a
// todo issue is not claimable while the workspace is at its limit. The hold is
// stamped on the run as context.wip_hold; it is released when an issue leaves
// in_progress (ReleaseWIPHeld).

const (
	wipHoldKey          = "wip_hold"
	wipHoldReasonCap    = "wip_cap"
	activityWIPBypass   = "wip_cap_bypass"
	urgentTaskPriority  = 4
	wipCapSettingsField = "wip_cap"
)

// WIPCap is the parsed workspace setting.
type WIPCap struct {
	Limit               int
	ExcludeCoordinators bool
	UrgentBypass        bool
}

// WIPCapFromSettings reads settings.wip_cap. Unreadable or negative is off.
func WIPCapFromSettings(settings []byte) WIPCap {
	cap := WIPCap{ExcludeCoordinators: true, UrgentBypass: true}
	var raw map[string]json.RawMessage
	if len(settings) == 0 || json.Unmarshal(settings, &raw) != nil {
		return cap
	}
	var in struct {
		Limit               int   `json:"limit"`
		ExcludeCoordinators *bool `json:"exclude_coordinators"`
		UrgentBypass        *bool `json:"urgent_bypass"`
	}
	if json.Unmarshal(raw[wipCapSettingsField], &in) != nil || in.Limit < 0 {
		return cap
	}
	cap.Limit = in.Limit
	if in.ExcludeCoordinators != nil {
		cap.ExcludeCoordinators = *in.ExcludeCoordinators
	}
	if in.UrgentBypass != nil {
		cap.UrgentBypass = *in.UrgentBypass
	}
	return cap
}

func (c WIPCap) enabled() bool { return c.Limit > 0 }

// wipAdmission is the state of one claim attempt under the cap.
type wipAdmission struct {
	cap      WIPCap
	inFlight int64
}

// blocked reports whether todo-path runs are not claimable now.
func (a wipAdmission) blocked() bool { return a.cap.enabled() && a.inFlight >= int64(a.cap.Limit) }

// wipAdmissionFor locks the workspace's cap and counts its slots. It returns a
// zero value (cap off) when the workspace has no cap. The lock is held to the
// end of the transaction, so concurrent claims admit one run per free slot.
func wipAdmissionFor(ctx context.Context, q *db.Queries, workspaceID pgtype.UUID) (wipAdmission, error) {
	ws, err := q.GetWorkspace(ctx, workspaceID)
	if err != nil {
		return wipAdmission{}, fmt.Errorf("load workspace for wip cap: %w", err)
	}
	cap := WIPCapFromSettings(ws.Settings)
	if !cap.enabled() {
		return wipAdmission{}, nil
	}
	if err := q.LockWorkspaceWIPCap(ctx, workspaceID); err != nil {
		return wipAdmission{}, fmt.Errorf("lock wip cap: %w", err)
	}
	n, err := q.CountWIPInFlight(ctx, db.CountWIPInFlightParams{WorkspaceID: workspaceID, ExcludeCoordinators: cap.ExcludeCoordinators})
	if err != nil {
		return wipAdmission{}, fmt.Errorf("count wip in flight: %w", err)
	}
	return wipAdmission{cap: cap, inFlight: n}, nil
}

// wipAfterClaim runs in the claim transaction after ClaimAgentTask. It stamps
// the hold on the agent's runs the cap is holding, and on a claimed run it
// clears a stale hold and audits an urgent bypass.
func wipAfterClaim(ctx context.Context, q *db.Queries, adm wipAdmission, agent db.Agent, runtimeID pgtype.UUID, claimed *db.AgentTaskQueue) error {
	if !adm.blocked() {
		if claimed != nil && strings.Contains(string(claimed.Context), `"`+wipHoldKey+`"`) {
			return q.ClearWIPHold(ctx, claimed.ID)
		}
		return nil
	}
	if err := q.MarkWIPHeldTasks(ctx, db.MarkWIPHeldTasksParams{
		WipLimit: int32(adm.cap.Limit), InFlight: adm.inFlight,
		AgentID: agent.ID, RuntimeID: runtimeID, UrgentBypass: adm.cap.UrgentBypass,
	}); err != nil {
		return fmt.Errorf("mark wip held tasks: %w", err)
	}
	if claimed == nil || !claimed.IssueID.Valid {
		return nil
	}
	issue, err := q.GetIssue(ctx, claimed.IssueID)
	if err != nil {
		return err
	}
	// Only entry runs are gated; a continuation of started work is not a bypass.
	gated, err := q.WIPGatedIssue(ctx, db.WIPGatedIssueParams{IssueID: claimed.IssueID, ExceptTaskID: claimed.ID})
	if err != nil {
		return fmt.Errorf("check wip gate: %w", err)
	}
	if !gated {
		return nil
	}
	// An entry run claimed at the limit is audited when it is urgent or unblocks
	// open work; the claim SQL admits only those two.
	reason := "urgent"
	if claimed.Priority < urgentTaskPriority {
		unblocks, err := q.IssueUnblocksOpenWork(ctx, claimed.IssueID)
		if err != nil {
			return fmt.Errorf("check wip unblock: %w", err)
		}
		if !unblocks {
			return nil
		}
		reason = "unblocks_open_work"
	}
	details, _ := json.Marshal(map[string]any{
		"reason": reason, "limit": adm.cap.Limit, "in_flight": adm.inFlight,
		"task_id": util.UUIDToString(claimed.ID), "agent_id": util.UUIDToString(agent.ID),
	})
	if _, err := q.CreateActivity(ctx, db.CreateActivityParams{
		WorkspaceID: issue.WorkspaceID, IssueID: issue.ID, ActorType: pgtype.Text{String: "system", Valid: true},
		Action: activityWIPBypass, Details: details,
	}); err != nil {
		return fmt.Errorf("audit wip bypass: %w", err)
	}
	slog.Info("wip cap urgent bypass", "issue_id", util.UUIDToString(issue.ID), "limit", adm.cap.Limit, "in_flight", adm.inFlight)
	return nil
}

// ReleaseWIPHeld frees held todo runs after an issue left in_progress: up to
// the number of free slots, highest priority first, then oldest. It clears
// their hold and wakes their runtimes; the claim itself stays the admission
// point. It returns the runs it released.
func (s *TaskService) ReleaseWIPHeld(ctx context.Context, workspaceID pgtype.UUID) ([]db.AgentTaskQueue, error) {
	var released []db.AgentTaskQueue
	err := s.runInTx(ctx, func(q *db.Queries) error {
		released = nil
		ws, err := q.GetWorkspace(ctx, workspaceID)
		if err != nil {
			return err
		}
		cap := WIPCapFromSettings(ws.Settings)
		if err := q.LockWorkspaceWIPCap(ctx, workspaceID); err != nil {
			return err
		}
		free := int32(1 << 30) // cap off: nothing is held back any more
		if cap.enabled() {
			n, err := q.CountWIPInFlight(ctx, db.CountWIPInFlightParams{WorkspaceID: workspaceID, ExcludeCoordinators: cap.ExcludeCoordinators})
			if err != nil {
				return err
			}
			if free = int32(int64(cap.Limit) - n); free <= 0 {
				return nil
			}
		}
		released, err = q.ReleaseWIPHeldTasks(ctx, db.ReleaseWIPHeldTasksParams{WorkspaceID: workspaceID, MaxRelease: free})
		return err
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(released, func(a, b db.AgentTaskQueue) int {
		if a.Priority != b.Priority {
			return int(b.Priority - a.Priority)
		}
		if c := a.CreatedAt.Time.Compare(b.CreatedAt.Time); c != 0 {
			return c
		}
		return strings.Compare(util.UUIDToString(a.ID), util.UUIDToString(b.ID))
	})
	for _, t := range released {
		s.notifyTaskAvailable(t)
	}
	return released, nil
}
