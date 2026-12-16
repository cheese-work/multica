-- CHE-11539 (CHE-11523 step 5): durable record of one workflow failover
-- decision per committed handoff revision. The decision commits with the
-- issue assignment, so a process interruption between commit and enqueue never
-- needs request-local context to explain why an agent was chosen.
--
-- The row records the result of the selection for the handoff, not an assertion
-- that a task later ran. Candidate evidence holds only agent/runtime IDs,
-- canonical providers and normalized rejection codes (plus refusal_code and
-- candidate_scope for the typed reviewer-exhaustion outcome): never prompts,
-- credentials or raw errors.
--
-- Relationships are application-owned by repository policy: no foreign keys, no
-- cascades. Agent IDs are kept as evidence after an agent is archived or
-- deleted. selected_* are NULL when the review is parked in blocked.
-- The workspace index is built in the next migration (CONCURRENTLY).
CREATE TABLE workflow_dispatch_decision (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id UUID NOT NULL,
    issue_id UUID NOT NULL,
    handoff_revision BIGINT NOT NULL,
    original_agent_id UUID NOT NULL,
    selected_agent_id UUID,
    selected_runtime_id UUID,
    original_provider TEXT NOT NULL DEFAULT '',
    selected_provider TEXT,
    step TEXT NOT NULL,
    reason TEXT NOT NULL CHECK (reason IN ('provider_breaker_hold', 'no_healthy_fallback', 'provider_diversity_not_satisfiable')),
    breaker_state TEXT NOT NULL DEFAULT '',
    observed_at TIMESTAMPTZ NOT NULL,
    config_digest TEXT NOT NULL DEFAULT '',
    candidate_evidence JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT workflow_dispatch_decision_issue_revision_key UNIQUE (issue_id, handoff_revision)
);
