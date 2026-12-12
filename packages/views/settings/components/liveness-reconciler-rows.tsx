"use client";

import { useRef, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import { api } from "@multica/core/api";
import type { Workspace } from "@multica/core/types";
import { workspaceKeys } from "@multica/core/workspace/queries";
import { Input } from "@multica/ui/components/ui/input";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@multica/ui/components/ui/select";
import { useT } from "../../i18n";
import { SettingsRow } from "./settings-layout";

const MODES = ["off", "shadow", "active"] as const;
type LivenessMode = (typeof MODES)[number];
const DEFAULT_ORPHAN_MINUTES = 10;
const MAX_ORPHAN_MINUTES = 1440;

const isValidMinutes = (value: number) =>
  Number.isInteger(value) && value >= 1 && value <= MAX_ORPHAN_MINUTES;

/** settings.liveness_reconciler is untyped JSON: a malformed field reads as its default. */
function readLiveness(settings: Record<string, unknown> | undefined) {
  const raw = settings?.liveness_reconciler;
  const guard = raw !== null && typeof raw === "object" ? (raw as Record<string, unknown>) : {};
  const mode = MODES.find((m) => m === guard.mode) ?? "shadow";
  const minutes = typeof guard.orphan_minutes === "number" && isValidMinutes(guard.orphan_minutes)
    ? guard.orphan_minutes
    : DEFAULT_ORPHAN_MINUTES;
  return { mode, minutes };
}

/**
 * CHE-12196: the liveness reconciler mode and orphan window. Each save
 * sends only the changed field in its own request field, so no other
 * workspace setting is rewritten. Saves run one at a time, in the order the
 * owner made them. Owner only, as on the server.
 */
export function LivenessReconcilerRows({ workspace, canEdit }: { workspace: Workspace; canEdit: boolean }) {
  const { t } = useT("settings");
  const qc = useQueryClient();
  const saved = readLiveness(workspace.settings);
  const [minutesDraft, setMinutesDraft] = useState<string | null>(null);
  const minutesText = minutesDraft ?? String(saved.minutes);
  const minutesInvalid = minutesDraft !== null && (minutesText.trim() === "" || !isValidMinutes(Number(minutesText)));
  const queue = useRef<Promise<unknown>>(Promise.resolve());
  const modeLabel = (mode: LivenessMode) => t(($) => $.workspace[`liveness_${mode}`]);

  function save(next: { mode?: LivenessMode; orphan_minutes?: number }, onSaved?: () => void) {
    const run = async () => {
      try {
        const updated = await api.updateWorkspace(workspace.id, { liveness_reconciler: next });
        qc.setQueryData(workspaceKeys.list(), (old: Workspace[] | undefined) =>
          old?.map((ws) => (ws.id === updated.id ? updated : ws)),
        );
        onSaved?.();
      } catch (error) {
        toast.error(error instanceof Error ? error.message : t(($) => $.workspace.toast_save_failed));
      }
    };
    queue.current = queue.current.then(run);
  }

  function saveMinutes() {
    if (minutesDraft === null || minutesInvalid) return;
    const minutes = Number(minutesText);
    if (minutes === saved.minutes) return setMinutesDraft(null);
    save({ orphan_minutes: minutes }, () => setMinutesDraft(null));
  }

  return (
    <>
      <SettingsRow
        anchor="liveness-reconciler"
        label={t(($) => $.workspace.liveness_label)}
        description={t(($) => $.workspace.liveness_hint)}
        size={canEdit ? "select" : undefined}
      >
        {canEdit ? (
          <Select
            items={MODES.map((mode) => ({ value: mode, label: modeLabel(mode) }))}
            value={saved.mode}
            onValueChange={(next) => next && next !== saved.mode && save({ mode: next as LivenessMode })}
          >
            <SelectTrigger size="sm" className="w-full" aria-label={t(($) => $.workspace.liveness_label)}>
              <SelectValue />
            </SelectTrigger>
            <SelectContent align="end">
              {MODES.map((mode) => (
                <SelectItem key={mode} value={mode}>{modeLabel(mode)}</SelectItem>
              ))}
            </SelectContent>
          </Select>
        ) : (
          <p className="text-body text-foreground">
            {t(($) => $.workspace.liveness_readonly, { mode: modeLabel(saved.mode), minutes: saved.minutes })}
          </p>
        )}
      </SettingsRow>

      {canEdit ? (
        <SettingsRow label={t(($) => $.workspace.liveness_minutes_label)} size="code">
          <Input
            type="number"
            inputMode="numeric"
            min={1}
            max={MAX_ORPHAN_MINUTES}
            step={1}
            name="workspace-liveness-orphan-minutes"
            aria-label={t(($) => $.workspace.liveness_minutes_label)}
            aria-invalid={minutesInvalid || undefined}
            value={minutesText}
            onChange={(event) => setMinutesDraft(event.target.value)}
            onBlur={saveMinutes}
          />
          {minutesInvalid ? (
            <p className="mt-1 text-caption text-destructive">
              {t(($) => $.workspace.liveness_minutes_invalid)}
            </p>
          ) : null}
        </SettingsRow>
      ) : null}
    </>
  );
}
