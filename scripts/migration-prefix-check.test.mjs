import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { spawnSync } from "node:child_process";
import test from "node:test";
import { LAST_SLOT_INDEX, prefixProblem, slotIndex, slotName } from "./migration-slots.mjs";
import { addedMigrations, checkMigrationPrefixes, collectMigrations } from "./migration-prefix-check.mjs";

const pair = (number, name) => [
  `server/migrations/${number}_${name}.up.sql`,
  `server/migrations/${number}_${name}.down.sql`,
];

test("colliding fixture fails with the other PR and exact pair renames", () => {
  const result = checkMigrationPrefixes({
    files: pair(691, "candidate"),
    main: pair(690, "main"),
    pulls: [{ number: 424, files: pair(691, "reserved") }],
  });
  assert.deepEqual(result.collisions, ["691_candidate collides with PR #424 (691_reserved)"]);
  assert.equal(result.nextFree, 692);
  assert.deepEqual(result.commands, [
    "git mv -- 'server/migrations/691_candidate.up.sql' 'server/migrations/692_candidate.up.sql'",
    "git mv -- 'server/migrations/691_candidate.down.sql' 'server/migrations/692_candidate.down.sql'",
  ]);
});

test("renumbered fixture passes", () => {
  assert.deepEqual(checkMigrationPrefixes({
    files: pair(692, "candidate"),
    main: pair(690, "main"),
    pulls: [{ number: 424, files: pair(691, "reserved") }],
  }).collisions, []);
});

for (const owner of ["main", "another open PR"]) {
  test(`same-path candidate and ${owner} reservation pass without rename suggestions`, () => {
    const files = pair(631, "wakeup_scoped_event");
    const result = checkMigrationPrefixes({
      files,
      main: owner === "main" ? files : [],
      pulls: owner === "another open PR" ? [{ number: 424, files }] : [],
    });
    assert.deepEqual(result.collisions, []);
    assert.deepEqual(result.commands, []);
  });
}

test("main collisions and multiple candidate collisions get distinct safe slots", () => {
  const result = checkMigrationPrefixes({
    files: [...pair("0691", "first"), ...pair(691, "second"), ...pair(700, "free")],
    main: pair(691, "taken"),
    pulls: [{ number: 1, files: pair(710, "reserved") }],
  });
  assert.match(result.collisions.join("\n"), /origin\/main \(691_taken\)/);
  assert.match(result.collisions.join("\n"), /this PR/);
  assert.equal(result.nextFree, 711);
  assert.match(result.commands[0], /0711_first.up.sql/);
  assert.match(result.commands[2], /712_second.up.sql/);
  assert.equal(result.commands.length, 4);
});

test("up/down pairs do not collide and historic main collisions are ignored", () => {
  assert.equal(checkMigrationPrefixes({
    files: pair(692, "candidate"), main: [...pair(500, "one"), ...pair(500, "two")], pulls: [],
  }).collisions.length, 0);
});

test("suggestions shell-quote filenames instead of executing PR input", () => {
  const result = checkMigrationPrefixes({ files: pair(691, "it's $(touch injected)"), main: pair(691, "taken"), pulls: [] });
  const command = result.commands[0].replace("git mv --", "printf '%s\\n'");
  const output = spawnSync("bash", ["-c", command], { encoding: "utf8" });
  assert.equal(output.status, 0);
  assert.equal(output.stdout, `${pair(691, "it's $(touch injected)")[0]}\n${pair(692, "it's $(touch injected)")[0]}\n`);
});

test("only added, copied and renamed migration paths reserve prefixes", () => {
  const filename = pair(691, "candidate")[0];
  assert.deepEqual(addedMigrations([
    ...["added", "copied", "renamed"].map((status) => ({ status, filename })),
    { status: "modified", filename }, { status: "removed", filename },
    { status: "added", filename: "server/migrations/README.md" },
  ]), [filename, filename, filename]);
});

const fileEntry = (number, name = "candidate") => ({ status: "added", filename: pair(number, name)[0] });
const options = { repository: "cheese-work/multica", number: 10 };
function mockAPI(routes, calls = []) {
  return async (url, init) => {
    const endpoint = url.split("/repos/cheese-work/multica/")[1];
    calls.push(endpoint);
    assert.ok(init.signal);
    assert.ok(Object.hasOwn(routes, endpoint), `Unexpected request: ${endpoint}`);
    return { ok: true, json: async () => routes[endpoint] };
  };
}

test("non-migration PRs avoid main and open-PR scans", async () => {
  const calls = [];
  const input = await collectMigrations({ ...options, fetcher: mockAPI({ "pulls/10/files?per_page=100&page=1": [] }, calls) });
  assert.deepEqual(input, { files: [], main: [], pulls: [] });
  assert.equal(calls.length, 1);
});

test("all open PR pages are scanned, including drafts and other base branches", async () => {
  const filler = Array.from({ length: 100 }, () => ({ status: "modified", filename: "README.md" }));
  const pulls = Array.from({ length: 100 }, (_, index) => ({ number: index + 10, head: { sha: `h${index + 10}` } }));
  const routes = {
    "pulls/10/files?per_page=100&page=1": filler,
    "git/trees/h10?recursive=1": { truncated: false, tree: [...pair(690, "main"), ...pair(691, "candidate")].map((path) => ({ type: "blob", path })) },
    "git/trees/main?recursive=1": { truncated: false, tree: [{ type: "blob", path: pair(690, "main")[0] }] },
    "pulls?state=open&per_page=100&page=1": pulls,
    "pulls?state=open&per_page=100&page=2": [{ number: 424, draft: true, base: { ref: "stack" }, head: { sha: "h424" } }],
    ...Object.fromEntries(pulls.slice(1).map((pull) => [`pulls/${pull.number}/files?per_page=100&page=1`, []])),
    "pulls/424/files?per_page=100&page=1": filler,
    "git/trees/h424?recursive=1": { truncated: false, tree: [{ type: "blob", path: pair(691, "reserved")[0] }] },
  };
  const result = checkMigrationPrefixes(await collectMigrations({ ...options, fetcher: mockAPI(routes) }));
  assert.match(result.collisions.join("\n"), /PR #424/);
  assert.equal(result.nextFree, 692);
});

test("API failures, truncated trees, changed heads and file caps fail closed", async () => {
  await assert.rejects(collectMigrations({ ...options, fetcher: async () => ({ ok: false, status: 403 }) }), /HTTP 403/);
  const routes = {
    "pulls/10/files?per_page=100&page=1": [fileEntry(691)],
    "git/trees/main?recursive=1": { truncated: true, tree: [] },
    "pulls?state=open&per_page=100&page=1": [{ number: 10, head: { sha: "new" } }],
  };
  await assert.rejects(collectMigrations({ ...options, fetcher: mockAPI(routes) }), /Incomplete origin\/main/);
  routes["git/trees/main?recursive=1"].truncated = false;
  await assert.rejects(collectMigrations({ ...options, expectedHead: "old", fetcher: mockAPI(routes) }), /head changed/);
});

// CHE-10381: another open PR over the 3000-file list cap (draft sync slices) must not fail the check.
// Its migrations come from its head git tree, new versus the main tree. Exact: no skip, no allowlist.
function cappedRoutes({ headTree, headTruncated = false, headSha = "capsha" }) {
  const filler = Array.from({ length: 100 }, () => ({ status: "modified", filename: "README.md" }));
  const routes = {
    "pulls/10/files?per_page=100&page=1": [fileEntry(691)],
    "git/trees/main?recursive=1": { truncated: false, tree: pair(690, "main").map((path) => ({ type: "blob", path })) },
    "pulls?state=open&per_page=100&page=1": [{ number: 424, draft: true, head: { sha: headSha } }],
    [`git/trees/${headSha}?recursive=1`]: { truncated: headTruncated, tree: headTree.map((path) => ({ type: "blob", path })) },
  };
  // CHE-10381 round 1: a full first page is enough to switch to the head tree. Page 2 is not a route, so
  // paging on (30 sequential requests per big PR, 38 s live) fails with "Unexpected request".
  routes["pulls/424/files?per_page=100&page=1"] = filler;
  return routes;
}

test("a capped open PR reads migrations from its head tree and a collision still fails", async () => {
  const calls = [];
  const routes = cappedRoutes({ headTree: [...pair(690, "main"), ...pair(691, "reserved"), "README.md"] });
  const input = await collectMigrations({ ...options, fetcher: mockAPI(routes, calls) });
  assert.deepEqual(input.pulls, [{ number: 424, files: pair(691, "reserved") }]);
  assert.ok(calls.includes("git/trees/capsha?recursive=1"));
  const result = checkMigrationPrefixes(input);
  assert.deepEqual(result.collisions, ["691_candidate collides with PR #424 (691_reserved)"]);
});

test("a capped open PR without a colliding migration passes", async () => {
  const routes = cappedRoutes({ headTree: [...pair(690, "main"), ...pair(692, "reserved")] });
  const result = checkMigrationPrefixes(await collectMigrations({ ...options, fetcher: mockAPI(routes) }));
  assert.deepEqual(result.collisions, []);
  assert.equal(result.nextFree, 693);
});

test("a capped open PR fails closed on a truncated or missing head tree", async () => {
  const truncated = cappedRoutes({ headTree: pair(691, "reserved"), headTruncated: true });
  await assert.rejects(collectMigrations({ ...options, fetcher: mockAPI(truncated) }), /Incomplete head tree of PR #424/);
  const noHead = cappedRoutes({ headTree: [] });
  noHead["pulls?state=open&per_page=100&page=1"] = [{ number: 424, draft: true }];
  await assert.rejects(collectMigrations({ ...options, fetcher: mockAPI(noHead) }), /no head commit/);
});

// CHE-10449: the PR under check over the 3000-file list cap (the upstream sync PR) reads its own migrations
// from its head git tree, new versus the main tree, the same way as another capped open PR.
function selfCappedRoutes({ headTree, headTruncated = false, openPulls }) {
  const filler = Array.from({ length: 100 }, () => ({ status: "modified", filename: "README.md" }));
  const routes = {
    "git/trees/main?recursive=1": { truncated: false, tree: pair(690, "main").map((path) => ({ type: "blob", path })) },
    "pulls?state=open&per_page=100&page=1": openPulls ?? [{ number: 10, head: { sha: "selfsha" } }],
    "git/trees/selfsha?recursive=1": { truncated: headTruncated, tree: headTree.map((path) => ({ type: "blob", path })) },
  };
  routes["pulls/10/files?per_page=100&page=1"] = filler; // page 2 is not a route: paging on fails.
  return routes;
}

test("the PR under check over the 3000-file cap reads migrations from its head tree", async () => {
  const calls = [];
  const routes = selfCappedRoutes({ headTree: [...pair(690, "main"), ...pair(691, "candidate"), "README.md"] });
  const input = await collectMigrations({ ...options, expectedHead: "selfsha", fetcher: mockAPI(routes, calls) });
  assert.deepEqual(input.files, pair(691, "candidate"));
  assert.ok(calls.includes("git/trees/selfsha?recursive=1"));
  assert.deepEqual(checkMigrationPrefixes(input).collisions, []);
});

test("the capped PR under check still collides with main and fails closed on a bad head tree", async () => {
  const colliding = selfCappedRoutes({ headTree: pair(690, "candidate") });
  const input = await collectMigrations({ ...options, fetcher: mockAPI(colliding) });
  assert.deepEqual(checkMigrationPrefixes(input).collisions, ["690_candidate collides with origin/main (690_main)"]);
  const truncated = selfCappedRoutes({ headTree: pair(691, "candidate"), headTruncated: true });
  await assert.rejects(collectMigrations({ ...options, fetcher: mockAPI(truncated) }), /Incomplete head tree of PR #10/);
  const noHead = selfCappedRoutes({ headTree: [], openPulls: [{ number: 10 }] });
  await assert.rejects(collectMigrations({ ...options, fetcher: mockAPI(noHead) }), /no head commit/);
  const gone = selfCappedRoutes({ headTree: [], openPulls: [] });
  await assert.rejects(collectMigrations({ ...options, fetcher: mockAPI(gone) }), /no head commit/);
});

test("one deadline bounds the entire API scan", async () => {
  await assert.rejects(collectMigrations({ ...options, signal: AbortSignal.timeout(5), fetcher: async (_url, { signal }) => {
    await new Promise((resolve, reject) => {
      const timer = setTimeout(resolve, 100);
      signal.addEventListener("abort", () => { clearTimeout(timer); reject(signal.reason); }, { once: true });
    });
  } }), /timeout/);
});

const workflow = readFileSync(new URL("../.github/workflows/ci.yml", import.meta.url), "utf8");
const job = (name) => workflow.match(new RegExp(`^  ${name}:\\n[\\s\\S]*?(?=^  [\\w-]+:|$(?![\\s\\S]))`, "m"))?.[0] ?? "";

test("PR-only scanner runs in parallel and required backend-tests fails closed", () => {
  assert.match(job("migration-prefix-check"), /^    if: github.event_name == 'pull_request'$/m);
  assert.doesNotMatch(job("migration-prefix-check"), /^    needs:/m);
  assert.match(job("migration-prefix-check"), /persist-credentials: false/);
  assert.match(job("migration-prefix-check"), /pull-requests: read/);
  assert.match(job("migration-prefix-check"), /timeout 25s node scripts\/migration-prefix-check.mjs/);
  // CHE-4268: the scanner result is checked by the shard jobs, before their expensive steps; the
  // required aggregate also waits on the scanner and fails when any shard fails.
  assert.match(job("backend-test-shards"), /^    needs: \[changes, migration-prefix-check\]$/m);
  assert.match(job("backend-tests"), /^    needs: \[changes, migration-prefix-check, migration-checks, backend-test-shards\]$/m);
  for (const name of ["backend-test-shards", "backend-tests"]) {
    assert.match(job(name), /^    if: \$\{\{ !cancelled\(\) && needs\.changes\.outputs\.push_backend == 'true' \}\}$/m);
  }
  const guard = job("backend-test-shards").match(/      - name: Require migration prefix result[\s\S]*?        run: \|\n((?:          .*\n)+)/)?.[1];
  assert.ok(guard, "required check must validate the scanner result before expensive steps");
  const command = guard.replace(/^          /gm, "");
  for (const expected of ["success", "skipped"]) {
    for (const actual of ["success", "failure", "cancelled", "skipped", ""]) {
      const result = spawnSync("bash", ["-c", command], { env: { ...process.env, EXPECTED_RESULT: expected, MIGRATION_RESULT: actual } });
      assert.equal(result.status === 0, actual === expected, `${expected}/${actual}`);
    }
  }
});

// CHE-12621: the 99zzzz slot family. The old pattern read only all-digit prefixes, so these files were
// invisible and the numeric "next free" suggestion (max + 1) sorted before every slot.
const slot = (name) => `server/migrations/${name}.up.sql`;

test("a candidate on 99zzzz83 collides with a 99zzzz83 on main and moves to the next slot", () => {
  const result = checkMigrationPrefixes({
    files: [slot("99zzzz83_candidate")], main: [slot("99zzzz82_a"), slot("99zzzz83_taken")], pulls: [],
  });
  assert.deepEqual(result.collisions, ["99zzzz83_candidate collides with origin/main (99zzzz83_taken)"]);
  assert.equal(result.nextFree, "99zzzz84");
  assert.deepEqual(result.commands, ["git mv -- 'server/migrations/99zzzz83_candidate.up.sql' 'server/migrations/99zzzz84_candidate.up.sql'"]);
});

test("slot 99zzzz99 is a valid last slot of the two-digit range and the next free slot is 99zzzza0", () => {
  const result = checkMigrationPrefixes({ files: [slot("99zzzz98_candidate")], main: [slot("99zzzz97_a")], pulls: [] });
  assert.deepEqual(result.collisions, []);
  assert.equal(result.nextFree, "99zzzz99");
  const full = checkMigrationPrefixes({ files: [slot("99zzzz99_candidate")], main: [slot("99zzzz98_a")], pulls: [] });
  assert.deepEqual(full.collisions, []);
  assert.equal(full.nextFree, "99zzzza0");
  assert.deepEqual(full.errors, []);
});

test("the first slot after the range, 99zzzza0, is accepted and a collision on 99zzzz99 renames into it", () => {
  assert.deepEqual(checkMigrationPrefixes({ files: [slot("99zzzza0_candidate")], main: [slot("99zzzz99_a")], pulls: [] }).collisions, []);
  const result = checkMigrationPrefixes({ files: [slot("99zzzz99_candidate")], main: [slot("99zzzz99_taken")], pulls: [] });
  assert.equal(result.collisions.length, 1);
  assert.deepEqual(result.commands, ["git mv -- 'server/migrations/99zzzz99_candidate.up.sql' 'server/migrations/99zzzza0_candidate.up.sql'"]);
});

test("a malformed slot key in the candidate is an error, not a silent pass", () => {
  for (const bad of ["99zzzz9_short", "99zzzzA1_upper", "99zzzz100_long", "99zzzzaa_letters"]) {
    const result = checkMigrationPrefixes({ files: [slot(bad)], main: [slot("99zzzz82_a")], pulls: [] });
    assert.equal(result.errors.length, 1, bad);
    assert.match(result.errors[0], new RegExp(`${bad}.*99zzzz`), bad);
  }
});

test("a low number of free slots warns and still passes", () => {
  const result = checkMigrationPrefixes({ files: [slot("99zzzzy0_candidate")], main: [slot("99zzzzx9_a")], pulls: [] });
  assert.deepEqual(result.collisions, []);
  assert.deepEqual(result.errors, []);
  assert.equal(result.warnings.length, 1);
  assert.match(result.warnings[0], /19 slots? left|19 free/);
  assert.equal(checkMigrationPrefixes({ files: [slot("99zzzz83_c")], main: [slot("99zzzz82_a")], pulls: [] }).warnings.length, 0);
});

test("when the range is used up a colliding candidate fails with a clear message and no rename command", () => {
  const result = checkMigrationPrefixes({ files: [slot("99zzzzz9_candidate")], main: [slot("99zzzzz9_taken")], pulls: [] });
  assert.equal(result.nextFree, null);
  assert.deepEqual(result.commands, []);
  assert.match(result.errors.join("\n"), /99zzzzz9.*exhausted|no free .*slot/i);
});

test("taking the last slot with no collision passes with a warning that none is left", () => {
  const result = checkMigrationPrefixes({ files: [slot("99zzzzz9_candidate")], main: [slot("99zzzzz8_a")], pulls: [] });
  assert.deepEqual(result.collisions, []);
  assert.deepEqual(result.errors, []);
  assert.match(result.warnings.join("\n"), /no free|0 slots?/i);
});

test("another open PR on a slot is a reservation", () => {
  const result = checkMigrationPrefixes({
    files: [slot("99zzzz83_candidate")], main: [slot("99zzzz82_a")], pulls: [{ number: 7, files: [slot("99zzzz83_other")] }],
  });
  assert.match(result.collisions[0], /PR #7 \(99zzzz83_other\)/);
  assert.equal(result.nextFree, "99zzzz84");
});

test("a numeric-only tree keeps the numeric suggestion", () => {
  assert.equal(checkMigrationPrefixes({ files: pair(692, "c"), main: pair(690, "m"), pulls: [] }).nextFree, 693);
});

// Shared slot rules (migration-slots.mjs); run by the same CI step as this file.
test("slot indexes follow byte order across the two ranges", () => {
  const names = Array.from({ length: LAST_SLOT_INDEX + 1 }, (_, i) => slotName(i));
  assert.equal(names[0], "99zzzz00");
  assert.equal(names[99], "99zzzz99");
  assert.equal(names[100], "99zzzza0");
  assert.equal(names[LAST_SLOT_INDEX], "99zzzzz9");
  assert.deepEqual(names, [...names].sort());
  names.forEach((name, i) => assert.equal(slotIndex(name), i));
  assert.equal(slotName(LAST_SLOT_INDEX + 1), null);
});

test("malformed prefixes are named", () => {
  for (const bad of ["99zzzz9", "99zzzz100", "99zzzzA1", "99zzzzaa", "99zzzz-1", "99ZZZZ82", "x1", ""]) {
    assert.match(prefixProblem(bad) ?? "", /prefix/, bad);
  }
  for (const ok of ["001", "9999979", "999j", "99zzza1", "99zzzz82", "99zzzz99", "99zzzza0", "99zzzzz9"]) {
    assert.equal(prefixProblem(ok), null, ok);
  }
});
