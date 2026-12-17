package supervisor

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
)

// ProtocolVersion is the wire version for supervisor <-> worker socketpair IPC.
const ProtocolVersion uint32 = 1

// MaxFrameBytes bounds each length-prefixed JSON frame on the supervisor IPC channel.
const MaxFrameBytes = 1 << 20

var (
	ErrProtocolMismatch   = errors.New("supervisor protocol version mismatch")
	ErrGenerationMismatch = errors.New("worker generation identity mismatch")
	ErrReplayedEpoch      = errors.New("stale or replayed control epoch")
	ErrStaleSequence      = errors.New("stale or replayed IPC sequence number")
	ErrFrameTooLarge      = errors.New("supervisor IPC frame exceeds maximum size")
	ErrInvalidEnvelope    = errors.New("invalid supervisor IPC envelope")
	ErrSupervisorLost     = errors.New("supervisor IPC channel or parent process lost")
)

type MessageType string

const (
	MsgPrepared        MessageType = "prepared"
	MsgQuiesce         MessageType = "quiesce"
	MsgQuiesced        MessageType = "quiesced"
	MsgActivate        MessageType = "activate"
	MsgActiveAck       MessageType = "active_ack"
	MsgResume          MessageType = "resume"
	MsgSnapshot        MessageType = "snapshot"
	MsgEnqueueReport   MessageType = "enqueue_report"
	MsgServiceRequest  MessageType = "service_request"
	MsgServiceResponse MessageType = "service_response"
	MsgControlSignal   MessageType = "control_signal"
	MsgShutdown        MessageType = "shutdown"
	// MsgRetire tells a worker that a successor committed: it is now a drainer
	// and no longer owns the profile's registrations. It carries no reply.
	MsgRetire     MessageType = "retire"
	MsgCleanupAck MessageType = "cleanup_ack"
	MsgError      MessageType = "error"
)

type Envelope struct {
	ProtocolVersion uint32          `json:"protocol_version"`
	Type            MessageType     `json:"type"`
	GenerationID    string          `json:"generation_id"`
	Epoch           uint64          `json:"epoch"`
	Seq             uint64          `json:"seq"`
	Payload         json.RawMessage `json:"payload,omitempty"`
}

func NewEnvelope(msgType MessageType, genID string, epoch, seq uint64, payload any) (Envelope, error) {
	var raw json.RawMessage
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return Envelope{}, err
		}
		raw = b
	}
	return Envelope{
		ProtocolVersion: ProtocolVersion,
		Type:            msgType,
		GenerationID:    genID,
		Epoch:           epoch,
		Seq:             seq,
		Payload:         raw,
	}, nil
}

// Validate checks protocol version, generation identity, monotonic epoch floor,
// and strictly increasing sequence number.
func (e Envelope) Validate(expectedGen string, minEpoch, lastSeq uint64) error {
	if e.ProtocolVersion != ProtocolVersion {
		return fmt.Errorf("%w: got %d, want %d", ErrProtocolMismatch, e.ProtocolVersion, ProtocolVersion)
	}
	if e.Type == "" {
		return fmt.Errorf("%w: empty message type", ErrInvalidEnvelope)
	}
	if expectedGen == "" || e.GenerationID != expectedGen {
		return fmt.Errorf("%w: got %q, want %q", ErrGenerationMismatch, e.GenerationID, expectedGen)
	}
	if e.Epoch < minEpoch {
		return fmt.Errorf("%w: got epoch %d, require >= %d", ErrReplayedEpoch, e.Epoch, minEpoch)
	}
	if e.Seq <= lastSeq {
		return fmt.Errorf("%w: got seq %d, last %d", ErrStaleSequence, e.Seq, lastSeq)
	}
	return nil
}

// EpochTracker enforces strictly monotonic non-zero control epochs.
type EpochTracker struct {
	mu      sync.Mutex
	current uint64
}

func (t *EpochTracker) ValidateGrant(epoch uint64) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if epoch == 0 || epoch <= t.current {
		return fmt.Errorf("%w: got epoch %d, current %d", ErrReplayedEpoch, epoch, t.current)
	}
	t.current = epoch
	return nil
}

func (t *EpochTracker) Current() uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.current
}

type PreparedInfo struct {
	CLIVersion     string `json:"cli_version,omitempty"`
	CLICommit      string `json:"cli_commit,omitempty"`
	TaskListenAddr string `json:"task_listen_addr,omitempty"`
	Ready          bool   `json:"ready"`
}

type PreparedPayload struct {
	Worker         ProcessIdentity `json:"worker"`
	BinaryDigest   string          `json:"binary_digest"`
	CLIVersion     string          `json:"cli_version,omitempty"`
	CLICommit      string          `json:"cli_commit,omitempty"`
	TaskListenAddr string          `json:"task_listen_addr,omitempty"`
	Ready          bool            `json:"ready"`
}

type ActivatePayload struct {
	Epoch uint64 `json:"epoch"`
}

type ActiveAckPayload struct {
	Epoch uint64 `json:"epoch"`
}

type QuiescePayload struct {
	Reason string `json:"reason,omitempty"`
}

type QuiescedPayload struct {
	Epoch                uint64   `json:"epoch"`
	TaskListenAddr       string   `json:"task_listen_addr,omitempty"`
	ActiveTasks          int64    `json:"active_tasks"`
	HeldTaskIDs          []string `json:"held_task_ids,omitempty"`
	ClaimRecoveryPending bool     `json:"claim_recovery_pending,omitempty"`
	Settled              bool     `json:"settled"`
}

type ResumePayload struct {
	Epoch uint64 `json:"epoch"`
}

type ShutdownPayload struct {
	Reason string `json:"reason,omitempty"`
}

type CleanupAckPayload struct {
	CleanupConfirmed bool   `json:"cleanup_confirmed"`
	Error            string `json:"error,omitempty"`
}

type ErrorPayload struct {
	Message string `json:"message"`
}

type ServiceOp string

const (
	ServiceOpReserveBudget ServiceOp = "reserve_budget"
	ServiceOpCommitClaim   ServiceOp = "commit_claim"
	ServiceOpAbandonClaim  ServiceOp = "abandon_claim"
	ServiceOpReserveLocal  ServiceOp = "reserve_local"
	ServiceOpParkTask      ServiceOp = "park_task"
	ServiceOpResumeTask    ServiceOp = "resume_task"
	ServiceOpReleaseTask   ServiceOp = "release_task"
	ServiceOpEnqueueReport ServiceOp = "enqueue_report"
	ServiceOpEnvironment   ServiceOp = "environment"
	// ServiceOpOwnershipPublish records the calling generation's OwnershipFacts.
	ServiceOpOwnershipPublish ServiceOp = "ownership_publish"
	// ServiceOpOwnershipUnion returns what every other generation holds.
	ServiceOpOwnershipUnion ServiceOp = "ownership_union"
	// ServiceOpRouteSignal delivers a ControlSignal to the owner of its task.
	ServiceOpRouteSignal ServiceOp = "route_signal"
	// ServiceOpCleanupAcquire asks for the exclusive cleanup lease; the
	// response carries a CleanupGrant.
	ServiceOpCleanupAcquire ServiceOp = "cleanup_acquire"
	// ServiceOpCleanupRelease drops the cleanup lease.
	ServiceOpCleanupRelease ServiceOp = "cleanup_release"
	// ServiceOpRequestHandover asks the supervisor to hand the profile over to
	// the worker binary now on disk. The supervisor picks the target; the
	// response carries a HandoverRequestResult.
	ServiceOpRequestHandover ServiceOp = "request_handover"
)

// HandoverRequestResult answers a handover request. Requested is true when a
// handover to the binary on disk was queued. Otherwise Reason says why not:
// the binary is already running, a handover to it is already under way, the
// caller is not the active worker, or the supervisor is stopping.
type HandoverRequestResult struct {
	Requested bool   `json:"requested"`
	Reason    string `json:"reason,omitempty"`
}

// CleanupGrant is the answer to a cleanup lease request.
type CleanupGrant struct {
	Granted bool   `json:"granted"`
	Reason  string `json:"reason,omitempty"`
}

type BudgetTaskSpec struct {
	TaskID  string `json:"task_id"`
	IsNonDM bool   `json:"is_non_dm,omitempty"`
}

type ServiceRequestPayload struct {
	RequestID     string           `json:"request_id"`
	Op            ServiceOp        `json:"op"`
	WantSlots     int              `json:"want_slots,omitempty"`
	ReservationID string           `json:"reservation_id,omitempty"`
	Tasks         []BudgetTaskSpec `json:"tasks,omitempty"`
	TaskID        string           `json:"task_id,omitempty"`
	IsNonDM       bool             `json:"is_non_dm,omitempty"`
	Data          json.RawMessage  `json:"data,omitempty"`
}

type ServiceResponsePayload struct {
	RequestID          string          `json:"request_id"`
	OK                 bool            `json:"ok"`
	Error              string          `json:"error,omitempty"`
	Data               json.RawMessage `json:"data,omitempty"`
	ReservationID      string          `json:"reservation_id,omitempty"`
	GrantedSlots       int             `json:"granted_slots,omitempty"`
	MaxNonDMTasks      *int            `json:"max_non_dm_tasks,omitempty"`
	MaxConcurrentTasks int             `json:"max_concurrent_tasks,omitempty"`
	AcceptedTaskIDs    []string        `json:"accepted_task_ids,omitempty"`
}

func WriteEnvelope(w io.Writer, env Envelope) error {
	body, err := json.Marshal(env)
	if err != nil {
		return err
	}
	if len(body) > MaxFrameBytes {
		return fmt.Errorf("%w: %d bytes", ErrFrameTooLarge, len(body))
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(body)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err = w.Write(body)
	return err
}

func ReadEnvelope(r io.Reader) (Envelope, error) {
	var env Envelope
	if err := ReadEnvelopeInto(r, &env); err != nil {
		return Envelope{}, err
	}
	return env, nil
}

func ReadEnvelopeInto(r io.Reader, out *Envelope) error {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return err
	}
	size := binary.BigEndian.Uint32(hdr[:])
	if size == 0 || size > MaxFrameBytes {
		return fmt.Errorf("%w: %d bytes", ErrFrameTooLarge, size)
	}
	buf := make([]byte, size)
	if _, err := io.ReadFull(r, buf); err != nil {
		return err
	}
	if err := json.Unmarshal(buf, out); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidEnvelope, err)
	}
	return nil
}
