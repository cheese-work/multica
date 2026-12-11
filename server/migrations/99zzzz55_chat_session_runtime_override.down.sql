DROP FUNCTION IF EXISTS chat_task_effective_runtime(uuid, uuid, uuid);
DROP FUNCTION IF EXISTS chat_task_runtime_authorized(uuid, uuid, uuid);
ALTER TABLE chat_session DROP COLUMN IF EXISTS runtime_override_id;
