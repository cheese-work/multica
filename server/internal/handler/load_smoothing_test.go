package handler

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestListLoadSmoothingRollups(t *testing.T) {
	suffix := uuid.NewString()[:8]
	ws1 := dbfx.Workspace(t, "LS Rollup WS1 "+suffix, "ls-rollup-ws1-"+suffix)
	ws2 := dbfx.Workspace(t, "LS Rollup WS2 "+suffix, "ls-rollup-ws2-"+suffix)
	dbfx.Cleanup(t, `DELETE FROM load_smoothing_hourly_rollup WHERE workspace_id IN ($1, $2)`, ws1, ws2)
	dbfx.Member(t, ws1, testUserID, "owner")
	dbfx.Member(t, ws2, testUserID, "owner")

	nowHour := time.Now().UTC().Truncate(time.Hour)
	prevHour := nowHour.Add(-2 * time.Hour)
	staleHour := nowHour.Add(-72 * time.Hour)

	ctx := context.Background()
	seed := func(wsID string, hour time.Time, lab string, total, nonCache, maxTotal, maxNonCache, wouldDefer, protected int64) {
		t.Helper()
		if err := testHandler.Queries.UpsertLoadSmoothingUsageRollup(ctx, db.UpsertLoadSmoothingUsageRollupParams{
			WorkspaceID:            parseUUID(wsID),
			HourUtc:                pgtype.Timestamptz{Time: hour, Valid: true},
			Lab:                    lab,
			TotalTokens:            total,
			NonCacheTokens:         nonCache,
			MaxTrailing60mTotal:    maxTotal,
			MaxTrailing60mNonCache: maxNonCache,
		}); err != nil {
			t.Fatalf("seed usage rollup: %v", err)
		}
		if wouldDefer > 0 || protected > 0 {
			if err := testHandler.Queries.UpsertLoadSmoothingDecisionRollup(ctx, db.UpsertLoadSmoothingDecisionRollupParams{
				WorkspaceID:            parseUUID(wsID),
				HourUtc:                pgtype.Timestamptz{Time: hour, Valid: true},
				Lab:                    lab,
				MaxTrailing60mTotal:    maxTotal,
				MaxTrailing60mNonCache: maxNonCache,
				WouldDefer:             wouldDefer,
				ProtectedBypass:        protected,
			}); err != nil {
				t.Fatalf("seed decision rollup: %v", err)
			}
		}
	}

	seed(ws1, nowHour, "google", 270_000_000, 19_000_000, 270_000_000, 19_000_000, 3, 1)
	seed(ws1, nowHour, "anthropic", 30_000_000, 1_500_000, 30_000_000, 1_500_000, 0, 2)
	seed(ws1, prevHour, "openai", 100_000_000, 6_000_000, 100_000_000, 6_000_000, 0, 0)
	seed(ws1, staleHour, "google", 10_000_000, 500_000, 10_000_000, 500_000, 0, 0)
	seed(ws2, nowHour, "google", 999_000_000, 50_000_000, 999_000_000, 50_000_000, 9, 0)

	wrapped := middleware.RequireWorkspaceMemberFromURL(testHandler.Queries, "id")(http.HandlerFunc(testHandler.ListLoadSmoothingRollups))

	var body struct {
		Hours   int                           `json:"hours"`
		Rollups []loadSmoothingRollupResponse `json:"rollups"`
	}
	req := withURLParam(asUser(newRequest(http.MethodGet, "/api/workspaces/"+ws1+"/load-smoothing/rollups?hours=48", nil), testUserID), "id", ws1)
	testutil.Call(t, wrapped.ServeHTTP, req).Want(http.StatusOK).JSON(&body)

	if body.Hours != 48 {
		t.Fatalf("hours = %d, want 48", body.Hours)
	}
	if len(body.Rollups) != 3 {
		t.Fatalf("len(rollups) = %d, want 3 (exact workspace + 48h window): %+v", len(body.Rollups), body.Rollups)
	}
	// Ordered by hour_utc DESC, lab ASC: (nowHour, anthropic), (nowHour, google), (prevHour, openai).
	if body.Rollups[0].Lab != "anthropic" || body.Rollups[1].Lab != "google" || body.Rollups[2].Lab != "openai" {
		t.Fatalf("unexpected ordering: %+v", body.Rollups)
	}
	if body.Rollups[1].WouldDefer != 3 || body.Rollups[1].ProtectedBypass != 1 || body.Rollups[1].WorkspaceID != ws1 {
		t.Fatalf("unexpected google row: %+v", body.Rollups[1])
	}

	// Agent task-token scoped to ws1 is admitted; task-token scoped to ws2 is forbidden from reading ws1.
	agentReq := withURLParam(asUser(newRequest(http.MethodGet, "/api/workspaces/"+ws1+"/load-smoothing/rollups", nil), testUserID), "id", ws1)
	agentReq.Header.Set("X-Actor-Source", "task_token")
	agentReq.Header.Set("X-Workspace-ID", ws1)
	testutil.Call(t, wrapped.ServeHTTP, agentReq).Want(http.StatusOK)

	crossWSReq := withURLParam(asUser(newRequest(http.MethodGet, "/api/workspaces/"+ws1+"/load-smoothing/rollups", nil), testUserID), "id", ws1)
	crossWSReq.Header.Set("X-Actor-Source", "task_token")
	crossWSReq.Header.Set("X-Workspace-ID", ws2)
	testutil.Call(t, wrapped.ServeHTTP, crossWSReq).Want(http.StatusForbidden)

	// Invalid hours rejected.
	badReq := withURLParam(asUser(newRequest(http.MethodGet, "/api/workspaces/"+ws1+"/load-smoothing/rollups?hours=0", nil), testUserID), "id", ws1)
	testutil.Call(t, wrapped.ServeHTTP, badReq).Want(http.StatusBadRequest)
}
