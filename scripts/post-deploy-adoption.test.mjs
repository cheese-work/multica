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
