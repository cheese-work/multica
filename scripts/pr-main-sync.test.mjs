import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

const load = () => import("./pr-main-sync.mjs");

const pr = (n, over = {}) => ({
  number: n,
  title: `feat: thing CHE-${n}`,
  body: "",
  base: { ref: "main" },
  head: { ref: `agent/x/che-${n}-abc`, sha: `sha${n}`, repo: { full_name: "o/r" } },
  ...over,
});

// Fake gh + multica; records every write so a test can assert "no push" / "one task".
const fakes = ({ prs, behind = {}, update = {}, active = {}, tasks = [] }) => {
  const log = { updates: [], created: [], runsChecked: [], drafted: [], order: [] };
  const gh = {
    openPrs: async () => prs,
    behindBy: async (sha) => behind[sha] ?? 1,
    updateBranch: async (number, expectedHeadSha) => {
      log.updates.push([number, expectedHeadSha]);
      return update[number] ?? "merged";
    },
    convertToDraft: async (p) => {
      log.drafted.push(p.number);
      log.order.push(`draft ${p.number}`);
    },
  };
  const multica = {
    activeRuns: async (id) => {
      log.runsChecked.push(id);
      return active[id] ?? [];
    },
    findConflictTask: async (number) => tasks.find((t) => t.pr === number),
    createConflictTask: async (p, id) => {
      log.created.push([p.number, id]);
      log.order.push(`task ${p.number}`);
    },
  };
  return { gh, multica, log };
};

const run = async (f) => (await load()).syncPrs({ ...f, repo: "o/r", base: "main", print: () => {} });

test("a PR behind main gets one update-branch call pinned to its head sha", async () => {
  const f = fakes({ prs: [pr(1)] });
  await run(f);
  assert.deepEqual(f.log.updates, [[1, "sha1"]]);
  assert.deepEqual(f.log.created, []);
});

test("a PR already current with main is left alone", async () => {
  const f = fakes({ prs: [pr(1)], behind: { sha1: 0 } });
  await run(f);
  assert.deepEqual(f.log.updates, []);
});

test("a conflicting PR gets one author task and no further push", async () => {
  const f = fakes({ prs: [pr(2)], update: { 2: "conflict" } });
  await run(f);
  assert.deepEqual(f.log.created, [[2, "CHE-2"]]);
});

test("a conflicting non-draft PR is converted to draft before its conflict task is opened", async () => {
  const f = fakes({ prs: [pr(2)], update: { 2: "conflict" } });
  await run(f);
  assert.deepEqual(f.log.drafted, [2]);
  assert.deepEqual(f.log.order, ["draft 2", "task 2"]);
});

test("a conflict that already has a task still converts the PR to draft, and opens no second task", async () => {
  const f = fakes({ prs: [pr(2)], update: { 2: "conflict" }, tasks: [{ pr: 2 }] });
  await run(f);
  assert.deepEqual(f.log.drafted, [2]);
  assert.deepEqual(f.log.created, []);
});

test("an already-draft PR is not converted and is not touched at all", async () => {
  const f = fakes({ prs: [pr(2, { draft: true })], update: { 2: "conflict" } });
  await run(f);
  assert.deepEqual(f.log.drafted, []);
  assert.deepEqual(f.log.updates, []);
  assert.deepEqual(f.log.created, []);
});

test("an external fork PR is never converted to draft", async () => {
  const f = fakes({
    prs: [pr(5, { head: { ref: "agent/x/che-5", sha: "s5", repo: { full_name: "fork/r" } } })],
    update: { 5: "conflict" },
  });
  await run(f);
  assert.deepEqual(f.log.drafted, []);
  assert.deepEqual(f.log.created, []);
});

test("a clean merge, a moved head and a stacked PR are not converted to draft", async () => {
  const f = fakes({ prs: [pr(1), pr(2), pr(3)], update: { 2: "moved", 3: "stacked" } });
  await run(f);
  assert.deepEqual(f.log.drafted, []);
});

test("a dry run reports the conflict and converts nothing", async () => {
  const f = fakes({ prs: [pr(2)], update: { 2: "would-conflict" } });
  await run(f);
  assert.deepEqual(f.log.drafted, []);
  assert.deepEqual(f.log.created, [[2, "CHE-2"]]);
});

test("if the draft conversion fails the conflict task is still opened and the run reports the failure", async () => {
  const f = fakes({ prs: [pr(2)], update: { 2: "conflict" } });
  f.gh.convertToDraft = async () => {
    throw new Error("graphql down");
  };
  await assert.rejects(run(f), /graphql down/);
  assert.deepEqual(f.log.created, [[2, "CHE-2"]]);
});

test("a conflict with an existing task for that PR does not create a second task", async () => {
  const f = fakes({ prs: [pr(2)], update: { 2: "conflict" }, tasks: [{ pr: 2 }] });
  await run(f);
  assert.deepEqual(f.log.created, []);
});

test("a PR whose linked issue has an active author run is skipped before any merge", async () => {
  const f = fakes({ prs: [pr(3)], active: { "CHE-3": [{ id: "run" }] } });
  await run(f);
  assert.deepEqual(f.log.runsChecked, ["CHE-3"]);
  assert.deepEqual(f.log.updates, []);
});

test("if the author pushed in between, the rejected update is skipped quietly", async () => {
  const f = fakes({ prs: [pr(4)], update: { 4: "moved" } });
  await run(f);
  assert.deepEqual(f.log.created, []);
});

test("fork PRs, other bases and PRs with no linked issue are skipped without a merge", async () => {
  const f = fakes({
    prs: [
      pr(5, { head: { ref: "agent/x/che-5", sha: "s5", repo: { full_name: "fork/r" } } }),
      pr(6, { base: { ref: "release" } }),
      pr(7, { title: "no issue", head: { ref: "topic", sha: "s7", repo: { full_name: "o/r" } } }),
    ],
  });
  await run(f);
  assert.deepEqual(f.log.updates, []);
});

test("one failing PR does not stop the rest; the run reports failure at the end", async () => {
  const f = fakes({ prs: [pr(8), pr(9)] });
  f.gh.updateBranch = async (n) => {
    if (n === 8) throw new Error("boom");
    f.log.updates.push([n]);
    return "merged";
  };
  await assert.rejects(run(f), /boom/);
  assert.deepEqual(f.log.updates, [[9]]);
});

test("authorOf is the agent in the branch name, not whoever the issue is assigned to", async () => {
  const { authorOf } = await load();
  assert.equal(authorOf({ head: { ref: "agent/x99-claude-sonnet-200k/che-1-abc" } }), "x99-claude-sonnet-200k");
  assert.equal(authorOf({ head: { ref: "topic/che-1" } }), undefined);
});

test("--pr limits the run to the listed PRs", async () => {
  const f = fakes({ prs: [pr(10), pr(11)] });
  await (await load()).syncPrs({ ...f, repo: "o/r", base: "main", only: [11], print: () => {} });
  assert.deepEqual(f.log.updates, [[11, "sha11"]]);
});

test("issueIdOf reads the identifier from branch, then title, then body", async () => {
  const { issueIdOf } = await load();
  assert.equal(issueIdOf({ head: { ref: "agent/a/che-3609-xyz" }, title: "", body: "" }), "CHE-3609");
  assert.equal(issueIdOf({ head: { ref: "topic" }, title: "fix (CHE-12)", body: "" }), "CHE-12");
  assert.equal(issueIdOf({ head: { ref: "topic" }, title: "t", body: "Closes CHE-77" }), "CHE-77");
  assert.equal(issueIdOf({ head: { ref: "topic" }, title: "t", body: "" }), undefined);
});

test("taskOwner: the branch's agent, else the issue assignee, else a loud failure", async () => {
  const { taskOwner } = await load();
  const agents = [{ name: "a1", id: "id-a1" }];
  assert.equal(taskOwner("a1", agents, { assignee_id: "id-x" }), "id-a1");
  assert.equal(taskOwner("ghost", agents, { assignee_id: "id-x" }), "id-x");
  assert.equal(taskOwner(undefined, agents, { assignee_id: "id-x" }), "id-x");
  assert.throws(() => taskOwner("ghost", agents, {}), /no owner/);
});

test("workflow: every live path (Main Build workflow_run or dispatch with dry_run=false) is behind PR_MAIN_SYNC_ENABLED", () => {
  const yml = readFileSync(new URL("../.github/workflows/pr-main-sync.yml", import.meta.url), "utf8");
  const jobIf = yml.match(/^ {4}if: (.*)$/m)[1];
  const dryRun = yml.match(/^ {10}DRY_RUN: (.*)$/m)[1];
  assert.match(jobIf, /PR_MAIN_SYNC_ENABLED == 'true'/);
  // Forced dry-run whenever the switch is off, regardless of the dispatch input.
  assert.match(dryRun, /PR_MAIN_SYNC_ENABLED != 'true'/);
});

test("a draft PR behind main is skipped; a ready PR is synced (CHE-4963)", async () => {
  const f = fakes({ prs: [pr(7, { draft: true }), pr(8, { draft: false })] });
  await run(f);
  assert.deepEqual(f.log.updates, [[8, "sha8"]]);
});

test("a dry run that finds a conflict still reports the task it would open (CHE-4963)", async () => {
  const f = fakes({ prs: [pr(9), pr(10)], update: { 9: "would-conflict", 10: "would-merge" } });
  await run(f);
  assert.deepEqual(f.log.created, [[9, "CHE-9"]]); // createConflictTask only prints in a dry run
});

test("mergeOutcome reads GitHub's mergeable flag and refuses an unknown one", async () => {
  const { mergeOutcome } = await load();
  assert.equal(mergeOutcome(true), "would-merge");
  assert.equal(mergeOutcome(false), "would-conflict");
  assert.throws(() => mergeOutcome(null), /not computed/);
});

// CHE-4963: the runner is a container with no `multica` CLI, and the App installation shares one API budget.
test("low API budget: the run stops cleanly before any compare call", async () => {
  const f = fakes({ prs: [pr(1), pr(2)] });
  const compares = [];
  f.gh.behindBy = async (sha) => compares.push(sha);
  f.gh.remaining = async () => 3;
  const lines = [];
  await (await load()).syncPrs({ ...f, repo: "o/r", base: "main", print: (l) => lines.push(l) });
  assert.deepEqual(compares, []);
  assert.match(lines.join("\n"), /skipped: low API budget/);
});

test("enough API budget: the run proceeds", async () => {
  const f = fakes({ prs: [pr(1)] });
  f.gh.remaining = async () => 5000;
  await run(f);
  assert.deepEqual(f.log.updates, [[1, "sha1"]]);
});

test("a rate-limit 403 mid-run ends the run without failing and without touching later PRs", async () => {
  const f = fakes({ prs: [pr(1), pr(2)] });
  f.gh.behindBy = async () => {
    throw new Error("gh api failed: HTTP 403: API rate limit exceeded for installation ID 1");
  };
  await run(f); // must not throw
  assert.deepEqual(f.log.updates, []);
});

// Review of PR #1768: no bypass. Without a usable multica CLI and token the run fails closed, dry run included.
test("fail closed: no multica token or no CLI stops the run before any PR is read", async () => {
  const { requireMultica } = await load();
  assert.throws(() => requireMultica({}, () => ({})), /MULTICA_TOKEN/);
  assert.throws(() => requireMultica({ MULTICA_TOKEN: "t" }, () => ({ error: new Error("ENOENT") })), /multica CLI/);
  assert.doesNotThrow(() => requireMultica({ MULTICA_TOKEN: "t" }, () => ({ status: 0 })));
});

test("the sync job builds the multica CLI and passes the token secret (no CLI-less fallback)", () => {
  const y = readFileSync(new URL("../.github/workflows/pr-main-sync.yml", import.meta.url), "utf8");
  assert.match(y, /go build -o "\$RUNNER_TEMP\/multica" \.\/cmd\/multica/);
  assert.match(y, /MULTICA_TOKEN: \$\{\{ secrets\.PR_MAIN_SYNC_MULTICA_TOKEN \}\}/);
});

// CHE-9846: 26 of 31 recent runs failed on two causes that are not sync defects.
test("a rate-limit 403 while listing PRs or reading the budget ends the run without failing", async () => {
  const limited = async () => {
    throw new Error("gh api --paginate repos/o/r/pulls failed: gh: API rate limit exceeded for installation ID 1 (HTTP 403)");
  };
  const lines = [];
  const list = fakes({ prs: [pr(1)] });
  list.gh.openPrs = limited;
  await (await load()).syncPrs({ ...list, repo: "o/r", base: "main", print: (l) => lines.push(l) });
  assert.deepEqual(list.log.updates, []);
  const budget = fakes({ prs: [pr(1)] });
  budget.gh.remaining = limited;
  await (await load()).syncPrs({ ...budget, repo: "o/r", base: "main", print: (l) => lines.push(l) });
  assert.deepEqual(budget.log.updates, []);
  assert.equal(lines.filter((l) => /rate limit/i.test(l)).length, 2);
});

test("a stacked PR (update-branch refused) is skipped and does not fail the run", async () => {
  const f = fakes({ prs: [pr(10), pr(11)], update: { 10: "stacked" } });
  await run(f);
  assert.deepEqual(f.log.updates, [[10, "sha10"], [11, "sha11"]]);
  assert.deepEqual(f.log.created, []);
});

test("classifyUpdateError maps GitHub's refusals to outcomes and leaves other errors to throw", async () => {
  const { classifyUpdateError } = await load();
  assert.equal(classifyUpdateError("gh: Updating a stacked PR's branch via this endpoint is not supported. (HTTP 403)"), "stacked");
  assert.equal(classifyUpdateError("merge conflict between base and head"), "conflict");
  assert.equal(classifyUpdateError("expected head sha didn't match"), "moved");
  assert.equal(classifyUpdateError("HTTP 500"), undefined);
});

test("the draft mutation is GitHub's convertPullRequestToDraft", async () => {
  const { draftMutation } = await load();
  assert.match(draftMutation, /convertPullRequestToDraft\(input: \{pullRequestId: \$id\}\)/);
});
