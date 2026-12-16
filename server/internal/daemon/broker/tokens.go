package broker

import (
	"bytes"
	"context"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// operationDeadline bounds one broker operation (plan 3.9). It is the
// authority lease, not a token lifetime: GitHub fixes that at one hour.
const operationDeadline = 10 * time.Minute

// maxReadTokens bounds the read tokens one run may hold at once, so run-end
// revocation has a fixed amount of work.
const maxReadTokens = 4

// Tokens is how a broker gets and drops its GitHub credential (plan 3.9). The
// token lives in broker memory for one operation and never enters the sandbox.
type Tokens struct {
	APIBase        string // https://api.github.com
	AppID          string
	InstallationID int64
	Key            *rsa.PrivateKey
	Source         TokenSource
	HTTP           *http.Client // nil means http.DefaultClient
	// Alert is told when a token could not be revoked before RetryFor ran out
	// or the broker closed. The broker also logs it.
	Alert func(Alert)
	// RetryBase and RetryFor shape the revoke retry; zero means 1s and 5 minutes.
	RetryBase, RetryFor time.Duration
	// RevokeTimeout bounds one revoke call; zero means 15s.
	RevokeTimeout time.Duration
	// ReadMargin is how close to expiry the run's read token is replaced; zero means 10 minutes.
	ReadMargin time.Duration
}

// TokenSource mints a short-lived installation token for one repository.
// Tokens without a source keep using the local App-key path below.
type TokenSource interface {
	Mint(context.Context, int64, map[string]string) (string, time.Time, GitIdentity, error)
}

// GitIdentity is the commit author and committer returned with a server token.
type GitIdentity struct {
	Name, Email string
}

// Alert says which token may still be live and until when. TokenSHA256 is a
// short hash prefix, never the token.
type Alert struct {
	Repo, TokenSHA256 string
	ExpiresAt         time.Time
	Err               error
}

type grant struct {
	repoID   int64
	permsKey string
	token    string
	expires  time.Time
	identity GitIdentity
}

func (g grant) repoLabel(fallback string) string {
	if g.repoID > 0 {
		return strconv.FormatInt(g.repoID, 10)
	}
	return fallback
}

func canonicalPermsKey(perms map[string]string) string {
	if len(perms) == 0 {
		return ""
	}
	keys := make([]string, 0, len(perms))
	for k := range perms {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(perms[k])
	}
	return b.String()
}

// id is the log-safe name of a token.
func (g grant) id() string {
	sum := sha256.Sum256([]byte(g.token))
	return hex.EncodeToString(sum[:])[:8]
}

func (t *Tokens) client() *http.Client {
	if t.HTTP != nil {
		return t.HTTP
	}
	return http.DefaultClient
}

func (t *Tokens) call(ctx context.Context, method, path, auth string, body any) (*http.Response, error) {
	var in bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&in).Encode(body); err != nil {
			return nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(t.APIBase, "/")+path, &in)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+auth)
	return t.client().Do(req)
}

// readPerms is the restricted read token (plan 3.9): read-only, no write.
var readPerms = map[string]string{
	"contents": "read", "pull_requests": "read", "issues": "read",
	"checks": "read", "actions": "read", "metadata": "read",
}

// mint asks for a token naming one repository with exactly perms.
func (t *Tokens) mint(ctx context.Context, repoID int64, perms map[string]string) (grant, error) {
	if t.Source != nil {
		token, expires, identity, err := t.Source.Mint(ctx, repoID, perms)
		if err != nil {
			return grant{}, err
		}
		if token == "" {
			return grant{}, errors.New("mint token: empty server response")
		}
		return grant{token: token, expires: expires, identity: identity}, nil
	}
	now := time.Now()
	appJWT, err := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iat": now.Add(-60 * time.Second).Unix(), // clock skew
		"exp": now.Add(9 * time.Minute).Unix(),
		"iss": t.AppID,
	}).SignedString(t.Key)
	if err != nil {
		return grant{}, errors.New("sign App JWT failed")
	}
	resp, err := t.call(ctx, http.MethodPost, fmt.Sprintf("/app/installations/%d/access_tokens", t.InstallationID), appJWT,
		map[string]any{"repository_ids": []int64{repoID}, "permissions": perms})
	if err != nil {
		return grant{}, fmt.Errorf("mint token: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return grant{}, fmt.Errorf("mint token: %w", newUpstreamError(resp.StatusCode, resp.Header, body))
	}
	var out struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.Token == "" {
		return grant{}, errors.New("mint token: malformed response")
	}
	return grant{token: out.Token, expires: out.ExpiresAt}, nil
}

// authorizeWorkflowsPush has the server check and record the push that needs a
// workflows token. It fails closed when the token source cannot do that.
func (t *Tokens) authorizeWorkflowsPush(ctx context.Context, repoID int64, ex ExceptionRef) error {
	src, ok := t.Source.(ExceptionTokenSource)
	if !ok {
		return errors.New("this run's token source cannot authorize a workflows push: an exception that changes .github/workflows needs the server token source")
	}
	return src.AuthorizePush(ctx, repoID, ex)
}

// mintWorkflows asks the server for a push token that also carries
// workflows:write, bound to one exception. It fails closed when the token
// source cannot do that.
func (t *Tokens) mintWorkflows(ctx context.Context, repoID int64, ex ExceptionRef) (grant, error) {
	src, ok := t.Source.(ExceptionTokenSource)
	if !ok {
		return grant{}, errors.New("this run's token source cannot mint a workflows token: an exception that changes .github/workflows needs the server token source")
	}
	perms := map[string]string{}
	for k, v := range workflowsPerms {
		perms[k] = v
	}
	token, expires, identity, err := src.MintForException(ctx, repoID, perms, ex)
	if err != nil {
		return grant{}, err
	}
	if token == "" {
		return grant{}, errors.New("mint token: empty server response")
	}
	return grant{token: token, expires: expires, identity: identity}, nil
}

// identityReadPerms is the minimal read-only permission set accepted by the
// server token endpoint when resolving the App bot identity.
var identityReadPerms = map[string]string{"metadata": "read"}

// TokenPermissionSets returns every permission set the broker requests from a
// token source so cross-package contract tests catch server/broker drift.
func TokenPermissionSets() map[string]map[string]string {
	clone := func(in map[string]string) map[string]string {
		out := make(map[string]string, len(in))
		for k, v := range in {
			out[k] = v
		}
		return out
	}
	return map[string]map[string]string{
		"push":     {"contents": "write"},
		"pr-write": PRPermissions("edit"),
		"pr-ready": PRPermissions("ready"),
		"merge":    PRPermissions("merge"),
		"read":     clone(readPerms),
		"identity": clone(identityReadPerms),
	}
}

// GitIdentity mints and immediately revokes a least-privilege read token to
// obtain the server-selected App identity before the agent can create commits.
// Local token sources have no server identity and return the zero value.
func (t *Tokens) GitIdentity(ctx context.Context, repoID int64) (GitIdentity, error) {
	if t.Source == nil {
		return GitIdentity{}, nil
	}
	g, err := t.mint(ctx, repoID, identityReadPerms)
	if err != nil {
		return GitIdentity{}, err
	}
	if err := t.drop(ctx, g); err != nil {
		return GitIdentity{}, fmt.Errorf("revoke identity token: %w", err)
	}
	return g.identity, nil
}

// RevokeToken immediately revokes a GitHub installation access token via
// DELETE /installation/token. A 401 means the token is already dead.
func RevokeToken(ctx context.Context, apiBase string, client *http.Client, token string) error {
	if strings.TrimSpace(token) == "" {
		return errors.New("revoke token: empty token")
	}
	if apiBase == "" {
		apiBase = "https://api.github.com"
	}
	return (&Tokens{APIBase: apiBase, HTTP: client}).drop(ctx, grant{token: token})
}

// drop calls DELETE /installation/token. A 401 means the token is already
// dead, which is what we want.
func (t *Tokens) drop(ctx context.Context, g grant) error {
	return RevokeInstallationToken(ctx, t.client(), t.APIBase, g.token)
}

// RevokeInstallationToken deletes a minted GitHub installation token via
// DELETE /installation/token. A 204 or 401 means the token is dead.
func RevokeInstallationToken(ctx context.Context, httpClient *http.Client, apiBase, token string) error {
	if strings.TrimSpace(token) == "" {
		return errors.New("revoke token: empty token")
	}
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	if strings.TrimSpace(apiBase) == "" {
		apiBase = "https://api.github.com"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, strings.TrimRight(apiBase, "/")+"/installation/token", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusUnauthorized {
		return fmt.Errorf("revoke token: status %d", resp.StatusCode)
	}
	return nil
}

// revoke drops g right after the operation, success or failure. A failure
// retries in the background with doubling backoff for RetryFor, then alerts
// with the expiry time. Close cuts the retry short and alerts the same way.
func (b *Broker) revoke(g grant) {
	t := b.tokens
	if t == nil {
		return
	}
	err := b.dropOnce(t, g)
	if err == nil {
		return
	}
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		b.retryRevoke(t, g, err)
	}()
}

func (b *Broker) dropOnce(t *Tokens, g grant) error {
	ctx, cancel := context.WithTimeout(context.Background(), or(t.RevokeTimeout, 15*time.Second)) // not b.bg: Close still gets a last try
	defer cancel()
	err := t.drop(ctx, g)
	if err == nil {
		b.settle(g)
		b.log.Info("broker token revoked", "repo", g.repoLabel(b.pinRepo()), "token", g.id())
	}
	return err
}

func (b *Broker) retryRevoke(t *Tokens, g grant, err error) {
	wait, giveUp := or(t.RetryBase, time.Second), time.NewTimer(or(t.RetryFor, 5*time.Minute))
	defer giveUp.Stop()
	for {
		b.log.Warn("broker token revoke failed, retrying", "repo", g.repoLabel(b.pinRepo()), "token", g.id(), "error", err)
		select {
		case <-time.After(wait):
			if err = b.dropOnce(t, g); err == nil {
				return
			}
			wait = min(wait*2, 30*time.Second)
		case <-giveUp.C:
			b.markAlerted(g)
			b.alert(t, g, err)
			return // still tracked: Close tries once more, after this worker has ended
		case <-b.bg.Done(): // one last try before the broker goes away
			if err = b.dropOnce(t, g); err != nil {
				b.markAlerted(g)
				b.alert(t, g, err)
			}
			return
		}
	}
}

func (b *Broker) alert(t *Tokens, g grant, err error) {
	a := Alert{Repo: g.repoLabel(b.pinRepo()), TokenSHA256: g.id(), ExpiresAt: g.expires, Err: err}
	b.log.Error("broker token not revoked", "repo", a.Repo, "token", a.TokenSHA256, "expires_at", a.ExpiresAt, "error", err)
	if t.Alert != nil {
		t.Alert(a)
	}
}

func or(d, def time.Duration) time.Duration {
	if d == 0 {
		return def
	}
	return d
}

// readTokenAllowed refuses a run that may not hold a read token. The token is
// the one credential that enters the sandbox (plan 3.2). An elevated run reads
// through the read proxy instead, so it gets none — enforced via immutable
// launch authority even when pin.Elevation is nil.
func (b *Broker) readTokenAllowed(w http.ResponseWriter) bool {
	if b.tokens == nil {
		http.Error(w, "this run has no GitHub access", http.StatusNotImplemented)
		return false
	}
	if b.launch.Elevated {
		http.Error(w, "an elevated run reads through the read proxy", http.StatusForbidden)
		return false
	}
	if pin, pinned := b.snapshotPin(); pinned && pin.Elevation != nil {
		http.Error(w, "an elevated run reads through the read proxy", http.StatusForbidden)
		return false
	}
	return true
}

func (b *Broker) decodeAndAuthorizeRead(r *http.Request) (repoID int64, status int, err error) {
	var req ReadTokenRequest
	if r.Body != nil {
		raw, rerr := io.ReadAll(io.LimitReader(r.Body, 64<<10+1))
		if rerr != nil {
			return 0, http.StatusBadRequest, fmt.Errorf("bad request: %w", rerr)
		}
		if len(raw) > 64<<10 {
			return 0, http.StatusBadRequest, errors.New("request body too large")
		}
		if len(bytes.TrimSpace(raw)) > 0 {
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.DisallowUnknownFields()
			if derr := dec.Decode(&req); derr != nil {
				return 0, http.StatusBadRequest, fmt.Errorf("bad request: %w", derr)
			}
		}
	}
	q := r.URL.Query()
	if qr := strings.TrimSpace(q.Get("repo")); qr != "" {
		if req.Repo != "" && req.Repo != qr {
			return 0, http.StatusBadRequest, errors.New("conflicting repository parameters")
		}
		req.Repo = qr
	}
	if qid := strings.TrimSpace(q.Get("repo_id")); qid != "" {
		id, perr := strconv.ParseInt(qid, 10, 64)
		if perr != nil || id <= 0 {
			return 0, http.StatusBadRequest, errors.New("invalid repo_id query parameter")
		}
		if req.RepoID != 0 && req.RepoID != id {
			return 0, http.StatusBadRequest, errors.New("conflicting repository ID parameters")
		}
		req.RepoID = id
	}
	pin, pinned := b.snapshotPin()
	var pinnedID int64
	if pinned {
		pinnedID, _ = pin.repoID()
	}
	_, repoID, status, err = resolveReadTarget(req, b.launch, pinned, strings.ToLower(pin.Slug), pinnedID)
	return repoID, status, err
}

// handleReadToken hands the run a read-only token for an authorized repository.
// The broker keeps its own copy and revokes it when the run ends.
func (b *Broker) handleReadToken(w http.ResponseWriter, r *http.Request) {
	if !b.readTokenAllowed(w) {
		return
	}
	repoID, status, err := b.decodeAndAuthorizeRead(r)
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	if !b.reserveRead() {
		http.Error(w, "this run holds the most read tokens it may", http.StatusTooManyRequests)
		return
	}
	g, status, err := b.mintFor(r.Context(), repoID, readPerms)
	if err != nil {
		b.rdmu.Lock()
		b.pending--
		b.rdmu.Unlock()
		b.log.Warn("broker read token", "task", b.task, "repo", repoID, "status", status, "error", err)
		writeMintError(w, err, status)
		return
	}
	b.rdmu.Lock()
	b.pending--
	b.recordReadGrantLocked(g)
	b.rdmu.Unlock()
	_ = json.NewEncoder(w).Encode(ReadToken{Token: g.token, ExpiresAt: g.expires})
}

// staleRead is a replaced read token that GitHub may still accept. It stays
// tracked until a revoke succeeds. Close makes the last attempt, after every
// retry worker has ended, so the worker and Close never race for the token.
type staleRead struct {
	g       grant
	alerted bool // the expiry alert is out; Close does not repeat it
}

func (b *Broker) recordReadGrantLocked(g grant) {
	if b.knownReadRepo == nil {
		b.knownReadRepo = map[string]int64{}
	}
	b.knownReadRepo[g.id()] = g.repoID
	b.reads = append(b.reads, g)
}

func (b *Broker) settle(g grant) {
	b.rdmu.Lock()
	delete(b.unrevoked, g.id())
	b.rdmu.Unlock()
}

func (b *Broker) markAlerted(g grant) {
	b.rdmu.Lock()
	if s := b.unrevoked[g.id()]; s != nil {
		s.alerted = true
	}
	b.rdmu.Unlock()
}

// handleReadRefresh replaces the read token named in staleTokenHeader (plan
// 3.9: revoked on every refresh of the previous token). The new token is
// minted first, so a failed mint leaves the old one working; the old one is
// revoked before the reply, so a reply means the old token is dead. Refreshes
// run one at a time: a caller whose stale token is already gone gets the
// newest token instead of causing a third mint. A refresh needs a free slot
// (the old token holds its own until its revoke succeeds); with none free it
// answers 429 and mints nothing, and the caller keeps its current token.
func (b *Broker) handleReadRefresh(w http.ResponseWriter, r *http.Request) {
	if !b.readTokenAllowed(w) {
		return
	}
	repoID, status, err := b.decodeAndAuthorizeRead(r)
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	b.refmu.Lock()
	defer b.refmu.Unlock()
	b.refreshRead(w, r, repoID, canonicalPermsKey(readPerms), r.Header.Get(staleTokenHeader))
}

// handleReadCurrent hands the run its read token for the resolved repository and
// keeps it in the broker's memory only (plan 3.9: no token value on disk). The
// token is reused until it is within ReadMargin of expiry; then it is replaced
// and the old one revoked.
func (b *Broker) handleReadCurrent(w http.ResponseWriter, r *http.Request) {
	if !b.readTokenAllowed(w) {
		return
	}
	repoID, status, err := b.decodeAndAuthorizeRead(r)
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	permsKey := canonicalPermsKey(readPerms)
	b.refmu.Lock()
	defer b.refmu.Unlock()
	stale := ""
	if g, ok := b.newestReadFor(repoID, permsKey); ok {
		if time.Until(g.expires) > or(b.tokens.ReadMargin, 10*time.Minute) {
			_ = json.NewEncoder(w).Encode(ReadToken{Token: g.token, ExpiresAt: g.expires})
			return
		}
		stale = g.id()
	}
	b.refreshRead(w, r, repoID, permsKey, stale)
}

// refreshRead mints a replacement and revokes stale. The caller holds refmu.
func (b *Broker) refreshRead(w http.ResponseWriter, r *http.Request, repoID int64, permsKey, stale string) {
	if stale != "" {
		b.rdmu.Lock()
		knownRepo, known := b.knownReadRepo[stale]
		idx := b.readIndexLocked(stale)
		if known && knownRepo != repoID {
			b.rdmu.Unlock()
			http.Error(w, "stale token does not match requested repository", http.StatusForbidden)
			return
		}
		if idx < 0 {
			if g, ok := b.newestReadForLocked(repoID, permsKey); ok { // another caller already replaced it
				b.rdmu.Unlock()
				_ = json.NewEncoder(w).Encode(ReadToken{Token: g.token, ExpiresAt: g.expires})
				return
			}
		}
		b.rdmu.Unlock()
	}
	if !b.reserveRead() { // a swap needs a slot too: the old token stays live until its revoke succeeds
		http.Error(w, "this run holds the most read tokens it may", http.StatusTooManyRequests)
		return
	}
	g, status, err := b.mintFor(r.Context(), repoID, readPerms)
	b.rdmu.Lock()
	b.pending--
	if err != nil {
		b.rdmu.Unlock()
		b.log.Warn("broker read token refresh", "task", b.task, "repo", repoID, "status", status, "error", err)
		writeMintError(w, err, status)
		return
	}
	var old *grant
	if i := b.readIndexLocked(stale); i >= 0 {
		o := b.reads[i]
		old = &o
		b.reads = append(b.reads[:i], b.reads[i+1:]...)
		if b.unrevoked == nil { // tracked until a revoke succeeds, so Close can retry it
			b.unrevoked = map[string]*staleRead{}
		}
		b.unrevoked[o.id()] = &staleRead{g: o}
	}
	b.recordReadGrantLocked(g)
	b.rdmu.Unlock()
	if old != nil {
		b.revoke(*old) // a failure retries in the background, then alerts; the refresh already succeeded
	}
	_ = json.NewEncoder(w).Encode(ReadToken{Token: g.token, ExpiresAt: g.expires})
}

func (b *Broker) readIndexLocked(id string) int {
	if id == "" {
		return -1
	}
	for i, g := range b.reads {
		if g.id() == id {
			return i
		}
	}
	return -1
}

func (b *Broker) newestReadFor(repoID int64, permsKey string) (grant, bool) {
	b.rdmu.Lock()
	defer b.rdmu.Unlock()
	return b.newestReadForLocked(repoID, permsKey)
}

func (b *Broker) newestReadForLocked(repoID int64, permsKey string) (grant, bool) {
	for i := len(b.reads) - 1; i >= 0; i-- {
		g := b.reads[i]
		if g.repoID == repoID && g.permsKey == permsKey {
			return g, true
		}
	}
	return grant{}, false
}

// reserveRead takes one of the maxReadTokens slots before a mint starts, so
// concurrent requests cannot pass the cap together. A replaced token whose
// revoke has not succeeded still holds its slot, so a revoke outage cannot
// grow the number of live tokens.
func (b *Broker) reserveRead() bool {
	b.rdmu.Lock()
	defer b.rdmu.Unlock()
	if len(b.reads)+len(b.unrevoked)+b.pending >= maxReadTokens {
		return false
	}
	b.pending++
	return true
}

// revokeReads drops every read token handed out, all at once, so a stalled
// GitHub costs one timeout and not one per token. Close calls it after the
// last request has finished, so no new token can appear behind it.
func (b *Broker) revokeReads() {
	b.rdmu.Lock()
	reads := b.reads
	b.reads = nil
	b.rdmu.Unlock()
	var wg sync.WaitGroup
	for _, g := range reads {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b.revoke(g)
		}()
	}
	wg.Wait()
}

// revokeLeftovers makes one last try at every replaced token still tracked.
// Close calls it after the retry workers have ended: whatever is left here
// outlived its retries, and nothing else can still be revoking it.
func (b *Broker) revokeLeftovers() {
	b.rdmu.Lock()
	left := make([]*staleRead, 0, len(b.unrevoked))
	for _, s := range b.unrevoked {
		left = append(left, s)
	}
	b.rdmu.Unlock()
	t := b.tokens
	if t == nil {
		return
	}
	var wg sync.WaitGroup
	for _, s := range left {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := b.dropOnce(t, s.g); err != nil && !s.alerted {
				b.alert(t, s.g, err)
			}
		}()
	}
	wg.Wait()
}
