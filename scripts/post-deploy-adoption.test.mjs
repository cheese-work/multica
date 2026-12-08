import assert from "node:assert/strict";
import { existsSync, readFileSync } from "node:fs";
import test from "node:test";

import { checkText, loadRules } from "./public-fork-guard.mjs";

const workflowUrl = new URL("../.github/workflows/post-deploy-adoption.yml", import.meta.url);
const rules = loadRules(new URL("./public-fork-guard/rules.json", import.meta.url));

test("post-deploy-adoption.yml exists and wires post-deploy workflow_run, daily catch-up schedule, and manual dispatch", () => {
  assert.equal(existsSync(workflowUrl), true, ".github/workflows/post-deploy-adoption.yml must exist");
  const text = readFileSync(workflowUrl, "utf8");
  assert.match(text, /workflow_run:\s*\n\s+workflows:\s*\["CD deploy to C00"\]/);
  assert.match(text, /types:\s*\[completed\]/);
  assert.match(text, /branches:\s*\[main\]/);
  assert.match(text, /schedule:\s*\n\s+-\s*cron:\s*"0 2 \* \* \*"/);
  assert.match(text, /workflow_dispatch:/);
  assert.match(text, /group:\s*agent-adoption-daily/);
  assert.match(text, /cancel-in-progress:\s*false/);
  assert.match(text, /github\.event\.workflow_run\.conclusion == 'success'/);
  assert.match(text, /node scripts\/agent-adoption\.mjs daily/);
  assert.deepEqual(checkText("post-deploy-adoption.yml", text, rules), []);
});
