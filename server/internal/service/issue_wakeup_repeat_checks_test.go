package service

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
)

// CHE-5136: an agent that registers a second checks_finished rule on a PR head
// whose first rule already fired gets a refusal, not another one-shot run.
func TestWakeupChecksFinishedRepeatOnUnchangedHeadIsRefused(t *testing.T) {
	f, s, issue, agent := conditionFixture(t)
	s.Tasks.PRSnapshotsEnabled = true
	ctx := context.Background()
	member := parseTestUUID(t, f.UserID)
	var pr string
	if err := f.Pool.QueryRow(ctx, `INSERT INTO github_pull_request(workspace_id,installation_id,repo_owner,repo_name,pr_number,title,state,html_url,pr_created_at,pr_updated_at,head_sha,snapshot_head_sha,checks_rollup_state)
		VALUES($1,1,'multica-ai','wakeup-repeat',(extract(epoch from clock_timestamp())*1000)::bigint % 100000,'PR','open','https://example.test/pr',now(),now(),'aaa','aaa','SUCCESS') RETURNING id`, f.WorkspaceID).Scan(&pr); err != nil {
		t.Fatal(err)
	}
	f.Cleanup(t, "DELETE FROM github_pull_request WHERE id=$1", pr)
	f.Cleanup(t, "DELETE FROM issue_pull_request WHERE pull_request_id=$1", pr)
	f.Exec(t, "INSERT INTO issue_pull_request(issue_id,pull_request_id) VALUES($1,$2)", issue, pr)
	runtime := testutil.Raw("(SELECT runtime_id FROM agent WHERE id='" + agent + "')")
	sourceTask := func(agentID string) string {
		return f.Task(t, agentID, testutil.Cols{"issue_id": issue, "status": "running", "runtime_id": runtime})
	}
	rule := func(agentID string) (string, error) {
		src := sourceTask(agentID)
		w, err := s.Create(ctx, issue, member, parseTestUUID(t, src), WakeupInput{AgentID: agentID, Kind: "event", Instruction: "Look at CI",
			Condition: condition(t, map[string]any{"type": "pull_request", "event": "checks_finished"})})
		return util.UUIDToString(w.ID), err
	}

	// A first create is accepted, and it fires: checks finished on head aaa.
	first, err := rule(agent)
	if err != nil {
		t.Fatalf("first create: %v", err)
	}
	wakeTick(t, f, s, parseTestUUID(t, first))
	if n := wakeRuns(t, f, parseTestUUID(t, first)); n != 1 {
		t.Fatalf("first rule started %d runs, want 1", n)
	}

	// Another agent's rule is not affected.
	other := f.privateAgentOwnedBy(t, f.UserID, "other")
	if _, err := rule(other); err != nil {
		t.Fatalf("another agent's create refused: %v", err)
	}

	// The second create on the same head is refused with the exact text.
	_, err = rule(agent)
	want := "head aaa unchanged since the last checks_finished fire; wait for a new head or use --until-status"
	if !errors.Is(err, ErrWakeupHeadUnchanged) || err.Error() != want {
		t.Fatalf("repeat create err = %v, want %q", err, want)
	}
	if n := f.Count(t, "SELECT count(*) FROM issue_wakeup WHERE issue_id=$1", issue); n != 2 {
		t.Fatalf("refusal left %d rules, want 2", n)
	}

	// A pending rerun on the same successful head is a new episode.
	f.Exec(t, "UPDATE github_pull_request SET checks_rollup_state='PENDING' WHERE id=$1", pr)
	pending, err := rule(agent)
	if err != nil {
		t.Fatalf("pending rerun refused: %v", err)
	}
	wakeTick(t, f, s, parseTestUUID(t, pending))
	if n := wakeRuns(t, f, parseTestUUID(t, pending)); n != 0 {
		t.Fatalf("pending rerun fired: %d", n)
	}
	f.Exec(t, "UPDATE agent_task_queue SET status='completed',completed_at=now() WHERE context->>'wakeup_id'=$1", first)
	f.Exec(t, "UPDATE github_pull_request SET checks_rollup_state='SUCCESS' WHERE id=$1", pr)
	wakeTick(t, f, s, parseTestUUID(t, pending))
	if n := wakeRuns(t, f, parseTestUUID(t, pending)); n != 1 {
		t.Fatalf("finished rerun fired %d times", n)
	}

	// A new head is accepted.
	f.Exec(t, "UPDATE github_pull_request SET head_sha='bbb',snapshot_head_sha='bbb' WHERE id=$1", pr)
	if _, err := rule(agent); err != nil {
		t.Fatalf("create after a new head: %v", err)
	}
}

func TestWakeupChecksFinishedRepeatIgnoresSupersededClosedPR(t *testing.T) {
	f, s, issue, agent := conditionFixture(t)
	s.Tasks.PRSnapshotsEnabled = true
	ctx := context.Background()
	member := parseTestUUID(t, f.UserID)

	insertPR := func(repo, state, head, checks string) string {
		var id string
		if err := f.Pool.QueryRow(ctx, `INSERT INTO github_pull_request(workspace_id,installation_id,repo_owner,repo_name,pr_number,title,state,html_url,pr_created_at,pr_updated_at,head_sha,snapshot_head_sha,checks_rollup_state)
			VALUES($1,1,'fixture',$2,(extract(epoch from clock_timestamp())*1000)::bigint % 100000,'PR',$3,'https://example.test/pr',now(),now(),$4,$4,$5) RETURNING id`,
			f.WorkspaceID, repo, state, head, checks).Scan(&id); err != nil {
			t.Fatal(err)
		}
		f.Cleanup(t, "DELETE FROM github_pull_request WHERE id=$1", id)
		f.Cleanup(t, "DELETE FROM issue_pull_request WHERE pull_request_id=$1", id)
		f.Exec(t, "INSERT INTO issue_pull_request(issue_id,pull_request_id) VALUES($1,$2)", issue, id)
		return id
	}
	insertPR("superseded", "closed", "f1d84678", "SUCCESS")
	replacement := insertPR("replacement", "draft", "55e5f13f", "PENDING")

	runtime := testutil.Raw("(SELECT runtime_id FROM agent WHERE id='" + agent + "')")
	create := func() (string, error) {
		src := f.Task(t, agent, testutil.Cols{"issue_id": issue, "status": "running", "runtime_id": runtime})
		w, err := s.Create(ctx, issue, member, parseTestUUID(t, src), WakeupInput{
			AgentID: agent, Kind: "event", Instruction: "Look at CI",
			Condition: condition(t, map[string]any{"type": "pull_request", "event": "checks_finished"}),
		})
		return util.UUIDToString(w.ID), err
	}

	first, err := create()
	if err != nil {
		t.Fatalf("first create: %v", err)
	}
	got := wakeTick(t, f, s, parseTestUUID(t, first))
	if n := wakeRuns(t, f, parseTestUUID(t, first)); n != 0 || !got.Enabled {
		t.Fatalf("closed superseded PR misfired while replacement is pending: runs=%d enabled=%t", n, got.Enabled)
	}

	f.Exec(t, "UPDATE github_pull_request SET checks_rollup_state='SUCCESS' WHERE id=$1", replacement)
	got = wakeTick(t, f, s, parseTestUUID(t, first))
	if n := wakeRuns(t, f, parseTestUUID(t, first)); n != 1 || got.Enabled {
		t.Fatalf("replacement PR finishing checks: runs=%d enabled=%t, want 1 and disabled", n, got.Enabled)
	}
	task, err := f.q.GetAgentTask(ctx, got.LastTaskID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(task.HandoffNote.String, "f1d84678") || !strings.Contains(task.HandoffNote.String, "55e5f13f") {
		t.Fatalf("handoff note must report only replacement PR: %s", task.HandoffNote.String)
	}

	// Repeat registration on unchanged open head 55e5f13f must still be refused despite the closed PR.
	_, err = create()
	want := "head 55e5f13f unchanged since the last checks_finished fire; wait for a new head or use --until-status"
	if !errors.Is(err, ErrWakeupHeadUnchanged) || err.Error() != want {
		t.Fatalf("repeat create err = %v, want %q", err, want)
	}
}

func TestWakeupChecksFinishedRepeatAfterFailure(t *testing.T) {
	for _, outcome := range []string{"FAILURE", "ERROR"} {
		t.Run(outcome, func(t *testing.T) {
			f, s, issue, agent := conditionFixture(t)
			s.Tasks.PRSnapshotsEnabled = true
			ctx := context.Background()
			var pr string
			if err := f.Pool.QueryRow(ctx, `INSERT INTO github_pull_request(workspace_id,installation_id,repo_owner,repo_name,pr_number,title,state,html_url,pr_created_at,pr_updated_at,head_sha,snapshot_head_sha,checks_rollup_state)
				VALUES($1,1,'fixture','rerun',(extract(epoch from clock_timestamp())*1000)::bigint % 100000,'PR','open','https://example.test/pr',now(),now(),'aaa','aaa',$2) RETURNING id`, f.WorkspaceID, outcome).Scan(&pr); err != nil {
				t.Fatal(err)
			}
			f.Cleanup(t, "DELETE FROM github_pull_request WHERE id=$1", pr)
			f.Cleanup(t, "DELETE FROM issue_pull_request WHERE pull_request_id=$1", pr)
			f.Exec(t, "INSERT INTO issue_pull_request(issue_id,pull_request_id) VALUES($1,$2)", issue, pr)
			// A different PR can share the head while its checks have succeeded.
			var greenPR string
			if err := f.Pool.QueryRow(ctx, `INSERT INTO github_pull_request(workspace_id,installation_id,repo_owner,repo_name,pr_number,title,state,html_url,pr_created_at,pr_updated_at,head_sha,snapshot_head_sha,checks_rollup_state)
				VALUES($1,1,'fixture','green',(extract(epoch from clock_timestamp())*1000)::bigint % 100000,'PR','open','https://example.test/green',now(),now(),'aaa','aaa','SUCCESS') RETURNING id`, f.WorkspaceID).Scan(&greenPR); err != nil {
				t.Fatal(err)
			}
			f.Cleanup(t, "DELETE FROM github_pull_request WHERE id=$1", greenPR)
			f.Cleanup(t, "DELETE FROM issue_pull_request WHERE pull_request_id=$1", greenPR)
			f.Exec(t, "INSERT INTO issue_pull_request(issue_id,pull_request_id) VALUES($1,$2)", issue, greenPR)
			runtime := testutil.Raw("(SELECT runtime_id FROM agent WHERE id='" + agent + "')")
			create := func() string {
				src := f.Task(t, agent, testutil.Cols{"issue_id": issue, "status": "running", "runtime_id": runtime})
				w, err := s.Create(ctx, issue, parseTestUUID(t, f.UserID), parseTestUUID(t, src), WakeupInput{AgentID: agent, Kind: "event", Instruction: "Check CI", Condition: condition(t, map[string]any{"type": "pull_request", "event": "checks_finished"})})
				if err != nil {
					t.Fatal(err)
				}
				return util.UUIDToString(w.ID)
			}
			first := create()
			wakeTick(t, f, s, parseTestUUID(t, first))
			if n := wakeRuns(t, f, parseTestUUID(t, first)); n != 1 {
				t.Fatalf("first fire: %d", n)
			}
			second := create()
			wakeTick(t, f, s, parseTestUUID(t, second))
			if n := wakeRuns(t, f, parseTestUUID(t, second)); n != 0 {
				t.Fatalf("stale result fired: %d", n)
			}
			f.Exec(t, "UPDATE agent_task_queue SET status='completed',completed_at=now() WHERE context->>'wakeup_id'=$1", first)
			f.Exec(t, "UPDATE github_pull_request SET checks_rollup_state='SUCCESS' WHERE id=$1", pr)
			wakeTick(t, f, s, parseTestUUID(t, second))
			if n := wakeRuns(t, f, parseTestUUID(t, second)); n != 1 {
				t.Fatalf("rerun completion: %d", n)
			}
		})
	}
}
