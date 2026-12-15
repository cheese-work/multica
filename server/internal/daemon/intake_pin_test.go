package daemon

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Intake-run pinning (CHE-2216 plan 3.6, slice B6; T11 intake part).

func TestPinAllowsOnlyThePRHeadRef(t *testing.T) {
	t.Parallel()
	const pin = "feature/pr-head"
	cases := map[string]bool{
		"refs/heads/feature/pr-head":          true,
		"refs/heads/feature/pr-head2":         false,
		"refs/heads/main":                     false,
		"refs/pull/5/head":                    false, // fork PR ref
		"refs/remotes/fork/feature/pr-head":   false,
		"refs/remotes/origin/feature/pr-head": false,
		"fork:feature/pr-head":                false,
		"feature/pr-head":                     false, // short names are not refs
		"refs/tags/feature/pr-head":           false,
		"":                                    false,
	}
	for ref, want := range cases {
		if got := pinAllowsRef(pin, ref); got != want {
			t.Errorf("pinAllowsRef(%q, %q) = %v, want %v", pin, ref, got, want)
		}
	}
	// An unresolved pin (fork PR, no head ref) allows nothing.
	for _, ref := range []string{"refs/heads/feature/pr-head", "refs/heads/", "refs/heads/main", ""} {
		if pinAllowsRef("", ref) {
			t.Errorf("empty pin allowed %q", ref)
		}
	}
	// A pin that is not a plain branch name allows nothing.
	for _, bad := range []string{"-x", "a..b", "a b", "a:b", "refs/heads/x", "x/", "/x", "x.lock", "a\x00b", "a~b", "a^b", "a\\b"} {
		if pinAllowsRef(bad, "refs/heads/"+bad) {
			t.Errorf("malformed pin %q allowed", bad)
		}
	}
}

func TestRepoCheckoutOfPinnedIntakeRunIgnoresRequestedRef(t *testing.T) {
	t.Parallel()
	const workspaceID = "ws-checkout"
	const repoURL = "https://github.com/org/repo.git"
	cache := &recordingRepoCache{lookupPath: "/cache/org/repo.git"}
	workDir := t.TempDir()
	d := newRepoCheckoutTestDaemon(t, workspaceID, repoURL, workDir, cache)
	d.registerActiveRepoCheckoutTask("mat_repo_checkout_test", activeRepoCheckoutTask{
		WorkspaceID: workspaceID, TaskID: "task-1", AgentID: "agent-1", AgentName: "Test Agent", WorkDir: workDir,
		IntakeRun: true, PinnedBranch: "feature/pr-head", PinnedRepo: "github.com/org/repo",
	})

	rec := httptest.NewRecorder()
	body := strings.NewReader(`{"url":"` + repoURL + `","workspace_id":"` + workspaceID + `","workdir":"` + workDir + `","task_id":"task-1","ref":"someone-else:main"}`)
	d.repoCheckoutHandler().ServeHTTP(rec, authorizedRepoCheckoutRequest(body))

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	got := cache.lastCreateParams()
	if got.Ref != "feature/pr-head" || got.Branch != "feature/pr-head" {
		t.Fatalf("CreateWorktree Ref=%q Branch=%q, want both feature/pr-head", got.Ref, got.Branch)
	}
}

// A run for repo A must not get repo B's checkout just because B is configured
// and has a branch of the same name.
func TestRepoCheckoutOfPinnedIntakeRunRefusesAnotherRepository(t *testing.T) {
	t.Parallel()
	const workspaceID = "ws-checkout"
	const prRepo = "https://github.com/org/repo.git"
	const otherRepo = "https://github.com/org/other.git"
	cache := &recordingRepoCache{lookupPath: "/cache/org/repo.git"}
	workDir := t.TempDir()
	d := newRepoCheckoutTestDaemonWithRepos(t, workspaceID, []string{prRepo, otherRepo}, workDir, cache)
	d.registerActiveRepoCheckoutTask("mat_repo_checkout_test", activeRepoCheckoutTask{
		WorkspaceID: workspaceID, TaskID: "task-1", AgentID: "agent-1", AgentName: "Test Agent", WorkDir: workDir,
		IntakeRun: true, PinnedBranch: "feature/pr-head", PinnedRepo: "github.com/org/repo",
	})

	for url, want := range map[string]int{prRepo: http.StatusOK, otherRepo: http.StatusForbidden} {
		cache.params = nil
		rec := httptest.NewRecorder()
		body := strings.NewReader(`{"url":"` + url + `","workspace_id":"` + workspaceID + `","workdir":"` + workDir + `","task_id":"task-1"}`)
		d.repoCheckoutHandler().ServeHTTP(rec, authorizedRepoCheckoutRequest(body))
		if rec.Code != want {
			t.Fatalf("checkout of %s: got %d, want %d: %s", url, rec.Code, want, rec.Body.String())
		}
		if want == http.StatusForbidden && len(cache.params) != 0 {
			t.Fatalf("a refused checkout of %s reached the cache: %+v", url, cache.params)
		}
	}
}

func TestPinAllowsOnlyThePRRepository(t *testing.T) {
	t.Parallel()
	const pin = "github.com/org/repo"
	for url, want := range map[string]bool{
		"https://github.com/org/repo.git":   true,
		"https://github.com/Org/Repo":       true,
		"git@github.com:org/repo.git":       true,
		"https://github.com/org/other.git":  false,
		"https://gitlab.com/org/repo.git":   false,
		"https://github.com/other-org/repo": false,
		"":                                  false,
	} {
		if got := pinAllowsRepo(pin, url); got != want {
			t.Errorf("pinAllowsRepo(%q, %q) = %v, want %v", pin, url, got, want)
		}
	}
	if pinAllowsRepo("", "https://github.com/org/repo.git") {
		t.Error("empty pin allowed a repository")
	}
}

func TestRepoCheckoutOfUnresolvedIntakeRunFailsClosed(t *testing.T) {
	t.Parallel()
	const workspaceID = "ws-checkout"
	const repoURL = "https://github.com/org/repo.git"
	cache := &recordingRepoCache{lookupPath: "/cache/org/repo.git"}
	workDir := t.TempDir()
	d := newRepoCheckoutTestDaemon(t, workspaceID, repoURL, workDir, cache)
	d.registerActiveRepoCheckoutTask("mat_repo_checkout_test", activeRepoCheckoutTask{
		WorkspaceID: workspaceID, TaskID: "task-1", AgentID: "agent-1", AgentName: "Test Agent", WorkDir: workDir,
		IntakeRun: true, // fork PR or missing head ref: no pin resolved
	})

	rec := httptest.NewRecorder()
	body := strings.NewReader(`{"url":"` + repoURL + `","workspace_id":"` + workspaceID + `","workdir":"` + workDir + `","task_id":"task-1"}`)
	d.repoCheckoutHandler().ServeHTTP(rec, authorizedRepoCheckoutRequest(body))

	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	// A branch without its repository is just as unresolved.
	d.registerActiveRepoCheckoutTask("mat_repo_checkout_test", activeRepoCheckoutTask{
		WorkspaceID: workspaceID, TaskID: "task-1", AgentID: "agent-1", AgentName: "Test Agent", WorkDir: workDir,
		IntakeRun: true, PinnedBranch: "feature/pr-head",
	})
	rec = httptest.NewRecorder()
	body = strings.NewReader(`{"url":"` + repoURL + `","workspace_id":"` + workspaceID + `","workdir":"` + workDir + `","task_id":"task-1"}`)
	d.repoCheckoutHandler().ServeHTTP(rec, authorizedRepoCheckoutRequest(body))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("branch without repository: expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestTaskDecodesIntakePin(t *testing.T) {
	t.Parallel()
	var task Task
	if err := json.Unmarshal([]byte(`{"id":"t","intake_run":true,"pinned_branch":"feature/pr-head","pinned_repo":"github.com/org/repo"}`), &task); err != nil {
		t.Fatal(err)
	}
	if !task.IntakeRun || task.PinnedBranch != "feature/pr-head" || task.PinnedRepo != "github.com/org/repo" {
		t.Fatalf("task = %+v", task)
	}
}

// Same-issue PR continuation (CHE-12232): the claim pin applies only to the
// pinned repository, only to an agent head ref, and never to an intake run.
func TestContinuesPR(t *testing.T) {
	t.Parallel()
	const repoURL = "https://github.com/acme/widget.git"
	base := Task{Agent: &AgentData{}, ContinuePR: true, PinnedBranch: "agent/author/che-1-abc", PinnedRepo: "github.com/acme/widget"}
	cases := []struct {
		name   string
		mutate func(*Task)
		url    string
		want   bool
	}{
		{"pinned repo and agent branch", func(*Task) {}, repoURL, true},
		{"other repo keeps the task branch", func(*Task) {}, "https://github.com/acme/other.git", false},
		{"no continuation flag", func(t *Task) { t.ContinuePR = false }, repoURL, false},
		{"intake run uses the intake pin", func(t *Task) { t.IntakeRun = true }, repoURL, false},
		{"default branch", func(t *Task) { t.PinnedBranch = "main" }, repoURL, false},
		{"human branch", func(t *Task) { t.PinnedBranch = "feature/x" }, repoURL, false},
		{"malformed branch", func(t *Task) { t.PinnedBranch = "agent/a..b" }, repoURL, false},
		{"no repo", func(t *Task) { t.PinnedRepo = "" }, repoURL, false},
	}
	for _, c := range cases {
		task := base
		c.mutate(&task)
		if got := newActiveRepoCheckoutTask(task, "/w").continuesPR(c.url); got != c.want {
			t.Errorf("%s: continuesPR = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestTaskDecodesContinuationPin(t *testing.T) {
	t.Parallel()
	var task Task
	if err := json.Unmarshal([]byte(`{"id":"t","continue_pr":true,"pinned_branch":"agent/a/che-1-abc","pinned_repo":"github.com/org/repo"}`), &task); err != nil {
		t.Fatal(err)
	}
	if task.IntakeRun || !task.ContinuePR || task.PinnedBranch != "agent/a/che-1-abc" || task.PinnedRepo != "github.com/org/repo" {
		t.Fatalf("task = %+v", task)
	}
}

// A claimed continuation run reaches the real checkout handler: the existing PR
// branch is what the cache checks out (and so what the broker pins), whatever
// ref the request names. Another repository, and a run with no continuation
// flag, keep the ordinary task branch.
func TestRepoCheckoutOfContinuationRunUsesPRBranch(t *testing.T) {
	t.Parallel()
	const workspaceID = "ws-checkout"
	const prRepo = "https://github.com/org/repo.git"
	const otherRepo = "https://github.com/org/other.git"
	const prBranch = "agent/author/che-1-abc123"
	for _, c := range []struct {
		name       string
		url        string
		continuePR bool
		wantBranch string
	}{
		{"pinned repo continues the PR", prRepo, true, prBranch},
		{"other repo keeps the task branch", otherRepo, true, ""},
		{"no continuation flag", prRepo, false, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			cache := &recordingRepoCache{lookupPath: "/cache/org/repo.git"}
			workDir := t.TempDir()
			d := newRepoCheckoutTestDaemonWithRepos(t, workspaceID, []string{prRepo, otherRepo}, workDir, cache)
			// The claim's Task is what registers the checkout, so the claim
			// fields must survive that copy.
			d.registerActiveRepoCheckoutTask("mat_repo_checkout_test", newActiveRepoCheckoutTask(Task{
				ID: "task-1", WorkspaceID: workspaceID, Agent: &AgentData{ID: "agent-1", Name: "Test Agent"},
				ContinuePR: c.continuePR, PinnedBranch: prBranch, PinnedRepo: "github.com/org/repo",
			}, workDir))

			rec := httptest.NewRecorder()
			body := strings.NewReader(`{"url":"` + c.url + `","workspace_id":"` + workspaceID + `","workdir":"` + workDir + `","task_id":"task-1","ref":"someone-else:main"}`)
			d.repoCheckoutHandler().ServeHTTP(rec, authorizedRepoCheckoutRequest(body))
			if rec.Code != http.StatusOK {
				t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
			}
			got := cache.lastCreateParams()
			if got.Branch != c.wantBranch {
				t.Fatalf("CreateWorktree Branch=%q, want %q", got.Branch, c.wantBranch)
			}
			if c.wantBranch != "" && got.Ref != c.wantBranch {
				t.Fatalf("CreateWorktree Ref=%q, want %q", got.Ref, c.wantBranch)
			}
		})
	}
}

func TestSameIssueRefBranch(t *testing.T) {
	cases := []struct {
		ref, issue, want string
	}{
		{"agent/other/che-12264-abc123", "CHE-12264", "agent/other/che-12264-abc123"},
		{"origin/agent/other/che-12264-abc123", "CHE-12264", "agent/other/che-12264-abc123"},
		{"refs/heads/agent/other/che-12264-abc123", "CHE-12264", "agent/other/che-12264-abc123"},
		{"refs/remotes/origin/agent/other/che-12264-abc123", "CHE-12264", "agent/other/che-12264-abc123"},
		{" agent/other/che-12264-abc123 ", "CHE-12264", "agent/other/che-12264-abc123"},
		{"agent/other/che-12265-abc123", "CHE-12264", ""},
		{"main", "CHE-12264", ""},
		{"origin/main", "CHE-12264", ""},
		{"v1.0.0", "CHE-12264", ""},
		{"0123456789abcdef0123456789abcdef01234567", "CHE-12264", ""},
		{"agent/other/che-12264-abc123", "", ""},
		{"", "CHE-12264", ""},
		{"agent/other/che-12264-abc..123", "CHE-12264", ""},
	}
	for _, c := range cases {
		if got := sameIssueRefBranch(c.ref, c.issue); got != c.want {
			t.Errorf("sameIssueRefBranch(%q, %q) = %q, want %q", c.ref, c.issue, got, c.want)
		}
	}
}

// `checkout --ref <task branch of this run's issue>` continues that branch in
// place, by any agent, so the broker pins it and pushes reach its open PR. A
// ref outside the issue keeps the ordinary task branch.
func TestRepoCheckoutRefOfSameIssueBranchPinsIt(t *testing.T) {
	t.Parallel()
	const workspaceID = "ws-checkout"
	const repo = "https://github.com/org/repo.git"
	for _, c := range []struct {
		name, ref, wantBranch string
	}{
		{"another agent's branch of the issue", "agent/other-agent/che-12264-abc123", "agent/other-agent/che-12264-abc123"},
		{"remote-tracking form", "origin/agent/other-agent/che-12264-abc123", "agent/other-agent/che-12264-abc123"},
		{"branch of another issue", "agent/other-agent/che-12265-abc123", ""},
		{"default branch", "main", ""},
		{"fork-style ref", "someone-else:agent/x/che-12264-abc123", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			cache := &recordingRepoCache{lookupPath: "/cache/org/repo.git"}
			workDir := t.TempDir()
			d := newRepoCheckoutTestDaemonWithRepos(t, workspaceID, []string{repo}, workDir, cache)
			d.registerActiveRepoCheckoutTask("mat_repo_checkout_test", newActiveRepoCheckoutTask(Task{
				ID: "task-1", WorkspaceID: workspaceID, IssueIdentifier: "CHE-12264", Agent: &AgentData{ID: "agent-1", Name: "Test Agent"},
			}, workDir))

			rec := httptest.NewRecorder()
			body := strings.NewReader(`{"url":"` + repo + `","workspace_id":"` + workspaceID + `","workdir":"` + workDir + `","task_id":"task-1","ref":"` + c.ref + `"}`)
			d.repoCheckoutHandler().ServeHTTP(rec, authorizedRepoCheckoutRequest(body))
			if rec.Code != http.StatusOK {
				t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
			}
			got := cache.lastCreateParams()
			if got.Branch != c.wantBranch {
				t.Fatalf("CreateWorktree Branch=%q, want %q", got.Branch, c.wantBranch)
			}
			if c.wantBranch != "" && got.Ref != c.wantBranch {
				t.Fatalf("CreateWorktree Ref=%q, want %q", got.Ref, c.wantBranch)
			}
		})
	}
}
