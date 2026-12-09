import assert from "node:assert/strict";
import { existsSync, readFileSync } from "node:fs";
import test from "node:test";

import { checkText, loadRules } from "./public-fork-guard.mjs";

const workflowUrl = new URL("../.github/workflows/post-deploy-adoption.yml", import.meta.url);
const rules = loadRules(new URL("./public-fork-guard/rules.json", import.meta.url));

test("post-deploy-adoption.yml wires post-CD schedules and manual dispatch without adding a workflow_run chain", () => {
  assert.equal(existsSync(workflowUrl), true, ".github/workflows/post-deploy-adoption.yml must exist");
  const text = readFileSync(workflowUrl, "utf8");
  assert.doesNotMatch(text, /^\s*workflow_run:/m);
  assert.match(text, /-\s*cron:\s*"47 5,17 \* \* \*"/);
  assert.match(text, /-\s*cron:\s*"0 2 \* \* \*"/);
  assert.match(text, /workflow_dispatch:/);
  assert.match(text, /group:\s*agent-adoption-daily/);
  assert.match(text, /cancel-in-progress:\s*false/);
  assert.match(text, /node scripts\/agent-adoption\.mjs daily/);
  assert.deepEqual(checkText("post-deploy-adoption.yml", text, rules), []);
});

const syntheticRules = loadRules(new URL("./public-fork-guard/fixtures/synthetic-rules.json", import.meta.url));

test("synthetic policy: real and clean synthetic workflows return 0 hits, and seeded forbidden workflow fails with expected IDs/counts", () => {
  const realWorkflow = readFileSync(workflowUrl, "utf8");
  assert.deepEqual(checkText("post-deploy-adoption.yml", realWorkflow, syntheticRules), []);

  const cleanSyntheticWorkflow = [
    "name: Synthetic post-deploy adoption",
    "on:",
    "  workflow_dispatch:",
    "jobs:",
    "  adoption:",
    "    runs-on: ubuntu-24.04",
    "    steps:",
    "      - run: node scripts/agent-adoption.mjs daily",
  ].join("\n");
  assert.deepEqual(checkText("synthetic-post-deploy-adoption.yml", cleanSyntheticWorkflow, syntheticRules), []);

  const forbiddenSyntheticWorkflow = [
    "name: Synthetic post-deploy adoption",
    "on:",
    "  workflow_dispatch:",
    "jobs:",
    "  adoption:",
    "    runs-on: box1-runner",
    "    env:",
    "      ORG: acme-internal",
    "    steps:",
    "      - run: echo AlexExample",
  ].join("\n");
  const hits = checkText("post-deploy-adoption.yml", forbiddenSyntheticWorkflow, syntheticRules);
  assert.equal(hits.length, 3);
  assert.deepEqual(hits, [
    { file: "post-deploy-adoption.yml", line: 6, id: "synth-agent-lane" },
    { file: "post-deploy-adoption.yml", line: 8, id: "synth-product-org" },
    { file: "post-deploy-adoption.yml", line: 10, id: "synth-person" },
  ]);
});

test("CHE-12047: adoption job reads GitHub with its own pull-requests read grant and a budget-checked token, not the exhausted App token", () => {
  const text = readFileSync(workflowUrl, "utf8");
  const adoption = text.slice(text.indexOf("\n  adoption:\n"));
  assert.match(adoption, /\n    permissions:\n      contents: read\n      pull-requests: read\n/);
  assert.match(adoption, /-\s*name:\s*Pick GitHub read token[\s\S]*?run:\s*bash deploy\/cd\/pick-api-token\.sh/);
  assert.match(adoption, /APP_TOKEN:\s*\$\{\{\s*steps\.app\.outputs\.token\s*\}\}/);
  assert.match(adoption, /FALLBACK_TOKEN:\s*\$\{\{\s*github\.token\s*\}\}/);
  assert.match(adoption, /GH_TOKEN:\s*\$\{\{\s*steps\.pick\.outputs\.token\s*\}\}/);
  assert.doesNotMatch(adoption, /GH_TOKEN:\s*\$\{\{\s*steps\.app\.outputs\.token \|\| github\.token\s*\}\}/);
});
