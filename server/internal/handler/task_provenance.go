package handler

import (
	"context"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// TaskProvenance is the flat, scannable "who ran this" record on a run
// (CHE-12126). Every field is derived from stored data, never from the agent's
// current settings, and is null when unrecorded (older runs) so the UI can show
// a dash instead of a guess.
type TaskProvenance struct {
	RuntimeName   *string `json:"runtime_name"`   // runtime's custom name, else its registered name
	HostName      *string `json:"host_name"`      // runtime device name, e.g. the machine hostname
	Model         *string `json:"model"`          // applied model if reported, else claimed model
	PresetName    string  `json:"preset_name"`    // "default" when the run used no preset
	ThinkingLevel *string `json:"thinking_level"` // applied level if reported, else claimed
	ContextCap    *string `json:"context_cap"`    // preset context args, space-joined
	// SessionResume is the issue-claim session-reuse decision for this run;
	// null when it was not recorded (older runs, rerun and chat claims).
	SessionResume *TaskSessionResume `json:"session_resume"`
}

// TaskSessionResume is one issue-claim session-reuse decision. Reused is the
// hit/miss bit; Reason is the bounded issueResumeReason* value that explains a
// miss (for example claude_cache_ttl) and is "resumed" on a hit. StepChanged is
// true when the prior run was on a different workflow step.
type TaskSessionResume struct {
	Reused      bool   `json:"reused"`
	Reason      string `json:"reason"`
	StepChanged bool   `json:"step_changed"`
}

func nonEmptyPtr(s string) *string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return &s
}

// buildTaskProvenance is pure: rt and ag may be nil. Unset run fields fall back
// to the agent's configured model and thinking level (older runs recorded none).
func buildTaskProvenance(t db.AgentTaskQueue, rt *db.AgentRuntime, ag *db.Agent) *TaskProvenance {
	p := &TaskProvenance{PresetName: "default"}
	if rt != nil {
		if rt.CustomName.Valid {
			p.RuntimeName = nonEmptyPtr(rt.CustomName.String)
		}
		if p.RuntimeName == nil {
			p.RuntimeName = nonEmptyPtr(rt.Name)
		}
		p.HostName = nonEmptyPtr(rt.DeviceInfo)
	}
	model, thinking, args := t.ClaimedModel, t.ClaimedThinkingLevel, jsonStrings(t.ClaimedContextArgs)
	if t.AppliedReportedAt.Valid {
		if t.AppliedModel.Valid {
			model = t.AppliedModel
		}
		if t.AppliedThinkingLevel.Valid {
			thinking = t.AppliedThinkingLevel
		}
		if a := jsonStrings(t.AppliedContextArgs); len(a) > 0 {
			args = a
		}
	}
	if ag != nil {
		if strings.TrimSpace(model.String) == "" {
			model = ag.Model
		}
		if strings.TrimSpace(thinking.String) == "" {
			thinking = ag.ThinkingLevel
		}
	}
	p.Model = nonEmptyPtr(model.String)
	p.ThinkingLevel = nonEmptyPtr(thinking.String)
	p.ContextCap = nonEmptyPtr(strings.Join(args, " "))
	if t.PresetName.Valid && strings.TrimSpace(t.PresetName.String) != "" {
		p.PresetName = t.PresetName.String
	}
	if r := strings.TrimSpace(t.SessionResumeReason.String); t.SessionResumeReason.Valid && r != "" {
		p.SessionResume = &TaskSessionResume{
			Reused:      r == issueResumeReasonResumed,
			Reason:      r,
			StepChanged: t.SessionResumeStepChanged.Valid && t.SessionResumeStepChanged.Bool,
		}
	}
	return p
}

// hydrateTaskProvenance fills resp[i].Provenance with one batched runtime read.
// Best effort: a failed lookup still yields the task-derived fields.
func (h *Handler) hydrateTaskProvenance(ctx context.Context, r *http.Request, tasks []db.AgentTaskQueue, resp []AgentTaskResponse) {
	if len(tasks) == 0 || len(tasks) != len(resp) {
		return
	}
	seen := map[string]bool{}
	var ids []pgtype.UUID
	for _, t := range tasks {
		if k := uuidToString(t.RuntimeID); t.RuntimeID.Valid && !seen[k] {
			seen[k] = true
			ids = append(ids, t.RuntimeID)
		}
	}
	byID := map[string]*db.AgentRuntime{}
	if len(ids) > 0 {
		if rows, err := h.Queries.GetAgentRuntimes(ctx, ids); err == nil {
			for i := range rows {
				byID[uuidToString(rows[i].ID)] = &rows[i]
			}
		}
	}
	agents := map[string]*db.Agent{}
	for _, t := range tasks {
		k := uuidToString(t.AgentID)
		if _, done := agents[k]; done || !t.AgentID.Valid {
			continue
		}
		agents[k] = nil
		if ag, err := h.Queries.GetAgent(ctx, t.AgentID); err == nil {
			agents[k] = &ag
		}
	}
	for i, t := range tasks {
		if resp[i].Restricted {
			continue
		}
		resp[i].Provenance = buildTaskProvenance(t, byID[uuidToString(t.RuntimeID)], agents[uuidToString(t.AgentID)])
	}
}
