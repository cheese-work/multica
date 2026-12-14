-- name: CancelQueuedPriorAssigneeTasks :many
-- Cancels the still-queued, assignment-level runs a previous assignee agent
-- holds on an issue that was reassigned to someone else (CHE-12369). Only
-- queued rows go: a dispatched or running writer is work in flight, and a run
-- that carries a wakeup or a human's comment (other than the status handoff
-- that queued it) is somebody's explicit ask, not a stale slot.
--
-- The issue is checked as it stands NOW, FOR SHARE: when the issue has been
-- handed back to this agent in the meantime, its run is the new owner's and
-- stays. Returns the cancelled rows so the caller can settle and broadcast them.
WITH current_issue AS (
    SELECT i.assignee_type, i.assignee_id FROM issue i
    WHERE i.id = sqlc.arg('issue_id')::uuid
    FOR SHARE OF i
)
UPDATE agent_task_queue
SET status = 'cancelled', completed_at = now(), prepare_lease_expires_at = NULL,
    cancelled_by_type = 'system', cancelled_by_id = NULL, cancelled_by_name = NULL
WHERE agent_task_queue.issue_id = sqlc.arg('issue_id')::uuid
  AND agent_task_queue.agent_id = sqlc.arg('agent_id')::uuid
  AND agent_task_queue.status = 'queued'
  AND agent_task_queue.context->>'wakeup_id' IS NULL
  AND (agent_task_queue.trigger_comment_id IS NULL OR agent_task_queue.trigger_kind = 'status_handoff')
  AND COALESCE(cardinality(agent_task_queue.coalesced_comment_ids), 0) = 0
  AND NOT EXISTS (
    SELECT 1 FROM current_issue c
    WHERE c.assignee_type = 'agent' AND c.assignee_id = sqlc.arg('agent_id')::uuid
  )
RETURNING *;
