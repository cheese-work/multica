"use client";

import type { Workspace } from "@multica/core/types";
import { useT } from "../../i18n";
import { SettingsRow } from "./settings-layout";

/**
 * CHE-12636: read-only. Shows the modes and thresholds the server enforces
 * for the runaway guard, run budget, weekly run guard and stop-loss, so the
 * page never reads "off" while a budget is refusing runs. Hidden when the
 * server predates the field.
 */
export function RunGuardsEffectiveRow({ workspace }: { workspace: Workspace }) {
  const { t } = useT("settings");
  const g = workspace.effective_run_guards;
  if (!g) return null;
  return (
    <SettingsRow
      anchor="run-guards-effective"
      label={t(($) => $.workspace.run_guards_effective_label)}
      description={t(($) => $.workspace.run_guards_effective_hint)}
    >
      <span className="text-label text-foreground" data-testid="run-guards-effective">
        {t(($) => $.workspace.run_guards_effective_value, {
          runaway: g.runaway_mode,
          runBudget: g.run_budget_mode,
          weekly: g.weekly_run_guard_mode,
          weeklyMax: g.weekly_max_runs,
          stopLoss: g.stop_loss_mode,
          stopLossRuns: g.stop_loss_runs,
          stopLossTokens: g.stop_loss_tokens,
        })}
      </span>
    </SettingsRow>
  );
}
