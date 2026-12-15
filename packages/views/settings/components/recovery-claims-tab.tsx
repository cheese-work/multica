"use client";

import { useMemo, useState } from "react";
import { useInfiniteQuery } from "@tanstack/react-query";
import { toast } from "sonner";
import { useWorkspaceId } from "@multica/core/hooks";
import { recoveryClaimsOptions, useReconcileRecoveryClaims, type RecoveryClaim } from "@multica/core/recovery-claims";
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
import { Button } from "@multica/ui/components/ui/button";
import { useT } from "../../i18n";
import { SettingsCard, SettingsSection, SettingsTab } from "./settings-layout";

const KNOWN_STATES = ["claimed", "submitted", "ambiguous"] as const;
type KnownState = (typeof KNOWN_STATES)[number];

function isKnownState(state: string): state is KnownState {
  return (KNOWN_STATES as readonly string[]).includes(state);
}

/** `1h 1m`, `5m 3s`, `42s`: the same units `multica recovery-claim list` prints. */
export function formatClaimAge(seconds: number): string {
  if (seconds >= 86_400) return `${Math.floor(seconds / 86_400)}d ${Math.floor((seconds % 86_400) / 3_600)}h`;
  if (seconds >= 3_600) return `${Math.floor(seconds / 3_600)}h ${Math.floor((seconds % 3_600) / 60)}m`;
  if (seconds >= 60) return `${Math.floor(seconds / 60)}m ${seconds % 60}s`;
  return `${Math.max(0, seconds)}s`;
}

type Target = { kind: "all" } | { kind: "one"; claim: RecoveryClaim };

/**
 * Open recovery claims: the rows that hold the workspace's paced retry slots.
 * Same data as `multica recovery-claim list`. An owner or admin can reconcile the
 * stale claims that have no live task; the server refuses a claim with live work
 * and records the write in the audit log.
 */
export function RecoveryClaimsTab() {
  const { t } = useT("settings");
  const wsId = useWorkspaceId();
  const { data, isError, refetch, hasNextPage, isFetchingNextPage, fetchNextPage } = useInfiniteQuery(
    recoveryClaimsOptions(wsId),
  );
  const claims = useMemo(() => data?.pages.flatMap((page) => page.claims) ?? [], [data]);
  const reconcile = useReconcileRecoveryClaims(wsId);
  const [target, setTarget] = useState<Target | null>(null);
  const reconcilable = claims.filter((c) => c.stale && !c.live);

  const confirm = async () => {
    if (!target) return;
    try {
      const result = await reconcile.mutateAsync(target.kind === "one" ? target.claim.id : undefined);
      toast.success(t(($) => $.recovery_claims.success, { count: result.reconciled }));
      if (result.more) toast.info(t(($) => $.recovery_claims.more_remaining));
      setTarget(null);
    } catch {
      toast.error(t(($) => $.recovery_claims.error));
    }
  };

  return (
    <SettingsTab
      title={t(($) => $.page.tabs.recovery_claims)}
      description={t(($) => $.recovery_claims.description)}
      actions={
        <Button
          type="button"
          size="sm"
          variant="outline"
          disabled={reconcilable.length === 0 && !hasNextPage}
          onClick={() => setTarget({ kind: "all" })}
        >
          {t(($) => $.recovery_claims.reconcile_all)}
        </Button>
      }
    >
      {isError && (
        <div role="alert" className="flex items-center justify-between gap-3 text-caption text-destructive">
          <span>{t(($) => $.recovery_claims.load_error)}</span>
          <Button type="button" size="sm" variant="outline" onClick={() => void refetch()}>
            {t(($) => $.recovery_claims.retry)}
          </Button>
        </div>
      )}
      <SettingsSection anchor="recovery-claims">
        {claims.length === 0 && !isError ? (
          <p className="text-body text-muted-foreground">{t(($) => $.recovery_claims.empty)}</p>
        ) : (
          <SettingsCard>
            <ClaimTable claims={claims} onReconcile={(claim) => setTarget({ kind: "one", claim })} />
          </SettingsCard>
        )}
        {hasNextPage && (
          <div className="flex justify-center">
            <Button type="button" size="sm" variant="outline" disabled={isFetchingNextPage} onClick={() => void fetchNextPage()}>
              {t(($) => $.recovery_claims.load_more)}
            </Button>
          </div>
        )}
      </SettingsSection>
      <AlertDialog open={target !== null} onOpenChange={(next) => !next && !reconcile.isPending && setTarget(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>{t(($) => $.recovery_claims.confirm_title)}</AlertDialogTitle>
            <AlertDialogDescription>{t(($) => $.recovery_claims.confirm_description)}</AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={reconcile.isPending}>{t(($) => $.recovery_claims.cancel)}</AlertDialogCancel>
            <AlertDialogAction variant="destructive" disabled={reconcile.isPending} onClick={() => void confirm()}>
              {reconcile.isPending ? t(($) => $.recovery_claims.working) : t(($) => $.recovery_claims.confirm)}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </SettingsTab>
  );
}

/** A state this client does not know yet renders as the server's own word. */
function ClaimState({ state }: { state: string }) {
  const { t } = useT("settings");
  if (!isKnownState(state)) return <>{state}</>;
  return <>{t(($) => $.recovery_claims.states[state])}</>;
}

function ClaimTable({ claims, onReconcile }: { claims: RecoveryClaim[]; onReconcile: (claim: RecoveryClaim) => void }) {
  const { t } = useT("settings");
  const none = t(($) => $.recovery_claims.none);
  return (
    <div className="overflow-x-auto">
      <table className="w-full text-left text-body">
        <thead className="text-caption text-muted-foreground">
          <tr>
            <th className="px-4 py-2 font-medium">{t(($) => $.recovery_claims.columns.state)}</th>
            <th className="px-4 py-2 font-medium">{t(($) => $.recovery_claims.columns.issue)}</th>
            <th className="px-4 py-2 font-medium">{t(($) => $.recovery_claims.columns.failed_task)}</th>
            <th className="px-4 py-2 font-medium">{t(($) => $.recovery_claims.columns.successor_task)}</th>
            <th className="px-4 py-2 font-medium">{t(($) => $.recovery_claims.columns.age)}</th>
            <th className="px-4 py-2 font-medium">{t(($) => $.recovery_claims.columns.slot)}</th>
            <th className="px-4 py-2 font-medium">{t(($) => $.recovery_claims.columns.status)}</th>
            <th className="px-4 py-2 font-medium">
              <span className="sr-only">{t(($) => $.recovery_claims.columns.actions)}</span>
            </th>
          </tr>
        </thead>
        <tbody className="divide-y divide-surface-border">
          {claims.map((c) => (
            <tr key={c.id}>
              <td className="px-4 py-2 font-medium">
                <ClaimState state={c.state} />
              </td>
              <td className="px-4 py-2 font-mono text-caption">{c.issue_id ?? none}</td>
              <td className="px-4 py-2 font-mono text-caption">{c.failed_task_id}</td>
              <td className="px-4 py-2 font-mono text-caption">{c.successor_task_id ?? none}</td>
              <td className="px-4 py-2 tabular-nums">{formatClaimAge(c.age_seconds)}</td>
              <td className="px-4 py-2">
                {c.paced ? t(($) => $.recovery_claims.slot.paced) : t(($) => $.recovery_claims.slot.exempt)}
              </td>
              <td className={`px-4 py-2 ${c.live ? "text-success" : c.stale ? "text-warning" : ""}`}>
                {c.live
                  ? t(($) => $.recovery_claims.status.live)
                  : c.stale
                    ? t(($) => $.recovery_claims.status.stale)
                    : t(($) => $.recovery_claims.status.fresh)}
              </td>
              <td className="px-4 py-2 text-right">
                {c.stale && !c.live && (
                  <Button
                    type="button"
                    size="sm"
                    variant="outline"
                    aria-label={t(($) => $.recovery_claims.reconcile_label, { id: c.id })}
                    onClick={() => onReconcile(c)}
                  >
                    {t(($) => $.recovery_claims.reconcile)}
                  </Button>
                )}
              </td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}
