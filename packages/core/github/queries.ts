import { infiniteQueryOptions, queryOptions } from "@tanstack/react-query";
import { api } from "../api";
import type { IssuePullRequestSummary } from "../types";

export const githubKeys = {
  all: (wsId: string) => ["github", wsId] as const,
  pullRequestsAll: () => ["github", "pull-requests"] as const,
  rateLimit: (wsId: string) => [...githubKeys.all(wsId), "rate-limit"] as const,
  repoBindings: (wsId: string) => [...githubKeys.all(wsId), "repo-bindings"] as const,
  installations: (wsId: string) => [...githubKeys.all(wsId), "installations"] as const,
  repositories: (wsId: string, installationId: string) =>
    [...githubKeys.all(wsId), "installations", installationId, "repositories"] as const,
  pullRequests: (issueId: string) => [...githubKeys.pullRequestsAll(), issueId] as const,
  /** Under the same prefix as `pullRequests`, so every `pull_request` realtime
   *  event and link/unlink refreshes the issue views' PR chips too. */
  ciRerunReceipts: (issueId: string) => [...githubKeys.pullRequestsAll(), "ci-rerun-receipts", issueId] as const,
  pullRequestSummaries: (wsId: string) => ["github", "pull-requests", "summaries", wsId] as const,
};

export const githubInstallationsOptions = (wsId: string) =>
  queryOptions({
    queryKey: githubKeys.installations(wsId),
    queryFn: () => api.listGitHubInstallations(wsId),
    enabled: !!wsId,
  });

/** Live GitHub App quota (CHE-12230). Polled slowly: it only changes as the
 *  server calls GitHub, and the read costs no GitHub quota. */
export const githubRateLimitOptions = (wsId: string) =>
  queryOptions({
    queryKey: githubKeys.rateLimit(wsId),
    queryFn: () => api.getGitHubRateLimit(wsId),
    enabled: !!wsId,
    refetchInterval: 30_000,
  });

/** Per-repository GitHub repository ID binding state (CHE-12428). */
export const githubRepoBindingsOptions = (wsId: string) =>
  queryOptions({
    queryKey: githubKeys.repoBindings(wsId),
    queryFn: () => api.listGitHubRepoBindings(wsId),
    enabled: !!wsId,
  });

export const githubInstallationRepositoriesOptions = (
  wsId: string,
  installationId: string,
) =>
  infiniteQueryOptions({
    queryKey: githubKeys.repositories(wsId, installationId),
    queryFn: ({ pageParam }) =>
      api.listGitHubInstallationRepositories(wsId, installationId, {
        page: pageParam,
        per_page: 100,
      }),
    initialPageParam: 1,
    getNextPageParam: (lastPage) => lastPage.next_page ?? undefined,
    enabled: !!wsId && !!installationId,
  });

export type IssuePullRequestSummariesByIssue = Readonly<
  Record<string, readonly IssuePullRequestSummary[]>
>;

/**
 * Every linked PR in the workspace, grouped by issue id (newest first). One
 * workspace-wide read backs the PR chips on board cards, list rows and table
 * cells; enable it only while one of those surfaces shows PRs.
 */
export const issuePullRequestSummariesOptions = (wsId: string) =>
  queryOptions({
    queryKey: githubKeys.pullRequestSummaries(wsId),
    queryFn: async (): Promise<IssuePullRequestSummariesByIssue> => {
      const { pull_requests } = await api.listIssuePullRequestSummaries();
      const byIssue: Record<string, IssuePullRequestSummary[]> = {};
      for (const pr of pull_requests) {
        (byIssue[pr.issue_id] ??= []).push(pr);
      }
      return byIssue;
    },
    enabled: !!wsId,
  });

export const issuePullRequestsOptions = (issueId: string) =>
  queryOptions({
    queryKey: githubKeys.pullRequests(issueId),
    queryFn: () => api.listIssuePullRequests(issueId),
    enabled: !!issueId,
  });

/** The CI reruns agents asked for on an issue. Under the pull-request key
 *  prefix, so a PR realtime event refreshes it with the PR list. */
export const issueCIRerunReceiptsOptions = (issueId: string) =>
  queryOptions({
    queryKey: githubKeys.ciRerunReceipts(issueId),
    queryFn: () => api.listIssueCIRerunReceipts(issueId),
    enabled: !!issueId,
    // The daemon closes a receipt without a realtime event; follow an open one.
    refetchInterval: (query) =>
      query.state.data?.receipts.some((r) => r.state === "started") ? 15_000 : false,
  });
