package daemon

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/multica-ai/multica/server/internal/daemon/broker"
	"github.com/multica-ai/multica/server/internal/daemon/repocache"
	"github.com/multica-ai/multica/server/internal/daemon/sandbox"
	"github.com/multica-ai/multica/server/internal/guard"
	"github.com/multica-ai/multica/server/pkg/protocol"
	"github.com/multica-ai/multica/server/pkg/redact"
)

// BrokerConfig is the GitHub App the per-run push/read broker mints tokens
// with (CHE-2216 A4c). RepoIDs maps "owner/repo" (lower case) to the numeric
// repository ID: the claim carries none, and a token request must name one.
type BrokerConfig struct {
	TokenSource    string           `json:"token_source"`
	AppID          string           `json:"app_id"`
	InstallationID int64            `json:"installation_id"`
	KeyFile        string           `json:"key_file"`
	APIBase        string           `json:"api_base"` // default https://api.github.com
	ReadMarginSec  int              `json:"read_margin_seconds"`
	RepoIDs        map[string]int64 `json:"repo_ids"`
	HTTPClient     *http.Client     `json:"-"`
}

type serverTokenSource struct {
	launchPathMu    sync.RWMutex
	client          *Client
	daemonToken     string
	taskID          string
	workDir         string
	repoSlugs       map[int64]string
	repoLaunchPaths map[int64]string
	launchPath      string
	daemonSandbox   protocol.DaemonSandboxState
}

func (s *serverTokenSource) Mint(ctx context.Context, repoID int64, perms map[string]string) (string, time.Time, broker.GitIdentity, error) {
	return s.mint(ctx, repoID, perms, nil)
}

// MintForException asks the server for a push token that also carries
// workflows:write, bound to one protected-path exception (CHE-13226). The
// server mints it only for a live exception of this task's issue, repository
// and branch that names a workflow path.
func (s *serverTokenSource) MintForException(ctx context.Context, repoID int64, perms map[string]string, ex broker.ExceptionRef) (string, time.Time, broker.GitIdentity, error) {
	return s.mint(ctx, repoID, perms, &ex)
}

// AuthorizePush is the first step of a workflows:write token: the server checks
// the exception against this one push (task, repository, branch, commit and
// workflow files) and records its approval. It reads no token back.
func (s *serverTokenSource) AuthorizePush(ctx context.Context, repoID int64, ex broker.ExceptionRef) error {
	if s.client == nil || s.daemonToken == "" || s.taskID == "" {
		return errors.New("server token source is missing task credentials")
	}
	path := fmt.Sprintf("/api/daemon/tasks/%s/protected-path-exceptions/workflows-push", url.PathEscape(s.taskID))
	request := map[string]any{"exception_id": ex.ID, "repo_id": repoID, "branch": ex.Branch, "head_sha": ex.HeadSHA, "paths": ex.Paths}
	if err := s.client.postJSONWithToken(ctx, path, s.daemonToken, request, nil); err != nil {
		var reqErr *requestError
		if errors.As(err, &reqErr) {
			return fmt.Errorf("server refused the workflows push: %s", strings.TrimSpace(reqErr.Body))
		}
		return fmt.Errorf("server workflows push authorization: %w", err)
	}
	return nil
}

// RecordPins stores the content a protected-path exception approved (CHE-13227):
// the entries of the protected paths its commit changed. The server keeps the
// first record only, and refuses a path the exception does not name.
func (s *serverTokenSource) RecordPins(ctx context.Context, exceptionID, headSHA string, entries map[string]broker.PathPin) error {
	if s.client == nil || s.daemonToken == "" || s.taskID == "" {
		return errors.New("server token source is missing task credentials")
	}
	path := fmt.Sprintf("/api/daemon/tasks/%s/protected-path-exceptions/%s/pins", url.PathEscape(s.taskID), url.PathEscape(exceptionID))
	if err := s.client.postJSONWithToken(ctx, path, s.daemonToken, map[string]any{"head_sha": headSHA, "entries": entries}, nil); err != nil {
		var reqErr *requestError
		if errors.As(err, &reqErr) {
			return fmt.Errorf("server refused the pins: %s", strings.TrimSpace(reqErr.Body))
		}
		return fmt.Errorf("server pin record: %w", err)
	}
	return nil
}

func (s *serverTokenSource) mint(ctx context.Context, repoID int64, perms map[string]string, ex *broker.ExceptionRef) (string, time.Time, broker.GitIdentity, error) {
	launchPath, daemonSandbox, err := s.resolveLaunch(repoID)
	if err != nil {
		return "", time.Time{}, broker.GitIdentity{}, err
	}
	if s.client == nil || s.daemonToken == "" || s.taskID == "" || launchPath == "" {
		return "", time.Time{}, broker.GitIdentity{}, errors.New("server token source is missing task credentials or launch path")
	}
	var response struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
		BotLogin  string    `json:"bot_login"`
	}
	path := fmt.Sprintf("/api/daemon/tasks/%s/github/token", url.PathEscape(s.taskID))
	request := map[string]any{
		"task_id": s.taskID, "launch_path": launchPath, "repo_id": repoID, "permissions": perms,
		"daemon_sandbox": daemonSandbox,
	}
	if ex != nil {
		request["exception_id"], request["branch"], request["head_sha"], request["paths"] = ex.ID, ex.Branch, ex.HeadSHA, ex.Paths
	}
	if err := s.client.postJSONWithToken(ctx, path, s.daemonToken, request, &response); err != nil {
		if throttled := throttledFromRequestError(err); throttled != nil {
			return "", time.Time{}, broker.GitIdentity{}, throttled
		}
		var reqErr *requestError
		if errors.As(err, &reqErr) {
			if up := upstreamFromTokenRefusal(reqErr.Body); up != nil {
				err = up
			}
		}
		return "", time.Time{}, broker.GitIdentity{}, fmt.Errorf("server token request: %w", err)
	}
	if response.Token == "" || response.ExpiresAt.IsZero() {
		return "", time.Time{}, broker.GitIdentity{}, errors.New("server token response is missing token or expiry")
	}
	if !appBotLogin.MatchString(response.BotLogin) {
		return "", time.Time{}, broker.GitIdentity{}, errors.New("server token response is missing or has invalid bot login")
	}
	return response.Token, response.ExpiresAt, broker.GitIdentity{
		Name: response.BotLogin, Email: response.BotLogin + "@users.noreply.github.com",
	}, nil
}

// throttledFromRequestError turns the server's 429 (the shared GitHub quota is
// below the write-headroom floor) into the broker's throttle error, keeping the
// Retry-After the server advertised.
func throttledFromRequestError(err error) *broker.ThrottledError {
	var reqErr *requestError
	if !errors.As(err, &reqErr) || reqErr.StatusCode != http.StatusTooManyRequests {
		return nil
	}
	retry, convErr := strconv.Atoi(strings.TrimSpace(reqErr.RetryAfter))
	if convErr != nil || retry < 0 {
		retry = 0
	}
	return &broker.ThrottledError{RetryAfter: time.Duration(retry) * time.Second, Message: reqErr.Body}
}

func (s *serverTokenSource) resolveLaunch(repoID int64) (string, protocol.DaemonSandboxState, error) {
	s.launchPathMu.RLock()
	launchPath := s.repoLaunchPaths[repoID]
	workDir := s.workDir
	slug := s.repoSlugs[repoID]
	fallback := s.launchPath
	daemonSandbox := s.daemonSandbox
	s.launchPathMu.RUnlock()
	if launchPath != "" {
		return launchPath, daemonSandbox, nil
	}
	if workDir != "" && slug != "" {
		p, err := taskRepoLaunchPath(workDir, "https://github.com/"+slug+".git")
		if err != nil {
			return "", daemonSandbox, err
		}
		return p, daemonSandbox, nil
	}
	return fallback, daemonSandbox, nil
}

func (s *serverTokenSource) configureWorkDir(workDir string, repoIDs map[string]int64) {
	if s == nil {
		return
	}
	s.launchPathMu.Lock()
	s.workDir = workDir
	if len(repoIDs) > 0 {
		s.repoSlugs = make(map[int64]string, len(repoIDs))
		for slug, id := range repoIDs {
			if id > 0 {
				s.repoSlugs[id] = strings.ToLower(slug)
			}
		}
	}
	s.launchPathMu.Unlock()
}

func (s *serverTokenSource) setLaunchPath(path string) {
	s.launchPathMu.Lock()
	s.launchPath = path
	s.launchPathMu.Unlock()
}

func (s *serverTokenSource) setLaunchPathForRepo(repoID int64, path string) {
	s.launchPathMu.Lock()
	if s.repoLaunchPaths == nil {
		s.repoLaunchPaths = make(map[int64]string)
	}
	if repoID > 0 {
		s.repoLaunchPaths[repoID] = path
	}
	s.launchPath = path
	s.launchPathMu.Unlock()
}

var appBotLogin = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?\[bot\]$`)

// resolveBrokerConfig returns the broker config a run in the workspace uses.
// With the server token source, RepoIDs is the server-resolved workspace map
// (owner/repo to GitHub repository ID, from the connected GitHub App
// installation) overlaid by the host's local repo_ids, so a local entry
// still wins. The result is a copy; the daemon's shared config never changes.
// A server map that cannot be fetched leaves only the local entries, so an
// unmapped repository still fails closed. Other token sources pass through.
func (d *Daemon) resolveBrokerConfig(ctx context.Context, workspaceID string) *BrokerConfig {
	if !d.usesServerTokenSource() {
		return d.cfg.Broker
	}
	merged := make(map[string]int64, len(d.cfg.Broker.RepoIDs))
	if d.client != nil && workspaceID != "" {
		resp, err := d.client.GetWorkspaceRepos(ctx, workspaceID)
		switch {
		case err != nil:
			if d.logger != nil {
				d.logger.Warn("broker: server repo ids unavailable, using local repo_ids only", "workspace_id", workspaceID, "error", err)
			}
		default:
			for slug, id := range resp.GitHubRepoIDs {
				if id > 0 {
					merged[strings.ToLower(slug)] = id
				}
			}
		}
	}
	for slug, id := range d.cfg.Broker.RepoIDs {
		merged[slug] = id
	}
	cfg := *d.cfg.Broker
	cfg.RepoIDs = merged
	return &cfg
}

// launchRunBroker starts the run's broker and, for an elevated run, the read
// proxy beside it (CHE-2512 B4c). Both are built from resolveBrokerConfig, so
// the broker pin, the launch authority and the proxy all see the same
// owner/repo to repository ID map: the local overrides over the server's map.
// The caller closes both; each is nil when the run has none.
func (d *Daemon) launchRunBroker(ctx context.Context, policy resolvedRunSandboxPolicy, task Task, workDir string, agentEnv map[string]string, restricted restrictedLaunch, log *slog.Logger) (*runBroker, *runReadProxy, error) {
	rb, err := applyRunBroker(policy.Mode, policy.Isolated, d.resolveBrokerConfig(ctx, task.WorkspaceID), d.brokerTokenSourceForPolicy(task, policy), task, workDir, agentEnv, log)
	if err != nil {
		return nil, nil, fmt.Errorf("prepare run broker: %w", err)
	}
	if rb != nil && rb.b != nil {
		rb.b.SetMergeGuards(broker.MergeGuards{
			Authors:     d.client.BrokerPRAuthors(task.ID),
			RepoAllowed: d.client.BrokerRepoAllowed(task.WorkspaceID),
		})
	}
	proxy, err := startRunReadProxy(d.client, task, rb, agentEnv, restricted, log)
	if err != nil {
		rb.Close()
		return nil, nil, fmt.Errorf("prepare read proxy: %w", err)
	}
	return rb, proxy, nil
}

func (d *Daemon) usesServerTokenSource() bool {
	return d != nil && d.cfg.Broker != nil && d.cfg.Broker.TokenSource == "server"
}

type taskRemoteAuthProvider struct {
	daemon     *Daemon
	activeTask activeRepoCheckoutTask
}

func (d *Daemon) newTaskRemoteAuthProvider(activeTask activeRepoCheckoutTask) repocache.RemoteAuthProvider {
	return &taskRemoteAuthProvider{daemon: d, activeTask: activeTask}
}

func taskRepoLaunchPath(taskWorkDir, repoURL string) (string, error) {
	cleanRoot := filepath.Clean(strings.TrimSpace(taskWorkDir))
	if cleanRoot == "" || cleanRoot == "." || !filepath.IsAbs(cleanRoot) || filepath.Dir(cleanRoot) == cleanRoot {
		return "", errors.New("task workdir must be a clean non-root absolute path")
	}
	if resolvedRoot, err := filepath.EvalSymlinks(cleanRoot); err == nil {
		cleanRoot = resolvedRoot
	}
	if filepath.Dir(cleanRoot) == cleanRoot {
		return "", errors.New("task workdir must not resolve to filesystem root")
	}
	dirName := repocache.RepoDirName(repoURL)
	if dirName == "" || dirName == "." || dirName == ".." || strings.ContainsAny(dirName, `/\`) {
		return "", fmt.Errorf("invalid repository directory name for %s", redact.Text(repoURL))
	}
	launchPath := filepath.Join(cleanRoot, dirName)
	rel, err := filepath.Rel(cleanRoot, launchPath)
	if err != nil || rel != dirName || rel == "." || strings.HasPrefix(rel, "..") {
		return "", fmt.Errorf("repository launch path escapes task workdir")
	}
	if info, lerr := os.Lstat(launchPath); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
		resolvedLaunch, rerr := filepath.EvalSymlinks(launchPath)
		if rerr != nil {
			return "", fmt.Errorf("resolve repository launch path: %w", rerr)
		}
		resolvedRel, rerr := filepath.Rel(cleanRoot, resolvedLaunch)
		if rerr != nil || resolvedRel == "." || strings.HasPrefix(resolvedRel, "..") {
			return "", fmt.Errorf("repository launch symlink escapes task workdir")
		}
		launchPath = resolvedLaunch
	}
	return launchPath, nil
}

func (p *taskRemoteAuthProvider) AuthorizeRemoteRead(ctx context.Context, repoURL string) (repocache.RemoteAuthGrant, error) {
	d := p.daemon
	if !d.usesServerTokenSource() {
		return repocache.RemoteAuthGrant{}, fmt.Errorf("%w: server token source is not configured", repocache.ErrRemoteAuthUnavailable)
	}
	slug, ok := strings.CutPrefix(repocache.RepoIdentity(repoURL), "github.com/")
	// Local override first, then the server-resolved workspace map. Neither
	// source naming a positive repo ID fails closed: no anonymous, PAT or local
	// credential fallback.
	repoID, known := d.resolveBrokerConfig(ctx, p.activeTask.WorkspaceID).RepoIDs[slug]
	if !ok || !known || repoID <= 0 {
		return repocache.RemoteAuthGrant{}, fmt.Errorf("%w: no GitHub repository ID configured for %s", repocache.ErrRemoteAuthUnavailable, redact.Text(repoURL))
	}
	launchPath, err := taskRepoLaunchPath(p.activeTask.WorkDir, repoURL)
	if err != nil {
		return repocache.RemoteAuthGrant{}, fmt.Errorf("%w: %w", repocache.ErrRemoteAuthUnavailable, err)
	}
	daemonSandbox := d.sandboxState
	if p.activeTask.HasSandboxSnapshot {
		daemonSandbox = p.activeTask.DaemonSandbox
	}
	src := &serverTokenSource{
		client:        d.client,
		daemonToken:   p.activeTask.DaemonToken,
		taskID:        p.activeTask.TaskID,
		launchPath:    launchPath,
		daemonSandbox: daemonSandbox,
	}
	tok, _, _, err := src.Mint(ctx, repoID, map[string]string{"contents": "read", "metadata": "read"})
	if err != nil {
		return repocache.RemoteAuthGrant{}, err
	}
	scopeURL, serr := repocache.OriginScopeURL(repoURL)
	if serr != nil {
		// Best-effort revoke before failing if URL somehow cannot produce scope.
		_ = broker.RevokeToken(context.Background(), d.cfg.Broker.APIBase, d.cfg.Broker.HTTPClient, tok)
		return repocache.RemoteAuthGrant{}, serr
	}
	header := "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+tok))
	apiBase := d.cfg.Broker.APIBase
	httpClient := d.cfg.Broker.HTTPClient
	return repocache.RemoteAuthGrant{
		Token:    tok,
		ScopeURL: scopeURL,
		Header:   header,
		Revoke: func(revokeCtx context.Context) error {
			return broker.RevokeToken(revokeCtx, apiBase, httpClient, tok)
		},
	}, nil
}

func (d *Daemon) brokerTokenSource(task Task) broker.TokenSource {
	return d.brokerTokenSourceForPolicy(task, resolvedRunSandboxPolicy{BrokerSnapshot: d.sandboxState})
}

func (d *Daemon) brokerTokenSourceForPolicy(task Task, policy resolvedRunSandboxPolicy) broker.TokenSource {
	if d.cfg.Broker == nil || d.cfg.Broker.TokenSource != "server" {
		return nil
	}
	return &serverTokenSource{
		client: d.client, daemonToken: task.RemoteMCPDaemonToken, taskID: task.ID,
		daemonSandbox: policy.BrokerSnapshot,
	}
}

func commitAuthorAppEnabled(settings json.RawMessage) bool {
	var workspaceSettings struct {
		CommitAuthorApp bool `json:"commit_author_app"`
	}
	return len(settings) > 0 && json.Unmarshal(settings, &workspaceSettings) == nil && workspaceSettings.CommitAuthorApp
}

// commitAuthorAppIdentity applies the workspace opt-in only to server-minted
// identities. Missing, malformed, disabled, or local-source settings preserve
// the repository's configured Git identity.
func commitAuthorAppIdentity(settings json.RawMessage, cfg *BrokerConfig, identity broker.GitIdentity) broker.GitIdentity {
	if cfg == nil || cfg.TokenSource != "server" {
		return broker.GitIdentity{}
	}
	if !commitAuthorAppEnabled(settings) || identity.Name == "" || identity.Email == "" {
		return broker.GitIdentity{}
	}
	return identity
}

// LoadBrokerConfig reads MULTICA_BROKER_CONFIG. An empty path means no broker.
func LoadBrokerConfig(path string) (*BrokerConfig, error) {
	if path == "" {
		return nil, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c BrokerConfig
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if c.TokenSource == "" {
		if c.KeyFile == "" {
			return nil, fmt.Errorf("%s: set token_source to \"server\" or provide key_file for local tokens", path)
		}
		c.TokenSource = "local"
	}
	switch c.TokenSource {
	case "local":
		if c.AppID == "" || c.InstallationID <= 0 || c.KeyFile == "" || len(c.RepoIDs) == 0 {
			return nil, fmt.Errorf("%s: local token source requires app_id, installation_id, key_file and repo_ids", path)
		}
	case "server":
		if c.KeyFile != "" {
			return nil, fmt.Errorf("%s: server token source must not set key_file", path)
		}
		// repo_ids is optional: it is a local override. Repositories it does
		// not name resolve through the server's GitHub App installation.
	default:
		return nil, fmt.Errorf("%s: token_source must be \"local\" or \"server\"", path)
	}
	repos := make(map[string]int64, len(c.RepoIDs))
	for slug, id := range c.RepoIDs {
		repos[strings.ToLower(slug)] = id
	}
	c.RepoIDs = repos
	return &c, nil
}

func (c *BrokerConfig) tokens(source broker.TokenSource) (*broker.Tokens, error) {
	api := c.APIBase
	if api == "" {
		api = "https://api.github.com"
	}
	if c.TokenSource == "server" {
		if source == nil {
			return nil, errors.New("server token source is unavailable")
		}
		return &broker.Tokens{APIBase: api, Source: source, HTTP: c.HTTPClient,
			ReadMargin: time.Duration(c.ReadMarginSec) * time.Second}, nil
	}
	raw, err := os.ReadFile(c.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("read App key: %w", err)
	}
	key, err := jwt.ParseRSAPrivateKeyFromPEM(raw) // PKCS#1 or PKCS#8
	if err != nil {
		return nil, errors.New("parse App key failed") // never echo key material
	}
	return &broker.Tokens{APIBase: api, AppID: c.AppID, InstallationID: c.InstallationID, Key: key, HTTP: c.HTTPClient,
		ReadMargin: time.Duration(c.ReadMarginSec) * time.Second}, nil
}

// multicaExe is the binary the shims call back into. A test replaces it.
var multicaExe = os.Executable

// runBroker is one run's broker. The shims, socket and read-only listener
// start when the run launches with immutable Task-derived authority; the first
// owned checkout atomically pins mutation authority onto that same broker.
// Close revokes every token the run still holds.
type runBroker struct {
	ShimDir, Socket string // host paths: bind ShimDir read-only and pass Socket as sandbox.Spec.BrokerSocket

	cfg    *BrokerConfig
	tokens *broker.Tokens
	log    *slog.Logger
	dir    string

	mu     sync.Mutex
	b      *broker.Broker
	pinned map[string]bool // lower-case owner/repo of each owned checkout the broker holds a pin for
	closed bool
	fenced bool
}

func launchAuthorityForTask(task Task, cfg *BrokerConfig) broker.LaunchAuthority {
	la := launchAuthorityForTaskRepos(task, cfg)
	if task.Agent != nil && strings.TrimSpace(task.Agent.Name) != "" {
		la.AgentSegment = repocache.AgentBranchSegment(task.Agent.Name)
	}
	return la
}

func launchAuthorityForTaskRepos(task Task, cfg *BrokerConfig) broker.LaunchAuthority {
	if task.EffectiveProfile() == "elevated" {
		return broker.LaunchAuthority{
			TaskID:   task.ID,
			Elevated: true,
		}
	}
	configured := make(map[string]int64, len(cfg.RepoIDs))
	for rawSlug, id := range cfg.RepoIDs {
		if id <= 0 {
			continue
		}
		if slug, err := broker.ParseRepoTarget(rawSlug); err == nil {
			configured[slug] = id
		}
	}
	if task.IntakeRun {
		if !validPinnedBranch(task.PinnedBranch) {
			return broker.LaunchAuthority{TaskID: task.ID, IntakeRun: true, IntakeValid: false}
		}
		slug, err := broker.ParseRepoTarget(task.PinnedRepo)
		if err != nil {
			return broker.LaunchAuthority{TaskID: task.ID, IntakeRun: true, IntakeValid: false}
		}
		var allowed map[string]int64
		if id, ok := configured[slug]; ok && id > 0 {
			allowed = map[string]int64{slug: id}
		}
		return broker.LaunchAuthority{
			TaskID:       task.ID,
			IntakeRun:    true,
			IntakeValid:  true,
			PinnedRepo:   slug,
			AllowedRepos: allowed,
		}
	}
	defaultRepo := ""
	if task.PinnedRepo != "" {
		if slug, err := broker.ParseRepoTarget(task.PinnedRepo); err == nil && configured[slug] > 0 {
			defaultRepo = slug
		}
	}
	return broker.LaunchAuthority{
		TaskID:       task.ID,
		DefaultRepo:  defaultRepo,
		AllowedRepos: configured,
	}
}

// applyRunBroker is the per-run hook next to applyRestrictedHome. Only
// enforcement on with a broker config changes anything: git and gh wrappers
// go first on the run's PATH, MULTICA_BROKER_SOCKET names the socket, and the
// broker starts listening in unpinned read-only mode with immutable
// Task-derived launch authority.
//
// isolated says the run sits behind enforced filesystem isolation that exposes
// only its own broker socket. Without it every run shares the daemon UID, so
// any run could connect to another run's socket: refuse to start a broker.
func applyRunBroker(mode sandbox.Mode, isolated bool, cfg *BrokerConfig, source broker.TokenSource, task Task, workDir string, agentEnv map[string]string, log *slog.Logger) (*runBroker, error) {
	if mode != sandbox.ModeOn {
		return nil, nil
	}
	if !isolated {
		log.Warn("sandbox: runs are not filesystem-isolated; broker not started, run has no GitHub push or read path")
		return nil, nil
	}
	if cfg == nil {
		log.Warn("sandbox: no MULTICA_BROKER_CONFIG; run has no GitHub push or read path")
		return nil, nil
	}
	if srvSrc, ok := source.(*serverTokenSource); ok {
		srvSrc.configureWorkDir(workDir, cfg.RepoIDs)
	}
	tokens, err := cfg.tokens(source)
	if err != nil {
		return nil, err
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		return nil, err
	}
	realGH, err := exec.LookPath("gh")
	if err != nil && !errors.Is(err, exec.ErrNotFound) {
		return nil, err
	}
	mc, err := multicaExe()
	if err != nil {
		return nil, err
	}
	// Short path: a Unix socket path is limited to about 100 bytes.
	dir, err := os.MkdirTemp("", "mbr-")
	if err != nil {
		return nil, err
	}
	rb := &runBroker{cfg: cfg, tokens: tokens, log: log, dir: dir,
		ShimDir: filepath.Join(dir, "bin"), Socket: filepath.Join(dir, "s", "b.sock")}
	for _, d := range []string{rb.ShimDir, filepath.Dir(rb.Socket)} {
		if err = os.Mkdir(d, 0o700); err != nil {
			break
		}
	}
	if err == nil {
		err = broker.InstallShims(rb.ShimDir, realGit, realGH, mc)
	}
	if err == nil {
		rb.b, err = broker.NewUnpinned(broker.UnpinnedConfig{
			Task:   task.ID,
			Tokens: tokens,
			Launch: launchAuthorityForTask(task, cfg),
		}, rb.Socket, log)
	}
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	path := agentEnv["PATH"]
	if path == "" {
		path = os.Getenv("PATH")
	}
	agentEnv["PATH"] = rb.ShimDir + string(os.PathListSeparator) + path
	agentEnv[broker.SocketEnv] = rb.Socket
	return rb, nil
}

// brokerCheckout is what the first repo checkout of a run tells the broker.
type brokerCheckout struct {
	TaskID, RepoURL, Branch, Base, Objects string
	LaunchPath                             string
	Bases                                  []string
	Policy                                 func(context.Context) ([]string, error)
	// Exceptions reads the run's live one-time protected-path exceptions (CHE-13084).
	Exceptions func(context.Context) ([]broker.Exception, error)
	// OnRateLimited reports a GitHub rate limit reset to the server (CHE-12263).
	OnRateLimited func(time.Time)
	// Elevation, when set, makes the run's pushes and PR operations elevated.
	Elevation *broker.Elevation
	// CIRerun switches on `multica git ci rerun` for the pin: the shared API
	// budget and the durable receipt store (CHE-12698). Nil leaves it refusing.
	CIRerun *broker.CIRerunConfig
}

// isPinned reports whether the broker already holds a pin for the repository
// repoURL names. A run that works in several repositories pins each one at its
// own first owned checkout.
func (rb *runBroker) isPinned(repoURL string) bool {
	if rb == nil {
		return false
	}
	slug, _ := strings.CutPrefix(repocache.RepoIdentity(repoURL), "github.com/")
	rb.mu.Lock()
	defer rb.mu.Unlock()
	return rb.pinned[slug]
}

// start atomically pins the broker to the first owned checkout of the
// repository c names: the run's first checkout becomes the broker's default
// pin, and a checkout of another repository the launch authority allows adds
// its own pin. A repeat for a pinned repository changes nothing.
func (rb *runBroker) start(c brokerCheckout) error {
	rb.mu.Lock()
	defer rb.mu.Unlock()
	if rb.closed || rb.b == nil {
		return nil
	}
	slug, ok := strings.CutPrefix(repocache.RepoIdentity(c.RepoURL), "github.com/")
	if rb.pinned[slug] {
		return nil
	}
	id, known := rb.cfg.RepoIDs[slug]
	if !ok || !known {
		return fmt.Errorf("broker: no GitHub repository ID configured for %s", c.RepoURL)
	}
	var recordPins func(context.Context, string, string, map[string]broker.PathPin) error
	if src, ok := rb.tokens.Source.(*serverTokenSource); ok {
		recordPins = src.RecordPins
	}
	if err := rb.b.Pin(broker.Pin{
		Repo: strconv.FormatInt(id, 10), Ref: "refs/heads/" + c.Branch, Base: c.Base,
		RemoteURL: c.RepoURL, Objects: c.Objects, Tokens: rb.tokens, Slug: slug, Bases: c.Bases,
		Task: c.TaskID, Policy: c.Policy, Exceptions: c.Exceptions, RecordPins: recordPins, Elevation: c.Elevation, OnRateLimited: c.OnRateLimited, CIRerun: c.CIRerun,
	}); err != nil {
		return err
	}
	if source, ok := rb.tokens.Source.(*serverTokenSource); ok && c.LaunchPath != "" {
		source.setLaunchPathForRepo(id, c.LaunchPath)
	}
	if rb.pinned == nil {
		rb.pinned = map[string]bool{}
	}
	rb.pinned[slug] = true
	return nil
}

// Fence restricts the run's broker at once. Safe on repeat.
func (rb *runBroker) Fence() {
	rb.mu.Lock()
	rb.fenced = true
	b := rb.b
	rb.mu.Unlock()
	if b != nil {
		b.Fence()
	}
}

// Drain waits for the broker's started operations to report.
func (rb *runBroker) Drain(ctx context.Context) error {
	rb.mu.Lock()
	b := rb.b
	rb.mu.Unlock()
	if b == nil {
		return nil
	}
	return b.Drain(ctx)
}

// OwnMessage is the broker's receipt check; false before the broker is pinned.
func (rb *runBroker) OwnMessage(sha string, msg []byte) bool {
	rb.mu.Lock()
	b := rb.b
	rb.mu.Unlock()
	return b != nil && b.OwnMessage(sha, msg)
}

// Close ends the run's broker, which revokes every token it minted, and
// removes the shims and socket. Safe on nil and on repeat.
func (rb *runBroker) Close() {
	if rb == nil {
		return
	}
	rb.mu.Lock()
	if rb.closed {
		rb.mu.Unlock()
		return
	}
	rb.closed = true
	b := rb.b
	dir := rb.dir
	rb.mu.Unlock()
	if b != nil {
		if err := b.Close(); err != nil {
			rb.log.Warn("broker close", "error", err)
		}
	}
	_ = os.RemoveAll(dir)
}

// startRunBroker pins the run's broker to a finished owned checkout. A broker
// pin failure is logged, not returned: the checkout itself worked, and an
// unpinned broker has no GitHub push or PR path, which is the safe state.
// When commit_author_app is enabled with server tokens, resolving or applying
// the App identity fails closed so commits do not fall back to host identity.
func (d *Daemon) startRunBroker(ctx context.Context, t activeRepoCheckoutTask, req repoCheckoutRequest, res *repocache.WorktreeResult) error {
	if t.Broker == nil || res == nil || res.BranchName == "" {
		return nil
	}
	// A kept checkout with local work may sit on a branch the agent picked, not
	// this task's own (or the server-pinned) branch. Keep the work, grant nothing.
	// The exception is an earlier run's task branch for the same issue, by any
	// agent: a follow-up run continues that work, so it pins that branch.
	if res.Kept == repocache.KeptLocalWork && !repocache.IsSameIssueTaskBranch(res.BranchName, t.IssueIdentifier) {
		d.logger.Warn("run broker not pinned", "task_id", t.TaskID, "reason", "checkout kept on a branch not owned by this task")
		return nil
	}
	if t.Broker.tokens != nil {
		if source, ok := t.Broker.tokens.Source.(*serverTokenSource); ok {
			slug, _ := strings.CutPrefix(repocache.RepoIdentity(req.URL), "github.com/")
			if id, known := t.Broker.cfg.RepoIDs[slug]; known {
				source.setLaunchPathForRepo(id, res.Path)
			} else {
				source.setLaunchPath(res.Path)
			}
		}
	}
	if err := d.applyCommitAuthorAppIdentity(ctx, t.Broker, req.WorkspaceID, req.URL, res.Path); err != nil {
		t.Broker.Close()
		return err
	}
	if t.Broker.isPinned(req.URL) {
		return nil
	}
	bare := d.repoCache.BarePath(req.WorkspaceID, req.URL)
	def := gitOut(bare, "symbolic-ref", "--short", "HEAD")
	head := gitOut(res.Path, "rev-parse", "HEAD")
	base := head
	if res.Kept != "" && def != "" {
		// The cache may lack HEAD when an earlier run committed work whose push
		// never landed, so ask the checkout, which holds both sides. A base the
		// cache does not hold makes every broker push fail ("bad object").
		defRef := "refs/remotes/origin/" + def
		mb := gitOut(bare, "merge-base", head, defRef)
		if mb == "" {
			if tip := gitOut(bare, "rev-parse", "--verify", defRef+"^{commit}"); tip != "" {
				mb = gitOut(res.Path, "merge-base", head, tip)
			}
		}
		if mb != "" {
			base = mb
		}
	}
	bases := []string{def}
	if issueBase := d.taskRepoDefaultRef(req.WorkspaceID, req.TaskID, req.URL); issueBase != "" && issueBase != def {
		bases = append(bases, issueBase)
	}
	if def == "" || head == "" {
		d.logger.Warn("run broker not pinned", "task_id", t.TaskID, "reason", "default branch or HEAD unresolved")
		return nil
	}
	if err := t.Broker.start(brokerCheckout{
		TaskID: t.TaskID, RepoURL: req.URL, Branch: res.BranchName, Base: base,
		LaunchPath: res.Path, Objects: repocache.ObjectsDir(bare), Bases: bases, Policy: d.client.BrokerPolicy(req.WorkspaceID), Exceptions: d.client.BrokerExceptions(t.TaskID),
		OnRateLimited: d.client.GitHubRateLimitReporter(t.TaskID, d.logger),
		CIRerun:       d.ciRerunConfig(t.TaskID, req.URL),
	}); err != nil {
		d.logger.Warn("run broker not pinned", "task_id", t.TaskID, "error", err)
		return nil
	}
	return nil
}

func (d *Daemon) applyCommitAuthorAppIdentity(ctx context.Context, rb *runBroker, workspaceID, repoURL, checkoutPath string) error {
	if rb == nil || rb.cfg == nil || rb.cfg.TokenSource != "server" || rb.tokens == nil {
		return nil
	}
	if !commitAuthorAppEnabled(d.workspaceSettings(workspaceID)) {
		return nil
	}
	// CHE-12618: commit_author_app maps to broker-routed bot mode, whose
	// checkout already wrote the bot attribution; re-applying the App identity
	// would overwrite it. The legacy path stays only as the fallback for
	// workspaces where bot mode is off (github_enabled=false).
	if d.workspaceAgentGitIdentityMode(workspaceID) == "bot" {
		return nil
	}
	slug, ok := strings.CutPrefix(repocache.RepoIdentity(repoURL), "github.com/")
	id, known := rb.cfg.RepoIDs[slug]
	if !ok || !known {
		return nil
	}
	identity, err := rb.tokens.GitIdentity(ctx, id)
	if err != nil {
		return fmt.Errorf("resolve App commit identity: %w", err)
	}
	if identity.Name == "" || identity.Email == "" {
		return errors.New("resolve App commit identity: server returned empty identity")
	}
	if err := repocache.ApplyCheckoutIdentityContext(ctx, checkoutPath, identity.Name, identity.Email); err != nil {
		return fmt.Errorf("apply App commit identity: %w", err)
	}
	return nil
}

func gitOut(dir string, args ...string) string {
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

var upstreamStatusText = regexp.MustCompile(`upstream_status=(\d+)`)
var upstreamReasonText = regexp.MustCompile(`upstream_reason=([a-z_]+)`)

// upstreamFromTokenRefusal reads what GitHub said behind a refused server
// token request: the structured "upstream" object, or for a server that
// predates it the upstream_status and upstream_reason in the error sentence.
// It returns nil when the refusal is not from GitHub (disabled source, bad
// task), so the caller keeps the server's own text.
func upstreamFromTokenRefusal(body string) *broker.UpstreamError {
	var parsed struct {
		Error    string `json:"error"`
		Upstream *struct {
			Status  int    `json:"status"`
			Reason  string `json:"reason"`
			Message string `json:"message"`
			Reset   string `json:"reset"`
		} `json:"upstream"`
	}
	_ = json.Unmarshal([]byte(body), &parsed)
	var status int
	var reason, message string
	var reset time.Time
	switch {
	case parsed.Upstream != nil && parsed.Upstream.Status > 0:
		status, reason, message = parsed.Upstream.Status, parsed.Upstream.Reason, parsed.Upstream.Message
		reset, _ = time.Parse(time.RFC3339, parsed.Upstream.Reset)
	default:
		text := parsed.Error
		if text == "" {
			text = body
		}
		m := upstreamStatusText.FindStringSubmatch(text)
		if m == nil {
			return nil
		}
		status, _ = strconv.Atoi(m[1])
		if r := upstreamReasonText.FindStringSubmatch(text); r != nil {
			reason = r[1]
		}
	}
	up := &broker.UpstreamError{Status: status, Message: message, Reason: reason, Reset: reset, Limited: reason == "rate_limit"}
	if up.Message == "" && reason != "" {
		up.Message = "reason: " + reason
	}
	return up
}

// BrokerRepoAllowed returns the check a merge makes against the workspace guard
// policy's repository_allowlist. It reads the workspace settings from the
// server on every call, so a policy edit applies at once and a cached copy is
// never trusted. A failed read, or an answer with no settings at all, refuses:
// only settings that arrive and name no policy confirm that none exists.
func (c *Client) BrokerRepoAllowed(workspaceID string) func(ctx context.Context, repo string) error {
	return func(ctx context.Context, repo string) error {
		resp, err := c.GetWorkspaceRepos(ctx, workspaceID)
		if err != nil {
			return fmt.Errorf("repository allowlist: workspace settings unavailable: %w", err)
		}
		return repoAllowedBySettings(resp.Settings, repo)
	}
}

func repoAllowedBySettings(settings []byte, repo string) error {
	if len(settings) == 0 {
		return errors.New("repository allowlist: the server sent no workspace settings")
	}
	var stored struct {
		GuardPolicy json.RawMessage `json:"guard_policy"`
	}
	if err := json.Unmarshal(settings, &stored); err != nil {
		return errors.New("repository allowlist: unreadable workspace settings")
	}
	if len(stored.GuardPolicy) == 0 || string(stored.GuardPolicy) == "null" {
		return nil
	}
	policy, err := guard.ParsePolicy(stored.GuardPolicy)
	if err != nil {
		return errors.New("repository allowlist: invalid workspace policy")
	}
	return policy.CheckRepository(repo)
}

// BrokerPRAuthors returns the broker's merge guard that reads who wrote a PR's
// head, from the server, for taskID. The server answers only for a PR linked to
// the task's own issue.
func (c *Client) BrokerPRAuthors(taskID string) func(ctx context.Context, repo string, number int, head string) (broker.PRAuthors, error) {
	return func(ctx context.Context, repo string, number int, head string) (broker.PRAuthors, error) {
		q := url.Values{"repo": {repo}, "pr": {strconv.Itoa(number)}, "head": {head}}
		var resp struct {
			MergerAgentID  string   `json:"merger_agent_id"`
			AuthorAgentIDs []string `json:"author_agent_ids"`
		}
		if err := c.getJSON(ctx, fmt.Sprintf("/api/daemon/tasks/%s/pr-authors?%s", url.PathEscape(taskID), q.Encode()), &resp); err != nil {
			return broker.PRAuthors{}, err
		}
		return broker.PRAuthors{MergerAgentID: resp.MergerAgentID, AuthorAgentIDs: resp.AuthorAgentIDs}, nil
	}
}
