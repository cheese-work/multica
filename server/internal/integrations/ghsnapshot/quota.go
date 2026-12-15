package ghsnapshot

// GitHub App quota protection (CHE-12230). One App installation shares a
// 5,600 requests/hour core budget between this server and every agent's
// push, PR create and PR edit. This file holds the three guards that keep
// server-side reads from exhausting it:
//
//   - a conditional-request cache: a repeated GET sends If-None-Match and a
//     304 answer costs no quota;
//   - single-flight: concurrent identical GETs share one request;
//   - a write-headroom floor: below the floor, an unconditional background
//     read is refused locally (a primary RateLimitError, so every existing
//     caller already defers it) and the last quota is left to writes.
//
// Every request is metered by caller class so the burn is visible through
// QuotaStatus.

import (
	"context"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"
)

const (
	// minHeadroomFloor is the least quota left for writes when the limit is small.
	minHeadroomFloor = 500
	// headroomFloorFraction is the share of the hourly limit kept for writes.
	headroomFloorFraction = 10 // percent
	// sweepFloorFactor: background sweeps yield at this multiple of the floor,
	// before any read has to be shed.
	sweepFloorFactor = 2

	// maxStaleBelowFloor bounds how old a cached body may be when it is served
	// without a request because quota is below the floor.
	maxStaleBelowFloor = 2 * time.Minute

	etagCacheMaxEntries = 1024
	etagCacheMaxBytes   = 64 << 20
	maxCallerClasses    = 64
	otherClass          = "other"
)

// HeadroomFloorEnv overrides the write-headroom floor (requests).
const HeadroomFloorEnv = "GITHUB_API_HEADROOM_FLOOR"

type essentialKey struct{}

// WithEssential marks a read that must not be shed below the headroom floor,
// such as a targeted priority refresh.
func WithEssential(ctx context.Context) context.Context {
	return context.WithValue(ctx, essentialKey{}, true)
}

func isEssential(ctx context.Context) bool {
	v, _ := ctx.Value(essentialKey{}).(bool)
	return v
}

// floorFromEnv reads HeadroomFloorEnv; zero means "derive from the limit".
func floorFromEnv() int {
	n, err := strconv.Atoi(strings.TrimSpace(os.Getenv(HeadroomFloorEnv)))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// RateStatus is the last quota one installation reported.
type RateStatus struct {
	InstallationID int64     `json:"installation_id"`
	Remaining      int       `json:"remaining"`
	Limit          int       `json:"limit"`
	ResetAt        time.Time `json:"reset_at"`
	ObservedAt     time.Time `json:"observed_at"`
	// Floor is the write-headroom floor; Throttled is true while Remaining is
	// below it and the window has not reset.
	Floor     int  `json:"floor"`
	Throttled bool `json:"throttled"`
	// GraphQL is the separate GraphQL bucket; nil until a GraphQL call or a
	// rate-limit read has observed it.
	GraphQL *BucketStatus `json:"graphql,omitempty"`
}

// BucketStatus is one observed GraphQL quota window.
type BucketStatus struct {
	Remaining int       `json:"remaining"`
	Limit     int       `json:"limit"`
	ResetAt   time.Time `json:"reset_at"`
	Floor     int       `json:"floor"`
	Throttled bool      `json:"throttled"`
}

// CallerStat counts requests of one caller class (the API path family).
type CallerStat struct {
	Class string `json:"class"`
	// Network requests reached GitHub and returned a body (each cost quota).
	Network int64 `json:"network"`
	// NotModified conditional requests answered 304 (no quota).
	NotModified int64 `json:"not_modified"`
	// Deduped callers shared another caller's in-flight request.
	Deduped int64 `json:"deduped"`
	// Shed reads were refused locally below the headroom floor.
	Shed int64 `json:"shed"`
}

// QuotaStatus is the live view served to the CLI and the web UI.
type QuotaStatus struct {
	Installations []RateStatus `json:"installations"`
	Callers       []CallerStat `json:"callers"`
}

type counters struct{ network, notModified, deduped, shed atomic.Int64 }

type etagEntry struct {
	etag   string
	body   []byte
	header http.Header
	used   time.Time
	// validated is when GitHub last confirmed this body (a 200 or a 304).
	validated time.Time
}

type getResult struct {
	body   []byte
	header http.Header
}

// quotaState is usable as a zero value, so a Client built as a struct literal
// (tests) needs no setup.
type quotaState struct {
	mu      sync.Mutex
	callers map[string]*counters
	etags   map[string]*etagEntry
	bytes   int
	sf      singleflight.Group
}

func (q *quotaState) counter(class string) *counters {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.callers == nil {
		q.callers = map[string]*counters{}
	}
	c := q.callers[class]
	if c == nil {
		if len(q.callers) >= maxCallerClasses {
			class = otherClass
			if other := q.callers[class]; other != nil {
				return other
			}
		}
		c = &counters{}
		q.callers[class] = c
	}
	return c
}

func (q *quotaState) cached(key string) (*etagEntry, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	e, ok := q.etags[key]
	if ok {
		e.used = time.Now()
	}
	return e, ok
}

// cachedFresh returns the cached body for key when GitHub confirmed it within
// maxAge of now. The freshness check runs under the cache mutex, the same one
// revalidated holds when a 304 moves the timestamp.
func (q *quotaState) cachedFresh(key string, now time.Time, maxAge time.Duration) ([]byte, http.Header, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	e, ok := q.etags[key]
	if !ok || now.Sub(e.validated) > maxAge {
		return nil, nil, false
	}
	e.used = now
	return e.body, e.header, true
}

// revalidated records that GitHub just confirmed the cached body for key.
func (q *quotaState) revalidated(key string, at time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if e, ok := q.etags[key]; ok {
		e.validated = at
	}
}

func (q *quotaState) store(key string, e *etagEntry) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.etags == nil {
		q.etags = map[string]*etagEntry{}
	}
	if old, ok := q.etags[key]; ok {
		q.bytes -= len(old.body)
	}
	q.etags[key] = e
	q.bytes += len(e.body)
	for len(q.etags) > etagCacheMaxEntries || q.bytes > etagCacheMaxBytes {
		var oldestKey string
		var oldest time.Time
		for k, v := range q.etags {
			if oldestKey == "" || v.used.Before(oldest) {
				oldestKey, oldest = k, v.used
			}
		}
		if oldestKey == key && len(q.etags) == 1 {
			break
		}
		q.bytes -= len(q.etags[oldestKey].body)
		delete(q.etags, oldestKey)
	}
}

// classifyPath names the API family of a request path: the first two
// non-identifier segments after /repos/{owner}/{repo}, without the query.
func classifyPath(path string) string {
	if i := strings.IndexByte(path, '?'); i >= 0 {
		path = path[:i]
	}
	segs := strings.Split(strings.Trim(path, "/"), "/")
	if len(segs) == 0 || segs[0] == "" {
		return otherClass
	}
	if segs[0] != "repos" {
		return segs[0]
	}
	if len(segs) <= 3 {
		return "repo"
	}
	var parts []string
	for _, s := range segs[3:] {
		if isIdentifier(s) {
			continue
		}
		parts = append(parts, s)
		if len(parts) == 2 {
			break
		}
	}
	if len(parts) == 0 {
		return "repo"
	}
	return strings.Join(parts, "/")
}

func isIdentifier(s string) bool {
	if _, err := strconv.ParseInt(s, 10, 64); err == nil {
		return true
	}
	if len(s) == 40 {
		for _, r := range s {
			if !strings.ContainsRune("0123456789abcdef", r) {
				return false
			}
		}
		return true
	}
	return false
}

func metricClass(method, path string) string {
	class := classifyPath(path)
	if method != http.MethodGet {
		return method + " " + class
	}
	return class
}

// HeadroomFloor is the quota kept back for writes on this installation.
func (client *Client) HeadroomFloor(installationID int64) int {
	if client == nil {
		return 0
	}
	client.mu.Lock()
	h := client.rateHeadroom[installationID]
	client.mu.Unlock()
	return client.floorFor(h.limit)
}

func (client *Client) floorFor(limit int) int {
	if client.floorOverride > 0 {
		return client.floorOverride
	}
	return max(minHeadroomFloor, limit*headroomFloorFraction/100)
}

// SweepFloor is the quota under which background sweeps stop enqueueing.
func (client *Client) SweepFloor(installationID int64) int {
	return client.HeadroomFloor(installationID) * sweepFloorFactor
}

// shouldShed reports whether an unconditional, non-essential REST read must
// be refused, and the wait until the window resets.
func (client *Client) shouldShed(installationID int64) (time.Duration, bool) {
	return client.shouldShedBucket(client.coreHeadroomFor(installationID))
}

// shouldShedBucket is shouldShed for one observed bucket (core or GraphQL).
func (client *Client) shouldShedBucket(h rateHeadroom, ok bool) (time.Duration, bool) {
	now := client.now()
	if !ok || !now.Before(h.reset) || h.remaining >= client.floorFor(h.limit) {
		return 0, false
	}
	wait := h.reset.Sub(now)
	if wait > 5*time.Minute {
		wait = 5 * time.Minute
	}
	return max(wait, time.Second), true
}

// QuotaStatus returns the observed quota per installation and the request
// counts per caller class, busiest class first.
func (client *Client) QuotaStatus() QuotaStatus {
	var out QuotaStatus
	if client == nil {
		return out
	}
	now := client.now()
	client.mu.Lock()
	ids := map[int64]bool{}
	for id := range client.rateHeadroom {
		ids[id] = true
	}
	for id := range client.graphqlHeadroom {
		ids[id] = true
	}
	for id := range ids {
		rs := RateStatus{InstallationID: id}
		if h, ok := client.rateHeadroom[id]; ok {
			floor := client.floorFor(h.limit)
			rs.Remaining, rs.Limit, rs.ResetAt, rs.ObservedAt, rs.Floor = h.remaining, h.limit, h.reset, h.observed, floor
			rs.Throttled = now.Before(h.reset) && h.remaining < floor
		}
		if h, ok := client.graphqlHeadroom[id]; ok {
			floor := client.floorFor(h.limit)
			rs.GraphQL = &BucketStatus{
				Remaining: h.remaining, Limit: h.limit, ResetAt: h.reset, Floor: floor,
				Throttled: now.Before(h.reset) && h.remaining < floor,
			}
		}
		out.Installations = append(out.Installations, rs)
	}
	client.mu.Unlock()
	sort.Slice(out.Installations, func(i, j int) bool { return out.Installations[i].InstallationID < out.Installations[j].InstallationID })

	client.quota.mu.Lock()
	for class, c := range client.quota.callers {
		out.Callers = append(out.Callers, CallerStat{
			Class: class, Network: c.network.Load(), NotModified: c.notModified.Load(),
			Deduped: c.deduped.Load(), Shed: c.shed.Load(),
		})
	}
	client.quota.mu.Unlock()
	sort.Slice(out.Callers, func(i, j int) bool {
		a, b := out.Callers[i], out.Callers[j]
		if a.Network != b.Network {
			return a.Network > b.Network
		}
		return a.Class < b.Class
	})
	return out
}
