-- CHE-12619: return the workspaces the up migration moved to host mode, where
-- the retained commit_author_app flag applies again on a rolled-back build.
UPDATE workspace
SET settings = jsonb_set(settings, '{agent_git_identity_mode}', '"host"'::jsonb) - 'commit_author_app_migrated'
WHERE settings -> 'commit_author_app_migrated' = 'true'::jsonb;
