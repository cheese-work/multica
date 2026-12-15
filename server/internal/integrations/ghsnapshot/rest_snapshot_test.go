package ghsnapshot

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Only the REST endpoints covered by the App's existing permissions are served.
// Fork PRs deliberately have a head repository outside the installation.
func snapshotServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	return snapshotServerWithPermissions(t, map[string]string{"pull_requests": "read", "checks": "read", "statuses": "read"}, handler)
}

func snapshotServerWithPermissions(t *testing.T, permissions map[string]string, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/app/installations/1/access_tokens" {
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token": "ghs_secret", "expires_at": time.Now().Add(time.Hour).Format(time.RFC3339),
				"permissions": permissions,
			})
			return
		}
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer ghs_secret" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		handler(w, r)
	}))
}

func writeTestPR(w http.ResponseWriter, sha string, mergeable any, state string) {
	_ = json.NewEncoder(w).Encode(map[string]any{
		"head":      map[string]any{"sha": sha, "repo": map[string]any{"full_name": "external/fork"}},
		"base":      map[string]any{"ref": "release/1.x", "sha": "base-tip"},
		"mergeable": mergeable, "mergeable_state": state,
	})
}

func TestFetchPRSnapshotRESTPagination(t *testing.T) {
	prCalls, runPages, statusPages := 0, 0, 0
	srv := snapshotServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/pulls/5":
			prCalls++
			writeTestPR(w, "sha1", true, "clean")
		case "/repos/o/r/commits/sha1/check-runs":
			runPages++
			if r.URL.Query().Get("per_page") != "100" || r.URL.Query().Get("filter") != "latest" {
				t.Errorf("check query = %s", r.URL.RawQuery)
			}
			var runs []map[string]any
			if r.URL.Query().Get("page") == "1" {
				for i := 1; i <= 100; i++ {
					runs = append(runs, map[string]any{"id": i, "head_sha": "sha1", "name": fmt.Sprintf("job%d", i), "status": "completed", "conclusion": "success", "details_url": "https://example.com/run"})
				}
			} else {
				runs = []map[string]any{
					{"id": 101, "head_sha": "sha1", "name": "expired", "status": "completed", "conclusion": "stale"},
					{"id": 102, "head_sha": "sha1", "name": "running", "status": "in_progress", "conclusion": nil},
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 102, "check_runs": runs})
		case "/repos/o/r/commits/sha1/status":
			statusPages++
			var statuses []map[string]any
			if r.URL.Query().Get("page") == "1" {
				for i := 1; i <= 100; i++ {
					statuses = append(statuses, map[string]any{"context": fmt.Sprintf("status%d", i), "state": "success", "target_url": "https://example.com/status"})
				}
			} else {
				statuses = []map[string]any{{"context": "deploy", "state": "pending"}}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 101, "statuses": statuses})
		default:
			t.Errorf("request outside base repository REST endpoints: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	defer srv.Close()
	snap, err := FetchPRSnapshot(context.Background(), newTestClient(t, srv.URL), 1, "o", "r", 5)
	if err != nil {
		t.Fatal(err)
	}
	if snap.BaseSHA != "base-tip" {
		t.Fatalf("BaseSHA = %q, want the base branch tip", snap.BaseSHA)
	}
	if snap.BaseRef != "release/1.x" {
		t.Fatalf("BaseRef = %q, want the PR's base branch (CHE-1417)", snap.BaseRef)
	}
	if snap.HeadSHA != "sha1" || snap.Mergeable != "MERGEABLE" || snap.MergeStateStatus != "CLEAN" || !snap.HasChecks || snap.RollupState != "FAILURE" {
		t.Fatalf("snapshot = %+v", snap)
	}
	if len(snap.Contexts) != 203 || prCalls != 2 || runPages != 2 || statusPages != 2 {
		t.Fatalf("contexts=%d PR calls=%d check pages=%d status pages=%d", len(snap.Contexts), prCalls, runPages, statusPages)
	}
	if snap.Contexts[100].Conclusion != "stale" || snap.Contexts[101].Status != "in_progress" || snap.Contexts[101].Conclusion != "" || snap.Decided() {
		t.Fatalf("failure plus running checks = %+v", snap)
	}
	if last := snap.Contexts[202]; last.Status != "in_progress" || !last.IsStatusContext {
		t.Fatalf("legacy pending status = %+v", last)
	}
}

func TestFetchPRSnapshotRESTLatestCheckRuns(t *testing.T) {
	checkRun := func(id int64, name, startedAt, status, conclusion string, appID int64) map[string]any {
		run := map[string]any{
			"id": id, "head_sha": "sha1", "name": name, "status": status, "conclusion": conclusion,
			"details_url": fmt.Sprintf("https://example.com/runs/%d", id), "app": map[string]any{"id": appID},
		}
		if startedAt != "" {
			run["started_at"] = startedAt
		}
		return run
	}
	// actionsRun is a GitHub Actions job whose details_url names its workflow run.
	actionsRun := func(id int64, name, startedAt, status, conclusion string, workflowRun int64) map[string]any {
		run := checkRun(id, name, startedAt, status, conclusion, 15368)
		run["details_url"] = fmt.Sprintf("https://github.com/o/r/actions/runs/%d/job/%d", workflowRun, id)
		return run
	}
	const earlier = "2026-10-23T05:00:00Z"
	const later = "2026-10-23T05:01:00Z"
	const latest = "2026-10-23T05:02:00Z"
	cases := []struct {
		name       string
		runs       []map[string]any
		wantIDs    []int64
		wantRollup string
	}{
		{
			name: "superseded cancelled runs across pages",
			runs: []map[string]any{
				checkRun(120246062455, "Changelog line", earlier, "completed", "cancelled", 1),
				checkRun(120246095647, "Changelog line", later, "completed", "success", 1),
				checkRun(120246962928, "Changelog line", latest, "completed", "success", 1),
				checkRun(120246056938, "close-target", earlier, "completed", "cancelled", 1),
				checkRun(120246273743, "close-target", later, "completed", "success", 1),
				checkRun(120246965111, "close-target", latest, "completed", "success", 1),
			},
			wantIDs: []int64{120246962928, 120246965111}, wantRollup: "SUCCESS",
		},
		{
			name: "newest cancelled run stays failed",
			runs: []map[string]any{
				checkRun(1, "ci", earlier, "completed", "success", 1),
				checkRun(2, "ci", later, "completed", "cancelled", 1),
			},
			wantIDs: []int64{2}, wantRollup: "FAILURE",
		},
		{
			name: "started time takes precedence over id",
			runs: []map[string]any{
				checkRun(1, "ci", later, "completed", "success", 1),
				checkRun(2, "ci", earlier, "completed", "cancelled", 1),
			},
			wantIDs: []int64{1}, wantRollup: "SUCCESS",
		},
		{
			name: "equal started times use higher id",
			runs: []map[string]any{
				checkRun(2, "ci", earlier, "completed", "success", 1),
				checkRun(1, "ci", earlier, "completed", "cancelled", 1),
			},
			wantIDs: []int64{2}, wantRollup: "SUCCESS",
		},
		{
			name: "missing started times use higher id",
			runs: []map[string]any{
				checkRun(1, "ci", "", "completed", "cancelled", 1),
				checkRun(2, "ci", "", "completed", "success", 1),
			},
			wantIDs: []int64{2}, wantRollup: "SUCCESS",
		},
		{
			name: "one missing started time uses higher id",
			runs: []map[string]any{
				checkRun(2, "ci", "", "completed", "success", 1),
				checkRun(1, "ci", later, "completed", "cancelled", 1),
			},
			wantIDs: []int64{2}, wantRollup: "SUCCESS",
		},
		{
			name: "same name from different apps stays separate",
			runs: []map[string]any{
				checkRun(1, "ci", earlier, "completed", "cancelled", 1),
				checkRun(2, "ci", later, "completed", "success", 2),
			},
			wantIDs: []int64{1, 2}, wantRollup: "FAILURE",
		},
		{
			name: "same name and App from different workflow runs stays separate",
			runs: []map[string]any{
				actionsRun(1, "go-test", earlier, "completed", "success", 100),
				actionsRun(2, "go-test", later, "in_progress", "", 200),
			},
			wantIDs: []int64{1, 2}, wantRollup: "PENDING",
		},
		{
			name: "a rerun of one workflow run still keeps the newest",
			runs: []map[string]any{
				actionsRun(1, "go-test", earlier, "completed", "cancelled", 100),
				actionsRun(2, "go-test", later, "completed", "success", 100),
				actionsRun(3, "go-test", latest, "completed", "success", 200),
			},
			wantIDs: []int64{2, 3}, wantRollup: "SUCCESS",
		},
		{
			name: "newest running check replaces failure",
			runs: []map[string]any{
				checkRun(1, "ci", earlier, "completed", "failure", 1),
				checkRun(2, "ci", later, "in_progress", "", 1),
			},
			wantIDs: []int64{2}, wantRollup: "PENDING",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := snapshotServer(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/repos/o/r/pulls/5":
					writeTestPR(w, "sha1", true, "clean")
				case "/repos/o/r/commits/sha1/check-runs":
					var page int
					_, _ = fmt.Sscan(r.URL.Query().Get("page"), &page)
					start := (page - 1) * 2
					end := min(start+2, len(tc.runs))
					_ = json.NewEncoder(w).Encode(map[string]any{"total_count": len(tc.runs), "check_runs": tc.runs[start:end]})
				case "/repos/o/r/commits/sha1/status":
					_, _ = w.Write([]byte(`{"total_count":1,"statuses":[{"context":"ci","state":"success"}]}`))
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			})
			defer srv.Close()
			snap, err := FetchPRSnapshot(context.Background(), newTestClient(t, srv.URL), 1, "o", "r", 5)
			if err != nil {
				t.Fatal(err)
			}
			if snap.RollupState != tc.wantRollup {
				t.Errorf("rollup = %q, want %q", snap.RollupState, tc.wantRollup)
			}
			if len(snap.Contexts) != len(tc.wantIDs)+1 {
				t.Fatalf("contexts = %d, want %d after deduplication: %+v", len(snap.Contexts), len(tc.wantIDs)+1, snap.Contexts)
			}
			for index, wantID := range tc.wantIDs {
				var want CheckContext
				for _, run := range tc.runs {
					if run["id"] == wantID {
						want = CheckContext{Name: run["name"].(string), Status: run["status"].(string), Conclusion: run["conclusion"].(string), DetailsURL: run["details_url"].(string), AppID: run["app"].(map[string]any)["id"].(int64)}
						break
					}
				}
				if snap.Contexts[index] != want {
					t.Errorf("context[%d] = %+v, want %+v", index, snap.Contexts[index], want)
				}
			}
			if last := snap.Contexts[len(tc.wantIDs)]; last != (CheckContext{Name: "ci", Status: "completed", Conclusion: "success", IsStatusContext: true}) {
				t.Errorf("legacy status context changed: %+v", last)
			}
			if !snap.HasChecks || snap.Decided() != (tc.wantRollup != "PENDING") {
				t.Errorf("HasChecks = %v, Decided = %v", snap.HasChecks, snap.Decided())
			}
		})
	}
}

func TestFetchPRSnapshotRESTResults(t *testing.T) {
	cases := []struct {
		name, runs, statuses, want string
	}{
		{"no checks", `[]`, `[]`, ""},
		{"only check run", `[{"id":1,"head_sha":"sha1","name":"ci","status":"completed","conclusion":"success"}]`, `[]`, "SUCCESS"},
		{"only status", `[]`, `[{"context":"deploy","state":"success"}]`, "SUCCESS"},
		{"status error", `[]`, `[{"context":"deploy","state":"error"}]`, "FAILURE"},
		{"stale fails", `[{"id":1,"head_sha":"sha1","name":"ci","status":"completed","conclusion":"stale"}]`, `[]`, "FAILURE"},
		{"unknown conclusion", `[{"id":1,"head_sha":"sha1","name":"ci","status":"completed","conclusion":"future_result"}]`, `[]`, "PENDING"},
		{"empty conclusion", `[{"id":1,"head_sha":"sha1","name":"ci","status":"completed","conclusion":null}]`, `[]`, "PENDING"},
		{"unknown status", `[]`, `[{"context":"deploy","state":"future_state"}]`, "PENDING"},
		{"failure before pending", `[{"id":1,"head_sha":"sha1","name":"ci","status":"completed","conclusion":"failure"}]`, `[{"context":"deploy","state":"pending"}]`, "FAILURE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := snapshotServer(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/repos/o/r/pulls/5":
					writeTestPR(w, "sha1", nil, "unknown")
				case "/repos/o/r/commits/sha1/check-runs":
					var entries []json.RawMessage
					_ = json.Unmarshal([]byte(tc.runs), &entries)
					_, _ = fmt.Fprintf(w, `{"total_count":%d,"check_runs":%s}`, len(entries), tc.runs)
				case "/repos/o/r/commits/sha1/status":
					var entries []json.RawMessage
					_ = json.Unmarshal([]byte(tc.statuses), &entries)
					_, _ = fmt.Fprintf(w, `{"total_count":%d,"statuses":%s}`, len(entries), tc.statuses)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			})
			defer srv.Close()
			snap, err := FetchPRSnapshot(context.Background(), newTestClient(t, srv.URL), 1, "o", "r", 5)
			if err != nil {
				t.Fatal(err)
			}
			if tc.name == "unknown conclusion" || tc.name == "empty conclusion" {
				if snap.Contexts[0].Status == "completed" || snap.Contexts[0].Conclusion != "" {
					t.Fatalf("unknown result must stay running: %+v", snap.Contexts[0])
				}
			}
			if snap.RollupState != tc.want || snap.HasChecks != (tc.want != "") || snap.Mergeable != "UNKNOWN" || snap.MergeStateStatus != "UNKNOWN" || snap.Decided() {
				t.Fatalf("snapshot = %+v, want rollup %q", snap, tc.want)
			}
		})
	}
}

func TestFetchPRSnapshotRESTRejectsPartialResults(t *testing.T) {
	for _, failure := range []string{"head changed", "missing head", "check page failed", "status failed", "page limit", "truncated page", "count changed", "missing collection", "duplicate run", "wrong head"} {
		t.Run(failure, func(t *testing.T) {
			prCalls := 0
			srv := snapshotServer(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/repos/o/r/pulls/5":
					prCalls++
					sha := "sha1"
					if failure == "head changed" && prCalls == 2 {
						sha = "sha2"
					}
					if failure == "missing head" {
						sha = ""
					}
					writeTestPR(w, sha, false, "dirty")
				case "/repos/o/r/commits/sha1/check-runs":
					page := r.URL.Query().Get("page")
					if failure == "check page failed" && page == "2" {
						w.WriteHeader(500)
						return
					}
					if failure == "missing collection" {
						_, _ = w.Write([]byte(`{"total_count":0}`))
						return
					}
					if failure == "truncated page" {
						_, _ = w.Write([]byte(`{"total_count":1,"check_runs":[]}`))
						return
					}
					count := 0
					runs := []map[string]any{}
					if failure == "check page failed" || failure == "page limit" || failure == "count changed" || failure == "duplicate run" {
						count = 101
						if failure == "page limit" {
							count = 100*maxSnapshotContextPages + 1
						}
						if failure == "count changed" && page == "2" {
							count = 102
						}
						for i := 0; i < 100; i++ {
							var n int
							_, _ = fmt.Sscan(page, &n)
							id := (n-1)*100 + i + 1
							if failure == "duplicate run" {
								id = 1
							}
							runs = append(runs, map[string]any{"id": id, "head_sha": "sha1", "name": fmt.Sprint(id), "status": "completed", "conclusion": "success"})
						}
					}
					if failure == "wrong head" {
						count = 1
						runs = []map[string]any{{"id": 1, "head_sha": "sha2", "name": "ci", "status": "completed", "conclusion": "success"}}
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"total_count": count, "check_runs": runs})
				case "/repos/o/r/commits/sha1/status":
					if failure == "status failed" {
						w.WriteHeader(404)
						return
					}
					_, _ = w.Write([]byte(`{"total_count":0,"statuses":[]}`))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			})
			defer srv.Close()
			snap, err := FetchPRSnapshot(context.Background(), newTestClient(t, srv.URL), 1, "o", "r", 5)
			if err == nil || snap != nil {
				t.Fatalf("snapshot=%+v err=%v; partial results must be rejected", snap, err)
			}
			if strings.Contains(err.Error(), "ghs_secret") {
				t.Fatal("error leaked installation token")
			}
		})
	}
}

// A second workflow run on the same head is a separate check suite that
// `filter=latest` keeps. Only a cancelled run that a newer run of the same
// workflow and event replaced may leave the rollup, and only when the Actions
// API can confirm that.
func TestFetchPRSnapshotRESTSupersededSuites(t *testing.T) {
	check := func(id, suite int, name, status, conclusion string) map[string]any {
		r := map[string]any{"id": id, "head_sha": "sha1", "name": name, "status": status,
			"check_suite": map[string]any{"id": suite}, "app": map[string]any{"slug": "github-actions"}}
		if conclusion != "" {
			r["conclusion"] = conclusion
		}
		return r
	}
	done := func(id, suite int, name, conclusion string) map[string]any {
		return check(id, suite, name, "completed", conclusion)
	}
	otherApp := func(r map[string]any) map[string]any {
		r["app"] = map[string]any{"slug": "other-ci"}
		return r
	}
	workflowRun := func(id, workflow int, event string, suite int, status, conclusion string) map[string]any {
		r := map[string]any{"id": id, "head_sha": "sha1", "workflow_id": workflow, "event": event,
			"check_suite_id": suite, "status": status, "conclusion": nil}
		if conclusion != "" {
			r["conclusion"] = conclusion
		}
		return r
	}
	// inRun gives a check the details URL GitHub Actions reports, which names
	// the workflow run (not the workflow) the check ran in.
	inRun := func(r map[string]any, run int) map[string]any {
		r["details_url"] = fmt.Sprintf("https://github.com/o/r/actions/runs/%d/job/1", run)
		return r
	}
	startedAt := func(r map[string]any, at string) map[string]any {
		r["started_at"] = at
		return r
	}
	onBranch := func(r map[string]any, branch string) map[string]any {
		r["head_branch"] = branch
		return r
	}
	const ci, docs = 1, 2
	// The case from #9830: run 1 is cancelled and its always() gate fails,
	// run 2 of the same workflow passes.
	replacedByGreenRun := []map[string]any{
		done(1, 10, "test", "cancelled"), done(2, 10, "gate", "failure"),
		done(3, 20, "test", "success"), done(4, 20, "gate", "success"),
	}
	cases := []struct {
		name         string
		runs         []map[string]any
		workflowRuns []map[string]any
		noActions    bool
		runsFail     bool
		want         string
		wantNames    []string
		wantFetch    bool
		wantErr      bool
		headRef      string
	}{
		{
			name: "cancelled run replaced by a green run of the same workflow",
			runs: replacedByGreenRun,
			workflowRuns: []map[string]any{
				workflowRun(100, ci, "pull_request", 10, "completed", "cancelled"),
				workflowRun(200, ci, "pull_request", 20, "completed", "success"),
			},
			want: "SUCCESS", wantNames: []string{"test", "gate"}, wantFetch: true,
		},
		{
			name: "independent workflow with the same check name",
			runs: []map[string]any{
				done(1, 10, "test", "cancelled"), done(2, 10, "gate", "failure"),
				done(3, 20, "test", "success"),
			},
			workflowRuns: []map[string]any{
				workflowRun(100, ci, "pull_request", 10, "completed", "cancelled"),
				workflowRun(200, docs, "pull_request", 20, "completed", "success"),
			},
			want: "FAILURE", wantNames: []string{"test", "gate"}, wantFetch: true,
		},
		{
			name: "same workflow for another event",
			runs: []map[string]any{done(1, 10, "test", "cancelled"), done(2, 20, "test", "success")},
			workflowRuns: []map[string]any{
				workflowRun(100, ci, "push", 10, "completed", "cancelled"),
				workflowRun(200, ci, "pull_request", 20, "completed", "success"),
			},
			want: "SUCCESS", wantNames: []string{"test"}, wantFetch: true,
		},
		{
			name: "matrix cancelled before expansion",
			runs: []map[string]any{
				done(1, 10, "changes", "cancelled"), done(2, 10, "build (${{ matrix.os }})", "cancelled"),
				done(3, 20, "changes", "success"), done(4, 20, "build (ubuntu)", "success"),
			},
			workflowRuns: []map[string]any{
				workflowRun(100, ci, "pull_request", 10, "completed", "cancelled"),
				workflowRun(200, ci, "pull_request", 20, "completed", "success"),
			},
			want: "SUCCESS", wantNames: []string{"changes", "build (ubuntu)"}, wantFetch: true,
		},
		{
			name: "replacement still running",
			runs: []map[string]any{done(1, 10, "test", "cancelled"), check(2, 20, "test", "in_progress", "")},
			workflowRuns: []map[string]any{
				workflowRun(100, ci, "pull_request", 10, "completed", "cancelled"),
				workflowRun(200, ci, "pull_request", 20, "in_progress", ""),
			},
			want: "PENDING", wantNames: []string{"test"}, wantFetch: true,
		},
		{
			name: "replacement has not reported checks yet",
			runs: []map[string]any{done(1, 10, "test", "cancelled"), done(2, 30, "lint", "success")},
			workflowRuns: []map[string]any{
				workflowRun(100, ci, "pull_request", 10, "completed", "cancelled"),
				workflowRun(200, ci, "pull_request", 20, "queued", ""),
				workflowRun(300, docs, "pull_request", 30, "completed", "success"),
			},
			want: "FAILURE", wantNames: []string{"test", "lint"}, wantFetch: true,
		},
		{
			name: "replacement between jobs",
			runs: []map[string]any{done(1, 10, "test", "cancelled"), done(2, 20, "test", "success")},
			workflowRuns: []map[string]any{
				workflowRun(100, ci, "pull_request", 10, "completed", "cancelled"),
				workflowRun(200, ci, "pull_request", 20, "in_progress", ""),
			},
			want: "SUCCESS", wantNames: []string{"test"}, wantFetch: true,
		},
		{
			name: "failed run is never dropped",
			runs: []map[string]any{
				done(1, 10, "test (a)", "failure"), done(2, 10, "test (b)", "cancelled"),
				done(3, 20, "test (a)", "success"), done(4, 20, "test (b)", "success"),
			},
			workflowRuns: []map[string]any{
				workflowRun(100, ci, "pull_request", 10, "completed", "failure"),
				workflowRun(200, ci, "pull_request", 20, "completed", "success"),
			},
			want: "SUCCESS", wantNames: []string{"test (a)", "test (b)"}, wantFetch: true,
		},
		{
			// A re-triggered run of the same workflow is a new workflow run
			// with its own run id; the newest run of a check decides.
			name: "failed check re-reported by a newer run of the same workflow",
			runs: []map[string]any{
				inRun(done(1, 10, "close-target", "failure"), 100), inRun(done(2, 10, "lint", "success"), 100),
				inRun(done(3, 20, "close-target", "success"), 200),
			},
			workflowRuns: []map[string]any{
				workflowRun(100, ci, "pull_request_target", 10, "completed", "failure"),
				workflowRun(200, ci, "pull_request_target", 20, "completed", "success"),
			},
			want: "SUCCESS", wantNames: []string{"close-target", "lint"}, wantFetch: true,
		},
		{
			name: "failed check the newer run of the same workflow did not re-report",
			runs: []map[string]any{
				inRun(done(1, 10, "test (a)", "failure"), 100), inRun(done(2, 10, "lint", "success"), 100),
				inRun(done(3, 20, "lint", "success"), 200),
			},
			workflowRuns: []map[string]any{
				workflowRun(100, ci, "pull_request_target", 10, "completed", "failure"),
				workflowRun(200, ci, "pull_request_target", 20, "completed", "success"),
			},
			want: "FAILURE", wantNames: []string{"test (a)", "lint"}, wantFetch: true,
		},
		{
			name: "failed check with the same name in another workflow",
			runs: []map[string]any{
				inRun(done(1, 10, "test", "failure"), 100), inRun(done(2, 20, "test", "success"), 200),
			},
			workflowRuns: []map[string]any{
				workflowRun(100, ci, "pull_request", 10, "completed", "failure"),
				workflowRun(200, docs, "pull_request", 20, "completed", "success"),
			},
			want: "FAILURE", wantNames: []string{"test", "test"}, wantFetch: true,
		},
		{
			// A job of the older workflow run can start after the newer run's.
			name: "newer workflow run decides over a later job start",
			runs: []map[string]any{
				startedAt(inRun(done(1, 10, "close-target", "success"), 100), "2026-01-01T00:00:09Z"),
				startedAt(inRun(done(2, 10, "lint", "success"), 100), "2026-01-01T00:00:01Z"),
				startedAt(inRun(done(3, 20, "close-target", "failure"), 200), "2026-01-01T00:00:05Z"),
			},
			workflowRuns: []map[string]any{
				workflowRun(100, ci, "pull_request", 10, "completed", "success"),
				workflowRun(200, ci, "pull_request", 20, "completed", "failure"),
			},
			want: "FAILURE", wantNames: []string{"close-target", "lint"}, wantFetch: true,
		},
		{
			// Two pull requests can share a head commit; each judges only the
			// runs of its own branch.
			name: "failed run of another PR's branch on the same head",
			runs: []map[string]any{
				inRun(done(1, 10, "close-target", "failure"), 100), inRun(done(2, 20, "close-target", "success"), 200),
			},
			workflowRuns: []map[string]any{
				onBranch(workflowRun(100, ci, "pull_request_target", 10, "completed", "failure"), "agent/one"),
				onBranch(workflowRun(200, ci, "pull_request_target", 20, "completed", "success"), "agent/two"),
			},
			headRef: "agent/two",
			want:    "SUCCESS", wantNames: []string{"close-target"}, wantFetch: true,
		},
		{
			name: "failure of the PR's own branch stays when another branch passed",
			runs: []map[string]any{
				inRun(done(1, 10, "close-target", "failure"), 100), inRun(done(2, 20, "close-target", "success"), 200),
			},
			workflowRuns: []map[string]any{
				onBranch(workflowRun(100, ci, "pull_request_target", 10, "completed", "failure"), "agent/one"),
				onBranch(workflowRun(200, ci, "pull_request_target", 20, "completed", "success"), "agent/two"),
			},
			headRef: "agent/one",
			want:    "FAILURE", wantNames: []string{"close-target"}, wantFetch: true,
		},
		{
			// GitHub counts a shared commit's check against every PR on it:
			// agent/two never ran the docs workflow, so agent/one's failure of
			// it still blocks agent/two.
			name: "failed run of another PR's workflow this PR never ran",
			runs: []map[string]any{
				inRun(done(1, 10, "guard-check", "failure"), 100), inRun(done(2, 20, "close-target", "success"), 200),
			},
			workflowRuns: []map[string]any{
				onBranch(workflowRun(100, docs, "pull_request", 10, "completed", "failure"), "agent/one"),
				onBranch(workflowRun(200, ci, "pull_request_target", 20, "completed", "success"), "agent/two"),
			},
			headRef: "agent/two",
			want:    "FAILURE", wantNames: []string{"guard-check", "close-target"}, wantFetch: true,
		},
		{
			name: "unknown provenance keeps the failure",
			runs: []map[string]any{
				inRun(done(1, 10, "close-target", "failure"), 100), inRun(done(2, 20, "close-target", "success"), 200),
			},
			workflowRuns: []map[string]any{
				workflowRun(100, ci, "pull_request_target", 10, "completed", "failure"),
				onBranch(workflowRun(200, ci, "pull_request_target", 20, "completed", "success"), "agent/two"),
			},
			headRef: "agent/two",
			want:    "FAILURE", wantNames: []string{"close-target", "close-target"}, wantFetch: true,
		},
		{
			name: "newest run cancelled",
			runs: []map[string]any{done(1, 10, "test", "success"), done(2, 20, "test", "cancelled")},
			workflowRuns: []map[string]any{
				workflowRun(100, ci, "pull_request", 10, "completed", "success"),
				workflowRun(200, ci, "pull_request", 20, "completed", "cancelled"),
			},
			want: "FAILURE", wantNames: []string{"test"}, wantFetch: true,
		},
		{
			// The fork's (name, app) latest-run dedupe (CHE-1994) already
			// collapses the rerun here; the Actions lookup only matters when
			// check names differ between the runs (matrix expansion).
			name: "without Actions permission",
			runs: replacedByGreenRun, noActions: true,
			want: "SUCCESS", wantNames: []string{"test", "gate"},
		},
		{
			name: "passing checks make no extra request",
			runs: []map[string]any{done(1, 10, "test", "success"), done(2, 20, "lint", "success")},
			want: "SUCCESS", wantNames: []string{"test", "lint"},
		},
		{
			name: "checks from another app make no extra request",
			runs: []map[string]any{otherApp(done(1, 10, "test", "cancelled")), otherApp(done(2, 20, "test", "success"))},
			want: "SUCCESS", wantNames: []string{"test"},
		},
		{
			name: "workflow runs page failed",
			runs: replacedByGreenRun, runsFail: true,
			wantFetch: true, wantErr: true,
		},
		{
			name: "workflow run on another head",
			runs: replacedByGreenRun,
			workflowRuns: []map[string]any{
				{"id": 100, "head_sha": "sha2", "workflow_id": ci, "event": "pull_request", "check_suite_id": 10, "status": "completed", "conclusion": "cancelled"},
				workflowRun(200, ci, "pull_request", 20, "completed", "success"),
			},
			wantFetch: true, wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			permissions := map[string]string{"pull_requests": "read", "checks": "read", "statuses": "read", "actions": "read"}
			if tc.noActions {
				delete(permissions, "actions")
			}
			workflowCalls := 0
			srv := snapshotServerWithPermissions(t, permissions, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/repos/o/r/pulls/5":
					if tc.headRef == "" {
						writeTestPR(w, "sha1", true, "clean")
						break
					}
					_ = json.NewEncoder(w).Encode(map[string]any{
						"head":      map[string]any{"sha": "sha1", "ref": tc.headRef, "repo": map[string]any{"full_name": "o/r"}},
						"base":      map[string]any{"ref": "main", "sha": "base-tip"},
						"mergeable": true, "mergeable_state": "clean",
					})
				case "/repos/o/r/commits/sha1/check-runs":
					_ = json.NewEncoder(w).Encode(map[string]any{"total_count": len(tc.runs), "check_runs": tc.runs})
				case "/repos/o/r/commits/sha1/status":
					_, _ = w.Write([]byte(`{"total_count":0,"statuses":[]}`))
				case "/repos/o/r/actions/runs":
					workflowCalls++
					if q := r.URL.Query(); q.Get("head_sha") != "sha1" || q.Get("exclude_pull_requests") != "true" {
						t.Errorf("workflow runs query = %s", r.URL.RawQuery)
					}
					if tc.runsFail {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"total_count": len(tc.workflowRuns), "workflow_runs": tc.workflowRuns})
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			})
			defer srv.Close()
			snap, err := FetchPRSnapshot(context.Background(), newTestClient(t, srv.URL), 1, "o", "r", 5)
			switch {
			case tc.wantErr:
				if err == nil || snap != nil {
					t.Fatalf("snapshot=%+v err=%v; partial results must be rejected", snap, err)
				}
			case err != nil:
				t.Fatal(err)
			default:
				var names []string
				for _, cc := range snap.Contexts {
					names = append(names, cc.Name)
				}
				if snap.RollupState != tc.want || strings.Join(names, ",") != strings.Join(tc.wantNames, ",") {
					t.Fatalf("rollup = %q contexts = %q, want %q %q", snap.RollupState, names, tc.want, tc.wantNames)
				}
			}
			// The workflow runs list costs a request and needs the optional
			// Actions permission, so it is read only when it can change the
			// result.
			if (workflowCalls > 0) != tc.wantFetch {
				t.Fatalf("workflow runs calls = %d, want fetch %v", workflowCalls, tc.wantFetch)
			}
		})
	}
}

// GitHub can answer `mergeable: null` while `mergeable_state` already says
// "dirty" (CHE-12795): the conflict stays a decided verdict.
func TestFetchPRSnapshotKeepsDirtyWhenMergeableIsNull(t *testing.T) {
	cases := []struct {
		name, state, wantMergeable, wantState string
	}{
		{"dirty", "dirty", "CONFLICTING", "DIRTY"},
		{"unknown state", "unknown", "UNKNOWN", "UNKNOWN"},
		{"unstable is not a conflict", "unstable", "UNKNOWN", "UNKNOWN"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := snapshotServer(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/repos/o/r/pulls/5":
					writeTestPR(w, "sha1", nil, tc.state)
				case "/repos/o/r/commits/sha1/check-runs":
					_, _ = w.Write([]byte(`{"total_count":0,"check_runs":[]}`))
				case "/repos/o/r/commits/sha1/status":
					_, _ = w.Write([]byte(`{"total_count":0,"statuses":[]}`))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			})
			defer srv.Close()
			snap, err := FetchPRSnapshot(context.Background(), newTestClient(t, srv.URL), 1, "o", "r", 5)
			if err != nil {
				t.Fatal(err)
			}
			if snap.Mergeable != tc.wantMergeable || snap.MergeStateStatus != tc.wantState {
				t.Fatalf("mergeable=%q state=%q, want %q %q", snap.Mergeable, snap.MergeStateStatus, tc.wantMergeable, tc.wantState)
			}
		})
	}
}
