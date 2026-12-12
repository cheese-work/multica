import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { existsSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";
import { decideScopes, filters } from "./ci-scope.mjs";

// CHE-4498 / CHE-11344: active no-queue mode on `main`.
// Full CI runs on every push to `main` with SHA-specific uncancelled concurrency, no `merge_group`,
// and no dependence on `CI_PUSH_FULL`.
const root = (path) => fileURLToPath(new URL(`../${path}`, import.meta.url));
const fallback = (name) => readFileSync(root(`.github/fallback/${name}`), "utf8");
const ci = readFileSync(root(".github/workflows/ci.yml"), "utf8");

test("obsolete unapplied fallback patch and ruleset payload are retired", () => {
  assert.equal(existsSync(root(".github/fallback/ci-push-trigger.patch")), false);
  assert.equal(existsSync(root(".github/fallback/ruleset-22854843-no-merge-queue.json")), false);
});

test("active ci.yml runs on push to main with SHA-specific uncancelled push concurrency and no merge_group", () => {
  const triggers = ci.slice(0, ci.indexOf("\njobs:"));
  assert.match(triggers, /^  push:\n    branches: \[main\]$/m);
  assert.doesNotMatch(triggers, /^  merge_group:/m);
  for (const trigger of ["pull_request", "schedule", "workflow_dispatch"]) {
    assert.match(triggers, new RegExp(`^  ${trigger}:`, "m"));
  }
  const group = triggers.match(/^  group: (.+)$/m)[1];
  assert.match(group, /github\.event_name == 'push' && github\.sha/);
  assert.match(group, /^\$\{\{ github\.event_name == 'workflow_dispatch' && 'ci-dispatch' \|\| /);
  assert.match(triggers, /cancel-in-progress: \$\{\{ github\.event_name != 'workflow_dispatch' && github\.event_name != 'push' \}\}/);
});

test("main push selects full CI for every scope even when all path filters are false", () => {
  const none = Object.fromEntries(Object.keys(filters).map((scope) => [scope, "false"]));
  const outputs = decideScopes("push", none, "main");
  assert.equal(outputs.full, "true");
  for (const scope of Object.keys(filters)) assert.equal(outputs[scope], "true", scope);
  assert.equal(outputs.push_backend, "true");
  assert.equal(outputs.push_frontend, "true");
  assert.equal(outputs.push_sqlc, "true");
  // Other events/branches stay path-filtered; merge_group is unsupported.
  assert.equal(decideScopes("push", none, "feature").frontend, "false");
  assert.equal(decideScopes("pull_request", none, "main").frontend, "false");
  assert.throws(() => decideScopes("merge_group", none, "main"), /Unsupported/);
});

test("the decide CLI selects every scope on a main push without CI_PUSH_FULL even when path filters are all false", (context) => {
  const directory = mkdtempSync(join(tmpdir(), "no-queue-cli-"));
  context.after(() => rmSync(directory, { recursive: true, force: true }));
  const output = join(directory, "outputs");
  writeFileSync(output, "");
  const none = Object.fromEntries(Object.keys(filters).map((scope) => [scope, "false"]));
  const result = spawnSync(process.execPath, [fileURLToPath(new URL("./ci-scope.mjs", import.meta.url)), "decide"], {
    encoding: "utf8",
    env: { ...process.env, PATH: directory, EVENT_NAME: "push", GITHUB_REF: "refs/heads/main", HEAD_REF: "main",
      GITHUB_SHA: "a".repeat(40), GITHUB_REPOSITORY: "cheese-work/multica",
      FILTER_RESULTS: JSON.stringify(none), GITHUB_OUTPUT: output },
  });
  assert.equal(result.status, 0, result.stderr);
  const outputs = Object.fromEntries(readFileSync(output, "utf8").trim().split("\n").map((line) => line.split("=")));
  assert.equal(outputs.full, "true");
  for (const scope of Object.keys(filters)) assert.equal(outputs[scope], "true", scope);
});

test("no-queue doc describes active main-push mode, bounded main-push retry, and reactivation rules", () => {
  const doc = fallback("README.md");
  assert.match(doc, /active/i);
  assert.match(doc, /22854843/);
  assert.match(doc, /CHE-4270|CHE-11407/);
  assert.match(doc, /locale/i);
  assert.doesNotMatch(doc, /Not applied/);
});
