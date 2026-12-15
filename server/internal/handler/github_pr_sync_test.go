package handler

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestViewRefreshFor(t *testing.T) {
	text := func(s string) pgtype.Text { return pgtype.Text{String: s, Valid: true} }
	cases := []struct {
		name     string
		state    string
		current  bool
		mergeble pgtype.Text
		want     viewRefresh
	}{
		{"merged with current snapshot", "merged", true, text("MERGEABLE"), viewRefreshSkip},
		{"closed with current snapshot", "closed", true, pgtype.Text{}, viewRefreshSkip},
		{"merged without snapshot", "merged", false, pgtype.Text{}, viewRefreshTTL},
		{"closed on an old head", "closed", false, text("UNKNOWN"), viewRefreshTTL},
		{"open with cleared verdict", "open", true, pgtype.Text{}, viewRefreshPriority},
		{"open with unknown verdict", "open", true, text("UNKNOWN"), viewRefreshPriority},
		{"draft with unknown verdict", "draft", true, text("unknown"), viewRefreshPriority},
		{"open and decided", "open", true, text("CONFLICTING"), viewRefreshTTL},
		{"open and mergeable", "open", true, text("MERGEABLE"), viewRefreshTTL},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := viewRefreshFor(tc.state, tc.current, tc.mergeble); got != tc.want {
				t.Fatalf("viewRefreshFor(%q, %v, %+v) = %v, want %v", tc.state, tc.current, tc.mergeble, got, tc.want)
			}
		})
	}
}

// A merge clears the merge verdict of the open PRs on the base; open issue
// pages must hear about it (CHE-12795), not wait for the refresh to finish.
func TestBaseMergeBroadcastsInvalidatedPullRequests(t *testing.T) {
	const inst = int64(127950001)
	rec := &recEnqueuer{}
	h := stackTriggerHandler(t, inst, rec)

	var mu sync.Mutex
	var payloads []map[string]any
	h.Bus.Subscribe(protocol.EventPullRequestUpdated, func(e events.Event) {
		b, _ := json.Marshal(e.Payload)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		mu.Lock()
		payloads = append(payloads, m)
		mu.Unlock()
	})

	var openID, otherID string
	seed := func(n int, state, base string, mergeable string, into *string) {
		t.Helper()
		if err := testPool.QueryRow(context.Background(),
			`INSERT INTO github_pull_request (workspace_id, installation_id, repo_owner, repo_name, pr_number, title, state, html_url, snapshot_base_ref, api_mergeable, api_merge_state_status, pr_created_at, pr_updated_at)
			 VALUES ($1::uuid,$2,'acme','widgets',$3,'t',$4,'https://x',$5,$6,$6,now(),now()) RETURNING id::text`,
			testWorkspaceID, inst, n, state, base, mergeable).Scan(into); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM github_pull_request WHERE installation_id=$1`, inst)
	})
	seed(141, "open", "main", "MERGEABLE", &openID)
	seed(142, "open", "other", "MERGEABLE", &otherID)

	deliverPR(t, h, stackPRBody("closed", 140, inst, "main", true))

	var mergeable *string
	if err := testPool.QueryRow(context.Background(), `SELECT api_mergeable FROM github_pull_request WHERE id=$1::uuid`, openID).Scan(&mergeable); err != nil {
		t.Fatal(err)
	}
	if mergeable != nil {
		t.Fatalf("api_mergeable = %q, want cleared", *mergeable)
	}
	mu.Lock()
	defer mu.Unlock()
	var sawOpen, sawOther bool
	for _, p := range payloads {
		switch p["pr_id"] {
		case openID:
			sawOpen = true
		case otherID:
			sawOther = true
		}
	}
	if !sawOpen {
		t.Fatalf("no pull_request:updated for the invalidated PR; got %v", payloads)
	}
	if sawOther {
		t.Fatalf("pull_request:updated for a PR on another base; got %v", payloads)
	}
}
