import assert from "node:assert/strict";
import { execFileSync, spawnSync } from "node:child_process";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import test, { after } from "node:test";
import { sumNumstat } from "./fork-loc-delta.mjs";

// CHE-12713: fixture tests on throwaway git repos: an "upstream" commit, then a fork commit that adds one
// file of 5 lines and edits one existing file (+3 lines, -1 line).
const script = fileURLToPath(new URL("./fork-loc-delta.mjs", import.meta.url));
const scratch = mkdtempSync(join(tmpdir(), "fork-loc-delta-"));
after(() => rmSync(scratch, { recursive: true, force: true }));
let counter = 0;

const git = (cwd, ...args) => execFileSync("git", args, { cwd, encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] }).trim();
const lines = (n) => Array.from({ length: n }, (_, i) => `line ${i}`).join("\n") + "\n";
function write(root, files) {
  for (const [path, content] of Object.entries(files)) {
    mkdirSync(dirname(join(root, path)), { recursive: true });
    writeFileSync(join(root, path), content);
  }
}
function fixture() {
  const root = join(scratch, `repo${counter++}`);
  mkdirSync(root);
  git(root, "init", "-q");
  git(root, "config", "user.email", "t@example.com");
  git(root, "config", "user.name", "t");
  write(root, { "kept.txt": "a\nb\nc\n" });
  git(root, "add", "-A");
  git(root, "commit", "-q", "-m", "upstream");
  git(root, "tag", "v0.15.0");
  write(root, { "kept.txt": "a\nB\nc\nd\ne\n", "server/new_test.go": lines(5), "logo.bin": Buffer.from([0, 1, 2, 3]) });
  git(root, "add", "-A");
  git(root, "commit", "-q", "-m", "fork");
  return root;
}
function budgetFile(root, max, base = "v0.15.0") {
  const path = join(root, "..", `budget-${counter++}.json`);
  writeFileSync(path, JSON.stringify({ base, maxAddedFileLines: max }));
  return path;
}
function run(root, ...args) {
  const result = spawnSync(process.execPath, [script, ...args], { cwd: root, encoding: "utf8" });
  return { status: result.status, out: `${result.stdout}${result.stderr}`, stdout: result.stdout };
}

test("sumNumstat adds text lines and skips binary files", () => {
  assert.deepEqual(sumNumstat("3\t1\ta.go\n-\t-\timg.png\n4\t0\tb.go\n"), { added: 7, removed: 1, files: 2 });
  assert.deepEqual(sumNumstat(""), { added: 0, removed: 0, files: 0 });
});

test("reports lines in fork-added files and the net line count against the base", () => {
  const root = fixture();
  const result = run(root, "--budget", budgetFile(root, 5), "--json");
  assert.equal(result.status, 0, result.out);
  const report = JSON.parse(result.stdout);
  assert.equal(report.addedFileLines, 5);
  assert.equal(report.addedFiles, 1);
  assert.equal(report.netLines, 5 + 3 - 1);
  assert.equal(report.overBudget, 0);
});

test("over the budget warns and exits 0; --enforce exits 1", () => {
  const root = fixture();
  const budget = budgetFile(root, 3);
  const warn = run(root, "--budget", budget);
  assert.equal(warn.status, 0, warn.out);
  assert.match(warn.out, /::warning::Fork-added LOC is 2 over the budget \(5 > 3\)/);
  const enforce = run(root, "--budget", budget, "--enforce");
  assert.equal(enforce.status, 1, enforce.out);
  assert.doesNotMatch(enforce.out, /::warning::/);
});

test("at the budget passes in both modes", () => {
  const root = fixture();
  const budget = budgetFile(root, 5);
  assert.equal(run(root, "--budget", budget).status, 0);
  assert.equal(run(root, "--budget", budget, "--enforce").status, 0);
});

test("an unresolvable base is a notice in warn mode and an error under --enforce", () => {
  const root = fixture();
  const budget = budgetFile(root, 5, "v9.9.9");
  const warn = run(root, "--budget", budget);
  assert.equal(warn.status, 0, warn.out);
  assert.match(warn.out, /::notice::Fork LOC delta skipped/);
  assert.equal(run(root, "--budget", budget, "--enforce").status, 2);
});

test("the fallback base is used when the tag is missing", () => {
  const root = fixture();
  const sha = git(root, "rev-parse", "v0.15.0");
  const path = join(root, "..", `budget-${counter++}.json`);
  writeFileSync(path, JSON.stringify({ base: "v9.9.9", baseFallback: sha, maxAddedFileLines: 5 }));
  const result = run(root, "--budget", path, "--json");
  assert.equal(result.status, 0, result.out);
  assert.equal(JSON.parse(result.stdout).baseSha, sha);
});

test("rejects an unknown flag and a malformed budget with exit 2", () => {
  const root = fixture();
  assert.equal(run(root, "--nope").status, 2);
  const bad = join(root, "..", `bad-${counter++}.json`);
  writeFileSync(bad, JSON.stringify({ base: "v0.15.0" }));
  assert.equal(run(root, "--budget", bad).status, 2);
});
