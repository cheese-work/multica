"use client";

import { memo } from "react";
import { Hourglass } from "@multica/ui/icons";
import { useQuery } from "@tanstack/react-query";
import { githubRateLimitResumesOptions } from "@multica/core/issues/wakeups";
import { useWorkspaceId } from "@multica/core/hooks";
import { cn } from "@multica/ui/lib/utils";
import { useViewingTimezone } from "../../common/use-viewing-timezone";
import { useT } from "../../i18n";

/** 24-hour HH:MM of an instant in the viewer's time zone. */
export function formatResetClock(iso: string, timeZone: string): string {
  return new Intl.DateTimeFormat("en-GB", { hour: "2-digit", minute: "2-digit", hourCycle: "h23", timeZone }).format(new Date(iso));
}

/**
 * "Waiting for GitHub rate limit reset (HH:MM)" on an issue whose agent hit a
 * GitHub rate limit; the server wakes it after the reset (CHE-12263). Shows
 * nothing when no resume is pending. `row` is the quiet list variant, `header`
 * the bordered chip beside the issue's other wait chips.
 */
export const GitHubRateLimitIndicator = memo(function GitHubRateLimitIndicator({
  issueId,
  variant,
}: {
  issueId: string;
  variant: "row" | "header";
}) {
  const { t } = useT("issues");
  const wsId = useWorkspaceId();
  const timeZone = useViewingTimezone();
  const { data: resume } = useQuery({
    ...githubRateLimitResumesOptions(wsId),
    select: (rows) => rows.find((r) => r.issue_id === issueId),
  });
  if (!resume) return null;
  const label = t(($) => $.activity.github_rate_limit_waiting, { time: formatResetClock(resume.reset_at, timeZone) });
  return (
    <span
      data-testid="github-rate-limit-indicator"
      title={label}
      className={cn(
        "inline-flex min-w-0 shrink-0 items-center gap-1 text-caption text-warning",
        variant === "header" && "h-7 max-w-72 rounded-md border border-border px-2.5",
        variant === "row" && "max-w-56",
      )}
    >
      <Hourglass className="size-3.5 shrink-0" aria-hidden="true" />
      <span className="min-w-0 truncate max-sm:hidden">{label}</span>
    </span>
  );
});
