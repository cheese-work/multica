"use client";

import { useQuery } from "@tanstack/react-query";
import { useWorkspaceId } from "@multica/core/hooks";
import { useCurrentWorkspace } from "@multica/core/paths";
import { runtimeListOptions } from "@multica/core/runtimes/queries";
import { agentListOptions } from "@multica/core/workspace/queries";
import { Badge } from "@multica/ui/components/ui/badge";
import { useT } from "../../i18n";
import { SettingsSection } from "./settings-layout";

type Entry = { author: string; reviewers: string[] };

// The lab is the vendor behind the agent's runtime provider. An unlisted
// provider shows its own name rather than a guess.
const LABS: Record<string, string> = { claude: "Anthropic", codex: "OpenAI", gemini: "Google" };

function parseTable(raw: unknown): [string, Entry][] {
  if (!raw || typeof raw !== "object") return [];
  return Object.entries(raw as Record<string, Partial<Entry>>)
    .filter(([, e]) => e && typeof e.author === "string" && Array.isArray(e.reviewers))
    .map(([type, e]) => [type, { author: e.author!, reviewers: e.reviewers! }] as [string, Entry])
    .sort(([a], [b]) => (a === "default" ? 1 : b === "default" ? -1 : a.localeCompare(b)));
}

/**
 * Read-only view of settings.capability_routing: per issue type, the author and
 * ordered reviewers, each with the lab behind its runtime so a same-lab pairing
 * (RGS-1) is visible. The key is governed: it changes only through a
 * passkey-approved workspace.settings.patch card, never from this form.
 */
export function CapabilityRoutingSection() {
  const { t } = useT("settings");
  const wsId = useWorkspaceId();
  const workspace = useCurrentWorkspace();
  const { data: agents = [] } = useQuery(agentListOptions(wsId));
  const { data: runtimes = [] } = useQuery(runtimeListOptions(wsId));
  const rows = parseTable(workspace?.settings?.capability_routing);

  const agentOf = (id: string) => agents.find((a) => a.id === id);
  const labOf = (id: string) => {
    const provider = runtimes.find((r) => r.id === agentOf(id)?.runtime_id)?.provider;
    return provider ? (LABS[provider] ?? provider) : null;
  };
  const who = (id: string, authorLab?: string | null) => {
    const agent = agentOf(id);
    const lab = labOf(id);
    return (
      <span className="inline-flex flex-wrap items-center gap-1.5">
        <span>{agent?.name ?? t(($) => $.background_agents.unknown_agent)}</span>
        {lab ? <Badge variant="outline">{lab}</Badge> : null}
        {authorLab && lab && lab === authorLab ? (
          <Badge variant="destructive">{t(($) => $.capability_routing.same_lab)}</Badge>
        ) : null}
      </span>
    );
  };

  return (
    <SettingsSection
      anchor="capability-routing"
      title={t(($) => $.capability_routing.title)}
      description={t(($) => $.capability_routing.description)}
      scope="workspace-only"
    >
      {rows.length === 0 ? (
        <p className="text-caption text-muted-foreground">{t(($) => $.capability_routing.not_set)}</p>
      ) : (
        <table className="w-full text-left text-caption">
          <thead className="text-muted-foreground">
            <tr>
              <th className="py-1 pr-3 font-normal">{t(($) => $.capability_routing.col_type)}</th>
              <th className="py-1 pr-3 font-normal">{t(($) => $.capability_routing.col_author)}</th>
              <th className="py-1 font-normal">{t(($) => $.capability_routing.col_reviewers)}</th>
            </tr>
          </thead>
          <tbody>
            {rows.map(([type, entry]) => {
              const authorLab = labOf(entry.author);
              return (
                <tr key={type} className="border-t align-top">
                  <td className="py-2 pr-3 font-medium">{type}</td>
                  <td className="py-2 pr-3">{who(entry.author)}</td>
                  <td className="py-2">
                    <ul className="space-y-1">
                      {entry.reviewers.map((id) => (
                        <li key={id}>{who(id, authorLab)}</li>
                      ))}
                    </ul>
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
      )}
      <p className="text-caption leading-5 text-muted-foreground">{t(($) => $.capability_routing.governed_note)}</p>
    </SettingsSection>
  );
}
