"use client";

import type { TaskProvenance } from "@multica/core/types";
import { useT } from "../../i18n";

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
  const parts = [p.runtime_name, p.model, p.thinking_level, `${presetLabel}: ${p.preset_name}`].filter(
    (v): v is string => Boolean(v),
  );
  const full = [
    [t(($) => $.transcript.details_runtime), p.runtime_name],
    [t(($) => $.transcript.details_host), p.host_name],
    [t(($) => $.transcript.details_model), p.model],
    [t(($) => $.transcript.details_reasoning), p.thinking_level],
    [t(($) => $.transcript.details_preset), p.preset_name],
    [t(($) => $.transcript.details_context_cap), p.context_cap],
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
  const rows: [string, string | null][] = [
    [t(($) => $.transcript.details_runtime), provenance.runtime_name],
    [t(($) => $.transcript.details_host), provenance.host_name],
    [t(($) => $.transcript.details_model), provenance.model],
    [t(($) => $.transcript.details_reasoning), provenance.thinking_level],
    [t(($) => $.transcript.details_context_cap), provenance.context_cap],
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
