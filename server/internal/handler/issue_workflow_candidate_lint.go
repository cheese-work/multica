package handler

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/logger"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// candidateLintMaxBody bounds the request: a steps array is a few KiB.
const candidateLintMaxBody = 1 << 20

// WorkflowCandidateLintResponse is the lint result for one proposed steps
// array. Live says the agent and runtime rules judged current state. The
// digests are the ones the governed workflow.steps.set Read returns for the
// same steps, so a lint result can be tied to a card.
type WorkflowCandidateLintResponse struct {
	WorkflowLintResponse
	Live          bool   `json:"live"`
	Field         string `json:"field"`
	SourceVersion string `json:"source_version"`
	BaseSHA256    string `json:"base_sha256"`
	AfterSHA256   string `json:"after_sha256"`
	// HiddenHandlerSteps lists the candidate's own step keys whose agent the
	// caller may not see. The engine reports nothing about those agents, so a
	// consumer must not read the result as complete while this is non-empty.
	HiddenHandlerSteps []string `json:"hidden_handler_steps"`
}

// LintIssueWorkflowCandidate lints a complete candidate steps array for one
// stored workflow through the canonical engine and saves nothing (CHE-12292).
// It reads the same state as a save, with the live agent and runtime rules on,
// and never creates a row: the status catalog is read, not seeded. Any
// workspace member may call it, machine credentials included, because it is
// read-only; agent facts are filtered for the caller as in the GET lint.
func (h *Handler) LintIssueWorkflowCandidate(w http.ResponseWriter, r *http.Request) {
	workspaceID := h.resolveWorkspaceID(r)
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace id")
	if !ok {
		return
	}
	member, ok := h.requireWorkspaceMember(w, r, workspaceID, "workspace not found")
	if !ok {
		return
	}
	idUUID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "id"), "workflow id")
	if !ok {
		return
	}
	current, err := h.Queries.GetIssueWorkflow(r.Context(), db.GetIssueWorkflowParams{ID: idUUID, WorkspaceID: wsUUID})
	if err != nil {
		writeError(w, http.StatusNotFound, "workflow not found")
		return
	}

	var req struct {
		Steps json.RawMessage `json:"steps"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, candidateLintMaxBody))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil || decoder.Decode(&struct{}{}) != io.EOF {
		writeErrorCode(w, http.StatusBadRequest, "invalid_params", `the body must be one object with a "steps" array`)
		return
	}
	if len(bytes.TrimSpace(req.Steps)) == 0 || bytes.Equal(bytes.TrimSpace(req.Steps), []byte("null")) {
		writeErrorCode(w, http.StatusBadRequest, "invalid_params", `the body must be one object with a "steps" array`)
		return
	}

	ctx := r.Context()
	fail := func(err error) {
		slog.Warn("workflow candidate lint failed", append(logger.RequestAttrs(r), "workflow_id", uuidToString(current.ID), "error", err)...)
		writeCandidateLintError(w, err)
	}
	live, err := issueworkflow.DecodeSteps(current.Steps)
	if err != nil {
		fail(err)
		return
	}
	catalog, err := readWorkflowStatusCatalog(ctx, h.Queries, wsUUID)
	if err != nil {
		fail(err)
		return
	}
	after, err := workflowStepsAfterWith(ctx, h.Queries, current, req.Steps, catalog, false)
	if err != nil {
		fail(err)
		return
	}
	var projects []db.Project
	if current.IsDefault {
		projects, err = h.Queries.ListProjectsUsingDefaultIssueWorkflow(ctx, wsUUID)
	} else {
		projects, err = h.Queries.ListProjectsUsingIssueWorkflow(ctx, db.ListProjectsUsingIssueWorkflowParams{WorkspaceID: wsUUID, WorkflowID: current.ID})
	}
	if err != nil {
		fail(err)
		return
	}
	proposed := issueworkflow.Definition{ID: current.ID, Name: current.Name, IsDefault: current.IsDefault, Steps: after, IncludeChildPRs: current.IncludeChildPrs}
	proposed.MaxRunsPerIssue = int(current.MaxRunsPerIssue.Int32)
	findings, agents, err := h.lintProposedWithAgents(ctx, wsUUID, requestUserID(r), member.Role, current, proposed, catalog, projects, true)
	if err != nil {
		fail(err)
		return
	}

	hidden := []string{}
	for _, step := range after {
		if step.Handler.Type == issueworkflow.HandlerAgent && agents[step.Handler.ID].Hidden {
			hidden = append(hidden, step.StatusKey)
		}
	}
	writeJSON(w, http.StatusOK, WorkflowCandidateLintResponse{
		WorkflowLintResponse: lintResponse(current, findings),
		Live:                 true,
		Field:                workflowWriteField(live, after),
		SourceVersion:        issueWorkflowVersion(current.UpdatedAt),
		BaseSHA256:           workflowStepsHash(current.ID, live),
		AfterSHA256:          workflowStepsHash(current.ID, after),
		HiddenHandlerSteps:   hidden,
	})
}

// writeCandidateLintError answers a refused candidate with its code, and any
// other failure with a 500, so no failure can read as a clean result.
func writeCandidateLintError(w http.ResponseWriter, err error) {
	var coded decisionCodedRefusal
	var refusal decisionIntentRefusal
	switch {
	case errors.As(err, &coded):
		writeErrorCode(w, coded.status, coded.code, coded.message)
	case errors.As(err, &refusal) && refusal.status < http.StatusInternalServerError:
		code, message, found := strings.Cut(refusal.message, ": ")
		if !found {
			code, message = "invalid_workflow", refusal.message
		}
		writeErrorCode(w, http.StatusBadRequest, code, message)
	default:
		writeError(w, http.StatusInternalServerError, "failed to lint workflow")
	}
}
