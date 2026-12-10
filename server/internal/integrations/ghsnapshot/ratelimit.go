package ghsnapshot

import (
	"context"
	"time"
)

// RateLimit reads GET /rate_limit (core bucket) for an installation. GitHub
// documents that this endpoint does not count against the REST rate limit, so
// the CI watcher budget ledger (ghbudget) uses it as its authoritative refresh.
// The GraphQL bucket in the same answer is recorded for shedding.
func (client *Client) RateLimit(ctx context.Context, installationID int64) (int, time.Time, error) {
	core, _, err := client.refreshRates(ctx, installationID)
	if err != nil {
		return 0, time.Time{}, err
	}
	return core.Remaining, time.Unix(core.Reset, 0), nil
}
