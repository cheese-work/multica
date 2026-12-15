-- CHE-12943 (CHE-12905 PR 1): per-owner WIP start stamp. An issue that enters the
-- started lifecycle category from an unstarted one is stamped with the agent that
-- owns it (assignee at that moment) and the time. The stamp survives review,
-- decision, handoff and merge statuses and is cleared when the issue leaves the
-- started category, so "issues an owner has started" is a column, not a status
-- list. A BEFORE trigger on the status column stamps every writer, including
-- the ones that bypass the handlers (--no-start, system and member writes).
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '120s';

ALTER TABLE issue
    ADD COLUMN IF NOT EXISTS wip_owner_id UUID,
    ADD COLUMN IF NOT EXISTS wip_started_at TIMESTAMPTZ;

-- Lifecycle category of a status key: the catalog row when the workspace has
-- one, else the built-in keys. NULL for an unknown key (never started).
CREATE OR REPLACE FUNCTION issue_wip_category(p_workspace_id UUID, p_status TEXT)
RETURNS TEXT LANGUAGE sql STABLE PARALLEL SAFE AS $function$
    SELECT COALESCE(
        (SELECT issue_status_category(s.category)
           FROM issue_status s
          WHERE s.workspace_id = p_workspace_id AND s.key = p_status),
        CASE p_status
            WHEN 'backlog' THEN 'unstarted' WHEN 'todo' THEN 'unstarted'
            WHEN 'in_progress' THEN 'started' WHEN 'in_review' THEN 'started'
            WHEN 'blocked' THEN 'started'
            WHEN 'done' THEN 'done' WHEN 'cancelled' THEN 'closed'
        END)
$function$;

CREATE OR REPLACE FUNCTION issue_wip_stamp() RETURNS trigger
LANGUAGE plpgsql AS $function$
BEGIN
    IF issue_wip_category(NEW.workspace_id, NEW.status) IS DISTINCT FROM 'started' THEN
        NEW.wip_owner_id := NULL;
        NEW.wip_started_at := NULL;
    ELSIF TG_OP = 'UPDATE'
          AND OLD.wip_started_at IS NOT NULL
          AND issue_wip_category(OLD.workspace_id, OLD.status) = 'started' THEN
        -- started -> started: keep the stamp, whatever the new status or owner.
        NEW.wip_owner_id := OLD.wip_owner_id;
        NEW.wip_started_at := OLD.wip_started_at;
    ELSE
        NEW.wip_started_at := now();
        NEW.wip_owner_id := CASE WHEN NEW.assignee_type = 'agent' THEN NEW.assignee_id END;
    END IF;
    RETURN NEW;
END
$function$;

CREATE TRIGGER issue_wip_stamp BEFORE INSERT OR UPDATE OF status ON issue
    FOR EACH ROW EXECUTE FUNCTION issue_wip_stamp();

-- Backfill: every issue already in a started category. Only the stamp columns
-- change, so the status trigger above does not fire.
UPDATE issue
   SET wip_started_at = updated_at,
       wip_owner_id = CASE WHEN assignee_type = 'agent' THEN assignee_id END
 WHERE wip_started_at IS NULL
   AND issue_wip_category(workspace_id, status) = 'started';
