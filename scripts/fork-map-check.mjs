#!/usr/bin/env node
// Verifies docs/fork/FORK-MAP.md stays <= 150 lines, names every
// packages/views/settings/components/*-tab.tsx file, and stays date-synced with docs/fork/.
import { existsSync, readdirSync, readFileSync, realpathSync } from "node:fs";
import { join } from "node:path";
import { fileURLToPath } from "node:url";

export const MAX_LINES = 150;
export const MAX_STALE_DAYS = 14;

const MAP_PIN_RE = /^(?:-\s+)?(?:Pin date|Fork pin|Refresh):\s*(?:`[^`]*`\s*\()?(\d{4}-\d{2}-\d{2})\b/im;
const LEDGER_PIN_RE = /^##\s+Refresh\s+(\d{4}-\d{2}-\d{2})\b|^-\s+Refresh\s+(\d{4}-\d{2}-\d{2}):/im;
const TABS_DIR = "packages/views/settings/components";
const MAP_PATH = "docs/fork/FORK-MAP.md";
const FEATURES_PATH = "docs/fork/FORK-FEATURES.md";
const OVERLAP_PATH = "docs/fork/UPSTREAM-OVERLAP.md";

export function listSettingsTabs(repoRoot) {
  return readdirSync(join(repoRoot, TABS_DIR))
    .filter((name) => name.endsWith("-tab.tsx"))
    .sort();
}

export function extractLedgerDate(text) {
  const m = LEDGER_PIN_RE.exec(text.replace(/\r\n?/g, "\n"));
  return m ? (m[1] ?? m[2]) : null;
}

export function checkForkMap({
  mapText,
  tabs,
  featuresDate = null,
  overlapDate = null,
  now = new Date(),
  maxLines = MAX_LINES,
  maxStaleDays = MAX_STALE_DAYS,
}) {
  const errors = [];
  const warnings = [];
  const normalized = mapText.replace(/\r\n?/g, "\n");
  const lines = normalized.endsWith("\n") ? normalized.slice(0, -1).split("\n") : normalized.split("\n");

  if (lines.length > maxLines) {
    errors.push(`${MAP_PATH} has ${lines.length} lines (cap ${maxLines})`);
  }

  const escapeRegExp = (s) => s.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  const missingTabs = tabs.filter((tab) => !new RegExp(`(?<![\\w-])${escapeRegExp(tab)}(?![\\w-])`).test(normalized));
  if (missingTabs.length > 0) {
    errors.push(`${MAP_PATH} omits settings tab(s): ${missingTabs.join(", ")}`);
  }

  const m = MAP_PIN_RE.exec(normalized);
  let pinDate = null;
  let ageDays = null;
  if (!m) {
    errors.push(`${MAP_PATH} is missing a pin date line (Pin date: YYYY-MM-DD)`);
  } else {
    pinDate = m[1];
    const pinMs = Date.parse(`${pinDate}T00:00:00+07:00`);
    if (Number.isNaN(pinMs)) {
      errors.push(`${MAP_PATH} has invalid pin date: ${pinDate}`);
    } else {
      ageDays = (now.getTime() - pinMs) / 86_400_000;
      if (ageDays > maxStaleDays) {
        warnings.push(`${MAP_PATH} pin date ${pinDate} is ${ageDays.toFixed(1)} days old (> ${maxStaleDays} days)`);
      }
    }
  }

  for (const [label, ledgerDate] of [[FEATURES_PATH, featuresDate], [OVERLAP_PATH, overlapDate]]) {
    if (ledgerDate === null) continue;
    if (!ledgerDate) {
      errors.push(`${label} is missing a Refresh YYYY-MM-DD pin date`);
    } else if (pinDate && ledgerDate !== pinDate) {
      warnings.push(`${label} pin date ${ledgerDate} differs from ${MAP_PATH} (${pinDate})`);
    }
  }

  return {
    ok: errors.length === 0 && warnings.length === 0,
    structuralOk: errors.length === 0,
    stale: warnings.length > 0,
    lineCount: lines.length,
    tabCount: tabs.length,
    pinDate,
    ageDays,
    errors,
    warnings,
  };
}

export function runCli(argv = [], { repoRoot = process.cwd(), now = new Date(), quiet = false } = {}) {
  const warnStale = argv.includes("--warn-stale");
  let mapText;
  try {
    mapText = readFileSync(join(repoRoot, MAP_PATH), "utf8");
  } catch (err) {
    console.error(`fork-map-check: cannot read ${MAP_PATH}: ${err.message}`);
    return 1;
  }

  const readLedgerDate = (relPath) => {
    const full = join(repoRoot, relPath);
    if (!existsSync(full)) return null;
    return extractLedgerDate(readFileSync(full, "utf8")) ?? "";
  };

  const tabs = listSettingsTabs(repoRoot);
  const res = checkForkMap({
    mapText,
    tabs,
    featuresDate: readLedgerDate(FEATURES_PATH),
    overlapDate: readLedgerDate(OVERLAP_PATH),
    now,
  });

  for (const err of res.errors) console.error(`::error::fork-map-check: ${err}`);
  for (const warn of res.warnings) {
    console.error(`${warnStale ? "::warning::" : "::error::"}fork-map-check: ${warn}`);
  }

  const failed = res.errors.length > 0 || (!warnStale && res.warnings.length > 0);
  if (!failed && !quiet) {
    const age = res.ageDays === null ? "unknown" : `${res.ageDays.toFixed(1)}d`;
    console.log(`fork-map-check: OK (${res.lineCount}/${MAX_LINES} lines, ${res.tabCount}/${res.tabCount} settings tabs, pin ${res.pinDate}, age ${age})`);
  }
  return failed ? 1 : 0;
}

if (process.argv[1] && realpathSync(process.argv[1]) === realpathSync(fileURLToPath(import.meta.url))) {
  process.exitCode = runCli(process.argv.slice(2), { repoRoot: fileURLToPath(new URL("..", import.meta.url)) });
}
