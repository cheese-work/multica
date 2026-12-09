package handler

import (
	"context"
	"testing"
	"time"
)

func steerCount(t *testing.T, taskID string) int {
	t.Helper()
	var n int
	if err := testPool.QueryRow(context.Background(),
		`SELECT count(*) FROM task_supplement s JOIN comment c ON c.id = s.comment_id
		 WHERE s.task_id = $1 AND c.author_type = 'system'`, taskID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func machineOf(t *testing.T, f supplementFixture, daemonID string) CycleMachine {
	t.Helper()
	dbfx.Exec(t, `UPDATE agent_runtime SET daemon_id = $2 WHERE id = $1`, f.runtimeID, daemonID)
	rt, err := testHandler.Queries.GetAgentRuntime(context.Background(), parseUUID(f.runtimeID))
	if err != nil {
		t.Fatal(err)
	}
	return CycleMachine{OwnerID: machineOwnerID(rt), DaemonID: daemonID, WorkspaceID: rt.WorkspaceID}
}

func TestSteerMachineGracefulStopSteersRunningTurnOnce(t *testing.T) {
	f := newSupplementFixture(t, "claude", "running", true)
	m := machineOf(t, f, "steer-drain-1")
	dbfx.Cleanup(t, `DELETE FROM comment WHERE issue_id = $1 AND author_type = 'system'`, f.issueID)

	if n := testHandler.SteerMachineGracefulStop(context.Background(), m.OwnerID, m.DaemonID, "draining"); n != 1 {
		t.Fatalf("first call steered %d turns, want 1", n)
	}
	if n := testHandler.SteerMachineGracefulStop(context.Background(), m.OwnerID, m.DaemonID, "draining"); n != 0 {
		t.Fatalf("repeat call steered %d turns, want 0 (idempotent)", n)
	}
	if got := steerCount(t, f.taskID); got != 1 {
		t.Fatalf("steering messages = %d, want exactly 1", got)
	}
}

func TestSteerMachineGracefulStopSkipsNonSupplementable(t *testing.T) {
	f := newSupplementFixture(t, "claude", "running", false) // no negotiated capability
	m := machineOf(t, f, "steer-drain-2")
	if n := testHandler.SteerMachineGracefulStop(context.Background(), m.OwnerID, m.DaemonID, "draining"); n != 0 {
		t.Fatalf("steered %d non-supplementable turns, want 0", n)
	}
	if got := steerCount(t, f.taskID); got != 0 {
		t.Fatalf("steering messages = %d, want 0", got)
	}
}

func TestSteerMachineGracefulStopDisabledByZeroGrace(t *testing.T) {
	t.Setenv(gracefulGraceEnv, "0s")
	f := newSupplementFixture(t, "claude", "running", true)
	m := machineOf(t, f, "steer-drain-3")
	if n := testHandler.SteerMachineGracefulStop(context.Background(), m.OwnerID, m.DaemonID, "draining"); n != 0 {
		t.Fatalf("steered %d with grace 0s, want 0", n)
	}
}

func TestOpenCycleSteersRunningTurns(t *testing.T) {
	f := newSupplementFixture(t, "claude", "running", true)
	m := machineOf(t, f, "steer-drain-4")
	dbfx.Cleanup(t, `DELETE FROM daemon_update_cycle WHERE daemon_id = $1`, m.DaemonID)
	dbfx.Cleanup(t, `DELETE FROM daemon_pause WHERE daemon_id = $1`, m.DaemonID)
	c, err := testHandler.OpenCycle(context.Background(), m, time.Now().Truncate(time.Millisecond), 30*time.Minute)
	if err != nil || c.State != "draining" {
		t.Fatalf("OpenCycle = %q, %v; want draining", c.State, err)
	}
	if got := steerCount(t, f.taskID); got != 1 {
		t.Fatalf("steering messages after drain = %d, want 1", got)
	}
}
