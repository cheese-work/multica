"use client";

import { useState } from "react";
import { useInfiniteQuery, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@multica/ui/components/ui/alert-dialog";
import { api } from "@multica/core/api";
import { useCurrentMember } from "@multica/core/permissions";
import type { OpenDecisionScope } from "@multica/core/types";
import { Button } from "@multica/ui/components/ui/button";
import { Popover, PopoverContent, PopoverTrigger } from "@multica/ui/components/ui/popover";
import { AlertCircle } from "@multica/ui/icons";
import { useWorkspaceId } from "@multica/core/hooks";
import { issueRouteRef, paths, useWorkspaceSlug } from "@multica/core/paths";
import { chatKeys, delegatedDecisionsOptions, openDecisionCountsOptions, openDecisionRequestsOptions } from "@multica/core/chat/queries";
import { useT } from "../../i18n";
import { AppLink } from "../../navigation";
import { decisionHeadline } from "./needs-you-list";

/**
 * "N decisions need you" in the DM header, next to "Scheduled". A button, not
 * a link: opening it only shows the list; a row is what navigates, to the DM
 * message that holds the card. Hidden while nothing is open.
 */
export function OpenDecisionsBadge() {
  const wsId = useWorkspaceId();
  const slug = useWorkspaceSlug();
  const { t } = useT("chat");
  const qc = useQueryClient();
  const [scope, setScope] = useState<OpenDecisionScope>("active");
  const [confirming, setConfirming] = useState(false);
  // Human / CHE-584 cards need a person; delegated asks went to the leader agent and are read-only here.
  // Until a tab is chosen, the view opens on the leader list when no human card is waiting.
  const [chosenSource, setSource] = useState<"human" | "leader" | null>(null);
  const { role } = useCurrentMember(wsId);
  const canArchive = role === "owner" || role === "admin";
  // The badge always counts the active scope; the tabs only change what the popover lists.
  const { data: activeData } = useQuery(openDecisionRequestsOptions(wsId, "active"));
  const { data: listed } = useQuery(openDecisionRequestsOptions(wsId, scope));
  const { data: counts } = useQuery(openDecisionCountsOptions(wsId));
  // Unloaded counts count as waiting, so the leader list is not fetched before the human tab is ruled out.
  const humanWaiting = !activeData || !counts || activeData.length + counts.paused_parked > 0;
  const source = chosenSource ?? (humanWaiting ? "human" : "leader");
  const delegatedQuery = useInfiniteQuery({ ...delegatedDecisionsOptions(wsId), enabled: !!wsId && source === "leader" });
  const delegated = delegatedQuery.data?.pages.flat();
  const preview = useQuery({
    queryKey: [...chatKeys.openDecisions(wsId), "archive-preview"],
    queryFn: () => api.archiveStaleDecisions({ scope: "paused_parked", dryRun: true }),
    enabled: confirming,
    staleTime: 0,
    gcTime: 0,
  });
  const archive = useMutation({
    mutationFn: () => api.archiveStaleDecisions({ scope: "paused_parked", expectedIds: preview.data?.ids ?? [] }),
    onSuccess: () => qc.invalidateQueries({ queryKey: chatKeys.openDecisions(wsId) }),
    onError: () => {
      toast.error(t(($) => $.needs_you.archive.failed));
      // The stale set may have changed: show the new count before another confirm.
      void preview.refetch();
    },
  });
  // Stay reachable when nothing is active but stale cards remain, so they can still be viewed and archived.
  const activeCount = activeData?.length ?? 0;
  const delegatedRecent = counts?.delegated ?? 0;
  if (!slug || (!activeCount && !counts?.paused_parked && !delegatedRecent)) return null;
  const chipCount = activeCount > 0 || !delegatedRecent ? activeCount : delegatedRecent;
  const chipLabel =
    activeCount > 0 || !delegatedRecent
      ? t(($) => $.needs_you.chip, { count: activeCount })
      : t(($) => $.needs_you.source.chip_delegated, { count: delegatedRecent });
  const requests = [...(listed ?? [])].sort((a, b) => Date.parse(a.created_at) - Date.parse(b.created_at));
  return (
    <Popover>
      <PopoverTrigger
        render={
          <Button
            variant="outline"
            size="sm"
            className="shrink-0 border-warning/40 bg-warning/10 text-warning"
            data-testid="open-decisions-badge"
            aria-label={chipLabel}
          />
        }
      >
        {/* Narrow containers show a count pill; the full sentence stays the accessible name. */}
        <span
          data-testid="open-decisions-badge-compact"
          aria-hidden="true"
          className="inline-flex items-center gap-1 tabular-nums @5xl:hidden"
        >
          <AlertCircle className="size-3.5" />
          {chipCount}
        </span>
        <span className="hidden @5xl:inline">
          {chipLabel}
        </span>
      </PopoverTrigger>
      <PopoverContent align="end" className="w-80">
        <div className="text-caption font-medium text-muted-foreground">{t(($) => $.needs_you.decisions)}</div>
        <div role="tablist" aria-label={t(($) => $.needs_you.source.label)} className="my-1 flex gap-1">
          {(["human", "leader"] as const).map((key) => (
            <Button
              key={key}
              role="tab"
              aria-selected={source === key}
              variant={source === key ? "secondary" : "ghost"}
              size="xs"
              onClick={() => setSource(key)}
            >
              {t(($) => $.needs_you.source[key])}
            </Button>
          ))}
        </div>
        {source === "leader" ? (
          <ul className="flex max-h-64 flex-col overflow-y-auto" data-testid="delegated-decisions">
            {(delegated ?? []).length === 0 && (
              <li className="px-2 py-2 text-caption text-muted-foreground">{t(($) => $.needs_you.source.empty)}</li>
            )}
            {(delegated ?? []).map((item) => {
              const issue = paths.workspace(slug).issueDetail(issueRouteRef({ id: item.issue_id, identifier: item.issue_identifier }));
              return (
                <li key={item.id}>
                  <AppLink
                    href={item.source_comment_id ? `${issue}#comment-${item.source_comment_id}` : issue}
                    className="flex min-h-11 flex-col gap-1 rounded-md px-2 py-2 text-caption outline-none hover:bg-accent/50 focus-visible:ring-1 focus-visible:ring-ring"
                  >
                    <span className="flex items-center gap-2 text-muted-foreground">
                      <span className="font-medium text-foreground">{item.issue_identifier}</span>
                      <span className="min-w-0 flex-1 truncate">
                        {t(($) => $.needs_you.source.handled_by, { name: item.leader_agent_name || item.leader_agent_id })}
                      </span>
                    </span>
                    <span className="line-clamp-2 font-medium">{decisionHeadline(item.ask, item.issue_identifier)}</span>
                  </AppLink>
                </li>
              );
            })}
            {delegatedQuery.hasNextPage && (
              <li>
                <Button
                  variant="ghost"
                  size="xs"
                  className="w-full"
                  disabled={delegatedQuery.isFetchingNextPage}
                  onClick={() => void delegatedQuery.fetchNextPage()}
                >
                  {t(($) => $.needs_you.source.load_more)}
                </Button>
              </li>
            )}
          </ul>
        ) : (
        <>
        <div role="tablist" className="my-1 flex gap-1">
          {(["active", "paused_parked", "all"] as const).map((key) => (
            <Button
              key={key}
              role="tab"
              aria-selected={scope === key}
              variant={scope === key ? "secondary" : "ghost"}
              size="xs"
              onClick={() => setScope(key)}
            >
              {t(($) => $.needs_you.scope[key])}
              {counts ? ` (${counts[key === "all" ? "total" : key]})` : ""}
            </Button>
          ))}
        </div>
        <ul className="flex max-h-64 flex-col overflow-y-auto">
          {requests.map((request) => {
            const params = new URLSearchParams({ session: request.chat_session_id });
            if (request.message_id) params.set("message", request.message_id);
            return (
              <li key={request.id}>
                <AppLink
                  href={`${paths.workspace(slug).chat()}?${params}`}
                  className="flex min-h-11 flex-col gap-1 rounded-md px-2 py-2 text-caption outline-none hover:bg-accent/50 focus-visible:ring-1 focus-visible:ring-ring"
                >
                  <span className="flex items-center gap-2 text-muted-foreground">
                    <span className="font-medium text-foreground">{request.issue_identifier}</span>
                    <span className="min-w-0 flex-1 truncate">{request.asking_agent_name || request.asking_agent_id}</span>
                  </span>
                  <span className="line-clamp-2 font-medium">{decisionHeadline(request.ask, request.issue_identifier)}</span>
                </AppLink>
              </li>
            );
          })}
        </ul>
        </>
        )}
        {source === "human" && canArchive && scope === "paused_parked" && (counts?.paused_parked ?? 0) > 0 && (
          <Button variant="outline" size="sm" className="mt-2 w-full" onClick={() => setConfirming(true)}>
            {t(($) => $.needs_you.archive.button)}
          </Button>
        )}
        <AlertDialog open={confirming} onOpenChange={setConfirming}>
          <AlertDialogContent>
            <AlertDialogHeader>
              <AlertDialogTitle>{t(($) => $.needs_you.archive.title)}</AlertDialogTitle>
              <AlertDialogDescription>
                {preview.data
                  ? preview.data.count > 0
                    ? t(($) => $.needs_you.archive.body, { count: preview.data.count })
                    : t(($) => $.needs_you.archive.none)
                  : "…"}
              </AlertDialogDescription>
            </AlertDialogHeader>
            <AlertDialogFooter>
              <AlertDialogCancel>{t(($) => $.needs_you.archive.cancel)}</AlertDialogCancel>
              <AlertDialogAction
                disabled={!preview.data?.count || archive.isPending}
                onClick={() => archive.mutateAsync().then(() => setConfirming(false), () => undefined)}
              >
                {t(($) => $.needs_you.archive.confirm, { count: preview.data?.count ?? 0 })}
              </AlertDialogAction>
            </AlertDialogFooter>
          </AlertDialogContent>
        </AlertDialog>
      </PopoverContent>
    </Popover>
  );
}
