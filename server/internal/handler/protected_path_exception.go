package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/logger"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Protected-path exceptions (CHE-13084, slice 2 of CHE-13047): a person lets one
// exact commit on one exact branch change named protected paths. The grant is a
// run_capability_grant row with pinned_branch set, so it is never an elevation
// of the run; only the push broker reads it. The workspace policy never changes.
const (
	maxExceptionTTLSeconds = 3600
	maxExceptionPaths      = 16
	exceptionScopePrefix   = "protected_paths:"
	// defaultExceptionPolicy is the policy the push broker enforces
	// (daemon.BrokerPolicyName).
	defaultExceptionPolicy = "default"
)

var exceptionRepoID = regexp.MustCompile(`^[1-9][0-9]{0,17}$`)

// validExceptionPattern is validPolicyPattern plus a parse check on every
// segment: the broker allows nothing for a pattern that does not parse, so a
// grant naming one could never do what the person meant.
func validExceptionPattern(p string) bool {
	if !validPolicyPattern(p) {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" {
			return false
		}
		if _, err := path.Match(seg, ""); err != nil {
			return false
		}
	}
	return true
}

var exceptionBranchRE = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,255}$`)

// validExceptionBranch accepts a short branch name: no refs/ prefix, no empty,
// dot-dot or dot segment, no leading or trailing slash.
func validExceptionBranch(b string) bool {
	if !exceptionBranchRE.MatchString(b) || strings.HasPrefix(b, "refs/") || strings.HasSuffix(b, ".lock") {
		return false
	}
	for _, seg := range strings.Split(b, "/") {
		if seg == "" || seg == "." || seg == ".." || strings.Contains(seg, "..") {
			return false
		}
	}
	return true
}

type createProtectedPathExceptionRequest struct {
	Name       string   `json:"name"`
	RepoID     string   `json:"repo_id"`
	Branch     string   `json:"branch"`
	HeadSHA    string   `json:"head_sha"`
	Paths      []string `json:"paths"`
	TTLSeconds *int     `json:"ttl_seconds"`
	Reason     string   `json:"reason"`
}

type protectedPathExceptionResponse struct {
	ID                string   `json:"id"`
	WorkspaceID       string   `json:"workspace_id"`
	IssueID           string   `json:"issue_id"`
	Name              string   `json:"name"`
	RepoID            string   `json:"repo_id"`
	Branch            string   `json:"branch"`
	HeadSHA           string   `json:"head_sha"`
	Paths             []string `json:"paths"`
	Reason            string   `json:"reason"`
	GrantedByMemberID string   `json:"granted_by_member_id"`
	CreatedAt         string   `json:"created_at"`
	ExpiresAt         string   `json:"expires_at"`
	RevokedAt         *string  `json:"revoked_at"`
	Active            bool     `json:"active"`
}

// exceptionPolicyName reads the policy a grant names back out of its scope.
func exceptionPolicyName(g db.RunCapabilityGrant) string {
	for _, s := range g.Scopes {
		if name, ok := strings.CutPrefix(s, exceptionScopePrefix); ok {
			return name
		}
	}
	return ""
}

func protectedPathExceptionToResponse(g db.RunCapabilityGrant, now time.Time) protectedPathExceptionResponse {
	resp := protectedPathExceptionResponse{
		ID: uuidToString(g.ID), WorkspaceID: uuidToString(g.WorkspaceID), IssueID: uuidToString(g.IssueID),
		Name: exceptionPolicyName(g), RepoID: g.PinnedRepoID.String, Branch: g.PinnedBranch.String, HeadSHA: g.PinnedHeadSha.String,
		Paths: append([]string{}, g.PinnedPaths...), Reason: g.Reason, GrantedByMemberID: uuidToString(g.GrantedByMemberID),
		CreatedAt: g.CreatedAt.Time.UTC().Format(time.RFC3339), ExpiresAt: g.ExpiresAt.Time.UTC().Format(time.RFC3339),
		Active: !g.RevokedAt.Valid && g.ExpiresAt.Time.After(now),
	}
	if g.RevokedAt.Valid {
		s := g.RevokedAt.Time.UTC().Format(time.RFC3339)
		resp.RevokedAt = &s
	}
	return resp
}

func protectedPathExceptionsToResponse(rows []db.RunCapabilityGrant) []protectedPathExceptionResponse {
	now := time.Now()
	out := make([]protectedPathExceptionResponse, 0, len(rows))
	for _, g := range rows {
		out = append(out, protectedPathExceptionToResponse(g, now))
	}
	return out
}

// protectedPathExceptionSpec is one validated exception: what the endpoint and
// the Allow once decision action both mint (CHE-13086).
type protectedPathExceptionSpec struct {
	Name, RepoID, Branch, HeadSHA string
	Paths                         []string
	TTLSeconds                    int
	Reason                        string
}

// validate applies every rule of an exception and returns the spec, or the
// message a caller shows when a field is refused.
func (req createProtectedPathExceptionRequest) validate() (protectedPathExceptionSpec, string) {
	name := req.Name
	if name == "" {
		name = defaultExceptionPolicy
	}
	if name != defaultExceptionPolicy {
		// The broker enforces only the policy named "default"; a grant for any
		// other name would be active and do nothing.
		return protectedPathExceptionSpec{}, "name must be \"" + defaultExceptionPolicy + "\": the push broker enforces only that policy"
	}
	if !exceptionRepoID.MatchString(req.RepoID) {
		return protectedPathExceptionSpec{}, "repo_id must be the numeric GitHub repository ID"
	}
	if !validExceptionBranch(req.Branch) {
		return protectedPathExceptionSpec{}, "branch must be a short branch name such as agent/x/task, without refs/ or '..'"
	}
	if !grantSHA.MatchString(req.HeadSHA) {
		return protectedPathExceptionSpec{}, "head_sha must be 40 lowercase hex characters"
	}
	paths := make([]string, 0, len(req.Paths))
	for _, p := range req.Paths {
		if !validExceptionPattern(p) {
			return protectedPathExceptionSpec{}, "paths must be relative, well-formed patterns without '..'"
		}
		if !slices.Contains(paths, p) {
			paths = append(paths, p)
		}
	}
	if len(paths) == 0 || len(paths) > maxExceptionPaths {
		return protectedPathExceptionSpec{}, "paths must hold 1 to 16 entries"
	}
	ttl := maxExceptionTTLSeconds
	if req.TTLSeconds != nil {
		ttl = *req.TTLSeconds
	}
	if ttl < 1 || ttl > maxExceptionTTLSeconds {
		return protectedPathExceptionSpec{}, "ttl_seconds must be 1 to 3600"
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" || utf8.RuneCountInString(reason) > maxGrantReasonLen {
		return protectedPathExceptionSpec{}, "reason is required and at most 1000 characters"
	}
	return protectedPathExceptionSpec{Name: name, RepoID: req.RepoID, Branch: req.Branch, HeadSHA: req.HeadSHA, Paths: paths, TTLSeconds: ttl, Reason: reason}, ""
}

// mintProtectedPathException stores one exception grant. It reads no policy and
// writes none: the workspace patterns stay as they are.
func mintProtectedPathException(ctx context.Context, q *db.Queries, issue db.Issue, memberID pgtype.UUID, spec protectedPathExceptionSpec) (db.RunCapabilityGrant, error) {
	return q.CreateProtectedPathExceptionGrant(ctx, db.CreateProtectedPathExceptionGrantParams{
		WorkspaceID: issue.WorkspaceID, IssueID: issue.ID, Scopes: []string{exceptionScopePrefix + spec.Name},
		GrantedByMemberID: memberID, TtlSeconds: float64(spec.TTLSeconds), Reason: spec.Reason,
		PinnedHeadSha: pgtype.Text{String: spec.HeadSHA, Valid: true},
		PinnedBranch:  pgtype.Text{String: spec.Branch, Valid: true}, PinnedPaths: spec.Paths,
		PinnedRepoID: pgtype.Text{String: spec.RepoID, Valid: true},
	})
}

// CreateProtectedPathException records one exception. Human owner/admin only:
// any agent credential gets 403 before the issue is read.
func (h *Handler) CreateProtectedPathException(w http.ResponseWriter, r *http.Request) {
	issue, member, ok := h.requireHumanIssueAdmin(w, r, "only a person can grant a protected-path exception")
	if !ok {
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 16<<10))
	if err != nil {
		writeError(w, http.StatusBadRequest, "failed to read request body")
		return
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	var req createProtectedPathExceptionRequest
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	spec, msg := req.validate()
	if msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	name := spec.Name

	tx, err := h.TxStarter.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create the exception")
		return
	}
	defer tx.Rollback(r.Context())
	qtx := h.Queries.WithTx(tx)
	grant, err := mintProtectedPathException(r.Context(), qtx, issue, member.ID, spec)
	if err != nil {
		slog.Warn("create protected-path exception failed", append(logger.RequestAttrs(r), "error", err)...)
		writeError(w, http.StatusInternalServerError, "failed to create the exception")
		return
	}
	if err := h.writeAudit(r.Context(), qtx, r, auditInput{
		Kind: "issue.protected_path_exception.create", WorkspaceID: issue.WorkspaceID, TargetID: issue.ID,
		After: protectedPathExceptionAuditFields(grant, name),
	}); err != nil {
		writeAuditFailure(w, r, err, "issue.protected_path_exception.create")
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create the exception")
		return
	}
	writeJSON(w, http.StatusCreated, protectedPathExceptionToResponse(grant, time.Now()))
}

// ListIssueProtectedPathExceptions lists one issue's exceptions: the live ones,
// or every one with ?include_inactive=true. Human owner/admin only.
func (h *Handler) ListIssueProtectedPathExceptions(w http.ResponseWriter, r *http.Request) {
	issue, _, ok := h.requireHumanIssueAdmin(w, r, "only a person can read protected-path exceptions")
	if !ok {
		return
	}
	rows, err := h.Queries.ListProtectedPathExceptionGrantsForIssue(r.Context(), db.ListProtectedPathExceptionGrantsForIssueParams{
		WorkspaceID: issue.WorkspaceID, IssueID: issue.ID, IncludeInactive: r.URL.Query().Get("include_inactive") == "true",
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list the exceptions")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"exceptions": protectedPathExceptionsToResponse(rows)})
}

// ListWorkspaceProtectedPathExceptions lists every live exception of a
// workspace, for the settings screen. Human owner/admin only.
func (h *Handler) ListWorkspaceProtectedPathExceptions(w http.ResponseWriter, r *http.Request) {
	id := workspaceIDFromURL(r, "id")
	actorType, _ := h.resolveActor(r, requestUserID(r), id)
	if isGovernedFieldMachineActor(r, actorType) {
		writeError(w, http.StatusForbidden, "only a person can read protected-path exceptions")
		return
	}
	member, ok := h.requireWorkspaceRole(w, r, id, "workspace not found", "owner", "admin")
	if !ok {
		return
	}
	rows, err := h.Queries.ListActiveProtectedPathExceptionGrants(r.Context(), member.WorkspaceID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list the exceptions")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"exceptions": protectedPathExceptionsToResponse(rows)})
}

// RevokeProtectedPathException ends one exception at once. Human owner/admin
// only. A grant that is not a protected-path exception of this issue, or is
// already revoked, is 404.
func (h *Handler) RevokeProtectedPathException(w http.ResponseWriter, r *http.Request) {
	issue, _, ok := h.requireHumanIssueAdmin(w, r, "only a person can revoke a protected-path exception")
	if !ok {
		return
	}
	grantID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "grantId"), "grant id")
	if !ok {
		return
	}
	tx, err := h.TxStarter.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to revoke the exception")
		return
	}
	defer tx.Rollback(r.Context())
	qtx := h.Queries.WithTx(tx)
	grant, err := qtx.RevokeProtectedPathExceptionGrant(r.Context(), db.RevokeProtectedPathExceptionGrantParams{
		ID: grantID, WorkspaceID: issue.WorkspaceID, IssueID: issue.ID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "exception not found")
		return
	}
	if err != nil {
		slog.Warn("revoke protected-path exception failed", append(logger.RequestAttrs(r), "error", err)...)
		writeError(w, http.StatusInternalServerError, "failed to revoke the exception")
		return
	}
	if err := h.writeAudit(r.Context(), qtx, r, auditInput{
		Kind: "issue.protected_path_exception.revoke", WorkspaceID: issue.WorkspaceID, TargetID: issue.ID,
		After: protectedPathExceptionAuditFields(grant, exceptionPolicyName(grant)),
	}); err != nil {
		writeAuditFailure(w, r, err, "issue.protected_path_exception.revoke")
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to revoke the exception")
		return
	}
	writeJSON(w, http.StatusOK, protectedPathExceptionToResponse(grant, time.Now()))
}

// GetDaemonTaskProtectedPathExceptions returns the live exceptions the push
// broker enforces for a task: those of the task's own issue that name the
// broker's policy. The broker reads it on a push that changes a protected path,
// so a revoke applies to the next push.
func (h *Handler) GetDaemonTaskProtectedPathExceptions(w http.ResponseWriter, r *http.Request) {
	task, workspaceID, ok := h.requireDaemonTaskAccessWithWorkspace(w, r, chi.URLParam(r, "taskId"))
	if !ok {
		return
	}
	if !task.IssueID.Valid {
		writeJSON(w, http.StatusOK, map[string]any{"exceptions": []protectedPathExceptionResponse{}})
		return
	}
	rows, err := h.Queries.ListLiveProtectedPathExceptionsForIssue(r.Context(), db.ListLiveProtectedPathExceptionsForIssueParams{
		WorkspaceID: parseUUID(workspaceID), IssueID: task.IssueID, Scope: exceptionScopePrefix + defaultExceptionPolicy,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read the exceptions")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"exceptions": protectedPathExceptionsToResponse(rows)})
}
