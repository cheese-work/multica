package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// A passing check run must not hide a failing/pending commit status or a
// missing required context (CHE-12075 round 4).
func TestProbeLivePRStatusContexts(t *testing.T) {
	const pull = `{"state":"open","head":{"sha":"abc"},"base":{"ref":"main"}}`
	const runs = `{"total_count":1,"check_runs":[{"name":"ci","status":"completed","conclusion":"success"}]}`
	cases := []struct {
		name, status, required string // required "" = protection 404
		wantOK                 bool
		wantErr                bool
	}{
		{"no statuses, no protection", `{"state":"pending","total_count":0,"statuses":[]}`, "", true, false},
		{"failing status", `{"state":"failure","total_count":1,"statuses":[{"context":"legacy","state":"failure"}]}`, "", false, false},
		{"pending status", `{"state":"pending","total_count":1,"statuses":[{"context":"legacy","state":"pending"}]}`, "", false, false},
		{"required met by check run", `{"state":"pending","total_count":0,"statuses":[]}`, `{"contexts":["ci"],"checks":[]}`, true, false},
		{"required met by status", `{"state":"success","total_count":1,"statuses":[{"context":"legacy","state":"success"}]}`, `{"contexts":[],"checks":[{"context":"legacy"}]}`, true, false},
		{"required missing", `{"state":"pending","total_count":0,"statuses":[]}`, `{"contexts":["ci","deploy-gate"],"checks":[]}`, false, false},
		{"protection unreadable fails closed", `{"state":"pending","total_count":0,"statuses":[]}`, "ERR", false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/pulls/5"):
					_, _ = w.Write([]byte(pull))
				case strings.HasSuffix(r.URL.Path, "/commits/abc/check-runs"):
					_, _ = w.Write([]byte(runs))
				case strings.HasSuffix(r.URL.Path, "/commits/abc/status"):
					_, _ = w.Write([]byte(tc.status))
				case strings.HasSuffix(r.URL.Path, "/repos/o/r"):
					_, _ = w.Write([]byte(`{"default_branch":"main"}`))
				case strings.HasSuffix(r.URL.Path, "/branches/main/protection/required_status_checks"):
					switch tc.required {
					case "":
						http.NotFound(w, r)
					case "ERR":
						http.Error(w, "boom", http.StatusInternalServerError)
					default:
						_, _ = w.Write([]byte(tc.required))
					}
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			live, err := probeLivePR(context.Background(), srv.Client(), "t", srv.URL, db.GithubPullRequest{RepoOwner: "o", RepoName: "r", PrNumber: 5})
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if !tc.wantErr && live.ChecksOK != tc.wantOK {
				t.Fatalf("live = %+v, want ChecksOK=%v", live, tc.wantOK)
			}
		})
	}
}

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
				case strings.HasSuffix(r.URL.Path, "/commits/abc/status"):
					_, _ = w.Write([]byte(`{"state":"pending","total_count":0,"statuses":[]}`))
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
