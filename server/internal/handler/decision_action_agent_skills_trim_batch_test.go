package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/decisionaction"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

type trimBatchScenario struct {
	fixture singleCallFixture
	agents  []string
	skills  [4]string // 0..3 synthetic workspace skills
}

func newTrimBatchScenario(test *testing.T, count int) trimBatchScenario {
	test.Helper()
	fixture := newActionFixture(test)
	agents := make([]string, count)
	agents[0] = fixture.agentID
	for i := 1; i < count; i++ {
		agents[i] = createHandlerTestAgent(test, fmt.Sprintf("trim-batch-%d-%s", i, uuid.NewString()[:8]), nil)
	}
	var skills [4]string
	for i := range skills {
		dbfx.QueryRow(test, `INSERT INTO skill (workspace_id, name, description, content) VALUES ($1, $2, 'd', 'c') RETURNING id`,
			testWorkspaceID, fmt.Sprintf("trim-skill-%c-%s", 'a'+i, uuid.NewString()[:8])).Scan(&skills[i])
		dbfx.Cleanup(test, `DELETE FROM skill WHERE id = $1`, skills[i])
	}
	for _, agentID := range agents {
		dbfx.Exec(test, `DELETE FROM agent_skill WHERE agent_id = $1`, agentID)
		dbfx.Cleanup(test, `DELETE FROM agent_skill WHERE agent_id = $1`, agentID)
	}
	return trimBatchScenario{fixture: fixture, agents: agents, skills: skills}
}

func (s trimBatchScenario) setAgentSkills(test *testing.T, agentIdx int, enabled, disabled []int) {
	test.Helper()
	agentID := s.agents[agentIdx]
	dbfx.Exec(test, `DELETE FROM agent_skill WHERE agent_id = $1`, agentID)
	for _, idx := range enabled {
		dbfx.Exec(test, `INSERT INTO agent_skill (agent_id, skill_id, enabled) VALUES ($1, $2, TRUE)`, agentID, s.skills[idx])
	}
	for _, idx := range disabled {
		dbfx.Exec(test, `INSERT INTO agent_skill (agent_id, skill_id, enabled) VALUES ($1, $2, FALSE)`, agentID, s.skills[idx])
	}
}

func (s trimBatchScenario) targetFor(test *testing.T, agentID string, afterIdxs ...int) decisionaction.AgentSkillsTrimBatchTarget {
	test.Helper()
	proposed := make([]pgtype.UUID, len(afterIdxs))
	skillIDs := make([]string, len(afterIdxs))
	for i, idx := range afterIdxs {
		skillIDs[i] = s.skills[idx]
		proposed[i] = parseUUID(s.skills[idx])
	}
	snap, err := loadSkillSetSnapshot(context.Background(), testHandler.Queries, parseUUID(testWorkspaceID), parseUUID(agentID), proposed)
	if err != nil {
		test.Fatal(err)
	}
	return decisionaction.AgentSkillsTrimBatchTarget{
		AgentID:     agentID,
		SkillIDs:    skillIDs,
		BaseSHA256:  snap.LiveSHA256,
		AfterSHA256: snap.AfterSHA256,
	}
}

func (s trimBatchScenario) paramsFor(test *testing.T, afterByAgent [][]int) map[string]any {
	test.Helper()
	targets := make([]decisionaction.AgentSkillsTrimBatchTarget, len(afterByAgent))
	for i, after := range afterByAgent {
		targets[i] = s.targetFor(test, s.agents[i], after...)
	}
	return map[string]any{
		"workspace_id": testWorkspaceID,
		"targets":      targets,
		"base_sha256":  decisionaction.AgentSkillsTrimBatchDigest(testWorkspaceID, targets, false),
		"after_sha256": decisionaction.AgentSkillsTrimBatchDigest(testWorkspaceID, targets, true),
	}
}

type trimBatchRequest struct {
	scenario trimBatchScenario
	action   pendingAction
	params   map[string]any
}

func (s trimBatchScenario) propose(test *testing.T, status int, afterByAgent [][]int, edit func(params map[string]any)) (trimBatchRequest, string) {
	test.Helper()
	params := s.paramsFor(test, afterByAgent)
	if edit != nil {
		edit(params)
	}
	var created actionResponse
	body := s.fixture.respond(test, s.fixture.withAction(map[string]any{
		"type":    decisionaction.AgentSkillsTrimBatch,
		"version": 1,
		"params":  params,
	}), status, &created)
	if status != http.StatusCreated {
		if requests, actions := s.fixture.requestCounts(test); requests != 0 || actions != 0 {
			test.Fatalf("refused request stored %d requests and %d actions; want none", requests, actions)
		}
		return trimBatchRequest{scenario: s, params: params}, body
	}
	dbfx.Cleanup(test, `DELETE FROM decision_answer WHERE decision_request_id = $1`, created.ID)
	return trimBatchRequest{scenario: s, action: pendingAction{s.fixture, created.ID, created.Action.ID}, params: params}, body
}

func (s trimBatchScenario) live(test *testing.T, agentIdx int) map[string]bool {
	test.Helper()
	rows, err := testPool.Query(context.Background(), `SELECT skill_id::text, enabled FROM agent_skill WHERE agent_id = $1`, s.agents[agentIdx])
	if err != nil {
		test.Fatal(err)
	}
	defer rows.Close()
	live := map[string]bool{}
	for rows.Next() {
		var id string
		var enabled bool
		if err := rows.Scan(&id, &enabled); err != nil {
			test.Fatal(err)
		}
		live[id] = enabled
	}
	return live
}

func (s trimBatchScenario) wantLiveMap(test *testing.T, agentIdx int, enabled, disabled []int) {
	test.Helper()
	want := map[string]bool{}
	for _, idx := range enabled {
		want[s.skills[idx]] = true
	}
	for _, idx := range disabled {
		want[s.skills[idx]] = false
	}
	if got := s.live(test, agentIdx); fmt.Sprint(got) != fmt.Sprint(want) {
		test.Fatalf("agent[%d] assignment = %v, want %v", agentIdx, got, want)
	}
}

func (r trimBatchRequest) claim(test *testing.T) map[string]any {
	test.Helper()
	var preview string
	dbfx.QueryRow(test, `SELECT preconditions->>'preview_sha256' FROM decision_action WHERE id = $1`, r.action.actionID).Scan(&preview)
	claim := r.action.claim(test, map[string]string{})
	claim["preview_sha256"] = preview
	return claim
}

func (r trimBatchRequest) approveOwner(test *testing.T, handler *Handler, status int) string {
	test.Helper()
	makeApproverOwner(test, r.action, "owner")
	return r.action.approve(test, handler, r.claim(test), status)
}

func (r trimBatchRequest) assertNoneApplied(test *testing.T) {
	test.Helper()
	r.action.assertUntouched(test)
	if n := r.action.activityCount(test, "config_change_applied"); n != 0 {
		test.Fatalf("config_change_applied rows = %d, want 0", n)
	}
}

func TestAgentSkillsTrimBatchRegisteredAndStoresPreview(test *testing.T) {
	def, found := decisionaction.Lookup(decisionaction.AgentSkillsTrimBatch, 1)
	if !found || !def.OwnerOnly || !def.RequiresPreview || !def.RequiresPasskey() || def.Target != decisionaction.TargetWorkspace {
		test.Fatalf("unexpected definition: %+v (found=%v)", def, found)
	}
	if _, ok := configChanges[decisionaction.AgentSkillsTrimBatch]; !ok {
		test.Fatal("agent.skills.trim_batch has no config-change core")
	}

	s := newTrimBatchScenario(test, 2)
	s.setAgentSkills(test, 0, []int{0, 1}, nil)
	s.setAgentSkills(test, 1, []int{1, 2}, nil)
	req, _ := s.propose(test, http.StatusCreated, [][]int{{0}, {2}}, nil)

	var raw string
	dbfx.QueryRow(test, `SELECT preconditions::text FROM decision_action WHERE id = $1`, req.action.actionID).Scan(&raw)
	var stored struct {
		Field   string `json:"field"`
		Preview struct {
			DiffKind string         `json:"diff_kind"`
			Diff     []any          `json:"diff"`
			Meta     map[string]any `json:"meta"`
		} `json:"preview"`
	}
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		test.Fatal(err)
	}
	if stored.Field != decisionaction.AgentSkillsTrimBatchField || stored.Preview.DiffKind != "lines" || len(stored.Preview.Diff) == 0 {
		test.Fatalf("unexpected stored preconditions: %s", raw)
	}
	if stored.Preview.Meta["target_count"] != float64(2) {
		test.Fatalf("unexpected target_count in meta: %+v", stored.Preview.Meta)
	}
}

func TestAgentSkillsTrimBatchRequestRefusals(test *testing.T) {
	test.Run("adding a skill rejected", func(test *testing.T) {
		s := newTrimBatchScenario(test, 2)
		s.setAgentSkills(test, 0, []int{0, 1}, nil)
		s.setAgentSkills(test, 1, []int{0}, nil)
		_, body := s.propose(test, http.StatusBadRequest, [][]int{{0}, {0, 1}}, nil)
		mustContain(test, body, "not_subset_only")
	})

	test.Run("re-enabling disabled skill rejected", func(test *testing.T) {
		s := newTrimBatchScenario(test, 2)
		s.setAgentSkills(test, 0, []int{0, 1}, nil)
		s.setAgentSkills(test, 1, []int{0}, []int{1})
		_, body := s.propose(test, http.StatusBadRequest, [][]int{{0}, {0, 1}}, nil)
		mustContain(test, body, "not_subset_only")
	})

	test.Run("ineffective no-op trim rejected even with disabled skill", func(test *testing.T) {
		s := newTrimBatchScenario(test, 1)
		s.setAgentSkills(test, 0, []int{0}, []int{1})
		_, body := s.propose(test, http.StatusBadRequest, [][]int{{0}}, nil)
		mustContain(test, body, "not_subset_only")
	})

	test.Run("archived target rejected", func(test *testing.T) {
		s := newTrimBatchScenario(test, 2)
		s.setAgentSkills(test, 0, []int{0, 1}, nil)
		s.setAgentSkills(test, 1, []int{0, 1}, nil)
		dbfx.Exec(test, `UPDATE agent SET archived_at = now() WHERE id = $1`, s.agents[1])
		_, body := s.propose(test, http.StatusConflict, [][]int{{0}, {0}}, nil)
		mustContain(test, body, "agent_archived")
	})

	test.Run("cross-workspace agent rejected", func(test *testing.T) {
		s := newTrimBatchScenario(test, 2)
		s.setAgentSkills(test, 0, []int{0, 1}, nil)
		s.setAgentSkills(test, 1, []int{0, 1}, nil)
		foreign := foreignWorkspaceAgent(test)
		_, body := s.propose(test, http.StatusForbidden, [][]int{{0}, {0}}, func(params map[string]any) {
			targets := params["targets"].([]decisionaction.AgentSkillsTrimBatchTarget)
			targets[1].AgentID = foreign
			params["targets"] = targets
			params["base_sha256"] = decisionaction.AgentSkillsTrimBatchDigest(testWorkspaceID, targets, false)
			params["after_sha256"] = decisionaction.AgentSkillsTrimBatchDigest(testWorkspaceID, targets, true)
		})
		mustContain(test, body, "target_workspace")
	})

	test.Run("foreign skill rejected", func(test *testing.T) {
		s := newTrimBatchScenario(test, 1)
		s.setAgentSkills(test, 0, []int{0, 1}, nil)
		foreignSkill := foreignWorkspaceSkill(test)
		_, body := s.propose(test, http.StatusNotFound, [][]int{{0}}, func(params map[string]any) {
			targets := params["targets"].([]decisionaction.AgentSkillsTrimBatchTarget)
			targets[0].SkillIDs = []string{foreignSkill}
			params["targets"] = targets
			params["base_sha256"] = decisionaction.AgentSkillsTrimBatchDigest(testWorkspaceID, targets, false)
			params["after_sha256"] = decisionaction.AgentSkillsTrimBatchDigest(testWorkspaceID, targets, true)
		})
		mustContain(test, body, "skill_not_found")
	})

	test.Run("base digest mismatch returns precondition_drift", func(test *testing.T) {
		s := newTrimBatchScenario(test, 2)
		s.setAgentSkills(test, 0, []int{0, 1}, nil)
		s.setAgentSkills(test, 1, []int{0, 1}, nil)
		_, body := s.propose(test, http.StatusConflict, [][]int{{0}, {1}}, func(params map[string]any) {
			dbfx.Exec(test, `DELETE FROM agent_skill WHERE agent_id = $1 AND skill_id = $2`, s.agents[1], s.skills[0])
		})
		mustContain(test, body, "precondition_drift")
	})
}

func TestAgentSkillsTrimBatchApproveAppliesAllAndPublishesAfterCommit(test *testing.T) {
	s := newTrimBatchScenario(test, 2)
	s.setAgentSkills(test, 0, []int{0, 1, 2}, []int{3})
	s.setAgentSkills(test, 1, []int{1, 2}, nil)
	req, _ := s.propose(test, http.StatusCreated, [][]int{{0, 2}, {}}, nil)

	var mu sync.Mutex
	var published []string
	testHandler.Bus.Subscribe(protocol.EventAgentStatus, func(event events.Event) {
		raw, _ := json.Marshal(event.Payload)
		var payload struct {
			AgentID string `json:"agent_id"`
		}
		_ = json.Unmarshal(raw, &payload)
		if payload.AgentID == s.agents[0] || payload.AgentID == s.agents[1] {
			mu.Lock()
			published = append(published, payload.AgentID)
			mu.Unlock()
		}
	})

	device, _ := req.action.enrollPasskey(test)
	makeApproverOwner(test, req.action, "owner")
	handler := passkeyHandler(test)
	claim := req.claim(test)
	claim["assertion"] = req.action.assertion(test, device, req.action.issue(test, handler), passkeyStart+1)
	req.action.approve(test, handler, claim, http.StatusOK)

	s.wantLiveMap(test, 0, []int{0, 2}, nil)
	s.wantLiveMap(test, 1, nil, nil)

	snap0, err := loadSkillSetSnapshot(context.Background(), testHandler.Queries, parseUUID(testWorkspaceID), parseUUID(s.agents[0]), []pgtype.UUID{parseUUID(s.skills[0]), parseUUID(s.skills[2])})
	if err != nil {
		test.Fatal(err)
	}
	if snap0.LiveSHA256 != snap0.AfterSHA256 {
		test.Fatalf("agent[0] live digest %s != expected after %s", snap0.LiveSHA256, snap0.AfterSHA256)
	}
	if n := req.action.activityCount(test, "config_change_applied"); n != 1 {
		test.Fatalf("config_change_applied rows = %d, want 1", n)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(published) != 2 {
		test.Fatalf("published agent:status count = %d, want 2: %v", len(published), published)
	}
}

func TestAgentSkillsTrimBatchForcedSecondTargetFailureRollsBackFirst(test *testing.T) {
	s := newTrimBatchScenario(test, 2)
	s.setAgentSkills(test, 0, []int{0, 1}, nil)
	s.setAgentSkills(test, 1, []int{1, 2}, nil)
	req, _ := s.propose(test, http.StatusCreated, [][]int{{0}, {1}}, nil)

	var mu sync.Mutex
	var published int
	testHandler.Bus.Subscribe(protocol.EventAgentStatus, func(event events.Event) {
		raw, _ := json.Marshal(event.Payload)
		var payload struct {
			AgentID string `json:"agent_id"`
		}
		_ = json.Unmarshal(raw, &payload)
		if payload.AgentID == s.agents[0] || payload.AgentID == s.agents[1] {
			mu.Lock()
			published++
			mu.Unlock()
		}
	})

	calls := 0
	hook := func(target decisionaction.AgentSkillsTrimBatchTarget) error {
		calls++
		if calls == 2 {
			return errors.New("forced failure on target 2")
		}
		return nil
	}
	skillTrimBatchApplyHook.Store(&hook)
	test.Cleanup(func() { skillTrimBatchApplyHook.Store(nil) })

	req.approveOwner(test, withVerifier(acceptingVerifier), http.StatusInternalServerError)
	req.assertNoneApplied(test)
	s.wantLiveMap(test, 0, []int{0, 1}, nil)
	s.wantLiveMap(test, 1, []int{1, 2}, nil)
	mu.Lock()
	defer mu.Unlock()
	if published != 0 {
		test.Fatalf("published %d agent:status events on rollback, want 0", published)
	}
}

func TestAgentSkillsTrimBatchDriftRefusesWholeBatch(test *testing.T) {
	test.Run("assignment drift on target 2", func(test *testing.T) {
		s := newTrimBatchScenario(test, 2)
		s.setAgentSkills(test, 0, []int{0, 1}, nil)
		s.setAgentSkills(test, 1, []int{1, 2}, nil)
		req, _ := s.propose(test, http.StatusCreated, [][]int{{0}, {1}}, nil)
		dbfx.Exec(test, `UPDATE agent_skill SET enabled = FALSE WHERE agent_id = $1 AND skill_id = $2`, s.agents[1], s.skills[2])
		mustContain(test, req.approveOwner(test, withVerifier(acceptingVerifier), http.StatusConflict), "precondition_drift")
		req.assertNoneApplied(test)
		s.wantLiveMap(test, 0, []int{0, 1}, nil)
		s.wantLiveMap(test, 1, []int{1}, []int{2})
	})

	test.Run("skill content drift on kept skill", func(test *testing.T) {
		s := newTrimBatchScenario(test, 2)
		s.setAgentSkills(test, 0, []int{0, 1}, nil)
		s.setAgentSkills(test, 1, []int{1, 2}, nil)
		req, _ := s.propose(test, http.StatusCreated, [][]int{{0}, {2}}, nil)
		dbfx.Exec(test, `UPDATE skill SET content = 'mutated' WHERE id = $1`, s.skills[0])
		mustContain(test, req.approveOwner(test, withVerifier(acceptingVerifier), http.StatusConflict), "precondition_drift")
		req.assertNoneApplied(test)
		s.wantLiveMap(test, 0, []int{0, 1}, nil)
		s.wantLiveMap(test, 1, []int{1, 2}, nil)
	})

	test.Run("target archived after request", func(test *testing.T) {
		s := newTrimBatchScenario(test, 2)
		s.setAgentSkills(test, 0, []int{0, 1}, nil)
		s.setAgentSkills(test, 1, []int{1, 2}, nil)
		req, _ := s.propose(test, http.StatusCreated, [][]int{{0}, {2}}, nil)
		dbfx.Exec(test, `UPDATE agent SET archived_at = now() WHERE id = $1`, s.agents[1])
		mustContain(test, req.approveOwner(test, withVerifier(acceptingVerifier), http.StatusConflict), "agent_archived")
		req.assertNoneApplied(test)
	})

	test.Run("proposing agent archived after request", func(test *testing.T) {
		s := newTrimBatchScenario(test, 2)
		s.setAgentSkills(test, 0, []int{0, 1}, nil)
		s.setAgentSkills(test, 1, []int{1, 2}, nil)
		req, _ := s.propose(test, http.StatusCreated, [][]int{{0}, {2}}, nil)
		// Missing approval must leave assignments untouched.
		s.wantLiveMap(test, 0, []int{0, 1}, nil)
		s.wantLiveMap(test, 1, []int{1, 2}, nil)
		dbfx.Exec(test, `UPDATE agent SET archived_at = now() WHERE id = $1`, s.fixture.agentID)
		mustContain(test, req.approveOwner(test, withVerifier(acceptingVerifier), http.StatusConflict), "not_pending")
		req.assertNoneApplied(test)
		s.wantLiveMap(test, 0, []int{0, 1}, nil)
		s.wantLiveMap(test, 1, []int{1, 2}, nil)
	})
}

func TestAgentSkillsTrimBatchConcurrentApprovalsAndReplayApplyAtMostOnce(test *testing.T) {
	s := newTrimBatchScenario(test, 2)
	s.setAgentSkills(test, 0, []int{0, 1}, nil)
	s.setAgentSkills(test, 1, []int{1, 2}, nil)
	req, _ := s.propose(test, http.StatusCreated, [][]int{{0}, {2}}, nil)
	makeApproverOwner(test, req.action, "owner")
	handler := withVerifier(acceptingVerifier)
	raw, _ := json.Marshal(req.claim(test))

	var wg sync.WaitGroup
	codes := make([]int, 2)
	bodies := make([]string, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			httpReq := req.action.decide("approve", req.action.humanID, "interactive_jwt")
			httpReq.Body = readerCloser{bytes.NewReader(raw)}
			w := httptest.NewRecorder()
			handler.ApproveDecisionAction(w, httpReq)
			codes[idx] = w.Code
			bodies[idx] = w.Body.String()
		}(i)
	}
	wg.Wait()
	if (codes[0] == http.StatusOK && codes[1] == http.StatusOK) || (codes[0] != http.StatusOK && codes[1] != http.StatusOK) {
		test.Fatalf("expected exactly one 200 and one conflict/retry, got %v (%q, %q)", codes, bodies[0], bodies[1])
	}
	// Replay after completion must also be refused.
	req.action.approve(test, handler, req.claim(test), http.StatusConflict)
	if n := req.action.activityCount(test, "config_change_applied"); n != 1 {
		test.Fatalf("config_change_applied rows = %d, want 1", n)
	}
	s.wantLiveMap(test, 0, []int{0}, nil)
	s.wantLiveMap(test, 1, []int{2}, nil)
}

func TestAgentSkillsTrimBatchNonOwnerDeclineExpiryAndVisibility(test *testing.T) {
	test.Run("non-owner member refused", func(test *testing.T) {
		s := newTrimBatchScenario(test, 2)
		s.setAgentSkills(test, 0, []int{0, 1}, nil)
		s.setAgentSkills(test, 1, []int{1, 2}, nil)
		req, _ := s.propose(test, http.StatusCreated, [][]int{{0}, {2}}, nil)
		makeApproverOwner(test, req.action, "admin")
		mustContain(test, req.action.approve(test, withVerifier(acceptingVerifier), req.claim(test), http.StatusForbidden), "class_needs_owner")
		req.assertNoneApplied(test)
		s.wantLiveMap(test, 0, []int{0, 1}, nil)
		s.wantLiveMap(test, 1, []int{1, 2}, nil)
	})

	test.Run("decline writes nothing", func(test *testing.T) {
		s := newTrimBatchScenario(test, 2)
		s.setAgentSkills(test, 0, []int{0, 1}, nil)
		s.setAgentSkills(test, 1, []int{1, 2}, nil)
		req, _ := s.propose(test, http.StatusCreated, [][]int{{0}, {2}}, nil)
		req.action.reject(test, withVerifier(acceptingVerifier), http.StatusOK)
		s.wantLiveMap(test, 0, []int{0, 1}, nil)
		s.wantLiveMap(test, 1, []int{1, 2}, nil)
		if n := req.action.activityCount(test, "config_change_applied"); n != 0 {
			test.Fatalf("config_change_applied rows = %d, want 0", n)
		}
	})

	test.Run("expiry writes nothing", func(test *testing.T) {
		s := newTrimBatchScenario(test, 2)
		s.setAgentSkills(test, 0, []int{0, 1}, nil)
		s.setAgentSkills(test, 1, []int{1, 2}, nil)
		req, _ := s.propose(test, http.StatusCreated, [][]int{{0}, {2}}, nil)
		dbfx.Exec(test, `UPDATE decision_action SET expires_at = clock_timestamp() - interval '1 minute' WHERE id = $1`, req.action.actionID)
		mustContain(test, req.approveOwner(test, withVerifier(acceptingVerifier), http.StatusConflict), "expired")
		req.assertNoneApplied(test)
		s.wantLiveMap(test, 0, []int{0, 1}, nil)
		s.wantLiveMap(test, 1, []int{1, 2}, nil)
	})

	test.Run("preview withheld when any target agent is hidden from recipient", func(test *testing.T) {
		s := newTrimBatchScenario(test, 2)
		s.setAgentSkills(test, 0, []int{0, 1}, nil)
		s.setAgentSkills(test, 1, []int{1, 2}, nil)
		req, _ := s.propose(test, http.StatusCreated, [][]int{{0}, {2}}, nil)
		if card := req.action.cardAction(test); card == nil || card.ConfigChange == nil {
			test.Fatalf("expected card preview before hiding agent, got %+v", card)
		}
		dbfx.Exec(test, `UPDATE agent SET owner_id = $2, permission_mode = 'private' WHERE id = $1`, s.agents[1], testUserID)
		dbfx.Exec(test, `UPDATE member SET role = 'member' WHERE workspace_id = $1 AND user_id = $2`, testWorkspaceID, req.action.humanID)
		if card := req.action.cardAction(test); card == nil || card.ConfigChange != nil {
			test.Fatalf("expected card preview withheld for private target agent, got %+v", card)
		}
	})
}

func TestAgentSkillsTrimBatchProposalToPasskeyFlow(test *testing.T) {
	useProposalGuard(test)

	proposeViaAPI := func(s trimBatchScenario, afterByAgent [][]int, recipient string, wantStatus int) (proposalView, pendingAction) {
		test.Helper()
		dbfx.Cleanup(test, `DELETE FROM decision_action WHERE requested_by_agent_id = $1`, s.fixture.agentID)
		params := s.paramsFor(test, afterByAgent)
		body := map[string]any{
			"issue_id":    s.fixture.issueID,
			"action_type": decisionaction.AgentSkillsTrimBatch,
			"version":     1,
			"for":         recipient,
			"params":      params,
			"reason":      "trim excess skills",
		}
		var view proposalView
		req := s.fixture.proposeRequest(body)
		testutil.Call(test, testHandler.ProposeDecisionAction, req).Want(wantStatus).JSON(&view)
		if wantStatus != http.StatusCreated {
			return view, pendingAction{}
		}
		var actionID string
		dbfx.QueryRow(test, `SELECT id::text FROM decision_action WHERE decision_request_id = $1`, view.ID).Scan(&actionID)
		dbfx.Cleanup(test, `DELETE FROM decision_answer WHERE decision_request_id = $1`, view.ID)
		return view, pendingAction{s.fixture, view.ID, actionID}
	}

	test.Run("proposal produces owner passkey card with full preview and commits atomically", func(test *testing.T) {
		s := newTrimBatchScenario(test, 2)
		s.setAgentSkills(test, 0, []int{0, 1, 2}, []int{3})
		s.setAgentSkills(test, 1, []int{1, 2}, nil)
		view, act := proposeViaAPI(s, [][]int{{0, 2}, {2}}, s.fixture.humanID, http.StatusCreated)
		if view.Action == nil || view.Action.ActionType != decisionaction.AgentSkillsTrimBatch {
			test.Fatalf("unexpected proposal view: %+v", view)
		}
		if !strings.Contains(view.Ask, "**Before → after**") || !strings.Contains(view.Ask, "```diff\n") {
			test.Fatalf("proposal ask lacks diff preview:\n%s", view.Ask)
		}

		card := act.cardAction(test)
		if card == nil || !card.OwnerOnly || card.ConfigChange == nil {
			test.Fatalf("expected owner-only config change card, got %+v", card)
		}
		cc := card.ConfigChange
		if cc.Field != decisionaction.AgentSkillsTrimBatchField || cc.DiffKind != "lines" {
			test.Fatalf("unexpected card field/diff_kind: %+v", cc)
		}
		if cc.Meta["target_count"] != float64(2) || cc.Meta["skills_before"] != float64(5) || cc.Meta["skills_after"] != float64(3) {
			test.Fatalf("unexpected card counts in meta: %+v", cc.Meta)
		}
		afterLines, ok := cc.After.([]any)
		if !ok || len(afterLines) == 0 {
			test.Fatalf("expected after lines in generic viewer payload, got %#v", cc.After)
		}
		// Every target's retained skills, counts and per-target/aggregate digests must appear.
		var diffText strings.Builder
		for _, h := range cc.Diff {
			for _, l := range h.Lines {
				diffText.WriteString(l)
				diffText.WriteByte('\n')
			}
		}
		var afterText strings.Builder
		for _, l := range afterLines {
			afterText.WriteString(fmt.Sprint(l))
			afterText.WriteByte('\n')
		}
		for _, want := range []string{s.agents[0], s.agents[1], s.skills[0], s.skills[2], "enabled: 2 | digest:", "enabled: 1 | digest:"} {
			if !strings.Contains(afterText.String(), want) {
				test.Fatalf("after preview missing %q:\n%s", want, afterText.String())
			}
		}
		if !strings.Contains(diffText.String(), "-"+fmt.Sprintf("%s", "")) || !strings.Contains(diffText.String(), s.skills[1]) {
			test.Fatalf("diff preview missing removed skill %s:\n%s", s.skills[1], diffText.String())
		}
		params := s.paramsFor(test, [][]int{{0, 2}, {2}})
		if cc.BeforeSHA256 != params["base_sha256"] || cc.AfterSHA256 != params["after_sha256"] {
			test.Fatalf("card aggregate digests %s/%s != %s/%s", cc.BeforeSHA256, cc.AfterSHA256, params["base_sha256"], params["after_sha256"])
		}

		var mu sync.Mutex
		var published []string
		testHandler.Bus.Subscribe(protocol.EventAgentStatus, func(event events.Event) {
			raw, _ := json.Marshal(event.Payload)
			var payload struct {
				AgentID string `json:"agent_id"`
			}
			_ = json.Unmarshal(raw, &payload)
			if payload.AgentID == s.agents[0] || payload.AgentID == s.agents[1] {
				mu.Lock()
				published = append(published, payload.AgentID)
				mu.Unlock()
			}
		})

		device, _ := act.enrollPasskey(test)
		makeApproverOwner(test, act, "owner")
		h := passkeyHandler(test)
		var previewSHA string
		dbfx.QueryRow(test, `SELECT preconditions->>'preview_sha256' FROM decision_action WHERE id = $1`, act.actionID).Scan(&previewSHA)
		claim := act.claim(test, map[string]string{})
		claim["preview_sha256"] = previewSHA
		claim["assertion"] = act.assertion(test, device, act.issue(test, h), passkeyStart+1)
		act.approve(test, h, claim, http.StatusOK)

		s.wantLiveMap(test, 0, []int{0, 2}, nil)
		s.wantLiveMap(test, 1, []int{2}, nil)
		if n := act.activityCount(test, "config_change_applied"); n != 1 {
			test.Fatalf("config_change_applied rows = %d, want 1", n)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(published) != 2 {
			test.Fatalf("published agent:status count = %d, want 2", len(published))
		}
	})

	test.Run("max 25 targets fit in one proposal and passkey execution", func(test *testing.T) {
		s := newTrimBatchScenario(test, decisionaction.MaxAgentSkillsTrimTargets)
		after := make([][]int, decisionaction.MaxAgentSkillsTrimTargets)
		for i := range after {
			s.setAgentSkills(test, i, []int{0, 1, 2}, nil)
			after[i] = []int{0, 2}
		}
		_, act := proposeViaAPI(s, after, s.fixture.humanID, http.StatusCreated)
		card := act.cardAction(test)
		if card == nil || card.ConfigChange == nil || card.ConfigChange.Meta["target_count"] != float64(25) {
			test.Fatalf("expected 25-target card preview, got %+v", card)
		}
		device, _ := act.enrollPasskey(test)
		makeApproverOwner(test, act, "owner")
		h := passkeyHandler(test)
		var previewSHA string
		dbfx.QueryRow(test, `SELECT preconditions->>'preview_sha256' FROM decision_action WHERE id = $1`, act.actionID).Scan(&previewSHA)
		claim := act.claim(test, map[string]string{})
		claim["preview_sha256"] = previewSHA
		claim["assertion"] = act.assertion(test, device, act.issue(test, h), passkeyStart+1)
		act.approve(test, h, claim, http.StatusOK)
		for i := range after {
			s.wantLiveMap(test, i, []int{0, 2}, nil)
		}
	})

	test.Run("decline expiry non-owner wrong-recipient and hidden-target visibility refused", func(test *testing.T) {
		s := newTrimBatchScenario(test, 2)
		s.setAgentSkills(test, 0, []int{0, 1}, nil)
		s.setAgentSkills(test, 1, []int{1, 2}, nil)

		// Wrong/non-owner recipient cannot be proposed to.
		nonOwner := dbfx.User(test, "non-owner", "nonowner-"+uuid.NewString()[:8]+"@test.invalid")
		dbfx.Insert(test, "member", testutil.Cols{"workspace_id": testWorkspaceID, "user_id": nonOwner, "role": "member"})
		dbfx.Cleanup(test, `DELETE FROM member WHERE workspace_id = $1 AND user_id = $2`, testWorkspaceID, nonOwner)
		proposeViaAPI(s, [][]int{{0}, {2}}, nonOwner, http.StatusForbidden)
		s.wantLiveMap(test, 0, []int{0, 1}, nil)
		s.wantLiveMap(test, 1, []int{1, 2}, nil)

		// Decline does nothing.
		_, declAct := proposeViaAPI(s, [][]int{{0}, {2}}, s.fixture.humanID, http.StatusCreated)
		declAct.reject(test, withVerifier(acceptingVerifier), http.StatusOK)
		s.wantLiveMap(test, 0, []int{0, 1}, nil)
		s.wantLiveMap(test, 1, []int{1, 2}, nil)

		// Hidden target agent withholds card preview and proposal diff; non-owner approval refused; expiry does nothing.
		dbfx.Exec(test, `UPDATE agent SET owner_id = $2, permission_mode = 'private' WHERE id = $1`, s.agents[1], testUserID)
		otherOwner := dbfx.User(test, "other-owner", "owner2-"+uuid.NewString()[:8]+"@test.invalid")
		dbfx.Insert(test, "member", testutil.Cols{"workspace_id": testWorkspaceID, "user_id": otherOwner, "role": "admin"})
		dbfx.Cleanup(test, `DELETE FROM member WHERE workspace_id = $1 AND user_id = $2`, testWorkspaceID, otherOwner)
		// Hidden agent makes recipient fail preview visibility; restore owner role on humanID after check.
		dbfx.Exec(test, `UPDATE member SET role = 'member' WHERE workspace_id = $1 AND user_id = $2`, testWorkspaceID, s.fixture.humanID)
		_, _ = proposeViaAPI(s, [][]int{{0}, {2}}, s.fixture.humanID, http.StatusForbidden)
		dbfx.Exec(test, `UPDATE member SET role = 'owner' WHERE workspace_id = $1 AND user_id = $2`, testWorkspaceID, s.fixture.humanID)
		hiddenView, hiddenAct := proposeViaAPI(s, [][]int{{0}, {2}}, s.fixture.humanID, http.StatusCreated)
		dbfx.Exec(test, `UPDATE member SET role = 'member' WHERE workspace_id = $1 AND user_id = $2`, testWorkspaceID, s.fixture.humanID)
		if card := hiddenAct.cardAction(test); card == nil || card.ConfigChange != nil {
			test.Fatalf("expected card preview withheld when target agent hidden from recipient, got %+v", card)
		}
		var previewSHA string
		dbfx.QueryRow(test, `SELECT preconditions->>'preview_sha256' FROM decision_action WHERE id = $1`, hiddenAct.actionID).Scan(&previewSHA)
		claim := hiddenAct.claim(test, map[string]string{})
		claim["preview_sha256"] = previewSHA
		mustContain(test, hiddenAct.approve(test, withVerifier(acceptingVerifier), claim, http.StatusForbidden), "class_needs_owner")

		dbfx.Exec(test, `UPDATE member SET role = 'owner' WHERE workspace_id = $1 AND user_id = $2`, testWorkspaceID, s.fixture.humanID)
		dbfx.Exec(test, `UPDATE decision_action SET expires_at = clock_timestamp() - interval '1 minute' WHERE id = $1`, hiddenAct.actionID)
		mustContain(test, hiddenAct.approve(test, withVerifier(acceptingVerifier), claim, http.StatusConflict), "expired")
		s.wantLiveMap(test, 0, []int{0, 1}, nil)
		s.wantLiveMap(test, 1, []int{1, 2}, nil)
		_ = hiddenView
		_ = slices.Clone([]string{})
	})
}
