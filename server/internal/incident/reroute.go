package incident

import (
	"slices"
	"sort"
)

// Reroute and retry planning for an open incident (CHE-10030). Pure logic: the
// caller loads agents and work, applies the plan with the existing queue
// primitives, and never retries a run that a native retry already owns.

const (
	RoleAuthor = "author"
	RoleReview = "review"
)

// Reasons a piece of work is not moved or retried. They are shown to people.
const (
	WaitReviewKept  = "review step: kept queued, never moved or self-reviewed while the incident is open"
	WaitNoHealthy   = "no healthy agent with free slots, the same skills and a lab outside the incident"
	WaitSkillsOrLab = "no candidate keeps the same skills and review independence"
)

// authorSteps are the issue statuses whose work is authoring. Any other step
// (review, decision, merge, acceptance, block) is not an author step.
var authorSteps = []string{"todo", "in_progress", "investigating"}

// RoleOfStep maps an issue status or workflow step to a work role. Only the
// known author steps are authoring: every other step is handled as a review so
// the incident loop never moves work whose independence rules it cannot see.
func RoleOfStep(step string) string {
	if slices.Contains(authorSteps, step) {
		return RoleAuthor
	}
	return RoleReview
}

// Work is one issue whose live run sits on an affected agent: a queued run, or
// a failed run of the incident class with no successor.
type Work struct {
	IssueID string
	AgentID string // the affected agent that holds the work
	Role    string
	// Status is the issue step the plan was made for. The move runs only while the issue is still there.
	Status string
	// Skills the holder has. A candidate must have all of them.
	Skills []string
	// OwnerID is the holder's owner, used for private candidates.
	OwnerID string
	// Queued: a queued run moves with its task. Otherwise a failed run is
	// started again on the new agent.
	Queued bool
	TaskID string
}

// Candidate is an agent that could take work over.
type Candidate struct {
	ID        string
	Lab       string
	Skills    []string
	FreeSlots int
	// Healthy: not archived or paused, runtime online, no provider hold or breaker.
	Healthy bool
	// Public: any member may invoke it. A private candidate takes only work of its owner's agents.
	Public  bool
	OwnerID string
}

// Move hands one piece of author work to another agent.
type Move struct {
	Work
	To string
}

// Wait is work that stays where it is, with the reason shown on the issue.
type Wait struct {
	Work
	Reason string
}

type ReroutePlan struct {
	Moves []Move
	Waits []Wait
}

// PlanReroute decides, for each piece of work on an affected agent, whether an
// author run moves to a healthy agent or waits. affected is the set of agents
// that failed in the incident. Labs of affected agents are down, so no work moves
// to them. Review work always waits: moving it needs the reviewer-independence
// check at step entry, which the incident loop does not repeat.
func PlanReroute(work []Work, candidates []Candidate, affected Incident, affectedLabs []string) ReroutePlan {
	down := map[string]bool{}
	for _, a := range affected.Agents {
		down[a] = true
	}
	labDown := map[string]bool{}
	for _, l := range affectedLabs {
		labDown[l] = true
	}
	pool := make([]Candidate, 0, len(candidates))
	for _, c := range candidates {
		if c.Healthy && !down[c.ID] && !labDown[c.Lab] && c.Lab != "" && c.FreeSlots > 0 {
			pool = append(pool, c)
		}
	}
	// Most free slots first, then ID: the same input always gives the same plan.
	byFreeSlots := func() {
		sort.SliceStable(pool, func(i, j int) bool {
			if pool[i].FreeSlots != pool[j].FreeSlots {
				return pool[i].FreeSlots > pool[j].FreeSlots
			}
			return pool[i].ID < pool[j].ID
		})
	}
	byFreeSlots()
	sorted := slices.Clone(work)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].IssueID < sorted[j].IssueID })

	var plan ReroutePlan
	for _, w := range sorted {
		if w.Role != RoleAuthor {
			plan.Waits = append(plan.Waits, Wait{Work: w, Reason: WaitReviewKept})
			continue
		}
		idx := -1
		for i, c := range pool {
			if c.FreeSlots > 0 && covers(c.Skills, w.Skills) && (c.Public || (c.OwnerID != "" && c.OwnerID == w.OwnerID)) {
				idx = i
				break
			}
		}
		if idx < 0 {
			reason := WaitNoHealthy
			if len(pool) > 0 {
				reason = WaitSkillsOrLab
			}
			plan.Waits = append(plan.Waits, Wait{Work: w, Reason: reason})
			continue
		}
		plan.Moves = append(plan.Moves, Move{Work: w, To: pool[idx].ID})
		pool[idx].FreeSlots--
		byFreeSlots()
	}
	return plan
}

func covers(have, need []string) bool {
	for _, n := range need {
		if !slices.Contains(have, n) {
			return false
		}
	}
	return true
}
