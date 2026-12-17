import type {
  ActorFilterValue,
  FilterSnapshot,
  IssueRelationFilter,
  NegatableFilterDimension,
} from "../issues/stores/view-store";
import {
  DUE_DATE_FILTERS,
  ISSUE_RELATION_FILTERS,
  NEGATABLE_FILTER_DIMENSIONS,
  type DueDateFilter,
} from "../issues/stores/view-store";
import { sanitizeIssueDateFilter, type IssueDateFilter } from "../issues/stores/date-filter";
import {
  countAdvancedConditions,
  sanitizeAdvancedFilter,
  sanitizePropertyFilterValues,
} from "../issues/stores/filter-tree";
import type { BlockedReasonCode, IssuePriority, IssueStatus, ProjectStatus, PropertyFilterValue } from "../types";
import { isBlockedReasonCode } from "../issues/blocked-reason";
import { propertyFilterValueKey } from "../types";
import { PRIORITY_DISPLAY_ORDER } from "../issues/config";
import { PROJECT_STATUS_ORDER } from "../projects/config";
import {
  actorKindForViewVariant,
  type WorkspaceIssueActorKind,
} from "../issues/surface/scope";

/**
 * The open saved view's query, normalized for two jobs:
 * - membership checks (`has`): the filter menu renders view-fixed VALUES as
 *   checked-and-disabled while everything else stays selectable;
 * - resets (`raw`): removing a user-added chip returns its dimension to the
 *   view's values, never to empty.
 * The view's own conditions never appear as chips — the view name carries
 * them; chips only show what the user layered on top.
 */
export interface IssueViewBaseline {
  assigneeType: WorkspaceIssueActorKind;
  status: Set<string>;
  priority: Set<string>;
  /** Actor keys as `${type}:${id}`. */
  assignee: Set<string>;
  includeNoAssignee: boolean;
  creator: Set<string>;
  project: Set<string>;
  includeNoProject: boolean;
  projectStatus: Set<string>;
  workflow: Set<string>;
  label: Set<string>;
  relation: Set<string>;
  dueDate: Set<string>;
  /** Dimensions the view saved as "is not". */
  negated: Set<NegatableFilterDimension>;
  agentRunning: boolean;
  agentIdle: boolean;
  unread: boolean;
  blockedReason: BlockedReasonCode | null;
  date: IssueDateFilter | null;
  /** Property definition id → fixed member keys (`propertyFilterValueKey`). */
  property: Map<string, Set<string>>;
  /** Enum-sanitized snapshot, safe to hand straight to `resetFiltersTo`. */
  raw: FilterSnapshot;
}

export function actorFilterKey(actor: ActorFilterValue): string {
  return `${actor.type}:${actor.id}`;
}

function stringArray(v: unknown): string[] {
  return Array.isArray(v) ? v.filter((x): x is string => typeof x === "string") : [];
}

const ACTOR_FILTER_TYPES: readonly string[] = ["member", "agent", "squad"];

// A shared view's query is untrusted JSON: both `id` and `type` must be the
// strings the store can represent, or actorFilterKey would throw on render.
function actorArray(v: unknown): ActorFilterValue[] {
  if (!Array.isArray(v)) return [];
  return v.filter((x): x is ActorFilterValue => {
    if (!x || typeof x !== "object") return false;
    const { id, type } = x as { id?: unknown; type?: unknown };
    return typeof id === "string" && typeof type === "string" && ACTOR_FILTER_TYPES.includes(type);
  });
}

export function baselineFromQuery(
  query: Record<string, unknown>,
  scopeVariant?: string | null,
): IssueViewBaseline {
  const assigneeType = actorKindForViewVariant(scopeVariant);
  // Unknown enum members (a newer server, a hand-edited blob) are dropped —
  // a value the store cannot represent must not enter the snapshot.
  //
  // Status is the exception: since MUL-6243 a status filter holds a status KEY,
  // and a workspace's custom keys are not enumerable from a constant. Filtering
  // against ALL_STATUSES here silently deleted every custom status filter the
  // moment a saved view was reopened, so the view came back showing more than
  // it was saved with. Any non-empty string is a representable status key.
  const statusFilters = stringArray(query.statusFilters).filter(
    (s): s is IssueStatus => s.length > 0,
  );
  const priorityFilters = stringArray(query.priorityFilters).filter(
    (p): p is IssuePriority => (PRIORITY_DISPLAY_ORDER as readonly string[]).includes(p),
  );
  const assigneeFilters = actorArray(query.assigneeFilters);
  const creatorFilters = actorArray(query.creatorFilters);
  const projectFilters = stringArray(query.projectFilters);
  // A saved view predating this dimension has no key at all, and an unknown
  // member cannot be represented in the store — both collapse to "no filter".
  const projectStatusFilters = stringArray(query.projectStatusFilters).filter(
    (s): s is ProjectStatus => (PROJECT_STATUS_ORDER as readonly string[]).includes(s),
  );
  const workflowFilters = stringArray(query.workflowFilters);
  const labelFilters = stringArray(query.labelFilters);
  const relationFilters = stringArray(query.relationFilters).filter(
    (r): r is IssueRelationFilter => (ISSUE_RELATION_FILTERS as readonly string[]).includes(r),
  );
  const dueDateFilters = [
    ...new Set(
      stringArray(query.dueDateFilters).filter((d): d is DueDateFilter =>
        (DUE_DATE_FILTERS as readonly string[]).includes(d),
      ),
    ),
  ];
  const advancedFilter = sanitizeAdvancedFilter(query.advancedFilter);
  const negatedFilters = [
    ...new Set(
      stringArray(query.negatedFilters).filter(
        (d): d is NegatableFilterDimension =>
          (NEGATABLE_FILTER_DIMENSIONS as readonly string[]).includes(d),
      ),
    ),
  ];
  const includeNoAssignee = query.includeNoAssignee === true;
  const includeNoProject = query.includeNoProject === true;
  const agentRunningFilter = query.agentRunningFilter === true;
  const agentIdleFilter = !agentRunningFilter && query.agentIdleFilter === true;
  const unreadFilter = query.unreadFilter === true;
  const blockedReasonFilter = isBlockedReasonCode(query.blockedReasonFilter) ? query.blockedReasonFilter : null;
  const dateFilter = sanitizeIssueDateFilter(query.dateFilter);

  const propertyFilters: Record<string, PropertyFilterValue[]> = {};
  const property = new Map<string, Set<string>>();
  if (query.propertyFilters && typeof query.propertyFilters === "object") {
    for (const [id, selected] of Object.entries(
      query.propertyFilters as Record<string, unknown>,
    )) {
      const values = sanitizePropertyFilterValues(selected);
      if (values.length > 0) {
        propertyFilters[id] = values;
        property.set(id, new Set(values.map(propertyFilterValueKey)));
      }
    }
  }

  return {
    assigneeType,
    status: new Set(statusFilters),
    priority: new Set(priorityFilters),
    assignee: new Set(assigneeFilters.map(actorFilterKey)),
    includeNoAssignee,
    creator: new Set(creatorFilters.map(actorFilterKey)),
    project: new Set(projectFilters),
    includeNoProject,
    projectStatus: new Set(projectStatusFilters),
    workflow: new Set(workflowFilters),
    label: new Set(labelFilters),
    relation: new Set(relationFilters),
    dueDate: new Set(dueDateFilters),
    negated: new Set(negatedFilters),
    agentRunning: agentRunningFilter,
    agentIdle: agentIdleFilter,
    unread: unreadFilter,
    blockedReason: blockedReasonFilter,
    date: dateFilter,
    property,
    raw: {
      assigneeTypeFilter: assigneeType,
      statusFilters,
      priorityFilters,
      assigneeFilters,
      includeNoAssignee,
      creatorFilters,
      projectFilters,
      includeNoProject,
      projectStatusFilters,
      workflowFilters,
      labelFilters,
      relationFilters,
      dueDateFilters,
      negatedFilters,
      propertyFilters,
      advancedFilter,
      agentRunningFilter,
      agentIdleFilter,
      unreadFilter,
      blockedReasonFilter,
      dateFilter,
    },
  };
}

/** How many filter dimensions a saved query constrains, for summaries. */
export function issueViewFilterCount(
  query: Record<string, unknown>,
  scopeVariant?: string | null,
): number {
  const { raw } = baselineFromQuery(query, scopeVariant);
  return (
    [
      raw.assigneeTypeFilter !== "all",
      raw.statusFilters.length,
      raw.priorityFilters.length,
      raw.assigneeFilters.length || raw.includeNoAssignee,
      raw.creatorFilters.length,
      raw.projectFilters.length || raw.includeNoProject,
      raw.projectStatusFilters.length,
      raw.labelFilters.length,
      raw.relationFilters.length,
      raw.dueDateFilters.length,
      raw.agentRunningFilter,
      raw.agentIdleFilter,
      raw.unreadFilter,
      raw.blockedReasonFilter,
      raw.dateFilter,
    ].filter(Boolean).length +
    Object.keys(raw.propertyFilters).length +
    countAdvancedConditions(raw.advancedFilter)
  );
}
