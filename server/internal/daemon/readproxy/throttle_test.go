package readproxy

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/broker"
)

// A read token refused for quota must reach the caller as 429 with the
// server's Retry-After, on both the object route and the external routes,
// and no request may go to GitHub.
func TestThrottledReadTokenAnswers429WithRetryAfter(t *testing.T) {
	gh := newFakeGitHub(t, node("IssueComment", "body", "null", "null"))
	dir, err := os.MkdirTemp("", "rp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "read.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	p := &Proxy{IssueID: "i", TaskID: "t", GraphQLURL: gh.srv.URL, RESTURL: gh.srv.URL,
		Token: func(context.Context) (string, error) {
			return "", &broker.ThrottledError{RetryAfter: 75 * time.Second, Message: "quota below floor"}
		},
		Admit: &fakeAdmit{ok: true}, LookupTimeout: 200 * time.Millisecond}
	go p.Serve(ln)

	c := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}}}
	for _, path := range []string{"/v1/object?id=IC_node1", "/v1/pr?id=PR_node1&field=body"} {
		resp, err := c.Get("http://proxy" + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") != "75" {
			t.Fatalf("%s: status=%d Retry-After=%q, want 429 and 75", path, resp.StatusCode, resp.Header.Get("Retry-After"))
		}
	}
	if n := gh.requests.Load(); n != 0 {
		t.Fatalf("GitHub saw %d requests for a throttled token, want 0", n)
	}
}
