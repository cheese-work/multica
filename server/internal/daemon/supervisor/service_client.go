package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

const defaultServiceCallTimeout = 5 * time.Second

// ServiceClient sends typed MsgServiceRequest calls over a worker-supervisor
// socketpair and correlates MsgServiceResponse replies by RequestID.
type ServiceClient struct {
	conn    io.ReadWriteCloser
	genID   string
	epochFn func() uint64

	ownSendMu sync.Mutex
	ownOutSeq uint64
	sendMu    *sync.Mutex
	outSeq    *uint64

	ownInSeq   uint64
	standalone bool

	signalMu      sync.Mutex
	signalHandler func(ControlSignal)

	mu      sync.Mutex
	reqSeq  uint64
	pending map[string]chan ServiceResponsePayload
	closed  bool
	doneCh  chan struct{}
	readWG  sync.WaitGroup
}

// NewServiceClient creates a standalone client owning reads/writes on conn.
// Call Start() to begin reading responses, and Close() when finished.
func NewServiceClient(conn io.ReadWriteCloser, genID string, epoch uint64) *ServiceClient {
	c := &ServiceClient{
		conn:       conn,
		genID:      genID,
		epochFn:    func() uint64 { return epoch },
		standalone: true,
		pending:    make(map[string]chan ServiceResponsePayload),
		doneCh:     make(chan struct{}),
	}
	c.sendMu = &c.ownSendMu
	c.outSeq = &c.ownOutSeq
	return c
}

func newAttachedServiceClient(conn io.ReadWriteCloser, genID string, epochFn func() uint64, sendMu *sync.Mutex, outSeq *uint64) *ServiceClient {
	return &ServiceClient{
		conn:    conn,
		genID:   genID,
		epochFn: epochFn,
		sendMu:  sendMu,
		outSeq:  outSeq,
		pending: make(map[string]chan ServiceResponsePayload),
		doneCh:  make(chan struct{}),
	}
}

func (c *ServiceClient) Start() {
	if !c.standalone {
		return
	}
	c.readWG.Add(1)
	go func() {
		defer c.readWG.Done()
		defer c.closeAttached()
		for {
			env, err := ReadEnvelope(c.conn)
			if err != nil {
				return
			}
			if err := env.Validate(c.genID, c.epochFn(), c.ownInSeq); err != nil {
				return
			}
			c.ownInSeq = env.Seq
			switch env.Type {
			case MsgServiceResponse:
				_ = c.deliverEnvelope(env)
			case MsgControlSignal:
				c.deliverSignal(env)
			}
		}
	}()
}

// SetSignalHandler installs the callback for control signals the supervisor
// routes to this generation. The handler runs on the read loop and must not
// block.
func (c *ServiceClient) SetSignalHandler(fn func(ControlSignal)) {
	c.signalMu.Lock()
	c.signalHandler = fn
	c.signalMu.Unlock()
}

func (c *ServiceClient) deliverSignal(env Envelope) {
	var sig ControlSignal
	if err := json.Unmarshal(env.Payload, &sig); err != nil || sig.TaskID == "" {
		return
	}
	c.signalMu.Lock()
	fn := c.signalHandler
	c.signalMu.Unlock()
	if fn != nil {
		fn(sig)
	}
}

func (c *ServiceClient) Close() {
	c.closeAttached()
	if c.standalone && c.conn != nil {
		shutdownSocket(c.conn)
		_ = c.conn.Close()
		c.readWG.Wait()
	}
}

func (c *ServiceClient) closeAttached() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	close(c.doneCh)
	for id, ch := range c.pending {
		delete(c.pending, id)
		close(ch)
	}
	c.mu.Unlock()
}

func (c *ServiceClient) deliverEnvelope(env Envelope) error {
	var resp ServiceResponsePayload
	if err := json.Unmarshal(env.Payload, &resp); err != nil {
		return fmt.Errorf("%w: decode service response: %w", ErrInvalidEnvelope, err)
	}
	c.mu.Lock()
	ch, ok := c.pending[resp.RequestID]
	if ok {
		delete(c.pending, resp.RequestID)
	}
	c.mu.Unlock()
	if ok {
		ch <- resp
	}
	return nil
}

func (c *ServiceClient) Call(ctx context.Context, req ServiceRequestPayload) (ServiceResponsePayload, error) {
	if c == nil {
		return ServiceResponsePayload{}, errors.New("service client is nil")
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultServiceCallTimeout)
		defer cancel()
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return ServiceResponsePayload{}, ErrSupervisorLost
	}
	c.reqSeq++
	req.RequestID = fmt.Sprintf("req-%d", c.reqSeq)
	ch := make(chan ServiceResponsePayload, 1)
	c.pending[req.RequestID] = ch
	c.mu.Unlock()

	cleanupPending := func() {
		c.mu.Lock()
		delete(c.pending, req.RequestID)
		c.mu.Unlock()
	}

	c.sendMu.Lock()
	*c.outSeq++
	seq := *c.outSeq
	env, err := NewEnvelope(MsgServiceRequest, c.genID, c.epochFn(), seq, req)
	if err == nil {
		err = WriteEnvelope(c.conn, env)
	}
	c.sendMu.Unlock()
	if err != nil {
		cleanupPending()
		return ServiceResponsePayload{}, err
	}

	select {
	case resp, ok := <-ch:
		if !ok {
			return ServiceResponsePayload{}, ErrSupervisorLost
		}
		return resp, nil
	case <-c.doneCh:
		cleanupPending()
		return ServiceResponsePayload{}, ErrSupervisorLost
	case <-ctx.Done():
		cleanupPending()
		return ServiceResponsePayload{}, ctx.Err()
	}
}

func decodeServiceError(msg string) error {
	switch msg {
	case "":
		return nil
	case ErrBudgetExhausted.Error():
		return ErrBudgetExhausted
	case ErrReservationNotFound.Error():
		return ErrReservationNotFound
	case ErrTaskNotFound.Error():
		return ErrTaskNotFound
	default:
		return errors.New(msg)
	}
}

// Reserve acquires a generation-scoped pre-claim budget reservation.
// If Reserve times out before the reply arrives, the caller has no reservation
// ID to Abandon, so any supervisor-side grant stays reserved until this worker
// generation exits and ReleaseGeneration runs.
func (c *ServiceClient) Reserve(ctx context.Context, wantSlots int) (BudgetReservation, bool, error) {
	resp, err := c.Call(ctx, ServiceRequestPayload{
		Op:        ServiceOpReserveBudget,
		WantSlots: wantSlots,
	})
	if err != nil {
		return BudgetReservation{}, false, err
	}
	if resp.Error != "" {
		return BudgetReservation{}, false, decodeServiceError(resp.Error)
	}
	if !resp.OK {
		return BudgetReservation{MaxConcurrentTasks: resp.MaxConcurrentTasks}, false, nil
	}
	return BudgetReservation{
		ID:                 resp.ReservationID,
		GrantedSlots:       resp.GrantedSlots,
		MaxNonDMTasks:      resp.MaxNonDMTasks,
		MaxConcurrentTasks: resp.MaxConcurrentTasks,
	}, true, nil
}

func (c *ServiceClient) CommitClaim(ctx context.Context, resID string, tasks []BudgetTaskSpec) ([]string, error) {
	resp, err := c.Call(ctx, ServiceRequestPayload{
		Op:            ServiceOpCommitClaim,
		ReservationID: resID,
		Tasks:         tasks,
	})
	if err != nil {
		return nil, err
	}
	if !resp.OK {
		return nil, decodeServiceError(resp.Error)
	}
	return resp.AcceptedTaskIDs, nil
}

func (c *ServiceClient) Abandon(ctx context.Context, resID string) error {
	resp, err := c.Call(ctx, ServiceRequestPayload{
		Op:            ServiceOpAbandonClaim,
		ReservationID: resID,
	})
	if err != nil {
		return err
	}
	if !resp.OK {
		return decodeServiceError(resp.Error)
	}
	return nil
}

func (c *ServiceClient) ReserveLocal(ctx context.Context, taskID string, isNonDM bool) error {
	resp, err := c.Call(ctx, ServiceRequestPayload{
		Op:      ServiceOpReserveLocal,
		TaskID:  taskID,
		IsNonDM: isNonDM,
	})
	if err != nil {
		return err
	}
	if !resp.OK {
		return decodeServiceError(resp.Error)
	}
	return nil
}

func (c *ServiceClient) ParkTask(ctx context.Context, taskID string) error {
	resp, err := c.Call(ctx, ServiceRequestPayload{
		Op:     ServiceOpParkTask,
		TaskID: taskID,
	})
	if err != nil {
		return err
	}
	if !resp.OK {
		return decodeServiceError(resp.Error)
	}
	return nil
}

func (c *ServiceClient) ResumeTask(ctx context.Context, taskID string) error {
	resp, err := c.Call(ctx, ServiceRequestPayload{
		Op:     ServiceOpResumeTask,
		TaskID: taskID,
	})
	if err != nil {
		return err
	}
	if !resp.OK {
		return decodeServiceError(resp.Error)
	}
	return nil
}

func (c *ServiceClient) ReleaseTask(ctx context.Context, taskID string) error {
	resp, err := c.Call(ctx, ServiceRequestPayload{
		Op:     ServiceOpReleaseTask,
		TaskID: taskID,
	})
	if err != nil {
		return err
	}
	if !resp.OK {
		return decodeServiceError(resp.Error)
	}
	return nil
}

// PublishOwnership tells the supervisor what this generation can vouch for.
func (c *ServiceClient) PublishOwnership(ctx context.Context, facts OwnershipFacts) error {
	data, err := json.Marshal(facts)
	if err != nil {
		return err
	}
	resp, err := c.Call(ctx, ServiceRequestPayload{Op: ServiceOpOwnershipPublish, Data: data})
	if err != nil {
		return err
	}
	if !resp.OK {
		return decodeServiceError(resp.Error)
	}
	return nil
}

// OwnershipUnion returns what every other generation holds right now.
func (c *ServiceClient) OwnershipUnion(ctx context.Context) (OwnershipUnion, error) {
	resp, err := c.Call(ctx, ServiceRequestPayload{Op: ServiceOpOwnershipUnion})
	if err != nil {
		return OwnershipUnion{}, err
	}
	if !resp.OK {
		return OwnershipUnion{}, decodeServiceError(resp.Error)
	}
	var u OwnershipUnion
	if err := json.Unmarshal(resp.Data, &u); err != nil {
		return OwnershipUnion{}, fmt.Errorf("%w: decode ownership union: %w", ErrInvalidEnvelope, err)
	}
	return u, nil
}

// RouteSignal asks the supervisor to deliver sig to the generation that owns
// its task.
func (c *ServiceClient) RouteSignal(ctx context.Context, sig ControlSignal) (RouteResult, error) {
	data, err := json.Marshal(sig)
	if err != nil {
		return RouteResult{}, err
	}
	resp, err := c.Call(ctx, ServiceRequestPayload{Op: ServiceOpRouteSignal, Data: data})
	if err != nil {
		return RouteResult{}, err
	}
	if !resp.OK {
		return RouteResult{}, decodeServiceError(resp.Error)
	}
	var res RouteResult
	if err := json.Unmarshal(resp.Data, &res); err != nil {
		return RouteResult{}, fmt.Errorf("%w: decode route result: %w", ErrInvalidEnvelope, err)
	}
	return res, nil
}

// AcquireCleanup asks for the exclusive cleanup lease. When granted, this
// generation is the only one open and no other is admitted until
// ReleaseCleanup (or its connection closes). A refusal carries the reason.
func (c *ServiceClient) AcquireCleanup(ctx context.Context) (granted bool, reason string, err error) {
	resp, err := c.Call(ctx, ServiceRequestPayload{Op: ServiceOpCleanupAcquire})
	if err != nil {
		return false, "", err
	}
	if !resp.OK {
		return false, "", decodeServiceError(resp.Error)
	}
	var grant CleanupGrant
	if err := json.Unmarshal(resp.Data, &grant); err != nil {
		return false, "", fmt.Errorf("%w: decode cleanup grant: %w", ErrInvalidEnvelope, err)
	}
	return grant.Granted, grant.Reason, nil
}

// ReleaseCleanup drops the cleanup lease.
func (c *ServiceClient) ReleaseCleanup(ctx context.Context) error {
	resp, err := c.Call(ctx, ServiceRequestPayload{Op: ServiceOpCleanupRelease})
	if err != nil {
		return err
	}
	if !resp.OK {
		return decodeServiceError(resp.Error)
	}
	return nil
}

// RequestHandover asks the supervisor to hand the profile over to the worker
// binary now on disk. It returns once the request is queued or declined, not
// when the handover settles: the receipt is the supervisor's. Only the active
// worker may ask.
func (c *ServiceClient) RequestHandover(ctx context.Context) (HandoverRequestResult, error) {
	resp, err := c.Call(ctx, ServiceRequestPayload{Op: ServiceOpRequestHandover})
	if err != nil {
		return HandoverRequestResult{}, err
	}
	if !resp.OK {
		return HandoverRequestResult{}, decodeServiceError(resp.Error)
	}
	var res HandoverRequestResult
	if err := json.Unmarshal(resp.Data, &res); err != nil {
		return HandoverRequestResult{}, fmt.Errorf("%w: decode handover result: %w", ErrInvalidEnvelope, err)
	}
	return res, nil
}
