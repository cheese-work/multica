package service

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const (
	wakeupEmptyChainCountKey       = "wakeup_empty_chain_count"
	wakeupEmptyChainIDKey          = "wakeup_empty_chain_id"
	wakeupEmptyChainFingerprintKey = "wakeup_empty_chain_fingerprint"
	wakeupEmptyChainEligibleKey    = "wakeup_empty_chain_eligible"
	wakeupEmptyChainDefaultLimit   = 3
)

type wakeupEmptyChainConfig struct {
	Mode      string
	Threshold int
}

type wakeupEmptyChainState struct {
	Eligible    bool
	Count       int
	ChainID     string
	Fingerprint string
}

func readWakeupEmptyChainConfig(ctx context.Context, q *db.Queries, workspaceID pgtype.UUID) wakeupEmptyChainConfig {
	cfg := wakeupEmptyChainConfig{Mode: "block", Threshold: wakeupEmptyChainDefaultLimit}
	workspace, err := q.GetWorkspace(ctx, workspaceID)
	if err != nil {
		return cfg
	}
	var settings struct {
		Guard struct {
			Mode      string `json:"mode"`
			Threshold int    `json:"threshold"`
		} `json:"wakeup_chain_guard"`
	}
	if json.Unmarshal(workspace.Settings, &settings) != nil {
		return cfg
	}
	if settings.Guard.Mode == "off" || settings.Guard.Mode == "warn" || settings.Guard.Mode == "block" {
		cfg.Mode = settings.Guard.Mode
	}
	if settings.Guard.Threshold > 0 {
		cfg.Threshold = settings.Guard.Threshold
	}
	return cfg
}

// inspectWakeupEmptyChain counts prior unchanged self-armed time runs. The
// context snapshot avoids a table or migration; uncertainty starts a new chain.
func inspectWakeupEmptyChain(ctx context.Context, q *db.Queries, rows rowQuerier, issue db.Issue, w db.IssueWakeup, scheduled bool) (wakeupEmptyChainState, error) {
	state := wakeupEmptyChainState{}
	if !scheduled || !w.SourceTaskID.Valid || w.SystemRule.Valid || w.DefaultRuleKey.Valid || hasWakeupCondition(w.Condition) ||
		(w.Kind != "at" && w.Kind != "every" && w.Kind != "cron") {
		return state, nil
	}
	source, err := q.GetAgentTask(ctx, w.SourceTaskID)
	if errors.Is(err, pgx.ErrNoRows) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	if source.AgentID != w.AgentID {
		return state, nil
	}
	state.Eligible = true
	state.ChainID = util.UUIDToString(w.ID)
	var (
		previousID      pgtype.UUID
		previousAgent   pgtype.UUID
		previousStatus  string
		previousTrigger pgtype.Text
		previousCreated pgtype.Timestamptz
		previousContext []byte
	)
	err = rows.QueryRow(ctx, `SELECT id,agent_id,status,trigger_evidence_kind,created_at,context
		FROM agent_task_queue WHERE issue_id=$1 ORDER BY created_at DESC,id DESC LIMIT 1`, issue.ID).
		Scan(&previousID, &previousAgent, &previousStatus, &previousTrigger, &previousCreated, &previousContext)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return state, err
	}
	if err == nil && previousStatus == "completed" && previousTrigger.Valid && previousTrigger.String == "issue_wakeup" {
		var previous struct {
			WakeupID    string `json:"wakeup_id"`
			Eligible    bool   `json:"wakeup_empty_chain_eligible"`
			Count       int    `json:"wakeup_empty_chain_count"`
			ChainID     string `json:"wakeup_empty_chain_id"`
			Fingerprint string `json:"wakeup_empty_chain_fingerprint"`
		}
		if json.Unmarshal(previousContext, &previous) == nil && previous.Eligible && previous.WakeupID != "" && previous.Fingerprint != "" {
			currentFingerprint, _, _, err := prStateFingerprint(ctx, rows, issue.ID, previousAgent, "wakeup_id", previous.WakeupID, true)
			if err != nil {
				return state, err
			}
			var materialChange bool
			if err := rows.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM activity_log WHERE issue_id=$1 AND action='status_changed' AND created_at >= $2)
				OR EXISTS(SELECT 1 FROM issue_pr_event WHERE issue_id=$1 AND observed_at >= $2)
				OR EXISTS(SELECT 1 FROM activity_log WHERE issue_id=$1 AND created_at >= $2 AND (actor_type='member' OR (actor_type='agent' AND actor_id IS DISTINCT FROM $4)))
				OR EXISTS(SELECT 1 FROM task_message WHERE task_id=$3 AND type='tool_result' AND output ~ '(^|\n)\[[^\]\n]+ [0-9a-f]{7,40}\] ')`, issue.ID, previousCreated, previousID, previousAgent).Scan(&materialChange); err != nil {
				return state, err
			}
			if currentFingerprint == previous.Fingerprint && !materialChange {
				state.Count = previous.Count + 1
				if previous.ChainID != "" {
					state.ChainID = previous.ChainID
				} else {
					state.ChainID = util.UUIDToString(previousID)
				}
			}
		}
	}
	state.Fingerprint, _, _, err = prStateFingerprint(ctx, rows, issue.ID, w.AgentID, "wakeup_id", util.UUIDToString(w.ID), true)
	return state, err
}

func wakeupExternalEventSinceTask(ctx context.Context, rows rowQuerier, issueID, taskID pgtype.UUID) (bool, error) {
	var found bool
	err := rows.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM issue_pr_event e JOIN agent_task_queue t ON t.id=$2 WHERE e.issue_id=$1 AND e.observed_at >= t.created_at)
		OR EXISTS(SELECT 1 FROM activity_log a JOIN agent_task_queue t ON t.id=$2 WHERE a.issue_id=$1 AND a.created_at >= t.created_at AND (a.actor_type='member' OR (a.actor_type='agent' AND a.actor_id IS DISTINCT FROM t.agent_id)))`, issueID, taskID).Scan(&found)
	return found, err
}

func warnWakeupEmptyChain(issueID pgtype.UUID, w db.IssueWakeup, state wakeupEmptyChainState, cfg wakeupEmptyChainConfig) {
	slog.Warn("issue wakeup empty chain reached threshold", "issue_id", util.UUIDToString(issueID),
		"wakeup_id", util.UUIDToString(w.ID), "chain_id", state.ChainID, "count", state.Count,
		"threshold", cfg.Threshold, "mode", cfg.Mode)
}

func wakeupChainNoticeExists(ctx context.Context, rows rowQuerier, issueID pgtype.UUID, chainID string) (bool, error) {
	var exists bool
	err := rows.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM activity_log WHERE issue_id=$1 AND action='wakeup_skipped' AND details->>'reason'='empty_chain_guard' AND details->>'chain_id'=$2)`, issueID, chainID).Scan(&exists)
	return exists, err
}

func wakeupHumanWait(ctx context.Context, q *db.Queries, issue db.Issue) (bool, error) {
	if issue.Status == "in_review" || issue.Status == statusNeedDecision {
		return true, nil
	}
	open, err := q.HasOpenDecisionRequestForIssue(ctx, db.HasOpenDecisionRequestForIssueParams{WorkspaceID: issue.WorkspaceID, IssueID: issue.ID})
	return open, err
}

func wakeupHasWatchAlways(w db.IssueWakeup) bool {
	for _, input := range w.WatchInputs {
		if input == watchAlways {
			return true
		}
	}
	return false
}
