import { spawnSync } from "node:child_process";
import { readFileSync } from "node:fs";
import { fileURLToPath, pathToFileURL } from "node:url";

// CHE-12713 (fork-diet L-B): prints how many lines this fork adds on top of upstream, so growth is
// visible in CI before it is enforced. It reads git numstat between the upstream base and a tree
// (default HEAD); it never checks out or runs the code under test.
//
// Two numbers, both over text files:
//   addedFileLines  lines in files that do not exist in the base (the fork-diet plan's metric)
//   netLines        lines added minus lines removed over every changed file
//
// Warn mode (default): over the budget prints a `::warning::` line and still exits 0. `--enforce`
// turns the same check into exit 1: the ratchet, ready to switch on once the diet has landed.
// Exit 2 means the check could not run; an unresolvable base is a notice and exit 0 in warn mode,
// because a shallow CI checkout has no upstream history.

const DEFAULT_BUDGET = fileURLToPath(new URL("./fork-loc-delta/budget.json", import.meta.url));

const git = (cwd, args) => {
  const result = spawnSync("git", args, { cwd, encoding: "utf8", maxBuffer: 256 * 1024 * 1024 });
  if (result.error) throw result.error;
  return result;
};

export function loadBudget(path) {
  const budget = JSON.parse(readFileSync(path, "utf8"));
  const valid = budget && typeof budget.base === "string" && Number.isInteger(budget.maxAddedFileLines) && budget.maxAddedFileLines >= 0
    && (budget.baseFallback === undefined || typeof budget.baseFallback === "string");
  if (!valid) throw new Error(`${path}: expected {base, baseFallback?, maxAddedFileLines}`);
  return budget;
}

// The first candidate that resolves to a commit, or null.
export function resolveBase(cwd, candidates) {
  for (const candidate of candidates.filter(Boolean)) {
    if (candidate.startsWith("-")) throw new Error(`Invalid base ${candidate}`);
    const result = git(cwd, ["rev-parse", "--verify", "--quiet", `${candidate}^{commit}`]);
    if (result.status === 0) return { ref: candidate, sha: result.stdout.trim() };
  }
  return null;
}

// Parses `git diff --numstat` lines: "<added>\t<removed>\t<path>"; binary files show "-" and are skipped.
export function sumNumstat(numstat) {
  let added = 0;
  let removed = 0;
  let files = 0;
  for (const line of numstat.split("\n")) {
    const [a, r] = line.split("\t");
    if (!line || a === "-" || r === "-") continue;
    added += Number(a);
    removed += Number(r);
    files += 1;
  }
  return { added, removed, files };
}

export function measure({ cwd = process.cwd(), base, tree = "HEAD" }) {
  const numstat = (extra) => {
    const result = git(cwd, ["diff", "--numstat", "--no-renames", ...extra, base, tree, "--"]);
    if (result.status !== 0) throw new Error(`git diff failed: ${result.stderr.trim()}`);
    return sumNumstat(result.stdout);
  };
  const addedFiles = numstat(["--diff-filter=A"]);
  const all = numstat([]);
  return { addedFiles: addedFiles.files, addedFileLines: addedFiles.added, changedFiles: all.files, netLines: all.added - all.removed };
}

function parseArgs(argv) {
  const options = { tree: "HEAD", budget: DEFAULT_BUDGET, base: undefined, enforce: false, json: false };
  for (let i = 0; i < argv.length; i += 1) {
    const flag = argv[i];
    if (flag === "--enforce") options.enforce = true;
    else if (flag === "--json") options.json = true;
    else if (["--tree", "--budget", "--base"].includes(flag) && argv[i + 1] !== undefined) options[flag.slice(2)] = argv[++i];
    else throw new Error(`Unknown argument ${flag}`);
  }
  return options;
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  try {
    const options = parseArgs(process.argv.slice(2));
    const budget = loadBudget(options.budget);
    const base = resolveBase(process.cwd(), [options.base, budget.base, budget.baseFallback]);
    if (!base) {
      console.log(`::notice::Fork LOC delta skipped: cannot resolve the upstream base (${[options.base, budget.base, budget.baseFallback].filter(Boolean).join(", ")}); fetch full history to measure.`);
      process.exitCode = options.enforce ? 2 : 0;
    } else {
      const result = { base: base.ref, baseSha: base.sha, ...measure({ base: base.sha, tree: options.tree }), maxAddedFileLines: budget.maxAddedFileLines };
      const over = result.addedFileLines - budget.maxAddedFileLines;
      if (options.json) {
        console.log(JSON.stringify({ ...result, overBudget: Math.max(over, 0) }, null, 2));
      } else {
        console.log(`Fork LOC vs upstream ${base.ref} (${base.sha.slice(0, 10)}):`);
        console.log(`  lines in fork-added files: ${result.addedFileLines} (${result.addedFiles} files; budget ${budget.maxAddedFileLines})`);
        console.log(`  net lines, all changes:    ${result.netLines} (${result.changedFiles} files)`);
      }
      if (over > 0) {
        const message = `Fork-added LOC is ${over} over the budget (${result.addedFileLines} > ${budget.maxAddedFileLines}). Extend an existing table-driven suite or shared helper instead of adding a new per-ticket file.`;
        console.log(options.enforce ? message : `::warning::${message}`);
        process.exitCode = options.enforce ? 1 : 0;
      }
    }
  } catch (error) {
    console.error(`Fork LOC delta could not run: ${error.message}`);
    process.exitCode = 2;
  }
}
