package decisionaction

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

const (
	maxAgentSkills = 50
	// AgentSkillsTrimBatch is the governed action that trims enabled skills across
	// 1-25 active agents in one atomic passkey card (strict subset only).
	AgentSkillsTrimBatch = "agent.skills.trim_batch"
	// MaxAgentSkillsTrimTargets caps one batch skill-trim manifest.
	MaxAgentSkillsTrimTargets = 25
)

func init() {
	Register(&Definition{
		Type:            AgentSkillsTrimBatch,
		Version:         1,
		Passkey:         PasskeyRequired,
		Template:        Template{Title: "Trim skills across agents", Summary: "Removes enabled skills across 1 to 25 agents in one atomic transaction (strict subset only)."},
		MinClass:        "spend",
		Target:          TargetWorkspace,
		RequiresPreview: true,
		OwnerOnly:       true,
		Normalize:       normalizeAgentSkillsTrimBatch,
	})
}

// AgentSkillsSetParams is agent.skills.set: replace one agent's skill list if
// the assignment still hashes to base_sha256. after_sha256 is the agent's claim
// about the new list; the server recomputes it.
type AgentSkillsSetParams struct {
	AgentID     string   `json:"agent_id"`
	SkillIDs    []string `json:"skill_ids"`
	BaseSHA256  string   `json:"base_sha256"`
	AfterSHA256 string   `json:"after_sha256"`
}

// AgentSkillsTrimBatchTarget is one agent's strict subset skill trim in a batch.
type AgentSkillsTrimBatchTarget struct {
	AgentID     string   `json:"agent_id"`
	SkillIDs    []string `json:"skill_ids"`
	BaseSHA256  string   `json:"base_sha256"`
	AfterSHA256 string   `json:"after_sha256"`
}

// AgentSkillsTrimBatchParams is the immutable payload for agent.skills.trim_batch.
type AgentSkillsTrimBatchParams struct {
	WorkspaceID string                       `json:"workspace_id"`
	Targets     []AgentSkillsTrimBatchTarget `json:"targets"`
	BaseSHA256  string                       `json:"base_sha256"`
	AfterSHA256 string                       `json:"after_sha256"`
}

// AgentSkillsTrimBatchDigest hashes per-target skill-set/v1 digests in
// canonical sorted agent_id order.
func AgentSkillsTrimBatchDigest(workspaceID string, targets []AgentSkillsTrimBatchTarget, useAfter bool) string {
	sorted := slices.Clone(targets)
	slices.SortFunc(sorted, func(a, b AgentSkillsTrimBatchTarget) int {
		return strings.Compare(a.AgentID, b.AgentID)
	})
	var b strings.Builder
	b.WriteString("agent-skills-trim-batch/v1\n")
	b.WriteString(workspaceID)
	b.WriteByte('\n')
	for _, target := range sorted {
		d := target.BaseSHA256
		if useAfter {
			d = target.AfterSHA256
		}
		fmt.Fprintf(&b, "%s:%s\n", target.AgentID, d)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

func normalizeSkillIDList(raw []string) ([]string, error) {
	if raw == nil {
		return nil, invalid("skill_ids is required; use [] to remove every skill")
	}
	ids := make([]string, 0, len(raw))
	for _, id := range raw {
		canonical, err := canonicalUUID("skill_ids", id)
		if err != nil {
			return nil, err
		}
		ids = append(ids, canonical)
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	if len(ids) > maxAgentSkills {
		return nil, invalid("skill_ids holds at most 50 distinct skills")
	}
	return ids, nil
}

func normalizeAgentSkillsSet(raw json.RawMessage, slots []SecretSlot) (json.RawMessage, []SecretSlot, error) {
	if len(slots) > 0 {
		return nil, nil, invalid("agent.skills.set takes no secret slots")
	}
	var params AgentSkillsSetParams
	if err := decodeStrict(raw, &params); err != nil {
		return nil, nil, err
	}
	var err error
	if params.AgentID, err = canonicalUUID("agent_id", params.AgentID); err != nil {
		return nil, nil, err
	}
	if params.SkillIDs, err = normalizeSkillIDList(params.SkillIDs); err != nil {
		return nil, nil, err
	}
	if !digestPattern.MatchString(params.BaseSHA256) || !digestPattern.MatchString(params.AfterSHA256) {
		return nil, nil, invalid("base_sha256 and after_sha256 must be lowercase hex sha256 digests")
	}
	out, err := json.Marshal(params)
	return out, nil, err
}

func normalizeAgentSkillsTrimBatch(raw json.RawMessage, slots []SecretSlot) (json.RawMessage, []SecretSlot, error) {
	if len(slots) > 0 {
		return nil, nil, invalid("%s takes no secret slots", AgentSkillsTrimBatch)
	}
	var params AgentSkillsTrimBatchParams
	if err := decodeStrict(raw, &params); err != nil {
		return nil, nil, err
	}
	var err error
	if params.WorkspaceID, err = canonicalUUID("workspace_id", params.WorkspaceID); err != nil {
		return nil, nil, err
	}
	if len(params.Targets) == 0 || len(params.Targets) > MaxAgentSkillsTrimTargets {
		return nil, nil, invalid("targets must contain 1 to %d agents", MaxAgentSkillsTrimTargets)
	}
	if !digestPattern.MatchString(params.BaseSHA256) || !digestPattern.MatchString(params.AfterSHA256) {
		return nil, nil, invalid("base_sha256 and after_sha256 must be lowercase hex sha256 digests")
	}
	seen := make(map[string]bool, len(params.Targets))
	for i := range params.Targets {
		target := &params.Targets[i]
		if target.AgentID, err = canonicalUUID("targets.agent_id", target.AgentID); err != nil {
			return nil, nil, err
		}
		if seen[target.AgentID] {
			return nil, nil, invalid("duplicate agent_id in batch: %s", target.AgentID)
		}
		seen[target.AgentID] = true
		if target.SkillIDs, err = normalizeSkillIDList(target.SkillIDs); err != nil {
			return nil, nil, err
		}
		if !digestPattern.MatchString(target.BaseSHA256) || !digestPattern.MatchString(target.AfterSHA256) {
			return nil, nil, invalid("target base_sha256 and after_sha256 must be lowercase hex sha256 digests")
		}
		if target.BaseSHA256 == target.AfterSHA256 {
			return nil, nil, invalid("target %s makes no change (base_sha256 equals after_sha256)", target.AgentID)
		}
	}
	slices.SortFunc(params.Targets, func(a, b AgentSkillsTrimBatchTarget) int {
		return strings.Compare(a.AgentID, b.AgentID)
	})
	if wantBase := AgentSkillsTrimBatchDigest(params.WorkspaceID, params.Targets, false); params.BaseSHA256 != wantBase {
		return nil, nil, invalid("base_sha256 does not match batch manifest digest")
	}
	if wantAfter := AgentSkillsTrimBatchDigest(params.WorkspaceID, params.Targets, true); params.AfterSHA256 != wantAfter {
		return nil, nil, invalid("after_sha256 does not match batch manifest digest")
	}
	out, err := json.Marshal(params)
	return out, nil, err
}
