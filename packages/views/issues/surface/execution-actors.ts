import type {
  AgentTask,
  WorkingAgentBreakdownEntry,
  WorkingAgentSummary,
} from "@multica/core/types";

export interface ExecutionActorRef {
  type: "agent" | "squad";
  id: string;
}

export interface GroupedExecutionActor extends ExecutionActorRef {
  tasks: AgentTask[];
  runningCount: number;
  queuedCount: number;
  agentIds: string[];
}

export type KnownSquadLookup =
  | ReadonlySet<string>
  | ((squadId: string) => boolean)
  | null
  | undefined;

function resolvesToKnownSquad(lookup: KnownSquadLookup, squadId: string): boolean {
  if (!lookup) return true;
  if (typeof lookup === "function") return lookup(squadId);
  return lookup.has(squadId);
}

/**
 * Collapse active tasks that belong to a squad execution chain (leader or
 * delegated member carrying `squad_id`) into a single squad execution unit,
 * while keeping standalone agent tasks grouped by `agent_id`.
 *
 * When `knownSquadIds` is provided, tasks whose `squad_id` no longer resolves
 * to a workspace squad fall back to their underlying `agent_id` so the UI
 * never renders a dangling UUID or anonymous placeholder.
 */
export function groupExecutionTasksByActor(
  tasks: readonly AgentTask[],
  knownSquadIds?: KnownSquadLookup,
): GroupedExecutionActor[] {
  const groups = new Map<string, GroupedExecutionActor>();
  for (const task of tasks) {
    const squadId = task.squad_id?.trim() || "";
    const useSquad =
      squadId.length > 0 && resolvesToKnownSquad(knownSquadIds, squadId);
    const type: "agent" | "squad" = useSquad ? "squad" : "agent";
    const id = useSquad ? squadId : task.agent_id;
    if (!id) continue;
    const key = `${type}:${id}`;
    let entry = groups.get(key);
    if (!entry) {
      entry = {
        type,
        id,
        tasks: [],
        runningCount: 0,
        queuedCount: 0,
        agentIds: [],
      };
      groups.set(key, entry);
    }
    entry.tasks.push(task);
    if (task.status === "running") entry.runningCount += 1;
    else entry.queuedCount += 1;
    if (task.agent_id && !entry.agentIds.includes(task.agent_id)) {
      entry.agentIds.push(task.agent_id);
    }
  }
  return Array.from(groups.values());
}

export interface WorkingExecutionUnit extends ExecutionActorRef {
  runningTaskCount: number;
  memberAgentIds: string[];
  /** Where this unit's runs execute, merged across member agents and ordered
   *  by count. Absent unless it accounts for every one of the unit's runs, so
   *  a partial answer is never shown as the whole. */
  breakdown?: WorkingAgentBreakdownEntry[];
}

function breakdownKey(entry: WorkingAgentBreakdownEntry): string {
  return JSON.stringify([
    entry.host_name,
    entry.runtime_name,
    entry.model,
    entry.preset_name,
  ]);
}

function compareBreakdown(
  a: WorkingAgentBreakdownEntry,
  b: WorkingAgentBreakdownEntry,
): number {
  return (
    b.count - a.count ||
    a.host_name.localeCompare(b.host_name) ||
    a.runtime_name.localeCompare(b.runtime_name) ||
    a.model.localeCompare(b.model) ||
    a.preset_name.localeCompare(b.preset_name)
  );
}

/**
 * Derive squad-collapsed working execution units for header chips
 * (`WorkspaceAgentWorkingChip` / `SubIssuesAgentWorkingChip`).
 *
 * The server-filtered `agents` list remains the authority for which agents are
 * working inside the current surface's scope and active filters. We consult
 * `snapshot` (running tasks) only to map each working agent's active tasks
 * onto their owning `squad_id` when present; if a working agent has no matching
 * squad-attributed task in the snapshot (or snapshot hasn't loaded), it stays
 * a standalone agent unit with its exact projected `running_task_count`.
 */
export function collapseWorkingAgentsWithSnapshot(
  agents: readonly WorkingAgentSummary[],
  snapshot: readonly AgentTask[],
  knownSquadIds?: KnownSquadLookup,
): WorkingExecutionUnit[] {
  if (agents.length === 0) return [];

  const runningByAgent = new Map<string, AgentTask[]>();
  for (const task of snapshot) {
    if (task.status !== "running") continue;
    const list = runningByAgent.get(task.agent_id) ?? [];
    list.push(task);
    runningByAgent.set(task.agent_id, list);
  }

  const units = new Map<string, WorkingExecutionUnit>();
  const mergedBreakdown = new Map<
    string,
    Map<string, WorkingAgentBreakdownEntry>
  >();
  // Tuples carry no squad attribution, so they can only follow an agent whose
  // whole count lands in one unit. A split agent contributes none, which makes
  // the unit's sum fall short and the breakdown get dropped below.
  const addBreakdown = (
    type: "agent" | "squad",
    id: string,
    entries: readonly WorkingAgentBreakdownEntry[] | undefined,
  ) => {
    if (!entries) return;
    const key = `${type}:${id}`;
    let merged = mergedBreakdown.get(key);
    if (!merged) {
      merged = new Map();
      mergedBreakdown.set(key, merged);
    }
    for (const entry of entries) {
      const entryKey = breakdownKey(entry);
      const existing = merged.get(entryKey);
      if (existing) existing.count += entry.count;
      else merged.set(entryKey, { ...entry });
    }
  };
  const addUnit = (
    type: "agent" | "squad",
    id: string,
    taskCount: number,
    memberAgentId?: string,
  ) => {
    const key = `${type}:${id}`;
    let entry = units.get(key);
    if (!entry) {
      entry = { type, id, runningTaskCount: 0, memberAgentIds: [] };
      units.set(key, entry);
    }
    entry.runningTaskCount += taskCount;
    if (memberAgentId && !entry.memberAgentIds.includes(memberAgentId)) {
      entry.memberAgentIds.push(memberAgentId);
    }
  };

  for (const agent of agents) {
    const runningTasks = runningByAgent.get(agent.id) ?? [];
    if (runningTasks.length === 0) {
      addUnit("agent", agent.id, agent.running_task_count);
      addBreakdown("agent", agent.id, agent.breakdown);
      continue;
    }

    // Count how many of this agent's running tasks belong to each squad vs standalone.
    const squadCounts = new Map<string, number>();
    let standaloneCount = 0;
    for (const task of runningTasks) {
      const squadId = task.squad_id?.trim() || "";
      const useSquad =
        squadId.length > 0 && resolvesToKnownSquad(knownSquadIds, squadId);
      if (useSquad) {
        squadCounts.set(squadId, (squadCounts.get(squadId) ?? 0) + 1);
      } else {
        standaloneCount += 1;
      }
    }

    if (squadCounts.size === 0) {
      addUnit("agent", agent.id, agent.running_task_count);
      addBreakdown("agent", agent.id, agent.breakdown);
      continue;
    }

    // Cap attributed counts to the surface-projected `running_task_count` so a
    // narrowed view (e.g. a single project) never inflates counts with tasks
    // running outside that view.
    let remaining = agent.running_task_count;
    const touched = new Map<string, ExecutionActorRef>();
    for (const [squadId, count] of squadCounts) {
      if (remaining <= 0) break;
      const take = Math.min(count, remaining);
      addUnit("squad", squadId, take, agent.id);
      touched.set(`squad:${squadId}`, { type: "squad", id: squadId });
      remaining -= take;
    }
    if (remaining > 0 && standaloneCount > 0) {
      addUnit("agent", agent.id, remaining);
      touched.set(`agent:${agent.id}`, { type: "agent", id: agent.id });
    } else if (remaining > 0) {
      // Any leftover projected count stays attributed to the first squad rather
      // than dropping tasks from the surface total.
      const firstSquad = squadCounts.keys().next().value;
      if (firstSquad) {
        addUnit("squad", firstSquad, remaining, agent.id);
        touched.set(`squad:${firstSquad}`, { type: "squad", id: firstSquad });
      }
    }
    if (touched.size === 1) {
      const [only] = touched.values();
      if (only) addBreakdown(only.type, only.id, agent.breakdown);
    }
  }

  for (const [key, unit] of units) {
    const merged = mergedBreakdown.get(key);
    if (!merged) continue;
    const entries = Array.from(merged.values());
    const total = entries.reduce((sum, entry) => sum + entry.count, 0);
    if (total === unit.runningTaskCount) {
      unit.breakdown = entries.sort(compareBreakdown);
    }
  }

  return Array.from(units.values());
}
