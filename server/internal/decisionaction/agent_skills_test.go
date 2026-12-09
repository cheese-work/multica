package decisionaction

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

const (
	skillLow  = "11111111-1111-1111-1111-111111111111"
	skillHigh = "99999999-9999-9999-9999-999999999999"
)

var zeroDigest = strings.Repeat("0", 64)

func skillsRequest(skills string) Request {
	return Request{Type: "agent.skills.set", Version: 1, Params: json.RawMessage(
		`{"agent_id":"` + agentA + `","skill_ids":` + skills + `,"base_sha256":"` + zeroDigest + `","after_sha256":"` + zeroDigest + `"}`)}
}

func TestAgentSkillsSetIsAnOwnerOnlyPreviewedAgentAction(t *testing.T) {
	def, ok := Lookup("agent.skills.set", 1)
	if !ok {
		t.Fatal("agent.skills.set@1 is not registered")
	}
	if def.Target != TargetAgent || !def.OwnerOnly || !def.RequiresPreview || def.MinClass != "spend" {
		t.Fatalf("definition %+v; want agent target, owner only, requires preview, spend class", def)
	}
}

func TestAgentSkillsSetNormalizesToSortedDistinctLowercaseIDs(t *testing.T) {
	upper := strings.ToUpper(skillHigh)
	got, err := Normalize(skillsRequest(`["` + upper + `","` + skillLow + `","` + skillHigh + `"]`))
	if err != nil {
		t.Fatal(err)
	}
	var params AgentSkillsSetParams
	if err := json.Unmarshal(got.Params, &params); err != nil {
		t.Fatal(err)
	}
	if len(params.SkillIDs) != 2 || params.SkillIDs[0] != skillLow || params.SkillIDs[1] != skillHigh {
		t.Fatalf("skill_ids %v; want [%s %s]", params.SkillIDs, skillLow, skillHigh)
	}
}

func TestAgentSkillsSetAcceptsAnEmptyList(t *testing.T) {
	if _, err := Normalize(skillsRequest(`[]`)); err != nil {
		t.Fatalf("an empty list removes every skill, got %v", err)
	}
}

func TestAgentSkillsSetNormalizeRefusals(t *testing.T) {
	many := make([]string, 51)
	for i := range many {
		many[i] = fmt.Sprintf(`"00000000-0000-0000-0000-%012d"`, i)
	}
	fifty := many[:50]
	if _, err := Normalize(skillsRequest("[" + strings.Join(fifty, ",") + "]")); err != nil {
		t.Fatalf("50 skills are allowed, got %v", err)
	}
	withParams := func(body string) Request {
		return Request{Type: "agent.skills.set", Version: 1, Params: json.RawMessage(body)}
	}
	digests := `"base_sha256":"` + zeroDigest + `","after_sha256":"` + zeroDigest + `"`
	cases := map[string]Request{
		"51 skills":              skillsRequest("[" + strings.Join(many, ",") + "]"),
		"skill id not a uuid":    skillsRequest(`["nope"]`),
		"skill_ids is null":      skillsRequest(`null`),
		"skill_ids is absent":    withParams(`{"agent_id":"` + agentA + `",` + digests + `}`),
		"agent id not a uuid":    withParams(`{"agent_id":"nope","skill_ids":[],` + digests + `}`),
		"unknown field":          withParams(`{"agent_id":"` + agentA + `","skill_ids":[],"enabled":true,` + digests + `}`),
		"malformed base digest":  withParams(`{"agent_id":"` + agentA + `","skill_ids":[],"base_sha256":"abc","after_sha256":"` + zeroDigest + `"}`),
		"malformed after digest": withParams(`{"agent_id":"` + agentA + `","skill_ids":[],"base_sha256":"` + zeroDigest + `","after_sha256":"ABC"}`),
	}
	slotted := skillsRequest(`[]`)
	slotted.SecretSlots = []SecretSlot{slotFor(agentA, "K")}
	cases["secret slot"] = slotted
	for name, req := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Normalize(req)
			var refusal *Error
			if !errors.As(err, &refusal) || refusal.Code != CodeInvalidParams {
				t.Fatalf("got %v; want an invalid_params refusal", err)
			}
		})
	}
}

func trimBatchTestParams(ws string, targets []AgentSkillsTrimBatchTarget) json.RawMessage {
	raw, _ := json.Marshal(AgentSkillsTrimBatchParams{
		WorkspaceID: ws,
		Targets:     targets,
		BaseSHA256:  AgentSkillsTrimBatchDigest(ws, targets, false),
		AfterSHA256: AgentSkillsTrimBatchDigest(ws, targets, true),
	})
	return raw
}

func TestAgentSkillsTrimBatchIsAnOwnerOnlyPreviewedWorkspaceAction(t *testing.T) {
	def, ok := Lookup(AgentSkillsTrimBatch, 1)
	if !ok {
		t.Fatal("agent.skills.trim_batch@1 is not registered")
	}
	if def.Target != TargetWorkspace || !def.OwnerOnly || !def.RequiresPreview || !def.RequiresPasskey() || def.MinClass != "spend" {
		t.Fatalf("definition %+v; want workspace target, owner only, passkey required, requires preview, spend class", def)
	}
}

func TestAgentSkillsTrimBatchNormalizesCanonically(t *testing.T) {
	ws := "00000000-0000-0000-0000-000000000001"
	agentHigh := "00000000-0000-0000-0000-000000000009"
	agentLow := "00000000-0000-0000-0000-000000000002"
	afterDigestA := strings.Repeat("1", 64)
	afterDigestB := strings.Repeat("2", 64)
	targets := []AgentSkillsTrimBatchTarget{
		{
			AgentID:     strings.ToUpper(agentHigh),
			SkillIDs:    []string{strings.ToUpper(skillHigh), skillLow, skillHigh},
			BaseSHA256:  zeroDigest,
			AfterSHA256: afterDigestA,
		},
		{
			AgentID:     agentLow,
			SkillIDs:    []string{},
			BaseSHA256:  zeroDigest,
			AfterSHA256: afterDigestB,
		},
	}
	norm, err := Normalize(Request{Type: AgentSkillsTrimBatch, Version: 1, Params: trimBatchTestParams(ws, targets)})
	if err != nil {
		t.Fatalf("Normalize valid trim batch: %v", err)
	}
	var got AgentSkillsTrimBatchParams
	if err := json.Unmarshal(norm.Params, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Targets) != 2 || got.Targets[0].AgentID != agentLow || got.Targets[1].AgentID != agentHigh {
		t.Fatalf("targets not sorted by canonical agent_id: %+v", got.Targets)
	}
	if len(got.Targets[1].SkillIDs) != 2 || got.Targets[1].SkillIDs[0] != skillLow || got.Targets[1].SkillIDs[1] != skillHigh {
		t.Fatalf("target skill_ids not sorted/deduped: %+v", got.Targets[1].SkillIDs)
	}
	if got.BaseSHA256 != AgentSkillsTrimBatchDigest(ws, got.Targets, false) || got.AfterSHA256 != AgentSkillsTrimBatchDigest(ws, got.Targets, true) {
		t.Fatalf("aggregate digests mismatch: %+v", got)
	}
}

func TestAgentSkillsTrimBatchNormalizeRefusals(t *testing.T) {
	ws := "00000000-0000-0000-0000-000000000001"
	afterDigest := strings.Repeat("1", 64)
	validTarget := func(idx int) AgentSkillsTrimBatchTarget {
		return AgentSkillsTrimBatchTarget{
			AgentID:     fmt.Sprintf("00000000-0000-0000-0000-%012d", idx+10),
			SkillIDs:    []string{skillLow},
			BaseSHA256:  zeroDigest,
			AfterSHA256: afterDigest,
		}
	}
	twentyFive := make([]AgentSkillsTrimBatchTarget, 25)
	for i := range twentyFive {
		twentyFive[i] = validTarget(i)
	}
	if _, err := Normalize(Request{Type: AgentSkillsTrimBatch, Version: 1, Params: trimBatchTestParams(ws, twentyFive)}); err != nil {
		t.Fatalf("25 targets should be accepted, got %v", err)
	}
	twentySix := make([]AgentSkillsTrimBatchTarget, 26)
	for i := range twentySix {
		twentySix[i] = validTarget(i)
	}
	cases := map[string]Request{
		"zero targets": {
			Type: AgentSkillsTrimBatch, Version: 1,
			Params: trimBatchTestParams(ws, []AgentSkillsTrimBatchTarget{}),
		},
		"26 targets": {
			Type: AgentSkillsTrimBatch, Version: 1,
			Params: trimBatchTestParams(ws, twentySix),
		},
		"duplicate agent_id": {
			Type: AgentSkillsTrimBatch, Version: 1,
			Params: trimBatchTestParams(ws, []AgentSkillsTrimBatchTarget{validTarget(0), validTarget(0)}),
		},
		"secret slot": {
			Type: AgentSkillsTrimBatch, Version: 1,
			Params:      trimBatchTestParams(ws, []AgentSkillsTrimBatchTarget{validTarget(0)}),
			SecretSlots: []SecretSlot{slotFor(agentA, "K")},
		},
		"unknown field": {
			Type: AgentSkillsTrimBatch, Version: 1,
			Params: json.RawMessage(`{"workspace_id":"` + ws + `","targets":[{"agent_id":"` + agentA + `","skill_ids":[],"base_sha256":"` + zeroDigest + `","after_sha256":"` + afterDigest + `"}],"base_sha256":"` + zeroDigest + `","after_sha256":"` + afterDigest + `","extra":true}`),
		},
		"no-op target digest": {
			Type: AgentSkillsTrimBatch, Version: 1,
			Params: trimBatchTestParams(ws, []AgentSkillsTrimBatchTarget{{
				AgentID: agentA, SkillIDs: []string{skillLow}, BaseSHA256: zeroDigest, AfterSHA256: zeroDigest,
			}}),
		},
		"null skill_ids": {
			Type: AgentSkillsTrimBatch, Version: 1,
			Params: trimBatchTestParams(ws, []AgentSkillsTrimBatchTarget{{
				AgentID: agentA, SkillIDs: nil, BaseSHA256: zeroDigest, AfterSHA256: afterDigest,
			}}),
		},
		"bad aggregate base digest": {
			Type: AgentSkillsTrimBatch, Version: 1,
			Params: func() json.RawMessage {
				targets := []AgentSkillsTrimBatchTarget{validTarget(0)}
				raw, _ := json.Marshal(AgentSkillsTrimBatchParams{
					WorkspaceID: ws,
					Targets:     targets,
					BaseSHA256:  strings.Repeat("0", 64),
					AfterSHA256: AgentSkillsTrimBatchDigest(ws, targets, true),
				})
				return raw
			}(),
		},
		"bad aggregate after digest": {
			Type: AgentSkillsTrimBatch, Version: 1,
			Params: func() json.RawMessage {
				targets := []AgentSkillsTrimBatchTarget{validTarget(0)}
				raw, _ := json.Marshal(AgentSkillsTrimBatchParams{
					WorkspaceID: ws,
					Targets:     targets,
					BaseSHA256:  AgentSkillsTrimBatchDigest(ws, targets, false),
					AfterSHA256: strings.Repeat("0", 64),
				})
				return raw
			}(),
		},
	}
	for name, req := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Normalize(req)
			var refusal *Error
			if !errors.As(err, &refusal) || refusal.Code != CodeInvalidParams {
				t.Fatalf("got %v; want invalid_params refusal", err)
			}
		})
	}
}
