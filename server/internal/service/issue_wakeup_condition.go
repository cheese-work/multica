package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/issuestatus"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

// conditionPollInterval bounds how long a platform-evaluated condition can
// stay satisfied before its rule notices. Same-issue field conditions also
// subscribe to the matching event, so they usually react on the next tick.
const (
	conditionPollInterval     = 30 * time.Second
	conditionDiagnosticPrefix = "Condition pending: "
)

// WakeupCondition is a structured predicate the platform evaluates itself, so
// a rule only wakes its agent when the predicate becomes true. It compares
// stored facts (a field value, sub-issue status, a linked pull request's
// state); it does not interpret business meaning.
type WakeupCondition struct {
	// issue_field | children_done | pull_request | other_issue | github_run | merge_eligibility
	Type string `json:"type"`
	// issue_field: status | assignee | label | property
	Field        string          `json:"field,omitempty"`
	Value        json.RawMessage `json:"value,omitempty"`
	AssigneeType string          `json:"assignee_type,omitempty"`
	AssigneeID   string          `json:"assignee_id,omitempty"`
	LabelID      string          `json:"label_id,omitempty"`
	PropertyID   string          `json:"property_id,omitempty"`
	// children_done: a stage number, or every sub-issue when omitted.
	Stage *int32 `json:"stage,omitempty"`
	// EachStage is the child_done system rule's reading of children_done:
	// every stage closing while a later one waits, then every sub-issue
	// closing. Only the platform sets it.
	EachStage bool `json:"each_stage,omitempty"`
	// pull_request: checks_finished | merged | conflicts | dequeued
	Event string `json:"event,omitempty"`
	// other_issue: the watched issue and done | ended | in_review | blocked. The
	// identifier is recorded for display; clients never set it.
	IssueID    string `json:"issue_id,omitempty"`
	State      string `json:"state,omitempty"`
	Identifier string `json:"identifier,omitempty"`
	// github_run: a lowercased owner/name and one selector, either RunID or
	// Workflow (a file name under .github/workflows) plus the run's own
	// HeadSHA. State is completed | waiting.
	Repo     string `json:"repo,omitempty"`
	RunID    int64  `json:"run_id,omitempty"`
	Workflow string `json:"workflow,omitempty"`
	HeadSHA  string `json:"head_sha,omitempty"`
}

var errBadCondition = errors.New("invalid condition")

// These are recoverable observations, not invalid rules or database failures.
// Keep polling so delayed webhooks, snapshots or restored configuration heal.
var (
	errPRSnapshotsUnavailable = errors.New("PR checks cannot be evaluated: GitHub snapshot refresh is unavailable on this server; ask the server administrator to configure the GitHub App snapshot client")
	errPRNotLinked            = errors.New("no pull request is linked to this issue; link the PR to this issue (a parent issue's PR is not included), or wait for the linking webhook")
	errPRSnapshotPending      = errors.New("PR check snapshot is not available yet; inspect this issue's pull-requests snapshot_available field and ask the server administrator to check snapshot refresh if it persists")
	errPRSnapshotRateLimited  = errors.New("PR check snapshot refresh is paused by GitHub rate limit")
	errPRConflictsUnsupported = errors.New("Merge conflicts can only be detected on GitHub pull requests; this issue links only self-hosted (Forgejo/Gitea/GitLab) pull requests")
	errGHRunNoEvents          = errors.New("no GitHub workflow events have been received for this repository; ask the server administrator to check that the GitHub App is subscribed to Workflow run and Workflow job events")
	errGHRunNoMatch           = errors.New("no matching workflow run has been observed yet; the run may not have started, or its event was not delivered")
	errGHRunAgedOut           = errors.New("the run is no longer in the 30-day event cache; the rule keeps its memory but cannot fire again")
	errGHRunStale             = errors.New("the run has shown no event for over 6 hours and is not waiting; its completed delivery may be lost, so redeliver it from the GitHub App's Recent Deliveries or rely on the rule's deadline")
)

func conditionDiagnostic(err error) bool {
	return errors.Is(err, errPRSnapshotsUnavailable) || errors.Is(err, errPRNotLinked) || errors.Is(err, errPRSnapshotPending) || errors.Is(err, errPRSnapshotRateLimited) || errors.Is(err, errPRConflictsUnsupported) ||
		errors.Is(err, errGHRunNoEvents) || errors.Is(err, errGHRunNoMatch) || errors.Is(err, errGHRunAgedOut) || errors.Is(err, errGHRunStale) ||
		errors.Is(err, errMergeFactsUnavailable) || errors.Is(err, errMergePolicyMissing) || errors.Is(err, errMergePauseUnknown)
}

func prSnapshotRateLimitedError(until time.Time) error {
	return fmt.Errorf("%w (until %s); snapshot will refresh when the rate limit clears or on check completion", errPRSnapshotRateLimited, until.UTC().Format(time.RFC3339))
}

func (s *IssueWakeupService) waitingPRRateLimit(ctx context.Context, tx pgx.Tx, issueID pgtype.UUID, event string) (time.Time, bool, error) {
	if s.Tasks == nil || s.Tasks.PRSnapshotRateLimitUntil == nil {
		return time.Time{}, false, nil
	}
	stateFilter := "pr.state <> 'closed'"
	if event == "conflicts" {
		stateFilter = "pr.state IN ('open','draft')"
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT pr.installation_id FROM github_pull_request pr JOIN issue_pull_request ipr ON ipr.pull_request_id=pr.id WHERE ipr.issue_id=$1 AND `+stateFilter, issueID)
	if err != nil {
		return time.Time{}, false, err
	}
	defer rows.Close()
	var earliest time.Time
	pausedAny := false
	for rows.Next() {
		var instID int64
		if err := rows.Scan(&instID); err != nil {
			return time.Time{}, false, err
		}
		if until, paused := s.Tasks.PRSnapshotRateLimitUntil(instID); paused {
			if !pausedAny || until.Before(earliest) {
				earliest = until
				pausedAny = true
			}
		}
	}
	return earliest, pausedAny, rows.Err()
}

func badCondition(msg string) error {
	return fmt.Errorf("%w: %w: %s", ErrWakeupInput, errBadCondition, msg)
}

// conditionHints are the same-issue events that should trigger an early
// evaluation of a normalized condition; the rest is polled.
func conditionHints(c WakeupCondition) []string {
	if c.Type != "issue_field" {
		return nil
	}
	switch c.Field {
	case "status":
		return []string{"issue.status_changed"}
	case "assignee":
		return []string{"issue.assignee_changed"}
	case "label":
		return []string{"issue.labels_changed"}
	case "property":
		return []string{"issue.properties_changed"}
	}
	return nil
}

// validateCondition normalizes a condition against the issue's workspace and
// returns the same-issue events that should trigger an early evaluation.
func validateCondition(ctx context.Context, tx pgx.Tx, issue db.Issue, raw json.RawMessage) (json.RawMessage, []string, error) {
	var c WakeupCondition
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, nil, badCondition("unreadable condition")
	}
	ws := issue.WorkspaceID
	exists := func(sql string, args ...any) (bool, error) {
		var ok bool
		err := tx.QueryRow(ctx, "SELECT EXISTS("+sql+")", args...).Scan(&ok)
		return ok, err
	}
	uuidArg := func(s, what string) (pgtype.UUID, error) {
		id, err := util.ParseUUID(s)
		if err != nil {
			return id, badCondition(what + " must be a UUID")
		}
		return id, nil
	}
	var out WakeupCondition
	switch c.Type {
	case "issue_field":
		out = WakeupCondition{Type: c.Type, Field: c.Field}
		switch c.Field {
		case "status":
			var status string
			if json.Unmarshal(c.Value, &status) != nil || status == "" {
				return nil, nil, badCondition("status value must be a status key")
			}
			if !issuestatus.IsBuiltIn(status) {
				ok, err := exists("SELECT 1 FROM issue_status WHERE workspace_id=$1 AND key=$2", ws, status)
				if err != nil {
					return nil, nil, err
				}
				if !ok {
					return nil, nil, badCondition("unknown status")
				}
			}
			out.Value, _ = json.Marshal(status)
		case "assignee":
			id, err := uuidArg(c.AssigneeID, "assignee_id")
			if err != nil {
				return nil, nil, err
			}
			var ok bool
			switch c.AssigneeType {
			case "member":
				ok, err = exists("SELECT 1 FROM member WHERE workspace_id=$1 AND user_id=$2", ws, id)
			case "agent":
				ok, err = exists("SELECT 1 FROM agent WHERE workspace_id=$1 AND id=$2", ws, id)
			case "squad":
				ok, err = exists("SELECT 1 FROM squad WHERE workspace_id=$1 AND id=$2", ws, id)
			default:
				return nil, nil, badCondition("assignee_type must be member, agent or squad")
			}
			if err != nil {
				return nil, nil, err
			}
			if !ok {
				return nil, nil, badCondition("unknown assignee")
			}
			out.AssigneeType, out.AssigneeID = c.AssigneeType, util.UUIDToString(id)
		case "label":
			id, err := uuidArg(c.LabelID, "label_id")
			if err != nil {
				return nil, nil, err
			}
			ok, err := exists("SELECT 1 FROM issue_label WHERE workspace_id=$1 AND id=$2", ws, id)
			if err != nil {
				return nil, nil, err
			}
			if !ok {
				return nil, nil, badCondition("unknown label")
			}
			out.LabelID = util.UUIDToString(id)
		case "property":
			id, err := uuidArg(c.PropertyID, "property_id")
			if err != nil {
				return nil, nil, err
			}
			ok, err := exists("SELECT 1 FROM issue_property WHERE workspace_id=$1 AND id=$2 AND archived_at IS NULL", ws, id)
			if err != nil {
				return nil, nil, err
			}
			if !ok {
				return nil, nil, badCondition("unknown property")
			}
			value := canonicalWakeupPayload(c.Value)
			if len(c.Value) == 0 || string(value) == "null" || len(value) > 1024 {
				return nil, nil, badCondition("property value must be a JSON value within 1 KB")
			}
			out.PropertyID, out.Value = util.UUIDToString(id), value
		default:
			return nil, nil, badCondition("field must be status, assignee, label or property")
		}
	case "children_done":
		if c.EachStage {
			return nil, nil, badCondition("each_stage is reserved for the platform's sub-issue rule")
		}
		if c.Stage != nil && (*c.Stage < 1 || *c.Stage > 1000) {
			return nil, nil, badCondition("stage must be a positive number")
		}
		out = WakeupCondition{Type: c.Type, Stage: c.Stage}
	case "pull_request":
		if c.Event != "checks_finished" && c.Event != "merged" && c.Event != "conflicts" && c.Event != "dequeued" {
			return nil, nil, badCondition("event must be checks_finished, merged, conflicts or dequeued")
		}
		out = WakeupCondition{Type: c.Type, Event: c.Event}
	case "other_issue":
		id, err := uuidArg(c.IssueID, "issue_id")
		if err != nil {
			return nil, nil, err
		}
		if id == issue.ID {
			return nil, nil, badCondition("watch another issue, not this one")
		}
		if c.State != "done" && c.State != "ended" && c.State != "in_review" && c.State != "blocked" {
			return nil, nil, badCondition("state must be done, ended, in_review or blocked")
		}
		var identifier string
		err = tx.QueryRow(ctx, "SELECT ws.issue_prefix||'-'||i.number FROM issue i JOIN workspace ws ON ws.id=i.workspace_id WHERE i.workspace_id=$1 AND i.id=$2", ws, id).Scan(&identifier)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, badCondition("unknown issue")
		}
		if err != nil {
			return nil, nil, err
		}
		out = WakeupCondition{Type: c.Type, IssueID: util.UUIDToString(id), State: c.State, Identifier: identifier}
	case "github_run":
		// Polled only: ingest writes no issue event a rule could subscribe to.
		var err error
		if out, err = validateGitHubRun(c, func(owner string) (bool, error) {
			return exists("SELECT 1 FROM github_installation WHERE workspace_id=$1 AND lower(account_login)=$2", ws, owner)
		}); err != nil {
			return nil, nil, err
		}
	case "merge_eligibility":
		out = WakeupCondition{Type: c.Type}
	default:
		return nil, nil, badCondition("type must be issue_field, children_done, pull_request, other_issue, github_run or merge_eligibility")
	}
	normalized, _ := json.Marshal(out)
	return normalized, conditionHints(out), nil
}

// checksRollupIgnoringVerdict is the PR rollup a checks_finished rule reads.
// The security-gate status stays PENDING until a cross-lab verdict exists, and
// flows wait for finished checks before asking for it, so a PENDING rollup
// whose only unfinished contexts are verdict statuses reads as SUCCESS. A
// failing check already makes the rollup FAILURE, so only PENDING needs this.
const checksRollupIgnoringVerdict = `CASE WHEN pr.checks_rollup_state='PENDING'
	AND EXISTS (SELECT 1 FROM github_pull_request_check_run cr WHERE cr.pr_id=pr.id AND cr.head_sha=pr.snapshot_head_sha AND NOT (cr.is_status_context AND cr.name='security-gate'))
	AND NOT EXISTS (SELECT 1 FROM github_pull_request_check_run cr WHERE cr.pr_id=pr.id AND cr.head_sha=pr.snapshot_head_sha AND cr.status<>'completed' AND NOT (cr.is_status_context AND cr.name='security-gate'))
	THEN 'SUCCESS' ELSE COALESCE(pr.checks_rollup_state,'') END`

// checksFailureHeld is true when a FAILURE rollup should wait because another
// non-verdict check on the snapshot head is still unfinished (CHE-5422 S2).
// Only checks_finished reads it; the green wake and the other pull_request
// events keep the rollup as it is. A waiting check (environment approval) counts
// as done. The hold applies only when the issue has exactly one linked PR,
// GitHub and self-hosted together; $1 is the issue id.
const checksFailureHeld = `COALESCE(pr.checks_rollup_state='FAILURE'
	AND EXISTS (SELECT 1 FROM github_pull_request_check_run cr WHERE cr.pr_id=pr.id AND cr.head_sha=pr.snapshot_head_sha AND cr.status IN ('queued','in_progress','requested','pending') AND NOT (cr.is_status_context AND cr.name='security-gate'))
	AND (SELECT count(*) FROM issue_pull_request l WHERE l.issue_id=$1) + (SELECT count(*) FROM issue_vcs_pull_request v WHERE v.issue_id=$1) = 1, false)`

// PRChecksRollupIgnoringVerdict is the PR's rollup with checksRollupIgnoringVerdict
// applied, so the green wake and the checks_finished rule read one definition.
func PRChecksRollupIgnoringVerdict(ctx context.Context, db interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}, prID pgtype.UUID) (string, error) {
	var rollup string
	err := db.QueryRow(ctx, `SELECT `+checksRollupIgnoringVerdict+` FROM github_pull_request pr WHERE pr.id=$1`, prID).Scan(&rollup)
	return rollup, err
}

// evaluateCondition reports whether the predicate holds, a fingerprint of the
// satisfying facts (so a rule fires when they change, not on every tick) and a
// small observation for the woken agent's trigger facts.
func (s *IssueWakeupService) evaluateCondition(ctx context.Context, tx pgx.Tx, q *db.Queries, w db.IssueWakeup) (bool, string, map[string]any, error) {
	var c WakeupCondition
	if err := json.Unmarshal(w.Condition, &c); err != nil {
		return false, "", nil, err
	}
	switch c.Type {
	case "blockers_done":
		return evaluateIssueBlockers(ctx, tx, q, w)
	case "issue_field":
		var status, assigneeType string
		var assigneeID pgtype.UUID
		var property json.RawMessage
		var labeled bool
		err := tx.QueryRow(ctx, `SELECT status,COALESCE(assignee_type,''),assignee_id,COALESCE(properties->($2::text),'null'::jsonb),
			EXISTS(SELECT 1 FROM issue_to_label l WHERE l.issue_id=issue.id AND l.label_id::text=$3::text)
			FROM issue WHERE id=$1`, w.IssueID, c.PropertyID, c.LabelID).Scan(&status, &assigneeType, &assigneeID, &property, &labeled)
		if err != nil {
			return false, "", nil, err
		}
		switch c.Field {
		case "status":
			var want string
			_ = json.Unmarshal(c.Value, &want)
			return status == want, "status:" + status, map[string]any{"status": status}, nil
		case "assignee":
			met := assigneeType == c.AssigneeType && util.UUIDToString(assigneeID) == c.AssigneeID
			return met, "assignee:" + assigneeType + ":" + util.UUIDToString(assigneeID), map[string]any{"assignee_type": assigneeType, "assignee_id": util.UUIDToString(assigneeID)}, nil
		case "label":
			return labeled, "label", map[string]any{"label_id": c.LabelID, "attached": labeled}, nil
		case "property":
			value := canonicalWakeupPayload(property)
			return bytes.Equal(value, canonicalWakeupPayload(c.Value)), "property:" + string(value), map[string]any{"property_id": c.PropertyID, "value": json.RawMessage(value)}, nil
		}
	case "children_done":
		children, err := loadSubIssues(ctx, tx, q, w.IssueID, w.WorkspaceID)
		if err != nil {
			return false, "", nil, err
		}
		met, fingerprint, observed := childrenDone(c, children)
		return met, fingerprint, observed, nil
	case "pull_request":
		if c.Event == "dequeued" {
			return evaluatePRDequeued(ctx, tx, q, w)
		}
		// Without the snapshot client GitHub rows are never refreshed, so their
		// checks and mergeability neither satisfy nor stall the rule. Self-hosted VCS rows carry
		// their own commit statuses and are evaluated regardless (#9034).
		githubChecks := c.Event == "merged" || (s.Tasks != nil && s.Tasks.PRSnapshotsEnabled)
		// GitHub reports UNKNOWN while it recomputes mergeability (after any
		// base-branch move). On the same head that keeps the previous verdict,
		// so a recompute does not read as resolved-then-conflicting again.
		previous := conditionKeys(w.ConditionState)
		rows, err := tx.Query(ctx, `SELECT pr.pr_number,pr.state,COALESCE(pr.snapshot_head_sha,''),`+checksRollupIgnoringVerdict+`,pr.head_sha,COALESCE(pr.api_mergeable,''),pr.id::text,pr.repo_owner,pr.repo_name,`+checksFailureHeld+`,
				(SELECT COUNT(*) FROM github_pull_request_check_run cr WHERE cr.pr_id=pr.id AND cr.head_sha=pr.snapshot_head_sha)
			FROM github_pull_request pr JOIN issue_pull_request ipr ON ipr.pull_request_id=pr.id WHERE ipr.issue_id=$1`, w.IssueID)
		if err != nil {
			return false, "", nil, err
		}
		linked, missingSnapshot, waitingOnSnapshot := 0, false, false
		var keys []string
		var prs []map[string]any
		var prRepos [][2]string
		var linkedPRs []linkedPR
		for rows.Next() {
			var number int32
			var state, head, checks, currentHead, mergeable, id, repoOwner, repoName string
			var held bool
			var checkCount int64
			if err = rows.Scan(&number, &state, &head, &checks, &currentHead, &mergeable, &id, &repoOwner, &repoName, &held, &checkCount); err != nil {
				rows.Close()
				return false, "", nil, err
			}
			linked++
			linkedPRs = append(linkedPRs, linkedPR{number: fmt.Sprintf("%d", number), id: id, repo: [2]string{repoOwner, repoName}})
			switch c.Event {
			case "merged":
				if state == "merged" {
					keys = append(keys, fmt.Sprintf("%d", number))
					prs = append(prs, map[string]any{"number": number, "state": state})
					prRepos = append(prRepos, [2]string{repoOwner, repoName})
				}
			case "checks_finished":
				if !githubChecks || state == "closed" {
					continue
				}
				if held {
					waitingOnSnapshot = true
					continue
				}
				// A snapshot from an older head says nothing about the pushed one.
				if head == "" || (currentHead != "" && head != currentHead) {
					missingSnapshot = true
					waitingOnSnapshot = true
					continue
				}
				if slices.Contains([]string{"SUCCESS", "FAILURE", "ERROR"}, checks) {
					checksKey := finishedChecksKey(checks, checkCount)
					keys = append(keys, prChecksKey(number, head, checksKey))
					prs = append(prs, map[string]any{"number": number, "head_sha": head, "checks": strings.ToLower(checks), "checks_key": checksKey, "head_current": head == currentHead})
					prRepos = append(prRepos, [2]string{repoOwner, repoName})
				} else {
					waitingOnSnapshot = true
				}
			case "conflicts":
				if !githubChecks || (state != "open" && state != "draft") {
					continue
				}
				// A verdict for an older head says nothing about the pushed one.
				if head == "" || head != currentHead {
					missingSnapshot = true
					waitingOnSnapshot = true
					continue
				}
				// PR numbers and heads can repeat across repositories (forks).
				key := fmt.Sprintf("%s@%s:conflicting", id, head)
				if mergeable == "CONFLICTING" || ((mergeable == "UNKNOWN" || mergeable == "") && previous[key] > 0) {
					keys = append(keys, key)
					prs = append(prs, map[string]any{"number": number, "head_sha": head, "mergeable": "conflicting"})
					prRepos = append(prRepos, [2]string{repoOwner, repoName})
				} else {
					waitingOnSnapshot = true
				}
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return false, "", nil, err
		}
		// The kill switch (CHE-2220) drops a halted repository's PRs from what
		// the rule reports. Their keys stay in the fingerprint, so a resume does
		// not replay them; conditionDropped keeps them from starting a run.
		var haltedPRs []string
		if prs, haltedPRs, err = splitHaltedPRs(ctx, q, w.WorkspaceID, prs, prRepos, linkedPRs); err != nil {
			return false, "", nil, err
		}
		// Self-hosted VCS pull requests (Forgejo/Gitea/GitLab) live in their own
		// tables. Roll up each PR's commit statuses for its current head sha,
		// grouped by PR id like ListVCSPullRequestsByIssue: any failed status =
		// FAILURE, all passed (at least one) = SUCCESS, pending or none = not
		// finished. PR numbers and shas can repeat across connections and
		// repositories, so both the rollup and the fingerprint key on the PR id.
		vcsLinked := 0
		vcsRows, err := tx.Query(ctx, `SELECT pr.id,pr.pr_number,pr.provider,pr.state,pr.head_sha,
				COALESCE(SUM(CASE WHEN cs.state='failed' THEN 1 ELSE 0 END),0),
				COALESCE(SUM(CASE WHEN cs.state='pending' THEN 1 ELSE 0 END),0),
				COUNT(cs.state)
			FROM vcs_pull_request pr
			JOIN issue_vcs_pull_request ipr ON ipr.pull_request_id=pr.id
			LEFT JOIN vcs_commit_status cs ON cs.connection_id=pr.connection_id AND cs.sha=pr.head_sha AND pr.head_sha<>''
			WHERE ipr.issue_id=$1
			GROUP BY pr.id`, w.IssueID)
		if err != nil {
			return false, "", nil, err
		}
		for vcsRows.Next() {
			var id pgtype.UUID
			var number int32
			var provider, state, head string
			var failed, pending, total int64
			if err = vcsRows.Scan(&id, &number, &provider, &state, &head, &failed, &pending, &total); err != nil {
				vcsRows.Close()
				return false, "", nil, err
			}
			vcsLinked++
			switch c.Event {
			case "merged":
				if state == "merged" {
					keys = append(keys, "vcs:"+util.UUIDToString(id))
					prs = append(prs, map[string]any{"number": number, "provider": provider, "state": state})
				}
			case "checks_finished":
				if state == "closed" {
					continue
				}
				checks := ""
				switch {
				case failed > 0:
					checks = "FAILURE"
				case total > 0 && pending == 0:
					checks = "SUCCESS"
				}
				if head != "" && checks != "" {
					checksKey := finishedChecksKey(checks, total)
					keys = append(keys, fmt.Sprintf("vcs:%s@%s:%s", util.UUIDToString(id), head, checksKey))
					prs = append(prs, map[string]any{"number": number, "provider": provider, "head_sha": head, "checks": strings.ToLower(checks), "checks_key": checksKey, "head_current": true})
				}
			}
		}
		vcsRows.Close()
		if err := vcsRows.Err(); err != nil {
			return false, "", nil, err
		}
		// Any matching PR satisfies the rule; diagnostics only explain a wait.
		if len(keys) == 0 {
			if linked == 0 && vcsLinked == 0 {
				// Without the snapshot client a GitHub PR cannot finish a checks
				// rule but a self-hosted VCS PR can, so blame the missing client
				// only when the workspace has no VCS connection to link one from.
				// Conflicts need snapshots whichever PR is linked.
				if !githubChecks {
					var hasVCS bool
					if c.Event == "checks_finished" {
						if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM vcs_connection WHERE workspace_id=$1)", w.WorkspaceID).Scan(&hasVCS); err != nil {
							return false, "", nil, err
						}
					}
					if !hasVCS {
						return false, "", nil, errPRSnapshotsUnavailable
					}
				}
				return false, "", nil, errPRNotLinked
			}
			// GitHub PRs cannot progress without the snapshot client; a rule
			// that also has VCS PRs waits for their statuses.
			if !githubChecks && linked > 0 {
				return false, "", nil, errPRSnapshotsUnavailable
			}
			if c.Event == "conflicts" && linked == 0 {
				return false, "", nil, errPRConflictsUnsupported
			}
			if c.Event != "merged" && waitingOnSnapshot {
				if until, paused, err := s.waitingPRRateLimit(ctx, tx, w.IssueID, c.Event); err != nil {
					return false, "", nil, err
				} else if paused {
					return false, "", nil, prSnapshotRateLimitedError(until)
				}
			}
			if c.Event != "merged" && missingSnapshot {
				return false, "", nil, errPRSnapshotPending
			}
		}
		sort.Strings(keys)
		observed := map[string]any{"pull_requests": prs}
		if len(haltedPRs) > 0 {
			observed[haltedPRsField] = haltedPRs
		}
		return len(keys) > 0, "pr:" + strings.Join(keys, ","), observed, nil
	case "github_run":
		return evaluateGitHubRun(ctx, tx, q, w, c)
	case "merge_eligibility":
		return s.evaluateMergeEligibility(ctx, tx, q, w)
	case "other_issue":
		var status string
		var number int32
		err := tx.QueryRow(ctx, "SELECT status,number FROM issue WHERE id=$1 AND workspace_id=$2", c.IssueID, w.WorkspaceID).Scan(&status, &number)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, "", map[string]any{"deleted": true}, nil
		}
		if err != nil {
			return false, "", nil, err
		}
		category, err := issuestatus.CategoryWithError(ctx, q, w.WorkspaceID, status)
		if err != nil {
			return false, "", nil, err
		}
		var met bool
		switch c.State {
		case "done":
			met = category == "done"
		case "ended":
			met = category == "done" || category == "closed"
		case "in_review":
			met = status == "in_review"
		case "blocked":
			met = status == "blocked"
		}
		return met, "issue:" + status, map[string]any{"issue_id": c.IssueID, "status": status}, nil
	}
	return false, "", nil, fmt.Errorf("unknown condition type %q", c.Type)
}

// finishedChecksKey identifies a finished checks result on one head. Checks
// can join a head after its first ones finished (another app creates its runs
// later), so SUCCESS before and after is told apart by how many checks passed.
// SUCCESS means every check finished; FAILURE and ERROR do not wait for the
// rest, so their count would include checks still running and is left out.
func finishedChecksKey(rollup string, checks int64) string {
	if rollup == "SUCCESS" {
		return fmt.Sprintf("%s:%d", rollup, checks)
	}
	return rollup
}

// conditionHintSQL selects the event receipts a condition rule subscribes to.
// They only prompt an early evaluation and never become run inputs.
const conditionHintSQL = "wakeup_id=$1 AND processed_at IS NULL AND event_type NOT IN ('condition.met','wakeup.timeout','wakeup.manual')"

// consumeConditionHints marks the pending hints processed. It also returns the
// agent runs that caused them, or nil when any hint came from elsewhere (a
// person, the platform, or several merged events), so a satisfied condition
// can tell whether the target agent brought it about itself. onlyAdded reports
// that every hint was sub-issues being added or reopened, changes that close
// nothing (false when there was no hint).
func consumeConditionHints(ctx context.Context, tx pgx.Tx, id pgtype.UUID) (hinted bool, causes []string, onlyAdded bool, err error) {
	rows, err := tx.Query(ctx, "UPDATE issue_wakeup_receipt SET processed_at=now() WHERE "+conditionHintSQL+" RETURNING event_type,payload", id)
	if err != nil {
		return false, nil, false, err
	}
	defer rows.Close()
	complete := true
	onlyAdded = true
	for rows.Next() {
		var eventType string
		var raw []byte
		if err := rows.Scan(&eventType, &raw); err != nil {
			return false, nil, false, err
		}
		hinted = true
		var p struct {
			SourceTaskID  string   `json:"source_task_id"`
			SourceTaskIDs []string `json:"source_task_ids"`
			Count         int64    `json:"coalesced_count"`
			Changes       []string `json:"changes"`
		}
		_ = json.Unmarshal(raw, &p)
		switch {
		case p.Count <= 1 && p.SourceTaskID != "":
			causes = append(causes, p.SourceTaskID)
		case len(p.SourceTaskIDs) > 0:
			causes = append(causes, p.SourceTaskIDs...)
		default:
			complete = false
		}
		if eventType != childChangeHint || len(p.Changes) == 0 {
			onlyAdded = false
		}
		for _, change := range p.Changes {
			if change != "attached" && change != "reopened" {
				onlyAdded = false
			}
		}
	}
	if err := rows.Err(); err != nil {
		return false, nil, false, err
	}
	if !complete {
		causes = nil
	}
	return hinted, causes, hinted && onlyAdded, nil
}

// pollCondition evaluates a condition rule when it is due or a related event
// arrived, and returns the next scheduled evaluation. A newly satisfied
// predicate becomes one condition.met input for the ordinary dispatch below.
func (s *IssueWakeupService) pollCondition(ctx context.Context, tx pgx.Tx, q *db.Queries, w db.IssueWakeup, now time.Time) (pgtype.Timestamptz, []db.AgentTaskQueue, error) {
	hinted, causes, _, err := consumeConditionHints(ctx, tx, w.ID)
	if err != nil {
		return w.NextFireAt, nil, err
	}
	if !hinted && w.NextFireAt.Valid && w.NextFireAt.Time.After(now) {
		return w.NextFireAt, nil, nil
	}
	fail := func(err error) (pgtype.Timestamptz, []db.AgentTaskQueue, error) { return w.NextFireAt, nil, err }
	met, fingerprint, observed, err := s.evaluateCondition(ctx, tx, q, w)
	if err != nil && !conditionDiagnostic(err) {
		return fail(err)
	}
	if err = s.reconcilePRSnapshot(ctx, tx, w, err, now); err != nil && !conditionDiagnostic(err) {
		return fail(err)
	}
	if err := saveConditionDiagnostic(ctx, q, w, err); err != nil {
		return fail(err)
	}
	// condition_state dedups a satisfied predicate; each new satisfaction
	// gets its own receipt key.
	state := w.ConditionState
	var condition WakeupCondition
	if err := json.Unmarshal(w.Condition, &condition); err != nil {
		return fail(err)
	}
	isRun := condition.Type == "github_run"
	var withdrawn []db.AgentTaskQueue
	if condition.Type == "merge_eligibility" {
		// Queued work for a candidate that is no longer eligible, or whose state
		// is unknown, goes before anything new is queued (CHE-5122).
		if withdrawn, err = withdrawStaleMergeRuns(ctx, tx, q, w, observedMergeCandidates(observed["pull_requests"])); err != nil {
			return fail(err)
		}
	}
	if met {
		newlyMet := fingerprint != state
		if isRun || condition.Type == "merge_eligibility" || (condition.Type == "pull_request" && condition.Event == "conflicts") {
			newlyMet = conditionNewlyMet(state, fingerprint)
		}
		if newlyMet && !conditionDropped(observed, state, fingerprint, condition.Event == "conflicts") {
			if condition.Type == "merge_eligibility" {
				if observed, err = dedupeMergeCandidates(ctx, tx, w, observed); err != nil {
					return fail(err)
				}
			}
			if observed != nil {
				if err := recordConditionMet(ctx, q, w, observed, causes, now); err != nil {
					return fail(err)
				}
			}
		}
		state = fingerprint
		if isRun {
			state = mergeGitHubRunKeys(w.ConditionState, fingerprint)
		}
	} else if !isRun {
		state = ""
	}
	next := pgtype.Timestamptz{Time: now.Add(conditionPollInterval), Valid: true}
	return next, withdrawn, q.SetWakeupConditionState(ctx, db.SetWakeupConditionStateParams{ID: w.ID, ConditionState: state, NextFireAt: next})
}

// conditionKeys counts the keys of a keyed fingerprint ("pr:" linked PRs,
// "gh:" workflow runs). Checks and merged keys carry only the PR number, so two
// satisfying PRs from different repositories can share a key; the count keeps
// both.
func conditionKeys(fingerprint string) map[string]int {
	keys := map[string]int{}
	for _, prefix := range []string{"pr:", "gh:"} {
		if rest, ok := strings.CutPrefix(fingerprint, prefix); ok && rest != "" {
			for _, key := range strings.Split(rest, ",") {
				keys[key]++
			}
		}
	}
	return keys
}

// conditionNewlyMet reports whether a satisfied predicate is news to the rule.
// A keyed fingerprint holds one key per satisfying PR or run episode, and only
// a key that occurs more often than the rule has seen is news: one PR leaving
// the set (resolved, closed, unlinked) must not wake the agent again for the
// others.
func conditionNewlyMet(previous, current string) bool {
	if !strings.HasPrefix(current, "pr:") && !strings.HasPrefix(current, "gh:") {
		return current != previous
	}
	seen := conditionKeys(previous)
	for key, n := range conditionKeys(current) {
		if n > seen[key] {
			return true
		}
	}
	return false
}

// conditionFiresOnChange reports whether facts already true at registration
// can be ignored. Finished checks may belong to the head the agent just
// replaced, so baselineCondition ignores those, but not checks finished on the
// PR's current head. Completed GitHub runs baseline their prior episodes so a
// rerun watch does not report the previous attempt. Other states fire as soon
// as they hold.
func conditionFiresOnChange(raw []byte) bool {
	var c WakeupCondition
	_ = json.Unmarshal(raw, &c)
	return (c.Type == "pull_request" && c.Event == "checks_finished") || (c.Type == "github_run" && c.State == "completed")
}

// baselineCondition records which facts already satisfy a new or re-enabled
// rule, so it wakes the agent when they change rather than immediately.
func (s *IssueWakeupService) baselineCondition(ctx context.Context, tx pgx.Tx, q *db.Queries, w db.IssueWakeup, now time.Time) error {
	fingerprint, diagnostic, err := s.baselineFingerprint(ctx, tx, q, w)
	if err != nil {
		return err
	}
	return writeConditionBaseline(ctx, q, w, fingerprint, diagnostic, now)
}

// baselineFingerprint reads the facts that already satisfy the rule through tx
// and returns the fingerprint to record, plus the condition's diagnostic.
func (s *IssueWakeupService) baselineFingerprint(ctx context.Context, tx pgx.Tx, q *db.Queries, w db.IssueWakeup) (string, error, error) {
	met, fingerprint, observed, err := s.evaluateCondition(ctx, tx, q, w)
	if err != nil && !conditionDiagnostic(err) {
		return "", nil, err
	}
	if !met {
		fingerprint = ""
	} else if staleOnly, ok := replacedHeadChecks(w.Condition, observed); ok {
		seen := conditionKeys(w.ConditionState)
		keys := conditionKeys(staleOnly)
		for key, count := range conditionKeys(fingerprint) {
			if seen[key] > 0 && keys[key] == 0 {
				keys[key] = min(count, seen[key])
			}
		}
		var parts []string
		for key, count := range keys {
			for range count {
				parts = append(parts, key)
			}
		}
		sort.Strings(parts)
		fingerprint = ""
		if len(parts) > 0 {
			fingerprint = "pr:" + strings.Join(parts, ",")
		}
	}
	return fingerprint, err, nil
}

func writeConditionBaseline(ctx context.Context, q *db.Queries, w db.IssueWakeup, fingerprint string, diagnostic error, now time.Time) error {
	if err := saveConditionDiagnostic(ctx, q, w, diagnostic); err != nil {
		return err
	}
	return q.SetWakeupConditionState(ctx, db.SetWakeupConditionStateParams{ID: w.ID, ConditionState: fingerprint, NextFireAt: pgtype.Timestamptz{Time: now.Add(conditionPollInterval), Valid: true}})
}

// prChecksKey is the fingerprint key of one finished checks result.
func prChecksKey(number any, head, checks string) string {
	return fmt.Sprintf("%v@%s:%s", number, head, strings.ToUpper(checks))
}

// replacedHeadChecks returns the fingerprint a new checks_finished rule
// baselines: only the results on a replaced head, since those are not news.
// A result on a PR's current head stays out of it, so the next poll fires,
// whatever the other linked PRs show. ok is false for any other rule.
func replacedHeadChecks(raw []byte, observed map[string]any) (fingerprint string, ok bool) {
	var c WakeupCondition
	_ = json.Unmarshal(raw, &c)
	if c.Type != "pull_request" || c.Event != "checks_finished" {
		return "", false
	}
	var keys []string
	prs, _ := observed["pull_requests"].([]map[string]any)
	for _, pr := range prs {
		if current, _ := pr["head_current"].(bool); current {
			continue
		}
		head, _ := pr["head_sha"].(string)
		checksKey, _ := pr["checks_key"].(string)
		if checksKey == "" {
			checksKey, _ = pr["checks"].(string)
		}
		keys = append(keys, prChecksKey(pr["number"], head, checksKey))
	}
	if len(keys) == 0 {
		return "", true
	}
	sort.Strings(keys)
	return "pr:" + strings.Join(keys, ","), true
}

// A completed evaluation replaces the previous pass's error with its current
// diagnostic. Later dispatch failures roll this write back and are recorded
// outside the transaction. Avoid rewriting unchanged diagnostics on every poll.
func saveConditionDiagnostic(ctx context.Context, q *db.Queries, w db.IssueWakeup, diagnostic error) error {
	var lastError pgtype.Text
	if diagnostic != nil {
		lastError = pgtype.Text{String: conditionDiagnosticPrefix + diagnostic.Error(), Valid: true}
	}
	if w.LastError == lastError {
		return nil
	}
	return q.NoteWakeupFailure(ctx, db.NoteWakeupFailureParams{ID: w.ID, LastError: lastError})
}

// subIssue is one sub-issue as the children_done condition reads it. Closed
// covers the done and closed status categories; Cancelled is closed without
// finishing.
type subIssue struct {
	ID        pgtype.UUID
	Stage     pgtype.Int4
	Closed    bool
	Cancelled bool
	Backlog   bool
}

func loadSubIssues(ctx context.Context, tx pgx.Tx, q *db.Queries, parent, workspace pgtype.UUID) ([]subIssue, error) {
	rows, err := tx.Query(ctx, "SELECT id,status,stage FROM issue WHERE parent_issue_id=$1 AND workspace_id=$2 ORDER BY id", parent, workspace)
	if err != nil {
		return nil, err
	}
	var children []subIssue
	var statuses []string
	for rows.Next() {
		var ch subIssue
		var status string
		if err = rows.Scan(&ch.ID, &status, &ch.Stage); err != nil {
			rows.Close()
			return nil, err
		}
		children = append(children, ch)
		statuses = append(statuses, status)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	categories := map[string]string{}
	for i, status := range statuses {
		category, ok := categories[status]
		if !ok {
			if category, err = issuestatus.CategoryWithError(ctx, q, workspace, status); err != nil {
				return nil, err
			}
			categories[status] = category
		}
		children[i].Backlog = statuses[i] == "backlog"
		children[i].Closed = category == "done" || category == "closed"
		children[i].Cancelled = category == "closed"
	}
	return children, nil
}

// childrenDone evaluates a children_done condition. A stage condition waits
// for every staged sub-issue up to that stage; without a stage it waits for
// every sub-issue, staged or not.
func childrenDone(c WakeupCondition, children []subIssue) (bool, string, map[string]any) {
	if c.EachStage {
		return stageProgress(children)
	}
	total, done, inStage := 0, 0, 0
	for _, ch := range children {
		if c.Stage != nil && (!ch.Stage.Valid || ch.Stage.Int32 > *c.Stage) {
			continue
		}
		if c.Stage != nil && ch.Stage.Int32 == *c.Stage {
			inStage++
		}
		total++
		if ch.Closed {
			done++
		}
	}
	met := total > 0 && done == total && (c.Stage == nil || inStage > 0)
	return met, fmt.Sprintf("children:%d", total), map[string]any{"finished": done, "total": total}
}

type stageCount struct {
	Stage     int32 `json:"stage,omitempty"`
	Total     int   `json:"total"`
	Closed    int   `json:"closed"`
	Cancelled int   `json:"cancelled"`
}

// stageProgress is the system rule's reading. It holds when a stage and every
// earlier one are closed while a later stage still waits (fingerprint
// stage:N), and when every sub-issue, staged or not, is closed (all). The last
// stage closing on its own does not hold: the wrap-up also waits for unstaged
// sub-issues. The observation lists every stage for the woken agent.
func stageProgress(children []subIssue) (bool, string, map[string]any) {
	counts := map[int32]*stageCount{}
	var stages []int32
	unstaged := stageCount{}
	closed, cancelled := 0, 0
	for _, ch := range children {
		sc := &unstaged
		if ch.Stage.Valid {
			if counts[ch.Stage.Int32] == nil {
				counts[ch.Stage.Int32] = &stageCount{Stage: ch.Stage.Int32}
				stages = append(stages, ch.Stage.Int32)
			}
			sc = counts[ch.Stage.Int32]
		}
		sc.Total++
		if ch.Closed {
			sc.Closed++
			closed++
		}
		if ch.Cancelled {
			sc.Cancelled++
			cancelled++
		}
	}
	slices.Sort(stages)
	list := make([]stageCount, 0, len(stages))
	var closedStage, nextStage int32
	frontier, waiting := false, false
	for _, stage := range stages {
		sc := *counts[stage]
		list = append(list, sc)
		if waiting {
			continue
		}
		if sc.Closed < sc.Total {
			nextStage, waiting = stage, true
			continue
		}
		closedStage, frontier = stage, true
	}
	observed := map[string]any{"total": len(children), "closed": closed, "cancelled": cancelled, "stages": list}
	if unstaged.Total > 0 {
		observed["unstaged"] = unstaged
	}
	switch {
	case len(children) > 0 && closed == len(children):
		observed["all"] = true
		return true, "all", observed
	case frontier && waiting && stageNeedsPromotion(children, nextStage):
		observed["stage"], observed["next_stage"] = closedStage, nextStage
		return true, fmt.Sprintf("stage:%d", closedStage), observed
	}
	return false, "", observed
}

// recordConditionMet turns a newly satisfied condition into one run input. It
// names the agent runs whose changes satisfied it, when all of them are known.
func recordConditionMet(ctx context.Context, q *db.Queries, w db.IssueWakeup, observed map[string]any, causes []string, now time.Time) error {
	visible := make(map[string]any, len(observed))
	for k, v := range observed {
		if k != haltedPRsField {
			visible[k] = v
		}
	}
	facts := map[string]any{"condition": PublicWakeupCondition(w), "observed": visible, "observed_at": now.UTC().Format(time.RFC3339)}
	if len(causes) > 0 {
		facts["source_task_ids"] = causes
	}
	payload, _ := json.Marshal(facts)
	_, err := q.RecordWakeupReceipt(ctx, db.RecordWakeupReceiptParams{ID: dbid.NewV7(), WakeupID: w.ID, Revision: w.Revision, EventKey: "condition:" + now.UTC().Format(time.RFC3339Nano), EventType: wakeupConditionEventType, Payload: payload})
	return err
}

// haltedPRsField carries, in a pull_request condition's observed facts, the
// identities (PR number and row id) of every linked PR in a repository the
// GitHub dispatch kill switch covers, whether or not it matches the condition.
const haltedPRsField = "halted_prs"

// linkedPR is one PR linked to the rule's issue. A fingerprint key starts with
// its number, or with its row id for a conflicts condition.
type linkedPR struct {
	number, id string
	repo       [2]string
}

// splitHaltedPRs returns the matching PRs outside halted repositories, and the
// identities of all linked PRs inside them. repos[i] is the repository of prs[i].
func splitHaltedPRs(ctx context.Context, q *db.Queries, workspaceID pgtype.UUID, prs []map[string]any, repos [][2]string, linked []linkedPR) (live []map[string]any, haltedPRs []string, err error) {
	// Held to the end of the evaluation's transaction: a switch change waits for it, or is seen by it (CHE-2223).
	if err := q.LockGitHubDispatchHaltShared(ctx, workspaceID); err != nil {
		return nil, nil, err
	}
	halted := map[[2]string]bool{}
	isHalted := func(repo [2]string) (bool, error) {
		if h, ok := halted[repo]; ok {
			return h, nil
		}
		h, err := q.GitHubDispatchHalted(ctx, db.GitHubDispatchHaltedParams{WorkspaceID: workspaceID, RepoOwner: repo[0], RepoName: repo[1]})
		halted[repo] = h
		return h, err
	}
	live = prs[:0:0]
	for i, pr := range prs {
		h, err := isHalted(repos[i])
		if err != nil {
			return nil, nil, err
		}
		if !h {
			live = append(live, pr)
		}
	}
	for _, pr := range linked {
		h, err := isHalted(pr.repo)
		if err != nil {
			return nil, nil, err
		}
		if h {
			haltedPRs = append(haltedPRs, pr.number, pr.id)
		}
	}
	return live, haltedPRs, nil
}

// conditionDropped reports a satisfied pull_request condition whose change is
// confined to halted repositories: with their PRs' keys removed from both
// fingerprints, nothing is new to the rule. A halted fact is consumed, never
// queued, whether its PR started matching or stopped (a new pending head).
// additionsOnly follows the conflicts condition, where a key leaving is no news.
// ponytail: keys carry only the PR number, so a number shared by a halted and
// an unhalted repo can hide the unhalted one; widen the key if that bites.
func conditionDropped(observed map[string]any, previous, current string, additionsOnly bool) bool {
	halted, _ := observed[haltedPRsField].([]string)
	if len(halted) == 0 {
		return false
	}
	prev, cur := withoutPRs(previous, halted), withoutPRs(current, halted)
	if additionsOnly {
		return !conditionNewlyMet(prev, cur)
	}
	return prev == cur
}

// withoutPRs removes the keys of the given PR identities from a "pr:" fingerprint.
func withoutPRs(fingerprint string, identities []string) string {
	rest, ok := strings.CutPrefix(fingerprint, "pr:")
	if !ok {
		return fingerprint
	}
	var kept []string
	for _, key := range strings.Split(rest, ",") {
		id, _, _ := strings.Cut(key, "@")
		if key != "" && !slices.Contains(identities, id) {
			kept = append(kept, key)
		}
	}
	if len(kept) == 0 {
		return ""
	}
	return "pr:" + strings.Join(kept, ",")
}

// evaluatePRDequeued reads the dequeue facts the webhook recorded as receipts
// of the issue's pr_dequeued rule (CHE-4231), for the PRs linked now and
// received since this rule was created. A dequeue is an event, not a state the
// snapshot holds, and the updated_at in each receipt key makes every
// dequeue a new fingerprint.
func evaluatePRDequeued(ctx context.Context, tx pgx.Tx, q *db.Queries, w db.IssueWakeup) (bool, string, map[string]any, error) {
	rows, err := tx.Query(ctx, `SELECT r.event_key, pr.pr_number, pr.id::text, pr.repo_owner, pr.repo_name, r.payload->>'head_sha', r.payload->>'reason'
		FROM issue_wakeup dw JOIN issue_wakeup_receipt r ON r.wakeup_id=dw.id
		JOIN github_pull_request pr ON lower(pr.repo_owner)=lower(r.payload->>'repo_owner') AND lower(pr.repo_name)=lower(r.payload->>'repo_name') AND pr.pr_number=(r.payload->>'pr_number')::int
		JOIN issue_pull_request ipr ON ipr.pull_request_id=pr.id AND ipr.issue_id=dw.issue_id
		WHERE dw.issue_id=$1 AND dw.system_rule='pr_dequeued' AND r.created_at>=$2
		ORDER BY r.event_key`, w.IssueID, w.CreatedAt)
	if err != nil {
		return false, "", nil, err
	}
	defer rows.Close()
	var keys []string
	var prs []map[string]any
	var repos [][2]string
	var linked []linkedPR
	for rows.Next() {
		var key, id, repoOwner, repoName string
		var number int32
		var head, reason pgtype.Text
		if err := rows.Scan(&key, &number, &id, &repoOwner, &repoName, &head, &reason); err != nil {
			return false, "", nil, err
		}
		// The key starts with the PR number, like the other pull_request keys,
		// so a halted repository's dequeues are consumed by conditionDropped.
		keys = append(keys, fmt.Sprintf("%d@%s", number, key))
		prs = append(prs, map[string]any{"number": number, "head_sha": head.String, "reason": reason.String})
		repos = append(repos, [2]string{repoOwner, repoName})
		linked = append(linked, linkedPR{number: fmt.Sprintf("%d", number), id: id, repo: [2]string{repoOwner, repoName}})
	}
	if err := rows.Err(); err != nil {
		return false, "", nil, err
	}
	// The kill switch (CHE-2220) consumes a halted repository's dequeues: they
	// stay in the fingerprint, so lifting the halt does not replay them.
	prs, haltedPRs, err := splitHaltedPRs(ctx, q, w.WorkspaceID, prs, repos, linked)
	if err != nil {
		return false, "", nil, err
	}
	observed := map[string]any{"pull_requests": prs}
	if len(haltedPRs) > 0 {
		observed[haltedPRsField] = haltedPRs
	}
	return len(keys) > 0, "pr:" + strings.Join(keys, ","), observed, nil
}

func stageNeedsPromotion(children []subIssue, stage int32) bool {
	for _, ch := range children {
		if ch.Stage.Valid && ch.Stage.Int32 == stage && ch.Backlog && !ch.Closed {
			return true
		}
	}
	return false
}

// snapshotReconcileWindow bounds how long an unavailable PR snapshot is
// actively reconciled (CHE-12368). The window starts when the diagnostic first
// appears and rides the rule's existing poll; it adds no timer of its own.
const snapshotReconcileWindow = 5 * time.Minute

var snapshotGapSince = regexp.MustCompile(`unresolved since (\S+?)[;)]`)

// reconcilePRSnapshot turns a "snapshot not available yet" diagnostic into a
// bounded repair. For five minutes after the gap first shows, each poll asks
// the snapshot pipeline for a priority refresh of the rule's open pull requests
// and the diagnostic says so. After that it stops asking and the diagnostic
// says the reconcile stopped, so the gap stays visible instead of silent; the
// checks-watch sweep and webhooks still refresh the snapshot. The gap's start
// is carried in the stored diagnostic, so no state is added, and an unchanged
// message is not rewritten (saveConditionDiagnostic). Any other evaluation
// result passes through.
func (s *IssueWakeupService) reconcilePRSnapshot(ctx context.Context, tx pgx.Tx, w db.IssueWakeup, diagnostic error, now time.Time) error {
	if diagnostic == nil || !errors.Is(diagnostic, errPRSnapshotPending) || s.Tasks == nil || s.Tasks.PRSnapshotReconcile == nil {
		return diagnostic
	}
	since := now
	if w.LastError.Valid {
		if m := snapshotGapSince.FindStringSubmatch(w.LastError.String); m != nil {
			if at, err := time.Parse(time.RFC3339, m[1]); err == nil && !at.After(now) {
				since = at
			}
		}
	}
	stamp := since.UTC().Format(time.RFC3339)
	if now.Sub(since) > snapshotReconcileWindow {
		return fmt.Errorf("%w (unresolved since %s; automatic reconcile stopped after 5m, the next webhook or checks-watch sweep refreshes it)", errPRSnapshotPending, stamp)
	}
	rows, err := tx.Query(ctx, `SELECT pr.installation_id,pr.repo_owner,pr.repo_name,pr.pr_number
		FROM github_pull_request pr JOIN issue_pull_request ipr ON ipr.pull_request_id=pr.id
		WHERE ipr.issue_id=$1 AND pr.state IN ('open','draft')`, w.IssueID)
	if err != nil {
		return err
	}
	type address struct {
		installation int64
		owner, repo  string
		number       int32
	}
	var open []address
	for rows.Next() {
		var a address
		if err := rows.Scan(&a.installation, &a.owner, &a.repo, &a.number); err != nil {
			rows.Close()
			return err
		}
		open = append(open, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, a := range open {
		s.Tasks.PRSnapshotReconcile(a.installation, a.owner, a.repo, a.number)
	}
	return fmt.Errorf("%w (refresh requested; unresolved since %s; automatic reconcile stops after 5m)", errPRSnapshotPending, stamp)
}
