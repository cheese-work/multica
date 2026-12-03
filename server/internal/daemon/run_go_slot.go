package daemon

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	defaultGoSlotDir            = "/mnt/ssd2/x99-go-jobs/slots"
	goSlotCount                 = 3
	defaultGoSlotLeaseTTL       = 30 * time.Second
	defaultGoSlotHandlerTimeout = 2 * time.Second
	goSlotMaxBodyBytes          = 1024
)

var (
	errGoSlotBusy        = errors.New("go-slot: all slots are locked")
	errGoSlotUnavailable = errors.New("go-slot: slot store unavailable")
	errGoSlotNotFound    = errors.New("go-slot: lease not found")
	errGoSlotExpired     = errors.New("go-slot: lease expired")
)

type goSlotLeaseState int

const (
	goSlotLeaseActive goSlotLeaseState = iota
	goSlotLeaseExpired
	goSlotLeaseReleased
)

type goSlotLease struct {
	id        string
	taskID    string
	slot      int
	expiresAt time.Time
	state     goSlotLeaseState
	file      *os.File
	timer     *time.Timer
}

type goSlotRun struct {
	taskID string
	closed bool
	leases map[string]*goSlotLease
}

// goSlotManager manages per-run Go admission slot leases backed directly by
// canonical host flock files (go-admission-api-lease-v3). It keeps no separate
// in-memory slot cap; capacity is strictly governed by flock on slot-0..2.
type goSlotManager struct {
	dir            string
	expectedUID    int
	ttl            time.Duration
	handlerTimeout time.Duration
	now            func() time.Time

	mu     sync.Mutex
	leases map[string]*goSlotLease
	runs   map[*goSlotRun]struct{}
	closed bool
}

func newGoSlotManager(dir string) *goSlotManager {
	if dir == "" {
		dir = defaultGoSlotDir
	}
	return &goSlotManager{
		dir:            dir,
		expectedUID:    os.Geteuid(),
		ttl:            defaultGoSlotLeaseTTL,
		handlerTimeout: defaultGoSlotHandlerTimeout,
		now:            time.Now,
		leases:         make(map[string]*goSlotLease),
		runs:           make(map[*goSlotRun]struct{}),
	}
}

func (m *goSlotManager) openRun(taskID string) *goSlotRun {
	run := &goSlotRun{
		taskID: taskID,
		leases: make(map[string]*goSlotLease),
	}
	m.mu.Lock()
	if m.closed {
		run.closed = true
	} else {
		m.runs[run] = struct{}{}
	}
	m.mu.Unlock()
	return run
}

func (m *goSlotManager) closeRun(run *goSlotRun) {
	if run == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closeRunLocked(run)
}

func (m *goSlotManager) closeRunLocked(run *goSlotRun) {
	if run.closed {
		return
	}
	run.closed = true
	for id, lease := range run.leases {
		if lease.timer != nil {
			lease.timer.Stop()
			lease.timer = nil
		}
		if lease.file != nil {
			_ = lease.file.Close()
			lease.file = nil
		}
		delete(m.leases, id)
	}
	run.leases = nil
	delete(m.runs, run)
}

func (m *goSlotManager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	m.closed = true
	for run := range m.runs {
		m.closeRunLocked(run)
	}
	for id, lease := range m.leases {
		if lease.timer != nil {
			lease.timer.Stop()
			lease.timer = nil
		}
		if lease.file != nil {
			_ = lease.file.Close()
			lease.file = nil
		}
		delete(m.leases, id)
	}
}

func (m *goSlotManager) Acquire(run *goSlotRun) (leaseID string, slot int, expiresAt time.Time, err error) {
	if run == nil || strings.TrimSpace(run.taskID) == "" {
		return "", -1, time.Time{}, errGoSlotUnavailable
	}
	m.mu.Lock()
	if m.closed || run.closed {
		m.mu.Unlock()
		return "", -1, time.Time{}, errGoSlotUnavailable
	}
	dir, expectedUID, ttl := m.dir, m.expectedUID, m.ttl
	m.mu.Unlock()

	slot, lockFile, err := acquireGoSlotFile(dir, expectedUID)
	if err != nil {
		return "", -1, time.Time{}, err
	}

	var idBytes [16]byte
	if _, err := rand.Read(idBytes[:]); err != nil {
		_ = lockFile.Close()
		return "", -1, time.Time{}, errGoSlotUnavailable
	}
	leaseID = hex.EncodeToString(idBytes[:])

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || run.closed {
		_ = lockFile.Close()
		return "", -1, time.Time{}, errGoSlotUnavailable
	}
	expiresAt = m.now().UTC().Add(ttl)
	lease := &goSlotLease{
		id:        leaseID,
		taskID:    run.taskID,
		slot:      slot,
		expiresAt: expiresAt,
		state:     goSlotLeaseActive,
		file:      lockFile,
	}
	lease.timer = time.AfterFunc(ttl, func() {
		m.expire(leaseID)
	})
	m.leases[leaseID] = lease
	run.leases[leaseID] = lease
	return leaseID, slot, expiresAt, nil
}

func (m *goSlotManager) expire(leaseID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	lease, ok := m.leases[leaseID]
	if !ok || lease.state != goSlotLeaseActive {
		return
	}
	if m.now().Before(lease.expiresAt) {
		return
	}
	lease.state = goSlotLeaseExpired
	lease.timer = nil
	if lease.file != nil {
		_ = lease.file.Close()
		lease.file = nil
	}
}

func (m *goSlotManager) Heartbeat(run *goSlotRun, leaseID string) (time.Time, error) {
	if run == nil || strings.TrimSpace(run.taskID) == "" {
		return time.Time{}, errGoSlotNotFound
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	lease, ok := m.leases[leaseID]
	if !ok || lease.taskID != run.taskID {
		return time.Time{}, errGoSlotNotFound
	}
	switch lease.state {
	case goSlotLeaseReleased:
		return time.Time{}, errGoSlotNotFound
	case goSlotLeaseExpired:
		return time.Time{}, errGoSlotExpired
	}
	now := m.now().UTC()
	if !now.Before(lease.expiresAt) {
		lease.state = goSlotLeaseExpired
		if lease.timer != nil {
			lease.timer.Stop()
			lease.timer = nil
		}
		if lease.file != nil {
			_ = lease.file.Close()
			lease.file = nil
		}
		return time.Time{}, errGoSlotExpired
	}
	lease.expiresAt = now.Add(m.ttl)
	if lease.timer != nil {
		lease.timer.Reset(m.ttl)
	}
	return lease.expiresAt, nil
}

func (m *goSlotManager) Release(run *goSlotRun, leaseID string) error {
	if run == nil || strings.TrimSpace(run.taskID) == "" {
		return errGoSlotNotFound
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	lease, ok := m.leases[leaseID]
	if !ok || lease.taskID != run.taskID {
		return errGoSlotNotFound
	}
	if lease.state == goSlotLeaseActive {
		if lease.timer != nil {
			lease.timer.Stop()
			lease.timer = nil
		}
		if lease.file != nil {
			_ = lease.file.Close()
			lease.file = nil
		}
		lease.state = goSlotLeaseReleased
	}
	return nil
}

func (d *Daemon) goSlotManager() *goSlotManager {
	d.goSlotsMu.Lock()
	defer d.goSlotsMu.Unlock()
	if d.goSlots == nil {
		d.goSlots = newGoSlotManager(defaultGoSlotDir)
	}
	return d.goSlots
}

func (d *Daemon) closeGoSlots() {
	d.goSlotsMu.Lock()
	mgr := d.goSlots
	d.goSlotsMu.Unlock()
	if mgr != nil {
		mgr.Close()
	}
}

type goSlotAcquireResponse struct {
	LeaseID   string `json:"lease_id"`
	Slot      int    `json:"slot"`
	ExpiresAt string `json:"expires_at"`
}

type goSlotHeartbeatResponse struct {
	ExpiresAt string `json:"expires_at"`
}

type goSlotLeaseIDRequest struct {
	LeaseID string `json:"lease_id"`
}

func (d *Daemon) wrapGoSlotHandler(fn func(http.ResponseWriter, *http.Request, []byte)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		timeout := d.goSlotManager().handlerTimeout
		if timeout <= 0 {
			timeout = defaultGoSlotHandlerTimeout
		}
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		r = r.WithContext(ctx)

		rc := http.NewResponseController(w)
		deadline := time.Now().Add(timeout)
		_ = rc.SetReadDeadline(deadline)
		_ = rc.SetWriteDeadline(deadline)
		defer func() {
			// Flush buffered response bytes under the per-route write deadline,
			// then clear both deadlines so a reused keep-alive connection (e.g.
			// /repo/checkout) never inherits the 2s /go-slot/* deadline.
			_ = rc.Flush()
			_ = rc.SetReadDeadline(time.Time{})
			_ = rc.SetWriteDeadline(time.Time{})
		}()

		r.Body = http.MaxBytesReader(w, r.Body, goSlotMaxBodyBytes)
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
				return
			}
			if os.IsTimeout(err) || errors.Is(err, context.DeadlineExceeded) {
				// Refresh the write deadline so the 408 response can be flushed after the read deadline elapsed.
				_ = rc.SetWriteDeadline(time.Now().Add(timeout))
				w.Header().Set("Connection", "close")
				http.Error(w, "request timeout", http.StatusRequestTimeout)
				return
			}
			http.Error(w, "invalid request body", http.StatusBadRequest)
			return
		}
		fn(w, r, raw)
	}
}

func decodeGoSlotObject(raw []byte, dst any) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(dst); err != nil {
		return false
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return false
	}
	return true
}

func (d *Daemon) goSlotAcquireHandler(run *goSlotRun) http.HandlerFunc {
	return d.wrapGoSlotHandler(func(w http.ResponseWriter, _ *http.Request, raw []byte) {
		if len(bytes.TrimSpace(raw)) > 0 {
			var obj map[string]json.RawMessage
			if !decodeGoSlotObject(raw, &obj) || obj == nil {
				http.Error(w, "invalid json object", http.StatusBadRequest)
				return
			}
		}
		leaseID, slot, expiresAt, err := d.goSlotManager().Acquire(run)
		if err != nil {
			switch {
			case errors.Is(err, errGoSlotBusy):
				http.Error(w, "all go slots are locked", http.StatusTooManyRequests)
			default:
				http.Error(w, "go slot store unavailable", http.StatusServiceUnavailable)
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(goSlotAcquireResponse{
			LeaseID:   leaseID,
			Slot:      slot,
			ExpiresAt: expiresAt.UTC().Format(time.RFC3339Nano),
		})
	})
}

func (d *Daemon) goSlotHeartbeatHandler(run *goSlotRun) http.HandlerFunc {
	return d.wrapGoSlotHandler(func(w http.ResponseWriter, _ *http.Request, raw []byte) {
		var req goSlotLeaseIDRequest
		if len(bytes.TrimSpace(raw)) == 0 || !decodeGoSlotObject(raw, &req) || strings.TrimSpace(req.LeaseID) == "" {
			http.Error(w, "lease_id is required", http.StatusBadRequest)
			return
		}
		expiresAt, err := d.goSlotManager().Heartbeat(run, req.LeaseID)
		if err != nil {
			switch {
			case errors.Is(err, errGoSlotExpired):
				http.Error(w, "lease expired", http.StatusGone)
			default:
				http.Error(w, "lease not found", http.StatusNotFound)
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(goSlotHeartbeatResponse{
			ExpiresAt: expiresAt.UTC().Format(time.RFC3339Nano),
		})
	})
}

func (d *Daemon) goSlotReleaseHandler(run *goSlotRun) http.HandlerFunc {
	return d.wrapGoSlotHandler(func(w http.ResponseWriter, _ *http.Request, raw []byte) {
		var req goSlotLeaseIDRequest
		if len(bytes.TrimSpace(raw)) == 0 || !decodeGoSlotObject(raw, &req) || strings.TrimSpace(req.LeaseID) == "" {
			http.Error(w, "lease_id is required", http.StatusBadRequest)
			return
		}
		if err := d.goSlotManager().Release(run, req.LeaseID); err != nil {
			http.Error(w, "lease not found", http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}
