-- name: InsertDecisionWakeEvent :one
INSERT INTO decision_wake_event (id, request_id, seq, type, answer_id, source_comment_id)
VALUES (sqlc.arg('id'), sqlc.arg('request_id'), sqlc.arg('seq'), sqlc.arg('type'), sqlc.narg('answer_id'), sqlc.narg('source_comment_id'))
RETURNING *;

-- name: InsertDecisionWakeReceipt :one
INSERT INTO decision_wake_receipt (id, event_id, event_seq, recipient_agent_id, role, squad_id)
VALUES (sqlc.arg('id'), sqlc.arg('event_id'), sqlc.arg('event_seq'), sqlc.arg('recipient_agent_id'), sqlc.arg('role'), sqlc.narg('squad_id'))
RETURNING *;

-- Callers hold the request row lock (the writer's own update of the request);
-- the lock is what makes seq order equal commit order.
-- name: AllocateDecisionWakeSeq :one
UPDATE decision_request SET wake_seq = wake_seq + 1 WHERE id = sqlc.arg('id') RETURNING wake_seq;

-- name: GetDecisionWakeReceipt :one
SELECT * FROM decision_wake_receipt WHERE id = sqlc.arg('id');

-- name: LockDecisionWakeReceipt :one
SELECT * FROM decision_wake_receipt WHERE id = sqlc.arg('id') FOR UPDATE;

-- name: GetDecisionWakeEvent :one
SELECT * FROM decision_wake_event WHERE id = sqlc.arg('id');

-- Only a pending receipt moves; the row count tells the caller it lost a race.
-- name: SettleDecisionWakeReceipt :execrows
UPDATE decision_wake_receipt
SET status = sqlc.arg('status'), outcome = sqlc.narg('outcome'),
    delivered_at = CASE WHEN sqlc.arg('status') = 'delivered' THEN clock_timestamp() END
WHERE id = sqlc.arg('id') AND status = 'pending';

-- name: GetDecisionRequestForWake :one
SELECT * FROM decision_request WHERE authority = 'human' AND id = sqlc.arg('id');

-- Due pending receipts, oldest due first: a failed receipt moves its own
-- next_attempt_at, so it never holds back the others. A receipt is not due
-- while its answer's wake_at is NULL (the answering task has not finished) or
-- in the future, or while an older receipt of the same request and recipient
-- is still pending. A withdrawn answer is always selectable: withdrawal clears
-- its wake_at, and delivery must settle its receipts so they stop blocking
-- later ones. Delivery repeats these checks under the locks.
-- name: ListDecisionWakeReceiptCandidates :many
SELECT receipt.id FROM decision_wake_receipt receipt
JOIN decision_wake_event event ON event.id = receipt.event_id
JOIN decision_request request ON request.id = event.request_id
LEFT JOIN issue ON issue.id = request.issue_id
LEFT JOIN project ON project.id = issue.project_id
LEFT JOIN decision_answer answer ON answer.id = event.answer_id
WHERE receipt.status = 'pending'
  AND (receipt.next_attempt_at <= clock_timestamp()
       OR (answer.wake_outcome = 'deferred_project_paused' AND project.status IS DISTINCT FROM 'paused'))
  AND (event.answer_id IS NULL OR answer.disclaimed_at IS NOT NULL OR answer.wake_at <= clock_timestamp())
  AND NOT EXISTS (
      SELECT 1 FROM decision_wake_receipt older
      JOIN decision_wake_event older_event ON older_event.id = older.event_id
      WHERE older_event.request_id = event.request_id AND older.recipient_agent_id = receipt.recipient_agent_id
        AND older.status = 'pending' AND older.event_seq < receipt.event_seq)
ORDER BY CASE WHEN project.status = 'paused' THEN 1 ELSE 0 END, receipt.next_attempt_at, receipt.id
LIMIT sqlc.arg('batch_size');

-- Paused projects keep their answer pending, but move each deferred receipt
-- out of the next bounded batch without counting a failed attempt.
-- name: DeferDecisionWakeReceiptForPausedProject :execrows
UPDATE decision_wake_receipt
SET next_attempt_at = clock_timestamp() + interval '1 minute'
WHERE id = sqlc.arg('id') AND status = 'pending';

-- True while another receipt of the same request and recipient with a lower
-- event_seq is pending, whatever its next_attempt_at: a retraction that backs
-- off still holds back the corrected answer.
-- name: HasOlderPendingDecisionWakeReceipt :one
SELECT EXISTS (
    SELECT 1 FROM decision_wake_receipt older
    JOIN decision_wake_event older_event ON older_event.id = older.event_id
    WHERE older_event.request_id = sqlc.arg('request_id') AND older.recipient_agent_id = sqlc.arg('recipient_agent_id')
      AND older.status = 'pending' AND older.event_seq < sqlc.arg('event_seq'))::boolean;

-- Exponential backoff per receipt: 30 s doubling, capped at one hour.
-- name: RecordDecisionWakeReceiptFailure :execrows
UPDATE decision_wake_receipt
SET attempt_count = attempt_count + 1, last_error = sqlc.arg('last_error'),
    next_attempt_at = clock_timestamp() + make_interval(secs => least(3600, 30 * power(2, least(attempt_count, 10))))
WHERE id = sqlc.arg('id') AND status = 'pending';

-- FOR SHARE, not KEY SHARE: an archive is a non-key UPDATE, and only FOR SHARE
-- conflicts with it. An archive that commits after the eligibility reload is
-- therefore impossible: it either committed before this lock (the reload sees
-- it) or waits for this transaction.
-- name: LockDecisionReceiptRecipient :one
SELECT id FROM agent
WHERE workspace_id = sqlc.arg('workspace_id') AND id = sqlc.arg('id')
FOR SHARE;

-- Serializes the receipts of one answer so the last one to settle sees the others.
-- name: LockDecisionAnswerForWake :one
SELECT id FROM decision_answer WHERE id = sqlc.arg('id') FOR UPDATE;

-- Last in the lock order before the receipt.
-- name: LockDecisionWakeEvent :one
SELECT id FROM decision_wake_event WHERE id = sqlc.arg('id') FOR UPDATE;

-- What delivery-time check 3 and the wake_at gate read, under the answer lock.
-- name: GetDecisionAnswerWakeState :one
SELECT (answer.disclaimed_at IS NOT NULL)::boolean AS disclaimed,
       (answer.wake_at IS NULL OR answer.wake_at > clock_timestamp())::boolean AS held,
       coalesce(answer.id = (
           SELECT live.id FROM decision_answer live
           WHERE live.decision_request_id = answer.decision_request_id AND live.disclaimed_at IS NULL
           ORDER BY live.created_at DESC, live.id DESC LIMIT 1), false)::boolean AS latest_live
FROM decision_answer answer WHERE answer.id = sqlc.arg('id');

-- The answer's wake outcome once no receipt of the event is pending: the first
-- delivered receipt's outcome (requester before assignee), else skipped.
-- name: SummarizeDecisionWakeEvent :one
SELECT count(*) FILTER (WHERE status = 'pending')::int AS pending,
       coalesce((array_agg(outcome ORDER BY CASE role WHEN 'requester' THEN 0 ELSE 1 END)
                 FILTER (WHERE status = 'delivered' AND outcome IS NOT NULL))[1], 'skipped_ineligible')::text AS outcome
FROM decision_wake_receipt WHERE event_id = sqlc.arg('event_id');

-- Disclaiming an action answer takes its answered event back. Callers hold the
-- request and answer locks.
-- name: SupersedeDecisionAnswerWakeEvents :execrows
UPDATE decision_wake_event
SET superseded_at = clock_timestamp(), superseded_reason = 'answer_disclaimed'
WHERE answer_id = sqlc.arg('answer_id') AND type = 'answered' AND superseded_at IS NULL;

-- A pending receipt of the taken-back answer never presents it.
-- name: SupersedePendingAnswerWakeReceipts :execrows
UPDATE decision_wake_receipt receipt
SET status = 'superseded'
FROM decision_wake_event event
WHERE event.id = receipt.event_id AND event.answer_id = sqlc.arg('answer_id') AND event.type = 'answered'
  AND receipt.status = 'pending';

-- The recipients that already got the answer: only they get a retraction.
-- name: ListDeliveredAnswerWakeRecipients :many
SELECT receipt.recipient_agent_id, receipt.role, receipt.squad_id
FROM decision_wake_receipt receipt
JOIN decision_wake_event event ON event.id = receipt.event_id
WHERE event.answer_id = sqlc.arg('answer_id') AND event.type = 'answered' AND receipt.status = 'delivered'
ORDER BY receipt.role DESC, receipt.id;

-- The issue-closed lifecycle cancel settles the request's pending receipts in
-- its own transaction. Callers hold the issue and request locks.
-- name: SuppressPendingRequestWakeReceipts :execrows
UPDATE decision_wake_receipt receipt
SET status = 'suppressed_issue_closed'
FROM decision_wake_event event
WHERE event.id = receipt.event_id AND event.request_id = sqlc.arg('request_id') AND receipt.status = 'pending';

-- The answer's wake outcome once its answered event is settled: the first
-- delivered receipt's outcome (requester before assignee), else skipped. An
-- answer with no receipts (kind=decision) is skipped.
-- name: SummarizeDecisionAnswerWake :one
SELECT coalesce((array_agg(receipt.outcome ORDER BY CASE receipt.role WHEN 'requester' THEN 0 ELSE 1 END)
                 FILTER (WHERE receipt.status = 'delivered' AND receipt.outcome IS NOT NULL))[1], 'skipped_ineligible')::text AS outcome
FROM decision_wake_event event
JOIN decision_wake_receipt receipt ON receipt.event_id = event.id
WHERE event.answer_id = sqlc.arg('answer_id') AND event.type = 'answered';
