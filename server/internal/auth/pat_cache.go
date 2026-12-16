package auth

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"
)

// AuthCacheTTL bounds how long a token-hash lookup stays cached before
// the auth middleware goes back to Postgres. Shared by PATCache and
// DaemonTokenCache so both kinds of token follow the same revocation
// latency contract. Short enough that revocation lag from a missed
// invalidation is bounded; long enough that a high-frequency client
// (CLI, daemon) collapses from one DB round-trip per request to one
// per TTL window.
const AuthCacheTTL = 10 * time.Minute

// patCachePrefix namespaces auth-cache keys away from the realtime relay
// (ws:*) and local-skill (mul:local_skill:*) keys.
//
// v4 stores a JSON-encoded CachedPAT (user_id, token_id, token_name,
// token_prefix, scopes, workspace_id) or the patRevokedValue marker.
// v3 stores the pre-MUL-10961 CachedPAT without token_id/token_name.
// v2 stores a bare user_id or patRevokedValue; v1 stores a bare user_id only.
// Invalidate marks v4, v3, and v2 revoked and deletes v1 so pre-upgrade
// servers cannot serve a revoked token.
const (
	patCachePrefix       = "mul:auth:pat:v4:"
	v3PATCachePrefix     = "mul:auth:pat:v3:"
	v2PATCachePrefix     = "mul:auth:pat:v2:"
	legacyPATCachePrefix = "mul:auth:pat:"
)

// CachedPAT holds the authorization attributes cached for a Personal Access Token.
type CachedPAT struct {
	UserID      string   `json:"u"`
	TokenID     string   `json:"i,omitempty"`
	TokenName   string   `json:"n,omitempty"`
	TokenPrefix string   `json:"p,omitempty"`
	Scopes      []string `json:"s,omitempty"`
	WorkspaceID string   `json:"w,omitempty"`
}

// PATCache caches resolved PAT lookups in Redis, or in process when no Redis
// client is configured. A nil *PATCache is safe to use — every method becomes
// a no-op or reports a cache miss, and the auth middleware degrades to direct
// DB lookups.
//
// Invalidate overwrites the entry with a revoked marker for a full
// AuthCacheTTL and Set only fills an absent key (SETNX), so a lookup that
// read the token before its revocation committed cannot re-cache it.
type PATCache struct {
	rdb   redis.UniversalClient
	local *localTTLCache[CachedPAT] // set only when rdb is nil
	fence invalidationFence
}

// patRevokedValue can never be a valid JSON object or user id.
const patRevokedValue = "revoked"

// NewPATCache returns a cache backed by rdb. With a nil rdb it returns a
// bounded in-process cache with the same contract (CHE-7639: C00 runs without
// Redis, and an uncached PAT is one DB read plus one last_used write per
// request).
func NewPATCache(rdb redis.UniversalClient) *PATCache {
	if rdb == nil {
		return &PATCache{local: newLocalTTLCache[CachedPAT]()}
	}
	return &PATCache{rdb: rdb}
}

func patCacheKey(hash string) string       { return patCachePrefix + hash }
func v3PATCacheKey(hash string) string     { return v3PATCachePrefix + hash }
func v2PATCacheKey(hash string) string     { return v2PATCachePrefix + hash }
func legacyPATCacheKey(hash string) string { return legacyPATCachePrefix + hash }

// Get returns the cached user_id for a legacy full-access PAT hash.
// Kept for callers/tests that only need user_id; prefer GetEntry for scoped PATs.
func (c *PATCache) Get(ctx context.Context, hash string) (userID string, ok bool) {
	entry, ok := c.GetEntry(ctx, hash)
	if !ok {
		return "", false
	}
	return entry.UserID, true
}

// GetEntry returns the cached PAT attributes for a token hash. ok=false on
// cache miss, revocation marker, malformed payload, or any Redis error — a dead
// Redis must not take down auth.
func (c *PATCache) GetEntry(ctx context.Context, hash string) (CachedPAT, bool) {
	if c == nil {
		return CachedPAT{}, false
	}
	if c.local != nil {
		entry, ok := c.local.get(hash)
		if !ok || entry.UserID == "" {
			return CachedPAT{}, false
		}
		entry.Scopes = cloneScopes(entry.Scopes)
		return entry, true
	}
	v, err := c.rdb.Get(ctx, patCacheKey(hash)).Result()
	if err != nil {
		if !errors.Is(err, redis.Nil) {
			slog.Warn("pat_cache: get failed; falling back to DB", "error", err)
		}
		return CachedPAT{}, false
	}
	if v == patRevokedValue {
		return CachedPAT{}, false
	}
	var entry CachedPAT
	if err := json.Unmarshal([]byte(v), &entry); err != nil || entry.UserID == "" {
		slog.Warn("pat_cache: invalid cached entry; falling back to DB", "error", err)
		return CachedPAT{}, false
	}
	return entry, true
}

// Set populates an absent entry for a full-access PAT with the given TTL.
// Prefer SetEntry when caching scoped or workspace-bound PATs.
func (c *PATCache) Set(ctx context.Context, hash, userID string, ttl time.Duration) {
	c.SetEntry(ctx, hash, CachedPAT{UserID: userID}, ttl)
}

// SetEntry populates an absent entry with the given TTL. Callers MUST pass a
// TTL no longer than the token's remaining lifetime — otherwise an entry could
// outlive the PAT's expires_at and let an expired token pass auth on cache hit.
// Use TTLForExpiry to compute it from a token's expires_at.
//
// Errors are logged and swallowed — a cache write failure is not a request failure.
func (c *PATCache) SetEntry(ctx context.Context, hash string, entry CachedPAT, ttl time.Duration) {
	if c == nil || ttl <= 0 || entry.UserID == "" {
		return
	}
	if c.local != nil {
		entry.Scopes = cloneScopes(entry.Scopes)
		c.local.set(hash, entry, ttl)
		return
	}
	raw, err := json.Marshal(entry)
	if err != nil {
		slog.Warn("pat_cache: marshal failed", "error", err)
		return
	}
	if err := c.rdb.SetNX(ctx, patCacheKey(hash), string(raw), ttl).Err(); err != nil {
		slog.Warn("pat_cache: set failed", "error", err)
	}
}

// Begin returns a fence generation. Call it after a cache miss and BEFORE the
// Postgres read, then fill with SetIfNotInvalidated: if Invalidate ran in this
// process in between, the fill is dropped so a revoke is not undone by a
// request that read the token just before it.
func (c *PATCache) Begin() uint64 {
	if c == nil {
		return 0
	}
	return c.fence.begin()
}

// SetIfNotInvalidated is Set, skipped when an Invalidate ran in this process
// since Begin returned gen. With Redis the entry is written first and removed
// again if the fence moved meanwhile, so no interleaving leaves a stale entry.
func (c *PATCache) SetIfNotInvalidated(ctx context.Context, gen uint64, hash, userID string, ttl time.Duration) {
	c.SetEntryIfNotInvalidated(ctx, gen, hash, CachedPAT{UserID: userID}, ttl)
}

// SetEntryIfNotInvalidated is SetEntry behind the same revoke fence as
// SetIfNotInvalidated: the fill is dropped (or removed again on Redis) when an
// Invalidate ran in this process since Begin returned gen.
func (c *PATCache) SetEntryIfNotInvalidated(ctx context.Context, gen uint64, hash string, entry CachedPAT, ttl time.Duration) {
	if c == nil || ttl <= 0 || entry.UserID == "" {
		return
	}
	if c.local != nil {
		entry.Scopes = cloneScopes(entry.Scopes)
		c.local.setIf(hash, entry, ttl, func() bool { return c.fence.unchanged(gen) })
		return
	}
	c.SetEntry(ctx, hash, entry, ttl)
	if !c.fence.unchanged(gen) {
		if err := c.rdb.Del(ctx, patCacheKey(hash)).Err(); err != nil {
			slog.Warn("pat_cache: fenced fill cleanup failed; entry will expire on TTL", "error", err)
		}
	}
}

// TTLForExpiry returns the cache TTL for a token given its expires_at.
//   - Zero expiresAt (token never expires) → full AuthCacheTTL.
//   - expiresAt in the future → min(AuthCacheTTL, time until expiry).
//   - expiresAt at or before now → 0 (caller should skip caching; the
//     middleware shouldn't reach here because the SELECT already
//     filters expired tokens, but a TOCTOU between SELECT and Set is
//     possible).
//
// Pass time.Time{} when the token has no expiry (pgtype.Timestamptz with
// Valid=false maps to a zero Time).
func TTLForExpiry(now, expiresAt time.Time) time.Duration {
	if expiresAt.IsZero() {
		return AuthCacheTTL
	}
	remaining := expiresAt.Sub(now)
	if remaining <= 0 {
		return 0
	}
	if remaining < AuthCacheTTL {
		return remaining
	}
	return AuthCacheTTL
}

// Invalidate marks hash revoked. Called after PAT revocation commits so the
// revoke takes effect immediately rather than waiting for the TTL.
func (c *PATCache) Invalidate(ctx context.Context, hash string) {
	if c == nil {
		return
	}
	c.fence.bump() // before the delete: see invalidationFence
	if c.local != nil {
		c.local.invalidate(hash)
		return
	}
	var stale []string
	stale = append(stale, legacyPATCacheKey(hash))
	for _, key := range []string{patCacheKey(hash), v3PATCacheKey(hash), v2PATCacheKey(hash)} {
		if err := c.rdb.Set(ctx, key, patRevokedValue, AuthCacheTTL).Err(); err != nil {
			slog.Warn("pat_cache: invalidate failed; deleting", "error", err)
			stale = append(stale, key)
		}
	}
	// One key per DEL: the keys can hash to different cluster slots.
	for _, k := range stale {
		if err := c.rdb.Del(ctx, k).Err(); err != nil {
			slog.Warn("pat_cache: delete failed; entry will expire on TTL", "error", err)
		}
	}
}

// cloneScopes copies a scope slice so an in-process cache entry never aliases
// a caller's slice.
func cloneScopes(scopes []string) []string {
	if scopes == nil {
		return nil
	}
	out := make([]string, len(scopes))
	copy(out, scopes)
	return out
}
