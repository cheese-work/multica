package handler

import (
	"net/http"
	"strconv"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const (
	sessionReuseDefaultHours = 48
	sessionReuseMaxHours     = 720
)

// SessionReuseSplit is a reused/fresh count pair.
type SessionReuseSplit struct {
	Total  int `json:"total"`
	Reused int `json:"reused"`
	Fresh  int `json:"fresh"`
}

// SessionReuseStats aggregates the recorded issue-claim session-reuse decisions
// (CHE-12665) over a trailing window. A hit is a "resumed" decision; every other
// reason is a miss. StepChanged narrows the same split to claims whose workflow
// step differed from the prior run's. Reasons counts runs per bounded reason.
type SessionReuseStats struct {
	WindowHours int               `json:"window_hours"`
	Total       int               `json:"total"`
	Reused      int               `json:"reused"`
	Fresh       int               `json:"fresh"`
	StepChanged SessionReuseSplit `json:"step_changed"`
	Reasons     map[string]int    `json:"reasons"`
}

func parseSessionReuseHours(s string) int32 {
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return sessionReuseDefaultHours
	}
	if n > sessionReuseMaxHours {
		return sessionReuseMaxHours
	}
	return int32(n)
}

// aggregateSessionReuse sums the rows of agents in allowed. Pure: no I/O.
func aggregateSessionReuse(rows []db.GetSessionReuseStatsRow, allowed map[string]struct{}, hours int32) SessionReuseStats {
	out := SessionReuseStats{WindowHours: int(hours), Reasons: map[string]int{}}
	for _, row := range rows {
		if _, ok := allowed[uuidToString(row.AgentID)]; !ok || !row.Reason.Valid {
			continue
		}
		n := int(row.RunCount)
		reused := row.Reason.String == issueResumeReasonResumed
		out.Total += n
		out.Reasons[row.Reason.String] += n
		if reused {
			out.Reused += n
		} else {
			out.Fresh += n
		}
		if row.StepChanged {
			out.StepChanged.Total += n
			if reused {
				out.StepChanged.Reused += n
			} else {
				out.StepChanged.Fresh += n
			}
		}
	}
	return out
}

// GetSessionReuseStats returns the workspace's session-reuse hit/miss counts
// over a trailing window (default 48h, max 30 days), optionally for one agent.
// Agents the caller cannot access are left out, as on the activity endpoints.
func (h *Handler) GetSessionReuseStats(w http.ResponseWriter, r *http.Request) {
	workspaceID := h.resolveWorkspaceID(r)
	member, ok := h.workspaceMember(w, r, workspaceID)
	if !ok {
		return
	}
	hours := parseSessionReuseHours(r.URL.Query().Get("hours"))
	params := db.GetSessionReuseStatsParams{WorkspaceID: parseUUID(workspaceID), Hours: hours}
	if raw := r.URL.Query().Get("agent_id"); raw != "" {
		agentID, ok := parseUUIDOrBadRequest(w, raw, "agent_id")
		if !ok {
			return
		}
		params.AgentID = agentID
	}

	rows, err := h.Queries.GetSessionReuseStats(r.Context(), params)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to get session reuse stats")
		return
	}
	actorType, actorID := h.resolveActor(r, requestUserID(r), workspaceID)
	allowed, ok := h.accessibleAgentIDs(r.Context(), workspaceID, actorType, actorID, member.Role)
	if !ok {
		writeError(w, http.StatusInternalServerError, "failed to resolve agent access")
		return
	}
	writeJSON(w, http.StatusOK, aggregateSessionReuse(rows, allowed, hours))
}
