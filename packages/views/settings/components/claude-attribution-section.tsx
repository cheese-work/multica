"use client";

import { useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import { Switch } from "@multica/ui/components/ui/switch";
import { api } from "@multica/core/api";
import { useCurrentWorkspace } from "@multica/core/paths";
import type { Workspace } from "@multica/core/types";
import { workspaceKeys } from "@multica/core/workspace/queries";
import { CLAUDE_STRIP_ATTRIBUTION_KEY, readClaudeStripAttribution } from "@multica/core/workspace/claude-attribution";
import { useT } from "../../i18n";
import { SettingsCard, SettingsRow, SettingsSection } from "./settings-layout";

/**
 * "Remove Claude's commit footer": the workspace switch the daemon reads to
 * blank Claude Code's own commit and PR attribution for Claude agent runs.
 * Off by default, so Claude Code keeps its default until a manager opts in.
 */
export function ClaudeAttributionSection({ canManage }: { canManage: boolean }) {
  const { t } = useT("settings");
  const workspace = useCurrentWorkspace();
  const qc = useQueryClient();
  const [saving, setSaving] = useState(false);

  if (!workspace) return null;
  const checked = readClaudeStripAttribution(workspace.settings as Record<string, unknown> | undefined);

  async function persist(next: boolean) {
    if (!workspace || saving) return;
    setSaving(true);
    try {
      const updated = await api.updateWorkspace(workspace.id, {
        settings: { ...((workspace.settings as Record<string, unknown>) ?? {}), [CLAUDE_STRIP_ATTRIBUTION_KEY]: next },
      });
      qc.setQueryData(workspaceKeys.list(), (old: Workspace[] | undefined) =>
        old?.map((ws) => (ws.id === updated.id ? updated : ws)),
      );
    } catch (e) {
      toast.error(e instanceof Error ? e.message : t(($) => $.claude_attribution.toast_failed));
    } finally {
      setSaving(false);
    }
  }

  return (
    <SettingsSection title={t(($) => $.claude_attribution.section_title)} anchor="claude-attribution">
      <SettingsCard>
        <SettingsRow
          anchor="claude-strip-attribution"
          label={t(($) => $.claude_attribution.label)}
          description={t(($) => $.claude_attribution.description)}
        >
          <Switch
            checked={checked}
            disabled={!canManage || saving}
            onCheckedChange={(v) => void persist(v)}
            aria-label={t(($) => $.claude_attribution.label)}
          />
        </SettingsRow>
      </SettingsCard>
    </SettingsSection>
  );
}
