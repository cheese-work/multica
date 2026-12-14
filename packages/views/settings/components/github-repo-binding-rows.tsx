"use client";

import { useQuery } from "@tanstack/react-query";
import { toast } from "sonner";
import { Button } from "@multica/ui/components/ui/button";
import { githubRepoBindingsOptions, useSyncGitHubRepoBindings } from "@multica/core/github";
import { useWorkspaceId } from "@multica/core/hooks";
import { useT } from "../../i18n";
import { SettingsRow } from "./settings-layout";
import { HostStatus } from "./code-host";

/**
 * Per-repository GitHub repository ID binding (CHE-12428). Daemons that mint
 * GitHub tokens through the server resolve a repository's numeric ID from these
 * bindings, so an unbound repository cannot be checked out. Owners and admins
 * can refresh the bindings from the connected GitHub App. Renders nothing when
 * the workspace has no GitHub repositories.
 */
export function GitHubRepoBindingRows({ canManage }: { canManage: boolean }) {
  const { t } = useT("settings");
  const wsId = useWorkspaceId();
  const { data } = useQuery(githubRepoBindingsOptions(wsId));
  const sync = useSyncGitHubRepoBindings(wsId);
  const repositories = data?.repositories ?? [];
  if (!data || repositories.length === 0) return null;

  const syncConfigured = data.sync_configured;
  const runSync = () =>
    sync.mutate(undefined, {
      onSuccess: (result) => {
        if ((result.sync_errors ?? 0) > 0) {
          toast.warning(t(($) => $.github.repo_ids_partial));
        } else {
          toast.success(t(($) => $.github.repo_ids_done));
        }
      },
      onError: () => toast.error(t(($) => $.github.repo_ids_failed)),
    });

  return (
    <SettingsRow
      anchor="github-repo-ids"
      align="start"
      className="pl-16"
      label={t(($) => $.github.repo_ids_label)}
      description={
        <>
          <span className="block">
            {t(($) => $.github.repo_ids_summary, {
              bound: data.bound_count,
              unbound: data.unbound_count,
            })}
          </span>
          {data.unbound_count > 0 ? (
            <span className="block">{t(($) => $.github.repo_ids_hint)}</span>
          ) : null}
          {canManage && !syncConfigured ? (
            <span className="block">{t(($) => $.github.repo_ids_unconfigured)}</span>
          ) : null}
          <ul className="mt-2 max-h-60 space-y-1 overflow-y-auto">
            {repositories.map((repo) => (
              <li key={repo.url} className="flex items-center justify-between gap-3">
                <span className="min-w-0 truncate">{repo.full_name || repo.url}</span>
                {repo.bound && repo.github_repo_id !== null ? (
                  <HostStatus
                    tone="success"
                    label={t(($) => $.github.repo_ids_bound, { id: repo.github_repo_id })}
                  />
                ) : (
                  <HostStatus tone="muted" label={t(($) => $.github.repo_ids_unbound)} />
                )}
              </li>
            ))}
          </ul>
        </>
      }
    >
      {canManage ? (
        <Button
          variant="outline"
          size="sm"
          disabled={sync.isPending || !syncConfigured}
          onClick={runSync}
        >
          {sync.isPending
            ? t(($) => $.github.repo_ids_syncing)
            : t(($) => $.github.repo_ids_sync)}
        </Button>
      ) : null}
    </SettingsRow>
  );
}
