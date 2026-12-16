"use client";

import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { CheckCircle2, CircleSlash, HelpCircle, LoaderCircle } from "@multica/ui/icons";
import { issueCIRerunReceiptsOptions } from "@multica/core/github";
import type { CIRerunReceipt, CIRerunReceiptState } from "@multica/core/types";
import { cn } from "@multica/ui/lib/utils";
import { useT, useTimeAgo } from "../../i18n";
import { IssueSidebarCollapsible, IssueSidebarSectionHeader } from "./issue-sidebar-section";

const STATE_ICON: Record<CIRerunReceiptState, { icon: typeof CheckCircle2; className: string }> = {
  started: { icon: LoaderCircle, className: "text-muted-foreground" },
  completed: { icon: CheckCircle2, className: "text-success" },
  refused: { icon: CircleSlash, className: "text-destructive" },
  unknown: { icon: HelpCircle, className: "text-warning" },
};

/**
 * "CI reruns" in the issue sidebar: each time an agent asked GitHub to rerun a
 * failed workflow run, whether it started, finished, was refused (with the
 * reason) or ended with an unknown outcome (CHE-12699, Web GUI parity for the
 * rerun receipt of CHE-12697). Renders nothing until a receipt exists.
 */
export function CIRerunReceiptsSection({ issueId }: { issueId: string }) {
  const { t } = useT("issues");
  const [open, setOpen] = useState(true);
  const { data } = useQuery(issueCIRerunReceiptsOptions(issueId));
  const receipts = data?.receipts ?? [];

  if (receipts.length === 0) return null;

  return (
    <div className="mt-5 first:mt-0">
      <IssueSidebarSectionHeader
        title={t(($) => $.ci_rerun.section_title)}
        open={open}
        onOpenChange={setOpen}
        count={receipts.length}
      />
      <IssueSidebarCollapsible open={open}>
        <div className="px-2">
          {receipts.map((receipt) => (
            <ReceiptRow key={receipt.id} receipt={receipt} />
          ))}
        </div>
      </IssueSidebarCollapsible>
    </div>
  );
}

function ReceiptRow({ receipt }: { receipt: CIRerunReceipt }) {
  const { t } = useT("issues");
  const timeAgo = useTimeAgo();
  const { icon: Icon, className } = STATE_ICON[receipt.state];
  const when = receipt.closed_at ?? receipt.started_at;

  return (
    <div
      data-testid="ci-rerun-receipt-row"
      data-state={receipt.state}
      className="flex items-start gap-2.5 rounded-md px-2 py-2"
    >
      <Icon
        aria-hidden="true"
        className={cn("mt-px size-3.5 shrink-0", receipt.state === "started" && "animate-spin motion-reduce:animate-none", className)}
      />
      <div className="min-w-0 flex-1 text-caption">
        <p className="flex min-w-0 items-baseline gap-2">
          <span className="truncate text-label font-medium">{t(($) => $.ci_rerun.state[receipt.state])}</span>
          {when ? <span className="ml-auto shrink-0 text-micro text-muted-foreground">{timeAgo(when)}</span> : null}
        </p>
        <p className="truncate text-muted-foreground tabular-nums">
          {receipt.repo}#{receipt.pr} · {receipt.head_sha.slice(0, 7)}
        </p>
        <p className="truncate text-muted-foreground tabular-nums">
          {t(($) => $.ci_rerun.detail, { runId: receipt.run_id, attempt: receipt.attempt })}
        </p>
        {receipt.state === "refused" && receipt.reason ? (
          <p className="mt-0.5 line-clamp-3 break-words text-destructive" title={receipt.reason}>
            {t(($) => $.ci_rerun.reason, { reason: receipt.reason })}
          </p>
        ) : null}
        {receipt.state === "unknown" ? (
          <p className="mt-0.5 text-muted-foreground">{t(($) => $.ci_rerun.unknown_hint)}</p>
        ) : null}
      </div>
    </div>
  );
}
