package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/localenv"
	"github.com/multica-ai/multica/server/internal/daemon/supervisor"
)

// Environment requests reach this service only over the private worker channel.
// The worker authenticates the task token before sending the task identity.
type supervisorEnvironmentRequest struct {
	Task   localenv.Task `json:"task"`
	Action string        `json:"action"`
	// RuntimeID names the runtime of a command claim.
	RuntimeID string                  `json:"runtime_id,omitempty"`
	Start     environmentStartRequest `json:"start,omitempty"`
	Stop      environmentStopRequest  `json:"stop,omitempty"`
}

type supervisorEnvironmentResponse struct {
	Status   int                 `json:"status"`
	Error    string              `json:"error,omitempty"`
	Response environmentResponse `json:"response"`
}

// supervisorEnvironmentService serves environment calls from every worker
// generation. It also holds the task registry the generations share.
type supervisorEnvironmentService struct {
	service *environmentService

	mu sync.Mutex
	// ctx and wg bound the background work the service starts; Start sets ctx.
	ctx context.Context
	wg  sync.WaitGroup
	// tracked holds each generation's releases, keyed by task ID.
	tracked map[string]map[string]func()
}

func newSupervisorEnvironmentService(service *environmentService) *supervisorEnvironmentService {
	return &supervisorEnvironmentService{service: service, ctx: context.Background(), tracked: make(map[string]map[string]func())}
}

func (s *supervisorEnvironmentService) setContext(ctx context.Context) {
	s.mu.Lock()
	s.ctx = ctx
	s.mu.Unlock()
}

// generationDone releases every task the generation registered and did not release.
func (s *supervisorEnvironmentService) generationDone(gen string) {
	s.mu.Lock()
	releases := s.tracked[gen]
	delete(s.tracked, gen)
	s.mu.Unlock()
	for _, release := range releases {
		release()
	}
}

func (s *supervisorEnvironmentService) track(gen string, task localenv.Task) {
	release := s.service.trackTask(task.RootDir, task)
	s.mu.Lock()
	if s.tracked[gen] == nil {
		s.tracked[gen] = make(map[string]func())
	}
	previous := s.tracked[gen][task.TaskID]
	s.tracked[gen][task.TaskID] = release
	s.mu.Unlock()
	if previous != nil {
		previous()
	}
}

func (s *supervisorEnvironmentService) untrack(gen string, task localenv.Task) {
	s.mu.Lock()
	release := s.tracked[gen][task.TaskID]
	delete(s.tracked[gen], task.TaskID)
	s.mu.Unlock()
	if release != nil {
		release()
	}
}

// background runs fn under the service context; the service's stop waits for it.
func (s *supervisorEnvironmentService) background(fn func(context.Context)) {
	s.mu.Lock()
	ctx := s.ctx
	s.wg.Add(1)
	s.mu.Unlock()
	go func() { defer s.wg.Done(); fn(ctx) }()
}

func (s *supervisorEnvironmentService) handle(gen string, req supervisor.ServiceRequestPayload) supervisor.ServiceResponsePayload {
	resp := supervisor.ServiceResponsePayload{RequestID: req.RequestID}
	var call supervisorEnvironmentRequest
	if err := json.Unmarshal(req.Data, &call); err != nil {
		resp.Error = err.Error()
		return resp
	}
	result := supervisorEnvironmentResponse{Status: http.StatusOK}
	switch call.Action {
	case "declare":
		if s.service == nil || call.Task.TaskID == "" || call.Task.RootDir == "" {
			result.Status, result.Error = http.StatusBadRequest, "invalid declared environment task"
		} else {
			task := call.Task
			s.background(func(ctx context.Context) { s.service.reportDeclared(ctx, task.TaskID, task.RootDir) })
		}
		return s.respond(resp, result)
	case "claim_commands":
		if s.service == nil || call.RuntimeID == "" {
			result.Status, result.Error = http.StatusBadRequest, "invalid command claim"
		} else {
			runtimeID := call.RuntimeID
			s.background(func(ctx context.Context) { s.service.claimCommands(ctx, runtimeID) })
		}
		return s.respond(resp, result)
	}
	if s.service == nil || call.Task.TaskID == "" || call.Task.IssueID == "" || call.Task.WorkspaceID == "" || call.Task.RootDir == "" {
		result.Status, result.Error = http.StatusBadRequest, "invalid environment task identity"
	} else {
		switch call.Action {
		case "track":
			s.track(gen, call.Task)
		case "untrack":
			s.untrack(gen, call.Task)
		case "start":
			if call.Start.Dir == "" {
				call.Start.Dir = call.Task.RootDir
			}
			env, err := s.service.manager.Start(call.Task, call.Start.Dir, strings.TrimSpace(call.Start.Name), call.Start.Path)
			if err != nil {
				result.Status, result.Error = http.StatusBadRequest, err.Error()
				if errors.Is(err, localenv.ErrUnsupported) {
					result.Status = http.StatusNotImplemented
				}
			} else {
				s.service.nudge()
				result.Response.Environment = &env
			}
		case "stop":
			env, err := s.service.manager.Stop(call.Task, strings.TrimSpace(call.Stop.Name))
			if errors.Is(err, localenv.ErrNotFound) {
				result.Status, result.Error = http.StatusNotFound, fmt.Sprintf("no running environment named %q on this issue", call.Stop.Name)
			} else if err != nil {
				result.Status, result.Error = http.StatusInternalServerError, err.Error()
			} else {
				s.service.nudge()
				result.Response.Environment = &env
			}
		case "list":
			result.Response.Environments = s.service.manager.List(call.Task)
			if result.Response.Environments == nil {
				result.Response.Environments = []localenv.Environment{}
			}
		default:
			result.Status, result.Error = http.StatusBadRequest, "unknown environment action"
		}
	}
	return s.respond(resp, result)
}

func (s *supervisorEnvironmentService) respond(resp supervisor.ServiceResponsePayload, result supervisorEnvironmentResponse) supervisor.ServiceResponsePayload {
	data, err := json.Marshal(result)
	if err != nil {
		resp.Error = err.Error()
		return resp
	}
	resp.OK, resp.Data = true, data
	return resp
}

func (d *Daemon) supervisorEnvironmentCall(ctx context.Context, call supervisorEnvironmentRequest) (supervisorEnvironmentResponse, error) {
	// Stop may run a stop command and wait for the process group to exit.
	// Give it longer than the normal five-second service call deadline.
	if call.Action == "stop" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
	}
	client := d.supervisorCaller()
	if client == nil {
		return supervisorEnvironmentResponse{}, errors.New("supervisor environment service unavailable")
	}
	data, err := json.Marshal(call)
	if err != nil {
		return supervisorEnvironmentResponse{}, err
	}
	resp, err := client.Call(ctx, supervisor.ServiceRequestPayload{Op: supervisor.ServiceOpEnvironment, Data: data})
	if err != nil {
		return supervisorEnvironmentResponse{}, err
	}
	if !resp.OK {
		return supervisorEnvironmentResponse{}, fmt.Errorf("supervisor environment service: %s", resp.Error)
	}
	var result supervisorEnvironmentResponse
	if err := json.Unmarshal(resp.Data, &result); err != nil {
		return result, err
	}
	return result, nil
}

func (d *Daemon) serveSupervisorEnvironment(w http.ResponseWriter, r *http.Request, call supervisorEnvironmentRequest) {
	ctx := r.Context()
	wait := call.Action == "start" && call.Start.Wait
	if wait {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, environmentStartTimeout)
		defer cancel()
		call.Start.Wait = false
	}
	result, err := d.supervisorEnvironmentCall(ctx, call)
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	if result.Status != http.StatusOK {
		http.Error(w, result.Error, result.Status)
		return
	}
	if wait && result.Response.Environment != nil {
		current := result.Response.Environment
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for current.State == localenv.StateStarting {
			select {
			case <-ctx.Done():
				writeEnvironmentResponse(w, result.Response)
				return
			case <-ticker.C:
			}
			listed, err := d.supervisorEnvironmentCall(ctx, supervisorEnvironmentRequest{Task: call.Task, Action: "list"})
			if err != nil || listed.Status != http.StatusOK {
				if ctx.Err() != nil {
					writeEnvironmentResponse(w, result.Response)
					return
				}
				if err == nil {
					err = errors.New(listed.Error)
				}
				http.Error(w, err.Error(), http.StatusServiceUnavailable)
				return
			}
			for _, env := range listed.Response.Environments {
				if env.Key == current.Key {
					*current = env
					break
				}
			}
		}
	}
	writeEnvironmentResponse(w, result.Response)
}
