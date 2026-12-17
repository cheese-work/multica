//go:build !linux

package supervisor

import (
	"context"
	"time"
)

type State string

const (
	StateStarting State = "starting"
	StateActive   State = "active"
	StateQuiesced State = "quiesced"
	StateStopping State = "stopping"
	StateStopped  State = "stopped"
)

type Config struct {
	Profile               string
	StateDir              string
	WorkerBinary          string
	ResolveWorkerBinary   func() (string, error)
	ExpectedHash          string
	WorkerArgs            []string
	WorkerEnv             []string
	HealthPort            int
	CLIVersion            string
	CLICommit             string
	PrepareTimeout        time.Duration
	ShutdownTimeout       time.Duration
	MaxConcurrentTasks    int
	ReservedChatSlots     int
	MemoryBudget          int64
	RDefault              int64
	ServiceHandler        func(string, ServiceRequestPayload) ServiceResponsePayload
	StartServices         func(context.Context) (func(), error)
	ServiceGenerationDone func(string)
	AttemptTimeout        time.Duration
	DrainStallAfter       time.Duration
	LogPath               string
	LogMaxMegabytes       int
	LogMaxBackups         int
	LogMaxLineBytes       int
	OnExit                func(error)
}

type WorkerInfo struct {
	GenerationID string          `json:"generation_id"`
	Role         string          `json:"role"`
	Epoch        uint64          `json:"epoch"`
	Process      ProcessIdentity `json:"process"`
	BinaryDigest string          `json:"binary_digest"`
	CLIVersion   string          `json:"cli_version,omitempty"`
	CLICommit    string          `json:"cli_commit,omitempty"`
}

type Snapshot struct {
	State         State             `json:"state"`
	HealthPort    int               `json:"health_port"`
	Epoch         uint64            `json:"epoch"`
	ActiveWorker  *WorkerInfo       `json:"active_worker,omitempty"`
	Candidate     *WorkerInfo       `json:"candidate,omitempty"`
	Drainer       *WorkerInfo       `json:"drainer,omitempty"`
	PendingTarget *Target           `json:"pending_target,omitempty"`
	Maintenance   bool              `json:"maintenance,omitempty"`
	Handovers     []HandoverReceipt `json:"handovers,omitempty"`
	DrainStalled  bool              `json:"drain_stalled,omitempty"`
}

type WorkerCallbacks struct {
	OnPrepared      func() (PreparedInfo, error)
	OnServiceClient func(client *ServiceClient)
	OnActivate      func(ctx context.Context, epoch uint64) error
	OnQuiesce       func(ctx context.Context) (QuiescedPayload, error)
	OnResume        func(ctx context.Context, epoch uint64) error
	OnShutdown      func(ctx context.Context) error
	OnRetire        func()
	OnParentDeath   func()
}

type Supervisor struct{}

func New(_ Config) (*Supervisor, error) {
	return nil, ErrUnsupportedPlatform
}

func (s *Supervisor) Snapshot() Snapshot {
	return Snapshot{State: StateStopped}
}

func (s *Supervisor) Run(_ context.Context) error {
	return ErrUnsupportedPlatform
}

func (s *Supervisor) Stop() {}

func (s *Supervisor) Quiesce(_ context.Context, _ string) (QuiescedPayload, error) {
	return QuiescedPayload{}, ErrUnsupportedPlatform
}

func (s *Supervisor) Resume(_ context.Context) error {
	return ErrUnsupportedPlatform
}

func RunWorker(_ context.Context, _ func(string) string, _ WorkerCallbacks) error {
	return ErrUnsupportedPlatform
}

func (s *Supervisor) Budget() *AdmissionBudget {
	return nil
}

func (s *Supervisor) SetMaxConcurrentTasks(_ int) error {
	return ErrUnsupportedPlatform
}

func (s *Supervisor) RequestHandover(_ Target) error {
	return ErrUnsupportedPlatform
}

func (s *Supervisor) SetMaintenance(_ bool) {}
