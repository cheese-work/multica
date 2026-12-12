"use client";

import { useMemo } from "react";
import { useQuery } from "@tanstack/react-query";
import { ActorAvatar } from "@multica/ui/components/common/actor-avatar";
import { Button } from "@multica/ui/components/ui/button";
import {
  HoverCard,
  HoverCardContent,
  HoverCardTrigger,
} from "@multica/ui/components/ui/hover-card";
import { useWorkspaceId } from "@multica/core/hooks";
import { agentTaskSnapshotOptions } from "@multica/core/agents";
import { useActorName } from "@multica/core/workspace/hooks";
import type {
  AgentTask,
  WorkingAgentBreakdownEntry,
  WorkingAgentSummary,
} from "@multica/core/types";
import { AgentAvatarStack } from "../../agents/components/agent-avatar-stack";
import {
  collapseWorkingAgentsWithSnapshot,
  type WorkingExecutionUnit,
} from "../surface/execution-actors";
import { useT } from "../../i18n";

const EMPTY_SNAPSHOT: AgentTask[] = [];

/** Shown for a field the server could not resolve. Never guess a host. */
const UNKNOWN_FIELD = "—";

function orUnknown(value: string): string {
  return value.trim() === "" ? UNKNOWN_FIELD : value;
}

/**
 * Where an agent's active runs execute: `host · model · preset`, one line per
 * distinct tuple. A single tuple needs no `×N` (the row above already says how
 * many runs); several tuples each show their own count so a split across
 * hosts, models or presets reads at a glance. Renders nothing when the server
 * sent no breakdown, e.g. an older deploy.
 */
export function WorkingAgentBreakdownLines({
  breakdown,
}: {
  breakdown: readonly WorkingAgentBreakdownEntry[] | undefined;
}) {
  const { t } = useT("issues");
  if (!breakdown || breakdown.length === 0) return null;
  const showCount = breakdown.length > 1;
  return (
    <div className="flex flex-col gap-0.5 pl-7" data-testid="working-agent-breakdown">
      {breakdown.map((entry) => {
        // Host falls back to the runtime's name before giving up: a runtime
        // without device info is still a place the run executes.
        const host = orUnknown(entry.host_name.trim() || entry.runtime_name.trim());
        const model = orUnknown(entry.model);
        const preset = orUnknown(entry.preset_name);
        const title = t(($) => $.agent_activity.breakdown_title, {
          host,
          runtime: orUnknown(entry.runtime_name),
          model,
          preset,
        });
        return (
          <div
            key={[entry.host_name, entry.runtime_name, entry.model, entry.preset_name].join("\u0000")}
            className="flex items-center gap-2 text-micro text-muted-foreground"
          >
            <span className="min-w-0 flex-1 truncate" title={title}>
              {[host, model, preset].join(" · ")}
            </span>
            {showCount ? (
              <span className="shrink-0 tabular-nums">×{entry.count}</span>
            ) : null}
          </div>
        );
      })}
    </div>
  );
}

export function useWorkingExecutionUnits(
  agents: readonly WorkingAgentSummary[] | undefined,
): WorkingExecutionUnit[] | undefined {
  const wsId = useWorkspaceId();
  const { hasActor } = useActorName();
  const { data: snapshot = EMPTY_SNAPSHOT } = useQuery({
    ...agentTaskSnapshotOptions(wsId),
    enabled: Boolean(wsId) && (agents?.length ?? 0) > 0,
  });
  const isKnownSquad = useMemo(
    () => (hasActor ? (id: string) => hasActor("squad", id) !== false : null),
    [hasActor],
  );
  return useMemo(() => {
    if (agents === undefined) return undefined;
    return collapseWorkingAgentsWithSnapshot(agents, snapshot, isKnownSquad);
  }, [agents, snapshot, isKnownSquad]);
}

interface WorkspaceAgentWorkingChipProps {
  value: boolean;
  onToggle: () => void;
  /** Agents working inside the surface this header belongs to, already narrowed
   *  by its scope and every active filter. `undefined` = not resolved yet. */
  agents: readonly WorkingAgentSummary[] | undefined;
  /** Avatars and the number only, for a header that has run out of room. */
  compact?: boolean;
}

/** What the projection says about activity in this surface. `unknown` is a
 *  first-class case, not a synonym for `none`. */
export type ChipActivity = "unknown" | "none" | "some";

export function chipActivity(
  agents: readonly WorkingAgentSummary[] | undefined,
): ChipActivity {
  if (agents === undefined) return "unknown";
  return agents.length > 0 ? "some" : "none";
}

/**
 * Which colour tier the chip wears, and the only classes allowed alongside
 * it. Activity uses a tint, the active filter uses the filled brand tier,
 * and an idle surface stays neutral.
 *
 * The muted text on the neutral tier is what reads as "nothing is happening
 * here", so an unresolved projection gets the neutral tier WITHOUT it: we do
 * not yet know whether the surface is idle, and dimming it would claim so.
 */
export function chipAppearance(
  value: boolean,
  activity: ChipActivity,
): { variant: "brand" | "brandSubtle" | "outline"; className: string } {
  const layout = "h-8 px-2 md:h-7 md:px-2.5";
  if (value) return { variant: "brand", className: layout };
  if (activity === "some") return { variant: "brandSubtle", className: layout };
  if (activity === "unknown") return { variant: "outline", className: layout };
  return { variant: "outline", className: `${layout} text-muted-foreground` };
}

/**
 * Hover body for every surface that reads a working-agents projection — the
 * surface filter chip here and the sub-issues header chip on issue detail.
 * Shared so a narrowed read and an unnarrowed one describe activity the same
 * way; the only difference between the two is the projection's scope.
 *
 * Identity comes from the workspace agent directory rather than the payload:
 * the surface projection is a facet of ids and counts, and resolving names
 * here keeps one definition of an agent's name/avatar across both callers.
 *
 * Three distinct states, and the first two must never collapse into each other:
 * `undefined` = the projection has not resolved, `[]` = it resolved and this
 * surface really has nobody working, a non-empty list = the roster. Rendering
 * the empty sentence for an unresolved projection would assert "no agents
 * working right now" on no evidence — the same class of unearned claim the chip
 * count itself had (MUL-5525).
 */
export function WorkingAgentsHoverContent({
  agents,
  units: unitsProp,
}: {
  agents: readonly WorkingAgentSummary[] | undefined;
  units?: readonly WorkingExecutionUnit[] | undefined;
}) {
  const { t } = useT("issues");
  const { getActorName, getActorInitials, getActorAvatarUrl } = useActorName();
  const derivedUnits = useWorkingExecutionUnits(unitsProp === undefined ? agents : undefined);
  const units = unitsProp ?? derivedUnits;

  if (units === undefined) {
    return (
      <p className="text-caption text-muted-foreground">
        {t(($) => $.agent_activity.unknown_hover)}
      </p>
    );
  }

  if (units.length === 0) {
    return (
      <p className="text-caption text-muted-foreground">
        {t(($) => $.agent_activity.empty_hover)}
      </p>
    );
  }

  // Same unit as each row's count, so the total reads down the same column.
  const totalRuns = units.reduce(
    (sum, unit) => sum + unit.runningTaskCount,
    0,
  );

  return (
    <div className="flex flex-col gap-2">
      <div className="flex items-center justify-between gap-2 text-caption font-medium text-muted-foreground">
        <span className="min-w-0 truncate">
          {t(($) => $.agent_activity.hover_header, { count: units.length })}
        </span>
        <span className="shrink-0 tabular-nums">
          {t(($) => $.agent_activity.tasks_count, { count: totalRuns })}
        </span>
      </div>
      <div className="flex flex-col gap-1.5">
        {units.map((unit) => {
          const memberNames =
            unit.type === "squad" && unit.memberAgentIds.length > 0
              ? unit.memberAgentIds
                  .map((id) => getActorName("agent", id))
                  .join("、")
              : null;
          return (
            <div key={`${unit.type}:${unit.id}`} className="flex flex-col gap-0.5">
              <div className="flex items-center gap-2 text-caption">
                <ActorAvatar
                  name={getActorName(unit.type, unit.id)}
                  initials={getActorInitials(unit.type, unit.id)}
                  avatarUrl={getActorAvatarUrl(unit.type, unit.id) ?? undefined}
                  isAgent={unit.type === "agent"}
                  isSquad={unit.type === "squad"}
                  size="sm"
                />
                <span className="min-w-0 flex-1 truncate">
                  <span className="font-medium">{getActorName(unit.type, unit.id)}</span>
                  {memberNames ? (
                    <span className="ml-1 text-muted-foreground">({memberNames})</span>
                  ) : null}
                </span>
                <span className="shrink-0 tabular-nums text-muted-foreground">
                  {t(($) => $.agent_activity.tasks_count, {
                    count: unit.runningTaskCount,
                  })}
                </span>
              </div>
              <WorkingAgentBreakdownLines breakdown={unit.breakdown} />
            </div>
          );
        })}
      </div>
    </div>
  );
}

/**
 * Agents-working filter chip for an issue surface header.
 *
 * The number IS the post-click row count's authority: it counts the agents
 * working on rows this surface's scope AND active filters would show, resolved
 * by the surface controller from the server-side `working_agents` facet — the
 * same compiled query the rows come from. Before MUL-5525 it ran its own
 * workspace-wide `/api/working-agents` read, so on a project page it could
 * advertise agents working nowhere near that project and open an empty list.
 *
 * `agents === undefined` means the projection has not resolved. Every surface of
 * the chip then stays indeterminate — label, compact number, colour tier and
 * hover body alike — because "0" and "not known yet" are different claims and
 * the reader cannot tell them apart once one of them is rendered as the other.
 *
 * Clicking only toggles view state; the controller turns the running-issue set
 * into the query's `working_issue_ids` filter.
 */
export function WorkspaceAgentWorkingChip({
  value,
  onToggle,
  agents,
  compact = false,
}: WorkspaceAgentWorkingChipProps) {
  const { t } = useT("issues");
  const units = useWorkingExecutionUnits(agents);
  const activity = chipActivity(agents);
  const agentIds = agents?.map((agent) => agent.id) ?? [];
  const actors = units?.map(({ type, id }) => ({ type, id })) ?? [];
  const count = units?.length ?? 0;
  const label =
    activity === "unknown"
      ? t(($) => $.agent_activity.chip_agents_working_unknown)
      : t(($) => $.agent_activity.chip_agents_working, { count });
  const appearance = chipAppearance(value, activity);

  const trigger = (
    <Button
      variant={appearance.variant}
      size="sm"
      className={appearance.className}
      onClick={onToggle}
      aria-pressed={value}
      aria-label={label}
    >
      {activity === "some" && (
        <AgentAvatarStack agentIds={agentIds} actors={actors} size="sm" max={3} />
      )}
      <span className={compact ? "tabular-nums" : "tabular-nums md:hidden @max-3xl/issue-header:inline"}>
        {activity === "unknown" ? "—" : count}
      </span>
      {!compact && (
        <span className="hidden tabular-nums md:inline @max-3xl/issue-header:hidden">{label}</span>
      )}
    </Button>
  );

  return (
    <HoverCard>
      <HoverCardTrigger render={trigger} />
      <HoverCardContent align="end" className="w-80">
        <WorkingAgentsHoverContent agents={agents} units={units} />
      </HoverCardContent>
    </HoverCard>
  );
}
