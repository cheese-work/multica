package daemon

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/broker"
)

// CHE-13227: the pins the server holds reach the broker with the exception,
// and the broker's record call posts them once, with the task's daemon token.
func TestBrokerExceptionsCarryRecordedPins(t *testing.T) {
	sha := "0123456789abcdef0123456789abcdef01234567"
	oid := "89abcdef0123456789abcdef0123456789abcdef"
	exp := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"exceptions":[{"id":"g1","repo_id":"42","branch":"b","head_sha":"` + sha + `","paths":[".github/**"],` +
			`"pins":{".github/a.py":{"mode":"100644","oid":"` + oid + `"},".github/old.yml":{"deleted":true}},"expires_at":"` + exp + `"}]}`))
	}))
	defer srv.Close()
	c := NewClient(srv.URL)
	got, err := c.BrokerExceptions("t1")(context.Background())
	if err != nil || len(got) != 1 {
		t.Fatalf("read = %+v, %v", got, err)
	}
	want := map[string]broker.PathPin{".github/a.py": {Mode: "100644", OID: oid}, ".github/old.yml": {Deleted: true}}
	if len(got[0].Pins) != 2 || got[0].Pins[".github/a.py"] != want[".github/a.py"] || got[0].Pins[".github/old.yml"] != want[".github/old.yml"] {
		t.Fatalf("pins = %+v, want %+v", got[0].Pins, want)
	}
}

func TestServerTokenSourceRecordsPinsOnTheTaskRoute(t *testing.T) {
	var path, auth string
	var body map[string]json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, auth = r.URL.Path, r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		_, _ = w.Write([]byte(`{"recorded":true}`))
	}))
	defer srv.Close()
	s := &serverTokenSource{client: NewClient(srv.URL), daemonToken: "task-tok", taskID: "t1"}
	err := s.RecordPins(context.Background(), "g1", "abc", map[string]broker.PathPin{"a/b": {Deleted: true}})
	if err != nil {
		t.Fatal(err)
	}
	if path != "/api/daemon/tasks/t1/protected-path-exceptions/g1/pins" || auth != "Bearer task-tok" {
		t.Fatalf("posted to %q with %q", path, auth)
	}
	if !strings.Contains(string(body["head_sha"]), "abc") || !strings.Contains(string(body["entries"]), `"a/b":{"deleted":true}`) {
		t.Fatalf("body = %s", body)
	}
	s.daemonToken = ""
	if err := s.RecordPins(context.Background(), "g1", "abc", nil); err == nil {
		t.Fatal("recorded pins without a daemon token")
	}
}
