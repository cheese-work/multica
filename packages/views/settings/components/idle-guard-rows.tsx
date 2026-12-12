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

const ACTIONS = ["move", "redispatch"] as const;
type IdleGuardAction = (typeof ACTIONS)[number];
const MODES = ["off", "shadow", "act"] as const;
type IdleGuardMode = (typeof MODES)[number];
const DEFAULT_AFTER_HOURS = 4;
const MAX_AFTER_HOURS = 72;
const MIN_AFTER_MINUTES = 30;
const MAX_AFTER_MINUTES = 4320;

const isValidHours = (value: number) =>
  Number.isInteger(value) && value >= 1 && value <= MAX_AFTER_HOURS;

const isValidMinutes = (value: number) =>
  Number.isInteger(value) && value >= MIN_AFTER_MINUTES && value <= MAX_AFTER_MINUTES;

/** settings.idle_started_guard is untyped JSON: a malformed field reads as its default. */
function readIdleGuard(settings: Record<string, unknown> | undefined) {
  const raw = settings?.idle_started_guard;
  const guard = raw !== null && typeof raw === "object" ? (raw as Record<string, unknown>) : {};
  const mode = MODES.find((m) => m === guard.mode) ?? "off";
  const hours = typeof guard.after_hours === "number" && isValidHours(guard.after_hours)
    ? guard.after_hours
    : DEFAULT_AFTER_HOURS;
  // after_minutes, when set, takes precedence over after_hours on the server.
  const minutes = typeof guard.after_minutes === "number" && isValidMinutes(guard.after_minutes)
    ? guard.after_minutes
    : null;
  const action = ACTIONS.find((a) => a === guard.action) ?? "move";
  return { mode, hours, minutes, action };
}

/**
 * CHE-3296: the idle-issue guard (CHE-2609) mode and threshold. Each save
 * sends only the changed field in its own request field, so no other
 * workspace setting is rewritten. Saves run one at a time, in the order the
 * owner made them. Owner only, as on the server.
 */
export function IdleGuardRows({ workspace, canEdit }: { workspace: Workspace; canEdit: boolean }) {
  const { t } = useT("settings");
  const qc = useQueryClient();
  const saved = readIdleGuard(workspace.settings);
  const [hoursDraft, setHoursDraft] = useState<string | null>(null);
  const hoursText = hoursDraft ?? String(saved.hours);
  const hoursInvalid = hoursDraft !== null && (hoursText.trim() === "" || !isValidHours(Number(hoursText)));
  const [minutesDraft, setMinutesDraft] = useState<string | null>(null);
  const minutesText = minutesDraft ?? (saved.minutes === null ? "" : String(saved.minutes));
  const minutesInvalid = minutesDraft !== null && minutesText.trim() !== "" && !isValidMinutes(Number(minutesText));
  const queue = useRef<Promise<unknown>>(Promise.resolve());
  const actionLabel = (action: IdleGuardAction) => t(($) => $.workspace[`idle_guard_action_${action}`]);
  const modeLabel = (mode: IdleGuardMode) => t(($) => $.workspace[`idle_guard_${mode}`]);

  function save(next: { mode?: IdleGuardMode; after_hours?: number; after_minutes?: number | null; action?: IdleGuardAction }, onSaved?: () => void) {
    const run = async () => {
      try {
        const updated = await api.updateWorkspace(workspace.id, { idle_started_guard: next });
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

  function saveHours() {
    if (hoursDraft === null || hoursInvalid) return;
    const hours = Number(hoursText);
    if (hours === saved.hours) return setHoursDraft(null);
    save({ after_hours: hours }, () => setHoursDraft(null));
  }

  // An empty field clears after_minutes (sent as null), so after_hours applies again.
  function saveMinutes() {
    if (minutesDraft === null || minutesInvalid) return;
    const minutes = minutesText.trim() === "" ? null : Number(minutesText);
    if (minutes === saved.minutes) return setMinutesDraft(null);
    save({ after_minutes: minutes }, () => setMinutesDraft(null));
  }

  return (
    <>
      <SettingsRow
        anchor="idle-guard"
        label={t(($) => $.workspace.idle_guard_label)}
        description={t(($) => $.workspace.idle_guard_hint)}
        size={canEdit ? "select" : undefined}
      >
        {canEdit ? (
          <Select
            items={MODES.map((mode) => ({ value: mode, label: modeLabel(mode) }))}
            value={saved.mode}
            onValueChange={(next) => next && next !== saved.mode && save({ mode: next as IdleGuardMode })}
          >
            <SelectTrigger size="sm" className="w-full" aria-label={t(($) => $.workspace.idle_guard_label)}>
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
            {saved.minutes === null
              ? t(($) => $.workspace.idle_guard_readonly, { mode: modeLabel(saved.mode), hours: saved.hours })
              : t(($) => $.workspace.idle_guard_readonly_minutes, { mode: modeLabel(saved.mode), minutes: saved.minutes })}
          </p>
        )}
      </SettingsRow>

      {canEdit ? (
        <SettingsRow label={t(($) => $.workspace.idle_guard_hours_label)} size="code">
          <Input
            type="number"
            inputMode="numeric"
            min={1}
            max={MAX_AFTER_HOURS}
            step={1}
            name="workspace-idle-guard-hours"
            aria-label={t(($) => $.workspace.idle_guard_hours_label)}
            aria-invalid={hoursInvalid || undefined}
            value={hoursText}
            onChange={(event) => setHoursDraft(event.target.value)}
            onBlur={saveHours}
          />
          {hoursInvalid ? (
            <p className="mt-1 text-caption text-destructive">
              {t(($) => $.workspace.idle_guard_hours_invalid)}
            </p>
          ) : null}
        </SettingsRow>
      ) : null}

      {canEdit ? (
        <SettingsRow label={t(($) => $.workspace.idle_guard_action_label)} size="select">
          <Select
            items={ACTIONS.map((action) => ({ value: action, label: actionLabel(action) }))}
            value={saved.action}
            onValueChange={(next) => next && next !== saved.action && save({ action: next as IdleGuardAction })}
          >
            <SelectTrigger size="sm" className="w-full" aria-label={t(($) => $.workspace.idle_guard_action_label)}>
              <SelectValue />
            </SelectTrigger>
            <SelectContent align="end">
              {ACTIONS.map((action) => (
                <SelectItem key={action} value={action}>{actionLabel(action)}</SelectItem>
              ))}
            </SelectContent>
          </Select>
        </SettingsRow>
      ) : null}

      {canEdit ? (
        <SettingsRow label={t(($) => $.workspace.idle_guard_minutes_label)} size="code">
          <Input
            type="number"
            inputMode="numeric"
            min={MIN_AFTER_MINUTES}
            max={MAX_AFTER_MINUTES}
            step={1}
            name="workspace-idle-guard-minutes"
            aria-label={t(($) => $.workspace.idle_guard_minutes_label)}
            aria-invalid={minutesInvalid || undefined}
            value={minutesText}
            onChange={(event) => setMinutesDraft(event.target.value)}
            onBlur={saveMinutes}
          />
          {minutesInvalid ? (
            <p className="mt-1 text-caption text-destructive">
              {t(($) => $.workspace.idle_guard_minutes_invalid)}
            </p>
          ) : null}
        </SettingsRow>
      ) : null}
    </>
  );
}
