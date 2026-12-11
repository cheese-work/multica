"use client";

import { useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import { api } from "@multica/core/api";
import type { Workspace } from "@multica/core/types";
import { agentListOptions, workspaceKeys } from "@multica/core/workspace/queries";
import { Button } from "@multica/ui/components/ui/button";
import { Select, SelectContent, SelectItem, SelectTrigger } from "@multica/ui/components/ui/select";
import { useT } from "../../i18n";
import { SettingsCard, SettingsRow, SettingsSection } from "./settings-layout";

export type ProcessRoutingMode = "off" | "warn" | "route";

const MODES: readonly ProcessRoutingMode[] = ["off", "warn", "route"];

/** Reads settings.decision_process_routing; anything unreadable is "off" with no leader. */
export function readProcessRouting(settings: Record<string, unknown> | undefined): {
  mode: ProcessRoutingMode;
  leaderAgentId: string;
} {
  const raw = settings?.decision_process_routing;
  if (!raw || typeof raw !== "object") return { mode: "off", leaderAgentId: "" };
  const { mode, leader_agent_id } = raw as { mode?: unknown; leader_agent_id?: unknown };
  return {
    mode: MODES.includes(mode as ProcessRoutingMode) ? (mode as ProcessRoutingMode) : "off",
    leaderAgentId: typeof leader_agent_id === "string" ? leader_agent_id : "",
  };
}

/**
 * CHE-12195: writes `settings.decision_process_routing`. Only the five CHE-584
 * classes interrupt a person; with mode "route" a reversible (process) ask goes
 * to the leader agent chosen here. Owners and admins edit; members see it
 * read-only. The server refuses warn or route without a leader, so Save stays
 * off until one is picked.
 */
export function ProcessRoutingSection({ workspace, canEdit }: { workspace: Workspace; canEdit: boolean }) {
  const { t } = useT("settings");
  const qc = useQueryClient();
  const saved = readProcessRouting(workspace.settings);
  const { data: agents = [] } = useQuery(agentListOptions(workspace.id));
  const [mode, setMode] = useState<ProcessRoutingMode | null>(null);
  const [leader, setLeader] = useState<string | null>(null);
  const [saving, setSaving] = useState(false);

  const modeLabel = (m: ProcessRoutingMode) =>
    m === "off" ? t(($) => $.process_routing.mode_off) : m === "warn" ? t(($) => $.process_routing.mode_warn) : t(($) => $.process_routing.mode_route);
  const modeHint = (m: ProcessRoutingMode) =>
    m === "off" ? t(($) => $.process_routing.mode_off_hint) : m === "warn" ? t(($) => $.process_routing.mode_warn_hint) : t(($) => $.process_routing.mode_route_hint);
  const shownMode = mode ?? saved.mode;
  const shownLeader = leader ?? saved.leaderAgentId;
  const dirty = shownMode !== saved.mode || shownLeader !== saved.leaderAgentId;
  const needsLeader = shownMode !== "off" && !shownLeader;
  const leaderItems = agents.filter((a) => !a.archived_at || a.id === shownLeader).map((a) => ({ value: a.id, label: a.name }));
  const modeItems = MODES.map((m) => ({ value: m, label: modeLabel(m) }));

  const save = async () => {
    setSaving(true);
    try {
      // settings is replaced as one object: send the others back untouched.
      const value: Record<string, string> = { mode: shownMode };
      if (shownLeader) value.leader_agent_id = shownLeader;
      const updated = await api.updateWorkspace(workspace.id, {
        settings: { ...workspace.settings, decision_process_routing: value },
      });
      qc.setQueryData(workspaceKeys.list(), (old: Workspace[] | undefined) =>
        old?.map((ws) => (ws.id === updated.id ? updated : ws)),
      );
      setMode(null);
      setLeader(null);
      toast.success(t(($) => $.process_routing.saved));
    } catch (error) {
      toast.error(error instanceof Error ? error.message : t(($) => $.process_routing.save_failed));
    } finally {
      setSaving(false);
    }
  };

  return (
    <SettingsSection title={t(($) => $.process_routing.title)} description={t(($) => $.process_routing.description)}>
      <SettingsCard>
        <SettingsRow
          label={t(($) => $.process_routing.mode_label)}
          description={modeHint(shownMode)}
          size="select"
        >
          <Select
            items={modeItems}
            value={shownMode}
            disabled={!canEdit}
            onValueChange={(value) => value && setMode(value as ProcessRoutingMode)}
          >
            <SelectTrigger aria-label={t(($) => $.process_routing.mode_label)} className="w-full">
              <span className="truncate">{modeLabel(shownMode)}</span>
            </SelectTrigger>
            <SelectContent>
              {modeItems.map((m) => (
                <SelectItem key={m.value} value={m.value}>{m.label}</SelectItem>
              ))}
            </SelectContent>
          </Select>
        </SettingsRow>
        <SettingsRow label={t(($) => $.process_routing.leader_label)} description={t(($) => $.process_routing.leader_hint)} size="select">
          <Select
            items={leaderItems}
            value={shownLeader || null}
            disabled={!canEdit}
            onValueChange={(value) => value && setLeader(value)}
          >
            <SelectTrigger aria-label={t(($) => $.process_routing.leader_label)} className="w-full">
              <span className="truncate">
                {leaderItems.find((a) => a.value === shownLeader)?.label ?? t(($) => $.process_routing.leader_none)}
              </span>
            </SelectTrigger>
            <SelectContent>
              {leaderItems.map((a) => (
                <SelectItem key={a.value} value={a.value}>{a.label}</SelectItem>
              ))}
            </SelectContent>
          </Select>
        </SettingsRow>
        {canEdit ? (
          <div className="flex items-center justify-end gap-3 px-4 py-3">
            {needsLeader ? (
              <span role="note" className="mr-auto text-caption text-muted-foreground">
                {t(($) => $.process_routing.needs_leader)}
              </span>
            ) : null}
            <Button size="sm" disabled={!dirty || needsLeader || saving} onClick={() => void save()}>
              {t(($) => $.process_routing.save)}
            </Button>
          </div>
        ) : (
          <p role="note" className="px-4 py-3 text-caption text-muted-foreground">
            {t(($) => $.process_routing.member_note)}
          </p>
        )}
      </SettingsCard>
    </SettingsSection>
  );
}
