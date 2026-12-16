"use client";

import { useQuery } from "@tanstack/react-query";
import { toast } from "sonner";
import { errorCode } from "@multica/core/api";
import { useWorkspaceId } from "@multica/core/hooks";
import { useResumeWipParkedIssue } from "@multica/core/issues/mutations";
import type { AgentWip, Issue, IssueWip } from "@multica/core/types";
import { agentListOptions } from "@multica/core/workspace/queries";
import { Badge } from "@multica/ui/components/ui/badge";
import { Button } from "@multica/ui/components/ui/button";
import { cn } from "@multica/ui/lib/utils";
import { useT, useTimeAgo } from "../../i18n";
import { useStatusLabel } from "../utils/status-label";

// CHE-12945: the web half of per-owner Finish-First WIP. The server read model
// (CHE-13096) puts `wip` on the agent and on the issue; absent means "not
// loaded", so nothing here renders for an absent value.

const BADGE_CLASS = "border-warning/40 bg-warning/10 text-foreground";

/** `WIP n/L` of an owner against the workspace limit. Renders nothing while the cap is off. */
export function AgentWipChip({ wip, className }: { wip?: AgentWip | null; className?: string }) {
  const { t } = useT("issues");
  if (!wip || !wip.enabled || wip.limit <= 0) return null;
  const full = wip.count >= wip.limit;
  return (
    <Badge
      variant="outline"
      data-wip="chip"
      data-full={full || undefined}
      title={t(($) => $.wip.chip_title, { used: wip.count, limit: wip.limit })}
      aria-label={t(($) => $.wip.chip_title, { used: wip.count, limit: wip.limit })}
      className={cn("tabular-nums", full && "border-warning/40 bg-warning/10", className)}
    >
      {t(($) => $.wip.chip, { used: wip.count, limit: wip.limit })}
    </Badge>
  );
}

/** The same chip, looked up by agent id: board cards and rows only carry the id. */
export function AgentWipChipById({ agentId, className }: { agentId: string; className?: string }) {
  const wsId = useWorkspaceId();
  const { data: agents = [] } = useQuery(agentListOptions(wsId));
  const agent = agents.find((a) => a.id === agentId);
  return agent ? <AgentWipChip wip={agent.wip} className={className} /> : null;
}

function useOwnerWip(ownerId: string | null | undefined): AgentWip | undefined {
  const wsId = useWorkspaceId();
  const { data: agents = [] } = useQuery({ ...agentListOptions(wsId), enabled: !!ownerId });
  return ownerId ? agents.find((a) => a.id === ownerId)?.wip : undefined;
}

const absolute = (iso: string) => {
  const date = new Date(iso);
  return Number.isNaN(date.getTime()) ? iso : date.toLocaleString();
};

/** `Held: owner WIP full (n/L) since …` on a `todo` issue whose queued run the cap is holding. */
export function WipHeldBadge({ wip, className }: { wip: IssueWip | undefined; className?: string }) {
  const { t } = useT("issues");
  const timeAgo = useTimeAgo();
  const hold = wip?.hold;
  const live = useOwnerWip(hold?.scope === "owner" ? hold.owner_id : null);
  if (!hold) return null;
  // The owner's live count is what holds the run now; the hold's own numbers
  // are the cap's at the time it was stamped.
  const count = live?.enabled ? live.count : hold.in_flight;
  const limit = live?.enabled ? live.limit : hold.limit;
  const time = timeAgo(hold.since);
  const scope = hold.scope === "project" ? "project" : "owner";
  const text =
    count === undefined || limit === undefined
      ? t(($) => $.wip[`held_${scope}_unnumbered`], { time })
      : t(($) => $.wip[`held_${scope}`], { used: count, limit, time });
  return (
    <Badge
      variant="outline"
      data-wip="held"
      title={absolute(hold.since)}
      className={cn(BADGE_CLASS, className)}
    >
      {text}
    </Badge>
  );
}

/** `Parked by decay` on an issue the stale-WIP sweep moved back to backlog. */
export function WipParkedBadge({ wip, className }: { wip: IssueWip | undefined; className?: string }) {
  const { t } = useT("issues");
  const parked = wip?.parked;
  if (!parked) return null;
  return (
    <Badge
      variant="outline"
      data-wip="parked"
      title={absolute(parked.parked_at)}
      className={cn(BADGE_CLASS, className)}
    >
      {t(($) => $.wip.parked_badge)}
    </Badge>
  );
}

/** Both badges for a card or a row; renders nothing for an issue with no WIP state. */
export function IssueWipBadges({ issue, className }: { issue: Pick<Issue, "wip">; className?: string }) {
  if (!issue.wip?.hold && !issue.wip?.parked) return null;
  return (
    <span className={cn("inline-flex flex-wrap items-center gap-1", className)}>
      <WipHeldBadge wip={issue.wip} />
      <WipParkedBadge wip={issue.wip} />
    </span>
  );
}

/**
 * The detail page's WIP strip: the held and parked badges, why the issue was
 * parked, and the resume action. A resume is a start, so it counts against the
 * owner's limit; the server refuses it at the limit and when the issue moved.
 */
export function IssueWipNotice({ issue, canResume }: { issue: Pick<Issue, "id" | "wip">; canResume: boolean }) {
  const { t } = useT("issues");
  const wsId = useWorkspaceId();
  const statusLabel = useStatusLabel(wsId);
  const resume = useResumeWipParkedIssue();
  const { hold, parked } = issue.wip ?? { hold: null, parked: null };
  if (!hold && !parked) return null;

  const onResume = () =>
    resume.mutate(issue.id, {
      onSuccess: () => toast.success(t(($) => $.wip.resume_done)),
      onError: (error) => {
        const code = errorCode(error);
        toast.error(
          code === "wip_full"
            ? t(($) => $.wip.resume_wip_full)
            : code === "not_parked"
              ? t(($) => $.wip.resume_not_parked)
              : error instanceof Error && error.message
                ? error.message
                : t(($) => $.wip.resume_failed),
        );
      },
    });

  return (
    <div
      role="status"
      data-wip="notice"
      className="mb-4 flex flex-wrap items-center gap-x-3 gap-y-2 rounded-lg border bg-muted/40 px-3 py-2 text-caption"
    >
      <WipHeldBadge wip={issue.wip} />
      <WipParkedBadge wip={issue.wip} />
      {parked ? (
        <span className="min-w-0 flex-1 text-muted-foreground">
          {parked.idle_since && parked.ttl_hours !== null
            ? t(($) => $.wip.parked_detail, {
                from: statusLabel(parked.from),
                idle: absolute(parked.idle_since),
                hours: parked.ttl_hours,
              })
            : t(($) => $.wip.parked_detail_short, { from: statusLabel(parked.from) })}
        </span>
      ) : null}
      {parked && canResume ? (
        <Button size="xs" variant="outline" disabled={resume.isPending} onClick={onResume}>
          {t(($) => $.wip.resume)}
        </Button>
      ) : null}
    </div>
  );
}
