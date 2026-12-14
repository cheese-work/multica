package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// CHE-12341 (CHE-12334 part 3): the check results the in_review gate needs, as
// server facts, so scripts/in-review-gate no longer reads GitHub itself. The
// server returns facts and one conjunction (pass); any merge rule lives in the
// caller.

// SecurityGateCheck is the commit status that carries the cross-lab verdict.
const SecurityGateCheck = "security-gate"

// GateCheckRun is one stored check of the PR head. The snapshot keeps only the
// newest run of each check (ghsnapshot), so a stored row is that newest run.
type GateCheckRun struct {
	Name            string
	Status          string
	Conclusion      string
	IsStatusContext bool
}

// GateChecksInput is what EvaluateGateChecks reads.
type GateChecksInput struct {
	// RequestedHead is the head the caller asks about.
	RequestedHead string
	// PRHead is the PR's own newest head; SnapshotHead is the head the stored
	// checks belong to.
	PRHead, SnapshotHead string
	// Rollup is the stored checks rollup of the snapshot.
	Rollup string
	Runs   []GateCheckRun
	// SnapshotFetchedAt is when the snapshot was last fetched (zero when never).
	// A failed refresh keeps the last snapshot of the same head, so only a recent
	// fetch counts as evidence. Now is the clock (zero means time.Now()).
	SnapshotFetchedAt time.Time
	Now               time.Time
}

// GateCheck is one check in the result. State is passed, failed or pending.
type GateCheck struct {
	Name            string `json:"name"`
	Status          string `json:"status"`
	Conclusion      string `json:"conclusion"`
	State           string `json:"state"`
	IsStatusContext bool   `json:"is_status_context"`
}

// GateSecurity is the security-gate result. State is success, failure, pending
// or missing; only success counts.
type GateSecurity struct {
	Present bool   `json:"present"`
	State   string `json:"state"`
	Success bool   `json:"success"`
}

// GateChecksResult is the contract of GET /api/github/pull-requests/gate-checks.
type GateChecksResult struct {
	// HeadCurrent is true when the requested head is the PR's newest head.
	HeadCurrent bool `json:"head_current"`
	// SnapshotCurrent is true when the stored checks are for the requested head.
	SnapshotCurrent bool `json:"snapshot_current"`
	// SnapshotFresh is true when the stored checks were fetched within
	// admissionSnapshotMaxAge. An old or undated snapshot never passes.
	SnapshotFresh bool         `json:"snapshot_fresh"`
	ChecksRollup  string       `json:"checks_rollup"`
	CIGreen       bool         `json:"ci_green"`
	CIReason      string       `json:"ci_reason"`
	Checks        []GateCheck  `json:"checks"`
	SecurityGate  GateSecurity `json:"security_gate"`
	// Pass is ci_green and security_gate.success together.
	Pass bool `json:"pass"`
}

var (
	gatePassing = []string{"success", "neutral", "skipped"}
	gateFailing = []string{"failure", "cancelled", "timed_out", "action_required", "startup_failure", "stale", "error"}
)

func gateCheckState(r GateCheckRun) string {
	if r.Status != "completed" {
		return "pending"
	}
	switch c := strings.ToLower(r.Conclusion); {
	case slices.Contains(gatePassing, c):
		return "passed"
	case slices.Contains(gateFailing, c):
		return "failed"
	}
	return "pending" // an unknown conclusion is not evidence of a pass
}

// EvaluateGateChecks decides the gate facts from stored rows. It never reports
// green on weak evidence: a moved head, a snapshot of another head, a rollup
// that is not SUCCESS, an old or undated snapshot, no checks, a check that failed or is unfinished, or no
// check that actually succeeded all fail it with a reason. A check with
// several stored rows fails when any row is not passing.
func EvaluateGateChecks(in GateChecksInput) GateChecksResult {
	res := GateChecksResult{
		HeadCurrent:     in.RequestedHead != "" && in.RequestedHead == in.PRHead,
		SnapshotCurrent: in.RequestedHead != "" && in.RequestedHead == in.SnapshotHead,
		ChecksRollup:    in.Rollup,
		Checks:          make([]GateCheck, 0, len(in.Runs)),
	}
	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}
	res.SnapshotFresh = !in.SnapshotFetchedAt.IsZero() && now.Sub(in.SnapshotFetchedAt) <= admissionSnapshotMaxAge
	var failed, pending []string
	succeeded := false
	security := ""
	for _, r := range in.Runs {
		state := gateCheckState(r)
		res.Checks = append(res.Checks, GateCheck{Name: r.Name, Status: r.Status, Conclusion: r.Conclusion, State: state, IsStatusContext: r.IsStatusContext})
		switch state {
		case "failed":
			failed = append(failed, r.Name)
		case "pending":
			pending = append(pending, r.Name)
		case "passed":
			succeeded = succeeded || strings.EqualFold(r.Conclusion, "success")
		}
		if r.IsStatusContext && r.Name == SecurityGateCheck {
			security = worseGateState(security, map[string]string{"passed": "success", "failed": "failure", "pending": "pending"}[state])
		}
	}
	res.SecurityGate = GateSecurity{Present: security != "", State: security, Success: security == "success"}
	if security == "" {
		res.SecurityGate.State = "missing"
	}

	switch {
	case !res.HeadCurrent:
		res.CIReason = "head " + in.RequestedHead + " is not the PR's newest head"
	case !res.SnapshotCurrent:
		res.CIReason = "stored checks are not for head " + in.RequestedHead
	case !res.SnapshotFresh:
		res.CIReason = "stored checks are old or undated; refresh the snapshot first"
	case len(in.Runs) == 0:
		res.CIReason = "no checks are stored for the head"
	case len(failed) > 0:
		res.CIReason = "checks failed: " + strings.Join(failed, ", ")
	case len(pending) > 0:
		res.CIReason = "checks not finished: " + strings.Join(pending, ", ")
	case in.Rollup != "SUCCESS":
		res.CIReason = fmt.Sprintf("checks rollup is %q, not SUCCESS", in.Rollup)
	case !succeeded:
		res.CIReason = "no check succeeded"
	default:
		res.CIGreen = true
	}
	res.Pass = res.CIGreen && res.SecurityGate.Success
	return res
}

// worseGateState keeps the least favourable of two security-gate states.
func worseGateState(a, b string) string {
	rank := map[string]int{"": 0, "success": 1, "pending": 2, "failure": 3}
	if rank[b] > rank[a] {
		return b
	}
	return a
}

// PullRequestGateChecks reads the stored checks of a pull request after
// checking that c.IssueID is linked to it, as PullRequestSigners does. q must
// run on tx or on the pool.
func PullRequestGateChecks(ctx context.Context, q *db.Queries, c MergeCandidate) (GateChecksResult, error) {
	pull, err := q.GetGitHubPullRequest(ctx, db.GetGitHubPullRequestParams{WorkspaceID: c.WorkspaceID, RepoOwner: c.Owner, RepoName: c.Repo, PrNumber: c.Number})
	if errors.Is(err, pgx.ErrNoRows) {
		return GateChecksResult{}, ErrSignersPRNotStored
	}
	if err != nil {
		return GateChecksResult{}, err
	}
	linked, err := q.ListIssueIDsForPullRequest(ctx, pull.ID)
	if err != nil {
		return GateChecksResult{}, err
	}
	if !slices.Contains(linked, c.IssueID) {
		return GateChecksResult{}, ErrSignersIssueNotLinked
	}
	rows, err := q.ListGateCheckRuns(ctx, db.ListGateCheckRunsParams{PrID: pull.ID, HeadSha: c.HeadSHA})
	if err != nil {
		return GateChecksResult{}, err
	}
	runs := make([]GateCheckRun, 0, len(rows))
	for _, r := range rows {
		runs = append(runs, GateCheckRun{Name: r.Name, Status: r.Status, Conclusion: r.Conclusion.String, IsStatusContext: r.IsStatusContext})
	}
	return EvaluateGateChecks(GateChecksInput{
		RequestedHead: c.HeadSHA, PRHead: pull.HeadSha, SnapshotHead: pull.SnapshotHeadSha,
		Rollup: pull.ChecksRollupState.String, Runs: runs,
		SnapshotFetchedAt: pull.SnapshotFetchedAt.Time,
	}), nil
}
