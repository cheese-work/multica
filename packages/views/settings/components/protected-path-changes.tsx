"use client";

import { useEffect, useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useWorkspaceId } from "@multica/core/hooks";
import {
  ProtectedPathChangeClosed,
  ProtectedPathPasskeyCancelled,
  approveProtectedPathChange,
  pendingProtectedPathChangesOptions,
  protectedPathChangeKeys,
  rejectProtectedPathChange,
} from "@multica/core/guard/protected-path-change";
import type { ProtectedPathPolicyChange } from "@multica/core/api/passkey-schema";
import { Button } from "@multica/ui/components/ui/button";
import { useT } from "../../i18n";

type Phase =
  | { kind: "idle" }
  | { kind: "busy" }
  | { kind: "applied" }
  | { kind: "rejected" }
  | { kind: "cancelled" }
  | { kind: "closed"; status: string }
  | { kind: "error"; message: string };

/**
 * Protected-path policy changes the command line opened (`multica guard
 * protected-paths set|add|remove|reset`). The command cannot sign a passkey, so
 * it waits here: the owner reads the exact change, then signs or rejects it.
 * A card stays after it settles so the person sees how it ended.
 */
export function ProtectedPathChanges() {
  const wsId = useWorkspaceId();
  const { t } = useT("settings");
  const { data, isError } = useQuery(pendingProtectedPathChangesOptions(wsId));
  const [seen, setSeen] = useState<ProtectedPathPolicyChange[]>([]);
  useEffect(() => {
    if (!data) return;
    setSeen((old) => [...data, ...old.filter((c) => !data.some((d) => d.id === c.id))]);
  }, [data]);
  if (seen.length === 0) {
    return isError ? <p role="alert" className="text-caption text-destructive">{t(($) => $.guard.change_load_error)}</p> : null;
  }
  return (
    <section aria-labelledby="protected-path-changes-title" className="space-y-3 rounded-md border border-surface-border bg-muted/40 p-4">
      <ChangesHeading />
      <ul className="space-y-3">
        {seen.map((change) => (
          <ChangeCard key={change.id} change={change} />
        ))}
      </ul>
    </section>
  );
}

function ChangesHeading() {
  const { t } = useT("settings");
  return (
    <div className="space-y-1">
      <h3 id="protected-path-changes-title" className="text-label font-medium">
        {t(($) => $.guard.change_title)}
      </h3>
      <p className="text-caption text-muted-foreground">{t(($) => $.guard.change_intro)}</p>
    </div>
  );
}

function ChangeCard({ change }: { change: ProtectedPathPolicyChange }) {
  const { t } = useT("settings");
  const wsId = useWorkspaceId();
  const qc = useQueryClient();
  const [phase, setPhase] = useState<Phase>({ kind: "idle" });
  const busy = phase.kind === "busy";
  const done = phase.kind !== "idle" && phase.kind !== "busy" && phase.kind !== "error" && phase.kind !== "cancelled";
  const settle = () => qc.invalidateQueries({ queryKey: protectedPathChangeKeys.pending(wsId) });

  const run = async (action: () => Promise<unknown>, ok: Phase) => {
    setPhase({ kind: "busy" });
    try {
      await action();
      setPhase(ok);
    } catch (error) {
      if (error instanceof ProtectedPathPasskeyCancelled) setPhase({ kind: "cancelled" });
      else if (error instanceof ProtectedPathChangeClosed) setPhase({ kind: "closed", status: error.status });
      else setPhase({ kind: "error", message: error instanceof Error ? error.message : String(error) });
    } finally {
      void settle();
    }
  };

  return (
    <li className="space-y-2 rounded-md border border-surface-border bg-card p-3 text-label">
      <p className="break-words font-medium">
        {change.delete ? t(($) => $.guard.change_remove, { name: change.name }) : t(($) => $.guard.change_replace, { name: change.name })}
      </p>
      {!change.delete && (
        <ul className="space-y-1 font-mono text-caption">
          {(change.patterns ?? []).map((pattern) => (
            <li key={pattern} className="break-all">
              {pattern}
            </li>
          ))}
        </ul>
      )}
      {phase.kind === "busy" && <p role="status" className="text-caption text-muted-foreground">{t(($) => $.guard.change_signing)}</p>}
      {phase.kind === "applied" && <p role="status" className="text-caption text-success">{t(($) => $.guard.change_applied)}</p>}
      {phase.kind === "rejected" && <p role="status" className="text-caption text-muted-foreground">{t(($) => $.guard.change_rejected)}</p>}
      {phase.kind === "cancelled" && <p role="status" className="text-caption text-destructive">{t(($) => $.guard.change_cancelled)}</p>}
      {phase.kind === "closed" && (
        <p role="alert" className="text-caption text-destructive">
          {phase.status === "stale" ? t(($) => $.guard.change_stale) : t(($) => $.guard.change_closed, { status: phase.status })}
        </p>
      )}
      {phase.kind === "error" && <p role="alert" className="text-caption text-destructive">{t(($) => $.guard.change_failed, { reason: phase.message })}</p>}
      {!done && (
        <div className="flex flex-wrap gap-2">
          <Button type="button" size="sm" className="min-h-11 md:min-h-0" disabled={busy} onClick={() => void run(() => approveProtectedPathChange(wsId, change.id), { kind: "applied" })}>
            {t(($) => $.guard.change_sign)}
          </Button>
          <Button type="button" size="sm" variant="outline" className="min-h-11 md:min-h-0" disabled={busy} onClick={() => void run(() => rejectProtectedPathChange(wsId, change.id), { kind: "rejected" })}>
            {t(($) => $.guard.change_reject)}
          </Button>
        </div>
      )}
    </li>
  );
}
