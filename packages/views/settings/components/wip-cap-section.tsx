"use client";

import { useRef, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import { api } from "@multica/core/api";
import type {
  Workspace,
  WorkspaceWipCapPatch,
  WorkspaceWipDecayPatch,
} from "@multica/core/types";
import { workspaceKeys } from "@multica/core/workspace/queries";
import {
  WIP_CAP_LIMIT_MAX,
  WIP_CAP_MAX_WAIT_MAX,
  WIP_DECAY_HOURS_MAX,
  WIP_DECAY_MODES,
  isValidWipCapLimit,
  isValidWipDecayHours,
  isValidWipMaxWait,
  readWipCapSettings,
  readWipDecaySettings,
  wipCapOutrunsDecay,
  wipRolloutStep,
  type WipDecayMode,
  type WipRolloutStep,
} from "@multica/core/workspace/wip-cap";
import { Button } from "@multica/ui/components/ui/button";
import { Input } from "@multica/ui/components/ui/input";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@multica/ui/components/ui/select";
import { Switch } from "@multica/ui/components/ui/switch";
import { cn } from "@multica/ui/lib/utils";
import { useT } from "../../i18n";
import { SettingsCard, SettingsRow, SettingsSection } from "./settings-layout";

const ROLLOUT_STEPS: WipRolloutStep[] = ["off", "decay_shadow", "decay_act", "cap"];

type DraftKey = "limit" | "maxWait" | "inProgressHours" | "blockedHours";
type Drafts = Partial<Record<DraftKey, string>>;

/**
 * CHE-12945: owner controls for per-owner Finish-First WIP enforcement. The
 * limit L, finish-first claim order, stale-work decay mode and TTLs each save
 * through the `wip_cap` / `wip_decay` workspace patch fields (CHE-13096): only
 * the named keys are written, merged on the server into the settings stored
 * now, so another admin's newer change is never reverted. Owners and admins
 * edit; members see the saved values read-only.
 */
export function WipCapSection({ workspace, canEdit }: { workspace: Workspace; canEdit: boolean }) {
  const { t } = useT("settings");
  const qc = useQueryClient();
  const cap = readWipCapSettings(workspace.settings);
  const decay = readWipDecaySettings(workspace.settings);
  const step = wipRolloutStep(workspace.settings);
  const [drafts, setDrafts] = useState<Drafts>({});
  const [saving, setSaving] = useState(false);
  // Switch and select changes save at once, one at a time in the order made.
  const queue = useRef<Promise<unknown>>(Promise.resolve());

  const saved: Record<DraftKey, number> = {
    limit: cap.limit,
    maxWait: cap.maxWaitMinutes,
    inProgressHours: decay.inProgressHours,
    blockedHours: decay.blockedHours,
  };
  const valid: Record<DraftKey, (n: number) => boolean> = {
    limit: isValidWipCapLimit,
    maxWait: isValidWipMaxWait,
    inProgressHours: isValidWipDecayHours,
    blockedHours: isValidWipDecayHours,
  };
  const textOf = (key: DraftKey) => drafts[key] ?? String(saved[key]);
  const invalid = (key: DraftKey) => {
    const draft = drafts[key];
    return draft !== undefined && (draft.trim() === "" || !valid[key](Number(draft)));
  };
  const changed = (key: DraftKey) => {
    const draft = drafts[key];
    return draft !== undefined && !invalid(key) && Number(draft) !== saved[key];
  };
  const keys: DraftKey[] = ["limit", "maxWait", "inProgressHours", "blockedHours"];
  const dirty = keys.some(changed);
  const setDraft = (key: DraftKey, value: string) => setDrafts((d) => ({ ...d, [key]: value }));

  function patch(body: { wip_cap?: WorkspaceWipCapPatch; wip_decay?: WorkspaceWipDecayPatch }, done?: () => void) {
    const run = async () => {
      setSaving(true);
      try {
        const updated = await api.updateWorkspace(workspace.id, body);
        qc.setQueryData(workspaceKeys.list(), (old: Workspace[] | undefined) =>
          old?.map((ws) => (ws.id === updated.id ? updated : ws)),
        );
        done?.();
        toast.success(t(($) => $.wip_cap.saved));
      } catch (error) {
        toast.error(error instanceof Error ? error.message : t(($) => $.wip_cap.save_failed));
      } finally {
        setSaving(false);
      }
    };
    queue.current = queue.current.then(run);
  }

  const saveNumbers = () => {
    const submitted = drafts;
    const wip_cap: WorkspaceWipCapPatch = {};
    const wip_decay: WorkspaceWipDecayPatch = {};
    if (changed("limit")) wip_cap.limit = Number(submitted.limit);
    if (changed("maxWait")) wip_cap.max_wait_minutes = Number(submitted.maxWait);
    if (changed("inProgressHours")) wip_decay.in_progress_hours = Number(submitted.inProgressHours);
    if (changed("blockedHours")) wip_decay.blocked_hours = Number(submitted.blockedHours);
    // Only the fields in the patch were saved. An unsent or invalid draft stays
    // as typed, and so does an edit made while the save was in flight.
    const sent = keys.filter(changed);
    patch(
      {
        ...(Object.keys(wip_cap).length > 0 ? { wip_cap } : {}),
        ...(Object.keys(wip_decay).length > 0 ? { wip_decay } : {}),
      },
      () =>
        setDrafts((latest) => {
          const next = { ...latest };
          for (const key of sent) if (next[key] === submitted[key]) delete next[key];
          return next;
        }),
    );
  };

  const modeLabel = (mode: WipDecayMode) => t(($) => $.wip_cap[`decay_mode_${mode}`]);
  const stepLabel = (s: WipRolloutStep) => t(($) => $.wip_cap[`rollout_${s}`]);
  const limitLabel = t(($) => $.wip_cap.limit_label);
  const hoursInvalidText = t(($) => $.wip_cap.decay_hours_invalid, { max: WIP_DECAY_HOURS_MAX });

  const numberRow = (
    key: DraftKey,
    label: string,
    props: { min: number; max: number; step: number; name: string },
    invalidText: string,
    note?: string | null,
  ) => (
    <SettingsRow label={label} size="code">
      <Input
        type="number"
        inputMode={props.step === 1 ? "numeric" : "decimal"}
        min={props.min}
        max={props.max}
        step={props.step}
        name={props.name}
        aria-label={label}
        aria-invalid={invalid(key) || undefined}
        value={textOf(key)}
        onChange={(event) => setDraft(key, event.target.value)}
        disabled={!canEdit || saving}
      />
      {note ? <p className="mt-1 text-caption text-muted-foreground">{note}</p> : null}
      {invalid(key) ? <p className="mt-1 text-caption text-destructive">{invalidText}</p> : null}
    </SettingsRow>
  );

  return (
    <SettingsSection title={t(($) => $.wip_cap.title)} description={t(($) => $.wip_cap.description)}>
      <SettingsCard>
        <div className="px-4 py-3.5" data-wip="rollout">
          <div className="text-body font-medium">{t(($) => $.wip_cap.rollout_title)}</div>
          <ol className="mt-1.5 space-y-1 text-caption leading-5 text-muted-foreground">
            {ROLLOUT_STEPS.map((s, index) => {
              const current = s === step;
              return (
                <li
                  key={s}
                  aria-current={current ? "step" : undefined}
                  className={cn(current && "font-medium text-foreground")}
                >
                  {index + 1}. {stepLabel(s)}
                  {current ? ` — ${t(($) => $.wip_cap.rollout_here)}` : null}
                </li>
              );
            })}
          </ol>
        </div>

        <SettingsRow
          label={t(($) => $.wip_cap.decay_mode_label)}
          description={t(($) => $.wip_cap.decay_mode_hint)}
          size={canEdit ? "select" : undefined}
        >
          {canEdit ? (
            <Select
              items={WIP_DECAY_MODES.map((mode) => ({ value: mode, label: modeLabel(mode) }))}
              value={decay.mode}
              onValueChange={(next) =>
                next && next !== decay.mode && patch({ wip_decay: { mode: next as WipDecayMode } })
              }
            >
              <SelectTrigger size="sm" className="w-full" aria-label={t(($) => $.wip_cap.decay_mode_label)} disabled={saving}>
                <SelectValue />
              </SelectTrigger>
              <SelectContent align="end">
                {WIP_DECAY_MODES.map((mode) => (
                  <SelectItem key={mode} value={mode}>{modeLabel(mode)}</SelectItem>
                ))}
              </SelectContent>
            </Select>
          ) : (
            <p className="text-body text-foreground">{modeLabel(decay.mode)}</p>
          )}
        </SettingsRow>

        {numberRow(
          "inProgressHours",
          t(($) => $.wip_cap.decay_in_progress_label),
          { min: 0, max: WIP_DECAY_HOURS_MAX, step: 0.5, name: "wip_decay_in_progress_hours" },
          hoursInvalidText,
        )}
        {numberRow(
          "blockedHours",
          t(($) => $.wip_cap.decay_blocked_label),
          { min: 0, max: WIP_DECAY_HOURS_MAX, step: 0.5, name: "wip_decay_blocked_hours" },
          hoursInvalidText,
        )}

        <SettingsRow
          label={t(($) => $.wip_cap.finish_first_label)}
          description={t(($) => $.wip_cap.finish_first_hint)}
        >
          <Switch
            checked={cap.finishFirst}
            disabled={!canEdit || saving}
            aria-label={t(($) => $.wip_cap.finish_first_label)}
            onCheckedChange={(next) => patch({ wip_cap: { finish_first: next } })}
          />
        </SettingsRow>
        {cap.finishFirst
          ? numberRow(
              "maxWait",
              t(($) => $.wip_cap.max_wait_label),
              { min: 1, max: WIP_CAP_MAX_WAIT_MAX, step: 1, name: "wip_cap_max_wait_minutes" },
              t(($) => $.wip_cap.max_wait_invalid, { max: WIP_CAP_MAX_WAIT_MAX }),
            )
          : null}

        {numberRow(
          "limit",
          limitLabel,
          { min: 0, max: WIP_CAP_LIMIT_MAX, step: 1, name: "wip_cap_limit" },
          t(($) => $.wip_cap.invalid, { max: WIP_CAP_LIMIT_MAX }),
          cap.limit === 0 && drafts.limit === undefined ? t(($) => $.wip_cap.off) : null,
        )}
        {wipCapOutrunsDecay(workspace.settings) ? (
          <p role="status" className="px-4 pb-3 text-caption text-warning">
            {t(($) => $.wip_cap.outruns_decay)}
          </p>
        ) : null}

        {!canEdit ? (
          <p className="px-4 py-3 text-caption text-muted-foreground">{t(($) => $.wip_cap.member_note)}</p>
        ) : dirty ? (
          <div className="flex items-center justify-end gap-3 px-4 py-3">
            <Button size="sm" disabled={saving} onClick={saveNumbers}>
              {t(($) => $.wip_cap.save)}
            </Button>
          </div>
        ) : null}
      </SettingsCard>
    </SettingsSection>
  );
}
