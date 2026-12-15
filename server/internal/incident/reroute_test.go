package incident

import (
	"reflect"
	"testing"
	"time"
)

func cand(id, lab string, free int, skills ...string) Candidate {
	return Candidate{ID: id, Lab: lab, Skills: skills, FreeSlots: free, Healthy: true, Public: true}
}

func work(issue, agent, role string, skills ...string) Work {
	return Work{IssueID: issue, AgentID: agent, Role: role, Skills: skills, Queued: true, TaskID: "t-" + issue}
}

func moveTargets(p ReroutePlan) map[string]string {
	out := map[string]string{}
	for _, m := range p.Moves {
		out[m.IssueID] = m.To
	}
	return out
}

func waitReasons(p ReroutePlan) map[string]string {
	out := map[string]string{}
	for _, w := range p.Waits {
		out[w.IssueID] = w.Reason
	}
	return out
}

// Replay of 25/11 (CHE-9892 history): every X99 Codex agent fails with the concurrency
// error. Author runs move to a healthy Claude agent. The two reviews stay queued because
// the only other lab that may review them is the one that is down.
func TestReplay25NovReroute(t *testing.T) {
	const cc = "Concurrency limit exceeded for account"
	in := Detect([]FailedRun{
		run("1", "CHE-9765", "sol-200k", 0, cc), run("2", "CHE-9766", "luna-2", 2, cc),
		run("3", "CHE-9825", "luna-2", 5, cc), run("4", "CHE-9825", "terra", 8, cc),
		run("5", "CHE-9775", "sol", 12, cc), run("6", "CHE-9755", "luna", 15, cc),
	}, t0.Add(20*time.Minute))[0]
	items := []Work{
		{IssueID: "CHE-9765", AgentID: "sol-200k", Role: RoleAuthor, Queued: true, TaskID: "t1"},
		{IssueID: "CHE-9766", AgentID: "luna-2", Role: RoleAuthor, Queued: false},
		{IssueID: "CHE-9775", AgentID: "sol", Role: RoleAuthor, Queued: false},
		{IssueID: "CHE-9825", AgentID: "luna-2", Role: RoleReview, Queued: true, TaskID: "t4"},
		{IssueID: "CHE-9755", AgentID: "luna", Role: RoleReview, Queued: false},
	}
	candidates := []Candidate{
		cand("sol-200k", "openai", 2), cand("luna-2", "openai", 2), cand("terra", "openai", 2),
		cand("sol", "openai", 2), cand("luna", "openai", 2),
		cand("sonnet-a", "anthropic", 2), cand("sonnet-b", "anthropic", 1),
	}
	plan := PlanReroute(items, candidates, in, []string{"openai"})

	wantMoves := map[string]bool{"CHE-9765": true, "CHE-9766": true, "CHE-9775": true}
	got := moveTargets(plan)
	if len(got) != len(wantMoves) {
		t.Fatalf("moves = %v, want the three author issues", got)
	}
	for issue, to := range got {
		if !wantMoves[issue] || (to != "sonnet-a" && to != "sonnet-b") {
			t.Errorf("issue %s moved to %q", issue, to)
		}
	}
	reasons := waitReasons(plan)
	if len(reasons) != 2 || reasons["CHE-9825"] != WaitReviewKept || reasons["CHE-9755"] != WaitReviewKept {
		t.Errorf("reviews must stay queued with a visible reason, got %v", reasons)
	}
}

func TestPlanRerouteNeverUsesAffectedOrUnhealthy(t *testing.T) {
	in := Incident{Class: ClassConcurrency, Agents: []string{"a"}}
	bad := cand("b", "anthropic", 3)
	bad.Healthy = false
	full := cand("c", "anthropic", 0)
	sameLab := cand("d", "openai", 3)
	plan := PlanReroute([]Work{work("i1", "a", RoleAuthor)}, []Candidate{cand("a", "anthropic", 5), bad, full, sameLab}, in, []string{"openai"})
	if len(plan.Moves) != 0 || waitReasons(plan)["i1"] != WaitNoHealthy {
		t.Fatalf("no candidate qualifies, want a wait: %+v", plan)
	}
}

func TestPlanRerouteSkillsOwnerAndSlots(t *testing.T) {
	in := Incident{Class: ClassRateLimit, Agents: []string{"a"}}
	private := cand("p", "anthropic", 5, "go")
	private.Public, private.OwnerID = false, "owner-1"
	noSkill := cand("n", "anthropic", 5)
	one := cand("o", "google", 1, "go")
	cases := []struct {
		name  string
		work  []Work
		cands []Candidate
		want  map[string]string
	}{
		{"needs skills", []Work{work("i1", "a", RoleAuthor, "go")}, []Candidate{noSkill, one}, map[string]string{"i1": "o"}},
		{"private candidate takes only its owner's work", []Work{{IssueID: "i1", AgentID: "a", Role: RoleAuthor, Skills: []string{"go"}, OwnerID: "owner-2"}}, []Candidate{private}, map[string]string{}},
		{"private candidate takes its owner's work", []Work{{IssueID: "i1", AgentID: "a", Role: RoleAuthor, Skills: []string{"go"}, OwnerID: "owner-1"}}, []Candidate{private}, map[string]string{"i1": "p"}},
		{"free slots run out", []Work{work("i1", "a", RoleAuthor), work("i2", "a", RoleAuthor)}, []Candidate{one}, map[string]string{"i1": "o"}},
	}
	for _, c := range cases {
		if got := moveTargets(PlanReroute(c.work, c.cands, in, nil)); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: moves = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestPlanRerouteSpreadsByFreeSlotsAndIgnoresInputOrder(t *testing.T) {
	in := Incident{Agents: []string{"a"}}
	plan := PlanReroute([]Work{work("i1", "a", RoleAuthor), work("i2", "a", RoleAuthor), work("i3", "a", RoleAuthor)},
		[]Candidate{cand("x", "google", 2), cand("y", "google", 1)}, in, nil)
	if got := moveTargets(plan); !reflect.DeepEqual(got, map[string]string{"i1": "x", "i2": "y", "i3": "x"}) && !reflect.DeepEqual(got, map[string]string{"i1": "x", "i2": "x", "i3": "y"}) {
		t.Errorf("unexpected spread %v", got)
	}
	again := PlanReroute([]Work{work("i3", "a", RoleAuthor), work("i1", "a", RoleAuthor), work("i2", "a", RoleAuthor)},
		[]Candidate{cand("y", "google", 1), cand("x", "google", 2)}, in, nil)
	if !reflect.DeepEqual(moveTargets(plan), moveTargets(again)) {
		t.Errorf("plan depends on input order: %v vs %v", moveTargets(plan), moveTargets(again))
	}
}

func TestRoleOfStep(t *testing.T) {
	for step, want := range map[string]string{
		"in_progress": RoleAuthor, "todo": RoleAuthor, "investigating": RoleAuthor,
		"agent_review": RoleReview, "in_review": RoleReview, "merged": RoleReview, "need_decision": RoleReview, "": RoleReview, "custom": RoleReview,
	} {
		if got := RoleOfStep(step); got != want {
			t.Errorf("RoleOfStep(%q) = %q, want %q", step, got, want)
		}
	}
}
