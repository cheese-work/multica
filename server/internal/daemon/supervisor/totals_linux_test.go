//go:build linux

package supervisor

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

func int64p(v int64) *int64 { return &v }

func newTotalsSupervisor(t *testing.T) *Supervisor {
	t.Helper()
	sup, err := New(Config{StateDir: t.TempDir(), WorkerBinary: "/bin/true", MaxConcurrentTasks: 8})
	if err != nil {
		t.Fatal(err)
	}
	return sup
}

func openGeneration(t *testing.T, sup *Supervisor, gen string, facts OwnershipFacts) {
	t.Helper()
	if err := sup.Ownership().Open(gen, func(ControlSignal) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := sup.Ownership().Publish(gen, facts); err != nil {
		t.Fatal(err)
	}
}

// Provider sessions are counted by each worker and summed by the supervisor
// across the active worker and the drainers.
func TestTaskTotalsSumRunningTasksAcrossGenerations(t *testing.T) {
	sup := newTotalsSupervisor(t)
	openGeneration(t, sup, "gen-a", OwnershipFacts{Seq: 1, Complete: true, RunningTasks: int64p(2)})
	openGeneration(t, sup, "gen-b", OwnershipFacts{Seq: 1, Complete: true, RunningTasks: int64p(3)})

	got := sup.taskTotals()
	if got["running_task_count"] != int64(5) || got["task_totals_complete"] != true {
		t.Fatalf("totals = %v, want running 5 and complete", got)
	}
}

// A generation that has not reported its count leaves the sum unknown and the
// totals incomplete. It is never counted as zero.
func TestTaskTotalsMissingRunningSampleIsIncomplete(t *testing.T) {
	sup := newTotalsSupervisor(t)
	openGeneration(t, sup, "gen-a", OwnershipFacts{Seq: 1, Complete: true, RunningTasks: int64p(2)})
	openGeneration(t, sup, "gen-b", OwnershipFacts{Seq: 1, Complete: true})

	got := sup.taskTotals()
	if got["running_task_count"] != nil || got["task_totals_complete"] != false {
		t.Fatalf("totals = %v, want unknown running count and incomplete totals", got)
	}
	if n, _ := got["active_task_count"].(int); n < 1 {
		t.Fatalf("active_task_count = %v, want at least 1 while a sample is missing", got["active_task_count"])
	}
}

// The task count and the in-flight claims come from one budget snapshot, so a
// claim that settles while the totals are sampled cannot read as "complete and
// idle": the sample shows the claim, or the task, never neither.
func TestTaskTotalsSettlingClaimNeverReadsCompleteAndIdle(t *testing.T) {
	for i := 0; i < 300; i++ {
		sup := newTotalsSupervisor(t)
		gen := fmt.Sprintf("gen-%d", i)
		openGeneration(t, sup, gen, OwnershipFacts{Seq: 1, Complete: true, RunningTasks: int64p(0)})

		var reserved atomic.Bool
		done := make(chan struct{})
		go func() {
			defer close(done)
			res, ok := sup.Budget().Reserve(gen, 1)
			if !ok {
				return
			}
			reserved.Store(true)
			time.Sleep(time.Duration(i%5) * 20 * time.Microsecond)
			_, _ = sup.Budget().CommitClaim(gen, res.ID, []BudgetTaskSpec{{TaskID: "task"}})
		}()
		for {
			select {
			case <-done:
			default:
			}
			before := reserved.Load()
			got := sup.taskTotals()
			if before && got["task_totals_complete"] == true && got["active_task_count"] == 0 {
				t.Fatalf("iteration %d: a claimed task read as complete and idle: %v", i, got)
			}
			select {
			case <-done:
				if g := sup.taskTotals(); g["active_task_count"] != 1 || g["task_totals_complete"] != true {
					t.Fatalf("settled totals = %v, want one task and complete", g)
				}
				goto next
			default:
			}
		}
	next:
	}
}
