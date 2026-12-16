package daemon

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// The broker's Exceptions read the task's live exceptions from the server on
// every call, so a revoke applies to the next push, and a failed read is an
// error (the broker then covers nothing).
func TestBrokerExceptionsReadsLive(t *testing.T) {
	sha := "0123456789abcdef0123456789abcdef01234567"
	var body atomic.Value
	exp := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	body.Store(`{"exceptions":[{"id":"g1","repo_id":"42","branch":"agent/x/t1","head_sha":"` + sha + `","paths":["AGENTS.md"],"expires_at":"` + exp.Format(time.RFC3339) + `","active":true}]}`)
	var status atomic.Int32
	status.Store(http.StatusOK)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/daemon/tasks/task-9/protected-path-exceptions" || r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if s := int(status.Load()); s != http.StatusOK {
			http.Error(w, "boom", s)
			return
		}
		_, _ = w.Write([]byte(body.Load().(string)))
	}))
	defer srv.Close()

	c := NewClient(srv.URL)
	c.SetToken("tok")
	read := c.BrokerExceptions("task-9")

	got, err := read(context.Background())
	if err != nil || len(got) != 1 {
		t.Fatalf("first read = %+v, %v", got, err)
	}
	e := got[0]
	if e.ID != "g1" || e.Repo != "42" || e.Ref != "refs/heads/agent/x/t1" || e.SHA != sha || len(e.Paths) != 1 || e.Paths[0] != "AGENTS.md" || !e.ExpiresAt.Equal(exp) {
		t.Fatalf("exception = %+v", e)
	}
	body.Store(`{"exceptions":[]}`) // revoked
	if got, err = read(context.Background()); err != nil || len(got) != 0 {
		t.Fatalf("read after revoke = %+v, %v; want none", got, err)
	}
	body.Store(`{"exceptions":[{"id":"bad","branch":"a","head_sha":"` + sha + `","paths":["x"],"expires_at":"not a time"}]}`)
	if got, err = read(context.Background()); err != nil || len(got) != 0 {
		t.Fatalf("exception with a bad end time = %+v, %v; want it dropped", got, err)
	}
	body.Store(`{"exceptions":[{"id":"norepo","branch":"a","head_sha":"` + sha + `","paths":["x"],"expires_at":"` + exp.Format(time.RFC3339) + `"}]}`)
	if got, err = read(context.Background()); err != nil || len(got) != 0 {
		t.Fatalf("exception with no repository = %+v, %v; want it dropped", got, err)
	}
	status.Store(http.StatusInternalServerError)
	if got, err = read(context.Background()); err == nil {
		t.Fatalf("failed lookup returned %+v, want an error", got)
	}
}
