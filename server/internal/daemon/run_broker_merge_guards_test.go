package daemon

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/multica-ai/multica/server/internal/daemon/broker"
)

const guardsTestHead = "0123456789abcdef0123456789abcdef01234567"

// The merge guard reads the server's record for this task, with the daemon's
// token, and fails when the server does.
func TestBrokerPRAuthorsReadsTheServerRecordForTheTask(t *testing.T) {
	var path, query string
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, query = r.URL.Path, r.URL.RawQuery
		if r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, "no token", http.StatusUnauthorized)
			return
		}
		if status != http.StatusOK {
			http.Error(w, "refused", status)
			return
		}
		_, _ = w.Write([]byte(`{"merger_agent_id":"agent-m","author_agent_ids":["agent-a","agent-b"],"author_source":"work_step_runs"}`))
	}))
	defer srv.Close()
	c := NewClient(srv.URL)
	c.SetToken("tok")

	got, err := c.BrokerPRAuthors("task-1")(context.Background(), "o/r", 7, guardsTestHead)
	want := broker.PRAuthors{MergerAgentID: "agent-m", AuthorAgentIDs: []string{"agent-a", "agent-b"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got (%+v, %v), want %+v", got, err, want)
	}
	if path != "/api/daemon/tasks/task-1/pr-authors" || !strings.Contains(query, "repo=o%2Fr") || !strings.Contains(query, "pr=7") || !strings.Contains(query, "head="+guardsTestHead) {
		t.Fatalf("asked %s?%s", path, query)
	}
	status = http.StatusConflict
	if _, err := c.BrokerPRAuthors("task-1")(context.Background(), "o/r", 7, guardsTestHead); err == nil {
		t.Fatal("a server refusal was read as an answer")
	}
}

func TestRepoAllowedBySettings(t *testing.T) {
	const policy = `{"guard_policy":{"version":1,"repository_allowlist":{"acme":["widget"]}}}`
	cases := []struct {
		name, settings, repo string
		ok                   bool
	}{
		{"no settings sent", "", "acme/other", false},
		{"settings with no policy", `{}`, "acme/other", true},
		{"no policy", `{"x":1}`, "acme/other", true},
		{"allowed", policy, "acme/widget", true},
		{"case-insensitive", policy, "ACME/Widget", true},
		{"excluded by policy", policy, "acme/other", false},
		{"owner not listed", policy, "free/other", true},
		{"unreadable settings", `{`, "acme/widget", false},
		{"invalid policy", `{"guard_policy":{"version":99}}`, "acme/widget", false},
	}
	for _, c := range cases {
		if err := repoAllowedBySettings([]byte(c.settings), c.repo); (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok=%v", c.name, err, c.ok)
		}
	}
}

// The allowlist is read from the server on every merge: a policy change between
// two merges applies to the second, and a failed read refuses.
func TestBrokerRepoAllowedReadsTheServerLive(t *testing.T) {
	var settings atomic.Value
	settings.Store(`{"rule_mode":"off"}`)
	var status atomic.Int32
	status.Store(http.StatusOK)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/daemon/workspaces/ws-1/repos" || r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if s := int(status.Load()); s != http.StatusOK {
			http.Error(w, "boom", s)
			return
		}
		_, _ = w.Write([]byte(`{"workspace_id":"ws-1","repos":[],"settings":` + settings.Load().(string) + `}`))
	}))
	defer srv.Close()
	c := NewClient(srv.URL)
	c.SetToken("tok")
	allowed := c.BrokerRepoAllowed("ws-1")

	if err := allowed(context.Background(), "acme/other"); err != nil {
		t.Fatalf("no policy: %v", err)
	}
	settings.Store(`{"guard_policy":{"version":1,"repository_allowlist":{"acme":["widget"]}}}`)
	if err := allowed(context.Background(), "acme/other"); err == nil {
		t.Fatal("a policy added after the first call was not applied")
	}
	if err := allowed(context.Background(), "acme/widget"); err != nil {
		t.Fatalf("listed repo refused: %v", err)
	}
	status.Store(http.StatusInternalServerError)
	if err := allowed(context.Background(), "acme/widget"); err == nil {
		t.Fatal("a failed settings read allowed the repository")
	}
}
