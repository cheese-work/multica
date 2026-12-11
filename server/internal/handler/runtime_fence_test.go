package handler

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// sqlRawFence matches a claim or recovery predicate that compares an agent's
// runtime with a task's runtime directly, instead of calling agent_may_run_on.
var sqlRawFence = regexp.MustCompile(`\b(a|agent)\.runtime_id\s*=\s*(atq|t|task)\.runtime_id\b`)

// goRawFence matches the Go equivalent of the same comparison.
var goRawFence = regexp.MustCompile(`\b(agent|a)\.RuntimeID\s*!=\s*task\.RuntimeID\b`)

// TestNoRawRuntimeFence fails while any query or handler still compares an
// agent's runtime with a task's runtime inline. Every such check must go
// through agent_may_run_on (SQL) or AgentMayRunOn (Go), so the pool branch
// lands in one place. Comment lines are ignored.
func TestNoRawRuntimeFence(t *testing.T) {
	var hits []string

	sqlFiles, err := filepath.Glob("../../pkg/db/queries/*.sql")
	if err != nil || len(sqlFiles) == 0 {
		t.Fatalf("glob queries: %v (matched %d files)", err, len(sqlFiles))
	}
	for _, path := range sqlFiles {
		hits = append(hits, scanFenceFile(t, path, "--", sqlRawFence)...)
	}

	goFiles, err := filepath.Glob("*.go")
	if err != nil || len(goFiles) == 0 {
		t.Fatalf("glob handler: %v (matched %d files)", err, len(goFiles))
	}
	for _, path := range goFiles {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		hits = append(hits, scanFenceFile(t, path, "//", goRawFence)...)
	}

	if len(hits) > 0 {
		t.Fatalf("%d raw runtime fence site(s); route them through agent_may_run_on / AgentMayRunOn:\n%s",
			len(hits), strings.Join(hits, "\n"))
	}
}

func scanFenceFile(t *testing.T, path, commentPrefix string, re *regexp.Regexp) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var hits []string
	for i, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), commentPrefix) {
			continue
		}
		if re.MatchString(line) {
			hits = append(hits, filepath.ToSlash(path)+":"+strconv.Itoa(i+1)+": "+strings.TrimSpace(line))
		}
	}
	return hits
}

// TestFenceLegacyEquivalence pins the legacy branch of the shared fence:
// agent_may_run_on(task, runtime) and AgentMayRunOn(agent, runtime) must
// agree with the pinned behaviour agent.runtime_id = runtime.
func TestFenceLegacyEquivalence(t *testing.T) {
	agentRuntime := pgtype.UUID{Bytes: [16]byte{1}, Valid: true}
	otherRuntime := pgtype.UUID{Bytes: [16]byte{2}, Valid: true}

	goCases := []struct {
		name    string
		agent   db.Agent
		runtime pgtype.UUID
		want    bool
	}{
		{"same runtime", db.Agent{RuntimeID: agentRuntime}, agentRuntime, true},
		{"other runtime", db.Agent{RuntimeID: agentRuntime}, otherRuntime, false},
		{"agent without runtime", db.Agent{}, agentRuntime, false},
	}
	for _, c := range goCases {
		if got := AgentMayRunOn(c.agent, c.runtime); got != c.want {
			t.Errorf("AgentMayRunOn(%s) = %v, want %v", c.name, got, c.want)
		}
	}

	if testPool == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	agentID, _, _ := privateAgentTestFixture(t)
	var rt string
	if err := testPool.QueryRow(ctx, `SELECT runtime_id::text FROM agent WHERE id = $1`, agentID).Scan(&rt); err != nil {
		t.Fatalf("read fixture agent runtime: %v", err)
	}
	var taskID string
	if err := testPool.QueryRow(ctx,
		`INSERT INTO agent_task_queue (agent_id, runtime_id, status, priority) VALUES ($1, $2, 'queued', 0) RETURNING id::text`,
		agentID, rt).Scan(&taskID); err != nil {
		t.Fatalf("insert fixture task: %v", err)
	}
	t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE id = $1`, taskID) })

	sqlCases := []struct {
		name    string
		taskID  string
		runtime string
		want    bool
	}{
		{"task runtime equals agent runtime", taskID, rt, true},
		{"runtime differs from agent runtime", taskID, "00000000-0000-0000-0000-00000000dead", false},
		{"unknown task", "00000000-0000-0000-0000-00000000beef", rt, false},
	}
	for _, c := range sqlCases {
		var got bool
		if err := testPool.QueryRow(ctx, `SELECT agent_may_run_on($1::uuid, $2::uuid)`, c.taskID, c.runtime).Scan(&got); err != nil {
			t.Fatalf("agent_may_run_on (%s): %v", c.name, err)
		}
		if got != c.want {
			t.Errorf("agent_may_run_on (%s) = %v, want %v", c.name, got, c.want)
		}
	}
}
