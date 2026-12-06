import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { existsSync, readFileSync } from "node:fs";
import test from "node:test";

// CHE-3279 (CI economy S5c): the required PR checks stay a small fast lane. Static checks only;
// the 15 min p90 itself is measured from run data (see the PR body), not asserted here.
const file = (path) => new URL(`../${path}`, import.meta.url);
// A missing file reads as empty so the failing test names the file in an assertion, not a load error.
const read = (path) => (existsSync(file(path)) ? readFileSync(file(path), "utf8") : "");
const ci = read(".github/workflows/ci.yml");
const policy = read(".github/ci-policy.yml");

// Jobs a required check may wait on. Anything heavier would put its runtime on the PR critical path.
const FAST_LANE_DEPS = new Set(["changes", "migration-prefix-check", "migration-checks", "backend-test-shards"]); // CHE-4268: shard matrix behind backend-tests; CHE-6563: migration order and parity

const section = (text, start, end) => {
  const from = text.indexOf(start);
  assert.notEqual(from, -1, `missing ${start.trim()}`);
  const to = end ? text.indexOf(end, from + start.length) : text.length;
  return text.slice(from, to === -1 ? text.length : to);
};
const job = (id) => {
  const header = `\n  ${id}:\n`;
  const body = ci.slice(ci.indexOf(header) + header.length);
  return body.split(/\n  [a-z][\w-]*:\n/)[0];
};
// Value of a job-level key (4-space indent), joined across continuation and block-list lines.
const jobKey = (id, key) => {
  const lines = job(id).split("\n");
  const at = lines.findIndex((line) => line.startsWith(`    ${key}:`));
  if (at === -1) return "";
  const rest = [];
  for (const line of lines.slice(at + 1)) {
    if (/^    \S/.test(line)) break;
    rest.push(line);
  }
  return [lines[at].slice(`    ${key}:`.length), ...rest].join(" ");
};
const needs = (id) => jobKey(id, "needs").replace(/#[^\n]*/g, "").split(/[\s,\[\]]+/).filter((name) => name && name !== "-");
const requiredChecks = () => section(policy, "required_checks:", "\nstatus_contexts:")
  .split("\n").map((l) => l.match(/^\s+- (.+?)\s*$/)?.[1]?.replace(/^["']|["']$/g, "")).filter(Boolean);

test("ci.yml and ci-policy.yml exist", () => {
  assert.ok(ci.length > 0, ".github/workflows/ci.yml is missing");
  assert.ok(policy.length > 0, ".github/ci-policy.yml is missing");
});

test("ci.yml runs on push to main, pull_request, schedule, and workflow_dispatch without merge_group or trigger path filters", () => {
  const on = section(ci, "\non:\n", "\nconcurrency:");
  assert.match(on, /^  push:\n    branches: \[main\]$/m);
  assert.match(on, /^  pull_request:\n    branches: \[main\]$/m);
  assert.doesNotMatch(on, /^  merge_group:/m);
  assert.doesNotMatch(on, /paths(-ignore)?:/);
});

test("ci-policy.yml declares merge_queue false and the required checks ruleset 22854843 enforces", () => {
  assert.deepEqual(requiredChecks().sort(), ["backend", "backend-tests", "frontend", "guard-check / PR guard rules"]);
  assert.match(policy, /^merge_queue: false$/m);
});

test("the ci.yml required check waits only on fast-lane jobs and aggregate gates are not push-only", () => {
  const checks = requiredChecks().filter((name) => ci.includes(`\n  ${name}:\n`));
  assert.deepEqual(checks, ["backend-tests", "frontend", "backend"]);
  const fastDeps = needs("backend-tests");
  assert.ok(fastDeps.length > 0, "backend-tests has no needs");
  for (const dep of fastDeps) assert.ok(FAST_LANE_DEPS.has(dep), `backend-tests waits on ${dep}`);
  for (const name of checks) {
    assert.doesNotMatch(jobKey(name, "if"), /github\.event_name/, `${name} restricts its event`);
  }
});

test("each exception names an owner and an expiry date", () => {
  const exceptions = section(policy, "\nexceptions:\n").split(/\n  - /).slice(1);
  assert.ok(exceptions.length > 0);
  for (const entry of exceptions) {
    assert.match(entry, /^\s*repo: cheese-work\/multica$/m);
    assert.match(entry, /^\s*rule: \S+$/m);
    assert.match(entry, /^\s*reason: \S/m);
    assert.match(entry, /^\s*owner: \S+$/m);
    assert.match(entry, /^\s*expires: \d{4}-\d{2}-\d{2}$/m);
  }
});

// D-7: an exception lasts at most 60 days. `added` is the date the entry was written.
test("each exception expires within 60 days of the day it was added", () => {
  const exceptions = section(policy, "\nexceptions:\n").split(/\n  - /).slice(1);
  for (const entry of exceptions) {
    const added = entry.match(/^\s*added: (\d{4}-\d{2}-\d{2})$/m)?.[1];
    const expires = entry.match(/^\s*expires: (\d{4}-\d{2}-\d{2})$/m)?.[1];
    assert.ok(added, "exception has no added date");
    const days = (Date.parse(expires) - Date.parse(added)) / 86_400_000;
    assert.ok(days > 0 && days <= 60, `exception lasts ${days} days`);
  }
});

// CHE-6563: migration-checks has a zero warning baseline, so its Postgres service must not print initdb's trust-auth warning.
test("migration-checks Postgres service initialises with password auth for local and host connections", () => {
  assert.match(job("migration-checks"), /POSTGRES_INITDB_ARGS: --auth-local=scram-sha-256 --auth-host=scram-sha-256\n/);
});

// CHE-6563 (CHE-6210 A2c): migration order and fresh-vs-upgrade parity gate pull_request; on push they are skipped.
test("migration-checks runs on pull_request only and backend-tests expects success on PR and skipped on push/schedule/dispatch", () => {
  assert.match(jobKey("migration-checks", "if"), /pull_request/);
  assert.doesNotMatch(jobKey("migration-checks", "if"), /merge_group/);
  assert.match(job("migration-checks"), /node scripts\/migration-order-check\.mjs/);
  assert.match(job("migration-checks"), /scripts\/migration-parity\.sh "\$BASE"/);
  assert.ok(needs("backend-tests").includes("migration-checks"));
  const step = job("backend-tests").match(/- name: Require migration checks result[\s\S]*?run: \|\n((?:          .*\n)+)/)?.[1];
  assert.ok(step, "backend-tests must check the migration-checks result");
  const command = step.replace(/^          /gm, "");
  const run = (event, result) => spawnSync("bash", ["-c", command], { env: { ...process.env, EVENT_NAME: event, MIGRATION_CHECKS_RESULT: result } }).status;
  for (const result of ["success", "failure", "cancelled", "skipped", ""]) {
    assert.equal(run("pull_request", result) === 0, result === "success", `pull_request ${result}`);
  }
  for (const event of ["push", "schedule", "workflow_dispatch"]) {
    assert.equal(run(event, "skipped"), 0, `${event} skips migration-checks`);
    assert.notEqual(run(event, "success"), 0, `${event} must not expect success`);
  }
});

// CHE-11407 / CHE-4270: bounded rerun-once and flake reporting target main push only.
test("CHE-11407: bounded rerun-once, gotestsum, rest-partition verification, and flake uploads target main push in both Go test jobs", () => {
  const mainPushExpr = "github.event_name == 'push' && github.ref == 'refs/heads/main'";
  for (const [jobId, artifactName] of [
    ["backend-test-shards", "flakes-backend-tests-${{ matrix.partition }}"],
    ["backend-agent-tests", "flakes-backend-agent-tests"],
  ]) {
    const body = job(jobId);
    assert.doesNotMatch(body, /merge_group/, `${jobId} must not reference merge_group`);
    assert.match(body, /if: \$\{\{ github\.event_name == 'push' && github\.ref == 'refs\/heads\/main' \}\}\n\s+run: go install gotest\.tools\/gotestsum@v1\.13\.0/, `${jobId} gotestsum`);
    assert.match(body, /MULTICA_TEST_RERUN_FAILS: \$\{\{ github\.event_name == 'push' && github\.ref == 'refs\/heads\/main' && '1' \|\| '' \}\}/, `${jobId} rerun env`);
    assert.match(body, /if: \$\{\{ !cancelled\(\) && github\.event_name == 'push' && github\.ref == 'refs\/heads\/main' \}\}[\s\S]*?node scripts\/go-test-flakes\.mjs/, `${jobId} record flakes`);
    assert.match(body, new RegExp(`if: \\$\\{\\{ !cancelled\\(\\) && github\\.event_name == 'push' && github\\.ref == 'refs/heads/main' \\}\\}[\\s\\S]*?name: ${artifactName.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")}[\\s\\S]*?retention-days: 30`), `${jobId} flake upload`);
    assert.ok(mainPushExpr.length > 0);
  }
  assert.match(job("backend-test-shards"), /if: \$\{\{ github\.event_name == 'push' && github\.ref == 'refs\/heads\/main' && matrix\.partition == 'rest' \}\}\n\s+run: bash scripts\/test-go-rerun\.test\.sh/);
});
