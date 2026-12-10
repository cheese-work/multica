package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync/atomic"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/decisionaction"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// skillTrimBatchApplyHook lets tests inject an error after any target update
// inside Apply to prove Postgres savepoint rollback restores earlier targets.
var skillTrimBatchApplyHook atomic.Pointer[func(target decisionaction.AgentSkillsTrimBatchTarget) error]

const (
	agentSkillsAction = "agent.skills.set"
	agentSkillsField  = "agent.skills"
)

var (
	errAgentSkillsNoChange = decisionIntentRefusal{http.StatusBadRequest, "no_change: the agent already has exactly these skills, all enabled"}
	errSelfEnableRefused   = decisionIntentRefusal{http.StatusConflict, "self_enable_refused: an agent may not add or enable a skill on itself"}
	errSkillsProposerGone  = decisionIntentRefusal{http.StatusForbidden, "proposer_required: the proposing agent is archived or gone"}
)

func init() {
	registerConfigChange(agentSkillsAction, configChange{
		Fields:     []string{agentSkillsField},
		Authorize:  authorizeAgentSkills,
		Lock:       lockAgentInstructionsTarget,
		Read:       readAgentSkills,
		Apply:      applyAgentSkills,
		Publish:    publishAgentSkillsSet,
		QueueField: agentSkillsField,
		// A file of a skill being added can change after the request; the
		// proposer's claim was right when it was made.
		AfterMismatchIsDrift: true,
	})
	registerConfigChange(decisionaction.AgentSkillsTrimBatch, configChange{
		Fields:               []string{decisionaction.AgentSkillsTrimBatchField},
		Authorize:            authorizeAgentSkillsTrimBatch,
		Lock:                 lockAgentSkillsTrimBatch,
		Read:                 readAgentSkillsTrimBatch,
		Apply:                applyAgentSkillsTrimBatch,
		Publish:              publishAgentSkillsTrimBatch,
		QueueField:           decisionaction.AgentSkillsTrimBatchField,
		AfterMismatchIsDrift: true,
	})
}

// readAgentSkills reads the live assignment and the proposed one under the row
// and skill locks the caller holds (E4b). The no-op check lives in Authorize:
// this read also serves as the post-write readback.
func readAgentSkills(ctx context.Context, queries *db.Queries, workspaceID pgtype.UUID, params json.RawMessage) (configChangeRead, error) {
	agent, err := loadAgentInstructionsTarget(ctx, queries, workspaceID, params)
	if err != nil {
		return configChangeRead{}, err
	}
	if agent.ArchivedAt.Valid {
		return configChangeRead{}, decisionIntentRefusal{http.StatusConflict, "agent_archived: the target agent is archived"}
	}
	var wanted decisionaction.AgentSkillsSetParams
	if err := json.Unmarshal(params, &wanted); err != nil || wanted.SkillIDs == nil {
		return configChangeRead{}, decisionIntentRefusal{http.StatusBadRequest, "invalid_params: params.skill_ids is required"}
	}
	proposed := make([]pgtype.UUID, len(wanted.SkillIDs))
	for i, id := range wanted.SkillIDs {
		if proposed[i], err = parseUUIDStrict(id); err != nil {
			return configChangeRead{}, decisionIntentRefusal{http.StatusBadRequest, "invalid_params: params.skill_ids holds an invalid id"}
		}
	}
	if len(proposed) > 0 {
		if err := refuseQoderSkills(ctx, queries, agent, len(proposed)); err != nil {
			return configChangeRead{}, err
		}
	}
	snapshot, err := loadSkillSetSnapshot(ctx, queries, workspaceID, agent.ID, proposed)
	if err != nil {
		return configChangeRead{}, err
	}
	before, after := make([]string, 0, len(snapshot.Live)), make([]string, 0, len(proposed))
	for id, enabled := range snapshot.Live {
		before = append(before, skillLine(snapshot.Names, id, enabled))
	}
	for _, id := range proposed {
		after = append(after, skillLine(snapshot.Names, uuidToString(id), true))
	}
	// Sorted by name first, so the diff shows the same order a reader expects.
	sort.Strings(before)
	sort.Strings(after)
	return configChangeRead{
		Field: agentSkillsField, TargetID: uuidToString(agent.ID),
		Before: before, After: after, BeforeLines: before, AfterLines: after,
		LiveSHA256: snapshot.LiveSHA256, AfterSHA256: snapshot.AfterSHA256,
		HumanBlocksIntact: true,
	}, nil
}

// skillLine is "name (id) [enabled|disabled]".
func skillLine(names map[string]string, id string, enabled bool) string {
	state := "disabled"
	if enabled {
		state = "enabled"
	}
	return fmt.Sprintf("%s (%s) [%s]", names[id], id, state)
}

// refuseQoderSkills is the Qoder check of the ordinary skills route.
func refuseQoderSkills(ctx context.Context, queries *db.Queries, agent db.Agent, skills int) error {
	runtime, err := queries.GetAgentRuntimeForWorkspace(ctx, db.GetAgentRuntimeForWorkspaceParams{ID: agent.RuntimeID, WorkspaceID: agent.WorkspaceID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if runtime.Provider != "qoder_cloud" {
		return nil
	}
	if err := (qoderOverrides{skills: skills}).validate(); err != nil {
		return decisionIntentRefusal{http.StatusBadRequest, "qoder_managed: " + err.Error()}
	}
	return nil
}

// authorizeAgentSkills is the proposer policy. A change that alters nothing is
// refused. An agent may not widen its own skills: its after set may hold only
// skills that are enabled on it now, so it can remove skills and nothing else.
func authorizeAgentSkills(ctx context.Context, queries *db.Queries, workspaceID, proposer pgtype.UUID, params json.RawMessage, read configChangeRead) error {
	agent, err := queries.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: proposer, WorkspaceID: workspaceID})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && agent.ArchivedAt.Valid) {
		return errSkillsProposerGone
	}
	if err != nil {
		return err
	}
	if read.LiveSHA256 == read.AfterSHA256 {
		return errAgentSkillsNoChange
	}
	if uuidToString(proposer) != read.TargetID {
		return nil
	}
	var wanted decisionaction.AgentSkillsSetParams
	if err := json.Unmarshal(params, &wanted); err != nil {
		return decisionIntentRefusal{http.StatusBadRequest, "invalid_params: params must be an object"}
	}
	assigned, err := queries.ListAgentSkillAssignments(ctx, proposer)
	if err != nil {
		return err
	}
	enabled := make(map[string]bool, len(assigned))
	for _, row := range assigned {
		enabled[uuidToString(row.SkillID)] = row.Enabled
	}
	for _, id := range wanted.SkillIDs {
		if !enabled[id] {
			return errSelfEnableRefused
		}
	}
	return nil
}

// applyAgentSkills replaces the assignment; every written row is enabled, which
// is what the preview showed.
func applyAgentSkills(ctx context.Context, execution decisionActionExecution, read configChangeRead) error {
	agentID, err := parseUUIDStrict(read.TargetID)
	if err != nil {
		return err
	}
	var wanted decisionaction.AgentSkillsSetParams
	if err := json.Unmarshal(execution.Action.Params, &wanted); err != nil {
		return err
	}
	if err := execution.Queries.RemoveAllAgentSkills(ctx, agentID); err != nil {
		return err
	}
	for _, id := range wanted.SkillIDs {
		skillID, err := parseUUIDStrict(id)
		if err != nil {
			return err
		}
		if err := execution.Queries.AddAgentSkill(ctx, db.AddAgentSkillParams{AgentID: agentID, SkillID: skillID}); err != nil {
			return err
		}
	}
	return nil
}

// publishAgentSkillsSet sends the event the ordinary skills route sends.
func publishAgentSkillsSet(ctx context.Context, handler *Handler, action db.DecisionAction) error {
	id, ok := targetParamID(action.Params, "agent_id")
	if !ok {
		return nil
	}
	skills, err := handler.agentSkillResponses(ctx, id)
	if err != nil {
		return err
	}
	handler.publish(protocol.EventAgentStatus, uuidToString(action.WorkspaceID), "member", uuidToString(action.ApprovedByUserID),
		map[string]any{"agent_id": uuidToString(id), "skills": skills})
	return nil
}

func parseSkillTrimBatchParams(workspaceID pgtype.UUID, raw json.RawMessage, status int) (decisionaction.AgentSkillsTrimBatchParams, error) {
	var params decisionaction.AgentSkillsTrimBatchParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return params, decisionIntentRefusal{http.StatusBadRequest, decisionaction.CodeInvalidParams + ": invalid agent.skills.trim_batch params"}
	}
	if wsID, err := parseUUIDStrict(params.WorkspaceID); err != nil || wsID != workspaceID {
		return params, targetMismatch("workspace", "the workspace of this request", status)
	}
	if len(params.Targets) == 0 || len(params.Targets) > decisionaction.MaxAgentSkillsTrimTargets {
		return params, decisionIntentRefusal{http.StatusBadRequest, decisionaction.CodeInvalidParams + ": empty or oversized batch"}
	}
	slices.SortFunc(params.Targets, func(a, b decisionaction.AgentSkillsTrimBatchTarget) int {
		return strings.Compare(a.AgentID, b.AgentID)
	})
	return params, nil
}

func lockAgentSkillsTrimBatch(ctx context.Context, queries *db.Queries, workspaceID pgtype.UUID, raw json.RawMessage) error {
	params, err := parseSkillTrimBatchParams(workspaceID, raw, http.StatusConflict)
	if err != nil {
		return err
	}
	agentIDs := make([]pgtype.UUID, len(params.Targets))
	for i, target := range params.Targets {
		id, err := parseUUIDStrict(target.AgentID)
		if err != nil {
			return errAgentTargetOutside
		}
		agentIDs[i] = id
	}
	locked, err := queries.LockDecisionAgentsNowait(ctx, db.LockDecisionAgentsNowaitParams{WorkspaceID: workspaceID, Ids: agentIDs})
	if err != nil {
		return err
	}
	if len(locked) != len(agentIDs) {
		return errAgentTargetOutside
	}
	return nil
}

func isStrictEnabledSkillSubset(live map[string]bool, after []string) bool {
	enabledCount := 0
	for _, enabled := range live {
		if enabled {
			enabledCount++
		}
	}
	if len(after) >= enabledCount {
		return false
	}
	for _, id := range after {
		if !live[id] {
			return false
		}
	}
	return true
}

func readAgentSkillsTrimBatch(ctx context.Context, queries *db.Queries, workspaceID pgtype.UUID, raw json.RawMessage) (configChangeRead, error) {
	params, err := parseSkillTrimBatchParams(workspaceID, raw, http.StatusBadRequest)
	if err != nil {
		return configChangeRead{}, err
	}
	agents := make([]db.Agent, len(params.Targets))
	agentIDs := make([]pgtype.UUID, len(params.Targets))
	proposedByAgent := make([][]pgtype.UUID, len(params.Targets))
	for i, target := range params.Targets {
		id, err := parseUUIDStrict(target.AgentID)
		if err != nil {
			return configChangeRead{}, errAgentTargetOutside
		}
		agent, err := queries.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: id, WorkspaceID: workspaceID})
		if errors.Is(err, pgx.ErrNoRows) {
			return configChangeRead{}, errAgentTargetOutside
		}
		if err != nil {
			return configChangeRead{}, err
		}
		if agent.ArchivedAt.Valid {
			return configChangeRead{}, decisionIntentRefusal{http.StatusConflict, "agent_archived: the target agent is archived"}
		}
		if target.SkillIDs == nil {
			return configChangeRead{}, decisionIntentRefusal{http.StatusBadRequest, "invalid_params: targets.skill_ids is required"}
		}
		proposed := make([]pgtype.UUID, len(target.SkillIDs))
		for j, skillIDStr := range target.SkillIDs {
			if proposed[j], err = parseUUIDStrict(skillIDStr); err != nil {
				return configChangeRead{}, decisionIntentRefusal{http.StatusBadRequest, "invalid_params: targets.skill_ids holds an invalid id"}
			}
		}
		if len(proposed) > 0 {
			if err := refuseQoderSkills(ctx, queries, agent, len(proposed)); err != nil {
				return configChangeRead{}, err
			}
		}
		agents[i] = agent
		agentIDs[i] = agent.ID
		proposedByAgent[i] = proposed
	}
	snapshots, err := loadSkillSetSnapshots(ctx, queries, workspaceID, agentIDs, proposedByAgent)
	if err != nil {
		return configChangeRead{}, err
	}

	liveTargets := slices.Clone(params.Targets)
	afterTargets := slices.Clone(params.Targets)
	beforeLines := make([]string, 0)
	afterLines := make([]string, 0)
	totalBefore, totalAfter := 0, 0
	targetMeta := make([]map[string]any, len(params.Targets))

	for i, target := range params.Targets {
		snap := snapshots[i]
		// Enforce strict enabled subset against the exact claimed base state;
		// post-apply readback sees live == target.AfterSHA256, and pre-apply
		// drift surfaces via checkConfigChange.
		if snap.LiveSHA256 == target.BaseSHA256 && !isStrictEnabledSkillSubset(snap.Live, target.SkillIDs) {
			return configChangeRead{}, decisionIntentRefusal{http.StatusBadRequest, "not_subset_only: skill_ids must be a strict subset of currently enabled skills"}
		}
		liveTargets[i].BaseSHA256 = snap.LiveSHA256
		afterTargets[i].AfterSHA256 = snap.AfterSHA256

		enabledBefore := 0
		targetBefore := make([]string, 0, len(snap.Live))
		for id, enabled := range snap.Live {
			if enabled {
				enabledBefore++
			}
			targetBefore = append(targetBefore, skillLine(snap.Names, id, enabled))
		}
		targetAfter := make([]string, 0, len(target.SkillIDs))
		for _, id := range target.SkillIDs {
			targetAfter = append(targetAfter, skillLine(snap.Names, id, true))
		}
		sort.Strings(targetBefore)
		sort.Strings(targetAfter)

		header := fmt.Sprintf("=== %s (%s) ===", agents[i].Name, target.AgentID)
		beforeLines = append(beforeLines, header, fmt.Sprintf("enabled: %d | digest: %s", enabledBefore, snap.LiveSHA256))
		beforeLines = append(beforeLines, targetBefore...)
		afterLines = append(afterLines, header, fmt.Sprintf("enabled: %d | digest: %s", len(target.SkillIDs), snap.AfterSHA256))
		afterLines = append(afterLines, targetAfter...)

		totalBefore += enabledBefore
		totalAfter += len(target.SkillIDs)
		targetMeta[i] = map[string]any{
			"agent_id":     target.AgentID,
			"before_count": enabledBefore,
			"after_count":  len(target.SkillIDs),
			"base_sha256":  snap.LiveSHA256,
			"after_sha256": snap.AfterSHA256,
		}
	}

	liveAggregate := decisionaction.AgentSkillsTrimBatchDigest(params.WorkspaceID, liveTargets, false)
	afterAggregate := decisionaction.AgentSkillsTrimBatchDigest(params.WorkspaceID, afterTargets, true)
	return configChangeRead{
		Field:             decisionaction.AgentSkillsTrimBatchField,
		TargetID:          params.WorkspaceID,
		Before:            beforeLines,
		After:             afterLines,
		BeforeLines:       beforeLines,
		AfterLines:        afterLines,
		LiveSHA256:        liveAggregate,
		AfterSHA256:       afterAggregate,
		HumanBlocksIntact: true,
		Meta: map[string]any{
			"target_count":            len(params.Targets),
			"skills_before":           totalBefore,
			"skills_after":            totalAfter,
			"aggregate_before_sha256": liveAggregate,
			"aggregate_after_sha256":  afterAggregate,
			"targets":                 targetMeta,
		},
	}, nil
}

func authorizeAgentSkillsTrimBatch(ctx context.Context, queries *db.Queries, workspaceID, proposer pgtype.UUID, _ json.RawMessage, read configChangeRead) error {
	agent, err := queries.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: proposer, WorkspaceID: workspaceID})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && agent.ArchivedAt.Valid) {
		return errSkillsProposerGone
	}
	if err != nil {
		return err
	}
	if read.LiveSHA256 == read.AfterSHA256 {
		return errAgentSkillsNoChange
	}
	return nil
}

func applyAgentSkillsTrimBatch(ctx context.Context, execution decisionActionExecution, _ configChangeRead) error {
	params, err := parseSkillTrimBatchParams(execution.Action.WorkspaceID, execution.Action.Params, http.StatusConflict)
	if err != nil {
		return err
	}
	hook := skillTrimBatchApplyHook.Load()
	for _, target := range params.Targets {
		if hook != nil {
			if err := (*hook)(target); err != nil {
				return err
			}
		}
		agentID, err := parseUUIDStrict(target.AgentID)
		if err != nil {
			return err
		}
		if err := execution.Queries.RemoveAllAgentSkills(ctx, agentID); err != nil {
			return err
		}
		for _, id := range target.SkillIDs {
			skillID, err := parseUUIDStrict(id)
			if err != nil {
				return err
			}
			if err := execution.Queries.AddAgentSkill(ctx, db.AddAgentSkillParams{AgentID: agentID, SkillID: skillID}); err != nil {
				return err
			}
		}
	}
	return nil
}

func publishAgentSkillsTrimBatch(ctx context.Context, handler *Handler, action db.DecisionAction) error {
	params, err := parseSkillTrimBatchParams(action.WorkspaceID, action.Params, http.StatusInternalServerError)
	if err != nil {
		return err
	}
	for _, target := range params.Targets {
		agentID, err := parseUUIDStrict(target.AgentID)
		if err != nil {
			continue
		}
		skills, err := handler.agentSkillResponses(ctx, agentID)
		if err != nil {
			return err
		}
		handler.publish(protocol.EventAgentStatus, uuidToString(action.WorkspaceID), "member", uuidToString(action.ApprovedByUserID),
			map[string]any{"agent_id": uuidToString(agentID), "skills": skills})
	}
	return nil
}

func (handler *Handler) skillTrimBatchAgentsVisible(ctx context.Context, workspaceID pgtype.UUID, raw json.RawMessage, viewer pgtype.UUID) error {
	var params decisionaction.AgentSkillsTrimBatchParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return err
	}
	for _, target := range params.Targets {
		if _, err := handler.agentForAction(ctx, workspaceID, target.AgentID, viewer); err != nil {
			return err
		}
	}
	return nil
}
