"use client";

import { useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import { api } from "@multica/core/api";
import type { Workspace } from "@multica/core/types";
import { workspaceKeys } from "@multica/core/workspace/queries";
import {
  PLAN_REVIEW_MAX_ROUNDS_MAX,
  PLAN_REVIEW_MAX_ROUNDS_MIN,
  isValidPlanReviewMaxRounds,
  readPlanReviewMaxRounds,
} from "@multica/core/workspace/plan-review";
import { Button } from "@multica/ui/components/ui/button";
import { Input } from "@multica/ui/components/ui/input";
import { useT } from "../../i18n";
import { SettingsCard, SettingsRow, SettingsSection } from "./settings-layout";

/**
 * CHE-12321: writes `settings.plan_review.max_rounds`, the number of CHANGES
 * rounds a plan, design or spec issue gets. Owners and admins edit; members see
 * the saved value read-only.
 */
export function PlanReviewSection({ workspace, canEdit }: { workspace: Workspace; canEdit: boolean }) {
  const { t } = useT("settings");
  const qc = useQueryClient();
  const saved = readPlanReviewMaxRounds(workspace.settings);
  const [draft, setDraft] = useState<string | null>(null);
  const [saving, setSaving] = useState(false);

  const text = draft ?? String(saved);
  const value = Number(text);
  const invalid = draft !== null && (text.trim() === "" || !isValidPlanReviewMaxRounds(value));
  const dirty = draft !== null && !invalid && value !== saved;
  const label = t(($) => $.plan_review.max_rounds_label);

  const save = async () => {
    setSaving(true);
    try {
      // settings is replaced as one object: send the others back untouched.
      const updated = await api.updateWorkspace(workspace.id, {
        settings: { ...workspace.settings, plan_review: { max_rounds: value } },
      });
      qc.setQueryData(workspaceKeys.list(), (old: Workspace[] | undefined) =>
        old?.map((ws) => (ws.id === updated.id ? updated : ws)),
      );
      setDraft(null);
      toast.success(t(($) => $.plan_review.saved));
    } catch (error) {
      toast.error(error instanceof Error ? error.message : t(($) => $.plan_review.save_failed));
    } finally {
      setSaving(false);
    }
  };

  return (
    <SettingsSection title={t(($) => $.plan_review.title)} description={t(($) => $.plan_review.description)}>
      <SettingsCard>
        <SettingsRow label={label} size="code">
          <Input
            type="number"
            inputMode="numeric"
            min={PLAN_REVIEW_MAX_ROUNDS_MIN}
            max={PLAN_REVIEW_MAX_ROUNDS_MAX}
            step={1}
            name="plan_review_max_rounds"
            aria-label={label}
            aria-invalid={invalid || undefined}
            value={text}
            onChange={(event) => setDraft(event.target.value)}
            disabled={!canEdit}
          />
          {invalid ? (
            <p className="mt-1 text-caption text-destructive">{t(($) => $.plan_review.invalid)}</p>
          ) : null}
        </SettingsRow>
        {!canEdit ? (
          <p className="px-4 py-3 text-caption text-muted-foreground">
            {t(($) => $.plan_review.member_note)}
          </p>
        ) : dirty ? (
          <div className="flex items-center justify-end gap-3 px-4 py-3">
            <Button size="sm" disabled={saving} onClick={() => void save()}>
              {t(($) => $.plan_review.save)}
            </Button>
          </div>
        ) : null}
      </SettingsCard>
    </SettingsSection>
  );
}
