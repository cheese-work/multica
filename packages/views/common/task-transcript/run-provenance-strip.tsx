"use client";

import type { TaskProvenance, TaskSessionResume } from "@multica/core/types";
import { useT } from "../../i18n";

/** `reused`, or `fresh (claude_cache_ttl)`; ` · step changed` when the workflow step moved. */
function sessionDetail(sr: TaskSessionResume, state: string, stepChanged: string): string {
  const base = sr.reused ? state : `${state} (${sr.reason})`;
  return sr.step_changed ? `${base} · ${stepChanged}` : base;
}

/**
 * One scannable line — `runtime · model · reasoning · preset: name` — with the
 * full record (host and context cap included) on hover. Pure display of the
 * server's provenance; unrecorded parts are skipped, and nothing renders when
 * the backend predates the field.
 */
export function RunProvenanceStrip({ provenance }: { provenance?: TaskProvenance }) {
  const { t } = useT("agents");
  if (!provenance) return null;
  const p = provenance;
  const presetLabel = t(($) => $.transcript.details_preset).toLowerCase();
  const sessionLabel = t(($) => $.transcript.details_session).toLowerCase();
  const sr = p.session_resume;
  const sessionState = sr ? t(($) => (sr.reused ? $.transcript.session_reused : $.transcript.session_fresh)) : null;
  const parts = [
    p.runtime_name,
    p.model,
    p.thinking_level,
    `${presetLabel}: ${p.preset_name}`,
    sessionState ? `${sessionLabel}: ${sessionState}` : null,
  ].filter(
    (v): v is string => Boolean(v),
  );
  const full = [
    [t(($) => $.transcript.details_runtime), p.runtime_name],
    [t(($) => $.transcript.details_host), p.host_name],
    [t(($) => $.transcript.details_model), p.model],
    [t(($) => $.transcript.details_reasoning), p.thinking_level],
    [t(($) => $.transcript.details_preset), p.preset_name],
    [t(($) => $.transcript.details_context_cap), p.context_cap],
    [t(($) => $.transcript.details_session), sr ? sessionDetail(sr, sessionState ?? "", t(($) => $.transcript.session_step_changed)) : null],
  ]
    .filter((row): row is [string, string] => Boolean(row[1]))
    .map(([label, value]) => `${label}: ${value}`)
    .join("\n");
  return (
    <span
      data-testid="run-provenance"
      title={full}
      className="min-w-0 truncate font-mono text-micro text-muted-foreground"
    >
      {parts.join(" · ")}
    </span>
  );
}

/** Detail rows for the run-info popover, same grid as the preset rows. */
export function RunProvenanceDetails({ provenance }: { provenance?: TaskProvenance }) {
  const { t } = useT("agents");
  if (!provenance) return null;
  const sr = provenance.session_resume;
  const rows: [string, string | null][] = [
    [t(($) => $.transcript.details_runtime), provenance.runtime_name],
    [t(($) => $.transcript.details_host), provenance.host_name],
    [t(($) => $.transcript.details_model), provenance.model],
    [t(($) => $.transcript.details_reasoning), provenance.thinking_level],
    [t(($) => $.transcript.details_context_cap), provenance.context_cap],
    [
      t(($) => $.transcript.details_session),
      sr ? sessionDetail(sr, t(($) => (sr.reused ? $.transcript.session_reused : $.transcript.session_fresh)), t(($) => $.transcript.session_step_changed)) : null,
    ],
  ];
  return (
    <>
      <div className="my-2 h-px bg-border" />
      {rows.map(([label, value]) =>
        value ? (
          <div key={label} className="grid grid-cols-[4.5rem_minmax(0,1fr)] items-start gap-3 py-0.5">
            <span className="text-muted-foreground">{label}</span>
            <span className="min-w-0 select-text break-all text-foreground">{value}</span>
          </div>
        ) : null,
      )}
    </>
  );
}
