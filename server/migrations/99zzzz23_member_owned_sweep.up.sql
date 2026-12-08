-- Keep the existing Cheese Work sweep enabled; all other workspaces default off.
UPDATE workspace
SET settings = jsonb_set(COALESCE(settings, '{}'::jsonb), '{member_owned_sweep}', '{"mode":"on"}'::jsonb)
WHERE slug = 'cheese-work' AND NOT (COALESCE(settings, '{}'::jsonb) ? 'member_owned_sweep');
