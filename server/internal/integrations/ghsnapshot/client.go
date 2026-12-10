// Package ghsnapshot fetches a GitHub pull request's CI + mergeability state
// from the GitHub API and treats that response as the single source of truth
// for the PR card (MUL-5265, Plan C). Webhooks and page visits only trigger a
// refresh; nothing here infers state incrementally from webhook payloads.
//
// The package has three layers:
//   - Client (this file): GitHub App auth — App JWT → installation access
//     token (cached per installation, refreshed early) → REST calls.
//   - snapshot.go: PR / Checks / Statuses queries, pagination, and
//     normalization into a flat per-check snapshot.
//   - refresh.go: the outbound work queue (dedup, single in-flight per PR,
//     bounded concurrency, Retry-After backoff), the head-SHA-guarded atomic
//     write, and the trigger surfaces (webhook / page visit / TTL sweep).
//
// Credential hygiene (acceptance criterion 6): the App private key and every
// installation token are treated as opaque secrets and are NEVER written to a
// log or embedded in an error message.
package ghsnapshot

import (
	"bytes"
	"context"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/sync/singleflight"
)

const (
	defaultAPIBase = "https://api.github.com"
	// Renew an installation token this long before it actually expires so an
	// in-flight request never races the expiry boundary. GitHub tokens live
	// one hour.
	tokenRenewSkew = 5 * time.Minute
)

// InstallationGoneError means GitHub no longer knows the installation: minting
// its token returned 404. Every call for that installation fails the same way
// until the App is reinstalled.
type InstallationGoneError struct{ InstallationID int64 }

func (e *InstallationGoneError) Error() string {
	return "github installation token: unexpected status 404"
}

// RateLimitError signals that GitHub asked us to back off. RetryAfter is how
// long to wait before retrying; it is derived from the Retry-After header, or
// the X-RateLimit-Reset header, or a conservative default.
type RateLimitError struct {
	RetryAfter time.Duration
	// Primary is true when X-RateLimit-Remaining reached 0 (core bucket
	// exhausted until X-RateLimit-Reset), rather than a secondary burst limit.
	Primary bool
	// Shed is true when this client refused the read locally because the
	// installation is below its write-headroom floor (quota.go). GitHub was
	// not called; priority reads still run (WithEssential).
	Shed bool
	// Header is the throttling response's headers, unclamped. Nil when the
	// error was not built from a response.
	Header http.Header
}

func (e *RateLimitError) Error() string {
	return fmt.Sprintf("github rate limited, retry after %s", e.RetryAfter)
}

const (
	enrichCacheTTL     = 60 * time.Second
	enrichCacheMaxSize = 512
)

type rateHeadroom struct {
	remaining int
	limit     int
	reset     time.Time
	observed  time.Time
}

type cachedRules struct {
	expiresAt time.Time
	required  map[string]bool
}

type cachedRed struct {
	expiresAt time.Time
	red       map[string]bool
}

// Client is an installation-token-authenticated GitHub API client. A nil
// *Client is a valid "feature disabled" value — every method the refresh
// pipeline calls tolerates it — so a deployment without a GitHub App private
// key degrades cleanly (acceptance criterion 4).
type Client struct {
	appID      string
	privateKey *rsa.PrivateKey
	apiBase    string
	httpClient *http.Client
	now        func() time.Time

	mu           sync.Mutex
	tokens       map[int64]cachedToken
	rateHeadroom map[int64]rateHeadroom
	// graphqlHeadroom is the separate GraphQL bucket (graphql.go); lastProbe
	// is when each installation's GET /rate_limit was last attempted.
	graphqlHeadroom map[int64]rateHeadroom
	lastProbe       map[int64]time.Time
	rulesCache      map[string]cachedRules
	redCache        map[string]cachedRed
	// sf collapses concurrent token mints for the same installation into a
	// single HTTP call, so the N workers of one installation don't each mint a
	// token on a cold cache or a simultaneous renew.
	sf singleflight.Group

	// quota meters requests, caches ETags and sheds reads (quota.go).
	quota quotaState
	// floorOverride replaces the derived write-headroom floor when > 0.
	floorOverride int
}

type cachedToken struct {
	token  string
	expiry time.Time
	// permissions is what GitHub granted this token, e.g. {"checks": "read"}.
	permissions map[string]string
}

// NewClientFromEnv builds a Client from GITHUB_APP_ID and GITHUB_APP_PRIVATE_KEY.
//
//   - Both unset → (nil, nil): the App API is simply not configured for this
//     deployment; the caller degrades the whole feature off.
//   - Key present but malformed → (nil, err): operator-actionable, surface it.
func NewClientFromEnv() (*Client, error) {
	appID := strings.TrimSpace(os.Getenv("GITHUB_APP_ID"))
	pemKey := strings.TrimSpace(os.Getenv("GITHUB_APP_PRIVATE_KEY"))
	if appID == "" || pemKey == "" {
		return nil, nil
	}
	key, err := jwt.ParseRSAPrivateKeyFromPEM([]byte(pemKey))
	if err != nil {
		// Deliberately do not include the key material in the error.
		return nil, fmt.Errorf("parse GITHUB_APP_PRIVATE_KEY: %w", err)
	}
	return &Client{
		appID:      appID,
		privateKey: key,
		apiBase:    defaultAPIBase,
		httpClient: &http.Client{Timeout: 20 * time.Second},
		now:        time.Now,
		tokens:     map[int64]cachedToken{},

		floorOverride: floorFromEnv(),
	}, nil
}

// Enabled reports whether the App API is configured. A nil client is disabled.
func (client *Client) Enabled() bool { return client != nil && client.privateKey != nil }

// signAppJWT mints the short-lived RS256 JWT GitHub requires for
// App-authenticated calls. iat is back-dated 60s to absorb clock skew and exp
// is capped at 9 minutes (GitHub's ceiling is 10).
func (client *Client) signAppJWT(now time.Time) (string, error) {
	claims := jwt.MapClaims{
		"iat": now.Add(-60 * time.Second).Unix(),
		"exp": now.Add(9 * time.Minute).Unix(),
		"iss": client.appID,
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	signed, err := tok.SignedString(client.privateKey)
	if err != nil {
		return "", errors.New("sign App JWT failed")
	}
	return signed, nil
}

// installationToken returns a cached installation access token, minting a new
// one via POST /app/installations/{id}/access_tokens when the cache is empty or
// within the renew skew of expiry. Concurrent callers for the same installation
// are collapsed by singleflight, so a cold cache under N workers mints once.
func (client *Client) installationToken(ctx context.Context, installationID int64) (string, error) {
	if tok, ok := client.cachedToken(installationID); ok {
		return tok, nil
	}
	v, err, _ := client.sf.Do(strconv.FormatInt(installationID, 10), func() (any, error) {
		// A concurrent caller may have minted while we waited for the flight.
		if tok, ok := client.cachedToken(installationID); ok {
			return tok, nil
		}
		return client.mintInstallationToken(ctx, installationID)
	})
	if err != nil {
		return "", err
	}
	return v.(string), nil
}

// cachedToken returns a cached token that is still outside the renew skew.
func (client *Client) cachedToken(installationID int64) (string, bool) {
	now := client.now()
	client.mu.Lock()
	defer client.mu.Unlock()
	if t, ok := client.tokens[installationID]; ok && now.Add(tokenRenewSkew).Before(t.expiry) {
		return t.token, true
	}
	return "", false
}

// mintInstallationToken exchanges the App JWT for a fresh installation token and
// caches it. Called under singleflight, so only one runs per installation.
func (client *Client) mintInstallationToken(ctx context.Context, installationID int64) (string, error) {
	now := client.now()
	appJWT, err := client.signAppJWT(now)
	if err != nil {
		return "", err
	}
	endpoint := fmt.Sprintf("%s/app/installations/%d/access_tokens", strings.TrimRight(client.apiBase, "/"), installationID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+appJWT)

	resp, err := client.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if isRateLimited(resp, body) {
		return "", rateLimitFromResponse(resp, client.now())
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusNotFound {
			return "", &InstallationGoneError{InstallationID: installationID}
		}
		// Never echo the body — a token-mint failure body can contain sensitive
		// hints; the status code is enough to diagnose.
		return "", fmt.Errorf("github installation token: unexpected status %d", resp.StatusCode)
	}
	var parsed struct {
		Token       string            `json:"token"`
		ExpiresAt   string            `json:"expires_at"`
		Permissions map[string]string `json:"permissions"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", errors.New("github installation token: malformed response")
	}
	if parsed.Token == "" {
		return "", errors.New("github installation token: empty token")
	}
	expiry := now.Add(time.Hour)
	if parsed.ExpiresAt != "" {
		if t, err := time.Parse(time.RFC3339, parsed.ExpiresAt); err == nil {
			expiry = t
		}
	}
	client.mu.Lock()
	client.tokens[installationID] = cachedToken{token: parsed.Token, expiry: expiry, permissions: parsed.Permissions}
	client.mu.Unlock()
	return parsed.Token, nil
}

// tokenCanRead reports whether the installation's cached token was granted at
// least read access to permission. It answers false until a request on this
// installation has minted a token, so callers ask after their first request.
func (client *Client) tokenCanRead(installationID int64, permission string) bool {
	client.mu.Lock()
	defer client.mu.Unlock()
	switch client.tokens[installationID].permissions[permission] {
	case "read", "write", "admin":
		return true
	}
	return false
}

// StatusError is a non-200 REST answer. Callers branch on Status (a missing
// file is a 404) without reading the body.
type StatusError struct{ Status int }

func (e *StatusError) Error() string {
	return fmt.Sprintf("github REST: unexpected status %d", e.Status)
}

// restGet authenticates against a fixed API path. Response bodies and tokens
// never appear in errors; permission failures must not pause an installation.
func (client *Client) restGet(ctx context.Context, installationID int64, path string) (json.RawMessage, error) {
	return client.restDo(ctx, installationID, http.MethodGet, path, nil, http.StatusOK)
}

// restPost sends a JSON body and expects 201 Created.
func (client *Client) restPost(ctx context.Context, installationID int64, path string, payload any) (json.RawMessage, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return client.restDo(ctx, installationID, http.MethodPost, path, raw, http.StatusCreated)
}

func (client *Client) restDo(ctx context.Context, installationID int64, method, path string, payload []byte, okStatus ...int) (json.RawMessage, error) {
	body, _, err := client.restDoFull(ctx, installationID, method, path, payload, okStatus...)
	return body, err
}

// restDoHeader is restGet that also returns the response headers (pagination).
func (client *Client) restDoHeader(ctx context.Context, installationID int64, path string) (json.RawMessage, http.Header, error) {
	return client.restDoFull(ctx, installationID, http.MethodGet, path, nil, http.StatusOK)
}

func (client *Client) restDoFull(ctx context.Context, installationID int64, method, path string, payload []byte, okStatus ...int) (json.RawMessage, http.Header, error) {
	if method == http.MethodGet && payload == nil && slices.Equal(okStatus, []int{http.StatusOK}) {
		return client.restGetShared(ctx, installationID, path)
	}
	body, header, _, err := client.restRequest(ctx, installationID, method, path, payload, "", okStatus...)
	return body, header, err
}

// restGetShared is a GET with the quota guards: shed below the write-headroom
// floor, collapse concurrent identical reads, and revalidate with ETag.
func (client *Client) restGetShared(ctx context.Context, installationID int64, path string) (json.RawMessage, http.Header, error) {
	class := metricClass(http.MethodGet, path)
	// The rate-limit probe is free and must always see GitHub, so it skips
	// the cache and the shedding.
	if path == "/rate_limit" {
		body, header, _, err := client.restRequest(ctx, installationID, http.MethodGet, path, nil, "", http.StatusOK)
		return body, header, err
	}
	key := strconv.FormatInt(installationID, 10) + "|" + path
	if !isEssential(ctx) {
		if wait, shed := client.shouldShed(installationID); shed {
			client.quota.counter(class).shed.Add(1)
			// A revalidation that finds a changed resource returns a full
			// 200 and spends quota, so below the floor a cached path that
			// GitHub confirmed within maxStaleBelowFloor is served from the
			// cache without a request. An older or cold path is refused.
			if body, header, ok := client.quota.cachedFresh(key, client.now(), maxStaleBelowFloor); ok {
				return body, header, nil
			}
			return nil, nil, &RateLimitError{RetryAfter: wait, Shed: true}
		}
	}
	for attempt := 0; ; attempt++ {
		led := false
		v, err, _ := client.quota.sf.Do(key, func() (any, error) {
			led = true
			return client.fetchConditional(ctx, installationID, path, key)
		})
		shared := !led
		if shared {
			client.quota.counter(class).deduped.Add(1)
		}
		// A leader whose own context ended must not fail a follower that is
		// still live: run the read again under this caller's context.
		if err != nil && shared && ctx.Err() == nil && attempt == 0 &&
			(errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		res, ok := v.(getResult)
		if !ok {
			return nil, nil, fmt.Errorf("github: unexpected single-flight result %T", v)
		}
		return res.body, res.header, nil
	}
}

// fetchConditional sends If-None-Match when a body is cached for key and
// serves the cached body on 304.
func (client *Client) fetchConditional(ctx context.Context, installationID int64, path, key string) (getResult, error) {
	entry, _ := client.quota.cached(key)
	etag := ""
	if entry != nil {
		etag = entry.etag
	}
	body, header, status, err := client.restRequest(ctx, installationID, http.MethodGet, path, nil, etag, http.StatusOK)
	if err != nil {
		return getResult{}, err
	}
	if status == http.StatusNotModified {
		client.quota.revalidated(key, client.now())
		return getResult{body: entry.body, header: entry.header}, nil
	}
	if tag := header.Get("ETag"); tag != "" {
		client.quota.store(key, &etagEntry{etag: tag, body: body, header: header, used: time.Now(), validated: client.now()})
	}
	return getResult{body: body, header: header}, nil
}

// restRequest performs one HTTP request and meters it. A non-empty etag makes
// it conditional; a 304 is then returned as success with status 304.
func (client *Client) restRequest(ctx context.Context, installationID int64, method, path string, payload []byte, etag string, okStatus ...int) (json.RawMessage, http.Header, int, error) {
	token, err := client.installationToken(ctx, installationID)
	if err != nil {
		return nil, nil, 0, err
	}
	endpoint := strings.TrimRight(client.apiBase, "/") + path
	var reqBody io.Reader
	if payload != nil {
		reqBody = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reqBody)
	if err != nil {
		return nil, nil, 0, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := client.httpClient.Do(req)
	if err != nil {
		return nil, nil, 0, err
	}
	defer resp.Body.Close()
	stats := client.quota.counter(metricClass(method, path))
	const maxBody = 8 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		stats.network.Add(1)
		return nil, nil, 0, errors.New("github REST: failed to read response")
	}
	if etag != "" && resp.StatusCode == http.StatusNotModified {
		stats.notModified.Add(1)
		client.recordResponseRateHeaders(installationID, resp.Header)
		return nil, resp.Header, resp.StatusCode, nil
	}
	stats.network.Add(1)
	if isRateLimited(resp, body) {
		rl := rateLimitFromResponse(resp, client.now())
		if rl.Primary {
			client.recordRate(installationID, 0, headerInt(resp.Header, "X-RateLimit-Limit"), client.now().Add(rl.RetryAfter))
		}
		return nil, nil, 0, rl
	}
	if !slices.Contains(okStatus, resp.StatusCode) {
		return nil, nil, 0, &StatusError{Status: resp.StatusCode}
	}
	client.recordResponseRateHeaders(installationID, resp.Header)
	if len(body) > maxBody {
		return nil, nil, 0, errors.New("github REST: response exceeds size limit")
	}
	return body, resp.Header, resp.StatusCode, nil
}

func headerInt(h http.Header, name string) int {
	n, err := strconv.Atoi(strings.TrimSpace(h.Get(name)))
	if err != nil {
		return 0
	}
	return n
}

func (client *Client) recordResponseRateHeaders(installationID int64, header http.Header) {
	if client == nil || header == nil {
		return
	}
	remRaw := strings.TrimSpace(header.Get("X-RateLimit-Remaining"))
	resetRaw := strings.TrimSpace(header.Get("X-RateLimit-Reset"))
	if remRaw == "" || resetRaw == "" {
		return
	}
	rem, err := strconv.Atoi(remRaw)
	if err != nil {
		return
	}
	resetUnix, err := strconv.ParseInt(resetRaw, 10, 64)
	if err != nil {
		return
	}
	client.recordRate(installationID, rem, headerInt(header, "X-RateLimit-Limit"), time.Unix(resetUnix, 0))
}

func (client *Client) recordRateHeadroom(installationID int64, remaining int, reset time.Time) {
	client.recordRate(installationID, remaining, 0, reset)
}

// recordRate stores the last reported quota. A zero limit keeps the limit
// already known for the installation.
func (client *Client) recordRate(installationID int64, remaining, limit int, reset time.Time) {
	if client == nil {
		return
	}
	client.mu.Lock()
	if client.rateHeadroom == nil {
		client.rateHeadroom = map[int64]rateHeadroom{}
	}
	if limit <= 0 {
		limit = client.rateHeadroom[installationID].limit
	}
	client.rateHeadroom[installationID] = rateHeadroom{remaining: remaining, limit: limit, reset: reset, observed: client.now()}
	client.mu.Unlock()
}

// LowRateHeadroom reports whether the installation's observed GitHub REST core
// remaining count is below floor before its window reset. Background sweeps
// yield when true so real-time CI webhooks retain quota.
func (client *Client) LowRateHeadroom(installationID int64, floor int) bool {
	if client == nil || floor <= 0 {
		return false
	}
	now := client.now()
	client.mu.Lock()
	h, ok := client.rateHeadroom[installationID]
	client.mu.Unlock()
	if !ok || !now.Before(h.reset) {
		return false
	}
	return h.remaining < floor
}

func (client *Client) cachedRequiredRules(key string) (map[string]bool, bool) {
	if client == nil {
		return nil, false
	}
	now := client.now()
	client.mu.Lock()
	entry, ok := client.rulesCache[key]
	client.mu.Unlock()
	if !ok || !now.Before(entry.expiresAt) {
		return nil, false
	}
	return entry.required, true
}

func (client *Client) storeRequiredRules(key string, required map[string]bool) {
	if client == nil || required == nil {
		return
	}
	now := client.now()
	client.mu.Lock()
	if client.rulesCache == nil {
		client.rulesCache = map[string]cachedRules{}
	} else if len(client.rulesCache) >= enrichCacheMaxSize {
		clear(client.rulesCache)
	}
	client.rulesCache[key] = cachedRules{expiresAt: now.Add(enrichCacheTTL), required: required}
	client.mu.Unlock()
}

func (client *Client) cachedRedContexts(key string) (map[string]bool, bool) {
	if client == nil {
		return nil, false
	}
	now := client.now()
	client.mu.Lock()
	entry, ok := client.redCache[key]
	client.mu.Unlock()
	if !ok || !now.Before(entry.expiresAt) {
		return nil, false
	}
	return entry.red, true
}

func (client *Client) storeRedContexts(key string, red map[string]bool) {
	if client == nil || red == nil {
		return
	}
	now := client.now()
	client.mu.Lock()
	if client.redCache == nil {
		client.redCache = map[string]cachedRed{}
	} else if len(client.redCache) >= enrichCacheMaxSize {
		clear(client.redCache)
	}
	client.redCache[key] = cachedRed{expiresAt: now.Add(enrichCacheTTL), red: red}
	client.mu.Unlock()
}

func isRateLimited(resp *http.Response, body []byte) bool {
	if resp.StatusCode == http.StatusTooManyRequests {
		return true
	}
	if resp.StatusCode != http.StatusForbidden {
		return false
	}
	if resp.Header.Get("X-RateLimit-Remaining") == "0" || resp.Header.Get("Retry-After") != "" {
		return true
	}
	var failure struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &failure) != nil {
		return false
	}
	message := strings.ToLower(failure.Message)
	return strings.Contains(message, "secondary rate limit") || strings.Contains(message, "abuse detection")
}

// rateLimitFromResponse builds a RateLimitError from GitHub's throttling
// headers. Retry-After (seconds) wins; then X-RateLimit-Reset (unix seconds);
// otherwise a conservative 60s. The wait is clamped to [1s, 5m].
func rateLimitFromResponse(resp *http.Response, now time.Time) *RateLimitError {
	wait := time.Minute
	if v := resp.Header.Get("Retry-After"); v != "" {
		if secs, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && secs >= 0 {
			wait = time.Duration(secs) * time.Second
		}
	} else if v := resp.Header.Get("X-RateLimit-Reset"); v != "" {
		if unix, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
			if d := time.Unix(unix, 0).Sub(now); d > 0 {
				wait = d
			}
		}
	}
	if wait < time.Second {
		wait = time.Second
	}
	if wait > 5*time.Minute {
		wait = 5 * time.Minute
	}
	primary := strings.TrimSpace(resp.Header.Get("X-RateLimit-Remaining")) == "0"
	return &RateLimitError{RetryAfter: wait, Primary: primary, Header: resp.Header.Clone()}
}
