package scheduler

import (
	"context"
	"errors"
	"testing"
	"time"
)

type fakeIdleGuard struct {
	on                       bool
	onErr                    error
	legacyCalls, minuteCalls int
}

func (f *fakeIdleGuard) SweepIdleStartedIssues(context.Context) error  { f.legacyCalls++; return nil }
func (f *fakeIdleGuard) SweepStepWatchdogMinute(context.Context) error { f.minuteCalls++; return nil }
func (f *fakeIdleGuard) StepWatchdogOn(context.Context) (bool, error)  { return f.on, f.onErr }

func at(h, m, s int) time.Time { return time.Date(2026, 12, 15, h, m, s, 0, time.UTC) }

func TestIdleStartedGuardPlans(t *testing.T) {
	cases := []struct {
		name string
		on   bool
		err  error
		now  time.Time
		want []time.Time
	}{
		{"off keeps the legacy slot only", false, nil, at(10, 7, 30), []time.Time{at(10, 5, 0)}},
		{"on adds the current minute first", true, nil, at(10, 7, 30), []time.Time{at(10, 7, 0), at(10, 5, 0)}},
		{"on at a five-minute boundary offers one slot", true, nil, at(10, 10, 12), []time.Time{at(10, 10, 0)}},
		{"settings read error offers the legacy slot only", true, errors.New("db down"), at(10, 7, 30), []time.Time{at(10, 5, 0)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			guard := &fakeIdleGuard{on: tc.on, onErr: tc.err}
			got, err := idleStartedGuardPlans(guard)(context.Background(), ScopeGlobal, tc.now, LatestPlanInfo{})
			if err != nil {
				t.Fatalf("plans: %v", err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("plans = %v, want %v", got, tc.want)
			}
			for i := range got {
				if !got[i].Equal(tc.want[i]) {
					t.Fatalf("plans = %v, want %v", got, tc.want)
				}
			}
		})
	}
}

func TestIdleStartedGuardJobRoutesBySlot(t *testing.T) {
	guard := &fakeIdleGuard{}
	job := IdleStartedGuardJob(guard)
	if err := job.validate(); err != nil {
		t.Fatalf("job spec invalid: %v", err)
	}
	if _, err := job.Handler(context.Background(), HandlerInput{PlanTime: at(10, 5, 0)}); err != nil {
		t.Fatal(err)
	}
	if _, err := job.Handler(context.Background(), HandlerInput{PlanTime: at(10, 7, 0)}); err != nil {
		t.Fatal(err)
	}
	if guard.legacyCalls != 1 || guard.minuteCalls != 1 {
		t.Fatalf("legacy=%d minute=%d, want 1 and 1: a minute slot must not run the legacy sweep", guard.legacyCalls, guard.minuteCalls)
	}
}
