-- CHE-12619: settings.commit_author_app is retired in favor of Managed Bot Git
-- identity routed through the push broker. Move each opted-in workspace to
-- agent_git_identity_mode=bot. The commit_author_app key stays in place, inert,
-- and a marker records which workspaces this migration moved so the down
-- migration reverts only those.
UPDATE workspace
SET settings = jsonb_set(
    jsonb_set(settings, '{agent_git_identity_mode}', '"bot"'::jsonb),
    '{commit_author_app_migrated}', 'true'::jsonb)
WHERE settings -> 'commit_author_app' = 'true'::jsonb
  AND settings ->> 'agent_git_identity_mode' IS DISTINCT FROM 'bot';
