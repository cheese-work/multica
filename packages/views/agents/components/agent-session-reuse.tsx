"use client";

import { useQuery } from "@tanstack/react-query";
import { agentSessionReuseOptions } from "@multica/core/agents";
import { useWorkspaceId } from "@multica/core/hooks";
import { useT } from "../../i18n";

const WINDOW_HOURS = 48;

/**
 * Session-reuse hit/miss counts for one agent over the last 48 hours: how many
 * issue claims resumed the prior session, how many started fresh, and the same
 * split on a workflow-step change (CHE-12665). Renders nothing until at least
 * one decision is recorded, so it never competes with the run list.
 */
export function AgentSessionReuse({ agentId }: { agentId: string }) {
  const { t } = useT("agents");
  const wsId = useWorkspaceId();
  const { data } = useQuery(agentSessionReuseOptions(wsId, agentId, WINDOW_HOURS));
  if (!data) return null;
  if (data.total === 0) {
    return (
      <p className="text-caption text-muted-foreground">
        {t(($) => $.tab_body.activity.session_reuse_empty)}
      </p>
    );
  }
  const step = data.step_changed;
  return (
    <div data-testid="agent-session-reuse" className="grid grid-cols-3 gap-x-4">
      <Stat value={String(data.reused)} label={t(($) => $.tab_body.activity.session_reuse_reused)} />
      <Stat value={String(data.fresh)} label={t(($) => $.tab_body.activity.session_reuse_fresh)} />
      <Stat
        value={`${step.reused}/${step.total}`}
        label={t(($) => $.tab_body.activity.session_reuse_on_step_change)}
      />
    </div>
  );
}

function Stat({ value, label }: { value: string; label: string }) {
  return (
    <div className="min-w-0">
      <div className="text-title font-semibold tabular-nums text-foreground">{value}</div>
      <div className="truncate text-micro text-muted-foreground">{label}</div>
    </div>
  );
}
