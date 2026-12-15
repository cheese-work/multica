SET LOCAL lock_timeout = '2s';

ALTER TABLE decision_answer
    ADD COLUMN IF NOT EXISTS jev_confidence double precision;

ALTER TABLE decision_answer DROP CONSTRAINT IF EXISTS decision_answer_jev_confidence_check;
ALTER TABLE decision_answer ADD CONSTRAINT decision_answer_jev_confidence_check CHECK (
    (answer_source = 'jev' AND jev_confidence IS NOT NULL AND jev_confidence > 0 AND jev_confidence <= 1)
    OR (answer_source <> 'jev' AND jev_confidence IS NULL)
) NOT VALID;
ALTER TABLE decision_answer VALIDATE CONSTRAINT decision_answer_jev_confidence_check;

-- jev: an answer settled by the registered Jev decider agent on a reversible card.
-- Widens the 999y definition. NOT VALID then VALIDATE keeps the table lock short.
ALTER TABLE decision_answer DROP CONSTRAINT IF EXISTS decision_answer_source_check;
ALTER TABLE decision_answer ADD CONSTRAINT decision_answer_source_check CHECK (
    (answer_source = 'agent_record' AND answered_by_user_id IS NULL AND (
        (source_comment_id IS NULL AND source_chat_session_id IS NOT NULL AND cardinality(chat_message_ids) > 0)
        OR (source_comment_id IS NOT NULL AND source_chat_session_id IS NULL AND cardinality(chat_message_ids) = 0)))
    OR (answer_source = 'card' AND answered_by_user_id IS NOT NULL AND answered_by_task_id IS NULL AND source_comment_id IS NULL
        AND ((source_chat_session_id IS NULL AND cardinality(chat_message_ids) = 0)
            OR (source_chat_session_id IS NOT NULL AND cardinality(chat_message_ids) > 0)))
    OR (answer_source = 'default_apply' AND answered_by_user_id IS NULL AND answered_by_task_id IS NULL
        AND source_comment_id IS NULL AND source_chat_session_id IS NULL AND cardinality(chat_message_ids) = 0)
    OR (answer_source = 'jev' AND answered_by_user_id IS NULL AND source_comment_id IS NULL
        AND source_chat_session_id IS NULL AND cardinality(chat_message_ids) = 0)
) NOT VALID;
ALTER TABLE decision_answer VALIDATE CONSTRAINT decision_answer_source_check;
