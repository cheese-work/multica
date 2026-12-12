package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/decisionaction"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// batchDeleteApplyHook lets tests inject an error after any item update inside
// Apply to prove Postgres savepoint rollback restores every earlier target.
var batchDeleteApplyHook atomic.Pointer[func(item decisionaction.ConfigBatchDeleteItem) error]

func init() {
	registerConfigChange(decisionaction.ConfigBatchDelete, configChange{
		Fields:     []string{decisionaction.ConfigBatchDeleteField},
		Authorize:  authorizeBatchDelete,
		Lock:       lockBatchDeleteTargets,
		Read:       readBatchDelete,
		Apply:      applyBatchDelete,
		Publish:    publishBatchDelete,
		QueueField: decisionaction.ConfigBatchDeleteField,
	})
}

func parseBatchDeleteParams(workspaceID pgtype.UUID, raw json.RawMessage, status int) (decisionaction.ConfigBatchDeleteParams, error) {
	var params decisionaction.ConfigBatchDeleteParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return params, decisionIntentRefusal{http.StatusBadRequest, decisionaction.CodeInvalidParams + ": invalid config.batch.delete params"}
	}
	if wsID, err := parseUUIDStrict(params.WorkspaceID); err != nil || wsID != workspaceID {
		return params, targetMismatch("workspace", "the workspace of this request", status)
	}
	if len(params.Items) == 0 || len(params.Items) > decisionaction.MaxBatchDeleteItems {
		return params, decisionIntentRefusal{http.StatusBadRequest, decisionaction.CodeInvalidParams + ": empty or oversized batch"}
	}
	return params, nil
}

func authorizeBatchDelete(ctx context.Context, queries *db.Queries, workspaceID, proposer pgtype.UUID, raw json.RawMessage, read configChangeRead) error {
	params, err := parseBatchDeleteParams(workspaceID, raw, http.StatusBadRequest)
	if err != nil {
		return err
	}
	for _, item := range params.Items {
		if item.Field == workspaceContextField {
			return authorizeWorkspaceContextProposer(ctx, queries, workspaceID, proposer, raw, read)
		}
	}
	return nil
}

func lockBatchDeleteTargets(ctx context.Context, queries *db.Queries, workspaceID pgtype.UUID, raw json.RawMessage) error {
	params, err := parseBatchDeleteParams(workspaceID, raw, http.StatusConflict)
	if err != nil {
		return err
	}
	var agentIDs, squadIDs []pgtype.UUID
	hasWorkspace := false
	for _, item := range params.Items {
		id, err := parseUUIDStrict(item.TargetID)
		if err != nil {
			return decisionIntentRefusal{http.StatusConflict, decisionaction.CodeInvalidParams + ": invalid item target_id"}
		}
		switch item.Field {
		case agentInstructionsField:
			agentIDs = append(agentIDs, id)
		case "squad.instructions":
			squadIDs = append(squadIDs, id)
		case workspaceContextField:
			if id != workspaceID {
				return targetMismatch("workspace", "the workspace of this request", http.StatusConflict)
			}
			hasWorkspace = true
		}
	}
	if len(agentIDs) > 0 {
		locked, err := queries.LockDecisionAgentsNowait(ctx, db.LockDecisionAgentsNowaitParams{WorkspaceID: workspaceID, Ids: agentIDs})
		if err != nil {
			return err
		}
		if len(locked) != len(agentIDs) {
			return errAgentTargetOutside
		}
	}
	for _, id := range squadIDs {
		_, err := queries.LockDecisionSquadNowait(ctx, db.LockDecisionSquadNowaitParams{ID: id, WorkspaceID: workspaceID})
		if errors.Is(err, pgx.ErrNoRows) {
			return targetMismatch("squad", "a squad of this workspace", http.StatusConflict)
		}
		if err != nil {
			return err
		}
	}
	if hasWorkspace {
		if _, err := queries.LockDecisionWorkspaceNowait(ctx, workspaceID); err != nil {
			return err
		}
	}
	return nil
}

func readBatchDelete(ctx context.Context, queries *db.Queries, workspaceID pgtype.UUID, raw json.RawMessage) (configChangeRead, error) {
	params, err := parseBatchDeleteParams(workspaceID, raw, http.StatusBadRequest)
	if err != nil {
		return configChangeRead{}, err
	}
	liveItems := slices.Clone(params.Items)
	beforeSections := make([]string, 0, len(params.Items))
	afterSections := make([]string, 0, len(params.Items))
	humanIntact := true
	charsBefore, charsAfter := 0, 0
	bytesBefore, bytesAfter := 0, 0

	for i, item := range params.Items {
		live, err := loadBatchDeleteItemLive(ctx, queries, workspaceID, item)
		if err != nil {
			return configChangeRead{}, err
		}
		liveDigest := decisionaction.TextDigest(live)
		// Enforce deletion-only against the exact claimed base text; post-apply
		// readback sees live == item.After (after_sha256) and pre-apply drift
		// surfaces as precondition_drift via checkConfigChange.
		if liveDigest == item.BaseSHA256 && !decisionaction.IsStrictDeletionOnly(live, item.After) {
			return configChangeRead{}, decisionIntentRefusal{http.StatusBadRequest, "not_deletion_only: batch deletion item must strictly delete text with zero added bytes"}
		}
		if !protectedBlocksUnchanged(live, item.After) {
			humanIntact = false
		}
		liveItems[i].BaseSHA256 = liveDigest
		charsBefore += utf8.RuneCountInString(live)
		charsAfter += utf8.RuneCountInString(item.After)
		bytesBefore += len(live)
		bytesAfter += len(item.After)

		header := fmt.Sprintf("=== %s %s ===", item.Field, item.TargetID)
		beforeSections = append(beforeSections, header+"\n"+live)
		afterSections = append(afterSections, header+"\n"+item.After)
	}

	beforeText := strings.Join(beforeSections, "\n\n")
	afterText := strings.Join(afterSections, "\n\n")
	return configChangeRead{
		Field:             decisionaction.ConfigBatchDeleteField,
		TargetID:          params.WorkspaceID,
		Before:            beforeText,
		After:             afterText,
		BeforeText:        &beforeText,
		AfterText:         &afterText,
		LiveSHA256:        decisionaction.BatchDeleteDigest(params.WorkspaceID, liveItems, false),
		AfterSHA256:       decisionaction.BatchDeleteDigest(params.WorkspaceID, liveItems, true),
		HumanBlocksIntact: humanIntact,
		Meta: map[string]any{
			"unit":          "code_points",
			"chars_before":  charsBefore,
			"chars_after":   charsAfter,
			"target_count":  len(params.Items),
			"bytes_removed": bytesBefore - bytesAfter,
		},
	}, nil
}

func loadBatchDeleteItemLive(ctx context.Context, queries *db.Queries, workspaceID pgtype.UUID, item decisionaction.ConfigBatchDeleteItem) (string, error) {
	id, err := parseUUIDStrict(item.TargetID)
	if err != nil {
		return "", decisionIntentRefusal{http.StatusBadRequest, decisionaction.CodeInvalidParams + ": invalid item target_id"}
	}
	switch item.Field {
	case agentInstructionsField:
		agent, err := queries.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: id, WorkspaceID: workspaceID})
		if errors.Is(err, pgx.ErrNoRows) {
			return "", errAgentTargetOutside
		}
		if err != nil {
			return "", err
		}
		if agent.ArchivedAt.Valid {
			return "", decisionIntentRefusal{http.StatusConflict, "agent_archived: the target agent is archived"}
		}
		if err := checkAgentInstructionsSize(agent.Instructions, item.After); err != nil {
			return "", err
		}
		return agent.Instructions, nil
	case "squad.instructions":
		squad, err := queries.GetSquadInWorkspace(ctx, db.GetSquadInWorkspaceParams{ID: id, WorkspaceID: workspaceID})
		if errors.Is(err, pgx.ErrNoRows) {
			return "", targetMismatch("squad", "a squad of this workspace", http.StatusBadRequest)
		}
		if err != nil {
			return "", err
		}
		if err := squadInstructionsWithinLimit(squad.Instructions, item.After); err != nil {
			return "", err
		}
		return squad.Instructions, nil
	case workspaceContextField:
		if id != workspaceID {
			return "", targetMismatch("workspace", "the workspace of this request", http.StatusBadRequest)
		}
		ws, err := queries.GetWorkspace(ctx, workspaceID)
		if err != nil {
			return "", err
		}
		live := ws.Context.String
		if err := checkWorkspaceContext(live, item.After); err != nil {
			return "", err
		}
		return live, nil
	default:
		return "", decisionIntentRefusal{http.StatusForbidden, decisionaction.CodeDenylisted + ": unsupported batch delete field: " + item.Field}
	}
}

func applyBatchDelete(ctx context.Context, execution decisionActionExecution, _ configChangeRead) error {
	params, err := parseBatchDeleteParams(execution.Action.WorkspaceID, execution.Action.Params, http.StatusConflict)
	if err != nil {
		return err
	}
	hook := batchDeleteApplyHook.Load()
	for _, item := range params.Items {
		if hook != nil {
			if err := (*hook)(item); err != nil {
				return err
			}
		}
		id, err := parseUUIDStrict(item.TargetID)
		if err != nil {
			return err
		}
		switch item.Field {
		case agentInstructionsField:
			_, err = execution.Queries.UpdateAgent(ctx, db.UpdateAgentParams{ID: id, Instructions: pgtype.Text{String: item.After, Valid: true}})
		case "squad.instructions":
			_, err = execution.Queries.UpdateSquad(ctx, db.UpdateSquadParams{ID: id, Instructions: pgtype.Text{String: item.After, Valid: true}})
		case workspaceContextField:
			_, err = execution.Queries.UpdateWorkspace(ctx, db.UpdateWorkspaceParams{ID: execution.Action.WorkspaceID, Context: pgtype.Text{String: item.After, Valid: true}})
		default:
			return decisionIntentRefusal{http.StatusForbidden, decisionaction.CodeDenylisted + ": unsupported batch delete field: " + item.Field}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func publishBatchDelete(ctx context.Context, handler *Handler, action db.DecisionAction) error {
	params, err := parseBatchDeleteParams(action.WorkspaceID, action.Params, http.StatusInternalServerError)
	if err != nil {
		return err
	}
	for _, item := range params.Items {
		id, err := parseUUIDStrict(item.TargetID)
		if err != nil {
			continue
		}
		switch item.Field {
		case agentInstructionsField:
			agent, err := handler.Queries.GetAgent(ctx, id)
			if err == nil {
				_ = handler.publishAgentEnvUpdated(ctx, agent, action.ApprovedByUserID)
			}
		case "squad.instructions":
			squad, err := handler.Queries.GetSquadInWorkspace(ctx, db.GetSquadInWorkspaceParams{ID: id, WorkspaceID: action.WorkspaceID})
			if err == nil {
				if resp, err := handler.squadToResponseWithPreview(ctx, squad); err == nil {
					handler.publish(protocol.EventSquadUpdated, uuidToString(action.WorkspaceID), "member", uuidToString(action.ApprovedByUserID), map[string]any{"squad": resp})
				}
			}
		case workspaceContextField:
			if ws, err := handler.Queries.GetWorkspace(ctx, action.WorkspaceID); err == nil {
				handler.publish(protocol.EventWorkspaceUpdated, uuidToString(action.WorkspaceID), "member", uuidToString(action.ApprovedByUserID), map[string]any{"workspace": handler.workspaceToResponse(ws)})
			}
		}
	}
	return nil
}

func (handler *Handler) batchDeleteAgentsVisible(ctx context.Context, workspaceID pgtype.UUID, raw json.RawMessage, viewer pgtype.UUID) error {
	var params decisionaction.ConfigBatchDeleteParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return err
	}
	for _, item := range params.Items {
		if item.Field != agentInstructionsField {
			continue
		}
		if _, err := handler.agentForAction(ctx, workspaceID, item.TargetID, viewer); err != nil {
			return err
		}
	}
	return nil
}
