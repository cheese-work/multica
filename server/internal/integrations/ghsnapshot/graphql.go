package ghsnapshot

// GraphQL quota coverage and broker-token admission (CHE-12276).
//
// GitHub meters GraphQL in its own bucket, so its X-RateLimit-* headers must
// never overwrite the REST core reading. This file tracks that bucket per
// installation, meters GraphQL calls by caller class, sheds non-essential
// reads below the same write-headroom floor the REST reads use, and gates the
// installation tokens the push broker and the gh read shim hand to agents.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	// brokerReadingMaxAge is how old an observed quota may be before issuing a
	// read token re-reads GET /rate_limit, which costs no quota.
	brokerReadingMaxAge = 30 * time.Second

	// BrokerReadClass and BrokerWriteClass name the caller classes of the
	// installation tokens issued to agent runs. A token's reads go straight
	// from the run to GitHub, so these count issuances, not requests.
	BrokerReadClass  = "broker read-token"
	BrokerWriteClass = "broker write-token"

	graphqlClassPrefix = "graphql "
)

// GraphQL posts one query or mutation for an installation and decodes the
// "data" member into out. class names the caller in the usage table. A
// non-essential read is refused locally below the write-headroom floor; a
// mutation is a write and is never shed.
func (client *Client) GraphQL(ctx context.Context, installationID int64, class, query string, variables, out any) error {
	if !client.Enabled() {
		return errors.New("github: graphql API is not configured")
	}
	stats := client.quota.counter(graphqlClassPrefix + class)
	if !isEssential(ctx) && !isMutation(query) {
		if wait, shed := client.shouldShedBucket(client.graphqlHeadroomFor(installationID)); shed {
			stats.shed.Add(1)
			return &RateLimitError{RetryAfter: wait, Shed: true}
		}
	}
	token, err := client.installationToken(ctx, installationID)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(map[string]any{"query": query, "variables": variables})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(client.apiBase, "/")+"/graphql", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client.httpClient.Do(req)
	if err != nil {
		return errors.New("github graphql: request failed")
	}
	defer resp.Body.Close()
	stats.network.Add(1)
	const limit = 1 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(body) > limit {
		return errors.New("github graphql: response unavailable")
	}
	var result struct {
		Data   json.RawMessage `json:"data"`
		Errors []graphqlError  `json:"errors"`
	}
	_ = json.Unmarshal(body, &result)
	if isRateLimited(resp, body) || graphqlRateLimited(result.Errors) {
		rl := rateLimitFromResponse(resp, client.now())
		rl.Primary = rl.Primary || graphqlRateLimited(result.Errors)
		if rl.Primary {
			client.recordGraphQLRate(installationID, 0, headerInt(resp.Header, "X-RateLimit-Limit"), client.now().Add(rl.RetryAfter))
		}
		return rl
	}
	client.recordGraphQLHeaders(installationID, resp.Header)
	if resp.StatusCode != http.StatusOK {
		return &StatusError{Status: resp.StatusCode}
	}
	if len(result.Errors) != 0 {
		return errors.New("github graphql: query returned errors")
	}
	if out == nil {
		return nil
	}
	if len(result.Data) == 0 || json.Unmarshal(result.Data, out) != nil {
		return errors.New("github graphql: malformed response")
	}
	return nil
}

func isMutation(query string) bool {
	return strings.HasPrefix(strings.TrimSpace(query), "mutation")
}

type graphqlError struct {
	Type string `json:"type"`
}

func graphqlRateLimited(errs []graphqlError) bool {
	for _, e := range errs {
		if e.Type == "RATE_LIMITED" {
			return true
		}
	}
	return false
}

func (client *Client) graphqlHeadroomFor(installationID int64) (rateHeadroom, bool) {
	client.mu.Lock()
	defer client.mu.Unlock()
	h, ok := client.graphqlHeadroom[installationID]
	return h, ok
}

func (client *Client) coreHeadroomFor(installationID int64) (rateHeadroom, bool) {
	client.mu.Lock()
	defer client.mu.Unlock()
	h, ok := client.rateHeadroom[installationID]
	return h, ok
}

func (client *Client) recordGraphQLHeaders(installationID int64, header http.Header) {
	rem, err := strconv.Atoi(strings.TrimSpace(header.Get("X-RateLimit-Remaining")))
	if err != nil {
		return
	}
	reset, err := strconv.ParseInt(strings.TrimSpace(header.Get("X-RateLimit-Reset")), 10, 64)
	if err != nil {
		return
	}
	client.recordGraphQLRate(installationID, rem, headerInt(header, "X-RateLimit-Limit"), time.Unix(reset, 0))
}

// recordGraphQLRate stores the last GraphQL quota. A zero limit keeps the
// limit already known for the installation.
func (client *Client) recordGraphQLRate(installationID int64, remaining, limit int, reset time.Time) {
	client.mu.Lock()
	defer client.mu.Unlock()
	if client.graphqlHeadroom == nil {
		client.graphqlHeadroom = map[int64]rateHeadroom{}
	}
	if limit <= 0 {
		limit = client.graphqlHeadroom[installationID].limit
	}
	client.graphqlHeadroom[installationID] = rateHeadroom{remaining: remaining, limit: limit, reset: reset, observed: client.now()}
}

// refreshRates reads GET /rate_limit (free) and records both buckets.
func (client *Client) refreshRates(ctx context.Context, installationID int64) (core, graphql rateResource, err error) {
	data, err := client.restGet(ctx, installationID, "/rate_limit")
	if err != nil {
		return core, graphql, err
	}
	var body struct {
		Resources struct {
			Core    *rateResource `json:"core"`
			GraphQL *rateResource `json:"graphql"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(data, &body); err != nil || body.Resources.Core == nil || body.Resources.Core.Reset <= 0 {
		return core, graphql, errors.New("github rate_limit: no core bucket in response")
	}
	core = *body.Resources.Core
	client.recordRate(installationID, core.Remaining, core.Limit, time.Unix(core.Reset, 0))
	if g := body.Resources.GraphQL; g != nil && g.Reset > 0 {
		graphql = *g
		client.recordGraphQLRate(installationID, g.Remaining, g.Limit, time.Unix(g.Reset, 0))
	}
	return core, graphql, nil
}

type rateResource struct {
	Limit     int   `json:"limit"`
	Remaining int   `json:"remaining"`
	Reset     int64 `json:"reset"`
}

// BrokerTokenKind is what an installation token issued to an agent run is for.
type BrokerTokenKind int

const (
	// BrokerTokenRead is a read-only token for the gh read shim or the read
	// proxy. It is the only kind that is shed.
	BrokerTokenRead BrokerTokenKind = iota
	// BrokerTokenWrite can push or edit pull requests. It is never shed.
	BrokerTokenWrite
	// BrokerTokenIdentity is the metadata-only token the broker mints and
	// revokes at once to learn the App's commit identity. Without it the run's
	// broker closes and the run loses its pushes, so it is never shed.
	BrokerTokenIdentity
)

// BrokerIdentityClass is the caller class of identity probes.
const BrokerIdentityClass = "broker identity-token"

// AdmitBrokerToken decides whether the server may issue an installation token
// to an agent run. Write and identity tokens are counted and never refused.
// A read token (the gh read shim, the read proxy) is refused with a Shed
// *RateLimitError while either the core or the GraphQL bucket is below the
// write-headroom floor, so the last quota stays with writes. The reading is
// refreshed from GET /rate_limit when older than 30 seconds, since the runs'
// own calls never pass through this server. A token already issued keeps
// working until it expires or its run ends.
func (client *Client) AdmitBrokerToken(ctx context.Context, installationID int64, kind BrokerTokenKind) error {
	if !client.Enabled() {
		return nil
	}
	switch kind {
	case BrokerTokenWrite:
		client.quota.counter(BrokerWriteClass).network.Add(1)
		return nil
	case BrokerTokenIdentity:
		client.quota.counter(BrokerIdentityClass).network.Add(1)
		return nil
	}
	stats := client.quota.counter(BrokerReadClass)
	client.refreshIfStale(ctx, installationID)
	core, coreOK := client.coreHeadroomFor(installationID)
	gql, gqlOK := client.graphqlHeadroomFor(installationID)
	wait, shedCore := client.shouldShedBucket(core, coreOK)
	gwait, shedGraphQL := client.shouldShedBucket(gql, gqlOK)
	if shedCore || shedGraphQL {
		stats.shed.Add(1)
		return &RateLimitError{RetryAfter: max(wait, gwait), Shed: true}
	}
	stats.network.Add(1)
	return nil
}

// refreshIfStale probes /rate_limit when either bucket's reading is old. All
// concurrent callers of an installation wait on one probe, so none admits on a
// reading the probe is about to replace. A probe that fails is not repeated
// within the reading age, so a GitHub outage cannot become a stampede.
func (client *Client) refreshIfStale(ctx context.Context, installationID int64) {
	fresh := func() bool {
		now := client.now()
		core, coreOK := client.coreHeadroomFor(installationID)
		gql, gqlOK := client.graphqlHeadroomFor(installationID)
		return coreOK && gqlOK && now.Sub(core.observed) <= brokerReadingMaxAge && now.Sub(gql.observed) <= brokerReadingMaxAge
	}
	if fresh() {
		return
	}
	_, _, _ = client.quota.sf.Do("probe|"+strconv.FormatInt(installationID, 10), func() (any, error) {
		if fresh() {
			return nil, nil
		}
		client.mu.Lock()
		if client.lastProbe == nil {
			client.lastProbe = map[int64]time.Time{}
		}
		recent := client.now().Sub(client.lastProbe[installationID]) <= brokerReadingMaxAge
		client.mu.Unlock()
		if recent {
			return nil, nil
		}
		_, _, err := client.refreshRates(ctx, installationID)
		client.mu.Lock()
		client.lastProbe[installationID] = client.now()
		client.mu.Unlock()
		return nil, err
	})
}
