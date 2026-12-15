import { readFileSync } from "node:fs";
import { pathToFileURL } from "node:url";
import { LAST_SLOT_INDEX, LOW_SLOT_THRESHOLD, prefixProblem, slotIndex, slotName } from "./migration-slots.mjs";

// The prefix is everything before the first `_`: digits, then lowercase letters and digits (`99zzzz82`).
// The old pattern read digits only, so no 99zzzz slot file was ever seen (CHE-12621).
const MIGRATION = /^server\/migrations\/([0-9][^_/]*)_(.+)\.(up|down)\.sql$/;

function migrations(files) {
  return files.flatMap((path) => {
    const match = path.match(MIGRATION);
    if (!match) return [];
    const prefix = match[1];
    // All-digit prefixes compare as numbers (`0691` is `691`); a letter prefix compares as written.
    const key = /^\d+$/.test(prefix) ? String(Number(prefix)) : prefix;
    return [{ path, prefix, key, number: Number(prefix), slot: slotIndex(prefix), stem: `${prefix}_${match[2]}` }];
  });
}

export function checkMigrationPrefixes({ files, main, pulls }) {
  const candidate = migrations(files);
  const reservations = [
    ...migrations(main).map((file) => ({ ...file, owner: "origin/main" })),
    ...pulls.flatMap((pull) => migrations(pull.files).map((file) => ({ ...file, owner: `PR #${pull.number}` }))),
  ];
  const collisions = [];
  const commands = [];
  const errors = [];
  const warnings = [];
  for (const prefix of new Set(candidate.map((file) => file.prefix))) {
    const problem = prefixProblem(prefix);
    if (problem) errors.push(`${candidate.find((file) => file.prefix === prefix).stem}: ${problem}`);
  }
  // Once a 99zzzz slot exists, a numeric max + 1 sorts before it and is never a valid suggestion: hand out slots.
  const taken = [...candidate, ...reservations].map((file) => file.slot).filter((slot) => slot !== null);
  const slotMode = taken.length > 0;
  let nextFree = slotMode
    ? Math.max(...taken) + 1
    : Math.max(0, ...candidate.map((file) => file.number), ...reservations.map((file) => file.number)) + 1;
  const free = (value) => (slotMode ? slotName(value) : value);
  const firstFree = free(nextFree);
  if (slotMode) {
    const left = LAST_SLOT_INDEX - Math.max(...taken);
    if (left <= LOW_SLOT_THRESHOLD) {
      warnings.push(left === 0
        ? `no free 99zzzz slot is left after ${slotName(LAST_SLOT_INDEX)}; the next migration needs a new prefix scheme`
        : `only ${left} free 99zzzz slots are left, the last is ${slotName(LAST_SLOT_INDEX)}; plan the next prefix scheme`);
    }
  }
  const quote = (value) => `'${value.replaceAll("'", "'\\''")}'`;
  for (const stem of new Set(candidate.map((file) => file.stem))) {
    const group = candidate.filter((file) => file.stem === stem);
    const conflicts = [
      ...reservations.filter((file) => file.key === group[0].key && file.stem !== stem),
      ...candidate.filter((file) => file.key === group[0].key && file.stem !== stem)
        .map((file) => ({ ...file, owner: "this PR" })),
    ];
    if (conflicts.length === 0) continue;
    for (const conflict of new Set(conflicts.map((file) => `${file.owner} (${file.stem})`))) {
      collisions.push(`${stem} collides with ${conflict}`);
    }
    const replacement = free(nextFree++);
    if (replacement === null) {
      errors.push(`${stem}: the 99zzzz slots are exhausted (${slotName(LAST_SLOT_INDEX)} is the last); no free slot to move to, so a new prefix scheme is needed`);
      continue;
    }
    for (const file of group) {
      const destination = file.path.replace(/\/[^_/]+_/, `/${String(replacement).padStart(slotMode ? 0 : group[0].prefix.length, "0")}_`);
      commands.push(`git mv -- ${quote(file.path)} ${quote(destination)}`);
    }
  }
  return { collisions, commands, errors, warnings, nextFree: firstFree };
}

export function addedMigrations(files) {
  return files.filter((file) => ["added", "copied", "renamed"].includes(file.status) && MIGRATION.test(file.filename))
    .map((file) => file.filename);
}

export async function collectMigrations({ repository, number, token, expectedHead, fetcher = fetch, signal = AbortSignal.timeout(25_000) }) {
  if (!/^[\w.-]+\/[\w.-]+$/.test(repository) || !Number.isSafeInteger(number) || number < 1) {
    throw new Error("Expected an owner/repository and a positive PR number");
  }
  async function request(endpoint) {
    const response = await fetcher(`https://api.github.com/repos/${repository}/${endpoint}`, {
      headers: { Accept: "application/vnd.github+json", ...(token ? { Authorization: `Bearer ${token}` } : {}) },
      signal,
    });
    if (!response.ok) throw new Error(`GitHub ${endpoint}: HTTP ${response.status}`);
    return response.json();
  }
  async function pages(endpoint) {
    const entries = [];
    for (let page = 1; ; page++) {
      const batch = await request(`${endpoint}${endpoint.includes("?") ? "&" : "?"}per_page=100&page=${page}`);
      if (!Array.isArray(batch)) throw new Error(`Invalid GitHub list: ${endpoint}`);
      entries.push(...batch);
      if (batch.length < 100) return entries;
    }
  }
  // A full first page means 100 or more changed files. GitHub caps the files list at 3000 and paging to the cap
  // is too slow for the CI deadline (CHE-10449), so a PR with a full first page is read from its head tree.
  const first = await request(`pulls/${number}/files?per_page=100&page=1`);
  if (!Array.isArray(first)) throw new Error(`Invalid GitHub list: pulls/${number}/files`);
  const large = first.length >= 100;
  let files = addedMigrations(first);
  if (!large && files.length === 0) return { files, main: [], pulls: [] };
  const [tree, openPulls] = await Promise.all([
    request("git/trees/main?recursive=1"),
    pages("pulls?state=open"),
  ]);
  if (tree.truncated !== false || !Array.isArray(tree.tree)) throw new Error("Incomplete origin/main tree; cannot verify all migrations");
  if (expectedHead && openPulls.find((pull) => pull.number === number)?.head?.sha !== expectedHead) {
    throw new Error("PR head changed or closed; rerun the check on the current head");
  }
  const mainPaths = new Set(tree.tree.filter((entry) => entry.type === "blob").map((entry) => entry.path));
  // CHE-10381: GitHub caps the PR files list at 3000. For another open PR with a large file list, read
  // its migrations from its head git tree, new versus the main tree. Never skip the PR.
  async function headTreeMigrations(pull) {
    if (!pull.head?.sha) throw new Error(`PR #${pull.number} has no head commit; cannot verify all migrations`);
    const head = await request(`git/trees/${pull.head.sha}?recursive=1`);
    if (head.truncated !== false || !Array.isArray(head.tree)) throw new Error(`Incomplete head tree of PR #${pull.number}; cannot verify all migrations`);
    return head.tree.filter((entry) => entry.type === "blob" && !mainPaths.has(entry.path)).map((entry) => entry.path)
      .filter((path) => MIGRATION.test(path));
  }
  if (large) files = await headTreeMigrations(openPulls.find((pull) => pull.number === number) ?? { number });
  const pending = openPulls.filter((pull) => pull.number !== number);
  const pulls = [];
  await Promise.all(Array.from({ length: Math.min(8, pending.length) }, async () => {
    for (let pull = pending.shift(); pull; pull = pending.shift()) {
      // A full first page means 100 or more changed files. Paging on costs up to 30 sequential requests per
      // PR (38 s live, over the 25 s CI deadline), so read the head tree instead: one request, exact.
      const first = await request(`pulls/${pull.number}/files?per_page=100&page=1`);
      if (!Array.isArray(first)) throw new Error(`Invalid GitHub list: pulls/${pull.number}/files`);
      const added = first.length < 100 ? addedMigrations(first) : await headTreeMigrations(pull);
      pulls.push({ number: pull.number, files: added });
    }
  }));
  pulls.sort((left, right) => left.number - right.number);
  return { files, main: [...mainPaths], pulls };
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  try {
    const event = JSON.parse(readFileSync(process.env.GITHUB_EVENT_PATH, "utf8"));
    const input = await collectMigrations({
      repository: process.env.GITHUB_REPOSITORY,
      number: event.pull_request.number,
      expectedHead: event.pull_request.head.sha,
      token: process.env.GH_TOKEN,
    });
    const result = checkMigrationPrefixes(input);
    for (const warning of result.warnings) console.warn(`::warning::${warning}`);
    if (result.collisions.length || result.errors.length) {
      const free = result.nextFree === null ? "none left" : result.nextFree;
      console.error(`Migration prefix check failed:\n${[...result.errors, ...result.collisions].join("\n")}\nNext free number: ${free}${result.commands.length ? `\nRun:\n${result.commands.join("\n")}` : ""}`);
      process.exitCode = 1;
    } else {
      console.log(`Migration prefixes are free (${input.files.length} new files checked).`);
    }
  } catch (error) {
    console.error(`Migration prefix check failed: ${error.message}`);
    process.exitCode = 1;
  }
}
