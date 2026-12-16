package handler

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

const (
	staleSessionMinutesEnv     = "MULTICA_STALE_SESSION_MINUTES"
	staleSessionMinutesDefault = 55
	staleSessionModelTTLMapEnv = "MULTICA_STALE_SESSION_MODEL_TTL_MINUTES"
)

// staleSessionMinutes is how long a Claude issue session may sit idle before it
// stops being resumed. The prompt cache (Sub2API 1 h TTL and sticky binding)
// expires at 1 h, so a later resume re-writes the whole transcript at the
// cache-write price; 55 min leaves headroom for claim latency. An unset or
// invalid value uses the default.
func staleSessionMinutes() time.Duration {
	if n, err := strconv.ParseInt(strings.TrimSpace(os.Getenv(staleSessionMinutesEnv)), 10, 64); err == nil && n > 0 {
		return time.Duration(n) * time.Minute
	}
	return staleSessionMinutesDefault * time.Minute
}

// parseStaleSessionModelTTLMap parses MULTICA_STALE_SESSION_MODEL_TTL_MINUTES,
// a JSON object mapping "<runtime_id>/<provider>/<exact_resolved_model>" to
// integer minutes. Absent or 0 disables a tuple; any negative value, wildcard,
// invalid tuple key, or malformed JSON disables all non-Claude activation and
// emits a diagnostic warning.
func parseStaleSessionModelTTLMap(raw string) map[string]time.Duration {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	var entries map[string]json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &entries); err != nil || entries == nil {
		slog.Warn("daemon claim: invalid stale session model TTL map; disabling non-claude TTLs",
			"env", staleSessionModelTTLMapEnv, "error", err)
		return nil
	}
	out := make(map[string]time.Duration, len(entries))
	for key, rawVal := range entries {
		parts := strings.SplitN(key, "/", 3)
		if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" ||
			strings.Contains(key, "*") ||
			strings.TrimSpace(parts[0]) != parts[0] ||
			strings.TrimSpace(parts[1]) != parts[1] ||
			strings.TrimSpace(parts[2]) != parts[2] {
			slog.Warn("daemon claim: invalid stale session model TTL key; disabling non-claude TTLs",
				"env", staleSessionModelTTLMapEnv, "key", key)
			return nil
		}
		trimmedVal := bytes.TrimSpace(rawVal)
		var minutes int64
		if len(trimmedVal) == 0 || bytes.Equal(trimmedVal, []byte("null")) {
			slog.Warn("daemon claim: invalid stale session model TTL value; disabling non-claude TTLs",
				"env", staleSessionModelTTLMapEnv, "key", key)
			return nil
		}
		if err := json.Unmarshal(trimmedVal, &minutes); err != nil || minutes < 0 {
			slog.Warn("daemon claim: invalid stale session model TTL value; disabling non-claude TTLs",
				"env", staleSessionModelTTLMapEnv, "key", key, "error", err)
			return nil
		}
		if minutes > 0 {
			out[key] = time.Duration(minutes) * time.Minute
		}
	}
	return out
}

func staleSessionModelTTL(runtimeID, provider, resolvedModel string) (time.Duration, bool) {
	if provider == "claude" || runtimeID == "" || provider == "" || resolvedModel == "" {
		return 0, false
	}
	ttl := parseStaleSessionModelTTLMap(os.Getenv(staleSessionModelTTLMapEnv))[runtimeID+"/"+provider+"/"+resolvedModel]
	if ttl <= 0 {
		return 0, false
	}
	return ttl, true
}

// staleSessionForClaim reports whether a prior issue run ended too long ago for
// its prompt cache to still be warm. Claude uses MULTICA_STALE_SESSION_MINUTES
// (ignoring the model map); other providers require an exact positive entry in
// MULTICA_STALE_SESSION_MODEL_TTL_MINUTES for (runtime_id, provider, model).
// endedAt is completed_at, falling back to started_at.
func staleSessionForClaim(runtimeID, provider, resolvedModel string, endedAt, startedAt pgtype.Timestamptz, now time.Time) (claudeStale, modelStale bool) {
	ended := endedAt
	if !ended.Valid {
		ended = startedAt
	}
	if !ended.Valid {
		return false, false
	}
	idle := now.Sub(ended.Time)
	if provider == "claude" {
		return idle >= staleSessionMinutes(), false
	}
	ttl, ok := staleSessionModelTTL(runtimeID, provider, resolvedModel)
	if !ok {
		return false, false
	}
	return false, idle >= ttl
}
