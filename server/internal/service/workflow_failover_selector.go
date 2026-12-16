package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/agentrolescope"
	"github.com/multica-ai/multica/server/internal/bgagents"
	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/reviewindependence"
	"github.com/multica-ai/multica/server/internal/util"
	"github.com/multica-ai/multica/server/internal/workflowfailover"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// FailoverRejectionCode identifies why one configured alternate was excluded.
type FailoverRejectionCode string

const (
	RejectionBreakerHold     FailoverRejectionCode = "breaker_hold"
	RejectionProviderHold    FailoverRejectionCode = "provider_hold"
	RejectionPaused          FailoverRejectionCode = "paused"
	RejectionRuntimeUnreach  FailoverRejectionCode = "runtime_unreachable"
	RejectionRuntimeMismatch FailoverRejectionCode = "runtime_mismatch"
	RejectionArchived        FailoverRejectionCode = "archived"
	RejectionRoleScope       FailoverRejectionCode = "role_scope"
	RejectionAccessDenied    FailoverRejectionCode = "access_denied"
	RejectionUnknownIdentity FailoverRejectionCode = "unknown_identity"
	RejectionAuthorIdentity  FailoverRejectionCode = "author_identity"
	RejectionAuthorLab       FailoverRejectionCode = "author_lab"
)

// FailoverReason is the normalized outcome stored for a workflow_failover evaluation.
type FailoverReason string

const (
	FailoverReasonNone                            FailoverReason = ""
	FailoverReasonProviderBreakerHold             FailoverReason = "provider_breaker_hold"
	FailoverReasonNoHealthyFallback               FailoverReason = "no_healthy_fallback"
	FailoverReasonProviderDiversityNotSatisfiable FailoverReason = "provider_diversity_not_satisfiable"
)

var (
	ErrExternalEvidenceMissing  = errors.New("workflow failover: external PR evidence snapshot is missing")
	ErrExternalEvidenceChanged  = errors.New("workflow failover: linked PR head binding changed since snapshot")
	ErrFailoverFingerprintStale = errors.New("workflow failover: selection fingerprint changed under lock")
)

// PRCommitsFetcher fetches commits for a linked GitHub PR outside DB write locks.
type PRCommitsFetcher func(ctx context.Context, installationID int64, owner, repo string, number int32) ([]reviewindependence.PRCommit, error)

// PRHeadBinding pins one linked PR's immutable head SHA at snapshot time.
type PRHeadBinding struct {
	PullRequestID pgtype.UUID `json:"pull_request_id"`
	RepoOwner     string      `json:"repo_owner"`
	RepoName      string      `json:"repo_name"`
	PrNumber      int32       `json:"pr_number"`
	HeadSHA       string      `json:"head_sha"`
}

// ExternalPREvidenceSnapshot captures external PR head/author evidence outside
// transaction locks so locked verification makes zero GitHub network calls.
type ExternalPREvidenceSnapshot struct {
	WorkspaceID                  pgtype.UUID
	IssueID                      pgtype.UUID
	ReviewIndependenceConfigured bool
	Bindings                     []PRHeadBinding
	BindingDigest                string
	Commits                      []reviewindependence.PRCommit
	CommitsAvailable             bool
}

// FailoverCandidateEvidence records per-candidate evaluation without secrets or raw errors.
type FailoverCandidateEvidence struct {
	AgentID       string                `json:"agent_id"`
	RuntimeID     string                `json:"runtime_id,omitempty"`
	Provider      string                `json:"provider,omitempty"`
	Lab           string                `json:"lab,omitempty"`
	Admitted      bool                  `json:"admitted"`
	RejectionCode FailoverRejectionCode `json:"rejection_code,omitempty"`
}

// FailoverReviewerFilter carries reviewer-step independence constraints.
type FailoverReviewerFilter struct {
	Values       ReviewValues
	AuthorIDs    map[string]bool
	AuthorValues []string
	AllowedPool  map[string]bool
}

// FailoverSelectionFingerprint captures the immutable decision fingerprint
// compared under catalog -> project -> issue locks.
type FailoverSelectionFingerprint struct {
	ConfigDigest       string `json:"config_digest"`
	OriginalAgentID    string `json:"original_agent_id"`
	SelectedAgentID    string `json:"selected_agent_id,omitempty"`
	SelectedRuntimeID  string `json:"selected_runtime_id,omitempty"`
	OriginalProvider   string `json:"original_provider,omitempty"`
	SelectedProvider   string `json:"selected_provider,omitempty"`
	BreakerState       string `json:"breaker_state,omitempty"`
	PrimaryAdmit       string `json:"primary_admit,omitempty"`
	Reason             string `json:"reason,omitempty"`
	HeadEvidenceDigest string `json:"head_evidence_digest,omitempty"`
	HealthOutcome      string `json:"health_outcome,omitempty"`
}

// FailoverSelectInput is the transaction-bound input to SelectWorkflowFailover.
type FailoverSelectInput struct {
	WorkspaceID      pgtype.UUID
	IssueID          pgtype.UUID
	ProjectID        pgtype.UUID
	ParentID         pgtype.UUID
	Title            string
	Step             string
	IsReview         bool
	PrimaryAgentID   pgtype.UUID
	ActorType        string
	ActorID          string
	OriginatorUserID string
	AccountableID    pgtype.UUID
	CanInvoke        func(ctx context.Context, q *db.Queries, agent db.Agent) (bool, error)
	Reviewer         *FailoverReviewerFilter
	ExternalEvidence *ExternalPREvidenceSnapshot
}

// FailoverDecision is the deterministic result of SelectWorkflowFailover.
type FailoverDecision struct {
	ConfigEnabled     bool
	ConfigMalformed   bool
	ConfigDiagnostic  string
	ConfigDigest      string
	OriginalAgentID   pgtype.UUID
	SelectedAgentID   pgtype.UUID
	SelectedRuntimeID pgtype.UUID
	OriginalProvider  string
	SelectedProvider  string
	BreakerState      string
	PrimaryAdmit      string
	FailoverTriggered bool
	Rerouted          bool
	Reason            FailoverReason
	ObservedAt        time.Time
	Candidates        []FailoverCandidateEvidence
	Fingerprint       FailoverSelectionFingerprint
}

// CaptureExternalPREvidence reads linked PR rows and fetches PR commits outside
// any write transaction lock.
func CaptureExternalPREvidence(ctx context.Context, q *db.Queries, workspaceID, issueID pgtype.UUID, fetchCommits PRCommitsFetcher) (*ExternalPREvidenceSnapshot, error) {
	ws, err := q.GetWorkspace(ctx, workspaceID)
	if err != nil {
		return nil, err
	}
	rv := ReviewValuesFromSettings(ws.Settings)
	prs, err := q.ListPullRequestsByIssue(ctx, issueID)
	if err != nil {
		return nil, err
	}
	bindings := makePRHeadBindings(prs)
	snap := &ExternalPREvidenceSnapshot{
		WorkspaceID:                  workspaceID,
		IssueID:                      issueID,
		ReviewIndependenceConfigured: rv.Configured(),
		Bindings:                     bindings,
		BindingDigest:                digestPRBindings(bindings),
	}
	if !rv.Configured() || len(prs) == 0 || fetchCommits == nil {
		return snap, nil
	}
	var all []reviewindependence.PRCommit
	for _, pr := range prs {
		commits, err := fetchCommits(ctx, pr.InstallationID, pr.RepoOwner, pr.RepoName, pr.PrNumber)
		if err != nil || len(commits) == 0 {
			snap.Commits = nil
			snap.CommitsAvailable = false
			return snap, nil
		}
		all = append(all, commits...)
	}
	snap.Commits = all
	snap.CommitsAvailable = true
	return snap, nil
}

func checkPRBindingsLocked(ctx context.Context, q *db.Queries, workspaceID, issueID pgtype.UUID, snap *ExternalPREvidenceSnapshot) (ReviewValues, []db.ListPullRequestsByIssueRow, error) {
	ws, err := q.GetWorkspace(ctx, workspaceID)
	if err != nil {
		return ReviewValues{}, nil, err
	}
	rv := ReviewValuesFromSettings(ws.Settings)
	prs, err := q.ListPullRequestsByIssue(ctx, issueID)
	if err != nil {
		return ReviewValues{}, nil, err
	}
	if snap == nil {
		return rv, prs, nil
	}
	currentDigest := digestPRBindings(makePRHeadBindings(prs))
	if snap.WorkspaceID != workspaceID || snap.IssueID != issueID || snap.ReviewIndependenceConfigured != rv.Configured() || snap.BindingDigest != currentDigest {
		return rv, prs, ErrExternalEvidenceChanged
	}
	return rv, prs, nil
}

// ValidatePRHeadBindingsLocked checks under lock that a pre-lock PR snapshot
// still matches workspace review_independence configuration and linked PR heads
// without making any external network call.
func ValidatePRHeadBindingsLocked(ctx context.Context, q *db.Queries, workspaceID, issueID pgtype.UUID, snap *ExternalPREvidenceSnapshot) error {
	if snap == nil {
		return ErrExternalEvidenceMissing
	}
	_, _, err := checkPRBindingsLocked(ctx, q, workspaceID, issueID, snap)
	return err
}

// ValidateExternalPREvidenceLocked checks under lock that linked PR heads and
// commit evidence match the pre-lock snapshot without making any network call.
func ValidateExternalPREvidenceLocked(ctx context.Context, q *db.Queries, workspaceID, issueID pgtype.UUID, snap *ExternalPREvidenceSnapshot) error {
	rv, prs, err := checkPRBindingsLocked(ctx, q, workspaceID, issueID, snap)
	if err != nil {
		return err
	}
	if rv.Configured() && len(prs) > 0 && (snap == nil || !snap.CommitsAvailable) {
		return ErrExternalEvidenceMissing
	}
	return nil
}

// SelectWorkflowFailover evaluates configured failover routes deterministically
// using transaction-bound queries and DB time.
func SelectWorkflowFailover(ctx context.Context, q *db.Queries, in FailoverSelectInput) (FailoverDecision, error) {
	dbNow, err := q.GetWorkflowFailoverDBTime(ctx)
	if err != nil {
		return FailoverDecision{}, err
	}
	if !dbNow.Valid {
		return FailoverDecision{}, errors.New("workflow failover: invalid DB clock")
	}
	ws, err := q.GetWorkspace(ctx, in.WorkspaceID)
	if err != nil {
		return FailoverDecision{}, err
	}
	var settings map[string]any
	if len(ws.Settings) > 0 {
		if err := json.Unmarshal(ws.Settings, &settings); err != nil {
			settings = map[string]any{}
		}
	}
	cfgDigest := computeFailoverConfigDigest(settings)
	cfg, cfgErr := workflowfailover.FromSettings(settings)

	dec := FailoverDecision{
		ConfigEnabled:   cfg.Enabled,
		ConfigDigest:    cfgDigest,
		OriginalAgentID: in.PrimaryAgentID,
		SelectedAgentID: in.PrimaryAgentID,
		ObservedAt:      dbNow.Time,
	}
	if cfgErr != nil {
		dec.ConfigMalformed = true
		dec.ConfigDiagnostic = cfgErr.Error()
		dec.Fingerprint = buildFailoverFingerprint(dec, in.ExternalEvidence, "config_malformed")
		return dec, nil
	}

	if !cfg.Enabled {
		dec.Fingerprint = buildFailoverFingerprint(dec, in.ExternalEvidence, "disabled")
		return dec, nil
	}

	primaryID := util.UUIDToString(in.PrimaryAgentID)
	route := cfg.Routes[primaryID]
	if !in.PrimaryAgentID.Valid || len(route) == 0 {
		dec.Fingerprint = buildFailoverFingerprint(dec, in.ExternalEvidence, "unmatched")
		return dec, nil
	}

	primary, err := q.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: in.PrimaryAgentID, WorkspaceID: in.WorkspaceID})
	if errors.Is(err, pgx.ErrNoRows) {
		dec.Fingerprint = buildFailoverFingerprint(dec, in.ExternalEvidence, "primary_missing")
		return dec, nil
	}
	if err != nil {
		return FailoverDecision{}, err
	}
	dec.SelectedRuntimeID = primary.RuntimeID

	primaryProvider, knownPrimary := ResolveModelProvider(primary.Model.String)
	if !knownPrimary {
		dec.PrimaryAdmit = "normal"
		dec.BreakerState = "none"
		dec.Fingerprint = buildFailoverFingerprint(dec, in.ExternalEvidence, "primary_unknown")
		return dec, nil
	}
	dec.OriginalProvider = primaryProvider
	dec.SelectedProvider = primaryProvider

	// The primary's breaker is scoped to its route (CHE-12422); the vendor
	// stays the provider label and the key for policy holds.
	primaryKey, scoped := agentBreakerKey(primary)
	if !scoped {
		primaryKey = primaryProvider
	}
	row, exists, err := providerBreakerRow(ctx, q, in.WorkspaceID, primaryKey)
	if err != nil {
		return FailoverDecision{}, err
	}
	dec.BreakerState = "closed"
	dec.PrimaryAdmit = "normal"
	if exists {
		dec.BreakerState = row.State
		dec.PrimaryAdmit = providerBreakerDisposition(row.State, row.ProbeDue)
	}
	if dec.PrimaryAdmit != "hold" {
		dec.Fingerprint = buildFailoverFingerprint(dec, in.ExternalEvidence, "primary_normal")
		return dec, nil
	}

	if in.IsReview && in.IssueID.Valid {
		if err := ValidateExternalPREvidenceLocked(ctx, q, in.WorkspaceID, in.IssueID, in.ExternalEvidence); err != nil {
			return FailoverDecision{}, err
		}
	}

	dec.FailoverTriggered = true
	holds, holdsErr := ProviderHoldsFromSettings(ws.Settings)
	roleScope := agentrolescope.FromSettings(settings)
	workClass, err := resolveFailoverWorkClass(ctx, q, in, ws, roleScope)
	if err != nil {
		return FailoverDecision{}, err
	}
	projectPrivate := false
	if in.ProjectID.Valid {
		proj, err := q.GetProjectInWorkspace(ctx, db.GetProjectInWorkspaceParams{ID: in.ProjectID, WorkspaceID: in.WorkspaceID})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return FailoverDecision{}, err
		}
		if err == nil && proj.Visibility == projectaccess.VisibilityPrivate {
			projectPrivate = true
		}
	}

	for _, alt := range route {
		ev, altAgent, altProvider, admitted, err := evaluateFailoverAlternate(ctx, q, in, ws, dbNow.Time, holds, holdsErr, roleScope, workClass, projectPrivate, alt)
		if err != nil {
			return FailoverDecision{}, err
		}
		dec.Candidates = append(dec.Candidates, ev)
		if admitted {
			dec.SelectedAgentID = altAgent.ID
			dec.SelectedRuntimeID = altAgent.RuntimeID
			dec.SelectedProvider = altProvider
			dec.Rerouted = true
			dec.Reason = FailoverReasonProviderBreakerHold
			dec.Fingerprint = buildFailoverFingerprint(dec, in.ExternalEvidence, "rerouted:"+alt.AgentID)
			return dec, nil
		}
	}

	if in.IsReview {
		dec.SelectedAgentID = pgtype.UUID{}
		dec.SelectedRuntimeID = pgtype.UUID{}
		dec.SelectedProvider = ""
		dec.Reason = FailoverReasonProviderDiversityNotSatisfiable
		dec.Fingerprint = buildFailoverFingerprint(dec, in.ExternalEvidence, "review_exhausted")
		return dec, nil
	}
	dec.SelectedAgentID = in.PrimaryAgentID
	dec.SelectedRuntimeID = primary.RuntimeID
	dec.SelectedProvider = primaryProvider
	dec.Reason = FailoverReasonNoHealthyFallback
	dec.Fingerprint = buildFailoverFingerprint(dec, in.ExternalEvidence, "work_exhausted")
	return dec, nil
}

// RevalidateWorkflowFailoverLocked re-runs SelectWorkflowFailover on the locked
// transaction queries (zero network calls) and rejects stale fingerprints.
func RevalidateWorkflowFailoverLocked(ctx context.Context, q *db.Queries, in FailoverSelectInput, pre FailoverDecision) (FailoverDecision, error) {
	locked, err := SelectWorkflowFailover(ctx, q, in)
	if err != nil {
		return FailoverDecision{}, err
	}
	if locked.Fingerprint != pre.Fingerprint {
		return FailoverDecision{}, fmt.Errorf("%w: pre=%+v locked=%+v", ErrFailoverFingerprintStale, pre.Fingerprint, locked.Fingerprint)
	}
	return locked, nil
}

func evaluateFailoverAlternate(
	ctx context.Context,
	q *db.Queries,
	in FailoverSelectInput,
	ws db.Workspace,
	dbNow time.Time,
	holds []ProviderHold,
	holdsErr error,
	roleScope agentrolescope.Config,
	workClass string,
	projectPrivate bool,
	alt workflowfailover.Alternative,
) (FailoverCandidateEvidence, db.Agent, string, bool, error) {
	ev := FailoverCandidateEvidence{AgentID: alt.AgentID, RuntimeID: alt.RuntimeID}
	reject := func(code FailoverRejectionCode) (FailoverCandidateEvidence, db.Agent, string, bool, error) {
		ev.RejectionCode = code
		return ev, db.Agent{}, "", false, nil
	}

	if in.IsReview && (in.Reviewer == nil || in.Reviewer.AllowedPool == nil) {
		return reject(RejectionRoleScope)
	}
	if in.Reviewer != nil && in.Reviewer.AllowedPool != nil && !in.Reviewer.AllowedPool[alt.AgentID] {
		return reject(RejectionRoleScope)
	}
	altAgentID, err := util.ParseUUID(alt.AgentID)
	if err != nil {
		return reject(RejectionAccessDenied)
	}
	altRuntimeID, err := util.ParseUUID(alt.RuntimeID)
	if err != nil {
		return reject(RejectionRuntimeMismatch)
	}

	agent, err := q.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: altAgentID, WorkspaceID: in.WorkspaceID})
	if errors.Is(err, pgx.ErrNoRows) {
		return reject(RejectionAccessDenied)
	}
	if err != nil {
		return ev, db.Agent{}, "", false, err
	}
	if agent.ArchivedAt.Valid {
		return reject(RejectionArchived)
	}
	if !agent.RuntimeID.Valid || agent.RuntimeID != altRuntimeID {
		return reject(RejectionRuntimeMismatch)
	}
	rt, err := q.GetAgentRuntimeForWorkspace(ctx, db.GetAgentRuntimeForWorkspaceParams{ID: altRuntimeID, WorkspaceID: in.WorkspaceID})
	if errors.Is(err, pgx.ErrNoRows) {
		return reject(RejectionRuntimeMismatch)
	}
	if err != nil {
		return ev, db.Agent{}, "", false, err
	}
	if rt.Visibility == "private" && rt.OwnerID.Valid && !RuntimeAllowsUser(rt, agent.OwnerID) {
		return reject(RejectionAccessDenied)
	}
	if rt.Status != "online" {
		return reject(RejectionRuntimeUnreach)
	}
	if !bgagents.Eligible(bgagents.Routing, agent, rt.Provider) {
		if agent.Visibility != "workspace" {
			return reject(RejectionAccessDenied)
		}
		return reject(RejectionRuntimeUnreach)
	}
	if ws.SchedulingPausedAt.Valid || agent.SchedulingPausedAt.Valid {
		return reject(RejectionPaused)
	}

	altProvider, known := ResolveModelProvider(agent.Model.String)
	if !known {
		return reject(RejectionUnknownIdentity)
	}
	ev.Provider = altProvider

	if holdsErr != nil {
		return reject(RejectionProviderHold)
	}
	if _, held := findProviderHold(holds, altProvider); held {
		return reject(RejectionProviderHold)
	}
	// The breaker is scoped to the agent's route (CHE-12422); policy holds stay vendor-wide.
	breakerKey, ok := agentBreakerKey(agent)
	if !ok {
		breakerKey = altProvider
	}
	admit, err := ProviderBreakerAdmit(ctx, q, in.WorkspaceID, breakerKey)
	if err != nil {
		return ev, db.Agent{}, "", false, err
	}
	if admit != "normal" {
		return reject(RejectionBreakerHold)
	}

	if _, scoped := roleScope.Scope(alt.AgentID); scoped && !roleScope.Allows(alt.AgentID, workClass) {
		return reject(RejectionRoleScope)
	}

	wsStr := util.UUIDToString(in.WorkspaceID)
	if in.CanInvoke != nil {
		allowed, err := in.CanInvoke(ctx, q, agent)
		if err != nil {
			return ev, db.Agent{}, "", false, err
		}
		if !allowed {
			return reject(RejectionAccessDenied)
		}
	} else if in.ActorType != "" {
		allowed, err := CanActorInvokeAgent(ctx, q, agent, in.ActorType, in.ActorID, in.OriginatorUserID, wsStr)
		if err != nil {
			return ev, db.Agent{}, "", false, err
		}
		if !allowed {
			return reject(RejectionAccessDenied)
		}
	}

	if projectPrivate {
		human, _ := util.ParseUUID(in.OriginatorUserID)
		if !human.Valid && in.ActorType == "member" {
			human, _ = util.ParseUUID(in.ActorID)
		}
		if !human.Valid {
			human = in.AccountableID
		}
		hidden, err := projectaccess.ForPrincipals(ctx, q, in.WorkspaceID, human, agent.OwnerID)
		if err != nil {
			return ev, db.Agent{}, "", false, err
		}
		if !hidden.CanSeeProject(in.ProjectID) {
			return reject(RejectionAccessDenied)
		}
	}

	if in.Reviewer != nil {
		if in.Reviewer.AuthorIDs[alt.AgentID] {
			return reject(RejectionAuthorIdentity)
		}
		lab := in.Reviewer.Values.AgentValue(rt.Provider, agent.Model.String)
		ev.Lab = lab
		if lab == "" || lab == LabUnknown || slices.Contains(in.Reviewer.AuthorValues, LabUnknown) {
			return reject(RejectionUnknownIdentity)
		}
		if slices.Contains(in.Reviewer.AuthorValues, lab) {
			return reject(RejectionAuthorLab)
		}
	}

	ev.Admitted = true
	return ev, agent, altProvider, true, nil
}

func resolveFailoverWorkClass(ctx context.Context, q *db.Queries, in FailoverSelectInput, ws db.Workspace, roleScope agentrolescope.Config) (string, error) {
	parentIdent := ""
	if in.ParentID.Valid {
		parent, err := q.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{ID: in.ParentID, WorkspaceID: in.WorkspaceID})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
		if err == nil {
			parentIdent = fmt.Sprintf("%s-%d", ws.IssuePrefix, parent.Number)
		}
	}
	if in.IsReview {
		return roleScope.ReviewClassOf(in.Title, parentIdent), nil
	}
	return roleScope.ClassOf(in.Title, parentIdent), nil
}

func makePRHeadBindings(prs []db.ListPullRequestsByIssueRow) []PRHeadBinding {
	bindings := make([]PRHeadBinding, len(prs))
	for i, pr := range prs {
		bindings[i] = PRHeadBinding{
			PullRequestID: pr.ID,
			RepoOwner:     pr.RepoOwner,
			RepoName:      pr.RepoName,
			PrNumber:      pr.PrNumber,
			HeadSHA:       pr.HeadSha,
		}
	}
	sort.Slice(bindings, func(i, j int) bool {
		return util.UUIDToString(bindings[i].PullRequestID) < util.UUIDToString(bindings[j].PullRequestID)
	})
	return bindings
}

func digestPRBindings(bindings []PRHeadBinding) string {
	h := sha256.New()
	h.Write([]byte(strconv.Itoa(len(bindings))))
	for _, b := range bindings {
		h.Write([]byte{0})
		h.Write([]byte(util.UUIDToString(b.PullRequestID)))
		h.Write([]byte{':'})
		h.Write([]byte(strings.TrimSpace(b.HeadSHA)))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func computeFailoverConfigDigest(settings map[string]any) string {
	subset := map[string]any{}
	for _, key := range []string{workflowfailover.SettingsKey, "provider_holds", agentrolescope.SettingsKey, reviewindependence.SettingsKey} {
		if v, ok := settings[key]; ok {
			subset[key] = v
		}
	}
	raw, _ := json.Marshal(subset)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func buildFailoverFingerprint(dec FailoverDecision, snap *ExternalPREvidenceSnapshot, healthOutcome string) FailoverSelectionFingerprint {
	headDigest := ""
	if snap != nil {
		headDigest = snap.BindingDigest
	}
	return FailoverSelectionFingerprint{
		ConfigDigest:       dec.ConfigDigest,
		OriginalAgentID:    util.UUIDToString(dec.OriginalAgentID),
		SelectedAgentID:    util.UUIDToString(dec.SelectedAgentID),
		SelectedRuntimeID:  util.UUIDToString(dec.SelectedRuntimeID),
		OriginalProvider:   dec.OriginalProvider,
		SelectedProvider:   dec.SelectedProvider,
		BreakerState:       dec.BreakerState,
		PrimaryAdmit:       dec.PrimaryAdmit,
		Reason:             string(dec.Reason),
		HeadEvidenceDigest: headDigest,
		HealthOutcome:      healthOutcome,
	}
}
