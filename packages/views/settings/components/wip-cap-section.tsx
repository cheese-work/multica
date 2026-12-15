"use client";

import { useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import { api } from "@multica/core/api";
import type { Workspace } from "@multica/core/types";
import { workspaceKeys } from "@multica/core/workspace/queries";
import {
  WIP_CAP_LIMIT_MAX,
  isValidWipCapLimit,
  readWipCapLimit,
  withWipCapLimit,
} from "@multica/core/workspace/wip-cap";
import { Button } from "@multica/ui/components/ui/button";
import { Input } from "@multica/ui/components/ui/input";
import { useT } from "../../i18n";
import { SettingsCard, SettingsRow, SettingsSection } from "./settings-layout";

/**
 * CHE-12945: writes `settings.wip_cap.limit`, the per-owner limit L of started
 * issues (CHE-12943). 0 is off. Owners and admins edit; members see the saved
 * value read-only. Other wip_cap keys are sent back untouched.
 */
export function WipCapSection({ workspace, canEdit }: { workspace: Workspace; canEdit: boolean }) {
  const { t } = useT("settings");
  const qc = useQueryClient();
  const saved = readWipCapLimit(workspace.settings);
  const [draft, setDraft] = useState<string | null>(null);
  const [saving, setSaving] = useState(false);

  const text = draft ?? String(saved);
  const value = Number(text);
  const invalid = draft !== null && (text.trim() === "" || !isValidWipCapLimit(value));
  const dirty = draft !== null && !invalid && value !== saved;
  const label = t(($) => $.wip_cap.limit_label);

  const save = async () => {
    const submitted = text;
    setSaving(true);
    try {
      // The server replaces settings as one object. Merge the limit into the
      // stored settings read just now, not the cached copy, so another admin's
      // newer change to a different key is not reverted.
      const current = await api.getWorkspace(workspace.id);
      const updated = await api.updateWorkspace(workspace.id, {
        settings: withWipCapLimit(current.settings, value),
      });
      qc.setQueryData(workspaceKeys.list(), (old: Workspace[] | undefined) =>
        old?.map((ws) => (ws.id === updated.id ? updated : ws)),
      );
      // Keep an edit typed while the save was in flight.
      setDraft((latest) => (latest === submitted ? null : latest));
      toast.success(t(($) => $.wip_cap.saved));
    } catch (error) {
      toast.error(error instanceof Error ? error.message : t(($) => $.wip_cap.save_failed));
    } finally {
      setSaving(false);
    }
  };

  return (
    <SettingsSection title={t(($) => $.wip_cap.title)} description={t(($) => $.wip_cap.description)}>
      <SettingsCard>
        <SettingsRow label={label} size="code">
          <Input
            type="number"
            inputMode="numeric"
            min={0}
            max={WIP_CAP_LIMIT_MAX}
            step={1}
            name="wip_cap_limit"
            aria-label={label}
            aria-invalid={invalid || undefined}
            value={text}
            onChange={(event) => setDraft(event.target.value)}
            disabled={!canEdit || saving}
          />
          {saved === 0 && draft === null ? (
            <p className="mt-1 text-caption text-muted-foreground">{t(($) => $.wip_cap.off)}</p>
          ) : null}
          {invalid ? (
            <p className="mt-1 text-caption text-destructive">
              {t(($) => $.wip_cap.invalid, { max: WIP_CAP_LIMIT_MAX })}
            </p>
          ) : null}
        </SettingsRow>
        {!canEdit ? (
          <p className="px-4 py-3 text-caption text-muted-foreground">{t(($) => $.wip_cap.member_note)}</p>
        ) : dirty ? (
          <div className="flex items-center justify-end gap-3 px-4 py-3">
            <Button size="sm" disabled={saving} onClick={() => void save()}>
              {t(($) => $.wip_cap.save)}
            </Button>
          </div>
        ) : null}
      </SettingsCard>
    </SettingsSection>
  );
}
