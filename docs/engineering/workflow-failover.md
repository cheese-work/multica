# Workflow failover runbook

Operator guide for the `workflow_failover` workspace setting (CHE-11523). It covers what the setting does, how to change it, how to read a decision back, how a blocked review recovers, and one local cutover with its rollback and stop conditions.

The setting is **disabled by default**. With it missing, `null`, `enabled: false`, malformed, or without a route for the agent in question, workflow assignment behaves as it did before.

## What it does

When a workflow hands work to an agent automatically, and the provider circuit breaker for that agent's model is **held**, workflow failover can pick a configured healthy alternate instead. The choice is a database check at handoff time. It makes no provider call, starts no model run, and has no retry loop.

A breaker is held when its state is `open` or `half_open` before the probe is due, or `draining`. A probe-due `open` or `half_open` breaker is not held; the claim-time canary still decides execution, as before. The claim-time breaker gate is unchanged and still applies to every task, including one created by failover.

In scope (automatic handoffs only, on issue create and on update):

- the author step, including a sticky author
- a routing agent chosen by capability routing or by the background routing agent
- a static agent handler
- `agent_review`

Out of scope, never rerouted: an explicit assignment by a person or agent, a human handler, a squad, a step that must be signed by the same agent as a recorded PASS, a task that already runs, and outage sweeps. No new UI.

## Canonical origin versus runtime transport

Provider identity comes from the **model origin**, not the runtime that carries it. One canonical resolver serves breaker trip, provider holds, admission, failover and the review-independence lab. A Claude model served through a multi-vendor harness is Anthropic. A Gemini model is Google. Runtime transport is stored next to the provider and is never taken as the reviewer's lab.

A model the resolver does not recognise has an **unknown identity**. Unknown means "cannot evaluate", never "healthy" and never "independent":

- as an alternate it is rejected with `unknown_identity`
- as a reviewer it cannot prove independence
- as a primary it never trips, and is never routed by, a breaker

Check an agent's model before putting it in a route. A model alias that the resolver cannot map leaves its agent outside every breaker and every route until the catalog learns it.

## Route scope

`workflow_failover` holds, per original agent, one ordered list of alternates:

```json
{
  "enabled": false,
  "routes": {
    "<original-agent-id>": [
      { "agent_id": "<alternate-agent-id>", "runtime_id": "<alternate-runtime-id>" }
    ]
  }
}
```

- Order is preference. The first eligible alternate wins. Core code ranks no lab, workspace or host; if you prefer one provider, list it first.
- A healthy original keeps the work. Listing an alternate never moves healthy work.
- A route is finite: at most 16 alternates per original, at most 128 originals. An alternate's own route is never followed.
- Every alternate pins a `runtime_id`. The agent must still be bound to that runtime when the route is used; a changed binding is refused with `runtime_mismatch`. The pin is how a route stays on the intended host class. Build lists and client-build lists are separate routes; a deploy host is never a build fallback.
- Unknown keys, duplicate alternates, a route to itself, an empty list, an agent outside the workspace and a runtime the agent is not bound to are rejected when the setting is proposed and again when it is approved.
- A malformed stored value disables the selector and produces an operator diagnostic. It never falls back to permissive defaults.

### Alternate eligibility

For each alternate, in order, the selector requires: same workspace; not archived; the pinned runtime; runtime online with a fresh heartbeat; no provider hold; agent and workspace scheduling not paused; a known provider whose breaker admits; the work's role scope and project or run access. Busy concurrency slots are not an outage. A workspace pause or budget ceiling is not capacity an alternate can bypass.

Rejection codes stored in the evidence: `breaker_hold`, `provider_hold`, `paused`, `runtime_unreachable`, `runtime_mismatch`, `archived`, `role_scope`, `access_denied`, `unknown_identity`, `author_identity`, `author_lab`. A database error is an error and rolls the handoff back; it is never recorded as "healthy".

### Review steps

For `agent_review` the same route applies, with extra rules:

- The candidate universe is the original independent reviewer plus its one route, intersected with the configured reviewer lists. A route cannot create reviewer authority, and a healthy independent reviewer that is not in the route is deliberately not used.
- The author's agent IDs and every author lab stay excluded, including run-only author evidence. A held lab is unavailable, not an author.
- Linked-PR author evidence is captured before the write transaction. The write checks its head binding under lock and refuses the handoff if the evidence is missing or changed.

## Two different exhaustion outcomes

| Step | No eligible alternate | Result | Task created |
| --- | --- | --- | --- |
| Work (author, routing agent, static agent) | every alternate rejected | Work stays with the held primary and waits at the claim hold. Decision reason `no_healthy_fallback`. | Same as baseline |
| `agent_review` | every independent candidate in scope is held by its breaker | Issue moves to `blocked`. Reason is exactly `review-gate: provider diversity not satisfiable: reviewer pool exhausted by breaker`; code `reviewer_pool_exhausted_by_breaker`; decision reason `provider_diversity_not_satisfiable`. | None. A same-lab reviewer is never dispatched. |

The typed blocked outcome applies when an author or a person moves an issue into `agent_review` and the reviewer stays automatic. It needs a `blocked` step in the workflow; without one the move is refused and the issue keeps its previous state. A blocked step with no handler is a valid parked terminal. A configured blocked handler stays accountable but starts no run.

Repeating the same move from `blocked` with nothing changed is idempotent: no second activity, decision or run. A changed health or config snapshot records a new decision and keeps the old one.

Other refusals keep their existing behaviour: a missing route or pool, unknown-only identities, and author-only exclusion do not use this code.

## Changing the setting

`workflow_failover` is a governed key. It changes only through a `workspace.settings.patch` decision that a person approves with a passkey. A direct machine write cannot enable it, and a generic workspace settings save keeps the stored value.

1. Write the route value to a file and preview both digests. Nothing is written:

   ```bash
   multica config propose workspace.settings --set 'workflow_failover:=<json>' --dry-run
   ```

2. Write the action file, write an ask file, then file the decision card. The card needs `--issue` (the issue the change is for), `--class` and `--ask-file`; `--action-file` carries the privileged change a person approves. The settings change is reversible (see "Disable or clear it" below), so use class `reversible`.

   ```bash
   multica config propose workspace.settings --set 'workflow_failover:=<json>' --out ./action.json
   multica decision request --issue <issue> --class reversible --ask-file ./ask.json --action-file ./action.json
   ```

   `ask.json` is the question the person reads. A minimal one:

   ```json
   {
     "context_eli10": "Failover sends automatic workflow work to a backup agent while a provider is paused.",
     "agent_did": "Wrote the route list and checked every agent and runtime against the live workspace.",
     "decision": "Turn workflow failover on with the attached routes?",
     "stakes_if_wrong": "Work could go to an agent that should not take it; clearing the setting undoes this for new handoffs.",
     "options": [
       {
         "label": "Enable",
         "what_happens": "Failover is on for the listed agents.",
         "pros": ["Held work moves to a healthy agent"],
         "cons": ["Alternates run work they would not get today"],
         "cost_or_time": "One approval; clearing it later takes one more.",
         "after_choice": "record_only"
       },
       {
         "label": "Keep disabled",
         "what_happens": "Nothing changes.",
         "pros": ["No new routing risk"],
         "cons": ["Held work keeps waiting for the breaker"],
         "cost_or_time": "None.",
         "after_choice": "record_only"
       }
     ],
     "recommendation": "Enable, after the local cutover passed.",
     "recommended_option": "Enable",
     "default_if_no_reply": "No action until you pick.",
     "source_issue_id": "<issue-uuid>",
     "source_comment_id": "<comment-uuid>",
     "state_claims": [
       {
         "claim": "workflow_failover is not set today",
         "readback_command": "multica workspace get --output json",
         "observed_at": "2026-01-01T00:00:00+00:00"
       }
     ]
   }
   ```

   Replace `<issue-uuid>` with the UUID of the issue you pass to `--issue`, and `<comment-uuid>` with the UUID of an existing comment on that issue. Both must be UUIDs, not identifiers such as CHE-123. Set `observed_at` to the time you ran the readback; the server refuses a value older than 2 hours. Run `multica decision request --help` for every ask field and the lint rules.

3. A person approves the card. The card is compare-and-swap: it carries the digest of the setting as read, and approval is refused if the stored value changed in between. Agent and runtime IDs are checked again at approval.
4. Read the stored value back: `multica workspace get --output json` and inspect `settings.workflow_failover`.

Disable or clear it through the same path with `--set 'workflow_failover:=null'` (removes the key) or by proposing a value with `"enabled": false`. This restores baseline selection for future handoffs. It does not cancel, reassign or erase tasks or author evidence that already exist.

## Reading a decision back

Every recorded outcome has the same decision ID in three places.

| Where | Read it with | Holds |
| --- | --- | --- |
| Issue activity `workflow_failover` | `multica issue timeline <issue> --action workflow_failover --output json` | `dispatch_decision_id`, `handoff_revision`, step, reason, breaker state, original and selected agent, runtime and provider, config digest, candidates with rejection codes; `deduplicated` and `existing_task_id` when a pending run kept its own attribution; `refusal_code` and `candidate_scope` for the blocked review |
| Issue activity `workflow_role` | same command with `--action workflow_role` | `dispatch_decision_id` when the role entry came from a failover decision |
| Table `workflow_dispatch_decision` | SQL (below) | one row per issue and handoff revision; agent IDs kept as evidence after an agent is archived |
| Task context | SQL (below) | `agent_task_queue.context -> 'workflow_failover'` with `version`, `dispatch_decision_id`, original and selected agent and provider, `breaker_state`, `failover_reason`, `step` |

A decision records what the handoff selected, not that a task later ran. An assignment made with no-start stores the decision and the activity and creates no task. The task context is not part of the task API response; read it with SQL.

Bounded, workspace-scoped readback:

```sql
SELECT id, issue_id, handoff_revision, step, reason, breaker_state,
       original_provider, selected_provider, selected_agent_id, observed_at
FROM workflow_dispatch_decision
WHERE workspace_id = :workspace_id
  AND observed_at >= now() - interval '1 day'
ORDER BY observed_at DESC
LIMIT 100;

SELECT id, agent_id, status, context -> 'workflow_failover' AS failover
FROM agent_task_queue
WHERE issue_id = :issue_id
  AND context ? 'workflow_failover'
ORDER BY created_at DESC;
```

## Recovery of a blocked review

There is no automatic recovery. Closing a breaker alone creates no task and does not move the issue.

- **Owner:** the operator or issue coordinator. The blocked handler is accountable context, not a scheduled recovery run.
- **Supported event:** the owner observes that the breaker has closed, then deliberately moves the issue to `agent_review` again with no assignee override. The full candidate and independence checks run again and a fresh reviewer task is created only if an independent reviewer is eligible.
- **No closure proof, or no retry:** the issue stays `blocked`. No timeout, missing proof or same-lab signer releases it.

Observe closure with `multica runtime breaker list`. A person with owner or admin rights closes a breaker by hand with `multica runtime breaker reset <provider>`; that writes the audit entry and changes nothing on the issue. Automatic recovery after a breaker closes is a separate piece of work (CHE-11533).

## One local cutover

Run it once, on an isolated instance with its own database. Never change the breaker of a shared or production workspace to produce a test.

1. **Pin.** Record the build SHA, migration version and the digest of the setting.
2. **Baseline.** With the setting absent: `multica runtime breaker list` shows every provider `closed`; a test issue entering each step type lands on its baseline assignee; `multica issue timeline <issue> --action workflow_failover` is empty. Save the output.
3. **Enable.** Propose and approve the route value as above. Read it back.
4. **Hold a provider.** Trip the breaker the way production does, through the failed-run path, and confirm `multica runtime breaker list` reports `open` with a future probe time.
5. **Handoff.** Drive the author, routing, static and `agent_review` steps. For each, read the activity, the `workflow_dispatch_decision` row and the task context, and check the three carry one decision ID. Check a no-start assignment makes a decision and no task.
6. **Exhaust a review.** Hold both independent providers. The review issue must end `blocked` with the exact reason and no task.
7. **Reset.** `multica runtime breaker reset <provider>`, then read the breaker back as `closed`. Confirm the blocked issue is still `blocked` with no task.
8. **Retry.** Move the issue to `agent_review` again. Confirm exactly one new independent reviewer task and the old decision still present.
9. **Roll back.** Propose `workflow_failover:=null`. Confirm a fresh handoff selects the primary again.
10. **Clean up.** Stop only the instance you started and delete only the fixtures you created.

## Failure stop conditions

Stop, disable the setting, and diagnose before going on if any of these happens:

- a reviewer task exists for an author's lab, an author agent, or a held provider
- an alternate task has no decision ID in its context, or the activity, decision row and task disagree
- an assignment lands on a runtime other than the pinned one, or on a host class the route was not written for
- a task runs while its workspace or agent is paused, or past a budget ceiling
- two decisions or two tasks exist for one handoff revision with nothing changed
- a blocked review starts a run, or leaves `blocked` without a deliberate `agent_review` move
- selection takes more than 100 ms at 16 candidates on the local instance

Disabling stops future failover only. Existing tasks and author evidence stay.

## Rollback

- Setting: `workflow_failover:=null` through the governed path above.
- Binary: use the normal deploy rollback to the previous known artifact. The `workflow_dispatch_decision` table is additive and old binaries ignore it. There is no down migration that drops decision history.
