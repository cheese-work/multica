SET LOCAL lock_timeout = '2s';

ALTER TABLE decision_request DROP CONSTRAINT decision_request_cancel_reason_check;
ALTER TABLE decision_request ADD CONSTRAINT decision_request_cancel_reason_check
    CHECK (cancel_reason IN ('issue_closed', 'human_removed', 'agent_archived', 'lane_archived', 'record_disclaimed', 'record_vetoed', 'agent_withdrawn', 'expired', 'class_needs_owner', 'delegate_removed', 'agent_unavailable', 'stale_archived'));

-- True when the issue sits in a paused/cancelled/completed project, or its
-- select property named "Readiness" holds the option named "parked". Matched
-- by name, never by id, so it works on any workspace.
CREATE FUNCTION decision_issue_inactive(p_workspace_id uuid, p_issue_id uuid) RETURNS boolean
LANGUAGE sql STABLE AS $$
    SELECT EXISTS (
        SELECT 1 FROM issue i
        JOIN project p ON p.id = i.project_id AND p.workspace_id = i.workspace_id
        WHERE i.id = p_issue_id AND i.workspace_id = p_workspace_id AND p.status IN ('paused', 'cancelled', 'completed')
    ) OR EXISTS (
        SELECT 1 FROM issue i
        JOIN issue_property prop ON prop.workspace_id = i.workspace_id AND lower(prop.name) = 'readiness' AND prop.type = 'select'
        CROSS JOIN LATERAL jsonb_array_elements(COALESCE(prop.config -> 'options', '[]'::jsonb)) option
        WHERE i.id = p_issue_id AND i.workspace_id = p_workspace_id
            AND i.properties ->> prop.id::text = option ->> 'id' AND lower(option ->> 'name') = 'parked'
    )
$$;
