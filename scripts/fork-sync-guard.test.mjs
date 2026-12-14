import assert from "node:assert/strict";
import { execFileSync, spawnSync } from "node:child_process";
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import test from "node:test";
import { OVERLAP_LEDGER, checkForkSync, collectForkSync, isUpstreamSync } from "./fork-sync-guard.mjs";

const fixture = JSON.parse(readFileSync(new URL("./fixtures/fork-sync-che867.json", import.meta.url), "utf8"));
const oldUI = "packages/views/settings/components/github-tab.tsx";
const oldTest = "packages/views/settings/components/github-tab.test.tsx";
const newUI = "packages/views/settings/components/code-tab.tsx";
const newTest = "packages/views/settings/components/code-tab.test.tsx";
const disposition = "## Upstream Overlap Disposition\n\n| Row | Decision |\n| --- | --- |\n| C01 | Keep fork: upstream folds comments only |\n";
const overlapPin = "# Upstream overlap re-check\n\n- Refresh 2026-12-10: fork `UPSTREAM_VERSION` is synced to `0.6.0`.\n\n## Totals\n";

// An upstream sync that satisfies the overlap rules, so a test can isolate the fork-file-loss rules.
function syncGuard(input) {
  const merged = { ...fixture, ...input };
  return checkForkSync({
    upstreamVersion: "0.6.0",
    overlap: overlapPin,
    ...merged,
    changes: [...merged.changes, { status: "M", path: OVERLAP_LEDGER }],
    body: `${merged.body ?? ""}\n\n${disposition}`,
  });
}

const ported = `Ported: ${oldUI} -> ${newUI}\nPorted: ${oldTest} -> ${newTest}`;

test("CHE-867 deletion fixture fails with H01 and both deleted paths", () => {
  const result = syncGuard(fixture);
  assert.equal(result.sync, true);
  assert.equal(result.violations.length, 2, "CHE-867 deleted the H01 UI and its fork-authored guarding test");
  assert.match(result.violations.join("\n"), new RegExp(`H01.*${oldUI}`));
  assert.match(result.violations.join("\n"), new RegExp(`fork-authored test.*${oldTest}`));
});

test("CHE-867 Ported: lines pass when both replacement files exist", () => {
  assert.deepEqual(syncGuard({ ...fixture, body: `${fixture.body}\n${ported}` }).violations, []);
});

test("normal non-sync PRs are not affected by identical deletions", () => {
  assert.deepEqual(syncGuard({ ...fixture, title: "refactor(settings): remove legacy UI" }), { sync: false, violations: [] });
});

for (const input of [
  { headRef: "upstream-sync/v0.8.0" },
  { title: "CHE-867: sync upstream multica v0.6.0" },
  { title: "chore(fork): sync upstream multica v0.7.0 (CHE-2005) [merge]" },
  { title: "chore(multica): merge upstream v0.7.1 (CHE-2241) [merge]" },
  { changes: [{ status: "M", path: "UPSTREAM_VERSION" }] },
]) {
  test(`sync detection: ${JSON.stringify(input)}`, () => assert.equal(isUpstreamSync(input), true));
}

test("a title about the sync guard itself is not a sync", () => {
  assert.equal(isUpstreamSync({ title: "ci(fork): guard upstream sync deletions (CHE-2412) [squash]" }), false);
});

test("renames protect the previous Source and test paths", () => {
  const changes = [
    { status: "R100", previousPath: oldUI, path: newUI },
    { status: "R075", previousPath: oldTest, path: newTest },
  ];
  assert.equal(syncGuard({ ...fixture, changes }).violations.length, 2);
  assert.deepEqual(syncGuard({ ...fixture, changes, body: ported }).violations, []);
});

test("each lost file needs its own Ported: line with an existing destination", () => {
  assert.equal(syncGuard({ ...fixture, body: `Ported: ${oldUI} -> ${newUI}` }).violations.length, 1);
  assert.equal(syncGuard({ ...fixture, body: ported, headFiles: [] }).violations.length, 2);
  assert.equal(syncGuard({ ...fixture, body: `Ported: ${oldUI} -> ${oldUI}` }).violations.length, 2);
});

test("backtick paths and Markdown list acknowledgements are accepted", () => {
  const body = `- Ported: \`${oldUI}\` -> \`${newUI}\`\n* Ported: \`${oldTest}\` -> \`${newTest}\``;
  assert.deepEqual(syncGuard({ ...fixture, body }).violations, []);
});

test("quoted, fenced and commented examples do not acknowledge ports", () => {
  for (const body of [`> ${ported.replaceAll("\n", "\n> ")}`, `\`\`\`text\n${ported}\n\`\`\``, `~~~\n${ported}\n~~~`, `<!--\n${ported}\n-->`]) {
    assert.equal(syncGuard({ ...fixture, body }).violations.length, 2);
  }
});

test("Source directory, wildcard, shorthand and shared-feature paths are protected", () => {
  const ledger = [
    "| C01 Disclosure | Source: `packages/views/issues/components/thread.ts`, `description.tsx`. |",
    "| G01 Budgets | Source: `server/internal/governance/budget*.go`. |",
    "| O01 CI | Source: `.github/workflows/`. |",
    "| O02 Shared CI | Source: `.github/workflows/check.yml`. |",
  ].join("\n");
  const changes = ["packages/views/issues/components/description.tsx", "server/internal/governance/budget_check.go", ".github/workflows/check.yml"]
    .map((path) => ({ status: "D", path }));
  const result = syncGuard({ ...fixture, ledger, changes });
  assert.equal(result.violations.length, 3);
  assert.match(result.violations[0], /C01/);
  assert.match(result.violations[1], /G01/);
  assert.match(result.violations[2], /O01, O02/);
});

test("modifications and unrelated upstream test deletions pass", () => {
  const changes = [{ status: "M", path: oldUI }, { status: "D", path: "upstream/unchanged.test.ts" }];
  assert.deepEqual(syncGuard({ ...fixture, changes }).violations, []);
});

test("a shorthand Source filename after a directory stays in that directory", () => {
  const ledger = "| H01 GitHub | Source: `server/internal/handler/`, `github.go`. |";
  const result = syncGuard({ ...fixture, ledger, changes: [{ status: "D", path: "server/internal/github.go" }] });
  assert.deepEqual(result.violations, []);
});

test("the live H01 ledger protects its backend and repositories UI sources", () => {
  const ledger = readFileSync(new URL("../docs/fork/FORK-FEATURES.md", import.meta.url), "utf8");
  const changes = ["server/internal/handler/github.go", "packages/views/settings/components/repositories-section.tsx"]
    .map((path) => ({ status: "D", path }));
  const result = syncGuard({ ...fixture, ledger, changes });
  assert.equal(result.violations.length, 2);
  assert.ok(result.violations.every((violation) => violation.includes("H01")));
});

function repositoryFixture(context) {
  const cwd = mkdtempSync(join(tmpdir(), "fork-sync-guard-"));
  context.after(() => rmSync(cwd, { recursive: true, force: true }));
  const git = (...args) => execFileSync("git", ["-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "core.hooksPath=/dev/null", ...args], { cwd, encoding: "utf8" });
  const write = (path, text) => {
    mkdirSync(dirname(join(cwd, path)), { recursive: true });
    writeFileSync(join(cwd, path), text);
  };
  const commit = () => {
    git("add", ".");
    git("commit", "--no-gpg-sign", "-qm", "fixture");
    return git("rev-parse", "HEAD").trim();
  };
  git("init", "--quiet", "--template=", "--initial-branch=main");
  write("UPSTREAM_VERSION", "1.0.0\n");
  write(newUI, "upstream replacement UI\n");
  write(newTest, "upstream replacement test\n");
  write("server/upstream_test.go", "upstream assertion\n");
  write("server/modified_test.go", "upstream assertion\n");
  const upstreamSha = commit();
  git("tag", "v1.0.0");
  git("tag", "v1.1.0");
  write("docs/fork/FORK-FEATURES.md", fixture.ledger);
  write(oldUI, "fork multi-org UI\n");
  write(oldTest, "fork multi-org test\n");
  write(OVERLAP_LEDGER, "# Upstream overlap re-check\n\n- Pin: `0.9.0`.\n\n## Totals\n");
  write("server/modified_test.go", "fork assertion\n");
  write("tests/test_policy.py", "fork policy assertion\n");
  write("e2e/fork.spec.ts", "fork browser assertion\n");
  const base = commit();
  git("rm", oldUI, oldTest, "server/upstream_test.go", "server/modified_test.go", "tests/test_policy.py");
  git("mv", "e2e/fork.spec.ts", "e2e/ported.spec.ts");
  write("docs/fork/FORK-FEATURES.md", "PR head erased the ledger\n");
  write("UPSTREAM_VERSION", "1.1.0\n");
  write(OVERLAP_LEDGER, "# Upstream overlap re-check\n\n- Pin: `v1.1.0`.\n\n## Totals\n");
  write("scripts/fork-sync-guard.mjs", 'throw new Error("untrusted PR code executed");\n');
  const head = commit();
  const pullRequest = { title: fixture.title, body: disposition, base: { sha: base }, head: { sha: head, ref: fixture.headRef } };
  return { cwd, git, write, pullRequest, upstreamSha };
}

test("Git collection uses the base ledger and distinguishes fork tests from untouched upstream tests", (context) => {
  const { cwd, pullRequest } = repositoryFixture(context);
  const input = collectForkSync(pullRequest, cwd);
  assert.equal(input.ledger, fixture.ledger);
  assert.ok(input.forkTests.includes(oldTest));
  assert.ok(input.forkTests.includes("server/modified_test.go"));
  assert.ok(input.forkTests.includes("tests/test_policy.py"));
  assert.ok(input.forkTests.includes("e2e/fork.spec.ts"));
  assert.ok(!input.forkTests.includes("server/upstream_test.go"));
  const result = checkForkSync(input);
  assert.equal(result.violations.length, 5);
  assert.match(result.violations.join("\n"), /e2e\/fork.spec.ts was renamed to e2e\/ported.spec.ts/);
  assert.ok(!result.violations.some((violation) => violation.includes("server/upstream_test.go")));
});

test("CLI fails on losses, passes Ported: acknowledgements, and never executes PR-head code", (context) => {
  const { cwd, git, write, pullRequest } = repositoryFixture(context);
  const eventPath = join(cwd, "event.json");
  const script = fileURLToPath(new URL("./fork-sync-guard.mjs", import.meta.url));
  const run = () => {
    write("event.json", JSON.stringify({ pull_request: pullRequest }));
    return spawnSync(process.execPath, [script], { cwd, env: { ...process.env, GITHUB_EVENT_PATH: eventPath }, encoding: "utf8" });
  };
  const red = run();
  assert.equal(red.status, 1);
  assert.match(red.stderr, /Fork sync guard FAILED/);
  assert.ok(red.stderr.includes(`H01: ${oldUI} was deleted`));
  assert.ok(red.stderr.includes(`fork-authored test: ${oldTest} was deleted`));
  pullRequest.body = `${disposition}\n${ported}\nPorted: server/modified_test.go -> ${newTest}\nPorted: tests/test_policy.py -> ${newTest}\nPorted: e2e/fork.spec.ts -> e2e/ported.spec.ts`;
  const green = run();
  assert.equal(green.status, 0, green.stderr);
  assert.match(green.stdout, /Fork sync guard PASSED/);
  assert.equal(git("rev-parse", "HEAD").trim(), pullRequest.head.sha);
});

test("missing upstream tag fails closed for syncs but does not affect ordinary PRs", (context) => {
  const { cwd, git, pullRequest } = repositoryFixture(context);
  git("tag", "-d", "v1.0.0");
  const unreachable = join(cwd, "no-such-upstream");
  assert.throws(() => collectForkSync(pullRequest, cwd, unreachable), /Could not fetch upstream tag v1\.0\.0/);
  assert.deepEqual(checkForkSync(collectForkSync({ ...pullRequest, title: "refactor: cleanup", head: { ...pullRequest.head, sha: pullRequest.base.sha, ref: "agent/x" } }, cwd, unreachable)), { sync: false, violations: [] });
});

test("missing upstream tag is fetched from the upstream remote (CHE-6097)", (context) => {
  const { cwd, git, pullRequest } = repositoryFixture(context);
  const upstream = mkdtempSync(join(tmpdir(), "fork-sync-upstream-"));
  context.after(() => rmSync(upstream, { recursive: true, force: true }));
  git("clone", "--quiet", "--bare", cwd, upstream);
  git("tag", "-d", "v1.0.0");
  assert.throws(() => git("rev-parse", "--verify", "refs/tags/v1.0.0^{commit}"));
  const input = collectForkSync(pullRequest, cwd, upstream);
  assert.ok(input.forkTests.includes(oldTest));
  assert.equal(checkForkSync(input).violations.length, 5);
  assert.equal(git("remote").trim(), "", "the fetch adds no remote");
});

test("a sync with no parseable Source paths fails closed", () => {
  assert.throws(() => checkForkSync({ ...fixture, ledger: "" }), /No Source paths/);
});

const overlapSync = { title: "chore(fork): sync upstream multica v0.6.0", headRef: "upstream-sync/v0.6.0", changes: [{ status: "M", path: "UPSTREAM_VERSION" }, { status: "M", path: OVERLAP_LEDGER }], ledger: fixture.ledger, forkTests: [], headFiles: [], upstreamVersion: "0.6.0", overlap: overlapPin, body: disposition };

test("an upstream sync that leaves UPSTREAM-OVERLAP.md untouched fails with an actionable violation (CHE-12177)", () => {
  const result = checkForkSync({ ...overlapSync, changes: [{ status: "M", path: "UPSTREAM_VERSION" }] });
  assert.equal(result.sync, true);
  assert.equal(result.violations.length, 1);
  assert.match(result.violations[0], /docs\/fork\/UPSTREAM-OVERLAP\.md was not updated/);
  assert.match(result.violations[0], /PROCESS\.md/);
});

test("deleting UPSTREAM-OVERLAP.md does not count as a refresh", () => {
  const changes = [{ status: "M", path: "UPSTREAM_VERSION" }, { status: "D", path: OVERLAP_LEDGER }];
  assert.match(checkForkSync({ ...overlapSync, changes, overlap: null }).violations.join("\n"), /was not updated/);
});

test("a sync that bumps UPSTREAM_VERSION while the overlap pin names an older version fails", () => {
  const overlap = "# Upstream overlap re-check\n\n- Refresh: fork is synced to `0.5.9`.\n\n## Totals\n";
  const result = checkForkSync({ ...overlapSync, overlap });
  assert.equal(result.violations.length, 1);
  assert.match(result.violations[0], /newest refresh .* does not reference the target UPSTREAM_VERSION 0\.6\.0/);
});

test("the pin must be the exact version in the newest refresh bullet, not a longer version, a later row or an older refresh", () => {
  for (const overlap of [
    "# Upstream overlap\n\n- synced to `0.6.01`.\n\n## Totals\n",
    "# Upstream overlap\n\n- synced to `10.6.0`.\n\n## Totals\n",
    "# Upstream overlap\n\n- synced to `0.6.0.1`.\n\n## Totals\n",
    "# Upstream overlap\n\n- no pin here\n\n## Rows\n\n| C01 | v0.6.0 |\n",
    "# Upstream overlap\n\n- Refresh 2026-12-10: synced to `v0.5.9`.\n- TODO: check v0.6.0 next.\n\n## Totals\n",
    "# Upstream overlap\n\n- Refresh 2026-12-10: synced to `v0.5.9`.\n\nTODO: check v0.6.0 next.\n\n## Totals\n",
    "# Upstream overlap\n\nsynced to v0.6.0 in prose, no bullet\n\n## Totals\n",
    null,
  ]) {
    assert.match(checkForkSync({ ...overlapSync, overlap }).violations.join("\n"), /newest refresh .* does not reference/, String(overlap));
  }
  for (const pin of ["`0.6.0`", "v0.6.0+15", "`v0.6.0`.", "0.6.0, merged"]) {
    assert.deepEqual(checkForkSync({ ...overlapSync, overlap: `# Overlap\n\n- ${pin}\n- Refresh 2026-12-01: v0.5.0\n\n## Totals\n` }).violations, [], pin);
  }
  const wrapped = "# Overlap\n\n- Refresh 2026-12-10: fork main vs upstream tag\n  **`v0.6.0`** (done).\n\n## Totals\n";
  assert.deepEqual(checkForkSync({ ...overlapSync, overlap: wrapped }).violations, []);
});

test("the pin also accepts the verified commit SHA of the target upstream tag", () => {
  const sha = "2e230d5e40549caa4ccafa71fb444274dfaccfbd";
  const overlap = `# Overlap\n\n- Refresh: upstream \`${sha.slice(0, 12)}\`.\n\n## Totals\n`;
  assert.deepEqual(checkForkSync({ ...overlapSync, overlap, upstreamSha: sha }).violations, []);
  assert.match(checkForkSync({ ...overlapSync, overlap, upstreamSha: "f".repeat(40) }).violations.join("\n"), /newest refresh/);
  assert.match(checkForkSync({ ...overlapSync, overlap }).violations.join("\n"), /newest refresh/, "an unverified SHA never counts");
  assert.match(checkForkSync({ ...overlapSync, overlap: overlap.replace(sha.slice(0, 12), sha.slice(0, 6)), upstreamSha: sha }).violations.join("\n"), /newest refresh/, "a short SHA never counts");
});

test("a sync PR without UPSTREAM_VERSION at the head fails closed", () => {
  assert.match(checkForkSync({ ...overlapSync, upstreamVersion: "" }).violations.join("\n"), /UPSTREAM_VERSION is missing/);
});

test("a sync PR body without an Upstream Overlap Disposition section fails", () => {
  for (const body of [null, "Closes CHE-1", "## Summary\n\nKeep fork for C01", "```\n## Upstream Overlap Disposition\nKeep fork\n```", "<!--\n## Upstream Overlap Disposition\nKeep fork\n-->", "> ## Upstream Overlap Disposition\n> Keep fork"]) {
    const result = checkForkSync({ ...overlapSync, body });
    assert.equal(result.violations.length, 1, String(body));
    assert.match(result.violations[0], /no '## Upstream Overlap Disposition' section/);
  }
});

test("a decision that is only quoted does not satisfy the disposition", () => {
  const result = checkForkSync({ ...overlapSync, body: "## Upstream Overlap Disposition\n> Keep fork: C01\n" });
  assert.match(result.violations.join("\n"), /lists no decision/);
});

const checked = "Check: `git grep -n rename upstream/v0.6.0 -- server/`";
const resulted = "Result: no new fork-overlapping file found";

test("a disposition section needs a decision per overlap or a None with Check and Result", () => {
  const empty = checkForkSync({ ...overlapSync, body: "## Upstream Overlap Disposition\n\n## Verification\nKeep fork in verification only\n" });
  assert.match(empty.violations.join("\n"), /lists no decision/);
  const bare = checkForkSync({ ...overlapSync, body: "## Upstream Overlap Disposition\nNone (no new overlaps)\n" });
  assert.equal(bare.violations.length, 2);
  assert.match(bare.violations.join("\n"), /'Check:' field/);
  assert.match(bare.violations.join("\n"), /'Result:' field/);
  const dashOnly = checkForkSync({ ...overlapSync, body: "## Upstream Overlap Disposition\nNone (no new overlaps) - \n" });
  assert.equal(dashOnly.violations.length, 2);
});

test("None (no new overlaps) needs separate Check and Result fields (CHE-12177 decision)", () => {
  const body = (...lines) => `## Upstream Overlap Disposition\nNone (no new overlaps)\n${lines.join("\n")}\n`;
  const onlyCheck = checkForkSync({ ...overlapSync, body: body(checked) });
  assert.match(onlyCheck.violations.join("\n"), /'Result:' field/);
  assert.doesNotMatch(onlyCheck.violations.join("\n"), /'Check:' field/);
  const onlyResult = checkForkSync({ ...overlapSync, body: body(resulted) });
  assert.match(onlyResult.violations.join("\n"), /'Check:' field/);
  assert.doesNotMatch(onlyResult.violations.join("\n"), /'Result:' field/);
  assert.match(checkForkSync({ ...overlapSync, body: body("Evidence: `git grep -n rename upstream/v0.6.0` found nothing in server/") }).violations.join("\n"), /'Check:' field/);
  assert.deepEqual(checkForkSync({ ...overlapSync, body: body(checked, resulted) }).violations, []);
  assert.deepEqual(checkForkSync({ ...overlapSync, body: body(`- ${checked}`, `- ${resulted}`) }).violations, []);
  assert.deepEqual(checkForkSync({ ...overlapSync, body: body(`${checked} ${resulted}`) }).violations, [], "both fields on one line");
  assert.deepEqual(checkForkSync({ ...overlapSync, body: `## Upstream Overlap Disposition\nNone (no new overlaps). ${checked} ${resulted}\n` }).violations, [], "fields inside the None line");
  const table = `## Overlap\n\n| Field | Value |\n| --- | --- |\n| None (no new overlaps) | |\n| Check | \`git grep -n rename upstream/v0.6.0\` |\n| Result | no new fork-overlapping file found |\n`;
  assert.deepEqual(checkForkSync({ ...overlapSync, body: table }).violations, []);
});

test("unfinished or placeholder Check and Result values fail", () => {
  for (const [check, result] of [
    [checked, "pending"], [checked, "audit not run"], [checked, "TBD"], [checked, "n/a"], [checked, "Result: in progress"], [checked, "not verified yet"],
    ["TBD", resulted], ["Check: audit not run", resulted], ["Check: pending", resulted], ["Check: grep", resulted],
  ]) {
    const body = `## Upstream Overlap Disposition\nNone (no new overlaps)\n${check.startsWith("Check") ? check : `Check: ${check}`}\n${result.startsWith("Result") ? result : `Result: ${result}`}\n`;
    assert.ok(checkForkSync({ ...overlapSync, body }).violations.length >= 1, `${check} / ${result}`);
  }
  const unfinished = checkForkSync({ ...overlapSync, body: `## Upstream Overlap Disposition\nNone (no new overlaps)\n${checked}\nResult: pending\n` });
  assert.equal(unfinished.violations.length, 1);
  assert.match(unfinished.violations[0], /'Result:' field/);
});

test("each unfinished field fails on its own against a valid counterpart, including 'not yet' phrases (CHE-12177 round 4)", () => {
  const body = (check, result) => `## Upstream Overlap Disposition\nNone (no new overlaps)\nCheck: ${check}\nResult: ${result}\n`;
  const goodCheck = "`git grep -n rename upstream/v0.6.0 -- server/`";
  const goodResult = "no new fork-overlapping file found";
  for (const bad of ["not yet run", "not yet checked", "not run", "not done", "not yet", "never run", "audit not run", "pending", "TBD"]) {
    const asCheck = checkForkSync({ ...overlapSync, body: body(bad, goodResult) });
    assert.match(asCheck.violations.join("\n"), /'Check:' field/, `check: ${bad}`);
    const asResult = checkForkSync({ ...overlapSync, body: body(goodCheck, bad) });
    assert.equal(asResult.violations.length, 1, `result: ${bad}`);
    assert.match(asResult.violations[0], /'Result:' field/, `result: ${bad}`);
  }
  assert.match(checkForkSync({ ...overlapSync, body: body(`${goodCheck} not yet run`, goodResult) }).violations.join("\n"), /'Check:' field/, "a command marked not yet run");
  assert.match(checkForkSync({ ...overlapSync, body: body(goodCheck, "not yet run") }).violations.join("\n"), /'Result:' field/, "a real command with an unfinished result");
});

test("markdown-wrapped placeholders and a status after a backticked command fail (CHE-12177 round 5)", () => {
  const body = (check, result) => `## Overlap\nNone (no new overlaps)\nCheck: ${check}\nResult: ${result}\n`;
  const goodCheck = "git grep -n rename v0.6.0";
  const goodResult = "no matches";
  for (const bad of ["`pending`", "`TBD`", "`not run`", "`not yet run`", "**pending**", "_TBD_", '"pending"', "'n/a'", "**`pending`**", "`todo`."]) {
    const asResult = checkForkSync({ ...overlapSync, body: body(goodCheck, bad) });
    assert.equal(asResult.violations.length, 1, `result: ${bad}`);
    assert.match(asResult.violations[0], /'Result:' field/, `result: ${bad}`);
    assert.match(checkForkSync({ ...overlapSync, body: body(bad, goodResult) }).violations.join("\n"), /'Check:' field/, `check: ${bad}`);
  }
  for (const bad of ["`git grep -n rename v0.6.0` pending", "`git grep -n rename v0.6.0`, TBD", "`git grep -n rename v0.6.0` not run"]) {
    assert.match(checkForkSync({ ...overlapSync, body: body(bad, goodResult) }).violations.join("\n"), /'Check:' field/, bad);
  }
  assert.match(checkForkSync({ ...overlapSync, body: body("`git grep -n rename v0.6.0`", "`git grep` found nothing, pending") }).violations.join("\n"), /'Result:' field/);
  assert.deepEqual(checkForkSync({ ...overlapSync, body: body("`git grep -n pending v0.6.0`", "no matches for `TBD`") }).violations, []);
});

test("literal search terms such as pending stay valid in a Check or Result", () => {
  const body = (check, result) => `## Upstream Overlap Disposition\nNone (no new overlaps)\nCheck: ${check}\nResult: ${result}\n`;
  for (const [check, result] of [
    ["git grep -n pending v0.6.0", "no matches"],
    ["`git grep -n pending upstream/v0.6.0 -- server/`", "no matches"],
    ["git grep -n 'TBD' upstream/v0.6.0", "found nothing"],
    ["`git grep -n rename upstream/v0.6.0`", "no matches for `pending` or `TBD` either"],
  ]) {
    assert.deepEqual(checkForkSync({ ...overlapSync, body: body(check, result) }).violations, [], `${check} / ${result}`);
  }
});

test("None (no new overlaps) needs Check and Result outside the footers", () => {
  for (const tail of ["Closes CHE-12177", "Evidence: TBD\nCloses CHE-12177\nAgent: someone"]) {
    const result = checkForkSync({ ...overlapSync, body: `## Upstream Overlap Disposition\nNone (no new overlaps)\n${tail}\n` });
    assert.match(result.violations.join("\n"), /'Check:' field/, tail);
  }
  const real = `## Upstream Overlap Disposition\nNone (no new overlaps)\n${checked}\n${resulted}\nCloses CHE-12177\n`;
  assert.deepEqual(checkForkSync({ ...overlapSync, body: real }).violations, []);
});

test("None (no new overlaps) rejects any overlap item, including undecided bullets (CHE-12177 round 3)", () => {
  for (const extra of ["- C02 TBD", "- C01 Keep fork", "  - C02 TBD", "| C02 | TBD |", "C02 TBD", "1. W23", "Adopt upstream: C14"]) {
    const result = checkForkSync({ ...overlapSync, body: `## Overlap\n\nNone (no new overlaps)\n${checked}\n${resulted}\n${extra}\n` });
    assert.equal(result.violations.length, 1, extra);
    assert.match(result.violations[0], /cannot be mixed with overlap items/, extra);
  }
});

test("a table without outer pipes has a scaffolding header, not an evidence or decision row", () => {
  const body = "## Upstream Overlap Disposition\n\nRow | Decision\n--- | ---\nC01 | Keep fork\nC02 | Adopt upstream\n";
  assert.deepEqual(checkForkSync({ ...overlapSync, body }).violations, []);
  const none = "## Upstream Overlap Disposition\n\nRow | Decision\n--- | ---\nNone (no new overlaps) | \n";
  assert.match(checkForkSync({ ...overlapSync, body: none }).violations.join("\n"), /'Check:' field/);
});

test("every item needs a decision, so a TBD row cannot hide behind a Keep fork row", () => {
  const body = "## Upstream Overlap Disposition\n\n| Row | Decision |\n| --- | --- |\n| C01 | Keep fork |\n| C02 | TBD |\n";
  const result = checkForkSync({ ...overlapSync, body });
  assert.equal(result.violations.length, 1);
  assert.match(result.violations[0], /item has no decision.*C02/);
  assert.match(checkForkSync({ ...overlapSync, body: "## Upstream Overlap Disposition\n- C01 Keep fork\n- C02 TBD\n" }).violations.join("\n"), /C02/);
});

test("Coexist needs a follow-up issue or link", () => {
  const bare = checkForkSync({ ...overlapSync, body: "## Upstream Overlap Disposition\n- W23: Coexist\n" });
  assert.match(bare.violations.join("\n"), /Coexist without a follow-up/);
  for (const line of ["- W23: Coexist, follow-up CHE-12 ", "- W23: Coexist, see https://example.invalid/issues/1", "- W23: Coexist (#42)", "- W23: Coexist\n  follow-up CHE-12"]) {
    assert.deepEqual(checkForkSync({ ...overlapSync, body: `## Upstream Overlap Disposition\n${line}\n` }).violations, [], line);
  }
});

test("each decision keyword, an alternate Overlap heading or table and an evidenced None satisfy the disposition", () => {
  for (const line of ["Adopt upstream: C14 chat rename", "- Coexist with follow-up CHE-1: W23", "keep fork (C01)"]) {
    assert.deepEqual(checkForkSync({ ...overlapSync, body: `Closes CHE-1\n\n## Upstream Overlap Disposition\n${line}\n\n## Tests\n` }).violations, [], line);
  }
  const table = "## Overlap\n\n| Row | Decision |\n| :-- | --- |\n| C01 | Keep fork |\n| C02 | Adopt upstream |\n| W23 | Coexist, follow-up CHE-9 |\n";
  assert.deepEqual(checkForkSync({ ...overlapSync, body: table }).violations, []);
  const none = `### Upstream Overlap\nNone (no new overlaps)\n${checked}\n${resulted}\n`;
  assert.deepEqual(checkForkSync({ ...overlapSync, body: none }).violations, []);
});

test("an upstream sync with a refreshed overlap ledger and disposition passes", () => {
  assert.deepEqual(checkForkSync(overlapSync), { sync: true, violations: [] });
});

test("non-sync PRs are not subject to the overlap rules", () => {
  assert.deepEqual(checkForkSync({ title: "fix(ci): tweak guard", headRef: "agent/x", changes: [{ status: "M", path: "README.md" }], body: null }), { sync: false, violations: [] });
});

test("Git collection reads the target version and overlap ledger from the PR head", (context) => {
  const { cwd, git, pullRequest, upstreamSha } = repositoryFixture(context);
  const input = collectForkSync(pullRequest, cwd);
  assert.equal(input.upstreamVersion, "1.1.0", "the head version, not the base version 1.0.0");
  assert.equal(input.upstreamSha, upstreamSha);
  assert.match(input.overlap, /Pin: `v1\.1\.0`/);
  assert.ok(!checkForkSync(input).violations.some((violation) => violation.includes("UPSTREAM-OVERLAP")));
  git("rm", "-q", OVERLAP_LEDGER);
  git("-c", "user.name=F", "-c", "user.email=f@example.invalid", "-c", "core.hooksPath=/dev/null", "commit", "--no-gpg-sign", "-qm", "drop overlap");
  const head = git("rev-parse", "HEAD").trim();
  const dropped = collectForkSync({ ...pullRequest, head: { ...pullRequest.head, sha: head } }, cwd);
  assert.equal(dropped.overlap, null);
  assert.match(checkForkSync(dropped).violations.join("\n"), /UPSTREAM-OVERLAP\.md was not updated/);
});

test("the live overlap ledger pins the live UPSTREAM_VERSION", () => {
  const version = readFileSync(new URL("../UPSTREAM_VERSION", import.meta.url), "utf8").trim();
  const overlap = readFileSync(new URL("../docs/fork/UPSTREAM-OVERLAP.md", import.meta.url), "utf8");
  assert.deepEqual(checkForkSync({ ...overlapSync, upstreamVersion: version, overlap }).violations, []);
});

test("the workflow uses trusted code on a hosted runner and reruns on every push, not on body edits (CHE-4385)", () => {
  const workflow = readFileSync(new URL("../.github/workflows/pr-guards.yml", import.meta.url), "utf8");
  assert.match(workflow, /pull_request_target:/);
  assert.match(workflow, /types: \[opened, synchronize, reopened, ready_for_review\]/);
  assert.match(workflow, /ref: \$\{\{ github.workflow_sha \}\}/);
  assert.match(workflow, /runs-on: ubuntu-24.04/);
  assert.match(workflow, /persist-credentials: false/);
  assert.match(workflow, /fetch-depth: 0/);
  assert.match(workflow, /test "\$\(git rev-parse FETCH_HEAD\)" = "\$EXPECTED_HEAD"/);
  assert.doesNotMatch(workflow, /self-hosted|pull_request\.head\.repo/);
  assert.deepEqual(workflow.match(/secrets\.\w+/g), ["secrets.GITHUB_TOKEN", "secrets.GUARD_POLICY_READ_TOKEN"], "only the read-only token of the changelog job and the read-only guard policy token (CHE-5752)");
  assert.match(workflow, /node scripts\/fork-sync-guard.mjs/);
});
