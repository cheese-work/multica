package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

// Stale WIP decay (CHE-12944, CHE-12905 PR 2). An issue an owner has started
// (issue.wip_started_at, CHE-12943) holds one of the owner's WIP slots until it is
// done, closed or unstarted. When nothing is working on it any more, it would hold
// the slot for ever, so the sweep parks it back to backlog. The move clears the
// stamp (the issue_wip_stamp trigger), so the slot frees; the assignee, branch,
// comments and unsent input stay where they are, and a restart is a new start that
// the cap admits again.
//
//	workspace.settings.wip_decay  {"mode": "off", "in_progress_hours": 24, "blocked_hours": 72,
//	                               "long_statuses": ["blocked", "need_decision"]}
//
// mode is off (default), shadow (log what would park) or act. Statuses in
// long_statuses wait blocked_hours, every other started status in_progress_hours.
// "Nothing live" is a SQL predicate (ListWIPDecayCandidates): no queued or running
// run, no live wakeup, no open child, no open decision request younger than 72 h
// and no pending PR check. Roll out in that order: shadow for a day and read the
// would-park log, then act, then set the owner limit.

const (
	wipDecayDefaultInProgressHours = 24
	wipDecayDefaultBlockedHours    = 72
	wipDecayMaxHours               = 24 * 30
	wipDecaySource                 = "wip_decay"
	activityWIPParked              = "wip_parked"
)

var wipDecayDefaultLongStatuses = []string{"blocked", "need_decision"}

type wipDecaySettings struct {
	Mode         string
	ShortHours   float64
	LongHours    float64
	LongStatuses []string
}

// wipDecaySettingsFrom reads settings.wip_decay. An unreadable value is off; an
// out-of-range TTL falls back to its default.
func wipDecaySettingsFrom(raw []byte) wipDecaySettings {
	settings := wipDecaySettings{Mode: "off", ShortHours: wipDecayDefaultInProgressHours, LongHours: wipDecayDefaultBlockedHours, LongStatuses: wipDecayDefaultLongStatuses}
	var in struct {
		Decay struct {
			Mode            string   `json:"mode"`
			InProgressHours float64  `json:"in_progress_hours"`
			BlockedHours    float64  `json:"blocked_hours"`
			LongStatuses    []string `json:"long_statuses"`
		} `json:"wip_decay"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &in) != nil {
		return settings
	}
	if m := in.Decay.Mode; m == "shadow" || m == "act" {
		settings.Mode = m
	}
	if h := in.Decay.InProgressHours; h > 0 && h <= wipDecayMaxHours {
		settings.ShortHours = h
	}
	if h := in.Decay.BlockedHours; h > 0 && h <= wipDecayMaxHours {
		settings.LongHours = h
	}
	if len(in.Decay.LongStatuses) > 0 {
		settings.LongStatuses = in.Decay.LongStatuses
	}
	return settings
}

func (settings wipDecaySettings) params(workspaceID, issueID pgtype.UUID) db.ListWIPDecayCandidatesParams {
	return db.ListWIPDecayCandidatesParams{
		WorkspaceID: workspaceID, IssueID: issueID, LongStatuses: settings.LongStatuses,
		ShortSeconds: settings.ShortHours * 3600, LongSeconds: settings.LongHours * 3600,
	}
}

// wipDecayBeforePark runs between the scan and the move. Tests use it to land a
// competing write in that window.
var wipDecayBeforePark = func() {}

// SweepWIPDecay is run by the idle guard's scheduler job. Shadow workspaces log
// what would park; act workspaces park.
func (handler *Handler) SweepWIPDecay(ctx context.Context) error {
	workspaces, err := handler.Queries.ListWIPDecayWorkspaces(ctx)
	if err != nil {
		return err
	}
	var failures error
	for _, workspace := range workspaces {
		settings := wipDecaySettingsFrom(workspace.Settings)
		if settings.Mode != "shadow" && settings.Mode != "act" {
			continue
		}
		candidates, err := handler.Queries.ListWIPDecayCandidates(ctx, settings.params(workspace.ID, pgtype.UUID{}))
		if err != nil {
			failures = errors.Join(failures, err)
			continue
		}
		for _, candidate := range candidates {
			if ctx.Err() != nil {
				return errors.Join(failures, ctx.Err())
			}
			slog.Info("wip_decay would_park", "mode", settings.Mode, "workspace_id", uuidToString(candidate.WorkspaceID),
				"issue_id", uuidToString(candidate.ID), "status", candidate.Status, "idle_since", candidate.IdleSince.Time.UTC().Format(time.RFC3339))
			if settings.Mode == "act" {
				failures = errors.Join(failures, handler.parkDecayedIssue(ctx, settings, candidate))
			}
		}
	}
	return failures
}

// parkDecayedIssue moves one stale issue to backlog. The move re-checks the
// candidate predicate under the issue lock, in the same transaction as the status
// write: a signal that landed since the scan leaves the issue where it is, and
// the next pass decides again.
func (handler *Handler) parkDecayedIssue(ctx context.Context, settings wipDecaySettings, candidate db.ListWIPDecayCandidatesRow) error {
	issue, err := handler.Queries.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{WorkspaceID: candidate.WorkspaceID, ID: candidate.ID})
	if err != nil {
		return err
	}
	wipDecayBeforePark()
	from := issue.Status
	idleSince := candidate.IdleSince.Time.UTC().Format(time.RFC3339)
	var comment db.Comment
	guard := func(ctx context.Context, q *db.Queries, params *db.UpdateIssueParams) error {
		locked, err := q.LockIssueForDescriptionUpdate(ctx, db.LockIssueForDescriptionUpdateParams{ID: issue.ID, WorkspaceID: issue.WorkspaceID})
		if err != nil {
			return err
		}
		if locked.Revision != params.ExpectedRevision.Int64 {
			return fmt.Errorf("wip decay: issue changed since it was read: %w", pgx.ErrNoRows)
		}
		still, err := q.ListWIPDecayCandidates(ctx, settings.params(issue.WorkspaceID, issue.ID))
		if err != nil {
			return err
		}
		if len(still) == 0 {
			return fmt.Errorf("wip decay: issue is no longer stale: %w", pgx.ErrNoRows)
		}
		ttl := settings.ShortHours
		if isLongDecayStatus(settings, from) {
			ttl = settings.LongHours
		}
		created, err := q.CreateComment(ctx, db.CreateCommentParams{
			ID: dbid.NewV7(), IssueID: issue.ID, WorkspaceID: issue.WorkspaceID, AuthorType: "system", AuthorID: pgtype.UUID{Valid: true},
			Content: fmt.Sprintf("WIP decay: no run, wakeup, sub-issue, open decision or pending PR check was left to continue this issue and it had been idle since %s (limit %s). Parked from %s to backlog to free its owner's WIP slot. The assignee, branch and comments are unchanged; start it again when work resumes.",
				idleSince, wipDecayHours(ttl), from),
			Type: "system",
		})
		if err != nil {
			return err
		}
		comment = created.Comment()
		details, _ := json.Marshal(map[string]any{"from": from, "to": "backlog", "idle_since": idleSince, "ttl_hours": ttl, "wip_owner_id": uuidToString(candidate.WipOwnerID)})
		if _, err := q.CreateActivity(ctx, db.CreateActivityParams{
			WorkspaceID: issue.WorkspaceID, IssueID: issue.ID, ActorType: pgtype.Text{String: "system", Valid: true},
			Action: activityWIPParked, Details: details,
		}); err != nil {
			return err
		}
		// The comment bumped the revision the status write expects.
		current, err := q.LockIssueForDescriptionUpdate(ctx, db.LockIssueForDescriptionUpdateParams{ID: issue.ID, WorkspaceID: issue.WorkspaceID})
		if err != nil {
			return err
		}
		params.ExpectedRevision = pgtype.Int8{Int64: current.Revision, Valid: true}
		return nil
	}
	extra := map[string]any{"from": from, "idle_since": idleSince}
	moved, _, err := handler.tryMoveIssueOnEdge(withIssueMoveGuard(ctx, guard), issue, "backlog", wipDecaySource, extra, false)
	switch {
	case err != nil && isStaleMove(err):
		return nil
	case err != nil:
		return fmt.Errorf("wip decay: park %s: %w", uuidToString(issue.ID), err)
	case !moved:
		return nil
	}
	slog.Info("wip_decay parked", "issue_id", uuidToString(issue.ID), "from", from)
	handler.publishIdleGuardComment(ctx, issue.WorkspaceID, issue.ID, comment)
	return nil
}

func isLongDecayStatus(settings wipDecaySettings, status string) bool {
	for _, long := range settings.LongStatuses {
		if long == status {
			return true
		}
	}
	return false
}

func wipDecayHours(hours float64) string {
	if hours == float64(int(hours)) {
		return fmt.Sprintf("%d h", int(hours))
	}
	return fmt.Sprintf("%.1f h", hours)
}
