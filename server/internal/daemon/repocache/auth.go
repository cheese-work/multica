package repocache

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/processtree"
	"github.com/multica-ai/multica/server/pkg/redact"
)

// RemoteAuthMode controls how repocache authenticates remote Git operations.
type RemoteAuthMode int

const (
	// RemoteAuthAmbient preserves host-ambient Git credential behavior.
	RemoteAuthAmbient RemoteAuthMode = iota
	// RemoteAuthRequired enforces task-scoped remote read grants and disables
	// host credential helpers, ambient headers, and unauthenticated fallback.
	RemoteAuthRequired
)

// RemoteAuthGrant is an operation-scoped credential for one remote operation.
type RemoteAuthGrant struct {
	Token    string
	ScopeURL string
	Header   string
	Revoke   func(context.Context) error
}

// RemoteAuthProvider mints an operation-scoped read grant for repoURL.
type RemoteAuthProvider interface {
	AuthorizeRemoteRead(ctx context.Context, repoURL string) (RemoteAuthGrant, error)
}

var (
	// ErrRemoteAuthUnavailable indicates no valid task/repo authorization exists.
	ErrRemoteAuthUnavailable = errors.New("remote read authorization unavailable")
	// ErrTokenRevokeFailed indicates an operation token could not be revoked.
	ErrTokenRevokeFailed = errors.New("remote read token revocation failed")
)

const remoteTokenRevokeTimeout = 15 * time.Second

type (
	remoteAuthContextKey  struct{}
	remoteAuthRequiredKey struct{}
	activeRemoteGrantKey  struct{}
)

type activeRemoteGrant struct {
	repoIdentity string
	grant        *RemoteAuthGrant
}

// WithRemoteAuth attaches a task-scoped RemoteAuthProvider to ctx.
func WithRemoteAuth(ctx context.Context, provider RemoteAuthProvider) context.Context {
	return context.WithValue(ctx, remoteAuthContextKey{}, provider)
}

// HasRemoteAuth reports whether ctx carries a task-scoped RemoteAuthProvider.
func HasRemoteAuth(ctx context.Context) bool {
	p, _ := ctx.Value(remoteAuthContextKey{}).(RemoteAuthProvider)
	return p != nil
}

func remoteAuthProviderFromContext(ctx context.Context) RemoteAuthProvider {
	if ctx == nil {
		return nil
	}
	p, _ := ctx.Value(remoteAuthContextKey{}).(RemoteAuthProvider)
	return p
}

func remoteAuthWithRequired(ctx context.Context, required bool) context.Context {
	return context.WithValue(ctx, remoteAuthRequiredKey{}, required)
}

func remoteAuthRequiredFromContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(remoteAuthRequiredKey{}).(bool)
	return v
}

func activeRemoteGrantFromContext(ctx context.Context) *activeRemoteGrant {
	if ctx == nil {
		return nil
	}
	v, _ := ctx.Value(activeRemoteGrantKey{}).(*activeRemoteGrant)
	return v
}

// OriginScopeURL returns the scheme://host/ URL prefix used for URL-scoped
// http.<url>.extraHeader config entries.
func OriginScopeURL(repoURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(repoURL))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return "", fmt.Errorf("%w: remote read authorization requires an HTTP(S) repository URL", ErrRemoteAuthUnavailable)
	}
	return u.Scheme + "://" + u.Host + "/", nil
}

// effectiveOriginScopeURL resolves any process-env GIT_CONFIG_* url.*.insteadOf
// rewrite (used by test harnesses) without reading global/system/repo configs,
// and returns the effective scheme://host/ scope if still HTTP(S).
func effectiveOriginScopeURL(repoURL string) (string, error) {
	baseScope, err := OriginScopeURL(repoURL)
	if err != nil {
		return "", err
	}
	cmd := exec.Command("git", "ls-remote", "--get-url", repoURL)
	cmd.Dir = filepath.VolumeName(os.TempDir()) + string(os.PathSeparator)
	cmd.Env = append(preservedGitConfigOnlyEnv(),
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
	)
	out, gerr := cmd.Output()
	if gerr != nil {
		return baseScope, nil
	}
	rewritten := strings.TrimSpace(string(out))
	if rewritten == "" || rewritten == repoURL {
		return baseScope, nil
	}
	if rewrittenScope, rerr := OriginScopeURL(rewritten); rerr == nil {
		return rewrittenScope, nil
	}
	return baseScope, nil
}

func preservedGitConfigOnlyEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		key, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if key == "PATH" || key == "GIT_CONFIG_COUNT" ||
			strings.HasPrefix(key, "GIT_CONFIG_KEY_") ||
			strings.HasPrefix(key, "GIT_CONFIG_VALUE_") {
			env = append(env, kv)
		}
	}
	return env
}

// NewWithAuth creates a Cache configured with an explicit RemoteAuthMode and
// optional fallback RemoteAuthProvider.
func NewWithAuth(root string, logger *slog.Logger, mode RemoteAuthMode, provider RemoteAuthProvider) *Cache {
	c := New(root, logger)
	c.SetRemoteAuth(mode, provider)
	return c
}

// SetRemoteAuth updates the Cache's remote authentication mode and fallback provider.
func (c *Cache) SetRemoteAuth(mode RemoteAuthMode, provider RemoteAuthProvider) {
	c.authMu.Lock()
	c.authMode = mode
	c.authProvider = provider
	c.authMu.Unlock()
}

func (c *Cache) remoteAuthSettings() (RemoteAuthMode, RemoteAuthProvider) {
	if c == nil {
		return RemoteAuthAmbient, nil
	}
	c.authMu.RLock()
	mode, provider := c.authMode, c.authProvider
	c.authMu.RUnlock()
	return mode, provider
}

func (c *Cache) withCacheAuthContext(ctx context.Context) context.Context {
	mode, provider := c.remoteAuthSettings()
	if mode == RemoteAuthRequired && !remoteAuthRequiredFromContext(ctx) {
		ctx = remoteAuthWithRequired(ctx, true)
	}
	if provider != nil && !HasRemoteAuth(ctx) {
		ctx = WithRemoteAuth(ctx, provider)
	}
	return ctx
}

func withRemoteReadAuth(ctx context.Context, mode RemoteAuthMode, fallback RemoteAuthProvider, repoURL string, fn func(context.Context) error) error {
	required := mode == RemoteAuthRequired || remoteAuthRequiredFromContext(ctx)
	provider := remoteAuthProviderFromContext(ctx)
	if provider == nil {
		provider = fallback
	}
	if !required && provider == nil {
		return fn(ctx)
	}
	ident := RepoIdentity(repoURL)
	if active := activeRemoteGrantFromContext(ctx); active != nil && active.repoIdentity == ident && active.grant != nil {
		return fn(ctx)
	}
	if provider == nil {
		return fmt.Errorf("%w: no active task credential", ErrRemoteAuthUnavailable)
	}
	if _, err := OriginScopeURL(repoURL); err != nil {
		return err
	}
	grant, err := provider.AuthorizeRemoteRead(ctx, repoURL)
	if err != nil {
		clean := strings.TrimPrefix(scrubRemoteSecret(err.Error(), nil), ErrRemoteAuthUnavailable.Error()+": ")
		return fmt.Errorf("%w: %s", ErrRemoteAuthUnavailable, clean)
	}
	if scope, serr := effectiveOriginScopeURL(repoURL); serr == nil && scope != "" {
		grant.ScopeURL = scope
	} else if grant.ScopeURL == "" {
		grant.ScopeURL, _ = OriginScopeURL(repoURL)
	}

	authCtx := remoteAuthWithRequired(ctx, true)
	authCtx = context.WithValue(authCtx, activeRemoteGrantKey{}, &activeRemoteGrant{
		repoIdentity: ident,
		grant:        &grant,
	})

	fnErr := fn(authCtx)

	var revokeErr error
	if grant.Revoke != nil {
		revokeCtx, cancel := context.WithTimeout(context.Background(), remoteTokenRevokeTimeout)
		revokeErr = grant.Revoke(revokeCtx)
		cancel()
	}
	if revokeErr != nil {
		cleanRevoke := scrubRemoteSecret(revokeErr.Error(), &grant)
		if fnErr != nil {
			return fmt.Errorf("%w: %s (operation error: %s)", ErrTokenRevokeFailed, cleanRevoke, scrubRemoteSecret(fnErr.Error(), &grant))
		}
		return fmt.Errorf("%w: %s", ErrTokenRevokeFailed, cleanRevoke)
	}
	return fnErr
}

func (c *Cache) withRemoteReadAuth(ctx context.Context, repoURL string, fn func(context.Context) error) error {
	mode, provider := c.remoteAuthSettings()
	return withRemoteReadAuth(ctx, mode, provider, repoURL, fn)
}

var strippedRemoteEnvVars = map[string]bool{
	"GIT_CONFIG_COUNT":            true,
	"GIT_CONFIG_GLOBAL":           true,
	"GIT_CONFIG_SYSTEM":           true,
	"GIT_CONFIG_NOSYSTEM":         true,
	"GIT_CONFIG_PARAMETERS":       true,
	"GIT_TERMINAL_PROMPT":         true,
	"GCM_INTERACTIVE":             true,
	"GIT_ASKPASS":                 true,
	"SSH_ASKPASS":                 true,
	"SSH_ASKPASS_REQUIRE":         true,
	"GIT_TRACE":                   true,
	"GIT_TRACE_PACKET":            true,
	"GIT_TRACE_CURL":              true,
	"GIT_CURL_VERBOSE":            true,
	"GIT_TRACE_SETUP":             true,
	"GIT_TRACE_PERFORMANCE":       true,
	"GIT_TRACE2":                  true,
	"GIT_TRACE2_EVENT":            true,
	"GIT_TRACE2_PERF":             true,
	"GIT_TRACE_BARE":              true,
	"GIT_TRACE_SHALLOW":           true,
	"GIT_TRACE_FSMONITOR":         true,
	"GH_TOKEN":                    true,
	"GITHUB_TOKEN":                true,
	"MULTICA_UPDATE_GITHUB_TOKEN": true,
	"GIT_USERNAME":                true,
	"GIT_PASSWORD":                true,
}

func gitEnvWithRemoteAuth(grant *RemoteAuthGrant, required bool) []string {
	if !required && grant == nil {
		return gitEnv()
	}
	raw := os.Environ()
	existing := 0
	env := make([]string, 0, len(raw)+16)
	for _, kv := range raw {
		key, val, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if key == "GIT_CONFIG_COUNT" {
			if n, err := strconv.Atoi(val); err == nil && n >= 0 {
				existing = n
			}
			continue
		}
		if strippedRemoteEnvVars[key] {
			continue
		}
		env = append(env, kv)
	}

	env = append(env,
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GCM_INTERACTIVE=never",
		"GIT_ASKPASS=true",
		"SSH_ASKPASS=true",
		"SSH_ASKPASS_REQUIRE=never",
	)

	addCfg := func(k, v string) {
		idx := strconv.Itoa(existing)
		env = append(env,
			"GIT_CONFIG_KEY_"+idx+"="+k,
			"GIT_CONFIG_VALUE_"+idx+"="+v,
		)
		existing++
	}
	addCfg("safe.directory", "*")
	addCfg("credential.helper", "")
	addCfg("http.extraHeader", "")
	if grant != nil && grant.Header != "" && grant.ScopeURL != "" {
		addCfg("http."+grant.ScopeURL+".extraHeader", grant.Header)
	}
	env = append(env, "GIT_CONFIG_COUNT="+strconv.Itoa(existing))
	return env
}

func scrubRemoteSecret(text string, grant *RemoteAuthGrant) string {
	if text == "" {
		return ""
	}
	if grant != nil {
		if grant.Header != "" {
			text = strings.ReplaceAll(text, grant.Header, "[REDACTED]")
		}
		if grant.Token != "" {
			text = strings.ReplaceAll(text, grant.Token, "[REDACTED]")
			b64Basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + grant.Token))
			text = strings.ReplaceAll(text, b64Basic, "[REDACTED]")
			b64Raw := base64.StdEncoding.EncodeToString([]byte(grant.Token))
			if len(b64Raw) >= 8 {
				text = strings.ReplaceAll(text, b64Raw, "[REDACTED]")
			}
		}
	}
	return redact.Text(text)
}

func newRemoteGitCommandContext(ctx context.Context, args ...string) (*exec.Cmd, *RemoteAuthGrant, error) {
	required := remoteAuthRequiredFromContext(ctx)
	active := activeRemoteGrantFromContext(ctx)
	var grant *RemoteAuthGrant
	if active != nil {
		grant = active.grant
	}
	if required && (grant == nil || grant.Header == "" || grant.ScopeURL == "") {
		return nil, nil, fmt.Errorf("%w: missing operation grant for remote git command", ErrRemoteAuthUnavailable)
	}
	cmd := newGitCommand(args...)
	cmd.Env = gitEnvWithRemoteAuth(grant, required)
	return cmd, grant, nil
}

func runRemoteGitCombinedOutputContext(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, repoCacheGitTimeout)
	defer cancel()

	cmd, grant, err := newRemoteGitCommandContext(ctx, args...)
	if err != nil {
		return nil, err
	}
	out, runErr := processtree.CombinedOutput(ctx, cmd, 5*time.Second)
	scrubbedOut := []byte(scrubRemoteSecret(string(out), grant))
	if ctx.Err() == context.DeadlineExceeded {
		return scrubbedOut, fmt.Errorf("git command timed out after %s: %w", repoCacheGitTimeout, ctx.Err())
	}
	if runErr != nil {
		if ctx.Err() != nil {
			return scrubbedOut, fmt.Errorf("%s: %w", scrubRemoteSecret(runErr.Error(), grant), context.Cause(ctx))
		}
		return scrubbedOut, errors.New(scrubRemoteSecret(runErr.Error(), grant))
	}
	return scrubbedOut, nil
}

// runGitNoLazyFetchCombinedOutputContext runs a local git command with
// GIT_NO_LAZY_FETCH=1 and server-mode credential hardening so missing promisor
// objects never trigger an unauthenticated HTTP call to origin.
func runGitNoLazyFetchCombinedOutputContext(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, repoCacheGitTimeout)
	defer cancel()

	cmd := newGitCommand(args...)
	cmd.Env = append(gitEnvWithRemoteAuth(nil, true), "GIT_NO_LAZY_FETCH=1")
	out, runErr := processtree.CombinedOutput(ctx, cmd, 5*time.Second)
	if ctx.Err() == context.DeadlineExceeded {
		return out, fmt.Errorf("git command timed out after %s: %w", repoCacheGitTimeout, ctx.Err())
	}
	return out, runErr
}

// runPartialCheckoutAuthContext wraps fn in a remote read auth grant when
// partial is true and RemoteAuthRequired is active; if authorization is
// unavailable, fn still runs with GIT_NO_LAZY_FETCH=1 enforced so cached-only
// checkouts succeed while missing blobs never trigger unauthenticated Git calls.
func runPartialCheckoutAuthContext(ctx context.Context, partial bool, repoURL string, fn func(execGit func(context.Context, ...string) ([]byte, error)) error) error {
	if !partial || !remoteAuthRequiredFromContext(ctx) {
		return fn(runGitCombinedOutputContext)
	}
	err := withRemoteReadAuth(ctx, RemoteAuthAmbient, nil, repoURL, func(authCtx context.Context) error {
		return fn(func(c context.Context, args ...string) ([]byte, error) {
			return runRemoteGitCombinedOutputContext(authCtx, args...)
		})
	})
	if errors.Is(err, ErrRemoteAuthUnavailable) {
		return fn(runGitNoLazyFetchCombinedOutputContext)
	}
	return err
}

func runRemoteGitContext(ctx context.Context, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, repoCacheGitTimeout)
	defer cancel()

	cmd, grant, err := newRemoteGitCommandContext(ctx, args...)
	if err != nil {
		return err
	}
	runErr := processtree.Run(ctx, cmd, 5*time.Second)
	if ctx.Err() == context.DeadlineExceeded {
		return fmt.Errorf("git command timed out after %s: %w", repoCacheGitTimeout, ctx.Err())
	}
	if runErr != nil {
		return errors.New(scrubRemoteSecret(runErr.Error(), grant))
	}
	return nil
}
