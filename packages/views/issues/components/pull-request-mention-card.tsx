"use client";

import { useQuery } from "@tanstack/react-query";
import { GitPullRequest } from "@multica/ui/icons";
import { issuePullRequestSummariesOptions } from "@multica/core/github";
import { useWorkspaceId } from "@multica/core/hooks";
import type { IssuePullRequestSummary } from "@multica/core/types";
import { cn } from "@multica/ui/lib/utils";
import { openExternal } from "../../platform/open-external";
import { ISSUE_CHIP_CLASS } from "./issue-chip";
import { PULL_REQUEST_STATE_ICON } from "./pull-request-chips";

export interface PullRequestRef {
  owner: string;
  repo: string;
  number: number;
}

function findPullRequest(
  byIssue: Readonly<Record<string, readonly IssuePullRequestSummary[]>>,
  pr: PullRequestRef,
): IssuePullRequestSummary | undefined {
  const owner = pr.owner.toLowerCase();
  const repo = pr.repo.toLowerCase();
  for (const list of Object.values(byIssue)) {
    for (const s of list) {
      if (
        s.number === pr.number &&
        s.repo_owner.toLowerCase() === owner &&
        s.repo_name.toLowerCase() === repo
      ) {
        return s;
      }
    }
  }
  return undefined;
}

/**
 * Chip for a GitHub PR link in rich content: the PR's state icon and title.
 * A PR the workspace does not know (or while the summaries read is in flight)
 * shows a neutral PR icon and `owner/repo#N`. The link always opens the PR on
 * GitHub, outside the app.
 */
export function PullRequestMentionCard({ href, pr }: { href: string; pr: PullRequestRef }) {
  const wsId = useWorkspaceId();
  const { data, isPending } = useQuery({
    ...issuePullRequestSummariesOptions(wsId),
    enabled: !!wsId,
    select: (byIssue) => findPullRequest(byIssue, pr) ?? null,
  });
  const summary = data ?? null;
  const ref = `${pr.owner}/${pr.repo}#${pr.number}`;
  const state = summary ? PULL_REQUEST_STATE_ICON[summary.state as keyof typeof PULL_REQUEST_STATE_ICON] : undefined;
  const Icon = state?.icon ?? GitPullRequest;
  const text = summary?.title || ref;
  return (
    <a
      href={href}
      target="_blank"
      rel="noreferrer noopener"
      // eslint-disable-next-line no-restricted-syntax -- GitHub data (repo ref and PR title), not UI copy
      title={summary ? `${ref}\n${summary.title}` : ref}
      data-testid="pull-request-chip"
      data-state={summary ? summary.state : isPending ? "loading" : "unknown"}
      aria-busy={isPending || undefined}
      className="issue-mention align-middle"
      onClick={(e) => {
        e.stopPropagation();
        // Modified clicks stay native (background tab on web).
        if (!(e.metaKey || e.ctrlKey || e.shiftKey)) {
          e.preventDefault();
          openExternal(href);
        }
      }}
    >
      <span className={cn(ISSUE_CHIP_CLASS, "cursor-pointer hover:bg-accent transition-colors")}>
        <Icon aria-hidden className={cn("size-3.5 shrink-0", state?.className)} />
        <span className="min-w-0 truncate text-foreground">{text}</span>
      </span>
    </a>
  );
}
