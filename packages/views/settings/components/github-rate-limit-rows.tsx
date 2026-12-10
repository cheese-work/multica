"use client";

import { useQuery } from "@tanstack/react-query";
import { githubRateLimitOptions } from "@multica/core/github";
import { useWorkspaceId } from "@multica/core/hooks";
import { useT } from "../../i18n";
import { SettingsRow } from "./settings-layout";
import { HostStatus } from "./code-host";

const TOP_CALLERS = 3;

/**
 * Live GitHub App quota under the connected accounts (CHE-12230): REST and
 * GraphQL requests left, when the window resets, whether the server has stopped background
 * reads to keep room for agent pushes and PR writes, and the families that
 * spent the quota. Renders nothing until the server reports a quota.
 */
export function GitHubRateLimitRows() {
  const { t } = useT("settings");
  const wsId = useWorkspaceId();
  const { data } = useQuery(githubRateLimitOptions(wsId));
  const installations = data?.installations ?? [];
  if (!data?.configured || installations.length === 0) return null;

  const callers = (data.callers ?? [])
    .filter((c) => c.network > 0)
    .slice(0, TOP_CALLERS)
    .map((c) => `${c.class} ${c.network.toLocaleString()}`)
    .join(", ");

  return (
    <>
      {installations.map((installation) => (
        <SettingsRow
          key={installation.account_login}
          className="pl-16"
          label={
            <span className="flex flex-wrap items-center gap-x-2">
              {t(($) => $.github.rate_limit_label)}
              {installation.observed && (installation.throttled || installation.graphql?.throttled) ? (
                <HostStatus tone="muted" label={t(($) => $.github.rate_limit_throttled)} />
              ) : null}
            </span>
          }
          description={
            installation.observed ? (
              <>
                <span className="block break-words">
                  {t(($) => $.github.rate_limit_remaining, {
                    remaining: installation.remaining.toLocaleString(),
                    limit: installation.limit.toLocaleString(),
                    time: installation.reset_at
                      ? new Date(installation.reset_at).toLocaleTimeString([], {
                          hour: "2-digit",
                          minute: "2-digit",
                        })
                      : "—",
                  })}
                </span>
                {installation.graphql ? (
                  <span className="block break-words">
                    {t(($) => $.github.rate_limit_graphql, {
                      remaining: installation.graphql.remaining.toLocaleString(),
                      limit: installation.graphql.limit.toLocaleString(),
                    })}
                  </span>
                ) : null}
                {installation.throttled || installation.graphql?.throttled ? (
                  <span className="block">{t(($) => $.github.rate_limit_throttled_hint)}</span>
                ) : null}
                {callers ? (
                  <span className="block break-words">
                    {t(($) => $.github.rate_limit_callers, { callers })}
                  </span>
                ) : null}
              </>
            ) : (
              t(($) => $.github.rate_limit_no_data)
            )
          }
        >
          {null}
        </SettingsRow>
      ))}
    </>
  );
}
