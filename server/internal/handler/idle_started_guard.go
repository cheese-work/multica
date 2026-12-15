package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/runguard"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const (
	idleGuardDefaultHours = 4
	idleGuardMaxHours     = 72
)

var idleGuardDefaultStatuses = []string{"in_progress", "agent_review"}

var errIdleGuardShape = fmt.Errorf("idle_started_guard must be an object of mode (off, shadow or act), after_hours (integer 1 to %d) and after_minutes (integer %d to %d)", idleGuardMaxHours, runguard.IdleMinMinutes, runguard.IdleMaxMinutes)

// validateIdleGuardPatch checks the idle_started_guard request field: an
// object whose named fields are valid. Absent fields are left alone.
func validateIdleGuardPatch(raw json.RawMessage) error {
	var patch map[string]any
	if err := json.Unmarshal(raw, &patch); err != nil || patch == nil {
		return errIdleGuardShape
	}
	for key := range patch {
		if key != "mode" && key != "after_hours" && key != "after_minutes" && key != "action" {
			return fmt.Errorf("idle_started_guard.%s is not settable; use mode, after_hours, after_minutes or action", key)
		}
	}
	if v, present := patch["mode"]; present {
		if mode, _ := v.(string); mode != "off" && mode != "shadow" && mode != "act" {
			return fmt.Errorf("idle_started_guard.mode must be off, shadow or act")
		}
	}
	if v, present := patch["after_hours"]; present {
		if hours, _ := v.(float64); hours != float64(int(hours)) || hours < 1 || hours > idleGuardMaxHours {
			return fmt.Errorf("idle_started_guard.after_hours must be an integer from 1 to %d", idleGuardMaxHours)
		}
	}
	if v, present := patch["action"]; present {
		if action, _ := v.(string); action != idleGuardActionMove && action != idleGuardActionRedispatch {
			return fmt.Errorf("idle_started_guard.action must be %s or %s", idleGuardActionMove, idleGuardActionRedispatch)
		}
	}
	// null clears after_minutes, so the threshold falls back to after_hours.
	if v, present := patch["after_minutes"]; present && v != nil {
		if err := runguard.ValidateIdleAfterMinutes(v); err != nil {
			return err
		}
	}
	return nil
}

type idleGuardSettings struct {
	Guard struct {
		Mode       string  `json:"mode"`
		AfterHours float64 `json:"after_hours"`
		// AfterMinutes (30..4320) takes precedence over AfterHours.
		AfterMinutes float64 `json:"after_minutes"`
		// Action is "move" (default) or "redispatch".
		Action   string   `json:"action"`
		Statuses []string `json:"statuses"`
	} `json:"idle_started_guard"`
}

func (settings idleGuardSettings) threshold() time.Duration {
	return runguard.IdleThreshold(settings.Guard.AfterMinutes, settings.Guard.AfterHours, idleGuardDefaultHours, idleGuardMaxHours)
}

func (settings idleGuardSettings) statuses() []string {
	if len(settings.Guard.Statuses) == 0 {
		return idleGuardDefaultStatuses
	}
	return settings.Guard.Statuses
}

func (settings idleGuardSettings) effectiveMode(raw []byte) string {
	if mode, ok, err := runguard.EffectiveStall(raw, runguard.Act); err != nil {
		return "off"
	} else if ok {
		return string(mode)
	}
	return settings.Guard.Mode
}

// idleGuardFinding is one issue the guard found idle. Shadow mode only reports
// it; act mode moves it.
type idleGuardFinding struct {
	WorkspaceID pgtype.UUID
	IssueID     pgtype.UUID
	Status      string
	IdleSince   time.Time
	mode        string
	settings    idleGuardSettings
}

// SweepIdleStartedIssues is the five-minute scheduler slot: episode
// settlement, the legacy scan and any explicitly enabled step recovery.
// Shadow workspaces log what would move; act workspaces settle earlier
// episodes, then move.
func (handler *Handler) SweepIdleStartedIssues(ctx context.Context) error {
	_, err := handler.SweepIdleStarted(ctx, true, "")
	return err
}

// SweepStepWatchdogMinute is an intermediate minute slot. It runs step
// recovery for explicitly on workspaces only: legacy settlement, scan, action
// and notices stay on the five-minute grid so another workspace turning on
// never accelerates them.
func (handler *Handler) SweepStepWatchdogMinute(ctx context.Context) error {
	_, err := handler.SweepIdleStarted(ctx, false, "")
	return err
}

// StepWatchdogOn reports whether any workspace has step_watchdog.mode on.
func (handler *Handler) StepWatchdogOn(ctx context.Context) (bool, error) {
	return handler.Queries.AnyStepWatchdogOnWorkspace(ctx)
}

// SweepIdleStarted is the one candidate entry point behind both slots. cursor
// is the step-recovery keyset cursor the scheduler stored after the previous
// sweep (empty = from the start); the returned cursor is the one to store.
func (handler *Handler) SweepIdleStarted(ctx context.Context, legacySlot bool, cursor string) (string, error) {
	var failures error
	if legacySlot {
		failures = handler.settleIdleGuardEpisodes(ctx)
	}
	next, err := handler.sweepStepWatchdogRecovery(ctx, parseStepWatchdogCursor(cursor))
	failures = errors.Join(failures, err)
	if !legacySlot {
		return next.String(), failures
	}
	// CHE-12944: stale WIP decay shares this job on the five-minute slot only;
	// it has its own mode setting and must not accelerate on minute slots.
	failures = errors.Join(failures, handler.SweepWIPDecay(ctx))
	findings, err := handler.checkIdleStartedIssues(ctx)
	failures = errors.Join(failures, err)
	for _, finding := range findings {
		if finding.mode != "act" {
			continue
		}
		if ctx.Err() != nil {
			return next.String(), errors.Join(failures, ctx.Err())
		}
		if finding.settings.Guard.Action == idleGuardActionRedispatch {
			failures = errors.Join(failures, handler.redispatchIdleFinding(ctx, finding.settings, finding))
			continue
		}
		failures = errors.Join(failures, handler.actOnIdleFinding(ctx, finding.settings, finding))
	}
	return next.String(), failures
}

func (handler *Handler) checkIdleStartedIssues(ctx context.Context) ([]idleGuardFinding, error) {
	workspaces, err := handler.Queries.ListIdleStartedGuardWorkspaces(ctx)
	if err != nil {
		return nil, err
	}
	var findings []idleGuardFinding
	var failures error
	for _, workspace := range workspaces {
		var settings idleGuardSettings
		if err := json.Unmarshal(workspace.Settings, &settings); err != nil {
			failures = errors.Join(failures, fmt.Errorf("idle started guard settings %s: %w", uuidToString(workspace.ID), err))
			continue
		}
		mode := settings.effectiveMode(workspace.Settings)
		if mode != "shadow" && mode != "act" {
			continue
		}
		threshold := settings.threshold()
		issues, err := handler.Queries.ListIdleStartedGuardIssues(ctx, db.ListIdleStartedGuardIssuesParams{
			WorkspaceID: workspace.ID, Statuses: settings.statuses(), AfterSeconds: threshold.Seconds(),
		})
		if err != nil {
			failures = errors.Join(failures, err)
			continue
		}
		stepOwned := stepWatchdogPolicyFromSettings(workspace.Settings).CanMutate()
		for _, issue := range issues {
			if stepOwned {
				// An on workspace's recovery owns agent in_progress and
				// agent_review occurrences; legacy keeps only genuine person
				// waits, so exactly one branch owns each wait (CHE-11670).
				full, err := handler.Queries.GetIssue(ctx, issue.ID)
				if err == nil {
					var yields bool
					if yields, err = idleGuardYieldsToRecovery(ctx, handler.Queries, full); yields {
						continue
					}
				}
				if err != nil {
					failures = errors.Join(failures, err)
					continue
				}
			}
			finding := idleGuardFinding{WorkspaceID: issue.WorkspaceID, IssueID: issue.ID, Status: issue.Status, IdleSince: issue.IdleSince.Time, mode: mode, settings: settings}
			findings = append(findings, finding)
			slog.Info("idle_started_guard would_move", "mode", mode, "workspace_id", uuidToString(finding.WorkspaceID),
				"issue_id", uuidToString(finding.IssueID), "status", finding.Status, "idle_since", finding.IdleSince.UTC().Format(time.RFC3339), "threshold", threshold)
		}
	}
	return findings, failures
}
