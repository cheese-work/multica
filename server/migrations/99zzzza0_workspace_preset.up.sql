-- workspace_preset: a workspace-wide named preset with an ordered target list
-- (CHE-12244, plan CHE-12193 step 5). targets is a JSON array in preference
-- order; each entry is {provider, model, thinking_level, service_tier,
-- context_args, preferred_hosts}. user_edited marks a row an admin changed, so a
-- later enrollment never overwrites it. No foreign keys: the app deletes the
-- rows with the workspace.
CREATE TABLE IF NOT EXISTS workspace_preset (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id UUID NOT NULL,
    name TEXT NOT NULL,
    label TEXT NOT NULL DEFAULT '',
    targets JSONB NOT NULL DEFAULT '[]'::jsonb,
    required_tags TEXT[] NOT NULL DEFAULT '{}',
    is_default BOOLEAN NOT NULL DEFAULT false,
    user_edited BOOLEAN NOT NULL DEFAULT false,
    created_by UUID,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
