import assert from "node:assert/strict";
import { existsSync, readFileSync } from "node:fs";
import test from "node:test";

// Post-merge daemon artifact and cache maintenance run in main-build.yml.
// Full CI runs on push to main directly in ci.yml (no merge queue).
const read = (name) => readFileSync(new URL(`../.github/workflows/${name}`, import.meta.url), "utf8");
const ci = read("ci.yml");
const mainBuild = existsSync(new URL("../.github/workflows/main-build.yml", import.meta.url)) ? read("main-build.yml") : "";
const jobIds = (text) => [...text.slice(text.indexOf("\njobs:\n")).matchAll(/^  ([\w-]+):$/gm)].map((match) => match[1]);

test("ci.yml runs on push to main, pull_request, schedule and workflow_dispatch with no merge_group trigger", () => {
  const triggers = ci.slice(0, ci.indexOf("\nconcurrency:"));
  assert.match(triggers, /^  push:\n    branches: \[main\]$/m);
  assert.doesNotMatch(triggers, /^  merge_group:/m);
  for (const trigger of ["pull_request", "schedule", "workflow_dispatch"]) {
    assert.match(triggers, new RegExp(`^  ${trigger}:`, "m"));
  }
});

test("main-build.yml runs on push to main, drops warm/merge-group jobs, and keeps daemon-artifact + cache-maintenance", () => {
  assert.match(mainBuild, /^on:\n  push:\n    branches: \[main\]\n/m);
  assert.doesNotMatch(mainBuild.slice(0, mainBuild.indexOf("\njobs:")), /pull_request|merge_group/);
  assert.match(mainBuild, /^concurrency:\n  group: main-build-\$\{\{ github\.ref \}\}\n  cancel-in-progress: false$/m);
  assert.deepEqual(jobIds(mainBuild), ["daemon-artifact", "cache-maintenance"]);
  for (const job of ["merge-group", "push-go-cache-warm", "push-turbo-cache-warm"]) {
    assert.ok(!jobIds(mainBuild).includes(job), `${job} must be removed from main-build.yml`);
  }
  assert.ok(!jobIds(ci).includes("daemon-artifact"), "daemon-artifact stays in main-build.yml");
  assert.match(mainBuild, /multica-daemon-linux-\$\{\{ matrix\.goarch \}\}/);
  assert.match(mainBuild, /goarch: \[amd64, arm64\]/);
  const cacheSection = mainBuild.slice(mainBuild.indexOf("\n  cache-maintenance:"));
  assert.match(cacheSection, /needs: \[?daemon-artifact\]?/);
  assert.match(cacheSection, /if: \$\{\{ always\(\) \}\}/);
});
