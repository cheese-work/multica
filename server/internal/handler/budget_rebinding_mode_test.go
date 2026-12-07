package handler

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

// Budget-only rebindings are allowed when the run budget does not block.
func TestBudgetRebindingNonBlockingModes(t *testing.T) {
	for _, mode := range []string{"off", "warn"} {
		for i, path := range rebindPaths() {
			if path.name != "issue project move" && path.name != "issue workflow set" && path.name != "project workflow switch" && path.name != "workflow delete" {
				continue
			}
			t.Run(mode+"/"+path.name, func(t *testing.T) {
				f := newRebindFixture(t, int64(9146000+i))
				setWorkspaceSettings(t, fmt.Sprintf(`{"run_budget":{"mode":%q}}`, mode))
				if path.setup != nil {
					path.setup(t, f)
				}
				res := path.call(t, f, "task_token")
				want := http.StatusOK
				if path.name == "workflow delete" {
					want = http.StatusConflict // Still referenced.
				}
				res.Want(want)
				if want == http.StatusOK {
					var expected string
					switch path.name {
					case "issue project move":
						expected = f.wideProj + "/-"
					case "issue workflow set":
						expected = f.narrowProj + "/" + f.wide
					case "project workflow switch":
						expected = f.wide
					}
					if got := path.state(t, f); got != expected {
						t.Fatalf("binding = %q, want %q", got, expected)
					}
				}
			})
		}
	}
}

func TestBudgetRebindingLaterWindowOff(t *testing.T) {
	f := newRebindFixture(t, 9146100)
	// Keep the cap equal; only the newer budget window widens the binding.
	dbfx.Exec(t, `UPDATE issue_workflow SET max_runs_per_issue = 2, run_budget_since = now() WHERE id = $1`, f.wide)
	setWorkspaceSettings(t, `{"run_budget":{"mode":"off"}}`)
	for _, path := range rebindPaths() {
		if path.name == "issue workflow set" {
			path.call(t, f, "task_token").Want(http.StatusOK)
			if got := path.state(t, f); got != f.narrowProj+"/"+f.wide {
				t.Fatalf("binding = %q, want wide workflow", got)
			}
			return
		}
	}
	t.Fatal("issue workflow set path missing")
}

func TestBudgetRebindingOffStillGatesQuick(t *testing.T) {
	t.Run("issue project", func(t *testing.T) {
		setWorkspaceSettings(t, `{"run_budget":{"mode":"off"}}`)
		TestAgentIssueMoveIntoQuickProjectOpensTheOwnerCard(t)
	})
	t.Run("project workflow", func(t *testing.T) {
		setWorkspaceSettings(t, `{"run_budget":{"mode":"off"}}`)
		TestAgentProjectSwitchToQuickOpensTheOwnerCard(t)
	})
	t.Run("issue workflow", func(t *testing.T) {
		setWorkspaceSettings(t, `{"run_budget":{"mode":"off"}}`)
		f := newEscalateFixture(t)
		id := dbfx.Issue(t, "quick off "+workflowTestSuffix(), testutil.Cols{"status": "in_progress"})
		setIssueOverride(t, id, f.full)
		req := withURLParam(withActorSource(newRequest("PUT", "/api/issues/"+id+"/workflow", map[string]any{"workflow_id": f.quick}), "task_token"), "id", id)
		testutil.Call(t, testHandler.SetIssueWorkflow, req).Want(http.StatusAccepted)
		if got := issueOverride(t, id); got != f.full {
			t.Fatalf("unapproved Quick binding changed to %s", got)
		}
	})
}

func TestBudgetRebindingBlockingModes(t *testing.T) {
	for _, settings := range []string{`{}`, `{"run_budget":{"mode":"block"}}`, `{"run_budget":{"mode":"invalid"}}`} {
		t.Run(settings, func(t *testing.T) {
			setWorkspaceSettings(t, settings)
			TestBudgetRebindingWideningRefusedForNonInteractive(t)
		})
	}
}
