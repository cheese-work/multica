// Package proseguard runs local prose-checker preflights before managed agent
// publications.
//
// Line-coordinate contract:
// Callers supply ChangedRanges and receive Finding Line/EndLine positions in
// 1-based LF ("\n") line coordinates matching `git diff -U0`: line 1 starts at
// byte 0 and only "\n" (including "\r\n") advances the line number. Non-LF
// Python splitlines separators (lone "\r", "\v", "\f", U+001C..U+001E, U+0085,
// U+2028 and U+2029) remain on the same LF line so findings and caller ranges
// never diverge, while CandidateSHA256, RawSHA256, BlobSHA256, ByteLength and
// finding ByteOffset/ByteLength always reflect the untouched candidate UTF-8
// bytes.
package proseguard

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/multica-ai/multica/server/internal/guard"
)

const (
	BatchRequestSchema        = "ste-checker-batch-request/1"
	BatchResponseSchema       = "ste-checker-batch-response/1"
	EnforcementEvidenceSchema = "ste-enforcement-evidence/1"
	EnforcementCohort         = "ste-enforcement-shadow"

	CheckerPathEnv = "MULTICA_PROSE_CHECKER"
	CheckerSHAEnv  = "MULTICA_PROSE_CHECKER_SHA256"
	EvidenceDirEnv = "MULTICA_PROSE_EVIDENCE_DIR"
	PythonBinEnv   = "MULTICA_PROSE_PYTHON"
	HarnessEnv     = "MULTICA_HARNESS"

	ModeOff    = "off"
	ModeShadow = "shadow"
	ModeDeny   = "deny"

	EvalClean        = "clean"
	EvalFindings     = "findings"
	EvalCheckerError = "checker-error"
	EvalExcluded     = "excluded"

	DispositionPublish = "publish"
	DispositionRefuse  = "refuse"

	KindPR               = "pr"
	KindVerdict          = "verdict"
	KindHandoff          = "handoff"
	KindComment          = "comment"
	KindIssueDescription = "issue_description"
	KindDecisionRequest  = "decision_request"
	KindAttachment       = "attachment"
	KindDoc              = "doc"
	KindPlan             = "plan"

	ExclusionMergeCommit            = "merge_commit"
	ExclusionVerifiedUpstreamImport = "verified_upstream_import"
	ExclusionUnchangedHistory       = "unchanged_history"
	ExclusionHumanControl           = "human_control"

	MaxCandidateBytes = 1024 * 1024
	MaxBatchBytes     = 10 * 1024 * 1024
	DefaultTimeoutMS  = 2000
	MaxTimeoutMS      = 30000
)

// LineRange is a 1-based inclusive LF ("\n") line range [Start, End].
type LineRange [2]int

// CandidateError carries an explicit caller or checker preflight error.
type CandidateError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ExclusionProvenance derives one of the four contract-allowed exclusion
// reasons from verified caller provenance. Unknown reasons or missing
// provenance yield an explicit checker-error and never grant publish in deny.
type ExclusionProvenance struct {
	Reason         string   `json:"reason"`
	CommitSHA      string   `json:"commit_sha,omitempty"`
	ParentSHAs     []string `json:"parent_shas,omitempty"`
	VerifiedRef    string   `json:"verified_ref,omitempty"`
	VerifiedRefSHA string   `json:"verified_ref_sha,omitempty"`
	BaseSHA256     string   `json:"base_sha256,omitempty"`
}

// Candidate is one prose artifact in a publication batch.
type Candidate struct {
	ID            string               `json:"id"`
	Route         string               `json:"route"`
	Kind          string               `json:"kind"`
	Tool          string               `json:"-"`
	Subcommand    string               `json:"-"`
	Issue         string               `json:"issue,omitempty"`
	Bytes         []byte               `json:"-"`
	HasBytes      bool                 `json:"-"`
	BlobSHA256    string               `json:"blob_sha256,omitempty"`
	ChangedRanges []LineRange          `json:"-"`
	HasRanges     bool                 `json:"-"`
	Exclusion     *ExclusionProvenance `json:"-"`
	Error         *CandidateError      `json:"error,omitempty"`
}

type FindingSpan struct {
	Line       int `json:"line"`
	Col        int `json:"col"`
	EndLine    int `json:"end_line"`
	EndCol     int `json:"end_col"`
	ByteOffset int `json:"byte_offset"`
	ByteLength int `json:"byte_length"`
}

type Violation struct {
	Rule            string      `json:"rule"`
	Tier            string      `json:"tier"`
	EligibleForDeny bool        `json:"eligible_for_deny"`
	Blocking        bool        `json:"blocking"`
	InChangedRange  bool        `json:"in_changed_range"`
	Line            int         `json:"line"`
	Col             int         `json:"col"`
	EndLine         int         `json:"end_line"`
	EndCol          int         `json:"end_col"`
	ByteOffset      int         `json:"byte_offset"`
	ByteLength      int         `json:"byte_length"`
	FindingSpan     FindingSpan `json:"finding_span"`
	Match           string      `json:"match"`
	Message         string      `json:"message"`
	FalsePositive   *bool       `json:"false_positive"`
}

type GuardDecision struct {
	Plugin string `json:"plugin"`
	Action string `json:"action"`
	Line   string `json:"line"`
	Issue  string `json:"issue"`
	Note   string `json:"note"`
}

type CandidateResult struct {
	ID                   string          `json:"id"`
	Route                string          `json:"route"`
	Kind                 string          `json:"kind"`
	Evaluation           string          `json:"evaluation"`
	Disposition          string          `json:"disposition"`
	CandidateSHA256      *string         `json:"candidate_sha256"`
	RawSHA256            *string         `json:"raw_sha256"`
	BlobSHA256           *string         `json:"blob_sha256"`
	ChangedRanges        []LineRange     `json:"changed_ranges"`
	ChangedRangesSHA256  *string         `json:"changed_ranges_sha256"`
	ByteLength           int             `json:"byte_length"`
	Words                int             `json:"words"`
	ElapsedMS            float64         `json:"elapsed_ms"`
	Violations           []Violation     `json:"violations"`
	BlockingCount        int             `json:"blocking_count"`
	ExcludedFindingCount int             `json:"excluded_finding_count"`
	ExclusionReason      *string         `json:"exclusion_reason"`
	Error                *CandidateError `json:"error"`
	GuardDecision        GuardDecision   `json:"guard_decision"`
}

type CheckerIdentity struct {
	Version        string `json:"version"`
	RuleSetVersion string `json:"rule_set_version"`
	CheckerSHA256  string `json:"checker_sha256"`
	PipelineSHA256 string `json:"pipeline_sha256"`
	LinterSHA256   string `json:"linter_sha256"`
}

type PolicySnapshot struct {
	Version         any      `json:"version"`
	Mode            string   `json:"mode"`
	ActiveDenyRules []string `json:"active_deny_rules"`
	PolicySHA256    *string  `json:"policy_sha256"`
}

type RunContext struct {
	RunID     *string `json:"run_id"`
	Harness   string  `json:"harness"`
	Managed   bool    `json:"managed"`
	Agent     string  `json:"agent"`
	Lab       string  `json:"lab"`
	Host      string  `json:"host"`
	Issue     *string `json:"issue"`
	ColdStart bool    `json:"cold_start"`
}

type BatchResponse struct {
	Schema      string            `json:"schema"`
	Evaluation  string            `json:"evaluation"`
	Disposition string            `json:"disposition"`
	ElapsedMS   float64           `json:"elapsed_ms"`
	Checker     CheckerIdentity   `json:"checker"`
	Policy      PolicySnapshot    `json:"policy"`
	Run         RunContext        `json:"run"`
	Candidates  []CandidateResult `json:"candidates"`
	Error       *CandidateError   `json:"error"`
}

// RefusedError is returned when a preflight refuses publication.
type RefusedError struct {
	Message  string
	Response *BatchResponse
}

func (e *RefusedError) Error() string { return e.Message }

// Evaluator runs prose-checker preflights for managed agent publications.
type Evaluator struct {
	Getenv     func(string) string
	WorkDir    string
	Policy     *guard.Policy
	PolicyWarn string
}

// NewFromEnv builds an Evaluator from the process environment and working directory.
func NewFromEnv(getenv func(string) string) *Evaluator {
	if getenv == nil {
		getenv = os.Getenv
	}
	wd, _ := os.Getwd()
	pol, warn := guard.PolicyFromEnv(getenv)
	return &Evaluator{
		Getenv:     getenv,
		WorkDir:    wd,
		Policy:     pol,
		PolicyWarn: warn,
	}
}

// IsManagedRun reports whether getenv carries daemon-managed agent task context.
// Normal human/member invocations have neither MULTICA_TASK_ID nor MULTICA_AGENT_ID.
func IsManagedRun(getenv func(string) string) bool {
	if getenv == nil {
		return false
	}
	return strings.TrimSpace(getenv("MULTICA_TASK_ID")) != "" ||
		strings.TrimSpace(getenv("MULTICA_AGENT_ID")) != ""
}

// HandledInsideCLI reports whether a guarded tool invocation is a Multica CLI
// command that already executes proseguard inside its own Cobra handler, so a
// wrapper such as `multica guard exec multica -- ...` must not double-check it.
func HandledInsideCLI(tool string, args []string) bool {
	base := filepath.Base(tool)
	if base != "multica" && base != "multica.exe" {
		return false
	}
	words := make([]string, 0, 3)
	for _, a := range args {
		if a == "--" {
			break
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		words = append(words, a)
		if len(words) == 3 {
			break
		}
	}
	if len(words) >= 2 && words[0] == "decision" && words[1] == "request" {
		return true
	}
	if len(words) >= 2 && words[0] == "issue" {
		switch words[1] {
		case "create", "update", "edit-description":
			return true
		case "comment":
			return len(words) >= 3 && (words[2] == "add" || words[2] == "update")
		}
	}
	return false
}

// DispositionFor maps (mode, evaluation, blockingCount) to publish or refuse.
func DispositionFor(mode, evaluation string, blockingCount int) string {
	switch mode {
	case ModeOff, ModeShadow:
		return DispositionPublish
	case ModeDeny:
		if evaluation == EvalCheckerError || blockingCount > 0 {
			return DispositionRefuse
		}
		return DispositionPublish
	default:
		return DispositionRefuse
	}
}

func validBatchKind(kind string) bool {
	switch kind {
	case KindPR, KindVerdict, KindHandoff, KindComment, KindIssueDescription,
		KindDecisionRequest, KindAttachment, KindDoc, KindPlan:
		return true
	default:
		return false
	}
}

func inferHarness(getenv func(string) string, managed bool) string {
	if !managed {
		return "human"
	}
	for _, key := range []string{HarnessEnv, "MULTICA_PROSE_HARNESS"} {
		if h := strings.ToLower(strings.TrimSpace(getenv(key))); h != "" {
			switch h {
			case "claude", "codex", "agy", "human", "unknown":
				return h
			}
		}
	}
	agent := strings.ToLower(strings.TrimSpace(getenv("MULTICA_AGENT_NAME")))
	switch {
	case strings.Contains(agent, "claude") || strings.TrimSpace(getenv("CLAUDE_CONFIG_DIR")) != "":
		return "claude"
	case strings.Contains(agent, "codex") || strings.Contains(agent, "gpt") || strings.TrimSpace(getenv("CODEX_HOME")) != "":
		return "codex"
	case strings.Contains(agent, "agy") || strings.Contains(agent, "gemini") || strings.Contains(agent, "antigravity"):
		return "agy"
	default:
		return "unknown"
	}
}

func inferLab(getenv func(string) string) string {
	if lab := strings.ToLower(strings.TrimSpace(getenv("STE_AGENT_LAB"))); lab != "" {
		return lab
	}
	agent := strings.ToLower(strings.TrimSpace(getenv("MULTICA_AGENT_NAME")))
	switch {
	case strings.Contains(agent, "claude"):
		return "anthropic"
	case strings.Contains(agent, "codex") || strings.Contains(agent, "gpt") || strings.Contains(agent, "hermes"):
		return "openai"
	case strings.Contains(agent, "agy") || strings.Contains(agent, "gemini") || strings.Contains(agent, "google"):
		return "google"
	case agent == "":
		return "unknown"
	default:
		return "other"
	}
}

func (ev *Evaluator) getenv(key string) string {
	if ev != nil && ev.Getenv != nil {
		return ev.Getenv(key)
	}
	return os.Getenv(key)
}

func (ev *Evaluator) buildRunContext(issue string, managed bool) RunContext {
	var runID *string
	if v := strings.TrimSpace(ev.getenv("MULTICA_TASK_ID")); v != "" {
		runID = &v
	}
	agent := strings.TrimSpace(ev.getenv("MULTICA_AGENT_NAME"))
	if agent == "" {
		agent = "unknown"
	}
	host := strings.TrimSpace(ev.getenv("MULTICA_HOST"))
	if host == "" {
		if h, err := os.Hostname(); err == nil && strings.TrimSpace(h) != "" {
			host = h
		} else {
			host = "unknown"
		}
	}
	var issuePtr *string
	if strings.TrimSpace(issue) != "" {
		trimmed := strings.TrimSpace(issue)
		issuePtr = &trimmed
	}
	return RunContext{
		RunID:   runID,
		Harness: inferHarness(ev.getenv, managed),
		Managed: managed,
		Agent:   agent,
		Lab:     inferLab(ev.getenv),
		Host:    host,
		Issue:   issuePtr,
	}
}

// Mode returns the effective prose mode ("off", "shadow", or "deny") and whether
// the policy is locked down due to a policy verification failure. Policy lockdown
// maps to "shadow" so managed Multica CLI writes can still report blockers while
// recording a policy-lockdown checker error that blocks promotion.
func (ev *Evaluator) Mode() (mode string, lockdown bool) {
	pol := ev.Policy
	if pol == nil {
		pol, ev.PolicyWarn = guard.PolicyFromEnv(ev.getenv)
		ev.Policy = pol
	}
	if pol.Lockdown() {
		return ModeShadow, true
	}
	if pol == nil || pol.Prose == nil || pol.Prose.Mode == "" {
		return ModeOff, false
	}
	return pol.Prose.Mode, false
}

type batchWireRequest struct {
	Schema     string               `json:"schema"`
	Policy     batchWirePolicy      `json:"policy"`
	Run        RunContext           `json:"run"`
	Candidates []batchWireCandidate `json:"candidates"`
}

type batchWirePolicy struct {
	Version               int      `json:"version"`
	Mode                  string   `json:"mode"`
	ActiveDenyRules       []string `json:"active_deny_rules"`
	PolicySHA256          *string  `json:"policy_sha256,omitempty"`
	ExpectedCheckerSHA256 *string  `json:"expected_checker_sha256,omitempty"`
}

type batchWireCandidate struct {
	ID              string          `json:"id"`
	Route           string          `json:"route"`
	Kind            string          `json:"kind"`
	Issue           string          `json:"issue,omitempty"`
	ContentB64      *string         `json:"content_b64,omitempty"`
	CandidateSHA256 *string         `json:"candidate_sha256,omitempty"`
	BlobSHA256      *string         `json:"blob_sha256,omitempty"`
	ChangedRanges   *[]LineRange    `json:"changed_ranges,omitempty"`
	ExclusionReason *string         `json:"exclusion_reason,omitempty"`
	Error           *CandidateError `json:"error,omitempty"`
}

type preparedCandidate struct {
	in            Candidate
	rawSHA        string
	blobSHA       string
	normRanges    []LineRange
	rangesSHA     string
	lfNormalized  bool
	lfTable       lfLineTable
	preEvalResult *CandidateResult
	wire          batchWireCandidate
}

// Check evaluates candidates for a publication operation.
// On an unmanaged member call it returns immediately without starting Python.
// In deny mode, any blocking finding or checker/policy/log error returns *RefusedError.
func (ev *Evaluator) Check(ctx context.Context, issue string, candidates []Candidate) (*BatchResponse, error) {
	managed := IsManagedRun(ev.getenv)
	if !managed {
		// Normal member invocation outside a daemon-managed agent run: never start Python.
		return &BatchResponse{
			Schema:      BatchResponseSchema,
			Evaluation:  EvalExcluded,
			Disposition: DispositionPublish,
			Policy:      PolicySnapshot{Version: 1, Mode: ModeOff, ActiveDenyRules: []string{}},
			Run:         ev.buildRunContext(issue, false),
		}, nil
	}

	mode, lockdown := ev.Mode()
	runCtx := ev.buildRunContext(issue, true)
	if lockdown {
		msg := ev.PolicyWarn
		if msg == "" {
			msg = "proseguard: workspace guard policy failed verification; recording shadow checker error"
		}
		resp := ev.syntheticTopError(mode, runCtx, "policy-lockdown", msg, candidates)
		_ = ev.writeLogsAndEvidence(resp, candidates)
		return resp, nil
	}

	if len(candidates) == 0 {
		return &BatchResponse{
			Schema:      BatchResponseSchema,
			Evaluation:  EvalClean,
			Disposition: DispositionPublish,
			Policy:      ev.policySnapshot(mode),
			Run:         runCtx,
		}, nil
	}

	if mode == ModeOff {
		results := make([]CandidateResult, 0, len(candidates))
		for i, c := range candidates {
			cid := c.ID
			if cid == "" {
				cid = fmt.Sprintf("%d", i)
			}
			var shaPtr *string
			if c.HasBytes {
				sum := sha256.Sum256(c.Bytes)
				h := hex.EncodeToString(sum[:])
				shaPtr = &h
			}
			results = append(results, CandidateResult{
				ID:              cid,
				Route:           c.Route,
				Kind:            c.Kind,
				Evaluation:      EvalClean,
				Disposition:     DispositionPublish,
				CandidateSHA256: shaPtr,
				RawSHA256:       shaPtr,
				BlobSHA256:      shaPtr,
				ByteLength:      len(c.Bytes),
				Violations:      []Violation{},
				GuardDecision:   buildGuardDecision(ModeOff, EvalClean, 0, cid, c.Route, firstNonEmpty(c.Issue, issue), shaPtr, "ste-checker/1", 1, 0, nil, nil),
			})
		}
		return &BatchResponse{
			Schema:      BatchResponseSchema,
			Evaluation:  EvalClean,
			Disposition: DispositionPublish,
			Policy:      ev.policySnapshot(mode),
			Run:         runCtx,
			Candidates:  results,
		}, nil
	}

	tStart := time.Now()
	prepared := make([]preparedCandidate, len(candidates))
	wireCands := make([]batchWireCandidate, 0, len(candidates))
	wireIndexes := make([]int, 0, len(candidates))
	batchBytes := 0

	for i, c := range candidates {
		cid := c.ID
		if cid == "" {
			cid = fmt.Sprintf("%d", i)
		}
		cIssue := firstNonEmpty(c.Issue, issue)
		p := preparedCandidate{in: c}
		p.in.ID = cid
		p.in.Issue = cIssue

		if strings.TrimSpace(c.Route) == "" {
			r := buildCandidateErrorResult(cid, c.Route, c.Kind, mode, cIssue, "malformed-input", "candidate route is required", nil)
			p.preEvalResult = &r
			prepared[i] = p
			continue
		}
		if !validBatchKind(c.Kind) {
			r := buildCandidateErrorResult(cid, c.Route, c.Kind, mode, cIssue, "malformed-input", fmt.Sprintf("unsupported candidate kind %q", c.Kind), nil)
			p.preEvalResult = &r
			prepared[i] = p
			continue
		}
		if c.Error != nil {
			r := buildCandidateErrorResult(cid, c.Route, c.Kind, mode, cIssue, firstNonEmpty(c.Error.Code, "preflight-error"), c.Error.Message, nil)
			p.preEvalResult = &r
			prepared[i] = p
			continue
		}

		var rawSHA string
		if c.HasBytes {
			sum := sha256.Sum256(c.Bytes)
			rawSHA = hex.EncodeToString(sum[:])
		}
		p.rawSHA = rawSHA

		if c.Exclusion != nil {
			if exclErr := validateExclusion(c.Exclusion, true, rawSHA, c.HasBytes); exclErr != nil {
				var rawPtr *string
				if rawSHA != "" {
					rawPtr = &rawSHA
				}
				r := buildCandidateErrorResult(cid, c.Route, c.Kind, mode, cIssue, exclErr.Code, exclErr.Message, rawPtr)
				p.preEvalResult = &r
				prepared[i] = p
				continue
			}
			var shaPtr, blobPtr *string
			if rawSHA != "" {
				shaPtr = &rawSHA
				blobPtr = &rawSHA
			}
			if c.BlobSHA256 != "" {
				bLower := strings.ToLower(c.BlobSHA256)
				blobPtr = &bLower
			}
			reason := c.Exclusion.Reason
			r := CandidateResult{
				ID:              cid,
				Route:           c.Route,
				Kind:            c.Kind,
				Evaluation:      EvalExcluded,
				Disposition:     DispositionPublish,
				CandidateSHA256: shaPtr,
				RawSHA256:       shaPtr,
				BlobSHA256:      blobPtr,
				Violations:      []Violation{},
				ExclusionReason: &reason,
				GuardDecision:   buildGuardDecision(mode, EvalExcluded, 0, cid, c.Route, cIssue, shaPtr, "ste-checker/1", 1, 0, nil, nil),
			}
			p.preEvalResult = &r
			prepared[i] = p
			continue
		}

		if !c.HasBytes {
			r := buildCandidateErrorResult(cid, c.Route, c.Kind, mode, cIssue, "missing-content", "candidate content bytes are required", nil)
			p.preEvalResult = &r
			prepared[i] = p
			continue
		}

		rawPtr := &rawSHA
		byteLen := len(c.Bytes)
		batchBytes += byteLen
		if byteLen > MaxCandidateBytes {
			r := buildCandidateErrorResult(cid, c.Route, c.Kind, mode, cIssue, "oversized-candidate",
				fmt.Sprintf("candidate is %d bytes (cap %d)", byteLen, MaxCandidateBytes), rawPtr)
			p.preEvalResult = &r
			prepared[i] = p
			continue
		}
		if batchBytes > MaxBatchBytes {
			r := buildCandidateErrorResult(cid, c.Route, c.Kind, mode, cIssue, "oversized-batch",
				fmt.Sprintf("batch total %d bytes exceeds cap %d", batchBytes, MaxBatchBytes), rawPtr)
			p.preEvalResult = &r
			prepared[i] = p
			continue
		}
		if !utf8.Valid(c.Bytes) {
			r := buildCandidateErrorResult(cid, c.Route, c.Kind, mode, cIssue, "invalid-utf8", "candidate is not valid UTF-8", rawPtr)
			p.preEvalResult = &r
			prepared[i] = p
			continue
		}

		blobSHA := rawSHA
		if c.BlobSHA256 != "" {
			if !sha256HexRe.MatchString(c.BlobSHA256) {
				r := buildCandidateErrorResult(cid, c.Route, c.Kind, mode, cIssue, "invalid-blob-digest", "blob_sha256 must be a 64-hex SHA-256 digest", rawPtr)
				p.preEvalResult = &r
				prepared[i] = p
				continue
			}
			blobSHA = strings.ToLower(c.BlobSHA256)
		}
		p.blobSHA = blobSHA

		var rangesPtr *[]LineRange
		if c.HasRanges {
			norm, rSHA, rErr := NormalizeRanges(c.ChangedRanges)
			if rErr != nil {
				r := buildCandidateErrorResult(cid, c.Route, c.Kind, mode, cIssue, "invalid-changed-ranges", rErr.Error(), rawPtr)
				p.preEvalResult = &r
				prepared[i] = p
				continue
			}
			p.normRanges = norm
			p.rangesSHA = rSHA
			rangesCopy := norm
			rangesPtr = &rangesCopy
		}

		origText := string(c.Bytes)
		sendBytes := c.Bytes
		if normText, wasNorm := NormalizeForLFCoordinates(origText); wasNorm {
			p.lfNormalized = true
			p.lfTable = buildLFLineTable(origText)
			sendBytes = []byte(normText)
		}

		b64 := base64.StdEncoding.EncodeToString(sendBytes)
		blobCopy := blobSHA
		p.wire = batchWireCandidate{
			ID:            cid,
			Route:         c.Route,
			Kind:          c.Kind,
			Issue:         cIssue,
			ContentB64:    &b64,
			BlobSHA256:    &blobCopy,
			ChangedRanges: rangesPtr,
		}
		prepared[i] = p
		wireCands = append(wireCands, p.wire)
		wireIndexes = append(wireIndexes, i)
	}

	var resp *BatchResponse
	if len(wireCands) > 0 {
		subResp, subErr := ev.invokePythonBatch(ctx, mode, runCtx, wireCands)
		if subErr != nil {
			resp = ev.syntheticTopError(mode, runCtx, subErr.Code, subErr.Message, candidates)
		} else {
			resp = ev.mergeSubprocessResponse(mode, runCtx, prepared, wireIndexes, subResp, time.Since(tStart))
		}
	} else {
		resp = ev.assembleLocalResponse(mode, runCtx, prepared, time.Since(tStart))
	}

	if logErr := ev.writeLogsAndEvidence(resp, candidates); logErr != nil {
		resp = ev.syntheticTopError(mode, runCtx, "log-write-failure", logErr.Error(), candidates)
	}

	if resp.Disposition == DispositionRefuse {
		return resp, &RefusedError{
			Message:  formatRefusalMessage(resp),
			Response: resp,
		}
	}
	return resp, nil
}

func (ev *Evaluator) expectedCheckerSHA() (string, *CandidateError) {
	polSHA := ""
	if ev.Policy != nil && ev.Policy.Prose != nil {
		polSHA = strings.ToLower(strings.TrimSpace(ev.Policy.Prose.CheckerSHA256))
	}
	envSHA := strings.ToLower(strings.TrimSpace(ev.getenv(CheckerSHAEnv)))
	if polSHA != "" && !sha256HexRe.MatchString(polSHA) {
		return "", &CandidateError{Code: "invalid-policy", Message: "policy checker_sha256 is not a 64-hex digest"}
	}
	if envSHA != "" && !sha256HexRe.MatchString(envSHA) {
		return "", &CandidateError{Code: "bundle-digest-mismatch", Message: "MULTICA_PROSE_CHECKER_SHA256 is not a 64-hex digest"}
	}
	if polSHA != "" && envSHA != "" && polSHA != envSHA {
		return "", &CandidateError{Code: "bundle-digest-mismatch", Message: "policy checker_sha256 and MULTICA_PROSE_CHECKER_SHA256 disagree"}
	}
	if polSHA != "" {
		return polSHA, nil
	}
	return envSHA, nil
}

func (ev *Evaluator) resolveCheckerBundle() (pythonBin, checkerPath, wantSHA string, cErr *CandidateError) {
	wantSHA, cErr = ev.expectedCheckerSHA()
	if cErr != nil {
		return "", "", "", cErr
	}
	rawPath := strings.TrimSpace(ev.getenv(CheckerPathEnv))
	if rawPath == "" {
		rawPath = strings.TrimSpace(ev.getenv("MULTICA_PROSE_CHECKER_PATH"))
	}
	if rawPath == "" {
		return "", "", "", &CandidateError{Code: "missing-bundle", Message: "MULTICA_PROSE_CHECKER is not configured"}
	}
	if !filepath.IsAbs(rawPath) {
		return "", "", "", &CandidateError{Code: "unsafe-bundle-path", Message: "checker path must be absolute"}
	}
	resolvedChecker, err := filepath.EvalSymlinks(rawPath)
	if err != nil {
		return "", "", "", &CandidateError{Code: "missing-bundle", Message: fmt.Sprintf("resolve checker bundle: %v", err)}
	}
	fi, err := os.Stat(resolvedChecker)
	if err != nil || !fi.Mode().IsRegular() {
		return "", "", "", &CandidateError{Code: "missing-bundle", Message: "checker bundle is not a regular readable file"}
	}
	if ev.isInsideWorkDir(resolvedChecker) {
		return "", "", "", &CandidateError{Code: "unsafe-bundle-path", Message: "refusing to execute prose checker inside task working directory"}
	}

	pyOverride := strings.TrimSpace(ev.getenv(PythonBinEnv))
	if pyOverride != "" {
		if !filepath.IsAbs(pyOverride) {
			return "", "", "", &CandidateError{Code: "missing-python", Message: "MULTICA_PROSE_PYTHON must be an absolute path"}
		}
		resolvedPy, pyErr := filepath.EvalSymlinks(pyOverride)
		if pyErr != nil {
			return "", "", "", &CandidateError{Code: "missing-python", Message: fmt.Sprintf("python binary unavailable: %v", pyErr)}
		}
		if pfi, stErr := os.Stat(resolvedPy); stErr != nil || !pfi.Mode().IsRegular() {
			return "", "", "", &CandidateError{Code: "missing-python", Message: "python binary is not a regular file"}
		}
		if ev.isInsideWorkDir(resolvedPy) {
			return "", "", "", &CandidateError{Code: "unsafe-bundle-path", Message: "refusing to execute python binary inside task working directory"}
		}
		return resolvedPy, resolvedChecker, wantSHA, nil
	}

	resolvedPy := ev.lookSystemPython()
	if resolvedPy == "" {
		return "", "", "", &CandidateError{Code: "missing-python", Message: "python3 executable not found outside working directory"}
	}
	return resolvedPy, resolvedChecker, wantSHA, nil
}

func (ev *Evaluator) lookSystemPython() string {
	names := []string{"python3"}
	if runtime.GOOS == "windows" {
		names = []string{"python3.exe", "python.exe"}
	}
	for _, dir := range filepath.SplitList(ev.getenv("PATH")) {
		if !filepath.IsAbs(dir) || ev.isInsideWorkDir(dir) {
			continue
		}
		for _, name := range names {
			cand := filepath.Join(dir, name)
			resolved, err := filepath.EvalSymlinks(cand)
			if err != nil || ev.isInsideWorkDir(resolved) {
				continue
			}
			if fi, stErr := os.Stat(resolved); stErr == nil && fi.Mode().IsRegular() && (runtime.GOOS == "windows" || fi.Mode().Perm()&0o111 != 0) {
				return resolved
			}
		}
	}
	return ""
}

func (ev *Evaluator) isInsideWorkDir(targetAbs string) bool {
	wd := strings.TrimSpace(ev.WorkDir)
	if wd == "" {
		return false
	}
	wdReal, err := filepath.EvalSymlinks(wd)
	if err != nil {
		wdReal, err = filepath.Abs(wd)
		if err != nil {
			return false
		}
	}
	tClean := filepath.Clean(targetAbs)
	rel, relErr := filepath.Rel(wdReal, tClean)
	if relErr != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func (ev *Evaluator) timeoutDuration() time.Duration {
	if ev.Policy != nil && ev.Policy.Prose != nil && ev.Policy.Prose.TimeoutMS > 0 {
		return time.Duration(ev.Policy.Prose.TimeoutMS) * time.Millisecond
	}
	return DefaultTimeoutMS * time.Millisecond
}

func (ev *Evaluator) invokePythonBatch(ctx context.Context, mode string, runCtx RunContext, wireCands []batchWireCandidate) (*BatchResponse, *CandidateError) {
	pyBin, checkerPath, wantSHA, bundleErr := ev.resolveCheckerBundle()
	if bundleErr != nil {
		return nil, bundleErr
	}

	active := []string{}
	if ev.Policy != nil && ev.Policy.Prose != nil && len(ev.Policy.Prose.ActiveDenyRules) > 0 {
		active = append(active, ev.Policy.Prose.ActiveDenyRules...)
	}
	var polSHAPtr *string
	if ev.Policy != nil && ev.Policy.SHA256() != "" {
		s := ev.Policy.SHA256()
		polSHAPtr = &s
	}
	var wantSHAPtr *string
	if wantSHA != "" {
		s := wantSHA
		wantSHAPtr = &s
	}

	reqPayload := batchWireRequest{
		Schema: BatchRequestSchema,
		Policy: batchWirePolicy{
			Version:               1,
			Mode:                  mode,
			ActiveDenyRules:       active,
			PolicySHA256:          polSHAPtr,
			ExpectedCheckerSHA256: wantSHAPtr,
		},
		Run:        runCtx,
		Candidates: wireCands,
	}
	reqBytes, err := json.Marshal(reqPayload)
	if err != nil {
		return nil, &CandidateError{Code: "marshal-error", Message: err.Error()}
	}

	runTimeout := ev.timeoutDuration()
	subCtx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()

	cmd := exec.CommandContext(subCtx, pyBin, checkerPath, "batch")
	cmd.Stdin = bytes.NewReader(reqBytes)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	execErr := cmd.Run()
	if errors.Is(subCtx.Err(), context.DeadlineExceeded) {
		return nil, &CandidateError{
			Code:    "checker-timeout",
			Message: fmt.Sprintf("prose checker exceeded %s timeout", runTimeout),
		}
	}
	if subCtx.Err() != nil {
		return nil, &CandidateError{
			Code:    "checker-cancelled",
			Message: subCtx.Err().Error(),
		}
	}
	var exitCode int
	if execErr != nil {
		var exitErr *exec.ExitError
		if errors.As(execErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			return nil, &CandidateError{
				Code:    "checker-exec-error",
				Message: execErr.Error(),
			}
		}
	}
	if exitCode != 0 && exitCode != 2 {
		return nil, &CandidateError{
			Code:    "checker-exit-error",
			Message: fmt.Sprintf("prose checker exited with status %d: %s", exitCode, firstLineTrim(stderr.String(), 200)),
		}
	}

	var parsed BatchResponse
	if err := json.Unmarshal(stdout.Bytes(), &parsed); err != nil {
		return nil, &CandidateError{
			Code:    "malformed-json",
			Message: fmt.Sprintf("invalid JSON from prose checker: %v", err),
		}
	}
	if parsed.Schema != BatchResponseSchema {
		return nil, &CandidateError{
			Code:    "unsupported-schema",
			Message: fmt.Sprintf("unexpected checker response schema %q", parsed.Schema),
		}
	}
	if wantSHA != "" {
		gotSHA := strings.ToLower(strings.TrimSpace(parsed.Checker.CheckerSHA256))
		if len(gotSHA) != len(wantSHA) || subtle.ConstantTimeCompare([]byte(gotSHA), []byte(wantSHA)) != 1 {
			return nil, &CandidateError{
				Code:    "bundle-digest-mismatch",
				Message: fmt.Sprintf("checker bundle digest %q does not match expected %q", gotSHA, wantSHA),
			}
		}
	}
	if parsed.Evaluation == EvalCheckerError && len(parsed.Candidates) == 0 {
		code := "checker-error"
		msg := "prose checker returned top-level checker-error"
		if parsed.Error != nil {
			code = firstNonEmpty(parsed.Error.Code, code)
			msg = firstNonEmpty(parsed.Error.Message, msg)
		}
		return nil, &CandidateError{Code: code, Message: msg}
	}
	if len(parsed.Candidates) != len(wireCands) {
		return nil, &CandidateError{
			Code:    "malformed-response",
			Message: fmt.Sprintf("checker returned %d candidate results for %d inputs", len(parsed.Candidates), len(wireCands)),
		}
	}
	if exitCode == 2 && parsed.Disposition == DispositionPublish {
		parsed.Disposition = DispositionRefuse
	}
	return &parsed, nil
}

func (ev *Evaluator) mergeSubprocessResponse(mode string, runCtx RunContext, prepared []preparedCandidate, wireIndexes []int, subResp *BatchResponse, elapsed time.Duration) *BatchResponse {
	byOrig := make([]CandidateResult, len(prepared))
	for i := range prepared {
		if prepared[i].preEvalResult != nil {
			byOrig[i] = *prepared[i].preEvalResult
		}
	}
	for subPos, origIdx := range wireIndexes {
		p := prepared[origIdx]
		cr := subResp.Candidates[subPos]

		// N2 defense-in-depth: wireCands never carry exclusions (valid exclusions were
		// resolved in Go before subprocess execution). Any excluded evaluation coming back
		// from the subprocess is unauthorized and converted into an explicit checker-error.
		if cr.Evaluation == EvalExcluded || cr.ExclusionReason != nil {
			rawCopy := p.rawSHA
			cr = buildCandidateErrorResult(p.in.ID, p.in.Route, p.in.Kind, mode, p.in.Issue,
				"invalid-exclusion-reason", "checker returned unauthorized exclusion for managed candidate", &rawCopy)
			byOrig[origIdx] = cr
			continue
		}

		if p.lfNormalized {
			rawCopy := p.rawSHA
			blobCopy := p.blobSHA
			cr.CandidateSHA256 = &rawCopy
			cr.RawSHA256 = &rawCopy
			cr.BlobSHA256 = &blobCopy
			cr.ByteLength = len(p.in.Bytes)
			for vIdx := range cr.Violations {
				p.lfTable.RecomputeViolationBytes(&cr.Violations[vIdx])
			}
			cr.GuardDecision = buildGuardDecision(
				mode, cr.Evaluation, cr.BlockingCount, cr.ID, cr.Route, p.in.Issue,
				&rawCopy, firstNonEmpty(subResp.Checker.Version, "ste-checker/1"), 1, cr.ElapsedMS, cr.Violations, cr.Error,
			)
		}
		if p.in.HasRanges {
			cr.ChangedRanges = p.normRanges
			if p.rangesSHA != "" {
				rCopy := p.rangesSHA
				cr.ChangedRangesSHA256 = &rCopy
			}
		}
		cr.Disposition = DispositionFor(mode, cr.Evaluation, cr.BlockingCount)
		byOrig[origIdx] = cr
	}

	return finalizeBatchResponse(mode, runCtx, subResp.Checker, ev.policySnapshot(mode), byOrig, elapsed)
}

func (ev *Evaluator) assembleLocalResponse(mode string, runCtx RunContext, prepared []preparedCandidate, elapsed time.Duration) *BatchResponse {
	results := make([]CandidateResult, len(prepared))
	for i := range prepared {
		if prepared[i].preEvalResult != nil {
			results[i] = *prepared[i].preEvalResult
		}
	}
	return finalizeBatchResponse(mode, runCtx, CheckerIdentity{Version: "ste-checker/1", RuleSetVersion: "ste-r2/1"}, ev.policySnapshot(mode), results, elapsed)
}

func finalizeBatchResponse(mode string, runCtx RunContext, chk CheckerIdentity, polSnap PolicySnapshot, results []CandidateResult, elapsed time.Duration) *BatchResponse {
	anyErr := false
	anyFindings := false
	totalBlocking := 0
	anyRefuse := false
	var firstErr *CandidateError
	for _, r := range results {
		if r.Evaluation == EvalCheckerError {
			anyErr = true
		}
		if r.Evaluation == EvalFindings {
			anyFindings = true
		}
		totalBlocking += r.BlockingCount
		if r.Disposition == DispositionRefuse {
			anyRefuse = true
		}
		if firstErr == nil && r.Error != nil {
			errCopy := *r.Error
			firstErr = &errCopy
		}
	}
	eval := EvalClean
	if anyErr {
		eval = EvalCheckerError
	} else if anyFindings {
		eval = EvalFindings
	}
	disp := DispositionFor(mode, eval, totalBlocking)
	if anyRefuse {
		disp = DispositionRefuse
	}
	return &BatchResponse{
		Schema:      BatchResponseSchema,
		Evaluation:  eval,
		Disposition: disp,
		ElapsedMS:   float64(elapsed.Microseconds()) / 1000.0,
		Checker:     chk,
		Policy:      polSnap,
		Run:         runCtx,
		Candidates:  results,
		Error:       firstErr,
	}
}

func (ev *Evaluator) policySnapshot(mode string) PolicySnapshot {
	active := []string{}
	if ev.Policy != nil && ev.Policy.Prose != nil && len(ev.Policy.Prose.ActiveDenyRules) > 0 {
		active = append(active, ev.Policy.Prose.ActiveDenyRules...)
	}
	var shaPtr *string
	if ev.Policy != nil && ev.Policy.SHA256() != "" {
		s := ev.Policy.SHA256()
		shaPtr = &s
	}
	return PolicySnapshot{
		Version:         1,
		Mode:            mode,
		ActiveDenyRules: active,
		PolicySHA256:    shaPtr,
	}
}

func (ev *Evaluator) syntheticTopError(mode string, runCtx RunContext, code, message string, candidates []Candidate) *BatchResponse {
	disp := DispositionFor(mode, EvalCheckerError, 0)
	cErr := &CandidateError{Code: code, Message: message}
	results := make([]CandidateResult, 0, len(candidates))
	for i, c := range candidates {
		cid := c.ID
		if cid == "" {
			cid = fmt.Sprintf("%d", i)
		}
		var rawPtr *string
		if c.HasBytes {
			sum := sha256.Sum256(c.Bytes)
			h := hex.EncodeToString(sum[:])
			rawPtr = &h
		}
		cIssue := firstNonEmpty(c.Issue, strFromPtr(runCtx.Issue))
		results = append(results, buildCandidateErrorResult(cid, c.Route, c.Kind, mode, cIssue, code, message, rawPtr))
	}
	return &BatchResponse{
		Schema:      BatchResponseSchema,
		Evaluation:  EvalCheckerError,
		Disposition: disp,
		Checker:     CheckerIdentity{Version: "ste-checker/1", RuleSetVersion: "ste-r2/1"},
		Policy:      ev.policySnapshot(mode),
		Run:         runCtx,
		Candidates:  results,
		Error:       cErr,
	}
}

func buildCandidateErrorResult(cid, route, kind, mode, issue, code, message string, rawSHA *string) CandidateResult {
	cErr := &CandidateError{Code: code, Message: message}
	disp := DispositionFor(mode, EvalCheckerError, 0)
	return CandidateResult{
		ID:            cid,
		Route:         route,
		Kind:          kind,
		Evaluation:    EvalCheckerError,
		Disposition:   disp,
		RawSHA256:     rawSHA,
		Violations:    []Violation{},
		Error:         cErr,
		GuardDecision: buildGuardDecision(mode, EvalCheckerError, 0, cid, route, issue, nil, "ste-checker/1", 1, 0, nil, cErr),
	}
}

func buildGuardDecision(mode, evaluation string, blockingCount int, cid, route, issue string, candSHA *string, checkerVer string, policyVer any, elapsedMS float64, violations []Violation, cErr *CandidateError) GuardDecision {
	action := guard.KindPass
	line := ""
	switch {
	case evaluation == EvalCheckerError:
		if mode == ModeDeny {
			action = guard.KindRefused
		} else {
			action = guard.KindPluginError
		}
		code := "checker-error"
		msg := "checker failed"
		if cErr != nil {
			code = firstNonEmpty(cErr.Code, code)
			msg = firstNonEmpty(cErr.Message, msg)
		}
		line = fmt.Sprintf("ste-prose (%s): %s on %s (%s): %s", mode, code, route, cid, msg)
	case mode == ModeDeny && blockingCount > 0:
		action = guard.KindRefused
		locs := formatViolationLocs(violations, true)
		line = fmt.Sprintf("ste-prose (deny): %d blocking finding(s) on %s (%s): %s", blockingCount, route, cid, locs)
	case mode == ModeShadow && len(violations) > 0:
		action = guard.KindShadowHit
		locs := formatViolationLocs(violations, false)
		line = fmt.Sprintf("ste-prose (shadow): %d finding(s) on %s (%s): %s", len(violations), route, cid, locs)
	}
	noteBytes, _ := json.Marshal(struct {
		CandidateSHA256 *string `json:"candidate_sha256"`
		CheckerVersion  string  `json:"checker_version"`
		PolicyVersion   any     `json:"policy_version"`
		Route           string  `json:"route"`
		Findings        int     `json:"findings"`
		Blocking        int     `json:"blocking"`
		ElapsedMS       float64 `json:"elapsed_ms"`
	}{
		CandidateSHA256: candSHA,
		CheckerVersion:  checkerVer,
		PolicyVersion:   policyVer,
		Route:           route,
		Findings:        len(violations),
		Blocking:        blockingCount,
		ElapsedMS:       elapsedMS,
	})
	return GuardDecision{
		Plugin: "ste-prose",
		Action: action,
		Line:   line,
		Issue:  issue,
		Note:   string(noteBytes),
	}
}

func formatViolationLocs(violations []Violation, onlyBlocking bool) string {
	parts := make([]string, 0, len(violations))
	for _, v := range violations {
		if onlyBlocking && !v.Blocking {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s@%d:%d", v.Rule, v.Line, v.Col))
	}
	joined := strings.Join(parts, ", ")
	if len(joined) > 160 {
		return joined[:160]
	}
	return joined
}

type guardLogLine struct {
	Time   string `json:"time"`
	Plugin string `json:"plugin"`
	Action string `json:"action"`
	Tool   string `json:"tool"`
	Sub    string `json:"subcommand"`
	Line   string `json:"line"`
	Issue  string `json:"issue,omitempty"`
	Note   string `json:"note,omitempty"`
}

func enforcementArm(subject, route string) string {
	sum := sha256.Sum256([]byte("ste-enforcement:" + subject + ":" + route))
	if sum[len(sum)-1]%2 == 1 {
		return "B"
	}
	return "A"
}

func (ev *Evaluator) writeLogsAndEvidence(resp *BatchResponse, inputs []Candidate) error {
	if resp == nil {
		return nil
	}
	logPath := strings.TrimSpace(ev.getenv(guard.LogEnv))
	if logPath != "" {
		f, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return fmt.Errorf("open guard log: %w", err)
		}
		now := time.Now().UTC().Format(time.RFC3339)
		for i, cr := range resp.Candidates {
			tool, sub := "multica", cr.Route
			if i < len(inputs) {
				if inputs[i].Tool != "" {
					tool = inputs[i].Tool
				}
				if inputs[i].Subcommand != "" {
					sub = inputs[i].Subcommand
				}
			}
			lineBytes, mErr := json.Marshal(guardLogLine{
				Time:   now,
				Plugin: firstNonEmpty(cr.GuardDecision.Plugin, "ste-prose"),
				Action: cr.GuardDecision.Action,
				Tool:   tool,
				Sub:    sub,
				Line:   cr.GuardDecision.Line,
				Issue:  cr.GuardDecision.Issue,
				Note:   cr.GuardDecision.Note,
			})
			if mErr != nil {
				_ = f.Close()
				return fmt.Errorf("encode guard log: %w", mErr)
			}
			if _, wErr := f.Write(append(lineBytes, '\n')); wErr != nil {
				_ = f.Close()
				return fmt.Errorf("write guard log: %w", wErr)
			}
		}
		if cErr := f.Close(); cErr != nil {
			return fmt.Errorf("close guard log: %w", cErr)
		}
	}

	evDir := strings.TrimSpace(ev.getenv(EvidenceDirEnv))
	if evDir != "" {
		if ev.isInsideWorkDir(evDir) {
			return errors.New("evidence directory must be outside task working directory")
		}
		if err := os.MkdirAll(evDir, 0o700); err != nil {
			return fmt.Errorf("create evidence dir: %w", err)
		}
		for i, cr := range resp.Candidates {
			subject := firstNonEmpty(strFromPtr(resp.Run.Issue), strFromPtr(resp.Run.RunID), cr.ID, "unknown")
			routeKey := firstNonEmpty(cr.Route, cr.Kind, "unknown")
			arm := enforcementArm(subject, routeKey)
			vis, shad := []Violation{}, []Violation{}
			if arm == "B" {
				vis = append(vis, cr.Violations...)
			} else {
				shad = append(shad, cr.Violations...)
			}
			outSHA := cr.CandidateSHA256
			if outSHA == nil {
				outSHA = cr.RawSHA256
			}
			rec := map[string]any{
				"schema":                 EnforcementEvidenceSchema,
				"cohort":                 EnforcementCohort,
				"arm":                    arm,
				"route":                  cr.Route,
				"kind":                   cr.Kind,
				"issue":                  resp.Run.Issue,
				"run_id":                 resp.Run.RunID,
				"harness":                resp.Run.Harness,
				"agent":                  resp.Run.Agent,
				"lab":                    resp.Run.Lab,
				"host":                   resp.Run.Host,
				"checker_version":        resp.Checker.Version,
				"checker_sha256":         nilIfEmpty(resp.Checker.CheckerSHA256),
				"policy_version":         resp.Policy.Version,
				"policy_sha256":          resp.Policy.PolicySHA256,
				"mode":                   resp.Policy.Mode,
				"active_deny_rules":      resp.Policy.ActiveDenyRules,
				"candidate_sha256":       cr.CandidateSHA256,
				"output_sha256":          outSHA,
				"blob_sha256":            cr.BlobSHA256,
				"changed_ranges":         cr.ChangedRanges,
				"changed_ranges_sha256":  cr.ChangedRangesSHA256,
				"byte_length":            cr.ByteLength,
				"cold_start":             resp.Run.ColdStart,
				"words":                  cr.Words,
				"elapsed_ms":             cr.ElapsedMS,
				"evaluation":             cr.Evaluation,
				"disposition":            cr.Disposition,
				"error":                  cr.Error,
				"exclusion_reason":       cr.ExclusionReason,
				"excluded_finding_count": cr.ExcludedFindingCount,
				"violations":             vis,
				"shadow_violations":      shad,
				"meaning_loss":           nil,
				"meaning_loss_rules":     []string{},
				"repair_assessment":      nil,
			}
			recBytes, err := json.MarshalIndent(rec, "", "  ")
			if err != nil {
				return fmt.Errorf("marshal evidence record: %w", err)
			}
			digestPart := fmt.Sprintf("cand-%d-%d", time.Now().UnixNano(), i)
			if outSHA != nil && *outSHA != "" {
				digestPart = *outSHA
			}
			safeRoute := strings.NewReplacer("/", "_", ":", "_", " ", "_", ".", "-").Replace(routeKey)
			fileName := fmt.Sprintf("ste-enforcement-%s-%s.json", safeRoute, digestPart)
			dest := filepath.Join(evDir, fileName)
			if err := os.WriteFile(dest, append(recBytes, '\n'), 0o600); err != nil {
				return fmt.Errorf("write evidence record: %w", err)
			}
		}
	}
	return nil
}

func formatRefusalMessage(resp *BatchResponse) string {
	if resp == nil {
		return "proseguard: publication refused"
	}
	var details []string
	for _, c := range resp.Candidates {
		if c.Evaluation == EvalCheckerError && c.Error != nil {
			details = append(details, fmt.Sprintf("%s (%s): [%s] %s", c.Route, c.ID, c.Error.Code, c.Error.Message))
			continue
		}
		for _, v := range c.Violations {
			if v.Blocking {
				details = append(details, fmt.Sprintf("%s line %d:%d %s (%q) — %s", c.Route, v.Line, v.Col, v.Rule, v.Match, v.Message))
			}
		}
	}
	if len(details) == 0 && resp.Error != nil {
		details = append(details, fmt.Sprintf("[%s] %s", resp.Error.Code, resp.Error.Message))
	}
	if len(details) == 0 {
		return "proseguard: publication refused by prose policy"
	}
	return "proseguard: publication refused; draft preserved:\n  - " + strings.Join(details, "\n  - ")
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func strFromPtr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func nilIfEmpty(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}

func firstLineTrim(s string, max int) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > max {
		return s[:max]
	}
	return s
}

// WillEvaluate reports whether the current environment and policy require running
// the Python prose checker (managed run in shadow or deny mode without lockdown).
func (ev *Evaluator) WillEvaluate() bool {
	if !IsManagedRun(ev.getenv) {
		return false
	}
	mode, lockdown := ev.Mode()
	if lockdown {
		return false
	}
	return mode == ModeShadow || mode == ModeDeny
}

// StatusReport summarizes the delivered prose policy and local checker bundle
// identity for CLI diagnostics without mutating state.
type StatusReport struct {
	Mode                  string          `json:"mode"`
	Lockdown              bool            `json:"lockdown"`
	ManagedRun            bool            `json:"managed_run"`
	Harness               string          `json:"harness"`
	PolicySHA256          *string         `json:"policy_sha256,omitempty"`
	ActiveDenyRules       []string        `json:"active_deny_rules"`
	CheckerPath           *string         `json:"checker_path,omitempty"`
	ExpectedCheckerSHA256 *string         `json:"expected_checker_sha256,omitempty"`
	PythonPath            *string         `json:"python_path,omitempty"`
	Error                 *CandidateError `json:"error,omitempty"`
}

// Status inspects the delivered prose policy and configured local bundle.
func (ev *Evaluator) Status() StatusReport {
	managed := IsManagedRun(ev.getenv)
	mode, lockdown := ev.Mode()
	snap := ev.policySnapshot(mode)
	rep := StatusReport{
		Mode:            mode,
		Lockdown:        lockdown,
		ManagedRun:      managed,
		Harness:         inferHarness(ev.getenv, managed),
		PolicySHA256:    snap.PolicySHA256,
		ActiveDenyRules: snap.ActiveDenyRules,
	}
	if lockdown {
		msg := firstNonEmpty(ev.PolicyWarn, "workspace guard policy failed verification")
		rep.Error = &CandidateError{Code: "policy-lockdown", Message: msg}
		return rep
	}
	if mode == ModeOff && strings.TrimSpace(ev.getenv(CheckerPathEnv)) == "" && strings.TrimSpace(ev.getenv("MULTICA_PROSE_CHECKER_PATH")) == "" {
		return rep
	}
	pyBin, chkPath, wantSHA, cErr := ev.resolveCheckerBundle()
	if chkPath != "" {
		rep.CheckerPath = &chkPath
	}
	if wantSHA != "" {
		rep.ExpectedCheckerSHA256 = &wantSHA
	}
	if pyBin != "" {
		rep.PythonPath = &pyBin
	}
	if cErr != nil {
		rep.Error = cErr
	}
	return rep
}

// HandledByCLI reports whether a wrapped tool invocation (`guard exec multica -- ...`)
// targets a Multica CLI route that runs prose preflight natively inside the CLI,
// preventing wrapper + CLI composition from double-checking the same candidate.
func HandledByCLI(tool string, args []string) bool {
	base := strings.ToLower(strings.TrimSuffix(filepath.Base(tool), ".exe"))
	if base != "multica" {
		return false
	}
	var words []string
	for _, a := range args {
		if a == "--" {
			break
		}
		if strings.HasPrefix(a, "-") {
			break
		}
		words = append(words, a)
		if len(words) == 3 {
			break
		}
	}
	switch strings.Join(words, " ") {
	case "issue comment add",
		"issue comment update",
		"issue create",
		"issue update",
		"issue edit-description",
		"decision request":
		return true
	default:
		if len(words) >= 2 {
			switch strings.Join(words[:2], " ") {
			case "issue create", "issue update", "issue edit-description", "decision request":
				return true
			}
		}
		return false
	}
}
