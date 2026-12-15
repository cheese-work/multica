package service

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/issuestatus"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// WIP cap (CHE-12093, per owner since CHE-12943). The cap bounds the issues an
// owner has started, so agents finish started work before they start more:
//
//	workspace.settings.wip_cap  {"wip_cap": {"limit": 3, "exclude_coordinators": true, "urgent_bypass": true}}
//	project.wip_limit           integer, per project, an optional ceiling over all owners
//
// limit is the per-owner limit L. 0 or an absent key is off, the default.
// exclude_coordinators and urgent_bypass default to true. An issue counts
// against its owner from the moment it enters a started category until it is
// done, closed or back in an unstarted category: the issue_wip_stamp trigger
// stamps issue.wip_owner_id (the assignee agent at the start) and
// issue.wip_started_at, and keeps the stamp through review, decision, handoff
// and merge statuses. Passive coordinators and issues on an open human
// decision younger than 72 h do not count; blocked issues do.
//
// Only new starts are gated, never finishers. Two doors enforce it:
//
//   - A write by an agent that moves an unstarted issue into a started category
//     is refused with 409 wip_full when its owner is at the cap (AdmitWIPStart,
//     called from the issue write path). Members and system writers are never
//     refused; their starts are stamped and counted.
//   - Admission at claim time (ClaimAgentTask): a run of an unstarted issue is
//     not claimable while its agent is at the cap. Runs of started issues
//     (reviews, merges, decision resumes, handoffs) are never held. The freed
//     slot goes to the highest priority, then oldest, held run of the agent.
//
// An urgent run or issue, and an issue that blocks one of the owner's started
// issues, passes the cap and is audited as wip_cap_bypass.
//
// The hold is stamped on the run as context.wip_hold and cleared when the run
// is claimed. ReleaseWIPHeld wakes the runtimes of held runs when an issue
// leaves a started category; it is a latency hook, not the admission point.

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
	// blockedProjects are the projects at their cap; their runs of unstarted
	// issues are held.
	blockedProjects []pgtype.UUID
	// unlockedProjects are the capped projects this claim holds no admission
	// lock for; the claim SQL leaves their runs of unstarted issues queued.
	unlockedProjects []pgtype.UUID
	// projectLimits are the limits of every capped project of the workspace, so
	// a bypass into an unlocked project can still be audited against its cap.
	projectLimits map[pgtype.UUID]int32
	// gated is true when any cap is on; the claim SQL then applies admission.
	gated bool
}

// blocked reports whether the claiming owner's cap holds runs of unstarted
// issues now.
func (a wipAdmission) blocked() bool { return a.cap.enabled() && a.inFlight >= int64(a.cap.Limit) }

// anyBlocked reports whether the owner's cap or a project cap is full now.
func (a wipAdmission) anyBlocked() bool { return a.blocked() || len(a.blockedProjects) > 0 }

// projectBlocked reports whether a project's cap is full now.
func (a wipAdmission) projectBlocked(projectID pgtype.UUID) bool {
	return projectID.Valid && slices.ContainsFunc(a.blockedProjects, func(p pgtype.UUID) bool {
		return p.Bytes == projectID.Bytes
	})
}

// wipAdmissionFor counts the slots of every cap for one claim by agentID on
// runtimeID. With no cap on, it returns a zero value. The caller holds the agent
// row lock (GetAgentForClaimUpdate), which serializes the claims of one owner.
// A project ceiling spans owners, so a claim that has a queued start in a capped
// project tries that project's admission lock (held to commit), then counts it,
// before any run is dispatched. It never waits for the lock: a claim that does
// not get it, or has no start in the project, leaves that project's runs of
// unstarted issues queued for the next claim and carries on with the rest. The
// owner count includes its unstarted issues with a dispatched run: admitted,
// not yet started.
func wipAdmissionFor(ctx context.Context, q *db.Queries, workspaceID, agentID, runtimeID pgtype.UUID) (wipAdmission, error) {
	ws, err := q.GetWorkspace(ctx, workspaceID)
	if err != nil {
		return wipAdmission{}, fmt.Errorf("load workspace for wip cap: %w", err)
	}
	cap := WIPCapFromSettings(ws.Settings)
	projects, err := q.ListWIPCappedProjects(ctx, db.ListWIPCappedProjectsParams{
		WorkspaceID: workspaceID, AgentID: agentID, RuntimeID: runtimeID,
	})
	if err != nil {
		return wipAdmission{}, fmt.Errorf("list wip capped projects: %w", err)
	}
	if !cap.enabled() && len(projects) == 0 {
		return wipAdmission{cap: cap}, nil
	}
	adm := wipAdmission{cap: cap, gated: true, projectLimits: make(map[pgtype.UUID]int32, len(projects))}
	for _, p := range projects {
		adm.projectLimits[p.ID] = p.WipLimit
	}
	var lockedProjects []db.ListWIPCappedProjectsRow
	for _, p := range projects {
		if !p.HasQueuedStart {
			adm.unlockedProjects = append(adm.unlockedProjects, p.ID)
			continue
		}
		locked, err := q.TryLockWIPProject(ctx, p.ID)
		if err != nil {
			return wipAdmission{}, fmt.Errorf("lock wip project: %w", err)
		}
		if !locked {
			// Another claim is admitting into this project: leave its runs
			// queued for the next poll instead of waiting.
			adm.unlockedProjects = append(adm.unlockedProjects, p.ID)
			continue
		}
		lockedProjects = append(lockedProjects, p)
	}
	if cap.enabled() {
		adm.inFlight, err = countWIPInFlight(ctx, q, workspaceID, agentID, pgtype.UUID{}, cap, true)
		if err != nil {
			return wipAdmission{}, err
		}
	}
	for _, p := range lockedProjects {
		n, err := countWIPInFlight(ctx, q, workspaceID, pgtype.UUID{}, p.ID, cap, true)
		if err != nil {
			return wipAdmission{}, err
		}
		if n >= int64(p.WipLimit) {
			adm.blockedProjects = append(adm.blockedProjects, p.ID)
		}
	}
	return adm, nil
}

// countWIPInFlight counts the issues holding a slot: owner's (or any owner's,
// when ownerID is unset) and, with includeReserved, admitted but not yet
// started.
func countWIPInFlight(ctx context.Context, q *db.Queries, workspaceID, ownerID, projectID pgtype.UUID, cap WIPCap, includeReserved bool) (int64, error) {
	n, err := q.CountWIPInFlight(ctx, db.CountWIPInFlightParams{
		WorkspaceID: workspaceID, OwnerID: ownerID, ProjectID: projectID,
		IncludeReserved: includeReserved, ExcludeCoordinators: cap.ExcludeCoordinators,
	})
	if err != nil {
		return 0, fmt.Errorf("count wip in flight: %w", err)
	}
	return n, nil
}

// wipAfterClaim runs in the claim transaction after ClaimAgentTask. It stamps
// the hold on the agent's runs that a full cap is holding, clears the hold of
// the claimed run, and audits a claimed run of an unstarted issue that passed a
// full cap.
func wipAfterClaim(ctx context.Context, q *db.Queries, adm wipAdmission, agent db.Agent, runtimeID pgtype.UUID, claimed *db.AgentTaskQueue) error {
	if claimed != nil && strings.Contains(string(claimed.Context), `"`+wipHoldKey+`"`) {
		if err := q.ClearWIPHold(ctx, claimed.ID); err != nil {
			return err
		}
	}
	if !adm.gated {
		return nil
	}
	if adm.anyBlocked() {
		if err := q.MarkWIPHeldTasks(ctx, db.MarkWIPHeldTasksParams{
			OwnerBlocked: adm.blocked(), WipLimit: int32(adm.cap.Limit), InFlight: adm.inFlight,
			AgentID: agent.ID, RuntimeID: runtimeID, UrgentBypass: adm.cap.UrgentBypass,
			BlockedProjectIds: adm.blockedProjects,
		}); err != nil {
			return fmt.Errorf("mark wip held tasks: %w", err)
		}
	}
	if claimed == nil || !claimed.IssueID.Valid {
		return nil
	}
	issue, err := q.GetIssue(ctx, claimed.IssueID)
	if err != nil {
		return err
	}
	if issuestatus.Category(ctx, q, issue.WorkspaceID, issue.Status) != issuestatus.CategoryUnstarted {
		return nil
	}
	full := adm.blocked() || adm.projectBlocked(issue.ProjectID)
	if !full {
		// The project's lock was not held, so it was not counted: bypasses stay
		// nonblocking, and their audit reads the occupancy without the run just
		// dispatched.
		if limit, capped := adm.projectLimits[issue.ProjectID]; capped && issue.ProjectID.Valid {
			n, err := countWIPInFlight(ctx, q, issue.WorkspaceID, pgtype.UUID{}, issue.ProjectID, adm.cap, true)
			if err != nil {
				return err
			}
			full = n-1 >= int64(limit)
		}
	}
	if !full {
		return nil
	}
	// A run of an unstarted issue claimed past a full cap is audited when it is
	// urgent or unblocks the owner's started work; the claim SQL admits only
	// those.
	reason := "urgent"
	if claimed.Priority < urgentTaskPriority {
		unblocks, err := q.IssueUnblocksOwnerWIP(ctx, db.IssueUnblocksOwnerWIPParams{IssueID: claimed.IssueID, OwnerID: agent.ID})
		if err != nil {
			return fmt.Errorf("check wip unblock: %w", err)
		}
		if !unblocks {
			return nil
		}
		reason = "unblocks_owner_wip"
	}
	return auditWIPBypass(ctx, q, issue, reason, adm.cap.Limit, adm.inFlight, agent.ID, claimed.ID)
}

func auditWIPBypass(ctx context.Context, q *db.Queries, issue db.Issue, reason string, limit int, inFlight int64, ownerID, taskID pgtype.UUID) error {
	d := map[string]any{
		"reason": reason, "limit": limit, "in_flight": inFlight, "owner_id": util.UUIDToString(ownerID),
	}
	if taskID.Valid {
		d["task_id"] = util.UUIDToString(taskID)
	}
	details, _ := json.Marshal(d)
	if _, err := q.CreateActivity(ctx, db.CreateActivityParams{
		WorkspaceID: issue.WorkspaceID, IssueID: issue.ID, ActorType: pgtype.Text{String: "system", Valid: true},
		Action: activityWIPBypass, Details: details,
	}); err != nil {
		return fmt.Errorf("audit wip bypass: %w", err)
	}
	slog.Info("wip cap bypass", "issue_id", util.UUIDToString(issue.ID), "reason", reason, "limit", limit, "in_flight", inFlight)
	return nil
}

// ErrWIPFull is returned by AdmitWIPStart when an agent's start is refused.
type ErrWIPFull struct {
	Limit    int
	InFlight int64
	OwnerID  pgtype.UUID
}

func (e *ErrWIPFull) Error() string {
	return fmt.Sprintf("wip_full: owner %s has %d started issues, the limit is %d; finish or park one before starting another", util.UUIDToString(e.OwnerID), e.InFlight, e.Limit)
}

// WIPStartOwner returns the agent that would own issue if it were started now
// by a write that leaves the assignee as given: the assignee agent, or the
// zero UUID when it has none (no owner, no cap).
func WIPStartOwner(assigneeType pgtype.Text, assigneeID pgtype.UUID) pgtype.UUID {
	if assigneeType.Valid && assigneeType.String == "agent" && assigneeID.Valid {
		return assigneeID
	}
	return pgtype.UUID{}
}

// LockWIPOwner serializes the starts of one owner until commit.
func LockWIPOwner(ctx context.Context, q *db.Queries, ownerID pgtype.UUID) error {
	return q.LockWIPOwnerAdmission(ctx, ownerID)
}

// AdmitWIPStart decides an agent's write that moves issue from an unstarted to
// a started category and gives the owner its first slot. It must run in the
// write's transaction, after the issue row is locked, and take LockWIPOwner
// first. priority is the issue's priority after the write. It returns
// *ErrWIPFull at the cap. An urgent issue and an issue that
// blocks one of the owner's started issues pass and are audited. With the cap
// off, or without an owner, it admits.
func AdmitWIPStart(ctx context.Context, q *db.Queries, issue db.Issue, ownerID pgtype.UUID, priority string) error {
	bypass, err := decideWIPStart(ctx, q, issue, ownerID, priority)
	if err != nil || bypass == nil {
		return err
	}
	return bypass.Audit(ctx, q, issue)
}

// WIPBypass is an admitted start that passed the cap by an exception and still
// has to be audited as wip_cap_bypass.
type WIPBypass struct {
	reason   string
	limit    int
	inFlight int64
	ownerID  pgtype.UUID
}

// Audit records the bypass on issue. The activity row references the issue, so
// the issue must exist in the transaction.
func (b *WIPBypass) Audit(ctx context.Context, q *db.Queries, issue db.Issue) error {
	if b == nil {
		return nil
	}
	return auditWIPBypass(ctx, q, issue, b.reason, b.limit, b.inFlight, b.ownerID, pgtype.UUID{})
}

// decideWIPStart is the admission decision without the audit write. It returns
// *ErrWIPFull at the cap, a non-nil bypass for an exception to audit, and nil
// when the start is admitted within the cap.
func decideWIPStart(ctx context.Context, q *db.Queries, issue db.Issue, ownerID pgtype.UUID, priority string) (*WIPBypass, error) {
	if !ownerID.Valid {
		return nil, nil
	}
	ws, err := q.GetWorkspace(ctx, issue.WorkspaceID)
	if err != nil {
		return nil, fmt.Errorf("load workspace for wip cap: %w", err)
	}
	cap := WIPCapFromSettings(ws.Settings)
	if !cap.enabled() {
		return nil, nil
	}
	n, err := countWIPInFlight(ctx, q, issue.WorkspaceID, ownerID, pgtype.UUID{}, cap, false)
	if err != nil {
		return nil, err
	}
	if n < int64(cap.Limit) {
		return nil, nil
	}
	reason := ""
	switch {
	case cap.UrgentBypass && priority == "urgent":
		reason = "urgent"
	default:
		unblocks, err := q.IssueUnblocksOwnerWIP(ctx, db.IssueUnblocksOwnerWIPParams{IssueID: issue.ID, OwnerID: ownerID})
		if err != nil {
			return nil, fmt.Errorf("check wip unblock: %w", err)
		}
		if unblocks {
			reason = "unblocks_owner_wip"
		}
	}
	if reason == "" {
		return nil, &ErrWIPFull{Limit: cap.Limit, InFlight: n, OwnerID: ownerID}
	}
	return &WIPBypass{reason: reason, limit: cap.Limit, inFlight: n, ownerID: ownerID}, nil
}

// AdmitWIPCreate gates an agent's create of an issue directly in a started
// status, the same start AdmitWIPStart gates on a status move. It must run in
// the create's transaction before the row is inserted, so the new issue does
// not count against itself. Unstarted and terminal statuses, creates without an
// agent assignee, and a cap that is off are admitted. It returns *ErrWIPFull at
// the cap. An urgent create passes with a *WIPBypass: the caller audits it with
// Audit once the issue row exists, because the activity row references it.
func AdmitWIPCreate(ctx context.Context, q *db.Queries, workspaceID, issueID pgtype.UUID, status string, assigneeType pgtype.Text, assigneeID pgtype.UUID, priority string) (*WIPBypass, error) {
	owner := WIPStartOwner(assigneeType, assigneeID)
	if !owner.Valid || issuestatus.Category(ctx, q, workspaceID, status) != issuestatus.CategoryStarted {
		return nil, nil
	}
	if err := LockWIPOwner(ctx, q, owner); err != nil {
		return nil, err
	}
	return decideWIPStart(ctx, q, db.Issue{ID: issueID, WorkspaceID: workspaceID}, owner, priority)
}

// ReleaseWIPHeld wakes the runtimes of the workspace's held runs after an
// issue left a started category, so they poll and the claim admits them in order. It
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
