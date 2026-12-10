package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestProbeLivePR(t *testing.T) {
	cases := []struct {
		name       string
		pull, runs string
		wantOK     bool
		wantDraft  bool
	}{
		{"green", `{"state":"open","draft":false,"head":{"sha":"abc"}}`, `{"total_count":2,"check_runs":[{"name":"a","status":"completed","conclusion":"success"},{"name":"b","status":"completed","conclusion":"skipped"}]}`, true, false},
		{"failing run", `{"state":"open","head":{"sha":"abc"}}`, `{"total_count":1,"check_runs":[{"name":"a","status":"completed","conclusion":"failure"}]}`, false, false},
		{"pending run", `{"state":"open","head":{"sha":"abc"}}`, `{"total_count":1,"check_runs":[{"name":"a","status":"in_progress"}]}`, false, false},
		{"no runs", `{"state":"open","head":{"sha":"abc"}}`, `{"total_count":0,"check_runs":[]}`, false, false},
		{"truncated page", `{"state":"open","head":{"sha":"abc"}}`, `{"total_count":150,"check_runs":[{"name":"a","status":"completed","conclusion":"success"}]}`, false, false},
		{"draft", `{"state":"open","draft":true,"head":{"sha":"abc"}}`, `{"total_count":1,"check_runs":[{"name":"a","status":"completed","conclusion":"success"}]}`, true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/pulls/5"):
					_, _ = w.Write([]byte(tc.pull))
				case strings.HasSuffix(r.URL.Path, "/commits/abc/check-runs"):
					_, _ = w.Write([]byte(tc.runs))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			live, err := probeLivePR(context.Background(), srv.Client(), "t", srv.URL, db.GithubPullRequest{RepoOwner: "o", RepoName: "r", PrNumber: 5})
			if err != nil {
				t.Fatal(err)
			}
			if live.ChecksOK != tc.wantOK || live.Draft != tc.wantDraft || live.HeadSHA != "abc" {
				t.Fatalf("live = %+v", live)
			}
		})
	}
	t.Run("API error is an error", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		defer srv.Close()
		if _, err := probeLivePR(context.Background(), srv.Client(), "t", srv.URL, db.GithubPullRequest{RepoOwner: "o", RepoName: "r", PrNumber: 5}); err == nil {
			t.Fatal("want error")
		}
	})
}
