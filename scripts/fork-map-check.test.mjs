import assert from "node:assert/strict";
import { existsSync, readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import test from "node:test";
import { checkForkMap, extractLedgerDate, listSettingsTabs, MAX_LINES, runCli } from "./fork-map-check.mjs";

const REPO_ROOT = fileURLToPath(new URL("..", import.meta.url));
const NOW = new Date("2026-12-07T12:00:00+07:00");

test("checkForkMap passes when tabs are covered, <= 150 lines, and pin is fresh", () => {
  const tabs = ["account-tab.tsx", "guard-tab.tsx"];
  const mapText = "Pin date: 2026-12-07\n| account-tab.tsx |\n| guard-tab.tsx |\n";
  const res = checkForkMap({ mapText, tabs, featuresDate: "2026-12-07", overlapDate: "2026-12-07", now: NOW });
  assert.equal(res.ok, true);
  assert.deepEqual(res.errors, []);
  assert.deepEqual(res.warnings, []);
});

test("checkForkMap fails when a settings tab is omitted", () => {
  const tabs = ["account-tab.tsx", "guard-tab.tsx", "provider-breakers-tab.tsx"];
  const mapText = "Pin date: 2026-12-07\n| account-tab.tsx |\n| guard-tab.tsx |\n";
  const res = checkForkMap({ mapText, tabs, now: NOW });
  assert.equal(res.ok, false);
  assert.equal(res.structuralOk, false);
  assert.match(res.errors.join("\n"), /provider-breakers-tab\.tsx/);
});

test("checkForkMap does not treat a prefixed tab name as covering its suffix tab", () => {
  const tabs = ["background-agents-tab.tsx", "personal-background-agents-tab.tsx"];
  const mapText = "Pin date: 2026-12-07\n| `personal-background-agents-tab.tsx` |\n";
  const res = checkForkMap({ mapText, tabs, now: NOW });
  assert.equal(res.ok, false);
  assert.equal(res.structuralOk, false);
  assert.deepEqual(res.errors, ["docs/fork/FORK-MAP.md omits settings tab(s): background-agents-tab.tsx"]);
});

test("checkForkMap flags stale pin older than 14 days and ledger date drift", () => {
  const tabs = ["guard-tab.tsx"];
  const mapText = "Pin date: 2026-11-09\n| guard-tab.tsx |\n";
  const res = checkForkMap({ mapText, tabs, featuresDate: "2026-11-02", overlapDate: "2026-11-09", now: NOW });
  assert.equal(res.ok, false);
  assert.equal(res.stale, true);
  assert.match(res.warnings.join("\n"), /2026-11-09/);
  assert.match(res.warnings.join("\n"), /FORK-FEATURES\.md pin date 2026-11-02 differs/);
});

test("checkForkMap fails when FORK-MAP.md exceeds 150 lines", () => {
  const tabs = ["guard-tab.tsx"];
  const mapText = ["Pin date: 2026-12-07", "guard-tab.tsx", ...Array.from({ length: MAX_LINES }, (_, i) => `line ${i}`)].join("\n");
  const res = checkForkMap({ mapText, tabs, now: NOW });
  assert.equal(res.ok, false);
  assert.match(res.errors.join("\n"), /152 lines \(cap 150\)/);
});

test("live docs/fork/FORK-MAP.md passes sync check against live settings tabs and ledgers", () => {
  const mapPath = `${REPO_ROOT}/docs/fork/FORK-MAP.md`;
  assert.equal(existsSync(mapPath), true, "docs/fork/FORK-MAP.md must exist");
  const mapText = readFileSync(mapPath, "utf8");
  const featuresDate = extractLedgerDate(readFileSync(`${REPO_ROOT}/docs/fork/FORK-FEATURES.md`, "utf8"));
  const overlapDate = extractLedgerDate(readFileSync(`${REPO_ROOT}/docs/fork/UPSTREAM-OVERLAP.md`, "utf8"));
  const tabs = listSettingsTabs(REPO_ROOT);
  assert.ok(tabs.length > 0, "expected *-tab.tsx files");
  const prelim = checkForkMap({ mapText, tabs, featuresDate, overlapDate, now: NOW });
  assert.ok(prelim.pinDate, "expected pin date in FORK-MAP.md");
  const pinNow = new Date(`${prelim.pinDate}T12:00:00+07:00`);
  const res = checkForkMap({ mapText, tabs, featuresDate, overlapDate, now: pinNow });
  assert.deepEqual(res.errors, []);
  assert.deepEqual(res.warnings, []);
  assert.equal(res.ok, true);
  assert.equal(runCli([], { repoRoot: REPO_ROOT, now: pinNow, quiet: true }), 0);
  assert.equal(runCli(["--warn-stale"], { repoRoot: REPO_ROOT, now: NOW, quiet: true }), 0);
});
