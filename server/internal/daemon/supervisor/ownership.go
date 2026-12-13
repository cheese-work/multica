package supervisor

import (
	"errors"
	"fmt"
	"sort"
	"sync"
)

// ControlSignalKind names a server hint that concerns one running task.
type ControlSignalKind string

const (
	// SignalTaskTerminal asks the task's watcher to re-check its server status
	// (cancellation or another terminal transition).
	SignalTaskTerminal ControlSignalKind = "task_terminal"
	// SignalTaskSupplement asks the task's supplement loop to claim new input
	// (steering).
	SignalTaskSupplement ControlSignalKind = "task_supplement"
)

// ControlSignal is a per-task hint routed to the generation that owns the task.
type ControlSignal struct {
	Kind   ControlSignalKind `json:"kind"`
	TaskID string            `json:"task_id"`
}

// OwnershipFacts is what a worker generation publishes about itself. The
// supervisor already knows which tasks and claims a generation holds from the
// admission budget; the facts add what only the worker can vouch for.
type OwnershipFacts struct {
	// Seq increases with every publication; a replayed or older value is refused.
	Seq uint64 `json:"seq"`
	// Complete is false while the worker cannot prove it knows every process and
	// directory it owns (unconfirmed cleanup).
	Complete bool `json:"complete"`
}

// OwnershipUnion is what every other generation holds, as seen by one caller.
type OwnershipUnion struct {
	// Complete means the supervisor can vouch that nothing else is held: every
	// other generation has published complete facts and none has a claim in
	// flight. An incomplete union is never an empty set.
	Complete bool `json:"complete"`
	// Generations lists the other open generations.
	Generations []string `json:"generations,omitempty"`
	// TaskIDs lists the tasks charged to other generations.
	TaskIDs []string `json:"task_ids,omitempty"`
	// ClaimsInFlight counts other generations' reservations that were sent to
	// the server and have not settled; the server may hold tasks for them that
	// no generation has heard of yet.
	ClaimsInFlight int `json:"claims_in_flight,omitempty"`
}

// RouteResult reports where a control signal went.
type RouteResult struct {
	// Local means the caller owns the task and must handle the signal itself.
	Local bool `json:"local,omitempty"`
	// Owner is the generation the signal was addressed to, if another one.
	Owner     string `json:"owner,omitempty"`
	Delivered bool   `json:"delivered,omitempty"`
	Error     string `json:"error,omitempty"`
}

type generationState struct {
	deliver   func(ControlSignal) error
	facts     OwnershipFacts
	published bool
}

// OwnershipRegistry tracks which worker generations are connected, what each
// has published about itself, and how to reach each one. Task and claim
// ownership come from the AdmissionBudget so the two can never disagree.
type OwnershipRegistry struct {
	mu   sync.Mutex
	gens map[string]*generationState
}

func NewOwnershipRegistry() *OwnershipRegistry {
	return &OwnershipRegistry{gens: make(map[string]*generationState)}
}

// Open registers a connected generation. deliver pushes a signal to it and may
// be nil for a generation that cannot receive pushes.
func (r *OwnershipRegistry) Open(genID string, deliver func(ControlSignal) error) {
	if r == nil || genID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gens[genID] = &generationState{deliver: deliver}
}

// Close forgets a generation whose channel is gone.
func (r *OwnershipRegistry) Close(genID string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.gens, genID)
}

// Publish records the generation's own facts.
func (r *OwnershipRegistry) Publish(genID string, facts OwnershipFacts) error {
	if r == nil {
		return errors.New("ownership registry unavailable")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	g, ok := r.gens[genID]
	if !ok {
		return fmt.Errorf("ownership publish from unopened generation %q", genID)
	}
	if g.published && facts.Seq <= g.facts.Seq {
		return fmt.Errorf("%w: got ownership seq %d, last %d", ErrStaleSequence, facts.Seq, g.facts.Seq)
	}
	g.facts = facts
	g.published = true
	return nil
}

// Union reports everything the other generations hold. The budget is read
// while the registry lock is held so a claim cannot settle between the two
// reads and show the same task as both in flight and absent.
func (r *OwnershipRegistry) Union(budget *AdmissionBudget, exclude string) OwnershipUnion {
	u := OwnershipUnion{Complete: true}
	if r == nil {
		return OwnershipUnion{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, g := range r.gens {
		if id == exclude {
			continue
		}
		u.Generations = append(u.Generations, id)
		if !g.published || !g.facts.Complete {
			u.Complete = false
		}
	}
	sort.Strings(u.Generations)
	if budget == nil {
		// Without a budget the supervisor cannot say what a peer holds.
		if len(u.Generations) > 0 {
			u.Complete = false
		}
		return u
	}
	u.TaskIDs, u.ClaimsInFlight = budget.ownedByOthers(exclude)
	if u.ClaimsInFlight > 0 {
		u.Complete = false
	}
	return u
}

// Route delivers sig to the generation that owns its task. A task held by the
// caller stays local; a task nobody holds routes nowhere and the caller drops
// it, exactly as a hint for an unwatched task is dropped today.
func (r *OwnershipRegistry) Route(budget *AdmissionBudget, from string, sig ControlSignal) RouteResult {
	if r == nil || sig.TaskID == "" {
		return RouteResult{}
	}
	owners := budget.taskOwners(sig.TaskID)
	for _, id := range owners {
		if id == from {
			return RouteResult{Local: true}
		}
	}
	if len(owners) == 0 {
		return RouteResult{}
	}
	res := RouteResult{Owner: owners[0]}
	r.mu.Lock()
	var deliver func(ControlSignal) error
	if g := r.gens[res.Owner]; g != nil {
		deliver = g.deliver
	}
	r.mu.Unlock()
	if deliver == nil {
		res.Error = "owner generation unreachable"
		return res
	}
	if err := deliver(sig); err != nil {
		res.Error = err.Error()
		return res
	}
	res.Delivered = true
	return res
}
