package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// ErrWakeupHeadUnchanged refuses a repeat checks_finished rule (CHE-5136).
var ErrWakeupHeadUnchanged = errors.New("head unchanged since the last checks_finished fire")

// headUnchangedError carries the PR head sha that has not changed.
type headUnchangedError struct{ head string }

func (e *headUnchangedError) Error() string {
	return fmt.Sprintf("head %s unchanged since the last checks_finished fire; wait for a new head or use --until-status", e.head)
}

func (e *headUnchangedError) Is(target error) bool { return target == ErrWakeupHeadUnchanged }

// refuseRepeatChecksFinished refuses a new pull_request/checks_finished rule an
// agent registers (source is its run) when that agent's previous rule of the
// kind on the issue already fired successfully for every linked PR head and
// none is pending. Other repeats retain the old fingerprint for baselining.
func refuseRepeatChecksFinished(ctx context.Context, tx pgx.Tx, issueID, source pgtype.UUID, raw []byte) (string, error) {
	var c WakeupCondition
	if !source.Valid || json.Unmarshal(raw, &c) != nil || c.Type != "pull_request" || c.Event != "checks_finished" {
		return "", nil
	}
	var state string
	err := tx.QueryRow(ctx, `SELECT w.condition_state FROM issue_wakeup w
		JOIN agent_task_queue prev ON prev.id=w.source_task_id
		JOIN agent_task_queue cur ON cur.id=$2 AND cur.agent_id=prev.agent_id
		WHERE w.issue_id=$1 AND w.last_task_id IS NOT NULL AND w.system_rule IS NULL
		  AND w.condition->>'type'='pull_request' AND w.condition->>'event'='checks_finished'
		ORDER BY w.created_at DESC LIMIT 1`, issueID, source).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	fired := conditionKeys(state)
	rows, err := tx.Query(ctx, `SELECT pr.head_sha, COALESCE(pr.checks_rollup_state, ''), pr.pr_number::text FROM github_pull_request pr JOIN issue_pull_request ipr ON ipr.pull_request_id=pr.id WHERE ipr.issue_id=$1 AND pr.state<>'closed'
		UNION ALL SELECT pr.head_sha, '', 'vcs:' || pr.id::text FROM vcs_pull_request pr JOIN issue_vcs_pull_request ipr ON ipr.pull_request_id=pr.id WHERE ipr.issue_id=$1 AND pr.state<>'closed'
		ORDER BY 1`, issueID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	first := ""
	for rows.Next() {
		var head, checks, identity string
		if err := rows.Scan(&head, &checks, &identity); err != nil {
			return "", err
		}
		if head == "" {
			continue
		}
		key := identity + "@" + head + ":SUCCESS"
		if fired[key] == 0 || checks == "PENDING" {
			return state, nil
		}
		fired[key]--
		if first == "" {
			first = head
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if first == "" {
		return state, nil
	}
	return "", &headUnchangedError{head: first}
}
