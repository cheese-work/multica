package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/multica-ai/multica/server/internal/bgagents"
	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/reviewindependence"
	"github.com/multica-ai/multica/server/internal/util"
	"github.com/multica-ai/multica/server/internal/workflowfailover"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

type failoverFixture struct {
	pool        *pgxpool.Pool
	workspaceID pgtype.UUID
	ownerID     pgtype.UUID
	otherUserID pgtype.UUID
	projectID   pgtype.UUID
	issueID     pgtype.UUID
}

func newFailoverFixture(t *testing.T) *failoverFixture {
	t.Helper()
	pool := newResolveOriginatorPool(t)
	ctx := context.Background()

	var ownerID, otherID, wsID, projID, issueID pgtype.UUID
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	if err := pool.QueryRow(ctx, `INSERT INTO "user" (name, email) VALUES ('WF Owner', $1) RETURNING id`, "wf-owner-"+suffix+"@multica.test").Scan(&ownerID); err != nil {
		t.Fatalf("seed owner: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO "user" (name, email) VALUES ('WF Other', $1) RETURNING id`, "wf-other-"+suffix+"@multica.test").Scan(&otherID); err != nil {
		t.Fatalf("seed other user: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO workspace (name, slug, issue_prefix) VALUES ('wf-ws', $1, 'WF') RETURNING id`, "wf-ws-"+suffix).Scan(&wsID); err != nil {
		t.Fatalf("seed workspace: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM workspace WHERE id = $1`, wsID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM "user" WHERE id IN ($1, $2)`, ownerID, otherID)
	})
	if _, err := pool.Exec(ctx, `INSERT INTO member (workspace_id, user_id, role) VALUES ($1, $2, 'owner'), ($1, $3, 'member')`, wsID, ownerID, otherID); err != nil {
		t.Fatalf("seed members: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO project (workspace_id, title, visibility, status) VALUES ($1, 'wf-proj', 'workspace', 'in_progress') RETURNING id`, wsID).Scan(&projID); err != nil {
		t.Fatalf("seed project: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO issue (workspace_id, project_id, title, status, creator_type, creator_id) VALUES ($1, $2, 'feat(routing): test issue', 'in_progress', 'member', $3) RETURNING id`, wsID, projID, ownerID).Scan(&issueID); err != nil {
		t.Fatalf("seed issue: %v", err)
	}
	return &failoverFixture{
		pool:        pool,
		workspaceID: wsID,
		ownerID:     ownerID,
		otherUserID: otherID,
		projectID:   projID,
		issueID:     issueID,
	}
}

func (f *failoverFixture) addRuntime(t *testing.T, name, provider string) pgtype.UUID {
	t.Helper()
	var id pgtype.UUID
	err := f.pool.QueryRow(context.Background(), `
		INSERT INTO agent_runtime (workspace_id, name, runtime_mode, provider, status, device_info, metadata, owner_id, visibility, last_seen_at)
		VALUES ($1, $2, 'cloud', $3, 'online', '', '{}'::jsonb, $4, 'public', now())
		RETURNING id
	`, f.workspaceID, name, provider, f.ownerID).Scan(&id)
	if err != nil {
		t.Fatalf("seed runtime %s: %v", name, err)
	}
	return id
}

func (f *failoverFixture) addAgent(t *testing.T, name string, runtimeID pgtype.UUID, model string) pgtype.UUID {
	t.Helper()
	var id pgtype.UUID
	err := f.pool.QueryRow(context.Background(), `
		INSERT INTO agent (workspace_id, name, runtime_mode, runtime_config, runtime_id, visibility, permission_mode, max_concurrent_tasks, owner_id, instructions, custom_env, custom_args, model)
		VALUES ($1, $2, 'cloud', '{}'::jsonb, $3, 'workspace', 'public_to', 2, $4, '', '{}'::jsonb, '[]'::jsonb, $5)
		RETURNING id
	`, f.workspaceID, name, runtimeID, f.ownerID, model).Scan(&id)
	if err != nil {
		t.Fatalf("seed agent %s: %v", name, err)
	}
	if _, err := f.pool.Exec(context.Background(), `INSERT INTO agent_invocation_target (agent_id, target_type, target_id) VALUES ($1, 'workspace', $2)`, id, f.workspaceID); err != nil {
		t.Fatalf("seed agent invocation target %s: %v", name, err)
	}
	return id
}

func (f *failoverFixture) setSettings(t *testing.T, settings map[string]any) {
	t.Helper()
	raw, err := json.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(context.Background(), `UPDATE workspace SET settings = $2 WHERE id = $1`, f.workspaceID, raw); err != nil {
		t.Fatalf("update workspace settings: %v", err)
	}
}

func (f *failoverFixture) setFailover(t *testing.T, enabled bool, routes map[string][]workflowfailover.Alternative) {
	t.Helper()
	f.setSettings(t, map[string]any{
		workflowfailover.SettingsKey: map[string]any{
			"enabled": enabled,
			"routes":  routes,
		},
	})
}

func mustJSONBytes(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func (f *failoverFixture) setBreaker(t *testing.T, provider, state string, nextProbeOffset string) {
	t.Helper()
	_, err := f.pool.Exec(context.Background(), `
		INSERT INTO provider_breaker (workspace_id, provider, state, opened_at, next_probe_at)
		VALUES ($1, $2, $3, now() - interval '1 minute', now() + $4::interval)
		ON CONFLICT (workspace_id, provider) DO UPDATE
		SET state = EXCLUDED.state, opened_at = EXCLUDED.opened_at, next_probe_at = EXCLUDED.next_probe_at, canary_task_id = NULL, version = provider_breaker.version + 1
	`, f.workspaceID, provider, state, nextProbeOffset)
	if err != nil {
		t.Fatalf("set breaker (%s,%s): %v", provider, state, err)
	}
}

func (f *failoverFixture) baseInput(primary pgtype.UUID) FailoverSelectInput {
	return FailoverSelectInput{
		WorkspaceID:      f.workspaceID,
		IssueID:          f.issueID,
		ProjectID:        f.projectID,
		Title:            "feat(routing): test issue",
		Step:             "in_progress",
		PrimaryAgentID:   primary,
		ActorType:        "member",
		ActorID:          util.UUIDToString(f.ownerID),
		OriginatorUserID: util.UUIDToString(f.ownerID),
		AccountableID:    f.ownerID,
	}
}

func TestWorkflowFailoverSelector_BaselinePreservedWhenHealthyDisabledOrUnmatched(t *testing.T) {
	f := newFailoverFixture(t)
	ctx := context.Background()
	q := db.New(f.pool)

	rtOpenAI := f.addRuntime(t, "rt-openai", "codex")
	rtGoogle := f.addRuntime(t, "rt-google", "antigravity")
	primary := f.addAgent(t, "primary-openai", rtOpenAI, "gpt-5.6-sol")
	alt := f.addAgent(t, "alt-google", rtGoogle, "gemini-4-hydrogen-high")
	unmatched := f.addAgent(t, "unmatched-openai", rtOpenAI, "gpt-5.6-terra")
	unknownModel := f.addAgent(t, "unknown-primary", rtOpenAI, "custom:unknown-model")

	route := map[string][]workflowfailover.Alternative{
		util.UUIDToString(primary): {{AgentID: util.UUIDToString(alt), RuntimeID: util.UUIDToString(rtGoogle)}},
	}

	// 1. Disabled config even with open breaker -> baseline preserved.
	f.setBreaker(t, "openai", "open", "5 minutes")
	f.setFailover(t, false, route)
	dec, err := SelectWorkflowFailover(ctx, q, f.baseInput(primary))
	if err != nil {
		t.Fatal(err)
	}
	if dec.Rerouted || dec.SelectedAgentID != primary || dec.Reason != FailoverReasonNone {
		t.Fatalf("disabled config rerouted = %+v; want baseline", dec)
	}

	// 2. Malformed stored config -> disabled with diagnostic, baseline preserved.
	f.setSettings(t, map[string]any{workflowfailover.SettingsKey: "not-an-object"})
	dec, err = SelectWorkflowFailover(ctx, q, f.baseInput(primary))
	if err != nil {
		t.Fatal(err)
	}
	if !dec.ConfigMalformed || dec.ConfigDiagnostic == "" || dec.Rerouted || dec.SelectedAgentID != primary {
		t.Fatalf("malformed config = %+v; want ConfigMalformed with diagnostic and baseline", dec)
	}

	// 3. Enabled config, unmatched primary -> baseline preserved.
	f.setFailover(t, true, route)
	dec, err = SelectWorkflowFailover(ctx, q, f.baseInput(unmatched))
	if err != nil {
		t.Fatal(err)
	}
	if dec.Rerouted || dec.SelectedAgentID != unmatched || dec.FailoverTriggered {
		t.Fatalf("unmatched primary = %+v; want baseline", dec)
	}

	// 4. Unknown primary model -> ProviderBreakerAdmit is normal -> baseline preserved.
	dec, err = SelectWorkflowFailover(ctx, q, f.baseInput(unknownModel))
	if err != nil {
		t.Fatal(err)
	}
	if dec.Rerouted || dec.SelectedAgentID != unknownModel {
		t.Fatalf("unknown primary = %+v; want baseline", dec)
	}

	// 5. Healthy (closed) primary -> baseline preserved even when alternate is configured.
	f.setBreaker(t, "openai", "closed", "-1 minute")
	dec, err = SelectWorkflowFailover(ctx, q, f.baseInput(primary))
	if err != nil {
		t.Fatal(err)
	}
	if dec.Rerouted || dec.SelectedAgentID != primary || dec.Reason != FailoverReasonNone {
		t.Fatalf("closed primary = %+v; want baseline", dec)
	}

	// 6. Probe-due open primary -> ProviderBreakerAdmit is normal -> baseline preserved.
	f.setBreaker(t, "openai", "open", "-1 second")
	dec, err = SelectWorkflowFailover(ctx, q, f.baseInput(primary))
	if err != nil {
		t.Fatal(err)
	}
	if dec.Rerouted || dec.SelectedAgentID != primary || dec.PrimaryAdmit != "normal" {
		t.Fatalf("probe-due primary = %+v; want baseline normal admission", dec)
	}

	// 7. BackgroundAgentReachable still returns true during an open breaker (not globally altered).
	f.setBreaker(t, "openai", "open", "5 minutes")
	if !BackgroundAgentReachable(ctx, q, bgagents.Routing, f.workspaceID, util.UUIDToString(primary)) {
		t.Fatal("BackgroundAgentReachable must remain unchanged under open breaker")
	}
}

func TestWorkflowFailoverSelector_OrderedFiniteSelectionAndNoRecursion(t *testing.T) {
	f := newFailoverFixture(t)
	ctx := context.Background()
	q := db.New(f.pool)

	rtOpenAI := f.addRuntime(t, "rt-openai", "codex")
	rtClaude := f.addRuntime(t, "rt-claude", "claude")
	rtGoogle := f.addRuntime(t, "rt-google", "antigravity")

	primary := f.addAgent(t, "primary-openai", rtOpenAI, "gpt-5.6-sol")
	altClaude := f.addAgent(t, "alt-claude", rtClaude, "claude-sonnet-5-5")
	altGoogle := f.addAgent(t, "alt-google", rtGoogle, "gemini-4-neon-high")
	altThird := f.addAgent(t, "alt-third", rtGoogle, "gemini-4-carbon-high")

	// Give altClaude its own route to altThird, and put altClaude held too:
	// primary -> [altClaude, altGoogle] must NOT recurse into altClaude's route (altThird).
	routes := map[string][]workflowfailover.Alternative{
		util.UUIDToString(primary): {
			{AgentID: util.UUIDToString(altClaude), RuntimeID: util.UUIDToString(rtClaude)},
			{AgentID: util.UUIDToString(altGoogle), RuntimeID: util.UUIDToString(rtGoogle)},
		},
		util.UUIDToString(altClaude): {
			{AgentID: util.UUIDToString(altThird), RuntimeID: util.UUIDToString(rtGoogle)},
		},
	}
	f.setFailover(t, true, routes)

	for _, primaryState := range []string{"open", "half_open", "draining"} {
		t.Run("primary_"+primaryState, func(t *testing.T) {
			f.setBreaker(t, "openai", primaryState, "5 minutes")
			f.setBreaker(t, "anthropic", "open", "5 minutes")
			f.setBreaker(t, "google", "closed", "-1 minute")

			dec, err := SelectWorkflowFailover(ctx, q, f.baseInput(primary))
			if err != nil {
				t.Fatal(err)
			}
			if !dec.Rerouted || dec.SelectedAgentID != altGoogle || dec.SelectedRuntimeID != rtGoogle || dec.Reason != FailoverReasonProviderBreakerHold {
				t.Fatalf("selection = %+v; want altGoogle (%s) with provider_breaker_hold", dec, util.UUIDToString(altGoogle))
			}
			if len(dec.Candidates) != 2 || dec.Candidates[0].RejectionCode != RejectionBreakerHold || !dec.Candidates[1].Admitted {
				t.Fatalf("candidates = %+v; want [breaker_hold, admitted]", dec.Candidates)
			}
		})
	}

	// Verify no recursive fallback when primary routes only to held altClaude (even though altClaude -> altThird is healthy).
	f.setFailover(t, true, map[string][]workflowfailover.Alternative{
		util.UUIDToString(primary): {
			{AgentID: util.UUIDToString(altClaude), RuntimeID: util.UUIDToString(rtClaude)},
		},
		util.UUIDToString(altClaude): {
			{AgentID: util.UUIDToString(altThird), RuntimeID: util.UUIDToString(rtGoogle)},
		},
	})
	f.setBreaker(t, "openai", "open", "5 minutes")
	f.setBreaker(t, "anthropic", "open", "5 minutes")
	f.setBreaker(t, "google", "closed", "-1 minute")

	dec, err := SelectWorkflowFailover(ctx, q, f.baseInput(primary))
	if err != nil {
		t.Fatal(err)
	}
	if dec.Rerouted || dec.SelectedAgentID != primary || dec.Reason != FailoverReasonNoHealthyFallback {
		t.Fatalf("non-recursive exhaustion = %+v; want retained primary with no_healthy_fallback", dec)
	}

	// Busy capacity is NOT an outage: an active running task on primary keeps primary when closed,
	// and an active running task on altGoogle does not prevent selecting altGoogle when primary is open.
	if _, err := f.pool.Exec(ctx, `
		INSERT INTO agent_task_queue (agent_id, runtime_id, issue_id, status, priority, originator_user_id, accountable_user_id)
		VALUES ($1, $2, $3, 'running', 0, $4, $4), ($5, $6, $3, 'running', 0, $4, $4)
	`, primary, rtOpenAI, f.issueID, f.ownerID, altGoogle, rtGoogle); err != nil {
		t.Fatal(err)
	}
	f.setFailover(t, true, map[string][]workflowfailover.Alternative{
		util.UUIDToString(primary): {{AgentID: util.UUIDToString(altGoogle), RuntimeID: util.UUIDToString(rtGoogle)}},
	})
	f.setBreaker(t, "openai", "closed", "-1 minute")
	dec, err = SelectWorkflowFailover(ctx, q, f.baseInput(primary))
	if err != nil || dec.Rerouted || dec.SelectedAgentID != primary {
		t.Fatalf("busy closed primary = %+v, err=%v; want baseline", dec, err)
	}
	f.setBreaker(t, "openai", "open", "5 minutes")
	dec, err = SelectWorkflowFailover(ctx, q, f.baseInput(primary))
	if err != nil || !dec.Rerouted || dec.SelectedAgentID != altGoogle {
		t.Fatalf("busy healthy alternate = %+v, err=%v; want altGoogle", dec, err)
	}
}

func TestWorkflowFailoverSelector_ProbeDueAlternateAdmittedWithoutCanaryReservation(t *testing.T) {
	f := newFailoverFixture(t)
	ctx := context.Background()
	q := db.New(f.pool)

	rtOpenAI := f.addRuntime(t, "rt-openai", "codex")
	rtGoogle := f.addRuntime(t, "rt-google", "antigravity")
	primary := f.addAgent(t, "primary-openai", rtOpenAI, "gpt-5.6-sol")
	altGoogle := f.addAgent(t, "alt-google", rtGoogle, "gemini-4-carbon-high")

	f.setFailover(t, true, map[string][]workflowfailover.Alternative{
		util.UUIDToString(primary): {{AgentID: util.UUIDToString(altGoogle), RuntimeID: util.UUIDToString(rtGoogle)}},
	})
	f.setBreaker(t, "openai", "open", "5 minutes")
	f.setBreaker(t, "google", "open", "-1 second") // probe due!

	var versionBefore int32
	if err := f.pool.QueryRow(ctx, `SELECT version FROM provider_breaker WHERE workspace_id=$1 AND provider='google'`, f.workspaceID).Scan(&versionBefore); err != nil {
		t.Fatal(err)
	}

	dec, err := SelectWorkflowFailover(ctx, q, f.baseInput(primary))
	if err != nil {
		t.Fatal(err)
	}
	if !dec.Rerouted || dec.SelectedAgentID != altGoogle {
		t.Fatalf("probe-due alternate = %+v; want admitted altGoogle", dec)
	}

	// Selection must NOT reserve a canary or mutate breaker state/version.
	var state string
	var canary pgtype.UUID
	var versionAfter int32
	if err := f.pool.QueryRow(ctx, `SELECT state, canary_task_id, version FROM provider_breaker WHERE workspace_id=$1 AND provider='google'`, f.workspaceID).Scan(&state, &canary, &versionAfter); err != nil {
		t.Fatal(err)
	}
	if state != "open" || canary.Valid || versionAfter != versionBefore {
		t.Fatalf("selection mutated breaker: state=%q canary=%v version=%d->%d", state, canary.Valid, versionBefore, versionAfter)
	}
}

func TestWorkflowFailoverSelector_EveryRejectionAndPrecedenceBranch(t *testing.T) {
	t.Run("every_rejection_code", func(t *testing.T) {
		f := newFailoverFixture(t)
		ctx := context.Background()
		q := db.New(f.pool)

		rtOpenAI := f.addRuntime(t, "rt-openai", "codex")
		primary := f.addAgent(t, "primary-openai", rtOpenAI, "gpt-5.6-sol")
		f.setBreaker(t, "openai", "open", "5 minutes")

		// Seed agents for every rejection class.
		rtArchived := f.addRuntime(t, "rt-archived", "antigravity")
		aArchived := f.addAgent(t, "archived", rtArchived, "gemini-4-neon-high")
		_, _ = f.pool.Exec(ctx, `UPDATE agent SET archived_at = now() WHERE id = $1`, aArchived)

		rtMovedA := f.addRuntime(t, "rt-moved-a", "antigravity")
		rtMovedB := f.addRuntime(t, "rt-moved-b", "antigravity")
		aMismatch := f.addAgent(t, "mismatch", rtMovedB, "gemini-4-neon-high")

		rtOffline := f.addRuntime(t, "rt-offline", "antigravity")
		_, _ = f.pool.Exec(ctx, `UPDATE agent_runtime SET status = 'offline' WHERE id = $1`, rtOffline)
		aOffline := f.addAgent(t, "offline", rtOffline, "gemini-4-neon-high")

		rtStale := f.addRuntime(t, "rt-stale", "antigravity")
		// Status is the only liveness input (MUL-10946): an online row with an
		// old last_seen_at stays eligible, so the stale runtime is one the
		// sweeper already flipped offline.
		_, _ = f.pool.Exec(ctx, `UPDATE agent_runtime SET status = 'offline', last_seen_at = now() - interval '5 minutes' WHERE id = $1`, rtStale)
		aStale := f.addAgent(t, "stale", rtStale, "gemini-4-neon-high")

		rtPaused := f.addRuntime(t, "rt-paused", "antigravity")
		aPaused := f.addAgent(t, "paused", rtPaused, "gemini-4-neon-high")
		_, _ = f.pool.Exec(ctx, `UPDATE agent SET scheduling_paused_at = now() WHERE id = $1`, aPaused)

		rtUnknown := f.addRuntime(t, "rt-unknown", "antigravity")
		aUnknown := f.addAgent(t, "unknown", rtUnknown, "claude-sonnet-5-5[1m][2m]")

		rtProvHold := f.addRuntime(t, "rt-provhold", "claude")
		aProvHold := f.addAgent(t, "provhold", rtProvHold, "claude-sonnet-5-5")

		rtBrkHold := f.addRuntime(t, "rt-brkhold", "codex")
		aBrkHold := f.addAgent(t, "brkhold", rtBrkHold, "gpt-5.6-terra")

		rtRoleScope := f.addRuntime(t, "rt-rolescope", "antigravity")
		aRoleScope := f.addAgent(t, "rolescope", rtRoleScope, "gemini-4-carbon-high")

		rtPrivate := f.addRuntime(t, "rt-private", "antigravity")
		aPrivate := f.addAgent(t, "private-agent", rtPrivate, "gemini-4-hydrogen-high")
		_, _ = f.pool.Exec(ctx, `UPDATE agent SET permission_mode = 'private' WHERE id = $1`, aPrivate)

		alts := []workflowfailover.Alternative{
			{AgentID: util.UUIDToString(aArchived), RuntimeID: util.UUIDToString(rtArchived)},
			{AgentID: util.UUIDToString(aMismatch), RuntimeID: util.UUIDToString(rtMovedA)},
			{AgentID: util.UUIDToString(aOffline), RuntimeID: util.UUIDToString(rtOffline)},
			{AgentID: util.UUIDToString(aStale), RuntimeID: util.UUIDToString(rtStale)},
			{AgentID: util.UUIDToString(aPaused), RuntimeID: util.UUIDToString(rtPaused)},
			{AgentID: util.UUIDToString(aUnknown), RuntimeID: util.UUIDToString(rtUnknown)},
			{AgentID: util.UUIDToString(aProvHold), RuntimeID: util.UUIDToString(rtProvHold)},
			{AgentID: util.UUIDToString(aBrkHold), RuntimeID: util.UUIDToString(rtBrkHold)},
			{AgentID: util.UUIDToString(aRoleScope), RuntimeID: util.UUIDToString(rtRoleScope)},
			{AgentID: util.UUIDToString(aPrivate), RuntimeID: util.UUIDToString(rtPrivate)},
		}

		f.setSettings(t, map[string]any{
			workflowfailover.SettingsKey: map[string]any{
				"enabled": true,
				"routes":  map[string]any{util.UUIDToString(primary): alts},
			},
			"provider_holds": []map[string]any{
				{"provider": "anthropic", "text": "hold anthropic"},
			},
			"agent_role_scope": map[string]any{
				"agents": map[string]any{
					util.UUIDToString(aRoleScope): []string{"plan"},
				},
			},
		})

		in := f.baseInput(primary)
		// Run as otherUserID so aPrivate (owned by ownerID) is denied.
		in.ActorID = util.UUIDToString(f.otherUserID)
		in.OriginatorUserID = util.UUIDToString(f.otherUserID)

		dec, err := SelectWorkflowFailover(ctx, q, in)
		if err != nil {
			t.Fatal(err)
		}
		if dec.Rerouted || dec.SelectedAgentID != primary || dec.Reason != FailoverReasonNoHealthyFallback {
			t.Fatalf("exhaustion = %+v; want retained primary + no_healthy_fallback", dec)
		}
		want := []FailoverRejectionCode{
			RejectionArchived,
			RejectionRuntimeMismatch,
			RejectionRuntimeUnreach,
			RejectionRuntimeUnreach,
			RejectionPaused,
			RejectionUnknownIdentity,
			RejectionProviderHold,
			RejectionBreakerHold,
			RejectionRoleScope,
			RejectionAccessDenied,
		}
		if len(dec.Candidates) != len(want) {
			t.Fatalf("candidates len = %d, want %d (%+v)", len(dec.Candidates), len(want), dec.Candidates)
		}
		for i, w := range want {
			if dec.Candidates[i].RejectionCode != w {
				t.Errorf("candidate[%d] code = %q, want %q", i, dec.Candidates[i].RejectionCode, w)
			}
		}
	})

	t.Run("precedence_and_reviewer_codes", func(t *testing.T) {
		f := newFailoverFixture(t)
		ctx := context.Background()
		q := db.New(f.pool)

		rtOpenAI := f.addRuntime(t, "rt-openai", "codex")
		rtClaude := f.addRuntime(t, "rt-claude", "claude")
		rtGoogle := f.addRuntime(t, "rt-google", "antigravity")
		primary := f.addAgent(t, "primary", rtOpenAI, "gpt-5.6-sol")
		f.setBreaker(t, "openai", "open", "5 minutes")
		f.setBreaker(t, "google", "open", "5 minutes") // held too

		// Candidate 1: archived AND mismatched runtime AND held -> archived wins.
		c1 := f.addAgent(t, "c1", rtGoogle, "gemini-4-neon-high")
		_, _ = f.pool.Exec(ctx, `UPDATE agent SET archived_at = now() WHERE id = $1`, c1)

		// Candidate 2: offline runtime AND paused AND unknown model -> runtime_unreachable wins.
		rtOff := f.addRuntime(t, "rt-off", "antigravity")
		_, _ = f.pool.Exec(ctx, `UPDATE agent_runtime SET status = 'offline' WHERE id = $1`, rtOff)
		c2 := f.addAgent(t, "c2", rtOff, "unknown-x")
		_, _ = f.pool.Exec(ctx, `UPDATE agent SET scheduling_paused_at = now() WHERE id = $1`, c2)

		// Candidate 3 & 4 & 5: author_identity, author_lab, unknown_identity in reviewer mode.
		c3Author := f.addAgent(t, "c3-author", rtClaude, "claude-sonnet-5-5")
		c4AuthorLab := f.addAgent(t, "c4-author-lab", rtClaude, "claude-haiku-5-5")
		c5UnknownLab := f.addAgent(t, "c5-unknown-lab", rtClaude, "claude-fable-5-2[1m]")

		// Candidate 6: role_scope beats access_denied on private project.
		var secretProj pgtype.UUID
		if err := f.pool.QueryRow(ctx, `INSERT INTO project (workspace_id, title, visibility, status) VALUES ($1, 'secret', $2, 'in_progress') RETURNING id`, f.workspaceID, projectaccess.VisibilityPrivate).Scan(&secretProj); err != nil {
			t.Fatal(err)
		}
		c6Scope := f.addAgent(t, "c6-scope", rtClaude, "claude-opus-5-5")

		f.setSettings(t, map[string]any{
			workflowfailover.SettingsKey: map[string]any{
				"enabled": true,
				"routes": map[string]any{
					util.UUIDToString(primary): []workflowfailover.Alternative{
						{AgentID: util.UUIDToString(c1), RuntimeID: util.UUIDToString(rtOpenAI)}, // intentionally mismatched runtime
						{AgentID: util.UUIDToString(c2), RuntimeID: util.UUIDToString(rtOff)},
						{AgentID: util.UUIDToString(c3Author), RuntimeID: util.UUIDToString(rtClaude)},
						{AgentID: util.UUIDToString(c4AuthorLab), RuntimeID: util.UUIDToString(rtClaude)},
						{AgentID: util.UUIDToString(c5UnknownLab), RuntimeID: util.UUIDToString(rtClaude)},
						{AgentID: util.UUIDToString(c6Scope), RuntimeID: util.UUIDToString(rtClaude)},
					},
				},
			},
			"review_independence": map[string]any{
				"attribute": "lab",
				"rule":      reviewindependence.Rule,
				"agent_values": map[string]any{
					"claude/claude-sonnet-5-5": "anthropic",
					"claude/claude-haiku-5-5":  "anthropic",
					"claude/claude-opus-5-5":   "anthropic",
					// claude-fable-5-2[1m] intentionally omitted -> LabUnknown
				},
			},
			"agent_role_scope": map[string]any{
				"agents": map[string]any{
					util.UUIDToString(c6Scope): []string{"execution"}, // excludes code_review
				},
			},
		})

		in := f.baseInput(primary)
		in.Step = "agent_review"
		in.IsReview = true
		in.Reviewer = &FailoverReviewerFilter{
			Values: ReviewValuesFromSettings(mustJSONBytes(t, map[string]any{
				"review_independence": map[string]any{
					"attribute": "lab",
					"rule":      reviewindependence.Rule,
					"agent_values": map[string]any{
						"claude/claude-sonnet-5-5": "anthropic",
						"claude/claude-haiku-5-5":  "anthropic",
						"claude/claude-opus-5-5":   "anthropic",
					},
				},
			})),
			AuthorIDs:    map[string]bool{util.UUIDToString(c3Author): true},
			AuthorValues: []string{"anthropic", "openai"},
			AllowedPool: map[string]bool{
				util.UUIDToString(c1):           true,
				util.UUIDToString(c2):           true,
				util.UUIDToString(c3Author):     true,
				util.UUIDToString(c4AuthorLab):  true,
				util.UUIDToString(c5UnknownLab): true,
				util.UUIDToString(c6Scope):      true,
			},
		}
		dec, err := SelectWorkflowFailover(ctx, q, in)
		if err != nil {
			t.Fatal(err)
		}
		if dec.SelectedAgentID.Valid || dec.Reason != FailoverReasonProviderDiversityNotSatisfiable {
			t.Fatalf("reviewer exhaustion = %+v; want invalid SelectedAgentID + provider_diversity_not_satisfiable", dec)
		}
		want := []FailoverRejectionCode{
			RejectionArchived,
			RejectionRuntimeUnreach,
			RejectionAuthorIdentity,
			RejectionAuthorLab,
			RejectionUnknownIdentity,
			RejectionRoleScope,
		}
		for i, w := range want {
			if dec.Candidates[i].RejectionCode != w {
				t.Errorf("candidate[%d] = %q, want %q", i, dec.Candidates[i].RejectionCode, w)
			}
		}

		// Verify role_scope beats access_denied (private project where neither actor nor owner is member),
		// and private project rejects with access_denied when role_scope passes.
		inPrivate := f.baseInput(primary)
		inPrivate.ProjectID = secretProj
		inPrivate.ActorID = util.UUIDToString(f.otherUserID)
		inPrivate.OriginatorUserID = util.UUIDToString(f.otherUserID)
		inPrivate.AccountableID = f.otherUserID
		inPrivate.Step = "agent_review"
		inPrivate.IsReview = true
		inPrivate.Reviewer = in.Reviewer
		decPriv, err := SelectWorkflowFailover(ctx, q, inPrivate)
		if err != nil {
			t.Fatal(err)
		}
		if decPriv.Candidates[2].RejectionCode != RejectionAccessDenied || decPriv.Candidates[5].RejectionCode != RejectionRoleScope {
			t.Fatalf("private project precedence = c3:%q c6:%q, want access_denied and role_scope", decPriv.Candidates[2].RejectionCode, decPriv.Candidates[5].RejectionCode)
		}
	})
}

func TestWorkflowFailoverSelector_DBErrorPropagatesAndRollsBack(t *testing.T) {
	f := newFailoverFixture(t)
	rtOpenAI := f.addRuntime(t, "rt-openai", "codex")
	primary := f.addAgent(t, "primary", rtOpenAI, "gpt-5.6-sol")

	tx, err := f.pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())

	// Cause a real DB error inside the transaction and cancel/break the query path.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := SelectWorkflowFailover(canceled, db.New(tx), f.baseInput(primary)); err == nil {
		t.Fatal("expected DB error on canceled context, got nil")
	}

	// Aborted transaction must fail closed with DB error, never silently returning baseline.
	_, _ = tx.Exec(context.Background(), `SELECT * FROM nonexistent_table_che11537`)
	if _, err := SelectWorkflowFailover(context.Background(), db.New(tx), f.baseInput(primary)); err == nil {
		t.Fatal("expected DB error on aborted transaction, got nil")
	}
}

func TestWorkflowFailoverSelector_EnforcesWorkspacePauseBudgetGovernorAndCanaryGates(t *testing.T) {
	f := newFailoverFixture(t)
	ctx := context.Background()
	q := db.New(f.pool)

	rtOpenAI := f.addRuntime(t, "rt-openai", "codex")
	rtGoogle := f.addRuntime(t, "rt-google", "antigravity")
	primary := f.addAgent(t, "primary", rtOpenAI, "gpt-5.6-sol")
	alt := f.addAgent(t, "alt", rtGoogle, "gemini-4-hydrogen-high")

	f.setFailover(t, true, map[string][]workflowfailover.Alternative{
		util.UUIDToString(primary): {{AgentID: util.UUIDToString(alt), RuntimeID: util.UUIDToString(rtGoogle)}},
	})
	f.setBreaker(t, "openai", "open", "5 minutes")

	// 1. Workspace scheduling pause rejects alternate with paused.
	if _, err := f.pool.Exec(ctx, `UPDATE workspace SET scheduling_paused_at = now() WHERE id = $1`, f.workspaceID); err != nil {
		t.Fatal(err)
	}
	dec, err := SelectWorkflowFailover(ctx, q, f.baseInput(primary))
	if err != nil {
		t.Fatal(err)
	}
	if dec.Rerouted || len(dec.Candidates) != 1 || dec.Candidates[0].RejectionCode != RejectionPaused {
		t.Fatalf("workspace pause = %+v; want alternate rejected with paused", dec)
	}
	_, _ = f.pool.Exec(ctx, `UPDATE workspace SET scheduling_paused_at = NULL WHERE id = $1`, f.workspaceID)

	// 2. Budget/governor gate: an issue over its weekly run guard still refuses the selected alternate at RunAdmissionRefusal.
	// Insert WeeklyRunGuardMaxRuns*WeeklyRunGuardCeilingFactor tasks for the issue so weeklyGuardAdmits fails even for alt.
	maxRuns := WeeklyRunGuardMaxRuns()
	for i := 0; i < maxRuns*WeeklyRunGuardCeilingFactor; i++ {
		if _, err := f.pool.Exec(ctx, `
			INSERT INTO agent_task_queue (agent_id, runtime_id, issue_id, status, priority, originator_user_id, accountable_user_id)
			VALUES ($1, $2, $3, 'completed', 0, $4, $4)
		`, primary, rtOpenAI, f.issueID, f.ownerID); err != nil {
			t.Fatal(err)
		}
	}
	dec, err = SelectWorkflowFailover(ctx, q, f.baseInput(primary))
	if err != nil {
		t.Fatal(err)
	}
	if !dec.Rerouted || dec.SelectedAgentID != alt {
		t.Fatalf("expected selector to pick alt, got %+v", dec)
	}
	issue, err := q.GetIssue(ctx, f.issueID)
	if err != nil {
		t.Fatal(err)
	}
	if err := RunAdmissionRefusal(ctx, q, issue, dec.SelectedAgentID); !errors.Is(err, ErrWeeklyRunGuard) {
		t.Fatalf("RunAdmissionRefusal(alt) = %v, want ErrWeeklyRunGuard (alternate must not bypass governor)", err)
	}

	// 3. Canary gate serialization: when alternate's breaker is due, selection admits it without reserving,
	// and concurrent claim canary acquisition still admits exactly one canary.
	var issue2ID pgtype.UUID
	if err := f.pool.QueryRow(ctx, `INSERT INTO issue (workspace_id, project_id, number, title, status, creator_type, creator_id) VALUES ($1, $2, 2, 'feat(routing): test issue 2', 'in_progress', 'member', $3) RETURNING id`, f.workspaceID, f.projectID, f.ownerID).Scan(&issue2ID); err != nil {
		t.Fatal(err)
	}
	f.setBreaker(t, "google", "open", "-1 second")
	var t1, t2 pgtype.UUID
	if err := f.pool.QueryRow(ctx, `
		INSERT INTO agent_task_queue (agent_id, runtime_id, issue_id, status, priority, originator_user_id, accountable_user_id)
		VALUES ($1, $2, $3, 'queued', 0, $4, $4) RETURNING id
	`, alt, rtGoogle, f.issueID, f.ownerID).Scan(&t1); err != nil {
		t.Fatal(err)
	}
	if err := f.pool.QueryRow(ctx, `
		INSERT INTO agent_task_queue (agent_id, runtime_id, issue_id, status, priority, originator_user_id, accountable_user_id)
		VALUES ($1, $2, $3, 'queued', 0, $4, $4) RETURNING id
	`, alt, rtGoogle, issue2ID, f.ownerID).Scan(&t2); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, tid := range []pgtype.UUID{t1, t2} {
		wg.Add(1)
		go func(tid pgtype.UUID) {
			defer wg.Done()
			tx, err := f.pool.Begin(ctx)
			if err != nil {
				errs <- err
				return
			}
			defer tx.Rollback(ctx)
			err = acquireProviderBreakerCanary(ctx, db.New(tx), f.workspaceID, "google", tid)
			if err == nil {
				err = tx.Commit(ctx)
			}
			errs <- err
		}(tid)
	}
	wg.Wait()
	close(errs)
	var wins, taken int
	for err := range errs {
		switch {
		case err == nil:
			wins++
		case errors.Is(err, errProviderBreakerCanaryTaken):
			taken++
		default:
			t.Fatalf("unexpected canary error: %v", err)
		}
	}
	if wins != 1 || taken != 1 {
		t.Fatalf("canary race wins=%d taken=%d, want 1/1", wins, taken)
	}
}

func TestWorkflowFailoverSelector_ExternalPREvidenceSnapshotAndFingerprintRevalidation(t *testing.T) {
	f := newFailoverFixture(t)
	ctx := context.Background()
	q := db.New(f.pool)

	rtOpenAI := f.addRuntime(t, "rt-openai", "codex")
	rtGoogle := f.addRuntime(t, "rt-google", "antigravity")
	rtGoogle2 := f.addRuntime(t, "rt-google-2", "antigravity")
	primary := f.addAgent(t, "primary", rtOpenAI, "gpt-5.6-sol")
	alt1 := f.addAgent(t, "alt1", rtGoogle, "gemini-4-hydrogen-high")
	alt2 := f.addAgent(t, "alt2", rtGoogle2, "gemini-4-neon-high")

	f.setSettings(t, map[string]any{
		workflowfailover.SettingsKey: map[string]any{
			"enabled": true,
			"routes": map[string]any{
				util.UUIDToString(primary): []workflowfailover.Alternative{
					{AgentID: util.UUIDToString(alt1), RuntimeID: util.UUIDToString(rtGoogle)},
					{AgentID: util.UUIDToString(alt2), RuntimeID: util.UUIDToString(rtGoogle2)},
				},
			},
		},
		"review_independence": map[string]any{
			"attribute":         "lab",
			"rule":              reviewindependence.Rule,
			"agent_values":      map[string]any{"codex/*": "openai", "antigravity/*": "google"},
			"commit_identities": map[string]any{"openai@example.com": "openai"},
		},
	})
	f.setBreaker(t, "openai", "open", "5 minutes")

	// Link a PR to the issue.
	var prID pgtype.UUID
	if err := f.pool.QueryRow(ctx, `
		INSERT INTO github_pull_request (workspace_id, installation_id, repo_owner, repo_name, pr_number, title, state, html_url, head_sha, pr_created_at, pr_updated_at)
		VALUES ($1, 1, 'cheese-work', 'multica', 991537, 'step 3 pr', 'open', 'https://example.test/pr', 'sha-initial-111', now(), now())
		RETURNING id
	`, f.workspaceID).Scan(&prID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO issue_pull_request (issue_id, pull_request_id) VALUES ($1, $2)`, f.issueID, prID); err != nil {
		t.Fatal(err)
	}

	// Capture external PR evidence OUTSIDE lock.
	fetchCalls := 0
	snap, err := CaptureExternalPREvidence(ctx, q, f.workspaceID, f.issueID, func(context.Context, int64, string, string, int32) ([]reviewindependence.PRCommit, error) {
		fetchCalls++
		return []reviewindependence.PRCommit{{SHA: "sha-initial-111", AuthorEmail: "openai@example.com"}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if fetchCalls != 1 {
		t.Fatalf("fetchCalls = %d, want 1", fetchCalls)
	}

	in := f.baseInput(primary)
	in.Step = "agent_review"
	in.IsReview = true
	in.Reviewer = &FailoverReviewerFilter{
		Values: ReviewValuesFromSettings(mustJSONBytes(t, map[string]any{
			"review_independence": map[string]any{
				"attribute":         "lab",
				"rule":              reviewindependence.Rule,
				"agent_values":      map[string]any{"codex/*": "openai", "antigravity/*": "google"},
				"commit_identities": map[string]any{"openai@example.com": "openai"},
			},
		})),
		AuthorIDs:    map[string]bool{util.UUIDToString(primary): true},
		AuthorValues: []string{"openai"},
		AllowedPool: map[string]bool{
			util.UUIDToString(alt1): true,
			util.UUIDToString(alt2): true,
		},
	}
	in.ExternalEvidence = snap
	preDec, err := SelectWorkflowFailover(ctx, q, in)
	if err != nil {
		t.Fatal(err)
	}
	if !preDec.Rerouted || preDec.SelectedAgentID != alt1 {
		t.Fatalf("pre-lock selection = %+v; want alt1", preDec)
	}

	// 1. Unchanged under catalog -> project -> issue locks succeeds without network calls.
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	lockedDec, err := RevalidateWorkflowFailoverLocked(ctx, db.New(tx), in, preDec)
	_ = tx.Rollback(ctx)
	if err != nil || lockedDec.SelectedAgentID != alt1 {
		t.Fatalf("locked revalidation = %+v, err=%v; want alt1", lockedDec, err)
	}

	// 2. Missing external evidence when review_independence is configured and PR is linked -> refused.
	missingIn := in
	missingIn.ExternalEvidence = nil
	tx, _ = f.pool.Begin(ctx)
	_, err = RevalidateWorkflowFailoverLocked(ctx, db.New(tx), missingIn, preDec)
	_ = tx.Rollback(ctx)
	if !errors.Is(err, ErrExternalEvidenceMissing) {
		t.Fatalf("missing snapshot err = %v, want ErrExternalEvidenceMissing", err)
	}

	// 3. Stale PR head_sha under lock -> refused.
	if _, err := f.pool.Exec(ctx, `UPDATE github_pull_request SET head_sha = 'sha-pushed-222' WHERE id = $1`, prID); err != nil {
		t.Fatal(err)
	}
	tx, _ = f.pool.Begin(ctx)
	_, err = RevalidateWorkflowFailoverLocked(ctx, db.New(tx), in, preDec)
	_ = tx.Rollback(ctx)
	if !errors.Is(err, ErrExternalEvidenceChanged) {
		t.Fatalf("changed PR head err = %v, want ErrExternalEvidenceChanged", err)
	}
	_, _ = f.pool.Exec(ctx, `UPDATE github_pull_request SET head_sha = 'sha-initial-111' WHERE id = $1`, prID)

	// 4. Stale config fingerprint (preserve review_independence) -> refused.
	f.setSettings(t, map[string]any{
		workflowfailover.SettingsKey: map[string]any{
			"enabled": true,
			"routes": map[string]any{
				util.UUIDToString(primary): []workflowfailover.Alternative{
					{AgentID: util.UUIDToString(alt2), RuntimeID: util.UUIDToString(rtGoogle2)},
				},
			},
		},
		"review_independence": map[string]any{
			"attribute":         "lab",
			"rule":              reviewindependence.Rule,
			"agent_values":      map[string]any{"codex/*": "openai", "antigravity/*": "google"},
			"commit_identities": map[string]any{"openai@example.com": "openai"},
		},
	})
	tx, _ = f.pool.Begin(ctx)
	_, err = RevalidateWorkflowFailoverLocked(ctx, db.New(tx), in, preDec)
	_ = tx.Rollback(ctx)
	if !errors.Is(err, ErrFailoverFingerprintStale) {
		t.Fatalf("stale config err = %v, want ErrFailoverFingerprintStale", err)
	}

	// Restore config & verify stale runtime fingerprint -> refused.
	f.setSettings(t, map[string]any{
		workflowfailover.SettingsKey: map[string]any{
			"enabled": true,
			"routes": map[string]any{
				util.UUIDToString(primary): []workflowfailover.Alternative{
					{AgentID: util.UUIDToString(alt1), RuntimeID: util.UUIDToString(rtGoogle)},
					{AgentID: util.UUIDToString(alt2), RuntimeID: util.UUIDToString(rtGoogle2)},
				},
			},
		},
		"review_independence": map[string]any{
			"attribute":         "lab",
			"rule":              reviewindependence.Rule,
			"agent_values":      map[string]any{"codex/*": "openai", "antigravity/*": "google"},
			"commit_identities": map[string]any{"openai@example.com": "openai"},
		},
	})
	if _, err := f.pool.Exec(ctx, `UPDATE agent SET runtime_id = $2 WHERE id = $1`, alt1, rtGoogle2); err != nil {
		t.Fatal(err)
	}
	tx, _ = f.pool.Begin(ctx)
	_, err = RevalidateWorkflowFailoverLocked(ctx, db.New(tx), in, preDec)
	_ = tx.Rollback(ctx)
	if !errors.Is(err, ErrFailoverFingerprintStale) {
		t.Fatalf("stale runtime err = %v, want ErrFailoverFingerprintStale", err)
	}
	_, _ = f.pool.Exec(ctx, `UPDATE agent SET runtime_id = $2 WHERE id = $1`, alt1, rtGoogle)

	// 5. Stale health fingerprint (primary breaker closed concurrently) -> refused.
	f.setBreaker(t, "openai", "closed", "-1 minute")
	tx, _ = f.pool.Begin(ctx)
	_, err = RevalidateWorkflowFailoverLocked(ctx, db.New(tx), in, preDec)
	_ = tx.Rollback(ctx)
	if !errors.Is(err, ErrFailoverFingerprintStale) {
		t.Fatalf("stale health err = %v, want ErrFailoverFingerprintStale", err)
	}
}

func TestWorkflowFailoverSelector_MemberMayInvokeAgentPreservesMissingMemberBaseline(t *testing.T) {
	f := newFailoverFixture(t)
	ctx := context.Background()
	q := db.New(f.pool)

	rtGoogle := f.addRuntime(t, "rt-google", "antigravity")
	ownedAgent := f.addAgent(t, "owned-removed-member", rtGoogle, "gemini-4-hydrogen-high")
	if _, err := f.pool.Exec(ctx, `UPDATE agent SET permission_mode = 'private' WHERE id = $1`, ownedAgent); err != nil {
		t.Fatal(err)
	}
	memberTargetAgent := f.addAgent(t, "member-target-removed", rtGoogle, "gemini-4-neon-high")
	if _, err := f.pool.Exec(ctx, `DELETE FROM agent_invocation_target WHERE agent_id = $1`, memberTargetAgent); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO agent_invocation_target (agent_id, target_type, target_id) VALUES ($1, 'member', $2)`, memberTargetAgent, f.otherUserID); err != nil {
		t.Fatal(err)
	}
	// Remove both members from the workspace so GetMemberByUserAndWorkspace returns pgx.ErrNoRows.
	if _, err := f.pool.Exec(ctx, `DELETE FROM member WHERE workspace_id = $1 AND user_id IN ($2, $3)`, f.workspaceID, f.ownerID, f.otherUserID); err != nil {
		t.Fatal(err)
	}

	ownedRow, err := q.GetAgent(ctx, ownedAgent)
	if err != nil {
		t.Fatal(err)
	}
	allowed, err := memberMayInvokeAgent(ctx, q, ownedRow, f.ownerID, f.workspaceID)
	if err != nil || !allowed {
		t.Fatalf("memberMayInvokeAgent(owner missing member row) = (%v, %v), want (true, nil)", allowed, err)
	}

	targetRow, err := q.GetAgent(ctx, memberTargetAgent)
	if err != nil {
		t.Fatal(err)
	}
	allowed, err = memberMayInvokeAgent(ctx, q, targetRow, f.otherUserID, f.workspaceID)
	if err != nil || !allowed {
		t.Fatalf("memberMayInvokeAgent(member target missing member row) = (%v, %v), want (true, nil)", allowed, err)
	}

	// Selector path (CanActorInvokeAgent) keeps strict non-member rejection.
	selectorAllowed, err := CanActorInvokeAgent(ctx, q, ownedRow, "member", util.UUIDToString(f.ownerID), "", util.UUIDToString(f.workspaceID))
	if err != nil || selectorAllowed {
		t.Fatalf("CanActorInvokeAgent(missing member row) = (%v, %v), want (false, nil)", selectorAllowed, err)
	}
}

func TestWorkflowFailoverSelector_BaselineReviewPreservedOnMissingPREvidenceWhenDisabledUnmatchedOrHealthy(t *testing.T) {
	f := newFailoverFixture(t)
	ctx := context.Background()
	q := db.New(f.pool)

	rtOpenAI := f.addRuntime(t, "rt-openai", "codex")
	rtGoogle := f.addRuntime(t, "rt-google", "antigravity")
	primary := f.addAgent(t, "primary", rtOpenAI, "gpt-5.6-sol")
	alt := f.addAgent(t, "alt", rtGoogle, "gemini-4-hydrogen-high")
	unmatched := f.addAgent(t, "unmatched", rtOpenAI, "gpt-5.6-terra")

	// Link an open PR and configure review_independence so ValidateExternalPREvidenceLocked fails when called.
	var prID pgtype.UUID
	if err := f.pool.QueryRow(ctx, `
		INSERT INTO github_pull_request (workspace_id, installation_id, repo_owner, repo_name, pr_number, title, state, html_url, head_sha, pr_created_at, pr_updated_at)
		VALUES ($1, 1, 'cheese-work', 'multica', 991539, 'b2 baseline pr', 'open', 'https://example.test/pr', 'sha-b2-1', now(), now())
		RETURNING id
	`, f.workspaceID).Scan(&prID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO issue_pull_request (issue_id, pull_request_id) VALUES ($1, $2)`, f.issueID, prID); err != nil {
		t.Fatal(err)
	}

	baseReviewIn := func(agentID pgtype.UUID, snap *ExternalPREvidenceSnapshot) FailoverSelectInput {
		in := f.baseInput(agentID)
		in.Step = "agent_review"
		in.IsReview = true
		in.ExternalEvidence = snap
		in.Reviewer = &FailoverReviewerFilter{
			Values: ReviewValuesFromSettings(mustJSONBytes(t, map[string]any{
				"review_independence": map[string]any{
					"attribute":    "lab",
					"rule":         reviewindependence.Rule,
					"agent_values": map[string]any{"codex/*": "openai", "antigravity/*": "google"},
				},
			})),
			AuthorIDs:    map[string]bool{util.UUIDToString(agentID): true},
			AuthorValues: []string{"openai"},
			AllowedPool:  map[string]bool{util.UUIDToString(alt): true},
		}
		return in
	}

	routes := map[string][]workflowfailover.Alternative{
		util.UUIDToString(primary): {{AgentID: util.UUIDToString(alt), RuntimeID: util.UUIDToString(rtGoogle)}},
	}
	setCfg := func(enabled bool) {
		f.setSettings(t, map[string]any{
			workflowfailover.SettingsKey: map[string]any{
				"enabled": enabled,
				"routes":  routes,
			},
			"review_independence": map[string]any{
				"attribute":    "lab",
				"rule":         reviewindependence.Rule,
				"agent_values": map[string]any{"codex/*": "openai", "antigravity/*": "google"},
			},
		})
	}

	// Capture failed fetch after review_independence is set so CommitsAvailable=false is exercised.
	setCfg(false)
	failedFetchSnap, err := CaptureExternalPREvidence(ctx, q, f.workspaceID, f.issueID, func(context.Context, int64, string, string, int32) ([]reviewindependence.PRCommit, error) {
		return nil, errors.New("github outage")
	})
	if err != nil {
		t.Fatal(err)
	}
	if failedFetchSnap.CommitsAvailable {
		t.Fatal("expected CommitsAvailable=false on failed fetch")
	}

	for _, tc := range []struct {
		name string
		snap *ExternalPREvidenceSnapshot
	}{
		{"nil_snapshot", nil},
		{"failed_fetch_snapshot", failedFetchSnap},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// 1. Disabled config even with open breaker -> baseline preserved, no error.
			f.setBreaker(t, "openai", "open", "5 minutes")
			setCfg(false)
			dec, err := SelectWorkflowFailover(ctx, q, baseReviewIn(primary, tc.snap))
			if err != nil || dec.Rerouted || dec.SelectedAgentID != primary {
				t.Fatalf("disabled review failover = (%+v, %v), want baseline without error", dec, err)
			}

			// 2. Enabled config, unmatched primary -> baseline preserved, no error.
			setCfg(true)
			dec, err = SelectWorkflowFailover(ctx, q, baseReviewIn(unmatched, tc.snap))
			if err != nil || dec.Rerouted || dec.SelectedAgentID != unmatched {
				t.Fatalf("unmatched review failover = (%+v, %v), want baseline without error", dec, err)
			}

			// 3. Enabled config, healthy primary -> baseline preserved, no error.
			f.setBreaker(t, "openai", "closed", "-1 minute")
			dec, err = SelectWorkflowFailover(ctx, q, baseReviewIn(primary, tc.snap))
			if err != nil || dec.Rerouted || dec.SelectedAgentID != primary {
				t.Fatalf("healthy review failover = (%+v, %v), want baseline without error", dec, err)
			}
		})
	}

	// 4. Held primary with enabled route and missing/failed external PR evidence MUST fail closed.
	f.setBreaker(t, "openai", "open", "5 minutes")
	setCfg(true)
	if _, err := SelectWorkflowFailover(ctx, q, baseReviewIn(primary, nil)); !errors.Is(err, ErrExternalEvidenceMissing) {
		t.Fatalf("held review with nil snapshot = %v, want ErrExternalEvidenceMissing", err)
	}
	if _, err := SelectWorkflowFailover(ctx, q, baseReviewIn(primary, failedFetchSnap)); !errors.Is(err, ErrExternalEvidenceMissing) {
		t.Fatalf("held review with failed fetch = %v, want ErrExternalEvidenceMissing", err)
	}
}

func TestWorkflowFailoverSelector_ReviewFailsClosedWithoutReviewerFilterOrPool(t *testing.T) {
	f := newFailoverFixture(t)
	ctx := context.Background()
	q := db.New(f.pool)

	rtOpenAI := f.addRuntime(t, "rt-openai", "codex")
	rtGoogle := f.addRuntime(t, "rt-google", "antigravity")
	primary := f.addAgent(t, "primary", rtOpenAI, "gpt-5.6-sol")
	alt := f.addAgent(t, "alt", rtGoogle, "gemini-4-hydrogen-high")

	f.setFailover(t, true, map[string][]workflowfailover.Alternative{
		util.UUIDToString(primary): {{AgentID: util.UUIDToString(alt), RuntimeID: util.UUIDToString(rtGoogle)}},
	})
	f.setBreaker(t, "openai", "open", "5 minutes")

	// 1. IsReview=true with nil Reviewer fails closed.
	inNil := f.baseInput(primary)
	inNil.Step = "agent_review"
	inNil.IsReview = true
	dec, err := SelectWorkflowFailover(ctx, q, inNil)
	if err != nil {
		t.Fatal(err)
	}
	if dec.SelectedAgentID.Valid || dec.Rerouted || dec.Reason != FailoverReasonProviderDiversityNotSatisfiable || len(dec.Candidates) != 1 || dec.Candidates[0].RejectionCode != RejectionRoleScope {
		t.Fatalf("IsReview with nil Reviewer = %+v; want fail-closed role_scope exhaustion", dec)
	}

	// 2. IsReview=true with non-nil Reviewer but nil AllowedPool fails closed.
	inNilPool := inNil
	inNilPool.Reviewer = &FailoverReviewerFilter{
		AuthorIDs:    map[string]bool{util.UUIDToString(primary): true},
		AuthorValues: []string{"openai"},
	}
	dec, err = SelectWorkflowFailover(ctx, q, inNilPool)
	if err != nil {
		t.Fatal(err)
	}
	if dec.SelectedAgentID.Valid || dec.Rerouted || dec.Reason != FailoverReasonProviderDiversityNotSatisfiable || len(dec.Candidates) != 1 || dec.Candidates[0].RejectionCode != RejectionRoleScope {
		t.Fatalf("IsReview with nil AllowedPool = %+v; want fail-closed role_scope exhaustion", dec)
	}
}

// CHE-12422: a failover candidate is judged by its own route key. A tripped
// route holds only the alternative on that route; a sibling route of the same
// provider stays admissible.
func TestWorkflowFailoverSelector_RouteScopedBreaker(t *testing.T) {
	f := newFailoverFixture(t)
	ctx := context.Background()
	q := db.New(f.pool)

	rtOpenAI := f.addRuntime(t, "rt-openai", "codex")
	rtClaude := f.addRuntime(t, "rt-claude", "claude")
	primary := f.addAgent(t, "primary-openai", rtOpenAI, "gpt-5.6-sol")
	routeA := f.addAgent(t, "alt-route-a", rtClaude, "claude-sonnet-5-5")
	routeB := f.addAgent(t, "alt-route-b", rtClaude, "claude-sonnet-5-5")
	for id, route := range map[pgtype.UUID]string{routeA: "group-7", routeB: "group-9"} {
		if _, err := f.pool.Exec(ctx, `UPDATE agent SET runtime_config = jsonb_build_object('provider_route', $2::text) WHERE id = $1`, id, route); err != nil {
			t.Fatal(err)
		}
	}
	f.setFailover(t, true, map[string][]workflowfailover.Alternative{
		util.UUIDToString(primary): {
			{AgentID: util.UUIDToString(routeA), RuntimeID: util.UUIDToString(rtClaude)},
			{AgentID: util.UUIDToString(routeB), RuntimeID: util.UUIDToString(rtClaude)},
		},
	})
	f.setBreaker(t, "openai", "open", "5 minutes")
	f.setBreaker(t, "anthropic@group-7", "open", "5 minutes")

	dec, err := SelectWorkflowFailover(ctx, q, f.baseInput(primary))
	if err != nil {
		t.Fatal(err)
	}
	if !dec.Rerouted || dec.SelectedAgentID != routeB {
		t.Fatalf("selection = %+v; want route B agent %s", dec, util.UUIDToString(routeB))
	}
	if len(dec.Candidates) != 2 || dec.Candidates[0].RejectionCode != RejectionBreakerHold || !dec.Candidates[1].Admitted {
		t.Fatalf("candidates = %+v; want [route A breaker_hold, route B admitted]", dec.Candidates)
	}
}

// CHE-12422: the primary is judged by its own route key too. Only its own
// route being open reroutes it; an open bare provider row must not divert a
// healthy scoped primary.
func TestWorkflowFailoverSelector_RouteScopedPrimary(t *testing.T) {
	ctx := context.Background()

	setup := func(t *testing.T) (*failoverFixture, pgtype.UUID, pgtype.UUID) {
		f := newFailoverFixture(t)
		rtClaude := f.addRuntime(t, "rt-claude", "claude")
		rtOpenAI := f.addRuntime(t, "rt-openai", "codex")
		primary := f.addAgent(t, "primary-claude-g7", rtClaude, "claude-sonnet-5-5")
		alt := f.addAgent(t, "alt-openai", rtOpenAI, "gpt-5.6-sol")
		if _, err := f.pool.Exec(ctx, `UPDATE agent SET runtime_config = jsonb_build_object('provider_route', 'group-7') WHERE id = $1`, primary); err != nil {
			t.Fatal(err)
		}
		f.setFailover(t, true, map[string][]workflowfailover.Alternative{
			util.UUIDToString(primary): {{AgentID: util.UUIDToString(alt), RuntimeID: util.UUIDToString(rtOpenAI)}},
		})
		return f, primary, alt
	}

	t.Run("open primary route reroutes to a healthy alternate", func(t *testing.T) {
		f, primary, alt := setup(t)
		f.setBreaker(t, "anthropic@group-7", "open", "5 minutes")
		dec, err := SelectWorkflowFailover(ctx, db.New(f.pool), f.baseInput(primary))
		if err != nil {
			t.Fatal(err)
		}
		if !dec.Rerouted || dec.SelectedAgentID != alt {
			t.Fatalf("selection = %+v; want reroute to alternate %s", dec, util.UUIDToString(alt))
		}
	})

	t.Run("open bare provider leaves a healthy scoped primary selected", func(t *testing.T) {
		f, primary, _ := setup(t)
		f.setBreaker(t, "anthropic", "open", "5 minutes")
		dec, err := SelectWorkflowFailover(ctx, db.New(f.pool), f.baseInput(primary))
		if err != nil {
			t.Fatal(err)
		}
		if dec.Rerouted || dec.FailoverTriggered || dec.PrimaryAdmit != "normal" {
			t.Fatalf("selection = %+v; want primary kept, admit normal", dec)
		}
	})
}
