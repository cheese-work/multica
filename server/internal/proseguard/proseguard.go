package proseguard

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	BatchRequestSchema  = "ste-checker-batch-request/1"
	BatchResponseSchema = "ste-checker-batch-response/1"
	CheckerVersion      = "ste-checker/1"
	RuleSetVersion      = "ste-r2/1"

	ModeOff    = "off"
	ModeShadow = "shadow"
	ModeDeny   = "deny"

	BundleEnv = "MULTICA_PROSE_BUNDLE"
	PythonEnv = "MULTICA_PROSE_PYTHON"

	MaxCandidateBytes = 1024 * 1024
	MaxBatchBytes     = 10 * 1024 * 1024
	DefaultTimeout    = 2 * time.Second
)

var (
	hex64Re = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)

	validExclusionReasons = map[string]bool{
		"merge_commit":             true,
		"verified_upstream_import": true,
		"unchanged_history":        true,
		"human_control":            true,
	}
)

// Policy configures optional local prose checking in guard policy.
type Policy struct {
	Version               int      `json:"version"`
	Mode                  string   `json:"mode,omitempty"`
	ActiveDenyRules       []string `json:"active_deny_rules,omitempty"`
	ExpectedCheckerSHA256 string   `json:"expected_checker_sha256,omitempty"`
	PolicySHA256          string   `json:"policy_sha256,omitempty"`
}

func (p *Policy) EffectiveMode() string {
	if p == nil || p.Mode == "" {
		return ModeOff
	}
	return p.Mode
}

func (p *Policy) Validate() error {
	if p == nil {
		return nil
	}
	if p.Version != 1 {
		return fmt.Errorf("prose policy version %d is not supported", p.Version)
	}
	switch p.EffectiveMode() {
	case ModeOff, ModeShadow, ModeDeny:
	default:
		return fmt.Errorf("prose policy mode %q must be off, shadow or deny", p.Mode)
	}
	for _, r := range p.ActiveDenyRules {
		if strings.TrimSpace(r) == "" || strings.ContainsAny(r, " \t\r\n") {
			return fmt.Errorf("prose policy contains invalid rule name %q", r)
		}
	}
	if p.ExpectedCheckerSHA256 != "" && !hex64Re.MatchString(p.ExpectedCheckerSHA256) {
		return errors.New("prose policy expected_checker_sha256 must be a 64-char hex digest")
	}
	if p.PolicySHA256 != "" && !hex64Re.MatchString(p.PolicySHA256) {
		return errors.New("prose policy policy_sha256 must be a 64-char hex digest")
	}
	return nil
}

// ValidExclusionReason checks the four documented step-1 exclusion reasons.
func ValidExclusionReason(reason string) bool {
	return validExclusionReasons[reason]
}

// IsProseDocPath reports whether repo-relative path p matches docs/**/*.md or plan*.md at any depth.
func IsProseDocPath(p string) bool {
	clean := path.Clean(strings.TrimPrefix(strings.ReplaceAll(p, "\\", "/"), "./"))
	if clean == "." || strings.HasPrefix(clean, "../") {
		return false
	}
	if !strings.HasSuffix(clean, ".md") {
		return false
	}
	if strings.HasPrefix(clean, "docs/") {
		return true
	}
	base := path.Base(clean)
	return strings.HasPrefix(base, "plan")
}

type RunContext struct {
	RunID     string `json:"run_id,omitempty"`
	Harness   string `json:"harness"`
	Managed   bool   `json:"managed"`
	Agent     string `json:"agent,omitempty"`
	Lab       string `json:"lab,omitempty"`
	Host      string `json:"host,omitempty"`
	Issue     string `json:"issue,omitempty"`
	ColdStart bool   `json:"cold_start,omitempty"`
}

// RunContextFromEnv builds run provenance strictly from daemon environment variables.
func RunContextFromEnv(getenv func(string) string) RunContext {
	if getenv == nil {
		return RunContext{Harness: "human", Managed: false}
	}
	taskID := strings.TrimSpace(getenv("MULTICA_TASK_ID"))
	if taskID == "" {
		return RunContext{Harness: "human", Managed: false}
	}
	agentName := strings.TrimSpace(getenv("MULTICA_AGENT_NAME"))
	harness := inferHarness(agentName)
	host := strings.TrimSpace(getenv("MULTICA_HOST"))
	if host == "" {
		host, _ = os.Hostname()
	}
	return RunContext{
		RunID:   taskID,
		Harness: harness,
		Managed: true,
		Agent:   agentName,
		Host:    host,
	}
}

func inferHarness(agentName string) string {
	n := strings.ToLower(agentName)
	switch {
	case strings.Contains(n, "claude"), strings.Contains(n, "tofu"):
		return "claude"
	case strings.Contains(n, "codex"), strings.Contains(n, "gpt"), strings.Contains(n, "hermes"):
		return "codex"
	case strings.Contains(n, "agy"), strings.Contains(n, "gemini"), strings.Contains(n, "google"):
		return "agy"
	default:
		return "unknown"
	}
}

type PolicyRequest struct {
	Version               int      `json:"version"`
	Mode                  string   `json:"mode"`
	ActiveDenyRules       []string `json:"active_deny_rules"`
	ExpectedCheckerSHA256 string   `json:"expected_checker_sha256,omitempty"`
	PolicySHA256          string   `json:"policy_sha256,omitempty"`
}

type CandidateErrorInput struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type Candidate struct {
	ID              string               `json:"id"`
	Route           string               `json:"route"`
	Kind            string               `json:"kind"`
	Issue           string               `json:"issue,omitempty"`
	Text            *string              `json:"text,omitempty"`
	ContentB64      *string              `json:"content_b64,omitempty"`
	BlobSHA256      string               `json:"blob_sha256,omitempty"`
	ChangedRanges   [][2]int             `json:"changed_ranges,omitempty"`
	ExclusionReason string               `json:"exclusion_reason,omitempty"`
	Error           *CandidateErrorInput `json:"error,omitempty"`
}

type BatchRequest struct {
	Schema     string        `json:"schema"`
	Policy     PolicyRequest `json:"policy"`
	Run        RunContext    `json:"run"`
	Candidates []Candidate   `json:"candidates"`
}

type ErrorInfo struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type FindingSpan struct {
	Line       int `json:"line"`
	Col        int `json:"col"`
	EndLine    int `json:"end_line"`
	EndCol     int `json:"end_col"`
	ByteOffset int `json:"byte_offset"`
	ByteLength int `json:"byte_length"`
}

type Finding struct {
	Rule            string      `json:"rule"`
	Tier            string      `json:"tier"`
	EligibleForDeny bool        `json:"eligible_for_deny"`
	Blocking        bool        `json:"blocking"`
	InChangedRange  bool        `json:"in_changed_range"`
	Line            int         `json:"line"`
	Col             int         `json:"col"`
	EndLine         int         `json:"end_line"`
	EndCol          int         `json:"end_col"`
	FindingSpan     FindingSpan `json:"finding_span"`
	Match           string      `json:"match"`
	Message         string      `json:"message"`
}

type GuardDecision struct {
	Plugin string `json:"plugin"`
	Action string `json:"action"`
	Line   string `json:"line"`
	Issue  string `json:"issue"`
	Note   string `json:"note"`
}

type CandidateResult struct {
	ID                   string        `json:"id"`
	Route                string        `json:"route"`
	Kind                 string        `json:"kind"`
	Evaluation           string        `json:"evaluation"`
	Disposition          string        `json:"disposition"`
	CandidateSHA256      *string       `json:"candidate_sha256"`
	RawSHA256            *string       `json:"raw_sha256"`
	BlobSHA256           *string       `json:"blob_sha256"`
	ChangedRanges        [][2]int      `json:"changed_ranges"`
	ChangedRangesSHA256  *string       `json:"changed_ranges_sha256"`
	ByteLength           int           `json:"byte_length"`
	Words                int           `json:"words"`
	ElapsedMS            float64       `json:"elapsed_ms"`
	Violations           []Finding     `json:"violations"`
	BlockingCount        int           `json:"blocking_count"`
	ExcludedFindingCount int           `json:"excluded_finding_count"`
	ExclusionReason      *string       `json:"exclusion_reason"`
	Error                *ErrorInfo    `json:"error"`
	GuardDecision        GuardDecision `json:"guard_decision"`
}

type BatchResponse struct {
	Schema      string            `json:"schema"`
	Evaluation  string            `json:"evaluation"`
	Disposition string            `json:"disposition"`
	ElapsedMS   float64           `json:"elapsed_ms"`
	Policy      PolicyRequest     `json:"policy"`
	Run         RunContext        `json:"run"`
	Candidates  []CandidateResult `json:"candidates"`
	Error       *ErrorInfo        `json:"error"`
}

type Config struct {
	BundleDir string
	PythonBin string
	Timeout   time.Duration
}

// VerifyBundle checks that bundleDir is an absolute, tamper-free checker directory
// and verifies the canonical checker digest if expectedSHA256 is non-empty.
func VerifyBundle(bundleDir, expectedSHA256 string) (pipelinePath string, actualSHA256 string, err error) {
	if strings.TrimSpace(bundleDir) == "" {
		return "", "", errors.New("checker bundle path is not configured")
	}
	if !filepath.IsAbs(bundleDir) {
		return "", "", fmt.Errorf("checker bundle path %q must be absolute", bundleDir)
	}
	evalDir, err := filepath.EvalSymlinks(bundleDir)
	if err != nil {
		return "", "", fmt.Errorf("checker bundle unreachable: %w", err)
	}
	info, err := os.Stat(evalDir)
	if err != nil || !info.IsDir() {
		return "", "", fmt.Errorf("checker bundle %q is not a directory", bundleDir)
	}
	pipelinePath, pSHA, err := readRegularInDir(evalDir, "ste_pipeline.py")
	if err != nil {
		return "", "", err
	}
	_, lSHA, err := readRegularInDir(evalDir, "ste-lint.py")
	if err != nil {
		return "", "", err
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s:%s:%s:%s", CheckerVersion, RuleSetVersion, pSHA, lSHA)))
	actualSHA256 = hex.EncodeToString(sum[:])
	if expectedSHA256 != "" && !strings.EqualFold(actualSHA256, expectedSHA256) {
		return "", "", fmt.Errorf("bundle-digest-mismatch: expected %s, actual %s", expectedSHA256, actualSHA256)
	}
	return pipelinePath, actualSHA256, nil
}

func readRegularInDir(dir, name string) (string, string, error) {
	p := filepath.Join(dir, name)
	fi, err := os.Lstat(p)
	if err != nil {
		return "", "", fmt.Errorf("missing checker file %s: %w", name, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return "", "", fmt.Errorf("checker file %s must be a regular non-symlink file", name)
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return "", "", fmt.Errorf("read checker file %s: %w", name, err)
	}
	sum := sha256.Sum256(raw)
	return p, hex.EncodeToString(sum[:]), nil
}

// CheckBatch validates the bundle and executes `ste_pipeline.py batch` with bounded timeout.
func CheckBatch(ctx context.Context, cfg Config, req BatchRequest) (*BatchResponse, error) {
	if req.Schema == "" {
		req.Schema = BatchRequestSchema
	}
	if req.Policy.Version == 0 {
		req.Policy.Version = 1
	}
	if req.Policy.Mode == "" {
		req.Policy.Mode = ModeOff
	}
	if req.Policy.ActiveDenyRules == nil {
		req.Policy.ActiveDenyRules = []string{}
	}
	totalBytes := 0
	for _, c := range req.Candidates {
		if c.ExclusionReason != "" && !ValidExclusionReason(c.ExclusionReason) {
			return nil, fmt.Errorf("invalid-exclusion-reason: %q", c.ExclusionReason)
		}
		var n int
		if c.Text != nil {
			n = len(*c.Text)
		} else if c.ContentB64 != nil {
			n = (len(*c.ContentB64) * 3) / 4
		}
		if n > MaxCandidateBytes {
			return nil, fmt.Errorf("oversized-candidate: %s exceeds %d bytes", c.ID, MaxCandidateBytes)
		}
		totalBytes += n
		if totalBytes > MaxBatchBytes {
			return nil, fmt.Errorf("oversized-batch: exceeds %d bytes", MaxBatchBytes)
		}
	}

	pipelinePath, _, err := VerifyBundle(cfg.BundleDir, req.Policy.ExpectedCheckerSHA256)
	if err != nil {
		return nil, err
	}
	pythonBin := strings.TrimSpace(cfg.PythonBin)
	if pythonBin == "" {
		pythonBin = "python3"
	}
	rawReq, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal batch request: %w", err)
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	tCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(tCtx, pythonBin, pipelinePath, "batch")
	cmd.Stdin = bytes.NewReader(rawReq)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	if tCtx.Err() != nil {
		return nil, fmt.Errorf("checker-timeout: %w", tCtx.Err())
	}
	if runErr != nil {
		var exitErr *exec.ExitError
		if !errors.As(runErr, &exitErr) || (exitErr.ExitCode() != 0 && exitErr.ExitCode() != 2) {
			return nil, fmt.Errorf("checker-exec-error: %w (%s)", runErr, strings.TrimSpace(stderr.String()))
		}
	}
	var resp BatchResponse
	if err := json.Unmarshal(stdout.Bytes(), &resp); err != nil {
		return nil, fmt.Errorf("malformed-checker-response: %w", err)
	}
	if resp.Schema != BatchResponseSchema {
		return nil, fmt.Errorf("unsupported-response-schema: %q", resp.Schema)
	}
	if resp.Disposition != "publish" && resp.Disposition != "refuse" {
		return nil, fmt.Errorf("invalid-disposition: %q", resp.Disposition)
	}
	return &resp, nil
}
