import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { chmodSync, mkdirSync, mkdtempSync, readFileSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

import { checkAddedLines, checkPaths, checkText, loadRules, run, sanitizeCommitMessage } from "./public-fork-guard.mjs";

// The fixtures build every workspace name at run time, so this file carries none of them.
const AGENT = ["x99", "claude", "opus"].join("-");
const PRODUCT_ORG = ["tevo", "studio"].join("-");
const PERSON = ["Che", "ese"].join("");
const LANES = [["mbp", "codex", "sol"], ["c00", "hermes", "devops"], ["x99", "codex", "terra"]].map((p) => p.join("-"));
const rules = loadRules(join(dirname(fileURLToPath(import.meta.url)), "public-fork-guard", "rules.json"));
const SCRIPT = fileURLToPath(new URL("./public-fork-guard.mjs", import.meta.url));
const RULES = fileURLToPath(new URL("./public-fork-guard/rules.json", import.meta.url));

const ids = (hits) => hits.map((h) => h.id).sort();

test("path rule: refuses workspace artifact paths", () => {
  const hits = checkPaths(
    [".plans/CHE-1-plan.md", ".planning/x/y.md", "docs/ux/CHE-2/capture.png", "docs/evidence/CHE-3/a.png", "docs/plans/CHE-4-x.md",
      "evidence/CHE-5-red.txt", "docs/internal/device-broker-policy/a.md", "config/tevo-prod1-guard.json", "docs/engineering/che-6-spike/a.sql", "red2.txt"],
    rules,
  );
  assert.equal(hits.length, 10);
});

test("path rule: refuses every removed UX file form, not only the capture folders", () => {
  const forms = ["docs/ux/CHE-1726.yml", "docs/ux/CHE-2123.md", "docs/ux/CHE-2123.yml", "config/README.md"];
  assert.equal(checkPaths(forms, rules).length, forms.length);
});

test("path rule: the removed-path list is covered (every path removed by CHE-9778 stays refused)", () => {
  const removed = JSON.parse(readFileSync(new URL("./public-fork-guard/removed-paths.sample.json", import.meta.url), "utf8"));
  assert.ok(removed.length >= 40);
  assert.deepEqual(checkPaths(removed, rules).length, removed.length);
});

test("path rule: accepts ordinary fork paths and admit-sheet files", () => {
  const ok = ["server/main.go", "docs/fork/PROCESS.md", "packages/views/a.tsx", "scripts/public-fork-guard.mjs", "config.example.json"];
  assert.deepEqual(checkPaths(ok, rules), []);
});

test("text rule: refuses agent, org and person names; accepts the fork's own repository name", () => {
  assert.deepEqual(ids(checkText("t", `fix by ${AGENT}`, rules)), ["agent-name"]);
  assert.deepEqual(ids(checkText("t", `touches ${PRODUCT_ORG}/app`, rules)), ["product-org"]);
  assert.deepEqual(ids(checkText("t", `${PERSON} decided this`, rules)), ["workspace-person"]);
  assert.deepEqual(checkText("t", "see cheese-work/multica#12 and CHE-123", rules), []);
});

test("text rule: refuses agent names from every host lane", () => {
  for (const lane of LANES) assert.equal(checkText("t", `by ${lane} today`, rules).length, 1, lane);
  assert.deepEqual(checkText("t", "mbp is short for a laptop; c00 is a label", rules), []);
});

test("commit rule: strips canonical merge-target agent branch suffix on merge commits only", () => {
  const remoteSubject = `Merge remote-tracking branch 'origin/main' into agent/${AGENT}/che-123`;
  assert.equal(sanitizeCommitMessage(remoteSubject, true), "Merge remote-tracking branch 'origin/main'");
  assert.deepEqual(checkText("commit", sanitizeCommitMessage(remoteSubject, true), rules), []);
  for (const lane of LANES) {
    const localSubject = `Merge branch 'main' into agent/${lane}/che-123`;
    assert.deepEqual(checkText("commit", sanitizeCommitMessage(localSubject, true), rules), [], lane);
  }
  const pullSubject = `Merge branch 'main' of https://github.com/cheese-work/multica into agent/${AGENT}/che-123`;
  assert.deepEqual(checkText("commit", sanitizeCommitMessage(pullSubject, true), rules), []);

  // Merge body lines stay scanned with their original line numbers.
  const withBody = `${remoteSubject}\n\nreviewed by ${AGENT}\n`;
  assert.deepEqual(
    checkText("commit", sanitizeCommitMessage(withBody, true), rules).map((h) => [h.line, h.id]),
    [[3, "agent-name"]],
  );

  // Source branch names, trailing prose, non-agent targets, and non-merge commits stay refused.
  assert.deepEqual(
    ids(checkText("commit", sanitizeCommitMessage(`Merge remote-tracking branch 'origin/${AGENT}-feat' into agent/${AGENT}/che-123`, true), rules)),
    ["agent-name"],
  );
  assert.deepEqual(
    ids(checkText("commit", sanitizeCommitMessage(`${remoteSubject} extra`, true), rules)),
    ["agent-name"],
  );
  assert.deepEqual(
    ids(checkText("commit", sanitizeCommitMessage(`Merge branch 'main' into feature/${AGENT}`, true), rules)),
    ["agent-name"],
  );
  assert.deepEqual(
    ids(checkText("commit", sanitizeCommitMessage(remoteSubject, false), rules)),
    ["agent-name"],
  );
});

test("diff rule: an added line that starts with two plus signs is scanned", () => {
  const diff = ["diff --git a/src/a.txt b/src/a.txt", "--- a/src/a.txt", "+++ b/src/a.txt", "@@ -0,0 +1,2 @@", "+ok", `++${AGENT}`].join("\n");
  const hits = checkAddedLines(diff, rules);
  assert.deepEqual(hits.map((h) => [h.file, h.line, h.id]), [["src/a.txt", 2, "agent-name"]]);
});

test("diff rule: a second file after a hunk is not mistaken for added content", () => {
  const diff = ["diff --git a/a.txt b/a.txt", "--- a/a.txt", "+++ b/a.txt", "@@ -0,0 +1 @@", "+ok", "diff --git a/b.txt b/b.txt", "--- /dev/null", "+++ b/b.txt", "@@ -0,0 +1 @@", `+${AGENT}`].join("\n");
  assert.deepEqual(checkAddedLines(diff, rules).map((h) => [h.file, h.line]), [["b.txt", 1]]);
});

test("diff rule: only added lines count, and the report never carries the matched text", () => {
  const diff = [
    "diff --git a/src/a.go b/src/a.go",
    "--- a/src/a.go",
    "+++ b/src/a.go",
    "@@ -1,2 +1,3 @@",
    ` // old line from ${AGENT} stays`,
    `-// removed ${AGENT}`,
    `+// new line from ${AGENT}`,
    "+// clean line",
  ].join("\n");
  const hits = checkAddedLines(diff, rules);
  assert.equal(hits.length, 1);
  assert.deepEqual({ file: hits[0].file, line: hits[0].line, id: hits[0].id }, { file: "src/a.go", line: 2, id: "agent-name" });
  assert.ok(!JSON.stringify(hits).includes(AGENT));
});

test("diff rule: guard files are exempt", () => {
  const diff = ["diff --git a/scripts/public-fork-guard/rules.json b/scripts/public-fork-guard/rules.json", "--- /dev/null", "+++ b/scripts/public-fork-guard/rules.json", "@@ -0,0 +1 @@", `+${AGENT}`].join("\n");
  assert.deepEqual(checkAddedLines(diff, rules), []);
});

test("diff rule: the code-owners file may name its owner handle", () => {
  const owner = ["@cong", "vc-dev"].join("");
  const diff = ["diff --git a/.github/CODEOWNERS b/.github/CODEOWNERS", "--- a/.github/CODEOWNERS", "+++ b/.github/CODEOWNERS", "@@ -1 +1,2 @@", `+/scripts/x.mjs ${owner}`].join("\n");
  assert.deepEqual(checkAddedLines(diff, rules), []);
});

// --- CLI over a real repository ---------------------------------------------

function git(cwd, ...args) {
  const r = spawnSync("git", args, { cwd, encoding: "utf8" });
  assert.equal(r.status, 0, r.stderr);
  return r.stdout.trim();
}
function repo(files) {
  const dir = mkdtempSync(join(tmpdir(), "pfg-"));
  git(dir, "init", "-q", "-b", "main");
  git(dir, "config", "user.email", "t@example.invalid");
  git(dir, "config", "user.name", "t");
  const put = (name, text) => {
    mkdirSync(dirname(join(dir, name)), { recursive: true });
    writeFileSync(join(dir, name), text);
  };
  put("README.md", "base\n");
  git(dir, "add", "-A");
  git(dir, "commit", "-qm", "base");
  const base = git(dir, "rev-parse", "HEAD");
  for (const [name, text] of Object.entries(files)) put(name, text);
  git(dir, "add", "-A");
  git(dir, "commit", "-qm", "head");
  return { dir, base, head: git(dir, "rev-parse", "HEAD") };
}
const cli = ({ dir, base, head }, env = {}) =>
  spawnSync("node", [SCRIPT, "--base", base, "--head", head, "--rules", RULES], { cwd: dir, encoding: "utf8", env: { ...process.env, ...env } });

test("cli: green on a clean change", () => {
  const r = cli(repo({ "src/ok.go": "package ok\n" }));
  assert.equal(r.status, 0, r.stdout + r.stderr);
});

test("cli: red on a workspace artifact path", () => {
  const r = cli(repo({ ".plans/CHE-9-x.md": "plan\n" }));
  assert.equal(r.status, 1);
  assert.match(r.stdout, /path-plans/);
});

test("cli: red on an added line with a workspace name, output holds no matched text", () => {
  const r = cli(repo({ "src/a.go": `// ${AGENT}\n` }));
  assert.equal(r.status, 1);
  assert.match(r.stdout, /src\/a\.go/);
  assert.ok(!r.stdout.includes(AGENT) && !r.stderr.includes(AGENT));
});

test("cli: red on a PR title or body with a name, and on a commit message", () => {
  const clean = repo({ "src/ok.go": "package ok\n" });
  assert.equal(cli(clean, { PR_TITLE: `fix ${AGENT}` }).status, 1);
  assert.equal(cli(clean, { PR_BODY: `${PERSON} asked` }).status, 1);
  const msg = repo({ "src/ok.go": "package ok\n" });
  git(msg.dir, "commit", "-q", "--amend", "-m", `reviewed by ${AGENT}`);
  msg.head = git(msg.dir, "rev-parse", "HEAD");
  assert.equal(cli(msg).status, 1);
});

test("cli: allows default 2-parent merge subject into agent/* branch while still catching merge body, non-merge spoof, and PR text", () => {
  const dir = mkdtempSync(join(tmpdir(), "pfg-"));
  git(dir, "init", "-q", "-b", "main");
  git(dir, "config", "user.email", "t@example.invalid");
  git(dir, "config", "user.name", "t");
  writeFileSync(join(dir, "README.md"), "base\n");
  git(dir, "add", "-A");
  git(dir, "commit", "-qm", "base");

  const branch = `agent/${AGENT}/che-123`;
  git(dir, "checkout", "-qb", branch);
  writeFileSync(join(dir, "feature.txt"), "change\n");
  git(dir, "add", "-A");
  git(dir, "commit", "-qm", "feat: add change");

  git(dir, "checkout", "-q", "main");
  writeFileSync(join(dir, "main.txt"), "upstream\n");
  git(dir, "add", "-A");
  git(dir, "commit", "-qm", "chore: main update");
  const base = git(dir, "rev-parse", "HEAD");
  git(dir, "update-ref", "refs/remotes/origin/main", base);

  git(dir, "checkout", "-q", branch);
  git(dir, "merge", "-q", "--no-edit", "origin/main");
  const mergeHead = git(dir, "rev-parse", "HEAD");
  assert.equal(git(dir, "rev-list", "--parents", "-n", "1", mergeHead).split(" ").length, 3);
  assert.equal(git(dir, "log", "-1", "--format=%s", mergeHead), `Merge remote-tracking branch 'origin/main' into ${branch}`);

  const clean = cli({ dir, base, head: mergeHead });
  assert.equal(clean.status, 0, clean.stdout + clean.stderr);

  // PR title/body carrying the agent name still fail on the same branch.
  const badTitle = cli({ dir, base, head: mergeHead }, { PR_TITLE: `fix by ${AGENT}` });
  assert.equal(badTitle.status, 1);
  assert.match(badTitle.stdout, /agent-name/);
  const badBody = cli({ dir, base, head: mergeHead }, { PR_BODY: `verified by ${AGENT}` });
  assert.equal(badBody.status, 1);
  assert.match(badBody.stdout, /agent-name/);

  // Non-default body lines on a 2-parent merge commit still fail.
  git(dir, "commit", "-q", "--amend", "-m", `Merge remote-tracking branch 'origin/main' into ${branch}\n\nreviewed by ${AGENT}`);
  const mergeWithBody = git(dir, "rev-parse", "HEAD");
  assert.equal(git(dir, "rev-list", "--parents", "-n", "1", mergeWithBody).split(" ").length, 3);
  const badMergeBody = cli({ dir, base, head: mergeWithBody });
  assert.equal(badMergeBody.status, 1);
  assert.match(badMergeBody.stdout, /line=3::public-fork-guard agent-name/);

  // A 1-parent non-merge commit with the exact same default merge subject still fails.
  git(dir, "reset", "-q", "--hard", `${mergeHead}^1`);
  writeFileSync(join(dir, "spoof.txt"), "spoof\n");
  git(dir, "add", "-A");
  git(dir, "commit", "-qm", `Merge remote-tracking branch 'origin/main' into ${branch}`);
  const spoofHead = git(dir, "rev-parse", "HEAD");
  assert.equal(git(dir, "rev-list", "--parents", "-n", "1", spoofHead).split(" ").length, 2);
  const badSpoof = cli({ dir, base, head: spoofHead });
  assert.equal(badSpoof.status, 1);
  assert.match(badSpoof.stdout, /agent-name/);
});

test("cli: an existing violation outside the change does not fail a clean change", () => {
  // The base already holds a named line; the change adds none. Names are an added-lines rule.
  const dir = mkdtempSync(join(tmpdir(), "pfg-"));
  git(dir, "init", "-q", "-b", "main");
  git(dir, "config", "user.email", "t@example.invalid");
  git(dir, "config", "user.name", "t");
  writeFileSync(join(dir, "old.go"), `// ${AGENT}\n`);
  git(dir, "add", "-A");
  git(dir, "commit", "-qm", "base");
  const base = git(dir, "rev-parse", "HEAD");
  writeFileSync(join(dir, "new.go"), "package n\n");
  git(dir, "add", "-A");
  git(dir, "commit", "-qm", "head");
  assert.equal(cli({ dir, base, head: git(dir, "rev-parse", "HEAD") }).status, 0);
});

test("cli: red on an added line that starts with two plus signs", () => {
  const r = cli(repo({ "src/a.txt": `++${AGENT}\n` }));
  assert.equal(r.status, 1);
  assert.match(r.stdout, /agent-name/);
});

// --- The CI step: one trusted script inside the required `PR guard rules` check --------------------

const STEP = fileURLToPath(new URL("./public-fork-guard-pr.sh", import.meta.url));
const workflow = (name) => readFileSync(new URL(`../.github/workflows/${name}`, import.meta.url), "utf8").replace(/^\s*#.*$/gm, "");

test("workflow: the scanner runs as a step of the required PR guard rules job, on PR runs and edit reruns", () => {
  const rulesWf = workflow("pr-guard-rules.yml");
  assert.match(rulesWf, /run: bash scripts\/public-fork-guard-pr\.sh/);
  assert.match(rulesWf, /fetch-depth: 0/);
  assert.match(rulesWf, /if: \$\{\{ !cancelled\(\) \}\}/);
  assert.match(workflow("pr-guard-rules-edit.yml"), /types: \[edited, review_request_removed\]/);
  // No second, advisory job that no merge gate reads.
  assert.doesNotMatch(workflow("pr-guards.yml"), /public-fork-guard:/);
});

function stepFixture({ title = "t", body = "b", headSha, tamper = false } = {}) {
  const origin = mkdtempSync(join(tmpdir(), "pfg-origin-"));
  git(origin, "init", "-q", "-b", "main");
  git(origin, "config", "user.email", "t@example.invalid");
  git(origin, "config", "user.name", "t");
  writeFileSync(join(origin, "README.md"), "base\n");
  git(origin, "add", "-A");
  git(origin, "commit", "-qm", "base");
  const base = git(origin, "rev-parse", "HEAD");
  writeFileSync(join(origin, "a.txt"), "clean\n");
  git(origin, "add", "-A");
  git(origin, "commit", "-qm", "head");
  const head = git(origin, "rev-parse", "HEAD");
  git(origin, "update-ref", "refs/pull/7/head", head);
  const work = mkdtempSync(join(tmpdir(), "pfg-work-"));
  git(work, "clone", "-q", origin, ".");
  const bin = mkdtempSync(join(tmpdir(), "pfg-bin-"));
  const json = JSON.stringify({ title, body, base: { sha: base }, head: { sha: tamper ? base : (headSha ?? head) } });
  writeFileSync(join(bin, "gh"), `#!/usr/bin/env bash\ncat <<'EOF'\n${json}\nEOF\n`);
  chmodSync(join(bin, "gh"), 0o755);
  return spawnSync("bash", [STEP], { cwd: work, encoding: "utf8", env: { ...process.env, PATH: `${bin}:${process.env.PATH}`, PR_URL: "https://github.com/o/r/pull/7", REPO: "o/r" } });
}

test("step: green on a clean PR; reads title and body live, so an edit that adds a name is red", () => {
  assert.equal(stepFixture().status, 0);
  const named = stepFixture({ title: `fix ${AGENT}` });
  assert.equal(named.status, 1);
  assert.match(named.stdout, /PR title/);
  assert.equal(stepFixture({ body: `${PERSON} asked` }).status, 1);
});

test("step: red when the fetched PR head differs from the head the API reports", () => {
  const r = stepFixture({ tamper: true });
  assert.equal(r.status, 2, r.stdout + r.stderr);
});

// --- Synthetic fixture coverage (CHE-11813) ---------------------------------

const SYNTHETIC_RULES_PATH = fileURLToPath(new URL("./public-fork-guard/fixtures/synthetic-rules.json", import.meta.url));
const SYNTHETIC_REMOVED_PATHS = JSON.parse(
  readFileSync(new URL("./public-fork-guard/fixtures/synthetic-removed-paths.sample.json", import.meta.url), "utf8"),
);
const syntheticRules = loadRules(SYNTHETIC_RULES_PATH);
const cliWithRules = ({ dir, base, head }, rulesPath, env = {}) =>
  spawnSync("node", [SCRIPT, "--base", base, "--head", head, "--rules", rulesPath], { cwd: dir, encoding: "utf8", env: { ...process.env, ...env } });

test("synthetic fixture: benign paths, text, diff, run(), and CLI return result=0", () => {
  assert.deepEqual(checkPaths(["server/main.go", "docs/fork/PROCESS.md", "scripts/public-fork-guard/fixtures/synthetic-rules.json"], syntheticRules), []);
  assert.deepEqual(checkText("t", "see cheese-work/multica#12 and CHE-123", syntheticRules), []);
  assert.deepEqual(
    checkAddedLines(
      ["diff --git a/src/ok.go b/src/ok.go", "--- a/src/ok.go", "+++ b/src/ok.go", "@@ -0,0 +1 @@", "+package ok"].join("\n"),
      syntheticRules,
    ),
    [],
  );

  const clean = repo({ "src/ok.go": "package ok\n" });
  const origCwd = process.cwd();
  try {
    process.chdir(clean.dir);
    const res = run({ base: clean.base, head: clean.head, rulesPath: SYNTHETIC_RULES_PATH, title: "test(guard): benign", body: "clean body" });
    assert.deepEqual(res.hits, []);
    assert.equal(res.fix, syntheticRules.fix);
  } finally {
    process.chdir(origCwd);
  }

  const cliRes = cliWithRules(clean, SYNTHETIC_RULES_PATH, { PR_TITLE: "test(guard): benign", PR_BODY: "clean body" });
  assert.equal(cliRes.status, 0, cliRes.stdout + cliRes.stderr);
  assert.match(cliRes.stdout, /public-fork-guard: clean/);
});

test("synthetic fixture: seeded forbidden paths, names, added lines, commit, title, and body fail with expected IDs and counts", () => {
  const pathHits = checkPaths(SYNTHETIC_REMOVED_PATHS, syntheticRules);
  assert.equal(pathHits.length, 6);
  assert.deepEqual(
    pathHits.map((h) => h.id),
    ["synth-path-plans", "synth-path-plans", "synth-path-evidence", "synth-path-evidence", "synth-path-policy", "synth-path-policy"],
  );

  const textHits = checkText("t", "runner synth-runner via box1-fast for acme-internal by AlexExample and example-private-ops", syntheticRules);
  assert.equal(textHits.length, 5);
  assert.deepEqual(
    ids(textHits),
    ["synth-agent-lane", "synth-agent-name", "synth-person", "synth-product-org", "synth-workspace-repo"],
  );

  const diffHits = checkAddedLines(
    [
      "diff --git a/src/a.go b/src/a.go",
      "--- a/src/a.go",
      "+++ b/src/a.go",
      "@@ -1 +1,3 @@",
      "-// removed synth-runner",
      "+// added synth-runner",
      "+// added acme-internal",
    ].join("\n"),
    syntheticRules,
  );
  assert.deepEqual(diffHits, [
    { file: "src/a.go", line: 1, id: "synth-agent-name" },
    { file: "src/a.go", line: 2, id: "synth-product-org" },
  ]);

  const badPathsAndLines = cliWithRules(
    repo({
      ".synth-plans/EX-9-plan.md": "clean\n",
      "synth-config/internal-x.json": "{}\n",
      "src/a.go": "// synth-runner\n// acme-internal\n",
    }),
    SYNTHETIC_RULES_PATH,
  );
  assert.equal(badPathsAndLines.status, 1);
  assert.match(badPathsAndLines.stdout, /public-fork-guard: 4 violation\(s\)/);
  assert.match(badPathsAndLines.stdout, /synth-path-plans/);
  assert.match(badPathsAndLines.stdout, /synth-path-policy/);
  assert.match(badPathsAndLines.stdout, /line=1::public-fork-guard synth-agent-name/);
  assert.match(badPathsAndLines.stdout, /line=2::public-fork-guard synth-product-org/);
  assert.ok(!badPathsAndLines.stdout.includes("synth-runner") && !badPathsAndLines.stdout.includes("acme-internal"));

  const badCommit = repo({ "src/ok.go": "package ok\n" });
  git(badCommit.dir, "commit", "-q", "--amend", "-m", "reviewed by synth-runner");
  badCommit.head = git(badCommit.dir, "rev-parse", "HEAD");
  const badCommitRes = cliWithRules(badCommit, SYNTHETIC_RULES_PATH);
  assert.equal(badCommitRes.status, 1);
  assert.match(badCommitRes.stdout, /public-fork-guard: 1 violation\(s\)/);
  assert.match(badCommitRes.stdout, /commit [0-9a-f]{12},line=1::public-fork-guard synth-agent-name/);

  const clean = repo({ "src/ok.go": "package ok\n" });
  const badMeta = cliWithRules(clean, SYNTHETIC_RULES_PATH, { PR_TITLE: "fix synth-runner", PR_BODY: "requested by AlexExample" });
  assert.equal(badMeta.status, 1);
  assert.match(badMeta.stdout, /public-fork-guard: 2 violation\(s\)/);
  assert.match(badMeta.stdout, /file=PR title,line=1::public-fork-guard synth-agent-name/);
  assert.match(badMeta.stdout, /file=PR body,line=1::public-fork-guard synth-person/);
});

test("synthetic fixture: merge-subject handling and exemptions remain enforced", () => {
  const dir = mkdtempSync(join(tmpdir(), "pfg-synth-"));
  git(dir, "init", "-q", "-b", "main");
  git(dir, "config", "user.email", "t@example.invalid");
  git(dir, "config", "user.name", "t");
  writeFileSync(join(dir, "README.md"), "base\n");
  git(dir, "add", "-A");
  git(dir, "commit", "-qm", "base");

  const branch = "agent/synth-runner/che-123";
  git(dir, "checkout", "-qb", branch);
  writeFileSync(join(dir, "feature.txt"), "change\n");
  git(dir, "add", "-A");
  git(dir, "commit", "-qm", "feat: add change");

  git(dir, "checkout", "-q", "main");
  writeFileSync(join(dir, "main.txt"), "upstream\n");
  git(dir, "add", "-A");
  git(dir, "commit", "-qm", "chore: main update");
  const base = git(dir, "rev-parse", "HEAD");
  git(dir, "update-ref", "refs/remotes/origin/main", base);

  git(dir, "checkout", "-q", branch);
  git(dir, "merge", "-q", "--no-edit", "origin/main");
  const mergeHead = git(dir, "rev-parse", "HEAD");

  assert.equal(cliWithRules({ dir, base, head: mergeHead }, SYNTHETIC_RULES_PATH).status, 0);

  git(dir, "commit", "-q", "--amend", "-m", `Merge remote-tracking branch 'origin/main' into ${branch}\n\nreviewed by synth-runner`);
  const mergeWithBody = cliWithRules({ dir, base, head: git(dir, "rev-parse", "HEAD") }, SYNTHETIC_RULES_PATH);
  assert.equal(mergeWithBody.status, 1);
  assert.match(mergeWithBody.stdout, /public-fork-guard: 1 violation\(s\)/);
  assert.match(mergeWithBody.stdout, /line=3::public-fork-guard synth-agent-name/);

  // A 1-parent non-merge commit with the exact same merge subject still fails.
  const remoteSubject = `Merge remote-tracking branch 'origin/main' into ${branch}`;
  assert.equal(sanitizeCommitMessage(remoteSubject, true), "Merge remote-tracking branch 'origin/main'");
  git(dir, "reset", "-q", "--hard", `${mergeHead}^1`);
  writeFileSync(join(dir, "spoof.txt"), "spoof\n");
  git(dir, "add", "-A");
  git(dir, "commit", "-qm", remoteSubject);
  const badSpoof = cliWithRules({ dir, base, head: git(dir, "rev-parse", "HEAD") }, SYNTHETIC_RULES_PATH);
  assert.equal(badSpoof.status, 1);
  assert.match(badSpoof.stdout, /public-fork-guard: 1 violation\(s\)/);
  assert.match(badSpoof.stdout, /synth-agent-name/);

  // Exemptions: exact path and trailing-slash prefix pass; non-exempt sibling fails.
  const exemptClean = cliWithRules(
    repo({
      "docs/exempt-exact.md": "synth-runner acme-internal\n",
      "fixtures/exempt-dir/nested.txt": "AlexExample\n",
    }),
    SYNTHETIC_RULES_PATH,
  );
  assert.equal(exemptClean.status, 0, exemptClean.stdout + exemptClean.stderr);

  const nonExemptSibling = cliWithRules(
    repo({
      "docs/exempt-exact.md.bak": "synth-runner\n",
      "fixtures/exempt-dir-other/a.txt": "acme-internal\n",
    }),
    SYNTHETIC_RULES_PATH,
  );
  assert.equal(nonExemptSibling.status, 1);
  assert.match(nonExemptSibling.stdout, /public-fork-guard: 2 violation\(s\)/);
  assert.match(nonExemptSibling.stdout, /synth-agent-name/);
  assert.match(nonExemptSibling.stdout, /synth-product-org/);
});

// --- CHE-12319: a bare build-host word in PR prose is not a leak; a lane name, code and commits still are ---------------

const HOST = "x99";
const textOnly = (env) => spawnSync("node", [SCRIPT, "--text-only", "--rules", RULES], { encoding: "utf8", env: { ...process.env, PR_TITLE: "", PR_BODY: "", ...env } });

test("prose rule: a bare build host in a PR title or body passes, a lane name (host plus role) still fails", () => {
  assert.deepEqual(checkText("PR body", `built on ${HOST}`, rules, { prose: true }), []);
  assert.deepEqual(ids(checkText("PR body", `by ${AGENT}`, rules, { prose: true })), ["agent-name"]);
  assert.deepEqual(ids(checkText("PR body", `by ${LANES[2]}`, rules, { prose: true })), ["agent-name"]);
  assert.deepEqual(ids(checkText("PR body", `${PERSON} asked, built on ${HOST}`, rules, { prose: true })), ["workspace-person"]);
});

test("prose rule: the host word is still refused in added code lines and commit messages", () => {
  assert.deepEqual(ids(checkText("commit", `built on ${HOST}`, rules)), ["agent-name"]);
  const diff = ["diff --git a/src/a.go b/src/a.go", "--- a/src/a.go", "+++ b/src/a.go", "@@ -0,0 +1 @@", `+// ${HOST}`].join("\n");
  assert.deepEqual(checkAddedLines(diff, rules).map((h) => h.id), ["agent-name"]);
});

test("cli: PR title or body with only the host word is green; with a lane name or a person it is red", () => {
  const clean = repo({ "src/ok.go": "package ok\n" });
  assert.equal(cli(clean, { PR_BODY: `Verified on ${HOST}.` }).status, 0);
  assert.equal(cli(clean, { PR_BODY: `Verified on ${AGENT}.` }).status, 1);
});

test("cli --text-only: judges title and body with no git, exit 1 on a violation, report holds no matched text", () => {
  assert.equal(textOnly({ PR_BODY: `Verified on ${HOST}` }).status, 0);
  const bad = textOnly({ PR_TITLE: `fix ${AGENT}` });
  assert.equal(bad.status, 1);
  assert.match(bad.stdout, /public-fork-guard agent-name/);
  assert.ok(!bad.stdout.includes(AGENT));
  assert.equal(textOnly({ PR_BODY: `${PERSON} asked` }).status, 1);
});
