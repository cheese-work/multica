import { useId, useState } from "react";
import { ChevronDown } from "@multica/ui/icons";
import { cn } from "@multica/ui/lib/utils";
import { countDiffLines } from "@multica/core/issues/decision-artifacts";
import { workflowStepTarget } from "@multica/core/issues/decision-action-preview";
import type { DecisionConfigChange } from "@multica/core/types";
import { useT } from "../../i18n";
import { DiffRows, type DiffHunkLines } from "./diff-hunks";

// The value that will be written, as the server stored it: text as is, lines one per row, JSON indented.
function wholeText({ diff_kind, after }: DecisionConfigChange): string {
  if (typeof after === "string") return after;
  if (diff_kind === "lines" && Array.isArray(after)) return after.map(String).join("\n");
  return JSON.stringify(after, null, 2) ?? "";
}

type SectionItem = { name: string; start_line?: number; end_line?: number };

// The server's section scope (meta.section), or undefined when it is absent or malformed.
function sectionScope(meta: DecisionConfigChange["meta"]): { kind: string; items: SectionItem[] } | undefined {
  const section = meta?.section;
  if (typeof section !== "object" || section === null) return undefined;
  const { kind, items } = section as { kind?: unknown; items?: unknown };
  if (typeof kind !== "string" || !Array.isArray(items) || items.length === 0) return undefined;
  const wellFormed = items.every((item) => typeof item === "object" && item !== null && typeof (item as SectionItem).name === "string");
  return wellFormed ? { kind, items: items as SectionItem[] } : undefined;
}

// Only the section the server says changed, as written. Anything the scope does not fit (a range past
// the text, a step or key the value lacks, an unknown kind) opens the whole value: showing more is safe.
function sectionText(change: DecisionConfigChange): string | undefined {
  const scope = sectionScope(change.meta);
  if (!scope) return undefined;
  const { after } = change;
  const names = new Set(scope.items.map((item) => item.name));
  switch (scope.kind) {
    case "heading": {
      if (typeof after !== "string") return undefined;
      const lines = after.replace(/\r\n/g, "\n").replace(/\n$/, "").split("\n");
      const chunks = scope.items.map(({ start_line: start, end_line: end }) =>
        Number.isInteger(start) && Number.isInteger(end) && start! >= 1 && start! <= end! && end! <= lines.length
          ? lines.slice(start! - 1, end!).join("\n")
          : undefined);
      return chunks.every((chunk) => chunk !== undefined) ? chunks.join("\n\n") : undefined;
    }
    case "step": {
      if (!Array.isArray(after)) return undefined;
      const steps = after.filter((step) => typeof step === "object" && step !== null && names.has((step as { status_key?: string }).status_key ?? ""));
      return steps.length === names.size ? JSON.stringify(steps, null, 2) : undefined;
    }
    case "key": {
      if (typeof after !== "object" || after === null || Array.isArray(after)) return undefined;
      const picked = Object.fromEntries(Object.entries(after).filter(([key]) => names.has(key)));
      return Object.keys(picked).length === names.size ? JSON.stringify(picked, null, 2) : undefined;
    }
    default:
      return undefined;
  }
}

function resultText(change: DecisionConfigChange): string {
  return sectionText(change) ?? wholeText(change);
}

// The server's counts of a text change, in the unit it counted in. Shown as sent, never recounted;
// anything but non-negative whole numbers in a known unit is not shown.
function serverCounts(meta: DecisionConfigChange["meta"]): { before: number; after: number; cap?: number } | undefined {
  const { unit, chars_before: before, chars_after: after, cap } = meta ?? {};
  const count = (value: unknown): value is number => typeof value === "number" && Number.isSafeInteger(value) && value >= 0;
  if (unit !== "code_points" || !count(before) || !count(after)) return undefined;
  return { before, after, ...(count(cap) ? { cap } : {}) };
}

type BatchItem = {
  index: number;
  field: string;
  targetId: string;
  targetName: string;
  keys: string[];
  diff: DiffHunkLines[];
};

// The per-target summaries of a config.batch_write preview (meta.items), as the server stored them.
// A list that is absent or malformed in any item is undefined: the viewer then shows the whole diff.
function batchItems(change: DecisionConfigChange): BatchItem[] | undefined {
  if (change.field !== "config.batch_write") return undefined;
  const raw = change.meta?.items;
  if (!Array.isArray(raw) || raw.length === 0) return undefined;
  const items: BatchItem[] = [];
  for (const entry of raw) {
    if (typeof entry !== "object" || entry === null) return undefined;
    const { index, field, target_id: targetId, target_name: targetName, keys, diff } = entry as Record<string, unknown>;
    if (typeof index !== "number" || typeof field !== "string" || typeof targetId !== "string" || typeof targetName !== "string") return undefined;
    if (!Array.isArray(diff) || !diff.every(isHunk)) return undefined;
    const keyList = Array.isArray(keys) && keys.every((key) => typeof key === "string") ? (keys as string[]) : [];
    items.push({ index, field, targetId, targetName, keys: keyList, diff: diff as DiffHunkLines[] });
  }
  return items;
}

function isHunk(value: unknown): value is DiffHunkLines {
  if (typeof value !== "object" || value === null) return false;
  const { old_start: oldStart, new_start: newStart, lines } = value as Record<string, unknown>;
  return typeof oldStart === "number" && typeof newStart === "number" && Array.isArray(lines)
    && lines.every((line) => typeof line === "string" && line.length > 0 && " +-".includes(line[0]!));
}

/**
 * The collapsible per-target list of a batch write: one row per governed target, named from the live
 * row by the server, each opening its own changed rows. The raw aggregate stays behind Show full.
 */
function BatchItemList({ items, fieldLabel }: { items: BatchItem[]; fieldLabel: (field: string) => string }) {
  const { t } = useT("chat");
  const baseId = useId();
  const [open, setOpen] = useState<ReadonlySet<number>>(new Set());
  const toggle = (index: number) =>
    setOpen((current) => {
      const next = new Set(current);
      if (!next.delete(index)) next.add(index);
      return next;
    });
  return (
    <ul aria-label={t(($) => $.decision.config_change.batch_items)} data-testid="config-change-batch-items" className="space-y-1.5">
      {items.map((item) => {
        const { added, removed } = countDiffLines(item.diff);
        const expanded = open.has(item.index);
        const regionId = `${baseId}-${item.index}`;
        return (
          <li key={item.index} data-testid="config-change-batch-item" className="rounded-lg border border-surface-border px-2.5 py-1.5">
            <div className="flex flex-wrap items-center justify-between gap-x-2 gap-y-1">
              <p className="min-w-0 break-words text-label">
                <span className="font-semibold">{item.targetName}</span>{" "}
                <span className="text-caption text-muted-foreground">{fieldLabel(item.field)} +{added} −{removed}</span>
              </p>
              {/* ui-pattern-ref: allow inline disclosure toggle (aria-expanded) matching the card Details link; Button has no text-disclosure variant */}
              <button
                type="button"
                aria-expanded={expanded}
                aria-controls={regionId}
                onClick={() => toggle(item.index)}
                className="inline-flex min-h-9 items-center rounded-lg border border-surface-border px-3 text-label font-semibold hover:bg-muted focus-visible:outline-2 focus-visible:outline-ring"
              >
                {expanded ? t(($) => $.decision.config_change.batch_item_hide) : t(($) => $.decision.config_change.batch_item_show)}{" "}
                <span className="sr-only">{item.targetName}</span>
              </button>
            </div>
            <div id={regionId} hidden={!expanded} className="mt-1.5 space-y-1">
              {expanded && (
                <>
                  {item.keys.length > 0 && (
                    <p className="break-all text-caption text-muted-foreground">
                      {t(($) => $.decision.config_change.keys)}: <code className="font-mono">{item.keys.join(", ")}</code>
                    </p>
                  )}
                  {item.diff.length === 0 ? (
                    <p className="text-caption text-muted-foreground">{t(($) => $.decision.config_change.no_changes)}</p>
                  ) : (
                    <DiffRows hunks={item.diff} label={t(($) => $.decision.config_change.changes_region, { field: item.targetName })} />
                  )}
                </>
              )}
            </div>
          </li>
        );
      })}
    </ul>
  );
}

/**
 * The "you are approving" viewer for a config change (design direction B v9). It shows what the server
 * stored as the preview: the field, the target, the changed rows only (old struck through, new in a
 * chip; `DiffRows`, built on the same hunks as the artifact viewer). The target shows by name, never by id.
 * One collapsed Technical details toggle holds the raw ids, the digest and a Show full button that opens
 * the value that will be written, only the changed section when the server scoped one (CHE-5703),
 * with no − or + marks. Everything is rendered as text.
 */
export function ConfigChangeViewer({ change }: { change: DecisionConfigChange }) {
  const { t } = useT("chat");
  const fullId = useId();
  const technicalId = useId();
  const [showFull, setShowFull] = useState(false);
  const [showTechnical, setShowTechnical] = useState(false);

  const fieldLabel = (name: string): string => {
    switch (name) {
      case "agent.instructions": return t(($) => $.decision.config_change.field_agent_instructions);
      case "squad.instructions": return t(($) => $.decision.config_change.field_squad_instructions);
      case "workspace.context": return t(($) => $.decision.config_change.field_workspace_context);
      case "workflow.steps": return t(($) => $.decision.config_change.field_workflow_steps);
      case "workflow.instructions": return t(($) => $.decision.config_change.field_workflow_instructions);
      case "workflow.budget": return t(($) => $.decision.config_change.field_workflow_budget);
      case "workspace.routing_agent": return t(($) => $.decision.config_change.field_workspace_routing_agent);
      case "workspace.delegated_writes": return t(($) => $.decision.config_change.field_workspace_delegated_writes);
      case "agent.skills": return t(($) => $.decision.config_change.field_agent_skills);
      case "agent.skills_trim_batch": return t(($) => $.decision.config_change.field_agent_skills_trim_batch);
      case "workspace.settings": return t(($) => $.decision.config_change.field_workspace_settings);
      case "config.batch_delete": return t(($) => $.decision.config_change.field_config_batch_delete);
      case "config.batch_write": return t(($) => $.decision.config_change.field_config_batch_write);
      default: return name;
    }
  };
  const field = fieldLabel(change.field);
  const items = batchItems(change);
  const stepTarget = change.field === "workflow.instructions" ? workflowStepTarget(change) : undefined;
  const { added, removed } = countDiffLines(change.diff);
  const counts = serverCounts(change.meta);
  const number = new Intl.NumberFormat();
  // The server names the single target from its live row; a change it could not name shows no target line, never the raw id.
  const targetName = typeof change.meta?.target_name === "string" ? change.meta.target_name.trim() : "";
  return (
    <div data-testid="config-change-viewer" className="space-y-2 rounded-lg border border-surface-border p-2.5 text-label">
      <div className="space-y-0.5">
        <p className="font-semibold">{field} <span className="text-caption font-normal text-muted-foreground">+{added} −{removed}</span></p>
        {items ? (
          <p data-testid="config-change-batch-count" className="text-caption text-muted-foreground">
            {t(($) => $.decision.config_change.batch_count, { count: items.length })}
          </p>
        ) : targetName ? (
          <p data-testid="config-change-target" className="break-words text-caption text-muted-foreground">
            {t(($) => $.decision.config_change.target)}: <span className="font-semibold text-foreground">{targetName}</span>
          </p>
        ) : null}
        {stepTarget && (
          <>
            <p data-testid="config-change-workflow" className="break-all text-caption text-muted-foreground">
              {t(($) => $.decision.config_change.workflow)}: <span className="font-semibold text-foreground">{stepTarget.workflowName}</span>
            </p>
            <p data-testid="config-change-status" className="break-all text-caption text-muted-foreground">
              {t(($) => $.decision.config_change.step_status)}: <code className="font-mono">{stepTarget.statusKey}</code>
            </p>
          </>
        )}
        {counts && (
          <p data-testid="config-change-counts" className="text-caption text-muted-foreground">
            {counts.cap === undefined
              ? t(($) => $.decision.config_change.counts, { before: number.format(counts.before), after: number.format(counts.after) })
              : t(($) => $.decision.config_change.counts_cap, { before: number.format(counts.before), after: number.format(counts.after), cap: number.format(counts.cap) })}
          </p>
        )}
        {change.keys.length > 0 && (
          <p data-testid="config-change-keys" className="break-all text-caption text-muted-foreground">
            {t(($) => $.decision.config_change.keys)}: <code className="font-mono">{change.keys.join(", ")}</code>
          </p>
        )}
      </div>
      {items ? (
        <BatchItemList items={items} fieldLabel={fieldLabel} />
      ) : change.diff.length === 0 ? (
        <p className="text-caption text-muted-foreground">
          {change.meta?.whitespace_only === true
            ? t(($) => $.decision.config_change.whitespace_only)
            : t(($) => $.decision.config_change.no_changes)}
        </p>
      ) : (
        <DiffRows hunks={change.diff} label={t(($) => $.decision.config_change.changes_region, { field })} />
      )}
      {/* ui-pattern-ref: allow inline disclosure toggle (aria-expanded) matching the card Details link; Button has no text-disclosure variant */}
      <button
        type="button"
        aria-expanded={showTechnical}
        aria-controls={technicalId}
        onClick={() => setShowTechnical((open) => !open)}
        className="inline-flex min-h-9 items-center gap-1 text-label text-muted-foreground hover:text-foreground focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring"
      >
        <ChevronDown className={cn("size-4 transition-transform duration-200 motion-reduce:transition-none", !showTechnical && "-rotate-90")} aria-hidden />
        <span className="font-medium">{t(($) => $.decision.config_change.technical_details)}</span>
      </button>
      <div id={technicalId} hidden={!showTechnical} className="space-y-2">
        {showTechnical && (
          <>
            <dl className="space-y-0.5 break-all text-caption text-muted-foreground">
              {!items && (
                <div>
                  <dt className="inline">{t(($) => $.decision.config_change.target_id)}: </dt>
                  <dd className="inline"><code className="font-mono">{change.target_id}</code></dd>
                </div>
              )}
              <div>
                <dt className="inline">{t(($) => $.decision.config_change.digest)}: </dt>
                <dd className="inline"><code className="font-mono">{change.sha256}</code></dd>
              </div>
            </dl>
            {/* ui-pattern-ref: allow inline disclosure toggle (aria-expanded) matching the card Details link; Button has no text-disclosure variant */}
            <button
              type="button"
              aria-expanded={showFull}
              aria-controls={fullId}
              onClick={() => setShowFull((open) => !open)}
              className="inline-flex min-h-9 items-center rounded-lg border border-surface-border px-3 text-label font-semibold hover:bg-muted focus-visible:outline-2 focus-visible:outline-ring"
            >
              {showFull ? t(($) => $.decision.config_change.hide_full) : t(($) => $.decision.config_change.show_full)}
            </button>
            <div id={fullId} hidden={!showFull}>
              {showFull && (
                <div
                  role="region"
                  tabIndex={0}
                  aria-label={t(($) => $.decision.config_change.result_region)}
                  className="max-h-72 overflow-auto whitespace-pre-wrap break-words rounded-lg border border-surface-border bg-surface px-3 py-2.5 font-mono text-caption focus-visible:outline-2 focus-visible:outline-ring"
                >
                  {resultText(change)}
                </div>
              )}
            </div>
          </>
        )}
      </div>
    </div>
  );
}
