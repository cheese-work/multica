package handler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/agentconfig"
	"github.com/multica-ai/multica/server/internal/decisionaction"
	"github.com/multica-ai/multica/server/internal/decisiontx"
	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const runBudgetRaiseType = "issue.run_budget.raise"

// ActionPreviewField is one line of what an approval would change.
type ActionPreviewField struct {
	Label    string `json:"label"`
	Current  string `json:"current"`
	Proposed string `json:"proposed"`
}

// ActionPreview is the server's own rendering of an action, never agent text.
type ActionPreview struct {
	Fields []ActionPreviewField `json:"fields"`
	SHA256 string               `json:"sha256"`
}

// DecisionRequestCardAction is the action a request asks to approve. It stays on
// the card after approval so the card can show the outcome.
type DecisionRequestCardAction struct {
	ID            string `json:"id"`
	ActionType    string `json:"action_type"`
	PayloadSHA256 string `json:"payload_sha256"`
	State         string `json:"state"`
	// Preview is absent when the server cannot render the action as the
	// executor would run it now: an unknown type, or a state the executor refuses.
	Preview *ActionPreview `json:"preview,omitempty"`
	// PreviewUnavailable says why Preview is absent when the server knows the
	// reason (CHE-8772), so the card never ends at a bare "Details unavailable".
	PreviewUnavailable string `json:"preview_unavailable,omitempty"`
	// OwnerOnly: only the workspace owner may approve (the server refuses
	// anyone else with needs_owner); the card hides the approve button.
	OwnerOnly bool `json:"owner_only,omitempty"`
	// ConfigChange is the stored server preview of a pending config change,
	// the exact text whose digest approve checks. Absent for other actions.
	ConfigChange *ConfigChangeCard `json:"config_change,omitempty"`
	// Readback of a decided action (B v9 S9, CHE-5419): what the decision did, when and by
	// whom, and whether Revoke still applies. Empty while the action is pending.
	Effect       string `json:"effect,omitempty"`
	EffectReason string `json:"effect_reason,omitempty"`
	DecidedAt    string `json:"decided_at,omitempty"`
	DecidedBy    string `json:"decided_by_name,omitempty"`
	OnBehalfOf   string `json:"on_behalf_of_name,omitempty"`
	Revocable    bool   `json:"revocable"`
	// Revoke is the record of a revoke that happened.
	Revoke *CardRevoke `json:"revoke,omitempty"`
	// Receipt is what an executed run-budget raise or top-up did and where its run stands.
	Receipt *RunBudgetReceipt `json:"receipt,omitempty"`
}

// CardRevoke is who revoked an applied action, when, and why.
type CardRevoke struct {
	At     string `json:"at"`
	By     string `json:"by_name,omitempty"`
	Reason string `json:"reason"`
}

// ConfigChangeCard is a config change's stored preview and its digest.
type ConfigChangeCard struct {
	Field    string                `json:"field"`
	TargetID string                `json:"target_id"`
	Keys     []string              `json:"keys"`
	DiffKind string                `json:"diff_kind"`
	Diff     []decisiontx.DiffHunk `json:"diff"`
	// After is the value approve would write, as the server read it: a string
	// for text, a list of lines, or a JSON value.
	After        any            `json:"after"`
	BeforeSHA256 string         `json:"before_sha256"`
	AfterSHA256  string         `json:"after_sha256"`
	Meta         map[string]any `json:"meta,omitempty"`
	SHA256       string         `json:"sha256"`
}

// previewDigest is the digest of a preview's canonical fields.
func previewDigest(raw []byte) string {
	canonical, err := decisionaction.Canonical(raw)
	if err != nil {
		return ""
	}
	digest := sha256.Sum256(canonical)
	return hex.EncodeToString(digest[:])
}

// previewUnavailableError is a preview the server declines to render for a reason
// the person can act on. The reason is server text, never agent text.
type previewUnavailableError struct{ Reason string }

func (err previewUnavailableError) Error() string { return err.Reason }

func newActionPreview(fields []ActionPreviewField) (*ActionPreview, error) {
	raw, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	return &ActionPreview{Fields: fields, SHA256: previewDigest(raw)}, nil
}

func agentCreatePreviewFields(ctx context.Context, queries *db.Queries, workspaceID pgtype.UUID, params decisionaction.AgentCreateParams) ([]ActionPreviewField, error) {
	runtimeID, err := parseUUIDString(params.RuntimeID)
	if err != nil {
		return nil, err
	}
	runtime, err := queries.GetAgentRuntimeForWorkspace(ctx, db.GetAgentRuntimeForWorkspaceParams{ID: runtimeID, WorkspaceID: workspaceID})
	if err != nil {
		return nil, err
	}
	instructionDigest := sha256.Sum256([]byte(params.Instructions))
	skills := strings.Join(params.SkillIDs, ", ")
	if skills == "" {
		skills = "None"
	}
	return []ActionPreviewField{
		{"Name", "—", params.Name},
		{"Runtime", "—", runtime.Name},
		{"Model", "—", params.Model},
		{"Skills", "—", skills},
		{"Instructions SHA256", "—", hex.EncodeToString(instructionDigest[:])},
	}, nil
}

// decisionCardAction reads the request's action. A pending action gets a
// preview rendered from live state; any other state carries none. It returns nil
// when the request has no action.
func (handler *Handler) decisionCardAction(ctx context.Context, workspaceID, requestID pgtype.UUID) *DecisionRequestCardAction {
	action, err := handler.Queries.GetDecisionActionByRequest(ctx, db.GetDecisionActionByRequestParams{DecisionRequestID: requestID, WorkspaceID: workspaceID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		slog.WarnContext(ctx, "decision card action unreadable", "request_id", uuidToString(requestID), "error", err)
		return nil
	}
	card := &DecisionRequestCardAction{ID: uuidToString(action.ID), ActionType: action.ActionType, PayloadSHA256: action.PayloadSha256, State: action.State, OwnerOnly: actionOwnerOnly(action)}
	if action.State != "pending" {
		handler.fillCardReadback(ctx, card, action, requestID)
		return card
	}
	if _, configured := configChanges[action.ActionType]; configured {
		card.ConfigChange = handler.cardConfigChange(ctx, action)
		return card
	}
	fields, err := handler.cardPreviewFields(ctx, action)
	if err == nil && len(fields) > 0 {
		card.Preview, err = newActionPreview(fields)
	}
	var unavailable previewUnavailableError
	if errors.As(err, &unavailable) {
		card.PreviewUnavailable = unavailable.Reason
		return card
	}
	if err != nil {
		slog.WarnContext(ctx, "decision card preview unavailable", "action_id", card.ID, "action_type", action.ActionType, "error", err)
		card.Preview = nil
	}
	return card
}

// cardConfigChange reads the preview stored with the action, the one approve
// checks by digest. It quotes agent settings, so it is withheld for an agent
// the card's human could not view. Any unreadable part gives no preview, and the
// client then offers no approve.
func (handler *Handler) cardConfigChange(ctx context.Context, action db.DecisionAction) *ConfigChangeCard {
	var stored struct {
		Preview       ConfigChangeCard `json:"preview"`
		PreviewSHA256 string           `json:"preview_sha256"`
	}
	if err := json.Unmarshal(action.Preconditions, &stored); err != nil || stored.PreviewSHA256 == "" || stored.Preview.Field == "" {
		slog.WarnContext(ctx, "decision card config change unreadable", "action_id", uuidToString(action.ID), "error", err)
		return nil
	}
	if stored.Preview.Field == decisionaction.ConfigBatchDeleteField {
		request, err := handler.Queries.GetDecisionRequest(ctx, db.GetDecisionRequestParams{WorkspaceID: action.WorkspaceID, ID: action.DecisionRequestID})
		if err == nil {
			err = handler.batchDeleteAgentsVisible(ctx, action.WorkspaceID, action.Params, request.HumanUserID)
		}
		if err != nil {
			slog.WarnContext(ctx, "decision card config change withheld", "action_id", uuidToString(action.ID), "error", err)
			return nil
		}
	} else if stored.Preview.Field == decisionaction.ConfigBatchWriteField {
		request, err := handler.Queries.GetDecisionRequest(ctx, db.GetDecisionRequestParams{WorkspaceID: action.WorkspaceID, ID: action.DecisionRequestID})
		if err == nil {
			err = handler.batchWriteAgentsVisible(ctx, action.WorkspaceID, action.Params, request.HumanUserID)
		}
		if err != nil {
			slog.WarnContext(ctx, "decision card config change withheld", "action_id", uuidToString(action.ID), "error", err)
			return nil
		}
	} else if stored.Preview.Field == decisionaction.AgentSkillsTrimBatchField {
		request, err := handler.Queries.GetDecisionRequest(ctx, db.GetDecisionRequestParams{WorkspaceID: action.WorkspaceID, ID: action.DecisionRequestID})
		if err == nil {
			err = handler.skillTrimBatchAgentsVisible(ctx, action.WorkspaceID, action.Params, request.HumanUserID)
		}
		if err != nil {
			slog.WarnContext(ctx, "decision card config change withheld", "action_id", uuidToString(action.ID), "error", err)
			return nil
		}
	} else if strings.HasPrefix(stored.Preview.Field, "agent.") {
		request, err := handler.Queries.GetDecisionRequest(ctx, db.GetDecisionRequestParams{WorkspaceID: action.WorkspaceID, ID: action.DecisionRequestID})
		if err == nil {
			_, err = handler.agentForAction(ctx, action.WorkspaceID, stored.Preview.TargetID, request.HumanUserID)
		}
		if err != nil {
			slog.WarnContext(ctx, "decision card config change withheld", "action_id", uuidToString(action.ID), "error", err)
			return nil
		}
	}
	card := stored.Preview
	card.SHA256 = stored.PreviewSHA256
	handler.nameStoredDelegatedWrites(ctx, action, &card)
	if card.Keys == nil {
		card.Keys = []string{}
	}
	// A preview stored before diff_kind existed is the json kind.
	if card.DiffKind == "" {
		card.DiffKind = "json"
	}
	if card.Diff == nil {
		card.Diff = []decisiontx.DiffHunk{}
	}
	return &card
}

// cardPreviewFields renders the preview for the request's human, the only
// reader of the card. A preview names or quotes agent settings, so it is
// withheld for an agent that human could not view: the executor refuses the
// same case at approval, after the disclosure.
func (handler *Handler) cardPreviewFields(ctx context.Context, action db.DecisionAction) ([]ActionPreviewField, error) {
	request, err := handler.Queries.GetDecisionRequest(ctx, db.GetDecisionRequestParams{WorkspaceID: action.WorkspaceID, ID: action.DecisionRequestID})
	if err != nil {
		return nil, err
	}
	return handler.actionPreviewFields(ctx, action, request.HumanUserID)
}

// actionPreviewFields renders the values the executor will check, read
// without writing. An unknown type or a state the executor would refuse gives
// no fields, so the client shows "details unavailable".
func (handler *Handler) actionPreviewFields(ctx context.Context, action db.DecisionAction, viewer pgtype.UUID) ([]ActionPreviewField, error) {
	switch action.ActionType {
	case "agent.create":
		var params decisionaction.AgentCreateParams
		if err := json.Unmarshal(action.Params, &params); err != nil {
			return nil, err
		}
		return agentCreatePreviewFields(ctx, handler.Queries, action.WorkspaceID, params)
	case runBudgetRaiseType:
		var params decisionaction.RunBudgetRaiseParams
		if err := json.Unmarshal(action.Params, &params); err != nil {
			return nil, err
		}
		snapshot, err := handler.openBudgetSnapshot(ctx, params.IssueID, params.WindowID)
		if err != nil || snapshot == nil {
			return nil, err
		}
		if params.NewCap <= snapshot.RunsLimit {
			// The executor refuses a raise that does not raise (stale_cap).
			return nil, previewUnavailableError{fmt.Sprintf("The run cap is already %d; this request asks for %d, which does not raise it. Reject it and ask again with a total above %d.", snapshot.RunsLimit, params.NewCap, snapshot.RunsLimit)}
		}
		delta := int64(params.NewCap - snapshot.RunsLimit)
		return []ActionPreviewField{
			{"Run cap", strconv.Itoa(snapshot.RunsLimit), strconv.Itoa(params.NewCap)},
			{"Runs left", strconv.FormatInt(snapshot.RunsLeft, 10), strconv.FormatInt(snapshot.RunsLeft+delta, 10)},
		}, nil
	case runBudgetTopUpType:
		var params decisionaction.RunBudgetTopUpParams
		if err := json.Unmarshal(action.Params, &params); err != nil {
			return nil, err
		}
		snapshot, err := handler.openBudgetSnapshot(ctx, params.IssueID, params.WindowID)
		if err != nil || snapshot == nil {
			return nil, err
		}
		return []ActionPreviewField{{"Runs used", strconv.FormatInt(snapshot.RunsUsed, 10), "0"}}, nil
	case runGuardAllowType:
		var params decisionaction.RunGuardAllowParams
		if err := json.Unmarshal(action.Params, &params); err != nil {
			return nil, err
		}
		issueID, err := parseUUIDString(params.IssueID)
		if err != nil {
			return nil, err
		}
		limit, err := service.WeeklyRunGuardLimit(ctx, handler.Queries, issueID)
		if err != nil || limit <= 0 {
			return nil, err
		}
		return []ActionPreviewField{{"Weekly run limit", strconv.FormatInt(limit, 10), strconv.FormatInt(limit+int64(params.Runs), 10)}}, nil
	case issueWorkflowSetType:
		return handler.issueWorkflowSetPreview(ctx, action)
	case issueProjectSetType, issueProjectQuickSetType:
		return handler.issueProjectSetPreview(ctx, action)
	case projectWorkflowQuickSetType:
		return handler.projectWorkflowQuickSetPreview(ctx, action)
	case projectWorkflowSetType:
		return handler.projectWorkflowSetPreview(ctx, action)
	case projectStatusSetType:
		return handler.projectStatusSetPreview(ctx, action)
	case decisionaction.GitHubRepoCreate:
		return handler.githubRepoCreatePreview(ctx, action)
	case protectedPathAllowOnceType:
		return handler.protectedPathAllowOncePreview(ctx, action)
	case "agent.env.patch":
		return handler.envPatchPreview(ctx, action, viewer)
	case "agent.copy":
		return handler.agentCopyPreview(ctx, action, viewer)
	case agentPauseAction, agentResumeAction:
		return handler.agentSchedulingPreview(ctx, action, viewer)
	case "doop.deploy_lift":
		// No row to read: the approver signs the marker and repository themselves.
		var params decisionaction.DoopDeployLiftParams
		if err := json.Unmarshal(action.Params, &params); err != nil {
			return nil, err
		}
		return []ActionPreviewField{
			{"Deploy train", "held", "lifted"},
			{"Repository", params.Repo, params.Repo},
			{"Train marker", params.MarkerValue, params.MarkerValue},
		}, nil
	}
	return nil, nil
}

// openBudgetSnapshot reads the issue's run budget as the executor does. It
// reports why there is none to show when the issue is unbudgeted or its window
// is no longer the one the action names (the executor ends both with a failure).
func (handler *Handler) openBudgetSnapshot(ctx context.Context, issueID, windowID string) (*service.RunBudgetSnapshot, error) {
	id, err := parseUUIDString(issueID)
	if err != nil {
		return nil, err
	}
	issue, err := handler.Queries.GetIssue(ctx, id)
	if err != nil {
		return nil, err
	}
	snapshot, err := service.LoadRunBudgetSnapshot(ctx, handler.Queries, issue)
	if err != nil {
		return nil, err
	}
	if !snapshot.Budgeted {
		return nil, previewUnavailableError{"The issue has no run budget now, so there is nothing to raise. Reject this request."}
	}
	if snapshot.WindowID != windowID {
		return nil, previewUnavailableError{"The run budget window changed since this was requested. Reject it and ask again."}
	}
	return &snapshot, nil
}

// envPatchPreview names the agent and the env keys the patch sets or removes;
// values are secrets and never leave the server.
func (handler *Handler) envPatchPreview(ctx context.Context, action db.DecisionAction, viewer pgtype.UUID) ([]ActionPreviewField, error) {
	var params decisionaction.EnvPatchParams
	if err := json.Unmarshal(action.Params, &params); err != nil {
		return nil, err
	}
	agent, err := handler.agentForAction(ctx, action.WorkspaceID, params.AgentID, viewer)
	if err != nil {
		return nil, err
	}
	existing, err := handler.agentCustomEnv(agent)
	if err != nil {
		return nil, err
	}
	fields := []ActionPreviewField{{"Agent", agent.Name, agent.Name}}
	setKeys := make([]string, 0, len(params.Set))
	for key := range params.Set {
		setKeys = append(setKeys, key)
	}
	if len(setKeys) > 0 {
		fields = append(fields, ActionPreviewField{"Set keys", keysPresent(existing, setKeys), joinKeys(setKeys)})
	}
	if len(params.Unset) > 0 {
		fields = append(fields, ActionPreviewField{"Unset keys", keysPresent(existing, params.Unset), "removed"})
	}
	return fields, nil
}

// agentCopyPreview lists every setting the copy will run with, next to the
// source's value: the approver signs the whole execution profile, not only the
// name. The copy never carries the source's env or MCP config.
func (handler *Handler) agentCopyPreview(ctx context.Context, action db.DecisionAction, viewer pgtype.UUID) ([]ActionPreviewField, error) {
	var params decisionaction.AgentCopyParams
	if err := json.Unmarshal(action.Params, &params); err != nil {
		return nil, err
	}
	source, err := handler.agentForAction(ctx, action.WorkspaceID, params.SourceAgentID, viewer)
	if err != nil {
		return nil, err
	}
	runtimeID, err := parseUUIDStrict(params.RuntimeID)
	if err != nil {
		return nil, fmt.Errorf("copy target runtime: %w", err)
	}
	target, err := handler.runtimeForAction(ctx, action.WorkspaceID, runtimeID, viewer)
	if err != nil {
		return nil, err
	}
	current := runtimeLabel{id: source.RuntimeID}
	if source.RuntimeID.Valid {
		if runtime, err := handler.Queries.GetAgentRuntime(ctx, source.RuntimeID); err == nil {
			current = runtimeLabel{id: runtime.ID, name: runtime.Name, provider: runtime.Provider}
		}
	}
	targets, err := handler.Queries.ListAgentInvocationTargets(ctx, source.ID)
	if err != nil {
		return nil, err
	}
	skills, err := handler.Queries.ListAgentSkills(ctx, source.ID)
	if err != nil {
		return nil, err
	}
	access, skillNames := inheritedAccess(source, targets), inheritedSkills(skills)
	proposedInstructions := source.Instructions
	if params.Instructions != nil {
		proposedInstructions = *params.Instructions
	}
	maxConcurrent := params.MaxConcurrentTasks
	if maxConcurrent == 0 {
		maxConcurrent = agentconfig.DefaultMaxConcurrentTasks
	}
	customArgs, err := handler.agentCustomArgs(source)
	if err != nil {
		return nil, err
	}
	return []ActionPreviewField{
		{"Agent", source.Name, params.Name},
		{"Runtime", current.String(), runtimeLabel{id: target.ID, name: target.Name, provider: target.Provider}.String()},
		{"Instructions", source.Instructions, proposedInstructions},
		{"Description", source.Description, params.Description},
		{"Model", orDefault(source.Model.String), orDefault(params.Model)},
		{"Thinking level", orDefault(source.ThinkingLevel.String), orDefault(params.ThinkingLevel)},
		{"Service tier", orDefault(source.ServiceTier.String), orDefault(params.ServiceTier)},
		{"Custom args", orNone(strings.Join(customArgs, " ")), orNone(strings.Join(params.CustomArgs, " "))},
		{"Max concurrent tasks", fmt.Sprint(source.MaxConcurrentTasks), fmt.Sprint(maxConcurrent)},
		{"Conversation starters", startersLabel(source.ConversationStarters), startersParamsLabel(params.ConversationStarters)},
		{"Avatar", source.AvatarUrl.String, avatarLabel(params.AvatarURL)},
		{"Who can invoke", access, access},
		{"Skills", skillNames, skillNames},
	}, nil
}

// inheritedAccess and inheritedSkills show what a copy takes over unchanged
// from the source: permission mode, invocation targets and skills.
func inheritedAccess(source db.Agent, targets []db.AgentInvocationTarget) string {
	labels := make([]string, len(targets))
	for i, target := range targets {
		labels[i] = target.TargetType + ":" + uuidToString(target.TargetID)
	}
	sort.Strings(labels)
	return source.PermissionMode + ": " + orNone(strings.Join(labels, ", "))
}

func inheritedSkills(skills []db.Skill) string {
	names := make([]string, len(skills))
	for i, skill := range skills {
		names[i] = skill.Name
	}
	sort.Strings(names)
	return orNone(strings.Join(names, ", "))
}

type runtimeLabel struct {
	id             pgtype.UUID
	name, provider string
}

func (label runtimeLabel) String() string {
	if label.name == "" {
		return uuidToString(label.id)
	}
	return fmt.Sprintf("%s (%s)", label.name, label.provider)
}

func orDefault(value string) string {
	if value == "" {
		return "default"
	}
	return value
}

func orNone(value string) string {
	if value == "" {
		return "none"
	}
	return value
}

func startersParamsLabel(starters []decisionaction.ConversationStarter) string {
	parts := make([]string, len(starters))
	for i, starter := range starters {
		parts[i] = starter.Label + ": " + starter.Prompt
	}
	return orNone(strings.Join(parts, "; "))
}

func startersLabel(raw []byte) string {
	var starters []decisionaction.ConversationStarter
	_ = json.Unmarshal(raw, &starters)
	return startersParamsLabel(starters)
}

// avatarLabel: a copy without a named image gets a random emoji.
func avatarLabel(requested *string) string {
	if requested == nil || *requested == "" {
		return "random emoji"
	}
	return *requested
}

// runtimeForAction reads the target runtime as the executor accepts it: in the
// card's workspace and usable by the viewer. Anything else is an error, so the
// card shows "details unavailable" and names nothing about the runtime.
func (handler *Handler) runtimeForAction(ctx context.Context, workspaceID, runtimeID, viewer pgtype.UUID) (db.AgentRuntime, error) {
	runtime, err := handler.Queries.GetAgentRuntimeForWorkspace(ctx, db.GetAgentRuntimeForWorkspaceParams{ID: runtimeID, WorkspaceID: workspaceID})
	if err != nil {
		return db.AgentRuntime{}, err
	}
	member, err := handler.Queries.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{UserID: viewer, WorkspaceID: workspaceID})
	if err != nil {
		return db.AgentRuntime{}, err
	}
	if !service.RuntimeAllowsUser(runtime, member.UserID) {
		return db.AgentRuntime{}, errors.New("the card's recipient cannot use the action's runtime")
	}
	return runtime, nil
}

func (handler *Handler) agentForAction(ctx context.Context, workspaceID pgtype.UUID, agentID string, viewer pgtype.UUID) (db.Agent, error) {
	id, err := parseUUIDStrict(agentID)
	if err != nil {
		return db.Agent{}, fmt.Errorf("action target agent: %w", err)
	}
	agent, err := handler.Queries.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: id, WorkspaceID: workspaceID})
	if err != nil {
		return db.Agent{}, err
	}
	member, err := handler.Queries.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{UserID: viewer, WorkspaceID: workspaceID})
	if err != nil {
		return db.Agent{}, err
	}
	targets, err := handler.Queries.ListAgentInvocationTargets(ctx, agent.ID)
	if err != nil {
		return db.Agent{}, err
	}
	if !memberAllowedToViewAgent(agent, targets, uuidToString(viewer), member.Role) {
		return db.Agent{}, errors.New("the card's recipient cannot view the action's agent")
	}
	return agent, nil
}

func joinKeys(keys []string) string {
	sorted := append([]string(nil), keys...)
	sort.Strings(sorted)
	return strings.Join(sorted, ", ")
}

// keysPresent lists, of keys, those the agent's env already has ("none" if no one).
func keysPresent(existing map[string]string, keys []string) string {
	var present []string
	for _, key := range keys {
		if _, found := existing[key]; found {
			present = append(present, key)
		}
	}
	if len(present) == 0 {
		return "none"
	}
	return joinKeys(present)
}

// fillCardReadback adds what a decided action did, when, by whom and whether Revoke
// still applies. Names come from the global user table, so a departed member still renders.
func (handler *Handler) fillCardReadback(ctx context.Context, card *DecisionRequestCardAction, action db.DecisionAction, requestID pgtype.UUID) {
	var reason *string
	card.Effect, reason = decisionEffectOf(action)
	if reason != nil {
		card.EffectReason = *reason
	}
	card.Revocable = handler.revocableNow(ctx, action)
	card.Receipt = runBudgetReceipt(ctx, handler.Queries, action)
	decidedAt := action.ApprovedAt
	switch {
	case action.State == "expired":
		decidedAt = action.ExpiresAt
	case !decidedAt.Valid:
		decidedAt = action.UpdatedAt
	}
	if decidedAt.Valid {
		card.DecidedAt = timestampToString(decidedAt)
	}
	request, _ := handler.Queries.GetDecisionRequest(ctx, db.GetDecisionRequestParams{WorkspaceID: action.WorkspaceID, ID: requestID})
	names := map[pgtype.UUID]string{}
	if users, err := handler.Queries.GetUsersByIDs(ctx, distinctUUIDs(action.ApprovedByUserID, action.RevokedByUserID, request.HumanUserID)); err == nil {
		for _, user := range users {
			names[user.ID] = user.Name
		}
	}
	if action.State != "expired" {
		card.DecidedBy = names[action.ApprovedByUserID]
		card.OnBehalfOf = names[request.HumanUserID]
	}
	if action.RevokedAt.Valid {
		card.Revoke = &CardRevoke{At: timestampToString(action.RevokedAt), By: names[action.RevokedByUserID], Reason: action.RevokeReason.String}
	}
}

// nameStoredDelegatedWrites gives a delegated-writes preview stored before CHE-13224 (a JSON diff of agent ids and
// dotted field keys) the same named lines a new preview carries. Only the diff the card shows changes: the stored
// preview, its digest and the raw before and after stay exactly as the approval checks them.
func (handler *Handler) nameStoredDelegatedWrites(ctx context.Context, action db.DecisionAction, card *ConfigChangeCard) {
	if card.Field != delegatedWritesField || card.DiffKind != "json" {
		return
	}
	var stored struct {
		Preview struct {
			Before DelegatedWritesConfig `json:"before"`
			After  DelegatedWritesConfig `json:"after"`
		} `json:"preview"`
	}
	if err := json.Unmarshal(action.Preconditions, &stored); err != nil {
		return
	}
	names := delegatedAgentNames(ctx, handler.Queries, action.WorkspaceID, stored.Preview.Before, stored.Preview.After)
	hunks, err := decisiontx.Diff(
		strings.Join(delegatedWritesLines(stored.Preview.Before, names), "\n"),
		strings.Join(delegatedWritesLines(stored.Preview.After, names), "\n"),
	)
	if err != nil {
		return // too large to name: the card keeps the stored diff
	}
	if hunks == nil {
		hunks = []decisiontx.DiffHunk{}
	}
	card.Diff, card.DiffKind = hunks, "lines"
}
