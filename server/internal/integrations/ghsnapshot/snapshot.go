package ghsnapshot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	CausePR       = "pr"       // required, and not red on the base tip or on another run of the head
	CauseInfra    = "infra"    // red on the base tip, or green on another run of the same head
	CauseOptional = "optional" // not required by the base branch rules
	CauseFlaky    = "flaky"    // a passing check that was red on this same head earlier
)

// CheckContext is one normalized check for a PR head. Both check runs and commit
// statuses are flattened into this shape, so
// downstream storage and aggregation are uniform.
type CheckContext struct {
	Name string
	// Status is the normalized lifecycle: "queued", "in_progress", or
	// "completed".
	Status string
	// Conclusion is the normalized result: "success", "failure", "neutral",
	// "cancelled", "skipped", "timed_out", "action_required", "startup_failure",
	// "stale", or "error"; empty while the check is still running.
	Conclusion      string
	DetailsURL      string
	IsStatusContext bool
	// AppID is the GitHub App that produced a check run; 0 for a commit status.
	AppID int64
	// RedCause says why a failing check is red: CausePR, CauseInfra or
	// CauseOptional. Empty means unknown, and no cause is attributed (CHE-3257).
	RedCause string
}

// PRSnapshot is the atomic unit written per fetch. It mirrors exactly what the
// API returned — no incremental inference from webhook events.
type PRSnapshot struct {
	HeadSHA string
	// BaseSHA is the base branch tip the mergeability verdict was computed
	// against; it moves when the base branch advances while the head stays.
	BaseSHA string
	// BaseRef is the base branch the mergeability verdict was computed against.
	BaseRef          string
	Mergeable        string // MERGEABLE / CONFLICTING / UNKNOWN (raw enum)
	MergeStateStatus string // CLEAN / DIRTY / BLOCKED / BEHIND / UNSTABLE / ... (raw enum)
	// RollupState aggregates the current head's check runs and commit statuses.
	// Empty ONLY when HasChecks is false.
	RollupState string
	// HasChecks is false when both API collections are empty. This must NEVER be rendered
	// as passed (acceptance criterion 5).
	HasChecks bool
	Contexts  []CheckContext
	// Closed is true when GitHub reports the PR closed or merged.
	Closed bool
}

// Decided reports whether the snapshot has settled: no check is still running
// and mergeability is known. An undecided snapshot on an open PR drives the
// bounded chase-window re-fetch (refresh.go).
func (s *PRSnapshot) Decided() bool {
	if s.Mergeable == "UNKNOWN" || s.Mergeable == "" {
		return false
	}
	if s.HasChecks {
		switch s.RollupState {
		case "PENDING", "EXPECTED", "":
			return false
		}
	}
	for _, c := range s.Contexts {
		if c.Status != "completed" {
			return false
		}
	}
	return true
}

const (
	maxSnapshotContextPages = 100
	snapshotPageSize        = 100
)

type restPullRequest struct {
	State string `json:"state"`
	Head  struct {
		SHA  string `json:"sha"`
		Ref  string `json:"ref"`
		Repo struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	} `json:"base"`
	Mergeable      *bool  `json:"mergeable"`
	MergeableState string `json:"mergeable_state"`
}

type restCheckRun struct {
	ID         int64     `json:"id"`
	HeadSHA    string    `json:"head_sha"`
	Name       string    `json:"name"`
	Status     string    `json:"status"`
	Conclusion string    `json:"conclusion"`
	DetailsURL string    `json:"details_url"`
	StartedAt  time.Time `json:"started_at"`
	CheckSuite struct {
		ID int64 `json:"id"`
	} `json:"check_suite"`
	App struct {
		ID   int64  `json:"id"`
		Slug string `json:"slug"`
	} `json:"app"`
}

// restWorkflowRun is one GitHub Actions workflow run; each run owns exactly one
// check suite.
type restWorkflowRun struct {
	ID         int64  `json:"id"`
	HeadSHA    string `json:"head_sha"`
	WorkflowID int64  `json:"workflow_id"`
	Event      string `json:"event"`
	HeadBranch string `json:"head_branch"`
	HeadRepo   struct {
		FullName string `json:"full_name"`
	} `json:"head_repository"`
	Status       string `json:"status"`
	Conclusion   string `json:"conclusion"`
	CheckSuiteID int64  `json:"check_suite_id"`
}

func (wr restWorkflowRun) trigger() workflowTrigger {
	return workflowTrigger{wr.WorkflowID, wr.Event, wr.HeadBranch, wr.HeadRepo.FullName}
}

type restStatusContext struct {
	Context   string `json:"context"`
	State     string `json:"state"`
	TargetURL string `json:"target_url"`
}

var actionsRunURL = regexp.MustCompile(`^https://github\.com/[^/]+/[^/]+/actions/runs/([0-9]{1,18})/`)

// actionsRunID returns the workflow run id in a GitHub Actions check run's
// details URL, or 0 when the URL names none.
func actionsRunID(detailsURL string) int64 {
	m := actionsRunURL.FindStringSubmatch(detailsURL)
	if m == nil {
		return 0
	}
	id, _ := strconv.ParseInt(m[1], 10, 64)
	return id
}

// FetchPRSnapshot uses only Pull requests, Checks and Commit statuses read
// permissions. Every page is pinned to one head; a final PR read detects pushes
// before the guarded atomic write in refresh.go.
func FetchPRSnapshot(ctx context.Context, c *Client, installationID int64, owner, repo string, number int32) (*PRSnapshot, error) {
	if !c.Enabled() {
		return nil, errors.New("ghsnapshot: client not configured")
	}
	base := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo)
	prPath := fmt.Sprintf("%s/pulls/%d", base, number)
	pr, err := fetchSnapshotPR(ctx, c, installationID, prPath)
	if err != nil {
		return nil, err
	}
	commitPath := base + "/commits/" + url.PathEscape(pr.Head.SHA)
	runs, err := fetchSnapshotPages[restCheckRun](ctx, c, installationID, commitPath+"/check-runs?filter=latest", "check_runs")
	if err != nil {
		return nil, err
	}
	statuses, err := fetchSnapshotPages[restStatusContext](ctx, c, installationID, commitPath+"/status", "statuses")
	if err != nil {
		return nil, err
	}

	snap := &PRSnapshot{HeadSHA: pr.Head.SHA, Closed: pr.State == "closed"}
	seenRuns := make(map[int64]struct{}, len(runs))
	// RunID is the GitHub Actions workflow run, so two workflows that report the
	// same name under the same App stay separate. 0 for a check outside Actions.
	// Workflow is set instead of RunID when the Actions lookup names the
	// workflow run's workflow and event, so a re-triggered run of the same
	// workflow replaces its predecessor's check of the same name.
	type checkKey struct {
		Name     string
		AppID    int64
		RunID    int64
		Workflow workflowTrigger
	}
	latestIndexes := make(map[checkKey]int, len(runs))
	latestRuns := make([]restCheckRun, 0, len(runs))
	for _, run := range runs {
		if run.ID <= 0 || run.Name == "" || run.HeadSHA != snap.HeadSHA {
			return nil, errors.New("ghsnapshot: invalid check run or mismatched head")
		}
		if _, seen := seenRuns[run.ID]; seen {
			return nil, errors.New("ghsnapshot: duplicate check run during pagination")
		}
		seenRuns[run.ID] = struct{}{}
	}
	superseded, triggers, err := fetchSupersededSuites(ctx, c, installationID, base, snap.HeadSHA, pr.Head.Ref, pr.Head.Repo.FullName, runs)
	if err != nil {
		return nil, err
	}
	for _, run := range runs {
		if _, drop := superseded[run.CheckSuite.ID]; drop {
			continue
		}
		key := checkKey{Name: run.Name, AppID: run.App.ID, RunID: actionsRunID(run.DetailsURL)}
		if workflow, ok := triggers[run.CheckSuite.ID]; ok && key.RunID != 0 {
			key.RunID, key.Workflow = 0, workflow
		}
		if index, exists := latestIndexes[key]; exists {
			previous := latestRuns[index]
			newer := run.ID > previous.ID
			if !run.StartedAt.IsZero() && !previous.StartedAt.IsZero() && !run.StartedAt.Equal(previous.StartedAt) {
				newer = run.StartedAt.After(previous.StartedAt)
			}
			// Across workflow runs of one workflow the workflow run's order
			// decides: a job of an older run can start after the newer run's.
			if key.Workflow != (workflowTrigger{}) {
				if a, b := actionsRunID(run.DetailsURL), actionsRunID(previous.DetailsURL); a != b {
					newer = a > b
				}
			}
			if newer {
				latestRuns[index] = run
			}
		} else {
			latestIndexes[key] = len(latestRuns)
			latestRuns = append(latestRuns, run)
		}
	}
	for _, run := range latestRuns {
		status := normalizeRunStatus(run.Status)
		conclusion := strings.ToLower(run.Conclusion)
		if status != "completed" {
			conclusion = ""
		} else if rollupConclusion(conclusion) == "PENDING" {
			// Unknown/empty conclusions must remain undecided in both the
			// refresh queue and the persisted running-check counts.
			status, conclusion = "queued", ""
		}
		snap.Contexts = append(snap.Contexts, CheckContext{Name: run.Name, Status: status, Conclusion: conclusion, DetailsURL: run.DetailsURL, AppID: run.App.ID})
	}
	seenStatuses := make(map[string]struct{}, len(statuses))
	for _, entry := range statuses {
		if entry.Context == "" {
			return nil, errors.New("ghsnapshot: missing status context")
		}
		if _, seen := seenStatuses[entry.Context]; seen {
			return nil, errors.New("ghsnapshot: duplicate status context during pagination")
		}
		seenStatuses[entry.Context] = struct{}{}
		status, conclusion := normalizeStatusState(entry.State)
		snap.Contexts = append(snap.Contexts, CheckContext{Name: entry.Context, Status: status, Conclusion: conclusion, DetailsURL: entry.TargetURL, IsStatusContext: true})
	}

	latest, err := fetchSnapshotPR(ctx, c, installationID, prPath)
	if err != nil {
		return nil, err
	}
	if latest.Head.SHA != snap.HeadSHA {
		return nil, errors.New("ghsnapshot: pull request head changed during fetch")
	}
	snap.BaseRef = latest.Base.Ref
	snap.BaseSHA = latest.Base.SHA
	snap.Mergeable = "UNKNOWN"
	if latest.Mergeable != nil {
		if *latest.Mergeable {
			snap.Mergeable = "MERGEABLE"
		} else {
			snap.Mergeable = "CONFLICTING"
		}
	}
	snap.MergeStateStatus = strings.ToUpper(latest.MergeableState)
	switch {
	case latest.Mergeable == nil && snap.MergeStateStatus == "DIRTY":
		// GitHub can report `mergeable: null` while `mergeable_state` already
		// says "dirty". A conflict is a decided verdict: keep it.
		snap.Mergeable = "CONFLICTING"
	case latest.Mergeable == nil || snap.MergeStateStatus == "":
		snap.MergeStateStatus = "UNKNOWN"
	}
	snap.HasChecks = len(snap.Contexts) > 0
	if snap.HasChecks {
		snap.RollupState = rollupContexts(snap.Contexts)
	}
	return snap, nil
}

// actionsAppSlug identifies GitHub Actions check runs; only Actions exposes
// which workflow and trigger a check suite belongs to.
const actionsAppSlug = "github-actions"

// fetchSupersededSuites returns the check suites on this head that a newer run
// of the same workflow has replaced, so their check runs stay out of the
// rollup. `filter=latest` only drops older attempts inside one suite; a second
// workflow run on the same head (cancel-in-progress, a re-trigger on `edited`)
// is a separate suite, and its cancelled predecessor would otherwise keep the
// rollup at FAILURE after the newer run goes green.
//
// A suite is dropped only when its workflow run concluded cancelled and a newer
// run of the same workflow for the same event exists on this head. That newer
// run must already have check runs in this snapshot, and must be finished or
// still have one running, so the rollup reads PENDING rather than passing
// before the replacement has reported. A suite from another branch or
// repository than the PR head is dropped as another PR's. A failed run of this
// PR is never dropped here;
// the second result names the workflow and event of every suite, so a failed
// check that a newer run of the same workflow re-reported under its name
// stops counting, and one the newer run did not re-report keeps failing.
//
// Workflow identity is only available through the Actions API. Without the
// optional Actions read permission nothing is dropped and the cancelled run
// still fails the rollup: no Checks-only signal (check name, app, suite order)
// proves two suites come from the same workflow. The lookup also runs only
// when a failing Actions check sits beside another Actions suite.
// workflowTrigger identifies the workflow, event and source branch a workflow
// run belongs to. Several pull requests can share one head commit; their runs
// of the same workflow differ in branch (and repository), so a later success
// for one never replaces another's failure.
type workflowTrigger struct {
	workflow int64
	event    string
	branch   string
	repo     string
}

func fetchSupersededSuites(ctx context.Context, c *Client, installationID int64, base, headSHA, headRef, headRepo string, runs []restCheckRun) (map[int64]struct{}, map[int64]workflowTrigger, error) {
	shown := make(map[int64]struct{})
	running := make(map[int64]struct{})
	failing := false
	for _, run := range runs {
		if run.App.Slug != actionsAppSlug || run.CheckSuite.ID <= 0 {
			continue
		}
		shown[run.CheckSuite.ID] = struct{}{}
		if normalizeRunStatus(run.Status) != "completed" {
			running[run.CheckSuite.ID] = struct{}{}
		} else if rollupConclusion(strings.ToLower(run.Conclusion)) == "FAILURE" {
			failing = true
		}
	}
	if len(shown) < 2 || !failing || !c.tokenCanRead(installationID, "actions") {
		return nil, nil, nil
	}
	workflowRuns, err := fetchSnapshotPages[restWorkflowRun](ctx, c, installationID,
		base+"/actions/runs?exclude_pull_requests=true&head_sha="+url.QueryEscape(headSHA), "workflow_runs")
	if err != nil {
		return nil, nil, err
	}
	newest := make(map[workflowTrigger]restWorkflowRun, len(workflowRuns))
	seen := make(map[int64]struct{}, len(workflowRuns))
	triggers := make(map[int64]workflowTrigger, len(workflowRuns))
	for _, wr := range workflowRuns {
		if wr.ID <= 0 || wr.WorkflowID <= 0 || wr.CheckSuiteID <= 0 || wr.HeadSHA != headSHA {
			return nil, nil, errors.New("ghsnapshot: invalid workflow run or mismatched head")
		}
		if _, dup := seen[wr.ID]; dup {
			return nil, nil, errors.New("ghsnapshot: duplicate workflow run during pagination")
		}
		seen[wr.ID] = struct{}{}
		key := wr.trigger()
		triggers[wr.CheckSuiteID] = key
		if cur, ok := newest[key]; !ok || wr.ID > cur.ID {
			newest[key] = wr
		}
	}
	superseded := make(map[int64]struct{})
	for _, wr := range workflowRuns {
		latest := newest[wr.trigger()]
		if latest.ID == wr.ID || !strings.EqualFold(wr.Conclusion, "cancelled") {
			continue
		}
		if _, ok := shown[latest.CheckSuiteID]; !ok {
			continue
		}
		if _, ok := running[latest.CheckSuiteID]; !ok && !strings.EqualFold(latest.Status, "completed") {
			continue
		}
		superseded[wr.CheckSuiteID] = struct{}{}
	}
	// Another pull request can share this head commit. A workflow run that
	// names a different source branch or repository than this PR's head
	// belongs to that other PR, so a run of this PR's own for the same
	// workflow replaces it. When this PR has no run of that workflow, GitHub
	// still counts the shared commit's check against this PR, so it stays.
	// A run, or a PR, that names no branch or repository is kept.
	ownWorkflows := make(map[int64]struct{})
	for _, wr := range workflowRuns {
		if !foreignRun(wr, headRef, headRepo) {
			ownWorkflows[wr.WorkflowID] = struct{}{}
		}
	}
	for _, wr := range workflowRuns {
		if _, replaced := ownWorkflows[wr.WorkflowID]; replaced && foreignRun(wr, headRef, headRepo) {
			superseded[wr.CheckSuiteID] = struct{}{}
		}
	}
	return superseded, triggers, nil
}

// foreignRun reports whether a workflow run names a source branch or
// repository other than the pull request head's.
func foreignRun(wr restWorkflowRun, headRef, headRepo string) bool {
	return (headRef != "" && wr.HeadBranch != "" && wr.HeadBranch != headRef) ||
		(headRepo != "" && wr.HeadRepo.FullName != "" && !strings.EqualFold(wr.HeadRepo.FullName, headRepo))
}

func fetchSnapshotPR(ctx context.Context, c *Client, installationID int64, path string) (*restPullRequest, error) {
	data, err := c.restGet(ctx, installationID, path)
	if err != nil {
		return nil, err
	}
	var pr restPullRequest
	if json.Unmarshal(data, &pr) != nil || pr.Head.SHA == "" {
		return nil, errors.New("ghsnapshot: malformed pull request data")
	}
	return &pr, nil
}

// Counts must stay consistent across pages. Never commit a truncated collection
// or follow a pagination URL carrying the installation token to another host.
func fetchSnapshotPages[T any](ctx context.Context, c *Client, installationID int64, path, collection string) ([]T, error) {
	var items []T
	expected := -1
	separator := "?"
	if strings.Contains(path, "?") {
		separator = "&"
	}
	for page := 1; page <= maxSnapshotContextPages; page++ {
		data, err := c.restGet(ctx, installationID, fmt.Sprintf("%s%sper_page=%d&page=%d", path, separator, snapshotPageSize, page))
		if err != nil {
			return nil, err
		}
		var envelope map[string]json.RawMessage
		if json.Unmarshal(data, &envelope) != nil {
			return nil, errors.New("ghsnapshot: malformed check page")
		}
		var count *int
		var entries []T
		if json.Unmarshal(envelope["total_count"], &count) != nil || count == nil || *count < 0 ||
			json.Unmarshal(envelope[collection], &entries) != nil || entries == nil || len(entries) > snapshotPageSize {
			return nil, errors.New("ghsnapshot: malformed check collection")
		}
		if expected == -1 {
			expected = *count
		} else if *count != expected {
			return nil, errors.New("ghsnapshot: check count changed during pagination")
		}
		items = append(items, entries...)
		if len(items) > expected {
			return nil, errors.New("ghsnapshot: check collection exceeds reported count")
		}
		if len(items) == expected {
			return items, nil
		}
		if len(entries) == 0 {
			return nil, errors.New("ghsnapshot: truncated check collection")
		}
	}
	return nil, errors.New("ghsnapshot: check-context pagination exceeds page limit")
}

func rollupContexts(contexts []CheckContext) string {
	pending := false
	for _, cc := range contexts {
		if cc.Status != "completed" {
			pending = true
			continue
		}
		switch rollupConclusion(cc.Conclusion) {
		case "FAILURE":
			return "FAILURE"
		case "PENDING":
			pending = true
		}
	}
	if pending {
		return "PENDING"
	}
	return "SUCCESS"
}

func rollupConclusion(conclusion string) string {
	switch conclusion {
	case "failure", "cancelled", "timed_out", "action_required", "startup_failure", "stale", "error":
		return "FAILURE"
	case "success", "neutral", "skipped":
		return "SUCCESS"
	default:
		return "PENDING"
	}
}

// normalizeRunStatus maps a check run status to our lifecycle.
// Only COMPLETED is terminal; QUEUED/IN_PROGRESS/WAITING/PENDING/REQUESTED are
// all still running.
func normalizeRunStatus(s string) string {
	switch strings.ToUpper(s) {
	case "COMPLETED":
		return "completed"
	case "IN_PROGRESS":
		return "in_progress"
	default:
		return "queued"
	}
}

// normalizeStatusState maps a legacy StatusContext.state onto (status,
// conclusion). Empty conclusion means still running.
func normalizeStatusState(s string) (status, conclusion string) {
	switch strings.ToUpper(s) {
	case "SUCCESS":
		return "completed", "success"
	case "FAILURE":
		return "completed", "failure"
	case "ERROR":
		return "completed", "error"
	case "PENDING":
		return "in_progress", ""
	default: // EXPECTED and any unknown state
		return "queued", ""
	}
}

// FetchPullRequest returns the raw REST pull request. Its shape matches the
// webhook pull_request object, so a caller can replay it as an event.
func (client *Client) FetchPullRequest(ctx context.Context, installationID int64, owner, repo string, number int32) (json.RawMessage, error) {
	if !client.Enabled() {
		return nil, errors.New("ghsnapshot: client not configured")
	}
	return client.restGet(ctx, installationID, fmt.Sprintf("/repos/%s/%s/pulls/%d", url.PathEscape(owner), url.PathEscape(repo), number))
}

// FetchPullRequest is Client.FetchPullRequest on the manager's client.
func (manager *Manager) FetchPullRequest(ctx context.Context, installationID int64, owner, repo string, number int32) (json.RawMessage, error) {
	return manager.client.FetchPullRequest(ctx, installationID, owner, repo, number)
}
