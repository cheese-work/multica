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

// WIP cap (CHE-12093). Two caps bound the issues that hold an execution slot,
// so agents finish started work before they start more:
//
//	workspace.settings.wip_cap  {"wip_cap": {"limit": 8, "exclude_coordinators": true, "urgent_bypass": true}}
//	project.wip_limit           integer, per project
//
// limit 0 or an absent key is off, the default. exclude_coordinators and
// urgent_bypass default to true. A todo run is held when its workspace cap OR
// its project cap is full: both must admit it.
//
// Admission happens at claim time (ClaimAgentTask) and only on the todo path.
// Held runs are ordered: a todo run is not admitted ahead of an earlier held run
// of the workspace whose project still has room, so the freed slot goes to the
// highest priority, then oldest, held run whichever runtime polls first. A
// hold older than wipFIFOWindow stops ordering other runs.
//
// The hold is stamped on the run as context.wip_hold and cleared when the run
// is claimed. ReleaseWIPHeld wakes the runtimes of held runs when an issue
// leaves in_progress; it is a latency hook, not the admission point.

const (
	wipHoldKey          = "wip_hold"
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

// wipAdmission is the state of one claim attempt under the caps.
type wipAdmission struct {
	cap      WIPCap
	inFlight int64
	// blockedProjects are the projects at their cap; their todo runs are held.
	blockedProjects []pgtype.UUID
	// gated is true when any cap is on; the claim SQL then applies admission.
	gated bool
}

// blocked reports whether the workspace cap holds todo-path runs now.
func (a wipAdmission) blocked() bool { return a.cap.enabled() && a.inFlight >= int64(a.cap.Limit) }

// anyBlocked reports whether a workspace or project cap is full now.
func (a wipAdmission) anyBlocked() bool { return a.blocked() || len(a.blockedProjects) > 0 }

// projectBlocked reports whether a project's cap is full now.
func (a wipAdmission) projectBlocked(projectID pgtype.UUID) bool {
	return projectID.Valid && slices.ContainsFunc(a.blockedProjects, func(p pgtype.UUID) bool {
		return p.Bytes == projectID.Bytes
	})
}

// wipAdmissionFor locks the workspace and counts the slots of every cap. With
// no cap on, it returns a zero value and takes no lock. The lock is held to the
// end of the transaction, so concurrent claims admit one run per free slot.
func wipAdmissionFor(ctx context.Context, q *db.Queries, workspaceID pgtype.UUID) (wipAdmission, error) {
	ws, err := q.GetWorkspace(ctx, workspaceID)
	if err != nil {
		return wipAdmission{}, fmt.Errorf("load workspace for wip cap: %w", err)
	}
	cap := WIPCapFromSettings(ws.Settings)
	projects, err := q.ListWIPCappedProjects(ctx, workspaceID)
	if err != nil {
		return wipAdmission{}, fmt.Errorf("list wip capped projects: %w", err)
	}
	if !cap.enabled() && len(projects) == 0 {
		return wipAdmission{cap: cap}, nil
	}
	if err := q.LockWorkspaceWIPCap(ctx, workspaceID); err != nil {
		return wipAdmission{}, fmt.Errorf("lock wip cap: %w", err)
	}
	adm := wipAdmission{cap: cap, gated: true}
	if cap.enabled() {
		adm.inFlight, err = countWIPInFlight(ctx, q, workspaceID, pgtype.UUID{}, cap)
		if err != nil {
			return wipAdmission{}, err
		}
	}
	for _, p := range projects {
		n, err := countWIPInFlight(ctx, q, workspaceID, p.ID, cap)
		if err != nil {
			return wipAdmission{}, err
		}
		if n >= int64(p.WipLimit) {
			adm.blockedProjects = append(adm.blockedProjects, p.ID)
		}
	}
	return adm, nil
}

func countWIPInFlight(ctx context.Context, q *db.Queries, workspaceID, projectID pgtype.UUID, cap WIPCap) (int64, error) {
	n, err := q.CountWIPInFlight(ctx, db.CountWIPInFlightParams{
		WorkspaceID: workspaceID, ProjectID: projectID, ExcludeCoordinators: cap.ExcludeCoordinators,
	})
	if err != nil {
		return 0, fmt.Errorf("count wip in flight: %w", err)
	}
	return n, nil
}

// wipAfterClaim runs in the claim transaction after ClaimAgentTask. It stamps
// the hold on the agent's runs that a full cap is holding, clears the hold of
// the claimed run, and audits a claimed todo run that passed a full cap.
func wipAfterClaim(ctx context.Context, q *db.Queries, adm wipAdmission, agent db.Agent, runtimeID pgtype.UUID, claimed *db.AgentTaskQueue) error {
	if claimed != nil && strings.Contains(string(claimed.Context), `"`+wipHoldKey+`"`) {
		if err := q.ClearWIPHold(ctx, claimed.ID); err != nil {
			return err
		}
	}
	if !adm.anyBlocked() {
		return nil
	}
	if err := q.MarkWIPHeldTasks(ctx, db.MarkWIPHeldTasksParams{
		WorkspaceBlocked: adm.blocked(), WipLimit: int32(adm.cap.Limit), InFlight: adm.inFlight,
		AgentID: agent.ID, RuntimeID: runtimeID, UrgentBypass: adm.cap.UrgentBypass,
		BlockedProjectIds: adm.blockedProjects,
	}); err != nil {
		return fmt.Errorf("mark wip held tasks: %w", err)
	}
	if claimed == nil || !claimed.IssueID.Valid {
		return nil
	}
	issue, err := q.GetIssue(ctx, claimed.IssueID)
	if err != nil || issue.Status != "todo" {
		return err
	}
	if !adm.blocked() && !adm.projectBlocked(issue.ProjectID) {
		return nil
	}
	// A todo run claimed past a full cap is audited when it is urgent or unblocks
	// open work; the claim SQL admits only those.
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

// ReleaseWIPHeld wakes the runtimes of the workspace's held todo runs after an
// issue left in_progress, so they poll and the claim admits them in order. It
// does not clear holds or pick runs: admission is decided by the claim SQL.
// It returns the held runs it woke, in admission order.
func (s *TaskService) ReleaseWIPHeld(ctx context.Context, workspaceID pgtype.UUID) ([]db.AgentTaskQueue, error) {
	held, err := s.Queries.ListWIPHeldTasks(ctx, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("list wip held tasks: %w", err)
	}
	for _, t := range held {
		s.notifyTaskAvailable(t)
	}
	return held, nil
}
