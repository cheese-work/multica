import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

const root = new URL("../", import.meta.url);
const qualification = readFileSync(new URL(".github/workflows/cd-qualification.yml", root), "utf8");
const deploy = readFileSync(new URL(".github/workflows/cd-deploy.yml", root), "utf8");

test("qualification bounds image builds and cancels only superseded push runs", () => {
  const buildStart = qualification.indexOf("\n  build-images:\n") + 1;
  const buildEnd = qualification.indexOf("\n  cd-qualification:\n", buildStart);
  const buildImages = qualification.slice(buildStart, buildEnd);
  assert.match(buildImages, /^    timeout-minutes: 25$/m);
  assert.match(qualification, /^  push:\n    branches: \[main\]$/m);

  const concurrency = qualification.match(/^concurrency:\n((?:  .*\n)+)/m)?.[1] ?? "";
  assert.match(concurrency, /^  group: cd-qualification-build-\$\{\{ github\.ref \}\}$/m);
  assert.match(concurrency, /^  cancel-in-progress: \$\{\{ github\.event_name == 'push' \}\}$/m);
});

test("cancelled qualification runs cannot create deployable evidence", () => {
  assert.match(qualification, /^  cd-qualification:\n    needs: \[build-images, d1-fixtures\]$/m);
  assert.match(deploy, /gh run list --repo "\$GITHUB_REPOSITORY" --workflow "CD qualification build"/);
  assert.match(deploy, /--commit "\$CANDIDATE_SHA" --branch main --event push --status success/);
  assert.match(deploy, /no successful main qualification run for \$CANDIDATE_SHA/);
});
