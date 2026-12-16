package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/multica-ai/multica/server/internal/decisionaction"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// issue.protected_path.allow_once (CHE-13086, slice 4 of CHE-13047): the push
// broker refuses a push that changes a protected path. The agent proposes this
// action with the branch and the head commit it was refused on; the workspace
// owner approves it on the card with a passkey, and the approval mints the
// one-time exception of CHE-13084 for that issue, branch and commit. The
// workspace policy is never read or written. The approval answers the card, so
// the decision delivery wakes the blocked run once, as it does for any action.
const protectedPathAllowOnceType = "issue.protected_path.allow_once"

// protectedPathAllowParams is the action's params. TTLSeconds is always set in
// the stored form, so the same proposal hashes the same.
type protectedPathAllowParams struct {
	IssueID    string   `json:"issue_id"`
	RepoID     string   `json:"repo_id"`
	Branch     string   `json:"branch"`
	HeadSHA    string   `json:"head_sha"`
	Paths      []string `json:"paths"`
	TTLSeconds int      `json:"ttl_seconds"`
	Reason     string   `json:"reason"`
}

// protectedPathAllowInput is a proposal: the lifetime may be left out.
type protectedPathAllowInput struct {
	IssueID    string   `json:"issue_id"`
	RepoID     string   `json:"repo_id"`
	Branch     string   `json:"branch"`
	HeadSHA    string   `json:"head_sha"`
	Paths      []string `json:"paths"`
	TTLSeconds *int     `json:"ttl_seconds"`
	Reason     string   `json:"reason"`
}

func (p protectedPathAllowParams) request() createProtectedPathExceptionRequest {
	ttl := p.TTLSeconds
	return createProtectedPathExceptionRequest{RepoID: p.RepoID, Branch: p.Branch, HeadSHA: p.HeadSHA, Paths: p.Paths, TTLSeconds: &ttl, Reason: p.Reason}
}

func init() {
	decisionaction.Register(&decisionaction.Definition{
		Type: protectedPathAllowOnceType, Version: 1, Passkey: decisionaction.PasskeyRequired, MinClass: "reversible",
		Target: decisionaction.TargetIssue, OwnerOnly: true,
		Template: decisionaction.Template{
			Title:   "Allow a protected-path push once",
			Summary: "Lets one push of the named commit to the named branch change the named protected paths, for a short time. The workspace policy does not change.",
		},
		Normalize: normalizeProtectedPathAllowOnce,
	})
	decisionActionExecutors[protectedPathAllowOnceType] = executeProtectedPathAllowOnceAction
}

func normalizeProtectedPathAllowOnce(raw json.RawMessage, slots []decisionaction.SecretSlot) (json.RawMessage, []decisionaction.SecretSlot, error) {
	refuse := func(format string, args ...any) (json.RawMessage, []decisionaction.SecretSlot, error) {
		return nil, nil, &decisionaction.Error{Code: decisionaction.CodeInvalidParams, Message: fmt.Sprintf(format, args...)}
	}
	if len(slots) > 0 {
		return refuse("%s takes no secret slots", protectedPathAllowOnceType)
	}
	var params protectedPathAllowInput
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&params); err != nil {
		return refuse("params: %v", err)
	}
	issueID, err := parseUUIDString(params.IssueID)
	if err != nil {
		return refuse("issue_id must be a UUID")
	}
	spec, msg := createProtectedPathExceptionRequest{
		RepoID: params.RepoID, Branch: params.Branch, HeadSHA: params.HeadSHA, Paths: params.Paths, TTLSeconds: params.TTLSeconds, Reason: params.Reason,
	}.validate()
	if msg != "" {
		return refuse("%s", msg)
	}
	paths := slices.Clone(spec.Paths)
	slices.Sort(paths)
	out, err := json.Marshal(protectedPathAllowParams{
		IssueID: uuidToString(issueID), RepoID: spec.RepoID, Branch: spec.Branch, HeadSHA: spec.HeadSHA,
		Paths: paths, TTLSeconds: spec.TTLSeconds, Reason: spec.Reason,
	})
	return out, nil, err
}

// executeProtectedPathAllowOnceAction mints the exception in the approval's
// transaction, with the audit row the owner's direct write has. The rules are
// checked again here: the allow table is code, but the issue can change between
// the request and the approval.
func executeProtectedPathAllowOnceAction(ctx context.Context, execution decisionActionExecution) (json.RawMessage, error) {
	var params protectedPathAllowParams
	if err := json.Unmarshal(execution.Action.Params, &params); err != nil {
		return nil, err
	}
	issueID, err := parseUUIDString(params.IssueID)
	if err != nil {
		return nil, err
	}
	queries := execution.Queries
	issue, err := queries.GetIssue(ctx, issueID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && issue.WorkspaceID != execution.Action.WorkspaceID) {
		return nil, actionFailure{Code: "issue_missing", Message: "the issue no longer exists in this workspace"}
	}
	if err != nil {
		return nil, err
	}
	spec, msg := params.request().validate()
	if msg != "" {
		return nil, actionFailure{Code: "invalid_exception", Message: msg}
	}
	member, err := queries.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{UserID: execution.Approver.UserID, WorkspaceID: execution.Action.WorkspaceID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, actionFailure{Code: "not_permitted", Message: "the approver is not a member of this workspace"}
	}
	if err != nil {
		return nil, err
	}
	grant, err := mintProtectedPathException(ctx, queries, issue, member.ID, spec)
	if err != nil {
		return nil, err
	}
	actor := auditActor{Type: "member", ID: execution.Approver.UserID, Source: "decision_action"}
	if err := insertAuditRow(ctx, queries, actor, auditInput{
		Kind: "issue.protected_path_exception.create", WorkspaceID: issue.WorkspaceID, TargetID: issue.ID,
		After: protectedPathExceptionAuditFields(grant, spec.Name),
	}); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{
		"grant_id": uuidToString(grant.ID), "issue_id": params.IssueID, "branch": spec.Branch, "head_sha": spec.HeadSHA,
		"paths": spec.Paths, "expires_at": grant.ExpiresAt.Time.UTC().Format(time.RFC3339),
	})
}

// protectedPathAllowOncePreview shows what the approval lets through. The
// workspace policy row is listed as unchanged so the approver sees the grant is
// not a policy edit.
func (handler *Handler) protectedPathAllowOncePreview(_ context.Context, action db.DecisionAction) ([]ActionPreviewField, error) {
	var params protectedPathAllowParams
	if err := json.Unmarshal(action.Params, &params); err != nil {
		return nil, err
	}
	sha := params.HeadSHA
	if len(sha) > 12 {
		sha = sha[:12]
	}
	return []ActionPreviewField{
		{"Push", "refused on protected paths", "allowed once: commit " + sha + " to " + params.Branch},
		{"Paths", "protected", strings.Join(params.Paths, ", ")},
		{"Repository ID", params.RepoID, params.RepoID},
		{"Expires", "no exception", strconv.Itoa((params.TTLSeconds+59)/60) + " min after approval"},
		{"Workspace policy", "unchanged", "unchanged"},
	}, nil
}
