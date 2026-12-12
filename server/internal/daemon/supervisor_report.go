package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/supervisor"
)

// supervisorReportService owns the existing durable outbox and replay loop.
type supervisorReportService struct {
	daemon *Daemon
	mu     sync.Mutex
	// Retain accepted request digests longer than the worker retry deadline.
	// The payload itself stays in the existing queue, never in this receipt map.
	accepted map[[32]byte]time.Time
}

func (s *supervisorReportService) handle(_ string, req supervisor.ServiceRequestPayload) supervisor.ServiceResponsePayload {
	resp := supervisor.ServiceResponsePayload{RequestID: req.RequestID}
	var record persistedTerminalTaskReport
	if err := json.Unmarshal(req.Data, &record); err != nil {
		resp.Error = fmt.Sprintf("decode terminal report: %v", err)
		return resp
	}
	report, err := record.terminalReport()
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for digest, expiry := range s.accepted {
		if !now.Before(expiry) {
			delete(s.accepted, digest)
		}
	}
	digest := sha256.Sum256(req.Data)
	if _, ok := s.accepted[digest]; ok {
		resp.OK = true
		return resp
	}
	if err == nil && s.daemon.terminalReports == nil {
		err = errors.New("terminal report queue unavailable")
	}
	if err == nil {
		err = s.daemon.terminalReports.enqueue(report)
	}
	if err != nil {
		resp.Error = err.Error()
		return resp
	}
	if s.accepted == nil {
		s.accepted = make(map[[32]byte]time.Time)
	}
	s.accepted[digest] = now.Add(terminalTaskReportTimeout + time.Minute)
	s.daemon.signalTerminalReportReplay()
	resp.OK = true
	return resp
}

func (d *Daemon) enqueueSupervisorReport(ctx context.Context, report terminalTaskReport) error {
	client, ok := d.cfg.BudgetClient.(interface {
		Call(context.Context, supervisor.ServiceRequestPayload) (supervisor.ServiceResponsePayload, error)
	})
	if !ok {
		return errors.New("supervisor report service unavailable")
	}
	record, err := persistedTerminalReport(report, time.Now())
	if err != nil {
		return err
	}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	for {
		attemptCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		resp, callErr := client.Call(attemptCtx, supervisor.ServiceRequestPayload{Op: supervisor.ServiceOpEnqueueReport, Data: data})
		cancel()
		if callErr != nil {
			if errors.Is(callErr, context.DeadlineExceeded) && ctx.Err() == nil {
				continue
			}
			return callErr
		}
		if !resp.OK {
			return fmt.Errorf("supervisor enqueue terminal report: %s", resp.Error)
		}
		return nil
	}
}
