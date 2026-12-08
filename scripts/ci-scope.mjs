#!/usr/bin/env node
// Path filtering and aggregate gates share this fail-closed decision contract.
import { appendFileSync, readFileSync, realpathSync } from "node:fs";
import { fileURLToPath } from "node:url";

export const filters = JSON.parse(
  readFileSync(new URL("../.github/ci-paths.json", import.meta.url), "utf8"),
);

// Scopes whose jobs run candidate code on the shared self-hosted X99 runner
// (script-checks, frontend-quality). Untrusted upstream-sync/* heads (CHE-1381)
// never select them; the aggregate gates then expect "skipped" for both.
const X99_SCOPES = ["scripts", "quality_only"];

// Main pushes (CHE-11344), schedule and manual runs select every scope directly,
// without path filtering or merge-group reuse.
export function decideScopes(event, filtered, headRef = "") {
  const full = event === "schedule" || event === "workflow_dispatch" || (event === "push" && headRef === "main");
  if (!full && event !== "push" && event !== "pull_request") {
    throw new Error(`Unsupported CI event: ${event}`);
  }
  const outputs = { full: String(full) };
  for (const scope of Object.keys(filters)) {
    if (!full && filtered[scope] !== "true" && filtered[scope] !== "false") {
      throw new Error(`Missing or invalid path-filter result: ${scope}`);
    }
    outputs[scope] = full ? "true" : filtered[scope];
  }
  // Product builds already install dependencies and run the shared checks.
  // Only allocate a separate runner when quality is the sole frontend work.
  outputs.quality_only = String(outputs.quality === "true" && outputs.frontend === "false");
  // Full-suite jobs (CHE-4874): a PR runs one only when its own scope changed;
  // main pushes, schedule and dispatch keep the whole suite.
  for (const scope of ["backend", "frontend", "sqlc"]) {
    outputs[`push_${scope}`] = String(event !== "pull_request" || outputs[scope] === "true");
  }
  if (headRef.startsWith("upstream-sync/")) {
    for (const scope of X99_SCOPES) outputs[scope] = "false";
  }
  return outputs;
}

export function checkGate(needs, jobScopes) {
  if (needs.changes?.result !== "success") {
    throw new Error("Path filtering did not succeed");
  }
  for (const [job, scope] of Object.entries(jobScopes)) {
    // "always" marks a job with no job-level `if:` scoping at all (CHE-748
    // moved several jobs off Blacksmith onto free GitHub-hosted runners and
    // dropped their path-filter guard at the same time) -- it always runs
    // and must always succeed, independent of any path-filter output.
    if (scope === "always") {
      if (needs[job]?.result !== "success") {
        throw new Error(`${job}: expected success, got ${needs[job]?.result ?? "missing"}`);
      }
      continue;
    }
    const selected = needs.changes.outputs?.[scope];
    if (selected !== "true" && selected !== "false") {
      throw new Error(`Missing or invalid scope: ${scope}`);
    }
    const expected = selected === "true" ? "success" : "skipped";
    if (needs[job]?.result !== expected) {
      throw new Error(`${job}: expected ${expected}, got ${needs[job]?.result ?? "missing"}`);
    }
  }
  // A newly added dependency must have a declared scope before the gate can pass.
  for (const job of Object.keys(needs)) {
    if (job !== "changes" && !Object.hasOwn(jobScopes, job)) {
      throw new Error(`Unchecked dependency: ${job}`);
    }
  }
}

if (process.argv[1] && realpathSync(process.argv[1]) === realpathSync(fileURLToPath(import.meta.url))) {
  try {
    switch (process.argv[2]) {
      case "decide": {
        const outputs = decideScopes(process.env.EVENT_NAME, JSON.parse(process.env.FILTER_RESULTS), process.env.HEAD_REF);
        appendFileSync(process.env.GITHUB_OUTPUT,
          Object.entries(outputs).map(([key, value]) => `${key}=${value}\n`).join(""));
        break;
      }
      case "gate":
        checkGate(JSON.parse(process.env.NEEDS_JSON), JSON.parse(process.env.JOB_SCOPES));
        console.log("All selected CI jobs succeeded; only unselected jobs were skipped.");
        break;
      default:
        throw new Error("Usage: node scripts/ci-scope.mjs decide|gate");
    }
  } catch (error) {
    console.error(error.message);
    process.exitCode = 1;
  }
}
