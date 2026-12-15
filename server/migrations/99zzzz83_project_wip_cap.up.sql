-- CHE-12093: per-project in_progress WIP cap. 0 (the default) means off. A todo
-- run is held when its project is at this limit, in addition to the workspace cap.
ALTER TABLE project ADD COLUMN wip_limit integer NOT NULL DEFAULT 0 CHECK (wip_limit >= 0);
