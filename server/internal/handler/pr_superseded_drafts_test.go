package handler

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func supersedeCand(id byte, state string, createdHoursAgo int) supersedeCandidate {
	return supersedeCandidate{
		ID: pgtype.UUID{Bytes: [16]byte{id}, Valid: true}, State: state, LinkKind: "closing", Branch: "agent/e/che-1-abc",
		CreatedAt: time.Now().Add(-time.Duration(createdHoursAgo) * time.Hour),
		RepoOwner: "acme", RepoName: "widget", Number: int32(id),
	}
}

func TestSupersededDrafts(t *testing.T) {
	older := supersedeCand(1, "draft", 10)
	newer := supersedeCand(2, "draft", 1)
	open := supersedeCand(3, "open", 5)

	ids := func(cs []supersedeCandidate) []int32 {
		var out []int32
		for _, c := range cs {
			out = append(out, c.Number)
		}
		return out
	}
	t.Run("a newer PR supersedes an older draft", func(t *testing.T) {
		got := supersededDrafts(newer, []supersedeCandidate{older, newer})
		if fmt.Sprint(ids(got)) != "[1]" {
			t.Fatalf("got %v, want [1]", ids(got))
		}
	})
	t.Run("an older PR does not supersede a newer draft", func(t *testing.T) {
		if got := supersededDrafts(older, []supersedeCandidate{older, newer}); len(got) != 0 {
			t.Fatalf("got %v, want none", ids(got))
		}
	})
	t.Run("a merged PR supersedes every other draft, newer too", func(t *testing.T) {
		merged := supersedeCand(4, "merged", 7)
		got := supersededDrafts(merged, []supersedeCandidate{older, newer, open, merged})
		if fmt.Sprint(ids(got)) != "[1 2]" {
			t.Fatalf("got %v, want [1 2]", ids(got))
		}
	})
	t.Run("a closed winner supersedes nothing", func(t *testing.T) {
		closed := supersedeCand(5, "closed", 0)
		if got := supersededDrafts(closed, []supersedeCandidate{older}); len(got) != 0 {
			t.Fatalf("got %v, want none", ids(got))
		}
	})
	t.Run("an open sibling is never closed", func(t *testing.T) {
		if got := supersededDrafts(newer, []supersedeCandidate{open}); len(got) != 0 {
			t.Fatalf("got %v, want none", ids(got))
		}
	})
	t.Run("a reference link is neither winner nor loser", func(t *testing.T) {
		ref := older
		ref.LinkKind = "reference"
		if got := supersededDrafts(newer, []supersedeCandidate{ref}); len(got) != 0 {
			t.Fatalf("reference draft closed: %v", ids(got))
		}
		refWinner := newer
		refWinner.LinkKind = "reference"
		if got := supersededDrafts(refWinner, []supersedeCandidate{older}); len(got) != 0 {
			t.Fatalf("reference winner closed drafts: %v", ids(got))
		}
	})
	t.Run("a person's draft is preserved", func(t *testing.T) {
		human := older
		human.Branch = "feature/my-work"
		if got := supersededDrafts(newer, []supersedeCandidate{human}); len(got) != 0 {
			t.Fatalf("human draft closed: %v", ids(got))
		}
	})
	t.Run("a draft in another repository is left alone", func(t *testing.T) {
		other := older
		other.RepoName = "gadget"
		if got := supersededDrafts(newer, []supersedeCandidate{other}); len(got) != 0 {
			t.Fatalf("got %v, want none", ids(got))
		}
	})
}

func advanceRow(id byte, state, head string, createdHoursAgo int) db.ListPullRequestsByIssueRow {
	return db.ListPullRequestsByIssueRow{
		ID: pgtype.UUID{Bytes: [16]byte{id}, Valid: true}, State: state, HeadSha: head, LinkKind: "closing",
		RepoOwner: "acme", RepoName: "widget", Branch: pgtype.Text{String: "agent/e/che-1-abc", Valid: true},
		PrCreatedAt: pgtype.Timestamptz{Time: time.Now().Add(-time.Duration(createdHoursAgo) * time.Hour), Valid: true},
	}
}

func TestOpenPRsAfterSuperseded(t *testing.T) {
	t.Run("an older draft on another head no longer blocks the signed head", func(t *testing.T) {
		got := openPRsAfterSuperseded([]db.ListPullRequestsByIssueRow{
			advanceRow(1, "draft", "old", 20), advanceRow(2, "draft", "new", 2),
		}, "new")
		if len(got) != 1 || got[0].HeadSha != "new" {
			t.Fatalf("got %+v, want only the signed head", got)
		}
	})
	t.Run("a draft in another repository still blocks", func(t *testing.T) {
		other := advanceRow(1, "draft", "old", 20)
		other.RepoName = "gadget"
		got := openPRsAfterSuperseded([]db.ListPullRequestsByIssueRow{other, advanceRow(2, "draft", "new", 2)}, "new")
		if len(got) != 2 {
			t.Fatalf("got %d PRs, want 2", len(got))
		}
	})
	t.Run("a person's draft still blocks", func(t *testing.T) {
		human := advanceRow(1, "draft", "old", 20)
		human.Branch = pgtype.Text{String: "feature/x", Valid: true}
		got := openPRsAfterSuperseded([]db.ListPullRequestsByIssueRow{human, advanceRow(2, "draft", "new", 2)}, "new")
		if len(got) != 2 {
			t.Fatalf("got %d PRs, want 2", len(got))
		}
	})
	t.Run("a non-draft open PR on another head still blocks", func(t *testing.T) {
		got := openPRsAfterSuperseded([]db.ListPullRequestsByIssueRow{
			advanceRow(1, "open", "old", 20), advanceRow(2, "draft", "new", 2),
		}, "new")
		if len(got) != 2 {
			t.Fatalf("got %d PRs, want 2", len(got))
		}
	})
	t.Run("a newer draft on another head still blocks", func(t *testing.T) {
		got := openPRsAfterSuperseded([]db.ListPullRequestsByIssueRow{
			advanceRow(1, "draft", "old", 2), advanceRow(2, "draft", "new", 20),
		}, "new")
		if len(got) != 2 {
			t.Fatalf("got %d PRs, want 2", len(got))
		}
	})
	t.Run("no PR carries the signed head", func(t *testing.T) {
		got := openPRsAfterSuperseded([]db.ListPullRequestsByIssueRow{
			advanceRow(1, "draft", "a", 20), advanceRow(2, "draft", "b", 2),
		}, "c")
		if len(got) != 2 {
			t.Fatalf("got %d PRs, want 2", len(got))
		}
	})
	t.Run("merged and closed PRs are not open", func(t *testing.T) {
		got := openPRsAfterSuperseded([]db.ListPullRequestsByIssueRow{
			advanceRow(1, "merged", "a", 20), advanceRow(2, "closed", "b", 10), advanceRow(3, "open", "c", 2),
		}, "c")
		if len(got) != 1 {
			t.Fatalf("got %d PRs, want 1", len(got))
		}
	})
}

// githubCloseStub serves the GitHub calls closeSupersededDraftPR makes.
type githubCloseStub struct {
	mu            sync.Mutex
	draft         bool
	state         string
	patchStatus   int
	tokenStatus   int
	installation  int64 // defaults to 77
	lenient       bool  // answer calls it does not model with 404 instead of failing the test
	number        int32 // defaults to 9
	closed        bool
	commentBodies []string
}

func (s *githubCloseStub) handler(t *testing.T, owner, repo string, number int32) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.number != 0 {
			number = s.number
		}
		installation := s.installation
		if installation == 0 {
			installation = 77
		}
		prPath := fmt.Sprintf("/repos/%s/%s/pulls/%d", owner, repo, number)
		switch {
		case r.Method == http.MethodPost && r.URL.Path == fmt.Sprintf("/app/installations/%d/access_tokens", installation):
			if s.tokenStatus != 0 {
				w.WriteHeader(s.tokenStatus)
				_, _ = io.WriteString(w, `{"message":"Resource not accessible by integration"}`)
				return
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "tok", "repositories": []map[string]any{{"name": repo, "owner": map[string]any{"login": owner}}}})
		case r.Method == http.MethodDelete && r.URL.Path == "/installation/token":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == prPath:
			_ = json.NewEncoder(w).Encode(map[string]any{"state": s.state, "draft": s.draft})
		case r.Method == http.MethodPatch && r.URL.Path == prPath:
			if s.patchStatus != 0 {
				w.WriteHeader(s.patchStatus)
				_, _ = io.WriteString(w, `{"message":"forbidden"}`)
				return
			}
			s.closed = true
			_ = json.NewEncoder(w).Encode(map[string]any{"state": "closed"})
		case r.Method == http.MethodPost && r.URL.Path == fmt.Sprintf("/repos/%s/%s/issues/%d/comments", owner, repo, number):
			var body struct {
				Body string `json:"body"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			s.commentBodies = append(s.commentBodies, body.Body)
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{}`)
		default:
			if !s.lenient {
				t.Errorf("unexpected GitHub call %s %s", r.Method, r.URL.Path)
			}
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

func newGitHubCloseStub(t *testing.T, stub *githubCloseStub) {
	t.Helper()
	pemBytes, _ := generateTestRSAKeyPEM(t)
	t.Setenv("GITHUB_APP_ID", "22222")
	t.Setenv("GITHUB_APP_PRIVATE_KEY", string(pemBytes))
	srv := httptest.NewServer(stub.handler(t, "acme", "widget", 9))
	t.Cleanup(srv.Close)
	old := githubAPIBase
	githubAPIBase = srv.URL
	t.Cleanup(func() { githubAPIBase = old })
}

func TestCloseSupersededDraftPR(t *testing.T) {
	draft := supersedeCandidate{RepoOwner: "acme", RepoName: "widget", Number: 9}
	h := &Handler{}

	t.Run("closes an open draft and names the winner", func(t *testing.T) {
		stub := &githubCloseStub{draft: true, state: "open"}
		newGitHubCloseStub(t, stub)
		closed, err := h.closeSupersededDraftPR(t.Context(), 77, draft, 12, true)
		if err != nil || !closed {
			t.Fatalf("closed=%v err=%v", closed, err)
		}
		if !stub.closed || len(stub.commentBodies) != 1 {
			t.Fatalf("closed=%v comments=%v", stub.closed, stub.commentBodies)
		}
		if got := stub.commentBodies[0]; got == "" || !strings.Contains(got, "#12") || !strings.Contains(got, "merged") {
			t.Fatalf("comment %q does not name the merged winner #12", got)
		}
	})
	t.Run("leaves a PR that was marked ready", func(t *testing.T) {
		stub := &githubCloseStub{draft: false, state: "open"}
		newGitHubCloseStub(t, stub)
		closed, err := h.closeSupersededDraftPR(t.Context(), 77, draft, 12, false)
		if err != nil || closed || stub.closed {
			t.Fatalf("closed=%v stubClosed=%v err=%v, want untouched", closed, stub.closed, err)
		}
	})
	t.Run("a refused close reads as a permission denial", func(t *testing.T) {
		stub := &githubCloseStub{draft: true, state: "open", patchStatus: http.StatusForbidden}
		newGitHubCloseStub(t, stub)
		_, err := h.closeSupersededDraftPR(t.Context(), 77, draft, 12, false)
		if err == nil || !isGitHubWritePermissionDenied(err) {
			t.Fatalf("err = %v, want a permission denial", err)
		}
	})
	t.Run("an App without the permission reads as a permission denial", func(t *testing.T) {
		stub := &githubCloseStub{tokenStatus: http.StatusUnprocessableEntity}
		newGitHubCloseStub(t, stub)
		_, err := h.closeSupersededDraftPR(t.Context(), 77, draft, 12, false)
		if err == nil || !isGitHubWritePermissionDenied(err) {
			t.Fatalf("err = %v, want a permission denial", err)
		}
	})
}
