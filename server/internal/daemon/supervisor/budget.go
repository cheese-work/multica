package supervisor

import (
	"errors"
	"fmt"
	"sort"
	"sync"
)

var (
	ErrBudgetExhausted     = errors.New("supervisor budget: capacity exhausted")
	ErrReservationNotFound = errors.New("supervisor budget: reservation not found")
	ErrTaskNotFound        = errors.New("supervisor budget: task not found")
)

type BudgetConfig struct {
	MaxConcurrentTasks int
	ReservedChatSlots  int
	MemoryBudget       int64
	RDefault           int64
}

type BudgetReservation struct {
	ID                 string
	GrantedSlots       int
	MaxNonDMTasks      *int
	MaxConcurrentTasks int
}

type BudgetSnapshot struct {
	MaxConcurrentTasks int
	ReservedChatSlots  int
	ActiveTotal        int
	ActiveNonParked    int
	ActiveNonDM        int
	ReservedSlots      int
	ReservedNonDM      int
	// Reservations counts claims sent to the server that have not settled.
	Reservations int
	ChargedBytes int64
}

type budgetReservationEntry struct {
	id         string
	genID      string
	slots      int
	nonDMSlots int
	memCharge  int64
}

type budgetTaskKey struct {
	genID  string
	taskID string
}

type budgetTaskEntry struct {
	genID     string
	taskID    string
	isNonDM   bool
	parked    bool
	memCharge int64
}

// AdmissionBudget is the supervisor's single shared execution-slot, DM-reserve,
// and memory-charge budget across overlapping worker generations.
type AdmissionBudget struct {
	mu                sync.Mutex
	maxConcurrent     int
	reservedChatSlots int
	memoryBudget      int64
	rDefault          int64
	charged           int64
	seq               uint64
	reservations      map[string]*budgetReservationEntry
	tasks             map[budgetTaskKey]*budgetTaskEntry
}

func NewAdmissionBudget(cfg BudgetConfig) *AdmissionBudget {
	maxC := cfg.MaxConcurrentTasks
	if maxC < 0 {
		maxC = 0
	}
	resChat := cfg.ReservedChatSlots
	if resChat < 0 {
		resChat = 0
	}
	return &AdmissionBudget{
		maxConcurrent:     maxC,
		reservedChatSlots: resChat,
		memoryBudget:      cfg.MemoryBudget,
		rDefault:          cfg.RDefault,
		reservations:      make(map[string]*budgetReservationEntry),
		tasks:             make(map[budgetTaskKey]*budgetTaskEntry),
	}
}

// SetMaxConcurrentTasks updates the live concurrency limit. It never kills
// running tasks; new reservations and resumes are forbidden while active
// non-parked capacity is at or above newMax.
func (b *AdmissionBudget) SetMaxConcurrentTasks(newMax int) error {
	if b == nil {
		return nil
	}
	if newMax < 1 {
		return fmt.Errorf("max_concurrent_tasks must be >= 1, got %d", newMax)
	}
	b.mu.Lock()
	b.maxConcurrent = newMax
	b.mu.Unlock()
	return nil
}

func (b *AdmissionBudget) countsLocked() (activeTotal, activeNonParked, activeNonDM, reservedSlots, reservedNonDM int) {
	for _, t := range b.tasks {
		activeTotal++
		if !t.parked {
			activeNonParked++
		}
		if t.isNonDM {
			activeNonDM++
		}
	}
	for _, r := range b.reservations {
		reservedSlots += r.slots
		reservedNonDM += r.nonDMSlots
	}
	return activeTotal, activeNonParked, activeNonDM, reservedSlots, reservedNonDM
}

func (b *AdmissionBudget) Reserve(genID string, wantSlots int) (BudgetReservation, bool) {
	if b == nil || genID == "" || wantSlots <= 0 {
		return BudgetReservation{}, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	_, activeNonParked, activeNonDM, reservedSlots, reservedNonDM := b.countsLocked()
	availTotal := b.maxConcurrent - (activeNonParked + reservedSlots)
	if availTotal <= 0 {
		return BudgetReservation{}, false
	}
	grant := wantSlots
	if availTotal < grant {
		grant = availTotal
	}
	if b.memoryBudget > 0 && b.rDefault > 0 {
		room := int((b.memoryBudget - b.charged) / b.rDefault)
		if room <= 0 {
			return BudgetReservation{}, false
		}
		if room < grant {
			grant = room
		}
	}

	var maxNonDMPtr *int
	reserveNonDM := 0
	if b.reservedChatSlots > 0 {
		nonDMCap := b.maxConcurrent - b.reservedChatSlots
		if nonDMCap < 0 {
			nonDMCap = 0
		}
		availNonDM := nonDMCap - (activeNonDM + reservedNonDM)
		if availNonDM < 0 {
			availNonDM = 0
		}
		maxNonDMPtr = &availNonDM
		reserveNonDM = grant
		if availNonDM < reserveNonDM {
			reserveNonDM = availNonDM
		}
	}

	b.seq++
	resID := fmt.Sprintf("res-%d", b.seq)
	charge := int64(grant) * b.rDefault
	b.reservations[resID] = &budgetReservationEntry{
		id:         resID,
		genID:      genID,
		slots:      grant,
		nonDMSlots: reserveNonDM,
		memCharge:  charge,
	}
	b.charged += charge

	return BudgetReservation{
		ID:                 resID,
		GrantedSlots:       grant,
		MaxNonDMTasks:      maxNonDMPtr,
		MaxConcurrentTasks: b.maxConcurrent,
	}, true
}

func (b *AdmissionBudget) CommitClaim(genID, resID string, tasks []BudgetTaskSpec) ([]string, error) {
	if b == nil {
		return nil, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	res, ok := b.reservations[resID]
	if !ok || res.genID != genID {
		return nil, ErrReservationNotFound
	}
	delete(b.reservations, resID)
	b.charged -= res.memCharge

	if len(tasks) > res.slots {
		tasks = tasks[:res.slots]
	}
	accepted := make([]string, 0, len(tasks))
	for _, spec := range tasks {
		if spec.TaskID == "" {
			continue
		}
		key := budgetTaskKey{genID: genID, taskID: spec.TaskID}
		if _, exists := b.tasks[key]; exists {
			accepted = append(accepted, spec.TaskID)
			continue
		}
		b.tasks[key] = &budgetTaskEntry{
			genID:     genID,
			taskID:    spec.TaskID,
			isNonDM:   spec.IsNonDM,
			memCharge: b.rDefault,
		}
		b.charged += b.rDefault
		accepted = append(accepted, spec.TaskID)
	}
	return accepted, nil
}

func (b *AdmissionBudget) Abandon(genID, resID string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	res, ok := b.reservations[resID]
	if !ok || res.genID != genID {
		return
	}
	delete(b.reservations, resID)
	b.charged -= res.memCharge
}

func (b *AdmissionBudget) ReserveLocal(genID, taskID string, isNonDM bool) error {
	if b == nil {
		return nil
	}
	if genID == "" || taskID == "" {
		return ErrTaskNotFound
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	key := budgetTaskKey{genID: genID, taskID: taskID}
	if existing, exists := b.tasks[key]; exists && !existing.parked {
		return nil
	}

	_, activeNonParked, activeNonDM, reservedSlots, reservedNonDM := b.countsLocked()
	if activeNonParked+reservedSlots >= b.maxConcurrent {
		return ErrBudgetExhausted
	}
	if b.memoryBudget > 0 && b.rDefault > 0 && b.budgetExceededLocked() {
		return ErrBudgetExhausted
	}
	if isNonDM && b.reservedChatSlots > 0 {
		nonDMCap := b.maxConcurrent - b.reservedChatSlots
		if nonDMCap < 0 {
			nonDMCap = 0
		}
		if activeNonDM+reservedNonDM >= nonDMCap {
			return ErrBudgetExhausted
		}
	}

	b.tasks[key] = &budgetTaskEntry{
		genID:     genID,
		taskID:    taskID,
		isNonDM:   isNonDM,
		memCharge: b.rDefault,
	}
	b.charged += b.rDefault
	return nil
}

func (b *AdmissionBudget) budgetExceededLocked() bool {
	return b.memoryBudget-b.charged < b.rDefault
}

func (b *AdmissionBudget) ParkTask(genID, taskID string) error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	t, ok := b.tasks[budgetTaskKey{genID: genID, taskID: taskID}]
	if !ok {
		return ErrTaskNotFound
	}
	t.parked = true
	return nil
}

func (b *AdmissionBudget) ResumeTask(genID, taskID string) error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	t, ok := b.tasks[budgetTaskKey{genID: genID, taskID: taskID}]
	if !ok {
		return ErrTaskNotFound
	}
	if !t.parked {
		return nil
	}
	_, activeNonParked, _, reservedSlots, _ := b.countsLocked()
	if activeNonParked+reservedSlots >= b.maxConcurrent {
		return ErrBudgetExhausted
	}
	t.parked = false
	return nil
}

func (b *AdmissionBudget) ReleaseTask(genID, taskID string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	key := budgetTaskKey{genID: genID, taskID: taskID}
	t, ok := b.tasks[key]
	if !ok {
		return
	}
	delete(b.tasks, key)
	b.charged -= t.memCharge
}

func (b *AdmissionBudget) ReleaseGeneration(genID string) {
	if b == nil || genID == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	for id, r := range b.reservations {
		if r.genID == genID {
			delete(b.reservations, id)
			b.charged -= r.memCharge
		}
	}
	for key, t := range b.tasks {
		if key.genID == genID {
			delete(b.tasks, key)
			b.charged -= t.memCharge
		}
	}
}

func (b *AdmissionBudget) Snapshot() BudgetSnapshot {
	if b == nil {
		return BudgetSnapshot{}
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	activeTotal, activeNonParked, activeNonDM, reservedSlots, reservedNonDM := b.countsLocked()
	return BudgetSnapshot{
		MaxConcurrentTasks: b.maxConcurrent,
		ReservedChatSlots:  b.reservedChatSlots,
		ActiveTotal:        activeTotal,
		ActiveNonParked:    activeNonParked,
		ActiveNonDM:        activeNonDM,
		ReservedSlots:      reservedSlots,
		ReservedNonDM:      reservedNonDM,
		Reservations:       len(b.reservations),
		ChargedBytes:       b.charged,
	}
}

func (b *AdmissionBudget) HandleServiceRequest(genID string, req ServiceRequestPayload) ServiceResponsePayload {
	resp := ServiceResponsePayload{RequestID: req.RequestID}
	if b == nil {
		resp.Error = "supervisor budget not configured"
		return resp
	}
	switch req.Op {
	case ServiceOpReserveBudget:
		res, ok := b.Reserve(genID, req.WantSlots)
		resp.OK = ok
		resp.ReservationID = res.ID
		resp.GrantedSlots = res.GrantedSlots
		resp.MaxNonDMTasks = res.MaxNonDMTasks
		b.mu.Lock()
		resp.MaxConcurrentTasks = b.maxConcurrent
		b.mu.Unlock()
	case ServiceOpCommitClaim:
		accepted, err := b.CommitClaim(genID, req.ReservationID, req.Tasks)
		if err != nil {
			resp.Error = err.Error()
			return resp
		}
		resp.OK = true
		resp.AcceptedTaskIDs = accepted
	case ServiceOpAbandonClaim:
		b.Abandon(genID, req.ReservationID)
		resp.OK = true
	case ServiceOpReserveLocal:
		if err := b.ReserveLocal(genID, req.TaskID, req.IsNonDM); err != nil {
			resp.Error = err.Error()
			return resp
		}
		resp.OK = true
	case ServiceOpParkTask:
		if err := b.ParkTask(genID, req.TaskID); err != nil {
			resp.Error = err.Error()
			return resp
		}
		resp.OK = true
	case ServiceOpResumeTask:
		if err := b.ResumeTask(genID, req.TaskID); err != nil {
			resp.Error = err.Error()
			return resp
		}
		resp.OK = true
	case ServiceOpReleaseTask:
		b.ReleaseTask(genID, req.TaskID)
		resp.OK = true
	default:
		resp.Error = fmt.Sprintf("unknown service op %q", req.Op)
	}
	return resp
}

// ownedByOthers returns the tasks charged to generations other than exclude and
// the number of their reservations still waiting on a claim response.
func (b *AdmissionBudget) ownedByOthers(exclude string) (taskIDs []string, claimsInFlight int) {
	if b == nil {
		return nil, 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	seen := make(map[string]struct{})
	for key := range b.tasks {
		if key.genID == exclude {
			continue
		}
		if _, dup := seen[key.taskID]; !dup {
			seen[key.taskID] = struct{}{}
			taskIDs = append(taskIDs, key.taskID)
		}
	}
	for _, r := range b.reservations {
		if r.genID != exclude {
			claimsInFlight++
		}
	}
	sort.Strings(taskIDs)
	return taskIDs, claimsInFlight
}

// taskOwners returns every generation that holds taskID.
func (b *AdmissionBudget) taskOwners(taskID string) []string {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	var owners []string
	for key := range b.tasks {
		if key.taskID == taskID {
			owners = append(owners, key.genID)
		}
	}
	sort.Strings(owners)
	return owners
}

// GenerationHolds reports how many tasks and unsettled claim reservations a
// generation is charged for. A drainer may retire when both are zero.
func (b *AdmissionBudget) GenerationHolds(genID string) (tasks, reservations int) {
	if b == nil {
		return 0, 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for key := range b.tasks {
		if key.genID == genID {
			tasks++
		}
	}
	for _, r := range b.reservations {
		if r.genID == genID {
			reservations++
		}
	}
	return tasks, reservations
}
