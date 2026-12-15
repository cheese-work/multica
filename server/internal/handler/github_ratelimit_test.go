package handler

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/integrations/ghsnapshot"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestBuildGitHubRateLimitResponse(t *testing.T) {
	reset := time.Unix(1_800_000_000, 0).UTC()
	installs := []db.GithubInstallation{
		{InstallationID: 162072622, AccountLogin: "cheese-work"},
		{InstallationID: 5, AccountLogin: "idle-org"},
	}
	status := ghsnapshot.QuotaStatus{
		Installations: []ghsnapshot.RateStatus{
			{InstallationID: 162072622, Remaining: 300, Limit: 5600, ResetAt: reset, Floor: 560, Throttled: true,
				GraphQL: &ghsnapshot.BucketStatus{Remaining: 90, Limit: 5000, ResetAt: reset, Floor: 500, Throttled: true}},
			{InstallationID: 999, Remaining: 1, Limit: 5600, ResetAt: reset}, // another workspace's
		},
		Callers: []ghsnapshot.CallerStat{{Class: "pulls", Network: 10, NotModified: 90}},
	}

	member := buildGitHubRateLimitResponse(true, false, installs, status)
	if len(member.Installations) != 2 {
		t.Fatalf("installations = %d, want only this workspace's 2", len(member.Installations))
	}
	got := member.Installations[0]
	if !got.Observed || got.Remaining != 300 || got.Limit != 5600 || !got.Throttled || got.Floor != 560 {
		t.Fatalf("observed install = %+v", got)
	}
	if g := got.GraphQL; g == nil || g.Remaining != 90 || g.Limit != 5000 || g.Floor != 500 || !g.Throttled {
		t.Fatalf("graphql bucket = %+v, want 90/5000 throttled", g)
	}
	if got.InstallationID != nil {
		t.Fatal("a non-manager must not see the numeric installation id")
	}
	if idle := member.Installations[1]; idle.Observed || idle.ResetAt != nil || idle.GraphQL != nil {
		t.Fatalf("unobserved install = %+v, want observed=false and no reset", idle)
	}
	if admin := buildGitHubRateLimitResponse(true, true, installs, status); admin.Installations[0].InstallationID == nil || *admin.Installations[0].InstallationID != 162072622 {
		t.Fatal("a manager sees the installation id")
	}

	empty, _ := json.Marshal(buildGitHubRateLimitResponse(false, false, nil, ghsnapshot.QuotaStatus{}))
	if !strings.Contains(string(empty), `"installations":[]`) || !strings.Contains(string(empty), `"callers":[]`) {
		t.Fatalf("unconfigured JSON = %s, want empty arrays not null", empty)
	}
}
