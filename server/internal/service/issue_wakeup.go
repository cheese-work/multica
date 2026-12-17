package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/askguard"
	"github.com/multica-ai/multica/server/internal/dbreader"
	"github.com/multica-ai/multica/server/internal/dispatch"
	"github.com/multica-ai/multica/server/internal/issuestatus"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
	"github.com/multica-ai/multica/server/pkg/eventcontract"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

var ErrWakeupInput = errors.New("invalid wakeup")

// ErrWakeupWatchInput marks a watch_inputs value or placement the API refuses
// with 422 (CHE-5455).
var ErrWakeupWatchInput = errors.New("invalid watch_inputs")
var ErrWakeupConflict = errors.New("wakeup changed; refresh and retry")
var ErrWakeupForbidden = errors.New("wakeup permission denied")

// The ask guard refused a member-eligible wakeup an agent registered, or could
// not record its event; the caller must not retry the same rule unchanged.
var ErrWakeupAskGuardBlocked = errors.New("wakeup waits on a person without a decision request")
var ErrWakeupAskGuardUnavailable = errors.New("ask guard unavailable")

// An agent asked for a timer on an issue whose open PR a condition wakeup can
// watch without starting a run (CHE-5401).
var ErrWakeupTimerOpenPR = errors.New("a timer cannot poll an open PR")

// WakeupAskGuard applies the ask guard (CHE-3345 S1) to rules an agent
// registers. TaskID is the registering run; WarnOnly keeps the event from
// refusing when the run cannot be recovered through a refusal (a chat lane, or
// an agent call with no task).
type WakeupAskGuard struct {
	Guard    askguard.Guard
	TaskID   pgtype.UUID
	WarnOnly bool
}

// ErrWakeupAgentNotInvocable is the ErrWakeupForbidden case where the rule's
// agent is missing, archived, has no runtime, or may not be run by the member,
// so a client can point the user at the agent instead of at the rule.
var ErrWakeupAgentNotInvocable = fmt.Errorf("%w: the agent cannot be run", ErrWakeupForbidden)

// WakeupEventTypes is independent of plugin availability. These facts have
// transactional capture into matching receipts, including non-HTTP writers.
var WakeupEventTypes = slices.Concat(eventcontract.WakeupTypes, eventcontract.SystemTypes)

type WakeupInput struct {
	AgentID         string     `json:"agent_id"`
	Instruction     string     `json:"instruction"`
	Kind            string     `json:"kind"`
	Mode            string     `json:"mode"`
	EventTypes      []string   `json:"event_types"`
	FilterAgentID   string     `json:"filter_agent_id"`
	FilterActorType string     `json:"filter_actor_type"`
	FilterActorID   string     `json:"filter_actor_id"`
	FilterTaskID    string     `json:"filter_task_id"`
	ParentCommentID string     `json:"parent_comment_id"`
	AfterSeconds    int64      `json:"after_seconds"`
	At              *time.Time `json:"at"`
	IntervalSeconds int64      `json:"interval_seconds"`
	CronExpression  string     `json:"cron_expression"`
	Timezone        string     `json:"timezone"`
	// A wakeup ends at an absolute deadline (expires_at) or after a relative
	// wait (expires_in_seconds) that restarts whenever the rule is re-enabled.
	// on_timeout is "end" (default) or, for event rules, "wake": run the target
	// once more to handle the missed deadline.
	ExpiresAt        *time.Time `json:"expires_at"`
	ExpiresInSeconds int64      `json:"expires_in_seconds"`
	OnTimeout        string     `json:"on_timeout"`
	// Condition is a platform-evaluated predicate (see WakeupCondition). The
	// rule stays kind=event; its hint events are derived from the condition.
	Condition json.RawMessage `json:"condition"`
	// MaxFires caps how many runs a repeating rule may start. Repeating event
	// rules default to wakeupDefaultMaxFires.
	MaxFires int32 `json:"max_fires"`
	// Purpose "observe" declares the rule never waits on a person. DecisionRequestID
	// binds the rule to the decision request it waits on. Either lets an agent
	// register a rule a member's action can fire.
	Purpose           string `json:"purpose"`
	DecisionRequestID string `json:"decision_request_id"`
	// WatchInputs declares what a time wakeup watches: issue, pr, children or
	// thread:<comment-uuid>. Empty means undeclared: always run.
	WatchInputs []string `json:"watch_inputs"`
}

const watchInputsAccepted = "accepted values are issue, pr, children, thread:<comment-uuid>, or always alone, on at, every and cron wakeups only"

// watchAlways declares a wakeup that must run on every fire (CHE-6968).
const watchAlways = "always"

func validWatchInput(v string) bool {
	if v == "issue" || v == "pr" || v == "children" {
		return true
	}
	id, ok := strings.CutPrefix(v, "thread:")
	if !ok {
		return false
	}
	_, err := uuid.Parse(id)
	return err == nil
}

func hasWakeupCondition(raw json.RawMessage) bool {
	return len(raw) > 0 && string(raw) != "null"
}

const maxWakeupSeconds = 31536000

// Expiry validates and resolves the rule's end. A single-time wakeup ends
// when it fires, so it takes no deadline. Relative waits are stored as a
// duration so enabling the rule again restarts the wait from "now".
func (s *IssueWakeupService) Expiry(in *WakeupInput, now time.Time) (pgtype.Timestamptz, pgtype.Int8, error) {
	bad := func(msg string) (pgtype.Timestamptz, pgtype.Int8, error) {
		return pgtype.Timestamptz{}, pgtype.Int8{}, fmt.Errorf("%w: %s", ErrWakeupInput, msg)
	}
	hasExpiry := in.ExpiresAt != nil || in.ExpiresInSeconds != 0
	switch {
	case in.OnTimeout != "" && in.OnTimeout != "end" && in.OnTimeout != "wake":
		return bad("on_timeout must be end or wake")
	case in.Kind == "at" && (hasExpiry || in.OnTimeout != ""):
		return bad("a single-time wakeup ends when it fires; it takes no deadline")
	case in.ExpiresAt != nil && in.ExpiresInSeconds != 0:
		return bad("provide expires_at or expires_in_seconds, not both")
	case !hasExpiry && in.OnTimeout != "":
		return bad("on_timeout requires a deadline")
	case in.OnTimeout == "wake" && in.Kind != "event":
		return bad("only event wakeups can wake the target on timeout")
	case !hasExpiry:
		return pgtype.Timestamptz{}, pgtype.Int8{}, nil
	}
	if in.OnTimeout == "" {
		in.OnTimeout = "end"
	}
	if in.ExpiresInSeconds != 0 {
		if in.ExpiresInSeconds < 60 || in.ExpiresInSeconds > maxWakeupSeconds {
			return bad("expires_in_seconds must be between 60 and 31536000")
		}
		return pgtype.Timestamptz{Time: now.Add(time.Duration(in.ExpiresInSeconds) * time.Second), Valid: true}, pgtype.Int8{Int64: in.ExpiresInSeconds, Valid: true}, nil
	}
	at := in.ExpiresAt.UTC()
	if !at.After(now) || at.Sub(now) > maxWakeupSeconds*time.Second {
		return bad("expires_at must be in the future and within one year")
	}
	return pgtype.Timestamptz{Time: at, Valid: true}, pgtype.Int8{}, nil
}

type IssueWakeupService struct {
	Tasks *TaskService
	// blockersBackfilled records that the issue-blocker wakeup backfill ran.
	blockersBackfilled atomic.Bool
	// scanVisited holds the rules a capped scheduler pass visited, so the next
	// pass scans them last. It replaces a per-visit updated_at write (CHE-12223).
	// One set per lane, so one lane's rotation never wipes the other's progress.
	deferredGate deferredGate
	scanVisited  struct {
		sync.Mutex
		input, due map[pgtype.UUID]struct{}
	}
	// weeklyResume holds where the weekly-guard resume sweep stopped (CHE-6193).
	weeklyResume struct {
		sync.Mutex
		after *weeklyResumeCursor
	}
	// AuditDefinition, when set, runs inside the definition write's transaction
	// just before it commits; an error rolls the write back (CHE-5647).
	AuditDefinition WakeupDefinitionAuditFn
	// AskGuard is set when an agent registers the rule (see WakeupAskGuard).
	AskGuard *WakeupAskGuard
	// RefuseTimerOpenPR is set when an agent registers the rule: an at, every or
	// cron rule is refused while the issue has a linked open PR, because
	// --until-pr and --until-gh-run wait for the same fact without a run.
	RefuseTimerOpenPR bool
	// ActivationKey names the definition-write activation this service reads
	// and runs; empty is the production activation. Tests set their own so
	// parallel packages never share state.
	ActivationKey string
	// MergeFacts supplies the facts a merge_eligibility condition reads; nil
	// leaves the condition pending with a diagnostic.
	MergeFacts MergeFactsSource
	// PauseVars reads the AGENT_MERGE_PAUSED and MAIN_RED_PAUSED repository
	// variables for RefreshMergePauses; nil leaves pause state unknown.
	PauseVars PauseVariableReader
	// PauseRefreshInterval bounds repo-variable reads per repository; zero means one minute.
	PauseRefreshInterval time.Duration
	// Now is the clock for fact freshness; nil means time.Now.
	Now func() time.Time
	// scopedPos is the scoped-event drain's fair scan position; see scopedCursor.
	scopedPos scopedCursor
	// prEvents is where the next-turn PR-event bridge resumes (wakeup_pr_event_queue.go).
	prEvents prEventCursor
	// prEventLimits and prEventSeam bound and (in tests) hold open the bridge
	// transaction; zero and nil mean production (wakeup_pr_event_bound.go).
	prEventLimits prEventLimits
	prEventSeam   prEventSeam
}

func (s *IssueWakeupService) Validate(in *WakeupInput, now time.Time) (pgtype.Timestamptz, error) {
	bad := func(msg string) (pgtype.Timestamptz, error) {
		return pgtype.Timestamptz{}, fmt.Errorf("%w: %s", ErrWakeupInput, msg)
	}
	in.Instruction = strings.TrimSpace(in.Instruction)
	if len(in.Instruction) == 0 || len(in.Instruction) > 12000 {
		return bad("instruction must contain 1–12000 bytes")
	}
	if in.Timezone == "" {
		in.Timezone = "UTC"
	}
	if _, err := time.LoadLocation(in.Timezone); err != nil {
		return bad("invalid timezone")
	}
	if in.Mode == "" {
		if in.Kind == "every" || in.Kind == "cron" {
			in.Mode = "continuous"
		} else {
			in.Mode = "once"
		}
	}
	if in.Mode != "once" && in.Mode != "continuous" {
		return bad("mode must be once or continuous")
	}
	if in.Purpose != "" && in.Purpose != askguard.PurposeObserve {
		return bad("purpose must be observe")
	}
	if in.Purpose != "" || in.DecisionRequestID != "" {
		if in.Kind != "event" || hasWakeupCondition(in.Condition) {
			return bad("purpose and decision binding apply to event wakeups")
		}
		if in.Purpose != "" && in.DecisionRequestID != "" {
			return bad("a rule bound to a decision request waits on a person; it cannot be observe")
		}
	}
	if in.FilterActorType != "" || in.FilterActorID != "" {
		// An agent type alone matches any agent; a member filter names the member.
		if in.Kind != "event" || (in.FilterActorType != "member" && in.FilterActorType != "agent") || (in.FilterActorID == "" && in.FilterActorType == "member") {
			return bad("actor filter requires an event, a member or agent type, and an actor ID for a member")
		}
		if in.FilterAgentID != "" || in.FilterTaskID != "" {
			return bad("choose an actor filter or agent/run filters")
		}
		for _, event := range in.EventTypes {
			if strings.HasPrefix(event, "task.") {
				return bad("actor filters apply to issue, comment, reaction and attachment changes; use agent/run filters for task events")
			}
		}
	}
	if in.MaxFires != 0 && (in.MaxFires < 1 || in.MaxFires > 1000 || in.Mode != "continuous") {
		return bad("max_fires must be 1–1000 on a repeating rule")
	}
	if hasWakeupCondition(in.Condition) && in.Kind != "event" {
		return bad("conditions use kind event")
	}
	if len(in.WatchInputs) > 0 {
		timeRule := in.Kind == "at" || in.Kind == "every" || in.Kind == "cron"
		alwaysAlone := !slices.Contains(in.WatchInputs, watchAlways) || len(in.WatchInputs) == 1
		if !timeRule || !alwaysAlone || slices.ContainsFunc(in.WatchInputs, func(v string) bool { return v != watchAlways && !validWatchInput(v) }) {
			return pgtype.Timestamptz{}, fmt.Errorf("%w: %s", ErrWakeupWatchInput, watchInputsAccepted)
		}
	}
	if in.WatchInputs == nil {
		in.WatchInputs = []string{}
	}
	switch in.Kind {
	case "event":
		if hasWakeupCondition(in.Condition) {
			if len(in.EventTypes) > 0 || in.FilterAgentID != "" || in.FilterTaskID != "" || in.FilterActorType != "" || in.FilterActorID != "" {
				return bad("a condition cannot be combined with events or filters")
			}
			if in.AfterSeconds != 0 || in.At != nil || in.IntervalSeconds != 0 || in.CronExpression != "" {
				return bad("event wakeups cannot contain a schedule")
			}
			return pgtype.Timestamptz{}, nil
		}
		if len(in.EventTypes) == 0 || len(in.EventTypes) > len(WakeupEventTypes) {
			return bad("select at least one supported event")
		}
		for _, e := range in.EventTypes {
			if slices.Contains(eventcontract.LifecycleTypes, e) {
				return bad(e + " cannot wake its own issue; subscriptions require an existing, open issue")
			}
			if !slices.Contains(WakeupEventTypes, e) {
				return bad("unsupported event: " + e)
			}
		}
		// A system event has no actor, run or issue payload to filter on, and
		// server.deployed needs a match this input cannot carry yet (S3).
		if slices.ContainsFunc(in.EventTypes, eventcontract.IsSystem) {
			if in.FilterAgentID != "" || in.FilterTaskID != "" || in.FilterActorType != "" || in.FilterActorID != "" {
				return bad("system events take no agent, run or actor filter")
			}
			if err := validateSystemWakeupEvents(in.EventTypes, WakeupScopeIssue, "assignee", nil); err != nil {
				return pgtype.Timestamptz{}, err
			}
		}
		if in.FilterTaskID != "" {
			for _, e := range in.EventTypes {
				if !strings.HasPrefix(e, "task.") {
					return bad("task filter requires task events")
				}
			}
		}
		if in.AfterSeconds != 0 || in.At != nil || in.IntervalSeconds != 0 || in.CronExpression != "" {
			return bad("event wakeups cannot contain a schedule")
		}
		// Legacy mutation-only agent filters are an alias of actor=agent. Keep
		// mixed task/mutation subscriptions unchanged for existing API clients.
		if in.FilterAgentID != "" && in.FilterTaskID == "" {
			mutationOnly := true
			for _, event := range in.EventTypes {
				if strings.HasPrefix(event, "task.") {
					mutationOnly = false
				}
			}
			if mutationOnly {
				in.FilterActorType, in.FilterActorID = "agent", in.FilterAgentID
				in.FilterAgentID = ""
			}
		}
		return pgtype.Timestamptz{}, nil
	case "at":
		if in.Mode != "once" {
			return bad("single time requires once mode")
		}
		if (in.At == nil) == (in.AfterSeconds == 0) || in.AfterSeconds < 0 || in.AfterSeconds > 31536000 {
			return bad("provide at or after_seconds (1–31536000)")
		}
		if in.IntervalSeconds != 0 || in.CronExpression != "" {
			return bad("incompatible schedule fields")
		}
		if in.At != nil {
			return pgtype.Timestamptz{Time: in.At.UTC(), Valid: true}, nil
		}
		return pgtype.Timestamptz{Time: now.Add(time.Duration(in.AfterSeconds) * time.Second), Valid: true}, nil
	case "every":
		if in.Mode != "continuous" || in.IntervalSeconds < 60 || in.IntervalSeconds > 31536000 || in.At != nil || in.AfterSeconds != 0 || in.CronExpression != "" {
			return bad("every requires continuous mode and interval_seconds between 60 and 31536000")
		}
		return pgtype.Timestamptz{Time: now.Add(time.Duration(in.IntervalSeconds) * time.Second), Valid: true}, nil
	case "cron":
		if in.Mode != "continuous" || in.At != nil || in.AfterSeconds != 0 || in.IntervalSeconds != 0 {
			return bad("cron requires continuous mode without other schedule fields")
		}
		t, err := NextOccurrenceAfterUTC(in.CronExpression, in.Timezone, now)
		if err != nil || t.IsZero() {
			return bad("cron must have a future occurrence")
		}
		return pgtype.Timestamptz{Time: t, Valid: true}, nil
	default:
		return bad("kind must be event, at, every or cron")
	}
}

func wakeupUUID(s string) (pgtype.UUID, error) {
	if s == "" {
		return pgtype.UUID{}, nil
	}
	id, err := util.ParseUUID(s)
	if err != nil {
		return id, fmt.Errorf("%w: invalid UUID", ErrWakeupInput)
	}
	return id, nil
}

func wakeupIssueActive(ctx context.Context, q *db.Queries, i db.Issue) (bool, error) {
	category, err := issuestatus.CategoryWithError(ctx, q, i.WorkspaceID, i.Status)
	if err != nil {
		return false, err
	}
	return category != "done" && category != "closed", nil
}

// WakeupRetiredOnStepChange is stamped into issue_wakeup.last_error when a
// status transition retires an outgoing author-step wakeup (CHE-11108).
const WakeupRetiredOnStepChange = "retired_on_step_change"

// RetireOutgoingStepWakeups disables non-observe author wakeups created during
// an outgoing todo/in_progress step when the issue transitions into review,
// approved, or closed (CHE-11108). Wakeups targeting the new assignee or
// carrying cross-step conditions (until_status, until_issue, PR conflicts or
// merged watches) are preserved. Call it inside the status write's transaction
// before StopClosedIssueWakeups.
func RetireOutgoingStepWakeups(ctx context.Context, q *db.Queries, fromStatus string, issue db.Issue) ([]db.AgentTaskQueue, error) {
	if fromStatus == issue.Status || (fromStatus != "todo" && fromStatus != "in_progress") {
		return nil, nil
	}
	category, err := issuestatus.CategoryWithError(ctx, q, issue.WorkspaceID, issue.Status)
	if err != nil {
		return nil, err
	}
	closed := category == "done" || category == "closed"
	if !closed && issue.Status != "agent_review" && issue.Status != "in_review" && issue.Status != "approved" {
		return nil, nil
	}
	var newAssigneeAgent pgtype.UUID
	if issue.AssigneeType.String == "agent" && issue.AssigneeID.Valid {
		newAssigneeAgent = issue.AssigneeID
	}
	retiredIDs, err := q.RetireOutgoingStepWakeups(ctx, db.RetireOutgoingStepWakeupsParams{
		IssueID:            issue.ID,
		NewAssigneeAgentID: newAssigneeAgent,
	})
	if err != nil || len(retiredIDs) == 0 {
		return nil, err
	}
	ids := make([]string, len(retiredIDs))
	for i, id := range retiredIDs {
		if err := q.DiscardWakeupReceipts(ctx, id); err != nil {
			return nil, err
		}
		ids[i] = util.UUIDToString(id)
	}
	reason := "Step changed; wakeup retired"
	if closed {
		reason = "Issue closed; wakeup disabled"
	}
	return q.CancelUnstartedRetiredWakeupTasks(ctx, db.CancelUnstartedRetiredWakeupTasksParams{
		Reason:    reason,
		IssueID:   issue.ID,
		WakeupIds: ids,
	})
}

// RedirectReassignedWakeups handles an issue moving from agent prev to a new
// assignee (CHE-12142). When the new assignee is an agent, prev's live wakeups
// on the issue follow it. In every case prev's unstarted assignment runs, and
// the runs of the wakeups that moved, are cancelled, so old queued work never
// fires after the reassignment. followAssignee is false when the same write
// changed the status (a workflow handoff): there the old agent's wakeups stay
// as its observers. Wakeups aimed at other agents and running work
// are untouched. Call it in the write's transaction; broadcast the returned
// runs after commit.
func RedirectReassignedWakeups(ctx context.Context, q *db.Queries, prev, issue db.Issue, followAssignee bool) ([]db.AgentTaskQueue, error) {
	if prev.AssigneeType.String != "agent" || !prev.AssigneeID.Valid {
		return nil, nil
	}
	if issue.AssigneeType.String == prev.AssigneeType.String && issue.AssigneeID == prev.AssigneeID {
		return nil, nil
	}
	var moved []string
	var movedIDs []pgtype.UUID
	if followAssignee && issue.AssigneeType.String == "agent" && issue.AssigneeID.Valid {
		if _, err := q.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: issue.AssigneeID, WorkspaceID: issue.WorkspaceID}); err == nil {
			ids, err := q.RepointReassignedWakeups(ctx, db.RepointReassignedWakeupsParams{
				IssueID: issue.ID, OldAgentID: prev.AssigneeID, NewAgentID: issue.AssigneeID,
			})
			if err != nil {
				return nil, err
			}
			for _, id := range ids {
				moved = append(moved, util.UUIDToString(id))
				movedIDs = append(movedIDs, id)
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
	}
	cancelled, err := q.CancelUnstartedReassignedTasks(ctx, db.CancelUnstartedReassignedTasksParams{
		IssueID: issue.ID, OldAgentID: prev.AssigneeID, WakeupIds: moved,
	})
	if err != nil || len(cancelled) == 0 {
		return nil, err
	}
	taskIDs := make([]pgtype.UUID, len(cancelled))
	for i, t := range cancelled {
		taskIDs[i] = t.ID
	}
	if err := q.ReopenFiringsOfTasks(ctx, db.ReopenFiringsOfTasksParams{TaskIds: taskIDs, WakeupIds: movedIDs}); err != nil {
		return nil, err
	}
	return cancelled, nil
}

// StopClosedIssueWakeups applies the close rule after a status write: once an
// issue is done or closed, every wakeup on it is disabled and wakeup runs that
// have not started are cancelled. Running work keeps its ordinary Stop
// control. Call it in the transaction that wrote the status, after that write
// locked the issue row, so the close and this cleanup commit together. The
// returned runs are for the caller's post-commit broadcast.
func StopClosedIssueWakeups(ctx context.Context, q *db.Queries, issue db.Issue) ([]db.AgentTaskQueue, error) {
	active, err := wakeupIssueActive(ctx, q, issue)
	if err != nil || active {
		return nil, err
	}
	if err := q.DisableIssueWakeups(ctx, issue.ID); err != nil {
		return nil, err
	}
	return q.CancelUnstartedIssueWakeupTasks(ctx, issue.ID)
}

func (s *IssueWakeupService) Create(ctx context.Context, issueID, member, source pgtype.UUID, in WakeupInput) (db.IssueWakeup, error) {
	return s.Save(ctx, issueID, member, source, pgtype.UUID{}, in)
}

type WakeupEnableInput struct {
	Revision int64      `json:"revision"`
	At       *time.Time `json:"at,omitempty"`
	Rearm    bool       `json:"rearm,omitempty"`
}

type WakeupInstructionInput struct {
	Instruction         string `json:"instruction"`
	ExpectedInstruction string `json:"expected_instruction"`
	Revision            int64  `json:"revision"`
}

// EditInstruction preserves the subscription revision and queued work. Compare
// both the revision and the prior text so concurrent edits cannot overwrite one
// another, without invalidating captured events or rearming a consumed rule.
func (s *IssueWakeupService) EditInstruction(ctx context.Context, issueID, id, member pgtype.UUID, in WakeupInstructionInput) error {
	in.Instruction = strings.TrimSpace(in.Instruction)
	if len(in.Instruction) == 0 || len(in.Instruction) > 12000 || in.Revision < 1 {
		return fmt.Errorf("%w: instruction must be 1–12000 bytes and revision is required", ErrWakeupInput)
	}
	tx, err := s.Tasks.TxStarter.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	q := s.Tasks.Queries.WithTx(tx)
	var workspace pgtype.UUID
	if err := tx.QueryRow(ctx, "SELECT w.id FROM workspace w JOIN issue i ON i.workspace_id=w.id WHERE i.id=$1 FOR KEY SHARE OF w", issueID).Scan(&workspace); err != nil {
		return err
	}
	issue, err := q.LockWakeupIssue(ctx, issueID)
	if err != nil {
		return err
	}
	membership, err := q.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{UserID: member, WorkspaceID: issue.WorkspaceID})
	if err != nil {
		return ErrWakeupForbidden
	}
	w, err := q.LockIssueWakeup(ctx, id)
	if err != nil {
		return err
	}
	if w.IssueID != issue.ID || w.WorkspaceID != issue.WorkspaceID {
		return pgx.ErrNoRows
	}
	if w.SystemRule.Valid || (w.CreatedBy != member && membership.Role != "owner" && membership.Role != "admin") {
		return ErrWakeupForbidden
	}
	agent, err := q.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: w.AgentID, WorkspaceID: issue.WorkspaceID})
	if err != nil {
		return ErrWakeupAgentNotInvocable
	}
	if err := s.authorize(ctx, q, issue.WorkspaceID, member, agent); err != nil {
		return err
	}
	if w.Revision != in.Revision || w.Instruction != in.ExpectedInstruction {
		return ErrWakeupConflict
	}
	_, err = tx.Exec(ctx, "UPDATE issue_wakeup SET instruction=$2,updated_at=now() WHERE id=$1 AND workspace_id=$3", id, in.Instruction, workspace)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Enable reads the configuration under Save's locks; clients never round-trip
// instructions or filters. The revision fences stale toggles and duplicate rearm.
func (s *IssueWakeupService) Enable(ctx context.Context, issueID, member, source, id pgtype.UUID, in WakeupEnableInput) (db.IssueWakeup, error) {
	return s.save(ctx, issueID, member, source, id, WakeupInput{}, &in)
}

// Save replaces a subscription explicitly; revisions fence obsolete queued work.
func (s *IssueWakeupService) Save(ctx context.Context, issueID, member, source, existingID pgtype.UUID, in WakeupInput) (db.IssueWakeup, error) {
	return s.save(ctx, issueID, member, source, existingID, in, nil)
}

// save runs the guard outside the transaction: the guard commits its event on
// its own pooled connection, and taking that second connection while this one
// holds the issue row lock lets concurrent registrations exhaust the pool. So
// saveTx rolls back with a wakeupGuardPending, the guard runs, and the save is
// re-read and re-run under fresh locks with the guard marked done.
func (s *IssueWakeupService) save(ctx context.Context, issueID, member, source, existingID pgtype.UUID, in WakeupInput, enable *WakeupEnableInput) (db.IssueWakeup, error) {
	out, err := s.saveTx(ctx, issueID, member, source, existingID, in, enable, false)
	var pending *wakeupGuardPending
	if !errors.As(err, &pending) {
		return out, err
	}
	if err := s.askGuardHit(ctx, pending.issue, pending.in); err != nil {
		return db.IssueWakeup{}, err
	}
	return s.saveTx(ctx, issueID, member, source, existingID, in, enable, true)
}

func (s *IssueWakeupService) saveTx(ctx context.Context, issueID, member, source, existingID pgtype.UUID, in WakeupInput, enable *WakeupEnableInput, guarded bool) (db.IssueWakeup, error) {
	var out db.IssueWakeup
	tx, err := s.Tasks.TxStarter.Begin(ctx)
	if err != nil {
		return out, err
	}
	defer tx.Rollback(ctx)
	q := s.Tasks.Queries.WithTx(tx)
	var workspace pgtype.UUID
	if err := tx.QueryRow(ctx, "SELECT w.id FROM workspace w JOIN issue i ON i.workspace_id=w.id WHERE i.id=$1 FOR KEY SHARE OF w", issueID).Scan(&workspace); err != nil {
		return out, err
	}
	issue, err := q.LockWakeupIssue(ctx, issueID)
	if err != nil {
		return out, err
	}
	active, err := wakeupIssueActive(ctx, q, issue)
	if err != nil {
		return out, err
	}
	if !active {
		return out, fmt.Errorf("%w: issue is closed", ErrWakeupInput)
	}
	var now time.Time
	if err := tx.QueryRow(ctx, "SELECT now()").Scan(&now); err != nil {
		return out, err
	}

	if enable != nil {
		old, e := q.LockIssueWakeup(ctx, existingID)
		if e != nil {
			return out, e
		}
		if old.IssueID != issueID || old.WorkspaceID != issue.WorkspaceID {
			return out, pgx.ErrNoRows
		}
		if old.SystemRule.Valid || isDefaultDerivedWakeup(old) {
			return out, ErrWakeupForbidden
		}
		if enable.Revision < 1 {
			return out, fmt.Errorf("%w: revision is required", ErrWakeupInput)
		}
		if old.Revision != enable.Revision {
			return out, ErrWakeupConflict
		}
		optionalID := func(id pgtype.UUID) string {
			if id.Valid {
				return util.UUIDToString(id)
			}
			return ""
		}
		in = WakeupInput{Purpose: old.Purpose.String, DecisionRequestID: optionalID(old.DecisionRequestID), AgentID: optionalID(old.AgentID), Instruction: old.Instruction, Kind: old.Kind, Mode: old.Mode, EventTypes: old.EventTypes, FilterAgentID: optionalID(old.FilterAgentID), FilterTaskID: optionalID(old.FilterTaskID), FilterActorType: old.FilterActorType.String, FilterActorID: optionalID(old.FilterActorID), ParentCommentID: optionalID(old.ParentCommentID), IntervalSeconds: old.IntervalSeconds.Int64, CronExpression: old.CronExpression.String, Timezone: old.Timezone, OnTimeout: old.OnTimeout.String, WatchInputs: old.WatchInputs}
		// A relative wait restarts from now; an absolute deadline is kept and
		// must still be in the future.
		if len(old.Condition) > 0 {
			in.Condition, in.EventTypes = json.RawMessage(old.Condition), nil
		}
		in.MaxFires = old.MaxFires.Int32
		if old.ExpirySeconds.Valid {
			in.ExpiresInSeconds = old.ExpirySeconds.Int64
		} else if old.ExpiresAt.Valid {
			deadline := old.ExpiresAt.Time
			in.ExpiresAt = &deadline
		}
		if enable.At != nil && old.Kind != "at" {
			return out, fmt.Errorf("%w: only single-time wakeups accept a new time", ErrWakeupInput)
		}
		if !old.Enabled && old.Mode == "once" && (!old.DisabledAt.Valid || old.LastTaskID.Valid) {
			if !enable.Rearm {
				return out, fmt.Errorf("%w: consumed one-shot requires explicit rearm", ErrWakeupInput)
			}
			var activeRun bool
			if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM agent_task_queue WHERE issue_id=$1 AND context->>'wakeup_id'=$2 AND status IN ('queued','deferred','dispatched','running','waiting_local_directory'))", issueID, optionalID(old.ID)).Scan(&activeRun); err != nil {
				return out, err
			}
			if activeRun {
				return out, fmt.Errorf("%w: previous run is still active", ErrWakeupConflict)
			}
		}
		if old.Kind == "at" {
			if old.NextFireAt.Valid {
				at := old.NextFireAt.Time
				in.At = &at
			}
			if enable.At != nil {
				in.At = enable.At
			}
			if !old.Enabled && (in.At == nil || !in.At.After(now)) {
				return out, fmt.Errorf("%w: choose a future time", ErrWakeupInput)
			}
		}
	}
	next, err := s.Validate(&in, now)
	if err != nil {
		return out, err
	}
	expiresAt, expirySeconds, err := s.Expiry(&in, now)
	if err != nil {
		return out, err
	}
	onTimeout := pgtype.Text{String: in.OnTimeout, Valid: in.OnTimeout != ""}
	var condition []byte
	var priorChecks string
	if hasWakeupCondition(in.Condition) {
		normalized, hints, e := validateCondition(ctx, tx, issue, in.Condition)
		if e != nil {
			return out, e
		}
		condition, in.EventTypes = normalized, hints
		if !existingID.Valid {
			priorChecks, err = refuseRepeatChecksFinished(ctx, tx, issueID, source, condition)
			if err != nil {
				return out, err
			}
		}
		// The scheduler evaluates the condition on its first tick.
		next = pgtype.Timestamptz{Time: now, Valid: true}
	}
	if err := s.refuseTimerOpenPR(ctx, tx, issueID, in); err != nil {
		return out, err
	}
	// CHE-6968: an agent's time wakeup states what it watches (member creates are exempt).
	missingWatch := false
	if enable == nil && source.Valid && len(in.WatchInputs) == 0 && (in.Kind == "at" || in.Kind == "every" || in.Kind == "cron") {
		switch timeWakeupSkipMode(ctx, q, issue.WorkspaceID) {
		case "block":
			return out, fmt.Errorf("%w: a time wakeup an agent creates must declare what it watches: pass --watch <inputs> or --watch always; %s", ErrWakeupWatchInput, watchInputsAccepted)
		case "warn":
			missingWatch = true
		}
	}
	maxFires := pgtype.Int4{Int32: in.MaxFires, Valid: in.MaxFires > 0}
	if !maxFires.Valid && in.Kind == "event" && in.Mode == "continuous" {
		maxFires = pgtype.Int4{Int32: wakeupDefaultMaxFires, Valid: true}
	}
	agentID, err := wakeupUUID(in.AgentID)
	if err != nil || !agentID.Valid {
		return out, fmt.Errorf("%w: agent_id is required", ErrWakeupInput)
	}
	agent, err := q.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: agentID, WorkspaceID: issue.WorkspaceID})
	if err != nil {
		return out, ErrWakeupAgentNotInvocable
	}
	if err := s.authorize(ctx, q, issue.WorkspaceID, member, agent); err != nil {
		return out, err
	}
	filterAgent, err := wakeupUUID(in.FilterAgentID)
	if err != nil {
		return out, err
	}
	filterTask, err := wakeupUUID(in.FilterTaskID)
	if err != nil {
		return out, err
	}
	filterActor, err := wakeupUUID(in.FilterActorID)
	if err != nil {
		return out, err
	}
	if filterActor.Valid {
		if in.FilterActorType == "member" {
			_, err = q.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{UserID: filterActor, WorkspaceID: issue.WorkspaceID})
		} else {
			_, err = q.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: filterActor, WorkspaceID: issue.WorkspaceID})
		}
		if errors.Is(err, pgx.ErrNoRows) {
			return out, ErrWakeupForbidden
		}
		if err != nil {
			return out, err
		}
	}
	parent, err := wakeupUUID(in.ParentCommentID)
	if err != nil {
		return out, err
	}
	if filterAgent.Valid {
		if _, err = q.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: filterAgent, WorkspaceID: issue.WorkspaceID}); err != nil {
			return out, ErrWakeupForbidden
		}
	}
	if in.Kind != "event" && (len(in.EventTypes) > 0 || filterAgent.Valid || filterTask.Valid) {
		return out, fmt.Errorf("%w: time wakeup cannot contain event filters", ErrWakeupInput)
	}
	if parent.Valid {
		var exists bool
		err = tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM comment WHERE id=$1 AND issue_id=$2 AND deleted_at IS NULL)", parent, issueID).Scan(&exists)
		if err != nil {
			return out, err
		}
		if !exists {
			return out, fmt.Errorf("%w: comment not found", ErrWakeupInput)
		}
	}
	binding, err := wakeupBinding(ctx, q, issue, in, filterActor)
	if err != nil {
		return out, err
	}
	if !guarded && s.askGuardNeeded(in, binding) {
		return out, &wakeupGuardPending{issue: issue, in: in}
	}
	if existingID.Valid {
		old, e := q.LockIssueWakeup(ctx, existingID)
		if e != nil {
			return out, e
		}
		if old.IssueID != issueID || old.WorkspaceID != issue.WorkspaceID {
			return out, pgx.ErrNoRows
		}
		// A default-derived instance runs what its definitions resolve to; a person
		// changes it by editing or overriding the definition, never as a local rule.
		if old.SystemRule.Valid || isDefaultDerivedWakeup(old) {
			return out, ErrWakeupForbidden
		}
		membership, e := q.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{UserID: member, WorkspaceID: issue.WorkspaceID})
		if e != nil {
			return out, ErrWakeupForbidden
		}
		if old.CreatedBy != member && membership.Role != "owner" && membership.Role != "admin" {
			return out, ErrWakeupForbidden
		}
		if enable != nil && old.Enabled {
			if enable.Rearm || enable.At != nil {
				return out, ErrWakeupConflict
			}
			return old, tx.Commit(ctx)
		}
		if err := q.DiscardWakeupReceipts(ctx, old.ID); err != nil {
			return out, err
		}
		if _, err = q.CancelUnstartedWakeupTasks(ctx, util.UUIDToString(old.ID)); err != nil {
			return out, err
		}
	}
	var target db.AgentTaskQueue
	if filterTask.Valid {
		target, err = q.LockWakeupSourceTask(ctx, db.LockWakeupSourceTaskParams{ID: filterTask, IssueID: issueID})
		if errors.Is(err, pgx.ErrNoRows) {
			return out, fmt.Errorf("%w: run does not belong to this issue", ErrWakeupInput)
		}
		if err != nil {
			return out, err
		}
		if filterAgent.Valid && filterAgent != target.AgentID {
			return out, fmt.Errorf("%w: run and agent filters disagree", ErrWakeupInput)
		}
	}
	params := db.CreateIssueWakeupParams{WatchInputs: in.WatchInputs, ID: dbid.NewV7(), WorkspaceID: issue.WorkspaceID, IssueID: issue.ID, AgentID: agent.ID, CreatedBy: member, SourceTaskID: source, ParentCommentID: parent, Instruction: in.Instruction, Kind: in.Kind, Mode: in.Mode, EventTypes: append([]string{}, in.EventTypes...), FilterAgentID: filterAgent, FilterTaskID: filterTask, FilterActorType: pgtype.Text{String: in.FilterActorType, Valid: in.FilterActorType != ""}, FilterActorID: filterActor, IntervalSeconds: pgtype.Int8{Int64: in.IntervalSeconds, Valid: in.IntervalSeconds > 0}, CronExpression: pgtype.Text{String: in.CronExpression, Valid: in.CronExpression != ""}, Timezone: in.Timezone, NextFireAt: next, ExpiresAt: expiresAt, ExpirySeconds: expirySeconds, OnTimeout: onTimeout, Condition: condition, MaxFires: maxFires, Purpose: pgtype.Text{String: in.Purpose, Valid: in.Purpose != ""}, DecisionRequestID: binding}
	if existingID.Valid {
		_, err = tx.Exec(ctx, `UPDATE issue_wakeup SET agent_id=$2,created_by=$3,source_task_id=$4,parent_comment_id=$5,instruction=$6,kind=$7,mode=$8,event_types=$9,filter_agent_id=$10,filter_task_id=$11,interval_seconds=$12,cron_expression=$13,timezone=$14,next_fire_at=$15,filter_actor_type=$16,filter_actor_id=$17,expires_at=$18,expiry_seconds=$19,on_timeout=$20,timed_out_at=NULL,condition=$21,max_fires=$22,purpose=$23,decision_request_id=$24,watch_inputs=$25,workflow_step=CASE WHEN $4::uuid IS NOT NULL THEN (SELECT i.status FROM issue i WHERE i.id=issue_wakeup.issue_id) END,condition_state='',fire_count=0,paused_reason=NULL,enabled=true,disabled_at=NULL,revision=revision+1,last_task_id=NULL,last_error=NULL,updated_at=now() WHERE id=$1`, existingID, params.AgentID, member, source, parent, in.Instruction, in.Kind, in.Mode, params.EventTypes, filterAgent, filterTask, params.IntervalSeconds, params.CronExpression, in.Timezone, next, params.FilterActorType, filterActor, expiresAt, expirySeconds, onTimeout, condition, maxFires, params.Purpose, binding, in.WatchInputs)
		if err == nil {
			out, err = q.LockIssueWakeup(ctx, existingID)
		}
	} else {
		out, err = q.CreateIssueWakeup(ctx, params)
	}
	if err != nil {
		return out, err
	}
	if len(out.Condition) > 0 && conditionFiresOnChange(out.Condition) {
		out.ConditionState = priorChecks
		if err := s.baselineCondition(ctx, tx, q, out, now); err != nil {
			return out, err
		}
		out, err = q.LockIssueWakeup(ctx, out.ID)
		if err != nil {
			return out, err
		}
	}
	var activities []wakeupActivity
	if !existingID.Valid || enable != nil {
		actorType, actorID := "member", member
		if source.Valid {
			var agentID pgtype.UUID
			if e := tx.QueryRow(ctx, "SELECT agent_id FROM agent_task_queue WHERE id=$1", source).Scan(&agentID); e == nil && agentID.Valid {
				actorType, actorID = "agent", agentID
			}
		}
		action := wakeupActivityCreated
		if enable != nil {
			action = wakeupActivityEnabled
		}
		act, e := recordWakeupActivity(ctx, q, out, action, actorType, actorID, nil)
		if e != nil {
			return out, e
		}
		activities = append(activities, act)
		if missingWatch {
			missing, e := recordWakeupActivity(ctx, q, out, wakeupActivityWatchMissing, actorType, actorID, map[string]any{"wakeup_id": util.UUIDToString(out.ID), "missing": "--watch", "reason": "an agent time wakeup must declare --watch <inputs> or --watch always in block mode"})
			if e != nil {
				return out, e
			}
			activities = append(activities, missing)
		}
	}
	// Subscribe and inspect the concrete source under the same row lock. This
	// closes the already-terminal race even if the caller exits immediately.
	if filterTask.Valid && slices.Contains([]string{"completed", "failed", "cancelled"}, target.Status) && slices.Contains(in.EventTypes, eventcontract.TaskEvent(target.Status)) {
		payload, _ := json.Marshal(map[string]any{
			"event_id": util.UUIDToString(target.ID) + ":" + target.Status, "event_type": eventcontract.TaskEvent(target.Status), "version": 1,
			"occurred_at": target.CompletedAt, "observed_at": now, "registration_snapshot": true,
			"workspace_id": util.UUIDToString(issue.WorkspaceID), "issue_id": util.UUIDToString(issue.ID),
			"task_id": util.UUIDToString(target.ID), "source_task_id": util.UUIDToString(target.ID), "status": target.Status,
			"agent_id": util.UUIDToString(target.AgentID), "actor_type": "agent", "actor_id": util.UUIDToString(target.AgentID),
			"retry_of_task_id": target.RetryOfTaskID, "rerun_of_task_id": target.RerunOfTaskID,
		})
		_, err = q.RecordWakeupReceipt(ctx, db.RecordWakeupReceiptParams{ID: dbid.NewV7(), WakeupID: out.ID, Revision: out.Revision, EventKey: util.UUIDToString(target.ID) + ":" + target.Status, EventType: "task." + target.Status, Payload: payload})
		if err != nil {
			return out, err
		}
		if out.Mode == "once" {
			out.Enabled = false
			err = q.AdvanceIssueWakeup(ctx, db.AdvanceIssueWakeupParams{ID: out.ID, Enabled: false})
			if err != nil {
				return out, err
			}
		}
	}
	// An event the creating run's window already holds fires the rule now
	// instead of waiting for a second one (CHE-12368).
	if backfilled, err := s.backfillMissedEvents(ctx, tx, out, source); err != nil {
		return out, err
	} else if backfilled > 0 && out.Mode == "once" && out.Enabled {
		out.Enabled = false
		if err := q.AdvanceIssueWakeup(ctx, db.AdvanceIssueWakeupParams{ID: out.ID, Enabled: false}); err != nil {
			return out, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return out, err
	}
	s.publishWakeupActivities(activities...)
	return out, nil
}

func (s *IssueWakeupService) authorize(ctx context.Context, q *db.Queries, ws, member pgtype.UUID, a db.Agent) error {
	if !member.Valid {
		return ErrWakeupForbidden
	}
	if _, err := q.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{UserID: member, WorkspaceID: ws}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrWakeupForbidden
		}
		return err
	}
	if a.ArchivedAt.Valid || !a.RuntimeID.Valid || !CanMemberInvokeAgent(ctx, q, a, member, ws) {
		return ErrWakeupAgentNotInvocable
	}
	return nil
}

// authorizeRun is authorize plus the private-project rule every issue run
// obeys (guardRunProjectAccess): the rule's creator and the agent's owner must
// both still see the issue's project.
func (s *IssueWakeupService) authorizeRun(ctx context.Context, q *db.Queries, issue db.Issue, member pgtype.UUID, a db.Agent) error {
	if err := s.authorize(ctx, q, issue.WorkspaceID, member, a); err != nil {
		return err
	}
	if err := s.Tasks.guardRunProjectAccess(ctx, issue, a, member, member); err != nil {
		if errors.Is(err, ErrProjectAccessDenied) {
			return ErrWakeupForbidden
		}
		return err
	}
	return nil
}

// Tick uses the existing scheduler lease. Each config has a row lock as well,
// so a manual retry or a second server cannot dispatch the same receipt twice.
func (s *IssueWakeupService) Tick(ctx context.Context) error {
	if err := s.backfillBlockerRules(ctx); err != nil {
		return err
	}
	return s.tick(ctx, nil)
}

// TickWorkspaces is one Tick pass over the given workspaces' ready wakeups.
// Tests use it: packages run concurrently against one database, and an
// unscoped pass would dispatch — and consume the pending receipts of — rules
// another package's test is still asserting on.
func (s *IssueWakeupService) TickWorkspaces(ctx context.Context, workspaceIDs ...pgtype.UUID) error {
	if len(workspaceIDs) == 0 {
		return nil
	}
	return s.tick(ctx, workspaceIDs)
}

// Scheduler pass limits. A pass used to visit a single batch of 100 rules, so
// with more ready rules than that a status change waited several passes
// (minutes) behind condition checks that had nothing new (MUL-7933, #9139).
// A pass now keeps taking batches until both lanes are drained or a limit is
// hit. The scheduler runs its jobs one after another, so the pass stops well
// inside the job's 45s run timeout and leaves the rest of the 30s scheduler
// tick to the other jobs; one dispatch is itself capped at 2s.
const (
	wakeupTickBatch = 100
	// At most this many rules of a batch come from the input lane; the due
	// lane fetches the rest.
	wakeupTickInputShare = 50
	wakeupTickBudget     = 15 * time.Second
	// While the due lane still has work, the input lane may spend at most
	// this much of the pass, so slow inputs cannot starve schedules,
	// deadlines and condition checks. Either lane uses the whole budget once
	// the other is drained.
	wakeupTickInputBudget = wakeupTickBudget / 2
	wakeupTickMaxRules    = 1500
	// A pending input the scheduler could act on that is older than this is
	// logged as a warning. Inputs a run holds are reported separately.
	wakeupPendingWarnAge = 2 * time.Minute
)

// tickLimits are a pass's limits; zero fields take the defaults above. Tests
// shrink them, and beforeDispatch lets a test make a dispatch slow.
type tickLimits struct {
	budget, inputBudget time.Duration
	beforeDispatch      func(db.IssueWakeup)
}

// tick dispatches ready wakeups; nil workspaceIDs means every workspace.
//
// Two lanes feed the pass: rules with unprocessed inputs (an event, a
// condition hint, "wake now") and rules whose schedule, deadline or condition
// check is due. Dispatches alternate between the lanes, and the input lane's
// time is capped while due work remains. Each rule is visited at most once.
func (s *IssueWakeupService) tick(ctx context.Context, workspaceIDs []pgtype.UUID) error {
	return s.tickWith(ctx, workspaceIDs, tickLimits{})
}

func (s *IssueWakeupService) tickWith(ctx context.Context, workspaceIDs []pgtype.UUID, lim tickLimits) error {
	if lim.budget <= 0 {
		lim.budget = wakeupTickBudget
	}
	if lim.inputBudget <= 0 {
		lim.inputBudget = wakeupTickInputBudget
	}
	start := time.Now()
	// Receipts are operational evidence, not the run history. Match the existing
	// event telemetry's seven-day retention; never expire unprocessed inputs.
	cleanupCtx, cleanupCancel := context.WithTimeout(ctx, 2*time.Second)
	_, cleanupErr := s.Tasks.Queries.DeleteExpiredWakeupReceipts(cleanupCtx, pgtype.Timestamptz{Time: time.Now().Add(-7 * 24 * time.Hour), Valid: true})
	cleanupCancel()
	// Reservations only count for an hour; sweep old ones a bounded batch a pass.
	pruneCtx, pruneCancel := context.WithTimeout(ctx, 2*time.Second)
	pruneErr := pruneWakeupAggregateReservations(pruneCtx, s.Tasks.Queries, time.Now())
	pruneCancel()
	// Scoped events captured in the outbox become receipts before due rules are
	// dispatched, so an instance created now can run in this same pass. Inputs past
	// retention expire first; the drain never claims them. The drain has its own
	// budget so it cannot use up the pass.
	scopedPruneCtx, scopedPruneCancel := context.WithTimeout(ctx, 2*time.Second)
	scopedPruneErr := s.pruneScopedEvents(scopedPruneCtx, time.Now())
	scopedPruneCancel()
	drainCtx, drainCancel := context.WithTimeout(ctx, 10*time.Second)
	drainErr := s.drainScopedEvents(drainCtx, workspaceIDs)
	drainCancel()
	// The activation sweep has its own budget too: one batch of one definition.
	sweepCtx, sweepCancel := context.WithTimeout(ctx, 10*time.Second)
	sweepErr := s.sweepDefinitions(sweepCtx, workspaceIDs)
	sweepCancel()
	var errs []error
	if err := s.resumeWeeklyGuardWakeups(ctx, workspaceIDs); err != nil {
		errs = append(errs, fmt.Errorf("resume weekly-guard wakeups: %w", err))
	}
	if drainErr != nil {
		errs = append(errs, fmt.Errorf("drain scoped wakeup events: %w", drainErr))
	}
	if sweepErr != nil {
		errs = append(errs, fmt.Errorf("sweep wakeup definitions: %w", sweepErr))
	}
	if scopedPruneErr != nil {
		errs = append(errs, fmt.Errorf("prune scoped wakeup events: %w", scopedPruneErr))
	}
	if err := s.queueNextTurnPREvents(ctx, workspaceIDs); err != nil {
		errs = append(errs, fmt.Errorf("queue next-turn PR events: %w", err))
	}
	if cleanupErr != nil {
		errs = append(errs, fmt.Errorf("expire wakeup receipts: %w", cleanupErr))
	}
	if pruneErr != nil {
		errs = append(errs, fmt.Errorf("prune wakeup aggregate reservations: %w", pruneErr))
	}
	// claimed holds every rule visited or queued in this pass. Never nil:
	// "id = ANY(NULL)" is NULL and would exclude every rule.
	claimed := []pgtype.UUID{}
	inputVisited, dueVisited := s.visitedIDs(false), s.visitedIDs(true)
	isClaimed := map[pgtype.UUID]bool{}
	claim := func(rows []db.IssueWakeup) {
		for _, w := range rows {
			claimed = append(claimed, w.ID)
			isClaimed[w.ID] = true
		}
	}
	var inputQ, dueQ []db.IssueWakeup
	// dueList holds the due lane's rules for the whole pass, oldest first. It
	// is read once, on first use: scanning again for every batch repeated the
	// whole due scan several times per pass (MUL-11136).
	var dueList []db.IssueWakeup
	dueRead := false
	inputDrained, dueDrained := false, false
	var inputSpent time.Duration
	inputs, due := 0, 0
	stop := "drained"
	inputTurn := true
	for {
		if ctx.Err() != nil {
			return errors.Join(append(errs, ctx.Err())...)
		}
		if time.Since(start) >= lim.budget {
			stop = "time_budget"
			break
		}
		if inputs+due >= wakeupTickMaxRules {
			stop = "rule_cap"
			break
		}
		room := wakeupTickMaxRules - len(claimed)
		if len(inputQ) == 0 && !inputDrained && room > 0 {
			limit := min(wakeupTickInputShare, room)
			rows, err := s.Tasks.Queries.ListInputWakeups(ctx, db.ListInputWakeupsParams{WorkspaceIds: workspaceIDs, SkipIds: claimed, VisitedIds: inputVisited, RowLimit: int32(limit)})
			if err != nil {
				return errors.Join(append(errs, err)...)
			}
			if s.renewVisited(false, rows) {
				inputVisited = nil
			}
			inputDrained = len(rows) < limit
			inputQ = rows
			claim(rows)
			room -= len(rows)
		}
		if len(dueQ) == 0 && !dueDrained && room > 0 {
			if !dueRead {
				// The due scan only nominates rules, so it may lag primary.
				// Dispatch locks each rule on primary and decides from that
				// row, as it already must for a rule that changes between the
				// scan and its turn in the pass: one already advanced is no
				// longer due and does not fire again. A rule created, changed
				// or newly due after the scan waits for the next pass, so it is
				// late by the replication lag or by at most one pass.
				rows, err := dbreader.Read(ctx, s.Tasks.readSelector(), dbreader.BusinessWakeupDueScan, dbreader.EventualConsistency,
					func(ctx context.Context, q *db.Queries) ([]db.IssueWakeup, error) {
						return q.ListDueWakeups(ctx, db.ListDueWakeupsParams{WorkspaceIds: workspaceIDs, SkipIds: claimed, VisitedIds: dueVisited, RowLimit: wakeupTickMaxRules})
					})
				if err != nil {
					return errors.Join(append(errs, err)...)
				}
				if s.renewVisited(true, rows) {
					dueVisited = nil
				}
				dueList, dueRead = rows, true
			}
			// Rules leave the list a batch at a time, as when each batch was
			// its own scan: until its batch comes up, a due rule that also has
			// inputs can still be taken by the input lane, and is then skipped
			// here. A full list that runs out has filled the rule cap.
			limit := min(wakeupTickBatch-len(inputQ), room)
			for len(dueQ) < limit && len(dueList) > 0 {
				if w := dueList[0]; !isClaimed[w.ID] {
					dueQ = append(dueQ, w)
				}
				dueList = dueList[1:]
			}
			claim(dueQ)
			dueDrained = len(dueList) == 0
		}
		// Due work is left while the lane has queued rules or can still fetch.
		dueLeft := len(dueQ) > 0 || (!dueDrained && wakeupTickMaxRules > len(claimed))
		inputAllowed := len(inputQ) > 0 && (inputSpent < lim.inputBudget || !dueLeft)
		var w db.IssueWakeup
		fromInput := false
		switch {
		case inputAllowed && (inputTurn || len(dueQ) == 0):
			w, inputQ, fromInput = inputQ[0], inputQ[1:], true
		case len(dueQ) > 0:
			w, dueQ = dueQ[0], dueQ[1:]
		default:
			// Both lanes are empty: drained, or out of room under the cap.
			if !inputDrained || !dueDrained {
				stop = "rule_cap"
			}
			return s.finishTick(ctx, workspaceIDs, start, inputs, due, stop, errs)
		}
		inputTurn = !fromInput
		began := time.Now()
		if lim.beforeDispatch != nil {
			lim.beforeDispatch(w)
		}
		errs = append(errs, s.dispatchFromTick(ctx, w)...)
		if fromInput {
			inputs++
			inputSpent += time.Since(began)
		} else {
			due++
		}
	}
	return s.finishTick(ctx, workspaceIDs, start, inputs, due, stop, errs)
}

// finishTick logs a global pass and returns its errors.
func (s *IssueWakeupService) finishTick(ctx context.Context, workspaceIDs []pgtype.UUID, start time.Time, inputs, due int, stop string, errs []error) error {
	if stop == "drained" {
		// Every ready rule was visited: the next pass starts from the usual order.
		s.scanVisited.Lock()
		s.scanVisited.input, s.scanVisited.due = nil, nil
		s.scanVisited.Unlock()
	}
	if workspaceIDs == nil {
		s.logTick(ctx, start, inputs, due, stop, len(errs))
	}
	return errors.Join(errs...)
}

// dispatchFromTick dispatches one rule for a scheduler pass and records the
// outcome on the rule.
func (s *IssueWakeupService) dispatchFromTick(ctx context.Context, w db.IssueWakeup) []error {
	var errs []error
	// A rule still in the deferral its last dispatch reached has nothing new to
	// evaluate (CHE-12223): skip the dispatch, write nothing.
	if s.deferredHeld(ctx, w) {
		s.markVisited(w.ID)
		return nil
	}
	// Outcome writes must not turn a busy rule row into another batch-wide
	// wait. Use the batch context, not dispatch's expired per-rule context.
	s.deferredGate.take(w.ID)
	dispatch := s.dispatch
	if w.SystemRule.Valid {
		dispatch = s.dispatchSystem
	}
	switch w.SystemRule.String {
	case SystemRuleWorkflowEdges:
		dispatch = s.dispatchWorkflowEdges
	case SystemRulePRMergeOwed:
		dispatch = s.dispatchPRMergeOwed
	}
	if err := dispatch(ctx, w); err != nil {
		// The refusal rolled the dispatch back, and its deferral record with it.
		err = s.Tasks.recordStageRefusal(ctx, err)
		// CHE-6193: a run guard's refusal disables the rule once; it is a
		// guard block, not a failure, so nothing else is recorded for it.
		disabled := false
		if reason := guardBlockReason(err); reason != "" && w.SystemRule.String != SystemRulePRMergeOwed {
			var derr error
			if disabled, derr = s.disableGuardBlocked(ctx, w, reason); derr != nil {
				errs = append(errs, fmt.Errorf("disable guard-blocked wakeup %s: %w", util.UUIDToString(w.ID), derr))
			}
		}
		// A busy counter is a hold, not a failure: record why, report no error.
		if !disabled && !errors.Is(err, errAggregateCounterBusy) {
			errs = append(errs, fmt.Errorf("wakeup %s: %w", util.UUIDToString(w.ID), err))
		}
		// A pr_merge_owed attempt records its own failure, fenced by the row's
		// (id, revision); an id-only note here could write a newer generation.
		if !disabled && w.SystemRule.String != SystemRulePRMergeOwed {
			outcomeCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
			reason := err.Error()
			if IsProjectInactive(err) {
				reason = ErrProjectInactive.Error()
			}
			_ = s.Tasks.Queries.NoteWakeupFailure(outcomeCtx, db.NoteWakeupFailureParams{ID: w.ID, LastError: pgtype.Text{String: truncateForSummary(reason, 500), Valid: true}})
			cancel()
		}
	}
	// Scan the rule last in the next pass, so one noisy issue cannot monopolize
	// capped passes. This is in memory: an unchanged held rule writes no row
	// (CHE-12223).
	s.markVisited(w.ID)
	if len(errs) == 0 && len(w.WatchInputs) > 0 {
		s.rememberDeferral(w)
	} else {
		s.deferredGate.take(w.ID)
	}
	return errs
}

// wakeupScanVisitedMax bounds the in-memory visited set; past it the set resets.
const wakeupScanVisitedMax = 20000

func (s *IssueWakeupService) visitedSet(due bool) *map[pgtype.UUID]struct{} {
	if due {
		return &s.scanVisited.due
	}
	return &s.scanVisited.input
}

func (s *IssueWakeupService) visitedIDs(due bool) []pgtype.UUID {
	s.scanVisited.Lock()
	defer s.scanVisited.Unlock()
	set := *s.visitedSet(due)
	out := make([]pgtype.UUID, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	return out
}

// renewVisited starts a new rotation for a lane. Visited rules sort after the
// unvisited ones, so a batch whose first row is already visited means no
// unvisited candidate is left: the lane has been through every rule. Without
// this the set would grow until it held every candidate and the scan order
// would fall back to the same updated_at prefix on every pass.
func (s *IssueWakeupService) renewVisited(due bool, batch []db.IssueWakeup) bool {
	if len(batch) == 0 {
		return false
	}
	s.scanVisited.Lock()
	defer s.scanVisited.Unlock()
	set := s.visitedSet(due)
	if _, ok := (*set)[batch[0].ID]; !ok {
		return false
	}
	*set = nil
	return true
}

func (s *IssueWakeupService) markVisited(id pgtype.UUID) {
	s.scanVisited.Lock()
	defer s.scanVisited.Unlock()
	for _, set := range []*map[pgtype.UUID]struct{}{&s.scanVisited.input, &s.scanVisited.due} {
		if *set == nil || len(*set) >= wakeupScanVisitedMax {
			*set = map[pgtype.UUID]struct{}{}
		}
		(*set)[id] = struct{}{}
	}
}

// logTick reports one global pass: how many rules each lane visited, how long
// the pass took and why it stopped, plus the age of the oldest input the
// scheduler could act on and how many inputs a run is holding. It logs at
// warn level when a limit cut the pass short, a dispatch failed, an
// actionable input has waited longer than wakeupPendingWarnAge, or the
// pending scan could not finish (pending_scan=incomplete: the age may be
// missing or too young, so silence must not be read as "no backlog").
// Held inputs never warn on their own.
func (s *IssueWakeupService) logTick(ctx context.Context, start time.Time, inputs, due int, stop string, failures int) {
	attrs := []any{"input_rules", inputs, "due_rules", due, "duration_ms", time.Since(start).Milliseconds(), "stopped", stop, "failures", failures}
	level := slog.LevelInfo
	if stop != "drained" || failures > 0 {
		level = slog.LevelWarn
	}
	pendingCtx, cancel := context.WithTimeout(ctx, wakeupPendingScanBudget)
	pending, err := s.pendingInputs(pendingCtx, nil, wakeupPendingScanPage)
	cancel()
	attrs = append(attrs, "held_inputs", pending.Held)
	if err != nil {
		attrs = append(attrs, "pending_scan", "incomplete", "pending_scan_error", err.Error())
		level = slog.LevelWarn
	} else {
		attrs = append(attrs, "pending_scan", "complete")
	}
	if age, ok := pending.age(time.Now()); ok {
		attrs = append(attrs, "oldest_ready_input_age_s", int64(age.Seconds()))
		if age > wakeupPendingWarnAge {
			level = slog.LevelWarn
		}
	}
	slog.Log(ctx, level, "issue wakeup dispatch pass", attrs...)
}

// The pending scan reads every group of unprocessed inputs, a page at a time,
// within this budget. A scan that runs out of it reports itself incomplete.
const (
	wakeupPendingScanBudget = 3 * time.Second
	wakeupPendingScanPage   = 1000
)

// pendingInputSummary splits unprocessed inputs into those a run is holding
// on purpose and the backlog the scheduler could act on.
type pendingInputSummary struct {
	OldestReady pgtype.Timestamptz
	Held        int
}

// age is how long the oldest actionable input has waited, if there is one.
func (p pendingInputSummary) age(now time.Time) (time.Duration, bool) {
	if !p.OldestReady.Valid {
		return 0, false
	}
	return now.Sub(p.OldestReady.Time), true
}

// pendingInputs classifies every unprocessed input the way dispatch treats
// it (see ListPendingWakeupInputGroups), paging until the groups run out. For
// a platform rule an input is held only while a run of the issue's current
// target agent, run as the person the platform rule's run would run as, waits
// to start: the same check dispatchSystem makes before keeping its inputs.
//
// On an error, including ctx running out, it returns what it read so far
// with the error: the summary is then a lower bound, not the answer.
func (s *IssueWakeupService) pendingInputs(ctx context.Context, workspaceIDs []pgtype.UUID, pageSize int) (pendingInputSummary, error) {
	var out pendingInputSummary
	q := s.Tasks.Queries
	systemWaiting := map[pgtype.UUID]bool{}
	params := db.ListPendingWakeupInputGroupsParams{WorkspaceIds: workspaceIDs, PageSize: int32(pageSize)}
	for {
		groups, err := q.ListPendingWakeupInputGroups(ctx, params)
		if err != nil {
			return out, fmt.Errorf("list pending wakeup inputs: %w", err)
		}
		for _, g := range groups {
			held := g.Reserved || g.OwnClaimed || g.UserWaiting
			if !held && g.SystemRule {
				waiting, known := systemWaiting[g.IssueID]
				if !known {
					if waiting, err = s.systemRuleRunWaiting(ctx, q, g.IssueID); err != nil {
						return out, fmt.Errorf("resolve platform rule target: %w", err)
					}
					systemWaiting[g.IssueID] = waiting
				}
				held = waiting
			}
			switch {
			case held:
				out.Held += int(g.Inputs)
			case !out.OldestReady.Valid || g.Oldest.Time.Before(out.OldestReady.Time):
				out.OldestReady = g.Oldest
			}
		}
		if len(groups) < pageSize {
			return out, nil
		}
		last := groups[len(groups)-1]
		params.AfterOldest, params.AfterWakeupID, params.AfterReserved = last.Oldest, last.WakeupID, last.Reserved
	}
}

// systemRuleRunWaiting reports whether a platform rule on the issue would
// keep its inputs for a run waiting to start (dispatchSystem's hasWaitingRun).
func (s *IssueWakeupService) systemRuleRunWaiting(ctx context.Context, q *db.Queries, issueID pgtype.UUID) (bool, error) {
	issue, err := q.GetIssue(ctx, issueID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	target, err := resolveWakeTarget(ctx, q, issue)
	if err != nil || !target.Agent.ID.Valid {
		return false, err
	}
	runAs, err := s.childDoneRunAs(ctx, issue, target.Agent)
	if err != nil {
		return false, err
	}
	return hasWaitingRun(ctx, q, issue.ID, target.Agent.ID, runAs.UserID)
}

func (s *IssueWakeupService) dispatch(ctx context.Context, prev db.IssueWakeup) error {
	if held, err := s.settleInactiveProject(ctx, prev); held || err != nil {
		return err
	}
	// A rule gets at most two seconds including credentials and SQL. Lock waits
	// below are shorter: even 100 contended rules consume only ~5s of the 45s
	// batch budget, leaving time to dispatch unrelated issues.
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	// Resolve optional connected-app credentials before taking database locks.
	candidate, readErr := s.Tasks.Queries.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: prev.AgentID, WorkspaceID: prev.WorkspaceID})
	if readErr != nil && !errors.Is(readErr, pgx.ErrNoRows) {
		return readErr
	}
	var overlay runtimeMCPOverlayData
	if candidate.ID.Valid && s.authorize(ctx, s.Tasks.Queries, prev.WorkspaceID, prev.CreatedBy, candidate) == nil {
		built, err := s.Tasks.buildRuntimeMCPOverlay(ctx, prev.CreatedBy, candidate)
		if err != nil {
			return err
		}
		overlay = built
	}
	tx, err := s.Tasks.TxStarter.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, "SET LOCAL lock_timeout = '50ms'"); err != nil {
		return err
	}
	q := s.Tasks.Queries.WithTx(tx)
	// The workspace row comes first, as in the pause and resume writers, and the
	// pause is read under that lock so it cannot change before the enqueue below.
	pauseState, err := q.WorkspaceWakeupsPausedShared(ctx, prev.WorkspaceID)
	if err != nil {
		return err
	}
	var fenced bool
	if candidate.ID.Valid {
		if err := tx.QueryRow(ctx, "SELECT lock_task_owner_rows($1,$2,$3)", candidate.ID, prev.IssueID, candidate.RuntimeID).Scan(&fenced); err != nil {
			return err
		}
		if !fenced {
			return pgx.ErrNoRows
		}
	} else {
		if _, err = q.LockWorkspaceForChatSessionCreate(ctx, prev.WorkspaceID); err != nil {
			return err
		}
	}
	issue, err := q.LockWakeupIssue(ctx, prev.IssueID)
	if errors.Is(err, pgx.ErrNoRows) {
		return qCleanupMissingWakeup(ctx, tx, prev.ID)
	}
	if err != nil {
		return err
	}
	w, err := q.LockIssueWakeup(ctx, prev.ID)
	if err != nil {
		return err
	}
	if w.Revision != prev.Revision {
		return tx.Commit(ctx)
	}
	if pauseState.Paused {
		held, err := settlePaused(ctx, tx, q, w)
		if err != nil {
			return err
		}
		if held {
			return tx.Commit(ctx)
		}
	}
	if err := dropLateIfResumed(ctx, q, w, pauseState); err != nil {
		return err
	}
	// A self-wakeup (aimed at the agent whose run created it) left behind by a
	// reassignment follows the issue to its current agent (CHE-12142). This runs
	// before any decision about the old target (archived, unauthorized, a queued
	// or pending run of it). Wakeups aimed at another agent, observers and
	// wakeups of an earlier workflow step keep their target.
	if cancelled, moved, err := s.followReassignedAssignee(ctx, q, tx, issue, w); err != nil {
		return err
	} else if moved {
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		s.publishWithdrawn(ctx, cancelled)
		return nil
	}
	// A default-derived instance runs the configuration its rule resolves to
	// now; one whose rule moved or stopped does not run in this pass.
	var custom *builtinWakeup
	var current wakeTarget
	if isDefaultDerivedWakeup(w) {
		var verdict customVerdict
		var withdrawn []db.AgentTaskQueue
		if custom, current, verdict, withdrawn, err = s.customGate(ctx, tx, q, issue, w); err != nil {
			return err
		}
		if verdict != customRun {
			if err := tx.Commit(ctx); err != nil {
				return err
			}
			s.publishWithdrawn(ctx, withdrawn)
			return nil
		}
		if !w.Enabled {
			// At rest: ended, paused or retired. Nothing it holds can run.
			if err := q.DiscardWakeupReceipts(ctx, w.ID); err != nil {
				return err
			}
			return tx.Commit(ctx)
		}
		if current.Refused != "" {
			// Its target is gone or no longer allowed for the rule's author: no
			// run, the facts are dropped and the refusal is on the timeline. The
			// rule itself stays on; an edit or a restored permission resumes it.
			refusal, err := recordWakeupActivity(ctx, q, w, wakeupActivityTriggered, "system", pgtype.UUID{}, map[string]any{"rule": w.DefaultRuleKey.String, "outcome": current.Refused})
			if err != nil {
				return err
			}
			if err := q.DiscardWakeupReceipts(ctx, w.ID); err != nil {
				return err
			}
			if err := tx.Commit(ctx); err != nil {
				return err
			}
			s.publishWakeupActivities(refusal)
			return nil
		}
	}
	active, err := wakeupIssueActive(ctx, q, issue)
	if err != nil {
		return err
	}
	// A waiver follow-up check runs after release, when its issue is usually done.
	closedReason := "Wakeup disabled: issue closed or permission unavailable"
	if w.FollowupInstanceID.Valid {
		active = true
		recorded, err := waiverFollowupRecorded(ctx, tx, w)
		if err != nil {
			return err
		}
		if recorded {
			active, closedReason = false, "Wakeup disabled: its follow-up result is recorded"
		}
	}
	agent, err := q.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: w.AgentID, WorkspaceID: w.WorkspaceID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if agent.ID.Valid && agent.RuntimeID != candidate.RuntimeID {
		return tx.Commit(ctx)
	}
	authErr := s.authorizeRun(ctx, q, issue, w.CreatedBy, agent)
	if w.DisabledAt.Valid || !active || authErr != nil {
		if authErr != nil && !errors.Is(authErr, ErrWakeupForbidden) {
			return authErr
		}
		_, err = tx.Exec(ctx, "UPDATE issue_wakeup SET enabled=false,disabled_at=COALESCE(disabled_at,now()),last_error=$2 WHERE id=$1", w.ID, closedReason)
		if err != nil {
			return err
		}
		if err := q.DiscardWakeupReceipts(ctx, w.ID); err != nil {
			return err
		}
		if _, err = q.CancelUnstartedWakeupTasks(ctx, util.UUIDToString(w.ID)); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	if _, err = tx.Exec(ctx, "UPDATE issue_wakeup_receipt SET processed_at=now() WHERE wakeup_id=$1 AND revision<>$2 AND processed_at IS NULL", w.ID, w.Revision); err != nil {
		return err
	}
	var now time.Time
	if err := tx.QueryRow(ctx, "SELECT now()").Scan(&now); err != nil {
		return err
	}
	next := w.NextFireAt
	enabled := w.Enabled
	if w.Mode == "once" && w.LastTaskID.Valid {
		if err := q.DiscardWakeupReceipts(ctx, w.ID); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	// Timeline entries are written with the rule's changes and published only
	// once they commit.
	var activities []wakeupActivity
	var polled []db.AgentTaskQueue // queued merge runs the condition poll withdrew
	commit := func() error {
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		s.publishWakeupActivities(activities...)
		s.publishWithdrawn(ctx, polled)
		return nil
	}
	note := func(action string, details map[string]any) error {
		a, err := recordWakeupActivity(ctx, q, w, action, "system", pgtype.UUID{}, details)
		if err == nil {
			activities = append(activities, a)
		}
		return err
	}
	markTimedOut := func() error {
		if err := q.MarkWakeupTimedOut(ctx, w.ID); err != nil {
			return err
		}
		return note(wakeupActivityTimedOut, map[string]any{"woke": w.Kind == "event" && w.OnTimeout.String == "wake"})
	}
	// A consumed once instance of a custom rule rests as ended, so no later
	// configuration edit can rearm it (customInstanceEnded).
	endCustomOnce := func() error {
		if custom == nil || systemWakeupPaused(w) {
			return nil
		}
		return q.PauseIssueWakeup(ctx, db.PauseIssueWakeupParams{ID: w.ID, PausedReason: pgtype.Text{String: wakeupPausedMaxFires, Valid: true}})
	}
	deferring := custom != nil && custom.customDefers()
	if custom != nil {
		if stop, err := customPrecheck(ctx, q, issue, w, custom, note); err != nil {
			return err
		} else if stop {
			return commit()
		}
	}
	// Reaching the deadline ends the rule. Inputs captured before it still
	// dispatch; an event rule may also wake the target once to handle the
	// missed deadline.
	timedOut := w.Enabled && w.ExpiresAt.Valid && !w.ExpiresAt.Time.After(now)
	if timedOut {
		enabled = false
		next = pgtype.Timestamptz{}
		if w.Kind == "event" && w.OnTimeout.String == "wake" {
			deadline := w.ExpiresAt.Time.UTC().Format(time.RFC3339)
			payload, _ := json.Marshal(map[string]any{"expires_at": deadline, "event_types": w.EventTypes,
				"note": "The deadline passed before a subscribed event arrived. Read current state, then escalate, extend or stop."})
			if _, err = q.RecordWakeupReceipt(ctx, db.RecordWakeupReceiptParams{ID: dbid.NewV7(), WakeupID: w.ID, Revision: w.Revision, EventKey: "timeout:" + deadline, EventType: wakeupTimeoutEventType, Payload: payload}); err != nil {
				return err
			}
		}
	}
	// A condition rule turns its hint events and scheduled checks into at most
	// one condition.met input; a rule that ended only drops the hints.
	if len(w.Condition) > 0 {
		if w.Enabled && !timedOut {
			if next, polled, err = s.pollCondition(ctx, tx, q, w, now); err != nil {
				return err
			}
		} else if _, _, _, err = consumeConditionHints(ctx, tx, w.ID); err != nil {
			return err
		}
	}
	if w.Enabled && !timedOut && w.Kind != "event" && next.Valid && !next.Time.After(now) {
		planned := next.Time
		switch w.Kind {
		case "at":
			enabled = false
			next = pgtype.Timestamptz{}
		case "every":
			step := time.Duration(w.IntervalSeconds.Int64) * time.Second
			planned = planned.Add(now.Sub(planned) / step * step)
			next.Time = planned.Add(step)
		case "cron":
			next.Time, err = NextOccurrenceAfterUTC(w.CronExpression.String, w.Timezone, now)
			if err != nil {
				return err
			}
			if next.Time.IsZero() {
				enabled = false
				next.Valid = false
			}
		}
		payload, _ := json.Marshal(map[string]any{"planned_at": planned.UTC().Format(time.RFC3339), "kind": w.Kind})
		var latest db.IssueWakeupReceipt
		latest, err = q.RecordWakeupReceipt(ctx, db.RecordWakeupReceiptParams{ID: dbid.NewV7(), WakeupID: w.ID, Revision: w.Revision, EventKey: planned.UTC().Format(time.RFC3339Nano), EventType: "time.due", Payload: payload})
		if err == nil {
			// CHE-6968: the slot that replaces a deferred one inherits its mark,
			// so the deferral outlives the interval (6h window, off replay).
			_, err = tx.Exec(ctx, `UPDATE issue_wakeup_receipt SET payload = payload || jsonb_build_object('deferred_at', (
				SELECT min(o.payload->>'deferred_at') FROM issue_wakeup_receipt o
				WHERE o.wakeup_id=$1 AND o.event_type='time.due' AND o.processed_at IS NULL AND o.id<>$2 AND o.payload ? 'deferred_at'))
				WHERE id=$2 AND EXISTS (SELECT 1 FROM issue_wakeup_receipt o
				WHERE o.wakeup_id=$1 AND o.event_type='time.due' AND o.processed_at IS NULL AND o.id<>$2 AND o.payload ? 'deferred_at')`, w.ID, latest.ID)
		}
		if err == nil {
			_, err = tx.Exec(ctx, "DELETE FROM issue_wakeup_receipt WHERE wakeup_id=$1 AND event_type='time.due' AND processed_at IS NULL AND id<>$2", w.ID, latest.ID)
		}
		if err != nil {
			return err
		}
	}
	task, err := q.FindPendingWakeupTask(ctx, util.UUIDToString(w.ID))
	if err == nil && task.Status == "dispatched" {
		// A claimed prompt is immutable. Recovery belongs to the ordinary
		// claim/prepare lease, not a second wakeup-specific task timeout.
		// CHE-5252: a held rule always says why, also inside the recovery window.
		waiting := pgtype.Text{String: "Waiting for claimed run " + util.UUIDToString(task.ID) + " to start; new trigger inputs are retained.", Valid: true}
		if task.DispatchedAt.Valid && now.Sub(task.DispatchedAt.Time) >= claimResponseRecoveryWindow &&
			(!task.PrepareLeaseExpiresAt.Valid || !task.PrepareLeaseExpiresAt.Time.After(now)) {
			waiting.String = "Waiting for claimed run " + util.UUIDToString(task.ID) + " to start or recover; new trigger inputs are retained."
		}
		// Persist timer progress even while waiting; do not regenerate each
		// elapsed tick. Keep once enabled until its pending input is assigned.
		if err := q.AdvanceIssueWakeup(ctx, db.AdvanceIssueWakeupParams{ID: w.ID, Enabled: w.Enabled, NextFireAt: next, LastError: waiting}); err != nil {
			return err
		}
		if timedOut {
			if err := markTimedOut(); err != nil {
				return err
			}
		}
		return commit()
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	taskExists := err == nil
	receipts, err := q.ListPendingWakeupReceipts(ctx, db.ListPendingWakeupReceiptsParams{WakeupID: w.ID, Revision: w.Revision})
	if err != nil {
		return err
	}
	// Inputs a claimed run took along count once that run starts; until then
	// they wait with it, and they come back if it ends without starting.
	receipts, _, taken, err := takenReceipts(ctx, q, receipts)
	if err != nil {
		return err
	}
	// A live-join item whose host run completed settles like a run that took
	// its inputs; an open one holds the pass below.
	live, err := readLiveItems(ctx, q, w, receipts)
	if err != nil {
		return err
	}
	receipts = live.withoutSettled(receipts)
	taken = append(taken, live.settled...)
	// An admitted fallback frees its receipts: they stay in the free list and
	// take today's path below, in this transaction.
	for _, fb := range live.fallbacks {
		details := map[string]any{
			"reason": fb.reason, "task_id": util.UUIDToString(fb.item.TaskID), "firing_id": util.UUIDToString(fb.item.EventID),
		}
		if fb.failureReason != "" {
			details["failure_reason"] = fb.failureReason
		}
		if err := note(wakeupActivityJoinFallback, details); err != nil {
			return err
		}
	}
	for _, run := range taken {
		if err := q.ConsumeWakeupReceipts(ctx, db.ConsumeWakeupReceiptsParams{Ids: receiptIDs(run.receipts), TaskID: run.task.ID}); err != nil {
			return err
		}
		if err := q.CountWakeupFires(ctx, w.ID); err != nil {
			return err
		}
		w.FireCount++
		w.LastTaskID = run.task.ID
		details := wakeupTriggerDetails(run.task, run.receipts)
		details["outcome"] = wakeupOutcomeMerged
		if run.outcome != "" {
			details["outcome"] = run.outcome
			details["firing_id"] = util.UUIDToString(run.firingID)
		}
		if err := note(wakeupActivityTriggered, details); err != nil {
			return err
		}
		if err := auditObserveFire(ctx, q, w, run.task, run.receipts); err != nil {
			return err
		}
	}
	if len(taken) > 0 {
		// A once rule has fired, and one at its cap stops after this firing,
		// as after a run of its own; later inputs are dropped with it.
		switch {
		case w.Mode == "once":
			if err := q.DiscardWakeupReceipts(ctx, w.ID); err != nil {
				return err
			}
			if err := q.AdvanceIssueWakeup(ctx, db.AdvanceIssueWakeupParams{ID: w.ID, Enabled: false, LastTaskID: w.LastTaskID}); err != nil {
				return err
			}
			if err := endCustomOnce(); err != nil {
				return err
			}
			if timedOut {
				if err := markTimedOut(); err != nil {
					return err
				}
			}
			return commit()
		case w.Enabled && w.MaxFires.Valid && w.FireCount >= w.MaxFires.Int32:
			if err := q.DiscardWakeupReceipts(ctx, w.ID); err != nil {
				return err
			}
			if err := q.AdvanceIssueWakeup(ctx, db.AdvanceIssueWakeupParams{ID: w.ID, Enabled: w.Enabled, NextFireAt: next, LastTaskID: w.LastTaskID}); err != nil {
				return err
			}
			if err := q.PauseIssueWakeup(ctx, db.PauseIssueWakeupParams{ID: w.ID, PausedReason: pgtype.Text{String: wakeupPausedMaxFires, Valid: true}, BlockRuns: false}); err != nil {
				return err
			}
			if err := note(wakeupActivityPaused, map[string]any{"reason": wakeupPausedMaxFires, "limit": w.MaxFires.Int32}); err != nil {
				return err
			}
			return commit()
		}
		if err := q.AdvanceIssueWakeup(ctx, db.AdvanceIssueWakeupParams{ID: w.ID, Enabled: w.Enabled, NextFireAt: next, LastTaskID: w.LastTaskID}); err != nil {
			return err
		}
	}
	if live.holdRun.Valid {
		// As while a run of the agent waits: timers advance, inputs stay, and a
		// once rule stays on until its firing is settled.
		if err := q.AdvanceIssueWakeup(ctx, db.AdvanceIssueWakeupParams{ID: w.ID, Enabled: w.Enabled, NextFireAt: next, LastError: liveHoldReason(live.holdRun)}); err != nil {
			return err
		}
		if timedOut {
			if err := markTimedOut(); err != nil {
				return err
			}
		}
		return commit()
	}
	if len(receipts) == 0 {
		if timedOut {
			if err := markTimedOut(); err != nil {
				return err
			}
		}
		return commit()
	}
	ids := make([]pgtype.UUID, 0, len(receipts))
	manual := true
	scheduled := true
	for _, r := range receipts {
		ids = append(ids, r.ID)
		manual = manual && r.EventType == wakeupManualEventType
		scheduled = scheduled && r.EventType == "time.due"
	}
	holdNext := next // a joined firing keeps the timers a live hold keeps
	if w.Mode == "once" && !deferring {
		enabled = false
		next = pgtype.Timestamptz{}
	}
	heartbeatFP, declaredFP, watchdogFP := "", "", ""
	var wouldDefer map[string]any
	// A firing the agent already knows about starts no run. One that a run of
	// the agent waiting to start can take along keeps its inputs for that run
	// (JoinWaitingWakeups).
	if !taskExists {
		self, err := acknowledgedBySelf(ctx, q, w, w.AgentID, issue.ID, receipts)
		if err != nil {
			return err
		}
		if self {
			// An acknowledged event leaves the rule waiting for its first run.
			// An acknowledged condition has already been satisfied.
			if w.Kind == "event" && w.Mode == "once" && len(w.Condition) == 0 && !timedOut {
				enabled = w.Enabled
			}
			if err := q.ConsumeWakeupReceipts(ctx, db.ConsumeWakeupReceiptsParams{Ids: ids}); err != nil {
				return err
			}
			if err := q.AdvanceIssueWakeup(ctx, db.AdvanceIssueWakeupParams{ID: w.ID, Enabled: enabled, NextFireAt: next}); err != nil {
				return err
			}
			if timedOut {
				if err := markTimedOut(); err != nil {
					return err
				}
			}
			details := wakeupTriggerDetails(db.AgentTaskQueue{}, receipts)
			details["outcome"] = wakeupOutcomeAcknowledged
			delete(details, "task_id")
			if err := note(wakeupActivityTriggered, details); err != nil {
				return err
			}
			return commit()
		}
		waiting, err := hasWaitingRunFor(ctx, q, issue.ID, w.AgentID, w.CreatedBy, custom, current)
		if err != nil {
			return err
		}
		// CHE-6968: a deferred fire released by `off` is delivered in this pass,
		// not held behind the run another replayed wakeup just queued; runs of an
		// agent on an issue are serialized, so its own run just follows.
		replay := waiting && anyDeferred(receipts) && timeWakeupSkipMode(ctx, q, issue.WorkspaceID) == "off"
		if waiting && !replay {
			// As while its own run is claimed: timers advance, inputs stay,
			// and a once rule stays on until its input is handed over.
			reason := pgtype.Text{String: "Waiting for a queued run of this agent on the issue to start; new trigger inputs are retained.", Valid: true}
			if err := q.AdvanceIssueWakeup(ctx, db.AdvanceIssueWakeupParams{ID: w.ID, Enabled: w.Enabled, NextFireAt: next, LastError: reason}); err != nil {
				return err
			}
			if timedOut {
				if err := markTimedOut(); err != nil {
					return err
				}
			}
			return commit()
		}
		if custom != nil {
			// The target is running on this issue: facts wait for it to go idle
			// (the default), or are dropped if the rule says to suppress.
			if held, err := s.customActiveRun(ctx, q, w, custom, current, receipts, deferring, now, next, note); err != nil {
				return err
			} else if held {
				return commit()
			}
		}
		// CHE-4984: a scheduled conflict heartbeat over a PR that is as it was
		// when the last heartbeat run started adds nothing, so it starts no run.
		if scheduled && custom == nil && isConflictHeartbeat(w) {
			if heartbeatFP, _, _, err = prStateFingerprint(ctx, tx, issue.ID, w.AgentID, "wakeup_id", util.UUIDToString(w.ID), false); err != nil {
				return err
			}
			if heartbeatFP != "" {
				// An edited rule is not what the last run answered.
				heartbeatFP += fmt.Sprintf("|%d|%s", w.Revision, w.Instruction)
			}
			lastTask, unchanged, err := unchangedSinceLastRun(ctx, tx, issue.ID, w.AgentID, "wakeup_id", util.UUIDToString(w.ID), heartbeatFP)
			if err != nil {
				return err
			}
			if unchanged {
				if err := q.ConsumeWakeupReceipts(ctx, db.ConsumeWakeupReceiptsParams{Ids: ids}); err != nil {
					return err
				}
				if err := q.AdvanceIssueWakeup(ctx, db.AdvanceIssueWakeupParams{ID: w.ID, Enabled: enabled, NextFireAt: next}); err != nil {
					return err
				}
				if timedOut {
					if err := markTimedOut(); err != nil {
						return err
					}
				}
				if err := note(wakeupActivitySkipped, skippedUnchangedDetails("conflict_heartbeat", lastTask)); err != nil {
					return err
				}
				return commit()
			}
		}
		// CHE-6189: a continuation-watchdog fire over an issue that is as it was
		// when the last watchdog run started adds nothing. Only a pure scheduled
		// fire qualifies; any doubt (first fire, no stored snapshot, a run that did
		// not complete) runs.
		if scheduled && custom == nil && !timedOut && isContinuationWatchdog(w) {
			if watchdogFP, _, _, err = prStateFingerprint(ctx, tx, issue.ID, w.AgentID, watchdogContextKey, watchdogContextValue, true); err != nil {
				return err
			}
			lastTask, unchanged, err := unchangedSinceLastRun(ctx, tx, issue.ID, w.AgentID, watchdogContextKey, watchdogContextValue, watchdogFP)
			if err != nil {
				return err
			}
			// The snapshot must be that of the agent's last run of any kind: a later
			// ordinary run may have seen another state and left it.
			if unchanged {
				if newest, err := newestRunID(ctx, tx, issue.ID, w.AgentID); err != nil {
					return err
				} else if newest != lastTask {
					unchanged = false
				}
			}
			if unchanged {
				if err := q.ConsumeWakeupReceipts(ctx, db.ConsumeWakeupReceiptsParams{Ids: ids}); err != nil {
					return err
				}
				if err := q.AdvanceIssueWakeup(ctx, db.AdvanceIssueWakeupParams{ID: w.ID, Enabled: enabled, NextFireAt: next}); err != nil {
					return err
				}
				if err := note(wakeupActivitySkipped, skippedUnchangedDetails("continuation_watchdog", lastTask)); err != nil {
					return err
				}
				return commit()
			}
		}
		// CHE-5457: an agent-set time rule whose declared inputs are as they
		// were when its last completed run started adds nothing. Only a pure
		// scheduled fire qualifies; a mixed receipt set (a member's wake, an
		// event, a timeout) runs.
		if scheduled && custom == nil && !timedOut && !isConflictHeartbeat(w) && len(w.WatchInputs) > 0 &&
			!w.SystemRule.Valid && !w.DefaultRuleKey.Valid && w.SourceTaskID.Valid {
			if mode := timeWakeupSkipMode(ctx, q, issue.WorkspaceID); mode != "off" {
				if declaredFP, err = declaredInputsFingerprint(ctx, tx, issue.ID, w.WatchInputs, int32(w.Revision), w.Instruction); err != nil {
					return err
				}
				window := wakeupSkipWindow
				if anyDeferred(receipts) {
					window = 0
				}
				lastTask, unchanged, err := unchangedSinceLastRunWithin(ctx, tx, issue.ID, w.AgentID, "wakeup_id", util.UUIDToString(w.ID), declaredFP, window)
				if err != nil {
					return err
				}
				// CHE-8962: a one-shot `at --watch issue` wakeup is compared with the
				// fence its creating run R stored at claim, not with the agent's last
				// run: R's own comments moved the issue after any earlier snapshot.
				details := map[string]any{"wakeup_id": util.UUIDToString(w.ID), "inputs": w.WatchInputs, "last_task_id": util.UUIDToString(lastTask), "rule": "declared_inputs", "baseline": "last_run"}
				if !unchanged && atFenceApplies(w) {
					res, err := atFenceCompare(ctx, tx, w)
					if err != nil {
						return err
					}
					if res.Defer {
						unchanged, lastTask = true, res.RunID
						details["last_task_id"], details["baseline"] = util.UUIDToString(res.RunID), "creating_run"
						details["time_left_ms"] = res.TimeLeft.Milliseconds()
					}
				}
				if unchanged && mode == "warn" {
					slog.Info("time wakeup skip (warn): declared inputs unchanged, running", "wakeup_id", util.UUIDToString(w.ID), "issue_id", util.UUIDToString(issue.ID), "last_task_id", util.UUIDToString(lastTask))
					wouldDefer = details
				}
				if unchanged && mode == "block" {
					// CHE-6968: defer, never consume. The fire stays pending and the
					// rule stays on with its expiry; the next pass runs it once a
					// declared input changed, the setting left block, or the rule
					// expired (timedOut skips this branch).
					fresh, err := markWakeupDeferred(ctx, tx, ids)
					if err != nil {
						return err
					}
					if err := q.AdvanceIssueWakeup(ctx, db.AdvanceIssueWakeupParams{
						ID: w.ID, Enabled: w.Enabled, NextFireAt: next,
						LastError: pgtype.Text{String: "Deferred: declared wakeup inputs are unchanged since the last run.", Valid: true},
					}); err != nil {
						return err
					}
					if fresh {
						if err := note(wakeupActivityDeferred, details); err != nil {
							return err
						}
					}
					s.proveDeferral(ctx, tx, w, declaredFP, mode, w.Enabled, next)
					return commit()
				}
			}
		}
	}
	var chain []string
	rateLimit := wakeupHourlyRunLimit
	if custom != nil {
		rateLimit = custom.rateLimit()
	}
	if !taskExists {
		var loop bool
		if chain, loop, err = wakeupChain(ctx, q, w, receipts); err != nil {
			return err
		}
		// Runaway protection covers event-driven rules; schedules are bounded
		// by their own interval and deadline. A person's "wake now" is exempt.
		if !manual && w.Kind == "event" {
			reason := ""
			if loop {
				reason = wakeupPausedLoop
			} else {
				recent, e := q.CountRecentWakeupTasks(ctx, db.CountRecentWakeupTasksParams{WakeupID: util.UUIDToString(w.ID), IssueID: w.IssueID, Since: pgtype.Timestamptz{Time: now.Add(-time.Hour), Valid: true}})
				if e != nil {
					return e
				}
				if int(recent) >= rateLimit {
					reason = wakeupPausedRate
				}
			}
			if reason != "" {
				if err := q.PauseIssueWakeup(ctx, db.PauseIssueWakeupParams{ID: w.ID, PausedReason: pgtype.Text{String: reason, Valid: true}, BlockRuns: true}); err != nil {
					return err
				}
				if err := q.DiscardWakeupReceipts(ctx, w.ID); err != nil {
					return err
				}
				if err := note(wakeupActivityPaused, map[string]any{"reason": reason, "limit": rateLimit}); err != nil {
					return err
				}
				return commit()
			}
		}
	}
	taskID := dbid.NewV7()
	if !taskExists && custom != nil {
		if admitted, err := s.admitCustomStart(ctx, q, issue, w, custom, taskID, receipts, now); err != nil {
			return err
		} else if !admitted {
			return commit()
		}
	}
	noteText, evidence := mergeWakeupEvidence(w, task, receipts)
	if taskExists {
		task, err = q.ReplaceWakeupEvidence(ctx, db.ReplaceWakeupEvidenceParams{ID: task.ID, HandoffNote: pgtype.Text{String: noteText, Valid: true}, WakeupEvidence: evidence})
	} else {
		// A wakeup a person created is a run they chose to pay for; one an agent
		// created from a task (SourceTaskID) is derived, so a spent budget stops it.
		origin := OriginNamed
		if w.SourceTaskID.Valid {
			origin = OriginDerived
		}
		// A reviewer that already answered the PR head needs no run for it
		// (CHE-4649). Checked here, for named and derived event wakeups alike:
		// the receipts are consumed rather than retried, because the head will
		// not change by waiting. Scheduled check-ins (at, every, cron) are not
		// review runs and always run.
		var answered error
		if w.Kind == "event" {
			answered = guardReviewHeadAnswered(ctx, q, issue.ID, RunTarget{AgentID: w.AgentID, Trigger: "wakeup", ReviewRun: true})
		}
		if errors.Is(answered, ErrReviewHeadAnswered) {
			if err := q.ConsumeWakeupReceipts(ctx, db.ConsumeWakeupReceiptsParams{Ids: ids}); err != nil {
				return err
			}
			if err := q.AdvanceIssueWakeup(ctx, db.AdvanceIssueWakeupParams{
				ID: w.ID, Enabled: enabled, NextFireAt: next, LastError: pgtype.Text{String: ErrReviewHeadAnswered.Error(), Valid: true},
			}); err != nil {
				return err
			}
			if err := note(wakeupActivitySkipped, map[string]any{"reason_code": string(dispatch.ReasonReviewHeadAnswered), "reason": ErrReviewHeadAnswered.Error()}); err != nil {
				return err
			}
			return commit()
		}
		// A paused agent's wakeup is skipped and logged, not retried. A
		// recurring wakeup fires again on its next schedule after a resume; a
		// one-shot or condition wakeup is consumed here and does not fire after
		// a resume (CHE-5066).
		if pausedErr := guardAgentNotPaused(ctx, q, w.AgentID); errors.Is(pausedErr, ErrAgentPaused) {
			// A paused wakeup owner must not consume the firing when the issue
			// already has an active, authorized agent assignee. Repoint the rule
			// transactionally and leave its receipt pending for the next pass.
			if issue.AssigneeType.String == "agent" && issue.AssigneeID.Valid && issue.AssigneeID != w.AgentID {
				fallback, fallbackErr := q.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: issue.AssigneeID, WorkspaceID: w.WorkspaceID})
				if fallbackErr != nil && !errors.Is(fallbackErr, pgx.ErrNoRows) {
					return fallbackErr
				}
				if fallbackErr == nil && !fallback.ArchivedAt.Valid && !fallback.SchedulingPausedAt.Valid && s.authorizeRun(ctx, q, issue, w.CreatedBy, fallback) == nil {
					reason := fmt.Sprintf("Wakeup target %s is paused; retrying with active issue assignee %s.", util.UUIDToString(w.AgentID), util.UUIDToString(fallback.ID))
					if _, err := tx.Exec(ctx, `UPDATE issue_wakeup SET agent_id=$2,last_error=$3,updated_at=clock_timestamp() WHERE id=$1 AND revision=$4`, w.ID, fallback.ID, reason, w.Revision); err != nil {
						return err
					}
					return commit()
				}
			}
			if err := q.ConsumeWakeupReceipts(ctx, db.ConsumeWakeupReceiptsParams{Ids: ids}); err != nil {
				return err
			}
			if err := q.AdvanceIssueWakeup(ctx, db.AdvanceIssueWakeupParams{
				ID: w.ID, Enabled: enabled, NextFireAt: next, LastError: pgtype.Text{String: ErrAgentPaused.Error(), Valid: true},
			}); err != nil {
				return err
			}
			if err := note(wakeupActivitySkipped, map[string]any{"reason_code": string(dispatch.ReasonAgentPaused), "reason": ErrAgentPaused.Error()}); err != nil {
				return err
			}
			slog.Info("issue wakeup skipped: agent paused", "wakeup_id", util.UUIDToString(w.ID), "agent_id", util.UUIDToString(w.AgentID))
			return commit()
		}
		if err := guardIssueRunAllowed(ctx, q, issue.ID, origin, RunTarget{AgentID: w.AgentID, Trigger: "wakeup", SourceWakeupID: w.ID}); err != nil {
			return err
		}
		headSHA := ""
		resolvedHeadSHA, headErr := q.GetIssueReviewHeadSha(ctx, issue.ID)
		if headErr == nil {
			headSHA = resolvedHeadSHA
		} else if !errors.Is(headErr, pgx.ErrNoRows) {
			return fmt.Errorf("resolve issue review head sha: %w", headErr)
		}
		if scheduled && w.Mode == "continuous" && (w.Kind == "every" || w.Kind == "cron") && !w.SystemRule.Valid {
			recoveryAttempt, err := s.Tasks.prepareProviderFailureRecovery(ctx, q, providerFailureRecoveryScope{
				Kind: "issue_wakeup", TriggerID: w.ID, ConditionKey: headSHA,
			})
			if err != nil {
				return err
			}
			if recoveryAttempt != nil && recoveryAttempt.SkipReason == "" {
				reserved, reserveErr := s.Tasks.reserveProviderFailureRecovery(ctx, q, recoveryAttempt, pgtype.UUID{}, taskID)
				if reserveErr != nil {
					return reserveErr
				}
				if !reserved {
					recoveryAttempt.SkipReason = "recovery reservation was already consumed or the failed task is no longer current"
				}
			}
			if recoveryAttempt != nil && recoveryAttempt.SkipReason != "" {
				reason := providerFailureCooldownReason(recoveryAttempt)
				if err := q.ConsumeWakeupReceipts(ctx, db.ConsumeWakeupReceiptsParams{Ids: ids}); err != nil {
					return err
				}
				if err := q.AdvanceIssueWakeup(ctx, db.AdvanceIssueWakeupParams{
					ID: w.ID, Enabled: enabled, NextFireAt: next, LastError: pgtype.Text{String: reason, Valid: true},
				}); err != nil {
					return err
				}
				details := map[string]any{
					"reason_code":    string(dispatch.ReasonProviderFailureCooldown),
					"reason":         reason,
					"failed_task_id": util.UUIDToString(recoveryAttempt.FailedTaskID),
				}
				if !recoveryAttempt.ProbeAt.IsZero() {
					details["probe_at"] = recoveryAttempt.ProbeAt.Format(time.RFC3339Nano)
					details["probe_status"] = recoveryAttempt.ProbeStatus
				}
				if err := note(wakeupActivitySkipped, details); err != nil {
					return err
				}
				if err := commit(); err != nil {
					return err
				}
				s.Tasks.notifyProviderFailureOwner(ctx, s.Tasks.Queries, recoveryAttempt, w.WorkspaceID, w.CreatedBy, w.IssueID)
				s.Tasks.notifyProviderFailureAttemptCap(ctx, recoveryAttempt)
				return nil
			}
		}
		// CHE-6992: a condition firing that meets a running run of its agent is
		// delivered into it, behind wakeup_live_join. The join sits after every
		// skip that consumes a firing. The receipts stay pending and unreserved
		// until the host run ends; a once rule stays on until then.
		if host, outcome, err := tryLiveJoin(ctx, q, issue, w, custom, receipts, note); err != nil {
			return err
		} else if outcome == liveJoinJoined {
			if err := q.AdvanceIssueWakeup(ctx, db.AdvanceIssueWakeupParams{ID: w.ID, Enabled: w.Enabled, NextFireAt: holdNext, LastError: liveJoinReason(host)}); err != nil {
				return err
			}
			if timedOut {
				if err := markTimedOut(); err != nil {
					return err
				}
			}
			return commit()
		}
		taskContext := map[string]any{"wakeup_id": util.UUIDToString(w.ID), "wakeup_revision": w.Revision, "wakeup_evidence": evidence, "wakeup_chain": chain}
		if deferring {
			taskContext[wakeupIsolatedKey] = true
		}
		if custom != nil {
			taskContext["wakeup_custom"] = true // checked again at start, like a platform rule's run
		}
		if isMergeEligibilityCondition(w.Condition) {
			taskContext["wakeup_merge"] = true // the candidate is judged again at claim and start
		}
		if watchdogFP != "" {
			taskContext[watchdogContextKey] = watchdogContextValue
			taskContext[wakeupFingerprintKey] = watchdogFP
		} else if heartbeatFP != "" {
			taskContext[wakeupFingerprintKey] = heartbeatFP
		} else if declaredFP != "" {
			taskContext[wakeupFingerprintKey] = declaredFP
		}
		contextJSON, _ := json.Marshal(taskContext)
		// A custom rule's resolved target carries its own squad identity.
		squadID, leader := current.SquadID, current.Type == "squad"
		if custom == nil && issue.AssigneeType.String == "squad" && issue.AssigneeID.Valid {
			squad, squadErr := q.GetSquadInWorkspace(ctx, db.GetSquadInWorkspaceParams{
				ID: issue.AssigneeID, WorkspaceID: issue.WorkspaceID,
			})
			if squadErr != nil && !errors.Is(squadErr, pgx.ErrNoRows) {
				return squadErr
			}
			// Only the issue's current, active squad leader gets leader authority.
			// Other wakeup targets remain ordinary agent turns.
			if squadErr == nil && !squad.ArchivedAt.Valid && squad.LeaderID == agent.ID {
				squadID, leader = squad.ID, true
			}
		}
		usageSquadID := squadID
		wakeupStep := w.WorkflowStep
		needSourceTask := !usageSquadID.Valid ||
			(wakeupStep.Valid && issue.Status == "blocked" && wakeupStep.String != issue.Status && w.Purpose.String != "observe")
		if needSourceTask && w.SourceTaskID.Valid {
			if srcTask, srcErr := q.GetAgentTask(ctx, w.SourceTaskID); srcErr == nil {
				if !usageSquadID.Valid {
					if srcTask.UsageSquadID.Valid {
						usageSquadID = srcTask.UsageSquadID
					} else if srcTask.SquadID.Valid {
						usageSquadID = srcTask.SquadID
					}
				}
				if wakeupStep.Valid && issue.Status == "blocked" && wakeupStep.String != issue.Status && w.Purpose.String != "observe" &&
					srcTask.IssueID == w.IssueID && srcTask.WorkflowStep.Valid && srcTask.WorkflowStep.String == issue.Status {
					wakeupStep = pgtype.Text{String: issue.Status, Valid: true}
				}
			}
		}
		task, err = q.CreateWakeupTask(ctx, db.CreateWakeupTaskParams{ID: taskID, HeadSha: pgtype.Text{String: headSHA, Valid: headSHA != ""}, IsLeaderTask: pgtype.Bool{Bool: leader, Valid: true}, SquadID: squadID, UsageSquadID: usageSquadID, AgentID: w.AgentID, RuntimeID: agent.RuntimeID, IssueID: w.IssueID, Priority: priorityToInt(issue.Priority), TriggerCommentID: w.ParentCommentID, TriggerSummary: pgtype.Text{String: "Wakeup: " + truncateForSummary(w.Instruction, 160), Valid: true}, HandoffNote: pgtype.Text{String: noteText, Valid: true}, OriginatorUserID: w.CreatedBy, AccountableUserID: w.CreatedBy, OriginatorSource: pgtype.Text{String: "trigger_owner", Valid: true}, TriggerEvidenceKind: pgtype.Text{String: "issue_wakeup", Valid: true}, TriggerEvidenceRefID: w.ID, DelegatedFromTaskID: w.SourceTaskID, WakeupStep: wakeupStep, WakeupContext: contextJSON, RuntimeMcpOverlay: overlay.Overlay, RuntimeConnectedApps: overlay.ConnectedApps})
		if err == nil {
			err = recordEnqueuedRole(ctx, q, task)
		}
		if err == nil {
			err = noteRunInserted(ctx, q, w.IssueID, task.ID)
		}
		if err == nil {
			err = signalAdmittedOverdueRun(ctx, q, w.IssueID)
		}
	}
	if err != nil {
		return err
	}
	// A deferring rule's follow-up only reserves the facts it carries: they count
	// as handled, and the firing counts, when it starts (takenReceipts).
	settle := q.ConsumeWakeupReceipts
	lastTask := task.ID
	if deferring {
		lastTask = pgtype.UUID{}
		settle = func(ctx context.Context, arg db.ConsumeWakeupReceiptsParams) error {
			return q.ReserveWakeupReceipts(ctx, db.ReserveWakeupReceiptsParams(arg))
		}
	}
	if err := settle(ctx, db.ConsumeWakeupReceiptsParams{Ids: ids, TaskID: task.ID}); err != nil {
		return err
	}
	if wouldDefer != nil {
		wouldDefer["task_id"] = util.UUIDToString(task.ID)
		if err := note(wakeupActivityWouldDefer, wouldDefer); err != nil {
			return err
		}
	}
	if err := q.AdvanceIssueWakeup(ctx, db.AdvanceIssueWakeupParams{ID: w.ID, Enabled: enabled, NextFireAt: next, LastTaskID: lastTask}); err != nil {
		return err
	}
	if err := bindRefusedRun(ctx, q, issue.ID, w.ID, pgtype.UUID{}, task.ID); err != nil {
		return err
	}
	if timedOut {
		if err := markTimedOut(); err != nil {
			return err
		}
	}
	if !taskExists && !deferring && w.Mode == "once" {
		if err := endCustomOnce(); err != nil {
			return err
		}
	}
	if !taskExists {
		if !deferring {
			if err := q.CountWakeupFires(ctx, w.ID); err != nil {
				return err
			}
		}
		// Schedules speak for themselves in the run list; triggers from events,
		// conditions, a single time or a person get a timeline entry.
		if w.Kind != "every" && w.Kind != "cron" {
			if err := note(wakeupActivityTriggered, wakeupTriggerDetails(task, receipts)); err != nil {
				return err
			}
		}
		if !deferring {
			if err := auditObserveFire(ctx, q, w, task, receipts); err != nil {
				return err
			}
		}
		// The run that reaches the cap is legitimate; the rule stops after it.
		if !deferring && enabled && w.MaxFires.Valid && w.FireCount+1 >= w.MaxFires.Int32 {
			if err := q.PauseIssueWakeup(ctx, db.PauseIssueWakeupParams{ID: w.ID, PausedReason: pgtype.Text{String: wakeupPausedMaxFires, Valid: true}, BlockRuns: false}); err != nil {
				return err
			}
			if err := note(wakeupActivityPaused, map[string]any{"reason": wakeupPausedMaxFires, "limit": w.MaxFires.Int32}); err != nil {
				return err
			}
		}
	}
	if err := commit(); err != nil {
		return err
	}
	s.Tasks.broadcastTaskEvent(ctx, protocol.EventTaskQueued, task)
	s.Tasks.NotifyTaskEnqueued(ctx, task)
	return nil
}

func qCleanupMissingWakeup(ctx context.Context, tx pgx.Tx, id pgtype.UUID) error {
	if _, err := tx.Exec(ctx, "DELETE FROM issue_wakeup_pr_event WHERE wakeup_id=$1", id); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "DELETE FROM issue_wakeup_receipt WHERE wakeup_id=$1", id); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "DELETE FROM issue_wakeup WHERE id=$1", id); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Disable withdraws only work not yet claimed. A running task keeps the
// ordinary Stop control; closing a subscription never kills unrelated work.
func (s *IssueWakeupService) Disable(ctx context.Context, issueID, id, member pgtype.UUID) (db.IssueWakeup, error) {
	var out db.IssueWakeup
	tx, err := s.Tasks.TxStarter.Begin(ctx)
	if err != nil {
		return out, err
	}
	defer tx.Rollback(ctx)
	q := s.Tasks.Queries.WithTx(tx)
	var workspace pgtype.UUID
	if err := tx.QueryRow(ctx, "SELECT w.id FROM workspace w JOIN issue i ON i.workspace_id=w.id WHERE i.id=$1 FOR KEY SHARE OF w", issueID).Scan(&workspace); err != nil {
		return out, err
	}
	issue, err := q.LockWakeupIssue(ctx, issueID)
	if err != nil {
		return out, err
	}
	membership, err := q.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{UserID: member, WorkspaceID: issue.WorkspaceID})
	if err != nil {
		return out, ErrWakeupForbidden
	}
	out, err = q.LockIssueWakeup(ctx, id)
	if err != nil {
		return out, err
	}
	if out.IssueID != issue.ID || out.WorkspaceID != issue.WorkspaceID {
		return db.IssueWakeup{}, pgx.ErrNoRows
	}
	if out.SystemRule.Valid || (out.CreatedBy != member && membership.Role != "owner" && membership.Role != "admin") {
		return db.IssueWakeup{}, ErrWakeupForbidden
	}
	wasEnabled := out.Enabled
	_, err = tx.Exec(ctx, "UPDATE issue_wakeup SET enabled=false,disabled_at=COALESCE(disabled_at,now()),updated_at=now() WHERE id=$1", id)
	if err != nil {
		return out, err
	}
	if err := q.DiscardWakeupReceipts(ctx, id); err != nil {
		return out, err
	}
	tasks, err := q.CancelUnstartedWakeupTasks(ctx, util.UUIDToString(id))
	if err != nil {
		return out, err
	}
	out, err = q.LockIssueWakeup(ctx, id)
	if err != nil {
		return out, err
	}
	var disabledAct wakeupActivity
	if wasEnabled {
		disabledAct, err = recordWakeupActivity(ctx, q, out, wakeupActivityDisabled, "member", member, nil)
		if err != nil {
			return out, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return out, err
	}
	s.publishWakeupActivities(disabledAct)
	for _, task := range tasks {
		s.Tasks.broadcastTaskEvent(ctx, protocol.EventTaskCancelled, task)
	}
	return out, nil
}

// CheckClaim revalidates stored human authority after an offline wait. The
// enqueue-time MCP overlay does not grant permission to execute forever.
func (s *IssueWakeupService) CheckClaim(ctx context.Context, task db.AgentTaskQueue) error {
	var source struct {
		ID       string `json:"wakeup_id"`
		Revision int64  `json:"wakeup_revision"`
	}
	if err := json.Unmarshal(task.Context, &source); err != nil || source.ID == "" {
		return nil
	}
	id, err := wakeupUUID(source.ID)
	if err != nil {
		return ErrWakeupForbidden
	}
	w, err := s.Tasks.Queries.LocklessWakeup(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrWakeupForbidden
	}
	if err != nil {
		return err
	}
	if w.SystemRule.Valid {
		// A system rule's run targets what the rule resolved when it fired; it
		// is claimable while the rule is on, nothing it was captured under has
		// changed, and that agent can still run.
		if w.DisabledAt.Valid || w.Revision != source.Revision || w.IssueID != task.IssueID {
			return ErrWakeupForbidden
		}
		issue, err := s.Tasks.Queries.GetIssue(ctx, w.IssueID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrWakeupForbidden
		}
		if err != nil {
			return err
		}
		config, err := loadBuiltinWakeup(ctx, s.Tasks.Queries, issue, w.SystemRule.String, &w)
		if errors.Is(err, errWakeupConfigHeld) {
			logWakeupHeld(ctx, issue, w, err)
			return ErrWakeupForbidden
		}
		if errors.Is(err, errMalformedPRWakeupSettings) {
			return errors.Join(ErrWakeupForbidden, err)
		}
		if err != nil {
			return err
		}
		on := w.Enabled || w.PausedReason.String == wakeupPausedMaxFires
		if config != nil {
			on = config.enabled()
		}
		if !on || !builtinConfigCurrent(w, config) {
			return ErrWakeupForbidden
		}
		// Expiry and the issue's labels and priority can change while a run waits.
		if eligible, err := config.runEligible(ctx, s.Tasks.Queries, issue, w); err != nil {
			return err
		} else if !eligible {
			return ErrWakeupForbidden
		}
		if _, isPRWakeup := prWakeupSetting(w.SystemRule.String); isPRWakeup {
			workspace, err := s.Tasks.Queries.GetWorkspace(ctx, w.WorkspaceID)
			if err != nil {
				return err
			}
			enabled, err := prRuleEnabled(workspace.Settings, w.SystemRule.String, config != nil)
			if err != nil {
				return errors.Join(ErrWakeupForbidden, err)
			}
			if !enabled {
				return ErrWakeupForbidden
			}
		}
		agent, err := s.Tasks.Queries.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: task.AgentID, WorkspaceID: w.WorkspaceID})
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && (agent.ArchivedAt.Valid || !agent.RuntimeID.Valid)) {
			return ErrWakeupForbidden
		}
		if err != nil {
			return err
		}
		if config != nil && config.Eff.Config.Target.Set {
			// A named target is asked again whether its writer may use it.
			target, err := builtinTarget(ctx, s, s.Tasks.Queries, issue, config, w)
			if err != nil {
				return err
			}
			if target.Refused != "" || target.Agent.ID != task.AgentID {
				return ErrWakeupForbidden
			}
		}
		return nil
	}
	if w.DisabledAt.Valid || w.Revision != source.Revision || w.IssueID != task.IssueID || w.AgentID != task.AgentID || w.CreatedBy != task.OriginatorUserID {
		return ErrWakeupForbidden
	}
	if isDefaultDerivedWakeup(w) {
		return s.checkCustomClaim(ctx, task, w)
	}
	if isMergeEligibilityCondition(w.Condition) {
		if err := s.checkMergeClaim(ctx, task, w); err != nil {
			return err
		}
	}
	agent, err := s.Tasks.Queries.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: w.AgentID, WorkspaceID: w.WorkspaceID})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrWakeupForbidden
	}
	if err != nil {
		return err
	}
	issue, err := s.Tasks.Queries.GetIssue(ctx, w.IssueID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrWakeupForbidden
	}
	if err != nil {
		return err
	}
	return s.authorizeRun(ctx, s.Tasks.Queries, issue, w.CreatedBy, agent)
}

// CheckStart is the last check before a claimed run begins. A run of a platform
// rule that was captured under a configuration that has since changed, or whose
// target was refused meanwhile, does not start, and neither does any run that
// carries such a rule's firing as a joined wakeup. Once running, a prompt stays
// as it is.
func (s *IssueWakeupService) CheckStart(ctx context.Context, task db.AgentTaskQueue) error {
	var source struct {
		System string         `json:"wakeup_system"`
		Custom bool           `json:"wakeup_custom"`
		Merge  bool           `json:"wakeup_merge"`
		Joined []joinedWakeup `json:"wakeup_joined"`
	}
	if task.StartedAt.Valid || task.Status == "running" || json.Unmarshal(task.Context, &source) != nil {
		return nil
	}
	if source.System != "" || source.Custom || source.Merge {
		if err := s.CheckClaim(ctx, task); err != nil {
			return err
		}
	}
	for _, entry := range source.Joined {
		if err := s.checkJoinedAtStart(ctx, task, entry); err != nil {
			return err
		}
	}
	return nil
}

// checkJoinedAtStart judges one joined entry the way its own run would be: the
// revision it was joined under, the configuration now resolved, eligibility, and
// the target's authorization. Entries of local wakeups and of rules that are gone
// are not this gate's business.
func (s *IssueWakeupService) checkJoinedAtStart(ctx context.Context, task db.AgentTaskQueue, entry joinedWakeup) error {
	id, err := wakeupUUID(entry.WakeupID)
	if err != nil || !id.Valid {
		return nil
	}
	w, err := s.Tasks.Queries.LocklessWakeup(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !w.SystemRule.Valid && !isDefaultDerivedWakeup(w) {
		return nil
	}
	if err != nil {
		return err
	}
	if w.DisabledAt.Valid || w.Revision != entry.Revision || w.IssueID != task.IssueID {
		return ErrWakeupForbidden
	}
	if isDefaultDerivedWakeup(w) {
		return s.checkCustomJoinedAtStart(ctx, task, entry, w)
	}
	issue, err := s.Tasks.Queries.GetIssue(ctx, w.IssueID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrWakeupForbidden
	}
	if err != nil {
		return err
	}
	config, err := loadBuiltinWakeup(ctx, s.Tasks.Queries, issue, w.SystemRule.String, &w)
	if errors.Is(err, errWakeupConfigHeld) || errors.Is(err, errMalformedPRWakeupSettings) {
		return ErrWakeupForbidden
	}
	if err != nil {
		return err
	}
	if !builtinConfigCurrent(w, config) || config != nil && !config.enabled() {
		return ErrWakeupForbidden
	}
	if eligible, err := config.runEligible(ctx, s.Tasks.Queries, issue, w); err != nil {
		return err
	} else if !eligible {
		return ErrWakeupForbidden
	}
	if _, isPRWakeup := prWakeupSetting(w.SystemRule.String); isPRWakeup && config != nil {
		// The GitHub master switch is not part of the fingerprint; it is a veto
		// for a scoped firing, judged again here as at dispatch and claim.
		workspace, err := s.Tasks.Queries.GetWorkspace(ctx, w.WorkspaceID)
		if err != nil {
			return err
		}
		if enabled, err := prRuleEnabled(workspace.Settings, w.SystemRule.String, true); err != nil || !enabled {
			return errors.Join(ErrWakeupForbidden, err)
		}
	}
	if config != nil && config.Eff.Config.Target.Set {
		target, err := builtinTarget(ctx, s, s.Tasks.Queries, issue, config, w)
		if err != nil {
			return err
		}
		if target.Refused != "" || target.Agent.ID != task.AgentID || !config.carrierMatchesTarget(target, task) {
			return ErrWakeupForbidden
		}
	}
	// The limit the firing was joined under still binds it at start.
	limit := entry.FireLimit
	if cfgLimit, limited := config.fireLimit(); limited && (limit == 0 || cfgLimit < limit) {
		limit = cfgLimit
	}
	if limit > 0 {
		return s.checkJoinedFireCap(ctx, task, entry, limit)
	}
	return nil
}

// dispatchWorkflowEdges hands a due workflow_edges watch to the handler's
// evaluator. It starts no run itself: a move goes through the same status write
// a person makes, which dispatches the next step's handler.
func (s *IssueWakeupService) dispatchWorkflowEdges(ctx context.Context, w db.IssueWakeup) error {
	if s.Tasks == nil || s.Tasks.WorkflowEdges == nil {
		return nil
	}
	return s.Tasks.WorkflowEdges(ctx, w)
}

// dispatchPRMergeOwed hands a due pr_merge_owed row to the handler's evaluator.
// It starts no run itself: a completion goes through the same status write a
// person makes.
func (s *IssueWakeupService) dispatchPRMergeOwed(ctx context.Context, w db.IssueWakeup) error {
	if s.Tasks == nil || s.Tasks.PRMergeOwed == nil {
		return nil
	}
	return s.Tasks.PRMergeOwed(ctx, w)
}

// waiverFollowupRecorded reports whether this waiver's own result comment exists.
// The marker carries the decision instance, so another waiver's result on the
// same issue does not end this check. Only a run this wakeup dispatched can
// record the result: the comment's source task must carry this wakeup's id and
// belong to the agent that wrote it. A marker from a member, another agent, an
// unrelated run of the same agent or no run at all ends nothing.
func waiverFollowupRecorded(ctx context.Context, tx pgx.Tx, w db.IssueWakeup) (bool, error) {
	var recorded bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM comment c JOIN agent_task_queue t ON t.id=c.source_task_id
 WHERE c.issue_id=$1 AND c.author_type='agent' AND c.author_id=$3 AND starts_with(c.content, $2)
 AND t.agent_id=$3 AND t.issue_id=$1 AND t.context->>'wakeup_id'=$4)`,
		w.IssueID, "Follow-up result ("+util.UUIDToString(w.FollowupInstanceID)+"):", w.AgentID, util.UUIDToString(w.ID)).Scan(&recorded)
	return recorded, err
}

// DispatchRule dispatches one rule once, as a scheduler pass would, and returns
// what the dispatch returned (a budget refusal included): the run budget
// resume (CHE-2860) runs the dispatch a refusal stopped and reads the outcome
// from it. The rule's failure note and scan-order bookkeeping are the pass's, not
// this call's. A rule that is gone is nil: there is nothing to run.
func (s *IssueWakeupService) DispatchRule(ctx context.Context, workspaceID, id pgtype.UUID) error {
	w, err := s.Tasks.Queries.GetIssueWakeup(ctx, db.GetIssueWakeupParams{ID: id, WorkspaceID: workspaceID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	switch {
	case w.SystemRule.String == SystemRuleWorkflowEdges:
		return s.dispatchWorkflowEdges(ctx, w)
	case w.SystemRule.String == SystemRulePRMergeOwed:
		return s.dispatchPRMergeOwed(ctx, w)
	case w.SystemRule.Valid:
		return s.dispatchSystem(ctx, w)
	}
	return s.dispatch(ctx, w)
}

// followReassignedAssignee repoints a stale self-wakeup to the issue's current
// agent assignee, withdraws the old agent's unstarted runs of the rule and
// reopens the firings they held. It reports whether the rule moved.
func (s *IssueWakeupService) followReassignedAssignee(ctx context.Context, q *db.Queries, tx pgx.Tx, issue db.Issue, w db.IssueWakeup) ([]db.AgentTaskQueue, bool, error) {
	if issue.AssigneeType.String != "agent" || !issue.AssigneeID.Valid || issue.AssigneeID == w.AgentID ||
		!w.SourceTaskID.Valid || w.DisabledAt.Valid || w.SystemRule.Valid || w.FollowupInstanceID.Valid || w.Purpose.String == "observe" ||
		(w.WorkflowStep.Valid && w.WorkflowStep.String != issue.Status) {
		return nil, false, nil
	}
	if active, err := wakeupIssueActive(ctx, q, issue); err != nil || !active {
		return nil, false, err
	}
	src, err := q.GetAgentTask(ctx, w.SourceTaskID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if src.AgentID != w.AgentID {
		return nil, false, nil // explicit cross-agent target
	}
	if src.WorkflowStep.Valid && src.WorkflowStep.String != issue.Status {
		return nil, false, nil // the step moved since the creating run: an observer
	}
	target, err := q.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: issue.AssigneeID, WorkspaceID: w.WorkspaceID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if target.ArchivedAt.Valid || target.SchedulingPausedAt.Valid || s.authorizeRun(ctx, q, issue, w.CreatedBy, target) != nil {
		return nil, false, nil
	}
	reason := fmt.Sprintf("Issue reassigned; wakeup moved from %s to %s.", util.UUIDToString(w.AgentID), util.UUIDToString(target.ID))
	tag, err := tx.Exec(ctx, `UPDATE issue_wakeup SET agent_id=$2,last_error=$3,updated_at=clock_timestamp() WHERE id=$1 AND revision=$4`, w.ID, target.ID, reason, w.Revision)
	if err != nil || tag.RowsAffected() != 1 {
		return nil, false, err
	}
	cancelled, err := q.CancelUnstartedWakeupTasks(ctx, util.UUIDToString(w.ID))
	if err != nil {
		return nil, false, err
	}
	if len(cancelled) > 0 {
		ids := make([]pgtype.UUID, len(cancelled))
		for i, t := range cancelled {
			ids[i] = t.ID
		}
		if err := q.ReopenFiringsOfTasks(ctx, db.ReopenFiringsOfTasksParams{TaskIds: ids, WakeupIds: []pgtype.UUID{w.ID}}); err != nil {
			return nil, false, err
		}
	}
	return cancelled, true, nil
}
