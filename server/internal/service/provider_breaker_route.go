package service

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"strings"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Route-scoped breaker keys (CHE-12422).
//
// A workspace can reach one provider through several routes: separate relay
// groups, base URLs or gateways. One broken route must not hold agents on a
// healthy one, so an agent may name its route and the breaker key becomes
// "<provider>@<route>". An agent without a route keeps the plain provider key,
// so existing breaker rows and holds stay valid.
//
// The route is read from agent.runtime_config.provider_route, a plaintext
// column. custom_env stays sealed and is never read here, so a credential can
// not leak into a breaker key. The value is a free label or a base URL;
// NormalizeBreakerRoute strips scheme, credentials, query and fragment.
const (
	breakerRouteSeparator = "@"
	// providerRouteConfigKey is the agent.runtime_config key that names the route.
	providerRouteConfigKey = "provider_route"
	maxBreakerRouteLen     = 96
)

// NormalizeBreakerRoute turns a route label or base URL into a stable key
// suffix limited to [a-z0-9._:~-]. A path boundary becomes "~", so "g/7" and
// "g-7" stay distinct routes. A value over maxBreakerRouteLen is cut and ends
// in a short hash of the full value, so two long routes with the same prefix
// stay distinct. It returns "" when nothing usable remains.
func NormalizeBreakerRoute(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}
	if strings.Contains(s, "://") {
		if u, err := url.Parse(s); err == nil && u.Host != "" {
			s = u.Host + u.Path // drops scheme, userinfo, query and fragment
		} else {
			s = s[strings.Index(s, "://")+3:]
		}
	}
	// A bare "user:secret@host" must not carry the credential into the key.
	if i := strings.LastIndex(s, breakerRouteSeparator); i >= 0 {
		s = s[i+1:]
	}
	var b strings.Builder
	pendingDash, pendingSlash := false, false
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == ':', r == '_':
			if b.Len() > 0 {
				if pendingSlash {
					b.WriteByte('~')
				} else if pendingDash {
					b.WriteByte('-')
				}
			}
			pendingDash, pendingSlash = false, false
			b.WriteRune(r)
		case r == '/':
			pendingSlash = b.Len() > 0
		default: // '-' and any other character
			pendingDash = b.Len() > 0
		}
	}
	out := b.String()
	if len(out) > maxBreakerRouteLen {
		sum := sha256.Sum256([]byte(out))
		const hashLen = 8
		out = strings.TrimRight(out[:maxBreakerRouteLen-hashLen-1], "-.:~") + "-" + hex.EncodeToString(sum[:])[:hashLen]
	}
	return out
}

// providerRouteFromRuntimeConfig returns the normalized route of an agent, or
// "" when it has none. A malformed config never fails the breaker: it falls
// back to the unscoped provider key.
func providerRouteFromRuntimeConfig(runtimeConfig []byte) string {
	if len(runtimeConfig) == 0 {
		return ""
	}
	var cfg map[string]json.RawMessage
	if err := json.Unmarshal(runtimeConfig, &cfg); err != nil {
		return ""
	}
	var route string
	if err := json.Unmarshal(cfg[providerRouteConfigKey], &route); err != nil {
		return ""
	}
	return NormalizeBreakerRoute(route)
}

// ResolveAgentBreakerKey returns the circuit-breaker key for an agent's model
// and runtime_config: ResolveBreakerProvider's key plus "@<route>" when the
// agent names a route. Unknown models still return ok=false.
func ResolveAgentBreakerKey(model string, runtimeConfig []byte) (key string, ok bool) {
	key, ok = ResolveBreakerProvider(model)
	if !ok {
		return "", false
	}
	if route := providerRouteFromRuntimeConfig(runtimeConfig); route != "" {
		key += breakerRouteSeparator + route
	}
	return key, true
}

// agentBreakerKey is ResolveAgentBreakerKey for a loaded agent.
func agentBreakerKey(agent db.Agent) (string, bool) {
	return ResolveAgentBreakerKey(agent.Model.String, agent.RuntimeConfig)
}

// AgentBreakerKey is the exported form for handlers that list breakers.
func AgentBreakerKey(agent db.Agent) (string, bool) { return agentBreakerKey(agent) }

// SplitBreakerKey splits a breaker key into its provider and route parts. The
// route is "" for an unscoped key.
func SplitBreakerKey(key string) (provider, route string) {
	provider, route, _ = strings.Cut(key, breakerRouteSeparator)
	return provider, route
}
