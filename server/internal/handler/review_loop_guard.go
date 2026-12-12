package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/agentrolescope"
	"github.com/multica-ai/multica/server/internal/designguard"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/planreview"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/pkg/agent"
	"github.com/multica-ai/multica/server/pkg/buildinfo"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

// Review-loop guards (CHE-3243). A reviewer's CHANGES verdict is an agent's
// status write along the step's agent_verdict(CHANGES) exit. It must carry
// findings with a P0 or P1 among them, and it is counted: after maxChangesRounds
// recorded rounds the next one is a decision request instead of another round.

const (
	maxChangesRounds = 3

	activityChangesRequested = "review_changes_requested"
	activityPassed           = "review_passed"
	activityRoundsCapped     = "review_rounds_capped"
	statusAgentReview        = "agent_review"
	statusNeedDecision       = "need_decision"
)

// ReviewFinding is one finding of a review verdict.
type ReviewFinding struct {
	Severity string `json:"severity"`
	Summary  string `json:"summary"`
	// Category tags the kind of mistake (missing_rollback, unverified_claim,
	// scope_creep, ...). The recurring ones become pre-checks (CHE-9307).
	Category string `json:"category,omitempty"`
	// IntroducedByRevision marks a blocker the author's revision caused. From
	// round 2 on it is the only way to add a blocker that round 1 did not list.
	IntroducedByRevision bool `json:"introduced_by_revision,omitempty"`
}

var categoryPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,39}$`)

// errCategoryRequired refuses a verdict whose finding has no valid category tag.
var errCategoryRequired = errors.New("every review finding needs a category tag (lowercase letters, digits, _ or -, at most 40 characters, for example missing_rollback, unverified_claim, scope_creep, missing_test_first, wrong_owner); the top categories of the last 14 days are in `multica issue review-findings`")

// errNewBlockerLate refuses a round-2 or later verdict that adds a blocker.
var errNewBlockerLate = errors.New("a review lists every blocker in round 1; a later round may add a P0 or P1 finding only when the revision introduced it (set introduced_by_revision on that finding); a blocker that round 1 already listed must repeat its round-1 summary")

// validCategories reports whether every category is well formed. An empty one
// passes unless the workspace requires categories (review_findings_category).
func validCategories(findings []ReviewFinding, required bool) bool {
	return !slices.ContainsFunc(findings, func(f ReviewFinding) bool {
		return !(f.Category == "" && !required) && !categoryPattern.MatchString(f.Category)
	})
}

func normSummary(s string) string { return strings.ToLower(strings.Join(strings.Fields(s), " ")) }

// newLateBlocker reports whether a verdict after an earlier recorded round adds
// a P0 or P1 finding that is neither a round-1 blocker nor introduced by the
// revision. priorJSON is the findings JSON of each earlier CHANGES verdict.
func newLateBlocker(findings []ReviewFinding, priorJSON []string) bool {
	listed := map[string]bool{}
	for _, raw := range priorJSON {
		var prior []ReviewFinding
		_ = json.Unmarshal([]byte(raw), &prior)
		for _, f := range prior {
			if f.Severity == "P0" || f.Severity == "P1" {
				listed[normSummary(f.Summary)] = true
			}
		}
	}
	if len(listed) == 0 {
		// No earlier blocker on record (a round without findings): nothing to compare with.
		return false
	}
	return slices.ContainsFunc(findings, func(f ReviewFinding) bool {
		return (f.Severity == "P0" || f.Severity == "P1") && !f.IntroducedByRevision && !listed[normSummary(f.Summary)]
	})
}

// errFindingsRequired refuses a CHANGES verdict without a blocking finding.
var errFindingsRequired = errors.New("a changes-requested verdict needs review_findings with at least one P0 or P1 finding (severity P0-P3); lower findings alone do not send work back")

// blocking reports whether the findings justify sending the work back: every
// severity is valid and one of them is P0 or P1.
func blocking(findings []ReviewFinding) bool {
	found := false
	for _, f := range findings {
		if !slices.Contains([]string{"P0", "P1", "P2", "P3"}, f.Severity) {
			return false
		}
		found = found || f.Severity == "P0" || f.Severity == "P1"
	}
	return found
}

// errVerdictNeedsRun refuses a verdict from an agent without a run on this
// issue: such a write names no reviewed PR or head, so it could not be counted
// or skipped on.
var errVerdictNeedsRun = errors.New("a review verdict must come from the agent's run on this issue (X-Task-ID of a run on this issue); a run of another issue names no reviewed PR or head")

// reviewIndependenceError refuses a PASS verdict whose reviewer is not
// independent of the issue's authors. code is the designguard A-code.
type reviewIndependenceError struct{ code string }

func (e *reviewIndependenceError) Error() string {
	return "the reviewer is not independent of the issue's authors (" + e.code + "); a verdict on a reviewer step needs a reviewer of another lab that did not author this issue"
}

// minReviewFindingRevisionCLI is the first CLI build whose --finding accepts
// "<severity>@<category>@revision:<summary>" (the stamp of commit 079af87397,
// PR #2139). An older CLI cannot send introduced_by_revision, so a round-2
// refusal tells it to update.
const minReviewFindingRevisionCLI = "0.10.0-20261125-1520"

// CLI forms of a --finding value, named in the refusal text and as cli_form.
const (
	cliFindingForm         = `--finding "P1@<category>:<summary>"`
	cliFindingRevisionForm = `--finding "P1@<category>@revision:<summary>"`
)

// cliOutdatedForReviewFinding reports whether the client CLI version is older
// than minReviewFindingRevisionCLI. known is false for any version that is not
// a stamped release (dev, git-describe, plain semver, empty): never "outdated".
func cliOutdatedForReviewFinding(clientVersion string) (outdated, known bool) {
	core, stamp := buildinfo.Split(clientVersion)
	if stamp == "" {
		return false, false
	}
	minCore, minStamp := buildinfo.Split(minReviewFindingRevisionCLI)
	cmp, ok := agent.CompareVersionCores(core, minCore)
	if !ok {
		return false, false
	}
	if cmp == 0 {
		// YYYYMMDD-HHMM orders as a string.
		cmp = strings.Compare(stamp, minStamp)
	}
	return cmp < 0, true
}

func writeReviewLoopError(ctx context.Context, w http.ResponseWriter, err error) bool {
	var independence *reviewIndependenceError
	switch {
	case errors.As(err, &independence):
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error(), "code": independence.code})
	case errors.Is(err, errFindingsRequired):
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error() + "; CLI form: " + cliFindingForm, "code": "review_verdict_findings_required", "cli_form": cliFindingForm})
	case errors.Is(err, errCategoryRequired):
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error() + "; CLI form: " + cliFindingForm, "code": "review_finding_category_required", "cli_form": cliFindingForm})
	case errors.Is(err, errNewBlockerLate):
		msg := err.Error() + "; CLI form: " + cliFindingRevisionForm
		body := map[string]any{"code": "review_round_new_blocker", "cli_form": cliFindingRevisionForm}
		// The client version is client-controlled and only shapes advice text.
		if _, version, _ := middleware.ClientMetadataFromContext(ctx); version != "" {
			if outdated, known := cliOutdatedForReviewFinding(version); known {
				body["client_version"], body["min_client_version"], body["client_outdated"] = version, minReviewFindingRevisionCLI, outdated
				if outdated {
					msg += "; your CLI " + version + " is older than " + minReviewFindingRevisionCLI + "; update the multica CLI"
				}
			}
		}
		body["error"] = msg
		writeJSON(w, http.StatusBadRequest, body)
	case errors.Is(err, errVerdictNeedsRun):
		writeJSON(w, http.StatusForbidden, map[string]any{"error": err.Error(), "code": "review_verdict_run_required"})
	default:
		return false
	}
	return true
}

// explicitAgentMove reports whether the write is an agent's move off a step, the
// only write that can deliver a verdict.
func explicitAgentMove(from string, to pgtype.Text, caller workflowCaller) bool {
	return caller.agent && to.Valid && to.String != from
}

// verdictOf is the verdict a move from a step to a status delivers: "CHANGES",
// "PASS", or "" when no agent_verdict exit leads there. When both exits lead to
// the same status, the findings decide: CHANGES with a P0 or P1, else PASS. The
// guard and the record both resolve through it, with the same findings.
func verdictOf(def *issueworkflow.Definition, from, to string, findings []ReviewFinding) string {
	var pass, changes bool
	for _, e := range def.EdgesOf(from) {
		if g, err := issueworkflow.ParseGuard(e.Guard); err == nil && g.Kind == issueworkflow.GuardAgentVerdict && e.To == to {
			pass = pass || g.Args[0] == "PASS"
			changes = changes || g.Args[0] == "CHANGES"
		}
	}
	if pass && changes {
		if blocking(findings) {
			return "CHANGES"
		}
		return "PASS"
	}
	return def.VerdictOf(from, to)
}

// runReviewHead is the PR lineage and head the verdict's review run was
// dispatched for; both are empty for a run without a PR.
func runReviewHead(run *db.AgentTaskQueue) (prID, head string) {
	if run == nil {
		return "", ""
	}
	var ctxJSON struct {
		HeadSHA string `json:"head_sha"`
	}
	_ = json.Unmarshal(run.Context, &ctxJSON)
	return uuidToString(run.PullRequestID), ctxJSON.HeadSHA
}

// guardChangesVerdict judges an agent's move off a step. For a CHANGES verdict
// it refuses findings without a P0/P1, and when this verdict is the
// maxChangesRounds-th round of the run's PR it rewrites the target to
// need_decision. Any other move passes untouched. It runs again under the
// issue row lock, so concurrent verdicts count one after the other.
func (h *Handler) guardChangesVerdict(ctx context.Context, q *db.Queries, prev db.Issue, params *db.UpdateIssueParams, def *issueworkflow.Definition, caller workflowCaller) error {
	if capped, err := h.reviewRoundsCapped(ctx, q, prev, params, def, caller); err != nil || capped {
		return err
	}
	if !explicitAgentMove(prev.Status, params.Status, caller) {
		return nil
	}
	verdict := verdictOf(def, prev.Status, params.Status.String, caller.findings)
	if verdict == "" {
		return nil
	}
	if caller.run == nil {
		return errVerdictNeedsRun
	}
	required := reviewFindingsCategoryRequired(ctx, q, prev.WorkspaceID)
	if verdict == "PASS" {
		if !validCategories(caller.findings, required) {
			return errCategoryRequired
		}
		return h.guardReviewerIndependence(ctx, q, prev, def, caller)
	}
	if verdict != "CHANGES" {
		return nil
	}
	if !blocking(caller.findings) {
		return errFindingsRequired
	}
	if !validCategories(caller.findings, required) {
		return errCategoryRequired
	}
	prID, head := runReviewHead(caller.run)
	prior, err := q.ListPriorChangesFindingsForPR(ctx, db.ListPriorChangesFindingsForPRParams{IssueID: prev.ID, PullRequestID: prID})
	if err != nil {
		return err
	}
	if newLateBlocker(caller.findings, prior) {
		return errNewBlockerLate
	}
	earlier, err := q.CountChangesRoundsForReviewContext(ctx, db.CountChangesRoundsForReviewContextParams{IssueID: prev.ID, HasPr: prID != ""})
	if err != nil {
		return err
	}
	alreadyCounted := false
	if prID != "" && head != "" {
		alreadyCounted, err = q.HasChangesRoundForHead(ctx, db.HasChangesRoundForHeadParams{IssueID: prev.ID, HeadSha: head})
		if err != nil {
			return err
		}
	}
	limit := h.reviewRoundCap(ctx, q, prev)
	if alreadyCounted || int(earlier)+1 < limit.rounds {
		return nil
	}
	// A plan at its capped round with no critical finding passes with the
	// findings as follow-ups; a critical one still stops for a person.
	if limit.plan && !planreview.Escalates(planFindings(caller.findings)) {
		if target, ok := passTarget(def, prev.Status); ok {
			if err := h.guardReviewerIndependence(ctx, q, prev, def, caller); err != nil {
				return err
			}
			params.Status = pgtype.Text{String: target, Valid: true}
			return nil
		}
	}
	if def.Has(statusNeedDecision) {
		params.Status = pgtype.Text{String: statusNeedDecision, Valid: true}
	}
	return nil
}

// roundLimit is how many CHANGES rounds an issue gets, and whether it is a plan.
type roundLimit struct {
	rounds int
	plan   bool
}

// reviewRoundCap is the issue's round cap: the workspace plan_review.max_rounds
// (default 2) for a plan, design or spec issue (CHE-12321), maxChangesRounds
// for any other. A read error keeps the general cap.
func (h *Handler) reviewRoundCap(ctx context.Context, q *db.Queries, issue db.Issue) roundLimit {
	if (agentrolescope.Config{}).ClassOf(issue.Title, "") != agentrolescope.Plan {
		return roundLimit{rounds: maxChangesRounds}
	}
	ws, err := q.GetWorkspace(ctx, issue.WorkspaceID)
	if err != nil {
		return roundLimit{rounds: maxChangesRounds}
	}
	return roundLimit{rounds: planreview.FromSettings(ws.Settings).MaxRounds, plan: true}
}

func planFindings(findings []ReviewFinding) []planreview.Finding {
	out := make([]planreview.Finding, len(findings))
	for i, f := range findings {
		out[i] = planreview.Finding{Severity: f.Severity, Category: f.Category}
	}
	return out
}

// passTarget is the status the step's agent_verdict(PASS) exit leads to.
func passTarget(def *issueworkflow.Definition, from string) (string, bool) {
	for _, e := range def.EdgesOf(from) {
		if g, err := issueworkflow.ParseGuard(e.Guard); err == nil && g.Kind == issueworkflow.GuardAgentVerdict && g.Args[0] == "PASS" {
			return e.To, true
		}
	}
	return "", false
}

// guardReviewerIndependence refuses a PASS from a step with a reviewer handler
// unless the reviewer's run passes designguard A1 to A5 against every author
// of the issue (CHE-7658 step 14). Authors come from the workflow_role
// evidence of the issue's tasks, never from the current assignee, so a CHANGES
// round or a reassignment cannot drop the first author. Labs come from the
// resolver reviewer routing uses (service.ReviewValues: the workspace
// review_independence setting, else service.LabOf), so a reviewer that routing
// picked as independent is judged by the same values (CHE-12119). It runs
// before the verdict row, so a refusal writes none.
func (h *Handler) guardReviewerIndependence(ctx context.Context, q *db.Queries, prev db.Issue, def *issueworkflow.Definition, caller workflowCaller) error {
	if step, ok := def.Step(prev.Status); !ok || step.Handler.Type != issueworkflow.HandlerReviewer {
		return nil
	}
	ws, err := q.GetWorkspace(ctx, prev.WorkspaceID)
	if err != nil {
		return err
	}
	values := service.ReviewValuesFromSettings(ws.Settings)
	authors, err := service.IssueAuthors(ctx, q, prev.ID, values.AgentValue)
	if err != nil {
		return err
	}
	run := caller.run
	reviewer := designguard.Reviewer{AgentID: uuidToString(run.AgentID), TaskID: uuidToString(run.ID)}
	for _, a := range authors {
		if a.AgentID == reviewer.AgentID {
			return &reviewIndependenceError{code: designguard.CodeSelfReview}
		}
	}
	prs, err := q.ListIssuePullRequestHeads(ctx, prev.ID)
	if err != nil {
		return err
	}
	valueAuthors := authors
	if len(prs) == 0 {
		active := make([]service.IssueAuthor, 0, len(authors))
		for _, a := range authors {
			if a.ActiveRound {
				active = append(active, a)
			}
		}
		if len(active) > 0 {
			valueAuthors = active
		}
	}
	tasks := make([]designguard.Task, 0, len(valueAuthors)+1)
	view := designguard.View{ProvenanceComplete: true}
	for _, a := range valueAuthors {
		view.Authors = append(view.Authors, designguard.Author{Kind: "agent", AgentID: a.AgentID, TaskID: a.TaskID})
		tasks = append(tasks, designguard.Task{ID: a.TaskID, AgentID: a.AgentID, Provider: a.Provider, Model: a.Model})
	}
	if len(authors) == 0 {
		// No agent task authored the issue: a person did.
		view.Authors = []designguard.Author{{Kind: "user"}}
	}
	provider := ""
	if run.RuntimeID.Valid {
		rt, err := q.GetAgentRuntime(ctx, run.RuntimeID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		provider = rt.Provider
	}
	tasks = append(tasks, designguard.Task{ID: reviewer.TaskID, AgentID: reviewer.AgentID, Provider: provider, Model: run.AppliedModel.String})
	code, err := designguard.CheckIndependence(ctx, view, reviewer, "", designguard.Deps{
		Tasks: func(context.Context, []string) ([]designguard.Task, error) { return tasks, nil },
		Lab:   values.AgentValue,
	})
	if err != nil {
		return err
	}
	if code != "" {
		return &reviewIndependenceError{code: code}
	}
	return nil
}

// reviewContextHasPR reports whether the issue's review round count uses its PR
// context: true when the acting run is pinned to a PR or the issue has a linked
// PR with a reviewable head, false for issues without a PR.
func reviewContextHasPR(ctx context.Context, q *db.Queries, issueID pgtype.UUID, run *db.AgentTaskQueue) (bool, error) {
	if prID, _ := runReviewHead(run); prID != "" {
		return true, nil
	}
	head, err := q.GetIssueReviewHeadSha(ctx, issueID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return head != "", nil
}

// reviewRoundsCapped sends an agent's entry into agent_review to need_decision
// once the issue's review context has had maxChangesRounds recorded CHANGES
// verdicts (CHE-6192, CHE-11211, CHE-11061).
func (h *Handler) reviewRoundsCapped(ctx context.Context, q *db.Queries, prev db.Issue, params *db.UpdateIssueParams, def *issueworkflow.Definition, caller workflowCaller) (bool, error) {
	if !caller.agent || !params.Status.Valid || params.Status.String != statusAgentReview || prev.Status == statusAgentReview ||
		!def.Has(statusAgentReview) || !def.Has(statusNeedDecision) {
		return false, nil
	}
	hasPR, err := reviewContextHasPR(ctx, q, prev.ID, caller.run)
	if err != nil {
		return false, err
	}
	rounds, err := q.CountChangesRoundsForReviewContext(ctx, db.CountChangesRoundsForReviewContextParams{IssueID: prev.ID, HasPr: hasPR})
	if err != nil || int(rounds) < h.reviewRoundCap(ctx, q, prev).rounds {
		return false, err
	}
	params.Status = pgtype.Text{String: statusNeedDecision, Valid: true}
	return true, nil
}

// recordRoundsCapped stores the cap, which restarts the count. The decision
// card opens after the commit (openCappedCard): its locks come before the issue
// row lock this write already holds.
func (w *workflowWrite) recordRoundsCapped(ctx context.Context, q *db.Queries, moved db.Issue) error {
	hasPR, err := reviewContextHasPR(ctx, q, moved.ID, w.caller.run)
	if err != nil {
		return err
	}
	rounds, err := q.CountChangesRoundsForReviewContext(ctx, db.CountChangesRoundsForReviewContextParams{IssueID: moved.ID, HasPr: hasPR})
	if err != nil {
		return err
	}
	id, err := recordRoundsCap(ctx, q, moved, w.caller.run.AgentID)
	w.capped = &roundsCap{rounds: int(rounds), activityID: id}
	return err
}

// recordVerdict stores an accepted verdict with its findings, PR and head, in
// the transaction that moves the issue: a CHANGES round is counted exactly when
// the move commits, and the head of the last verdict, PASS or CHANGES, is what
// a later review is skipped on.
func (w *workflowWrite) recordVerdict(ctx context.Context, q *db.Queries, moved db.Issue) error {
	if w == nil || !w.statusExplicit || moved.Status == w.prev.Status {
		return nil
	}
	if w.caller.run != nil && w.pre.Status.String == statusAgentReview && moved.Status == statusNeedDecision {
		return w.recordRoundsCapped(ctx, q, moved)
	}
	prev := w.prev
	def, _, err := issueworkflow.ForIssue(ctx, q, prev.WorkspaceID, prev.WorkflowID, w.pre.ProjectID)
	if err != nil || def == nil {
		return err
	}
	if !explicitAgentMove(prev.Status, w.pre.Status, w.caller) {
		return nil
	}
	action := map[string]string{"CHANGES": activityChangesRequested, "PASS": activityPassed}[verdictOf(def, prev.Status, w.pre.Status.String, w.caller.findings)]
	// A capped plan round that the guard turned into a PASS exit is an effective
	// PASS: it carries no blocker, and its findings are deferred (CHE-12321).
	deferred := planFollowUpsConverted(def, prev, w.pre.Status.String, moved.Status, action)
	if deferred {
		action = activityPassed
	}
	if action == "" || (action == activityPassed && w.handoff != nil && w.handoff.signerMissing != "") {
		// A PASS the workflow could not route to its signer stands for
		// nothing: recording it would make this agent the latest signer while
		// the issue sits in blocked (CHE-9318).
		return nil
	}
	prID, head := runReviewHead(w.caller.run)
	findings, _ := json.Marshal(w.caller.findings)
	record := map[string]string{"findings": string(findings), "pull_request_id": prID, "head_sha": head}
	if deferred {
		record["findings"], record["deferred_findings"] = "[]", string(findings)
	}
	details, _ := json.Marshal(record)
	if _, err = q.CreateActivity(ctx, db.CreateActivityParams{
		ID:          dbid.NewV7(),
		WorkspaceID: prev.WorkspaceID,
		IssueID:     prev.ID,
		ActorType:   strToText("agent"),
		ActorID:     w.caller.run.AgentID,
		Action:      action,
		Details:     details,
	}); err != nil {
		return err
	}
	if deferred {
		_, err = q.CreateComment(ctx, db.CreateCommentParams{
			ID: dbid.NewV7(), IssueID: prev.ID, WorkspaceID: prev.WorkspaceID, AuthorType: "system",
			AuthorID: pgtype.UUID{Valid: true}, Content: planFollowUpChecklist(w.caller.findings), Type: "system",
		})
		return err
	}
	if action != activityChangesRequested || moved.Status != statusNeedDecision || w.pre.Status.String == statusNeedDecision {
		return nil
	}
	// The guard rewrote this CHANGES verdict to need_decision: it was the
	// maxChangesRounds-th distinct reviewed head. Record the cap so the count restarts
	// and the card opens after the commit.
	rounds, err := q.CountChangesRoundsForReviewContext(ctx, db.CountChangesRoundsForReviewContextParams{IssueID: prev.ID, HasPr: prID != ""})
	if err != nil {
		return err
	}
	id, err := recordRoundsCap(ctx, q, moved, w.caller.run.AgentID)
	w.capped = &roundsCap{rounds: int(rounds), activityID: id}
	return err
}

// planFollowUpsConverted reports whether a CHANGES verdict on a plan moved the
// issue along the step's PASS exit instead of the exit the agent named: the
// capped round of guardChangesVerdict (CHE-12321).
func planFollowUpsConverted(def *issueworkflow.Definition, prev db.Issue, requested, moved, action string) bool {
	return action == activityChangesRequested && moved != requested && moved != statusNeedDecision &&
		def.VerdictOf(prev.Status, moved) == "PASS" &&
		(agentrolescope.Config{}).ClassOf(prev.Title, "") == agentrolescope.Plan
}

// planFollowUpChecklist is the comment that carries a capped plan review's
// findings to the implementation: one unchecked item per finding.
func planFollowUpChecklist(findings []ReviewFinding) string {
	var b strings.Builder
	b.WriteString("Plan review reached its round cap. These findings are not blockers; check each one during implementation or code review.\n\n")
	for _, f := range findings {
		category := ""
		if f.Category != "" {
			category = " " + f.Category + ":"
		}
		fmt.Fprintf(&b, "- [ ] [%s]%s %s\n", f.Severity, category, strings.Join(strings.Fields(f.Summary), " "))
	}
	return b.String()
}
