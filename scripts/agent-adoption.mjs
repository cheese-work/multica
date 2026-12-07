#!/usr/bin/env node
// Agent-facing PR field and the daily adoption issue (CHE-5717, replaces CHE-2794's per-deploy job).
//   PR check (pr-guards.yml): node scripts/agent-adoption.mjs check --event "$GITHUB_EVENT_PATH" --files <list> [--body <file>]
//     <list> is the PR's changed files, one per line, read through the API (the job never checks out the PR). Fails a PR that touches CLI commands, the agent brief or the daemon without `Agent-facing:`
//     (and an `Adoption item:` and an `Adoption mode:` when the answer is yes, CHE-7712 S1). `--body` is the live PR body read through the API;
//     it replaces the body saved in the event, so a re-run after a body edit judges the edit.
//   Daily (autopilot, on X99; needs `gh`, `multica`, tailnet access to C00; no checkout needed):
//     node scripts/agent-adoption.mjs daily --repo <owner/repo> --project <id> --assignee-id <id> --initial-sha <sha> [--dry-run]
//     Reads the revision C00 runs (C00_API_URL /api/config, the same readback as deploy/cd/check-deploy-freshness.py),
//     requires C00 /readyz to answer 200 for that same revision and the revision to descend from the checkpoint,
//     collects the merged PRs between the checkpoint and that revision, and opens ONE issue listing the
//     `Agent-facing: yes` ones. No such PR: opens nothing.
//     Checkpoint = the SHA marker in the newest "Agent adoption: C00 deploy" issue, read by paging `multica issue list --project <id>`
//     newest first until it is found (never a relevance search). It only moves when an issue opens. No such issue yet:
//     `--initial-sha` is the explicit first boundary. Any unreadable, truncated or inconsistent input exits non-zero
//     and opens nothing; the next run retries from the same checkpoint. PRs named in the previous issue are skipped.
//     When a yes PR changes CLI source (a usage string or a subcommand counts, a new flag is not needed), the issue also carries a
//     per-host CLI build check against that PR's merge commit (CHE-9942 W4) and 0.5 h more estimate.
//     The issue body is the per-deploy adoption issue (CHE-9922 W5, CHE-10123): for each agent-facing PR its signal, base, target, owner and
//     one result-line slot in the adoption-reconcile format (the adoption-reconcile format doc in the private store), plus evidence rules A1 to A4
//     and the 7-day window. A PR states `Adoption signal:`, `Adoption base:` and `Adoption target:` in its description (`Adoption old-path:` is optional).
//   Applies no instruction; that stays in `multica-cheese-work-instruction-change`.
import { execFileSync } from "node:child_process";
import { mkdtempSync, readFileSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { pathToFileURL } from "node:url";
import { liveLines } from "./fork-changelog.mjs";

const FIELD = /^Agent-facing:\s*(.*)$/i;
const ITEM = /^Adoption item:\s*(.*)$/i;
const MODE = /^Adoption mode:\s*(.*)$/i;
const PROOF = /^Adoption proof:\s*(.*)$/i;
const SIGNAL = /^Adoption signal:\s*(.*)$/i;
const BASE = /^Adoption base:\s*(.*)$/i;
const TARGET = /^Adoption target:\s*(.*)$/i;
const OLD_PATH = /^Adoption old-path:\s*(.*)$/i;
const HOSTS = ["X99", "MBP", "C00"];
const MARKER = /<!-- agent-adoption-daily: sha:([0-9a-f]{40}) -->/;
const MODE_MARKER = /<!-- agent-adoption-mode: instruction=(\d+) missing=(\d+) total=(\d+) -->/;
const DEFAULT_C00_API_URL = "https://congvc-c00.taila6fa8a.ts.net:19444";
// CLI commands, the daemon (which renders the agent brief) and server-side brief builders; tests excluded.
const AGENT_SURFACE = [
  /^server\/cmd\/multica\/(?!.*_test\.go$)/,
  /^server\/internal\/daemon\/(?!.*_test\.go$)/,
  /^server\/internal\/handler\/[^/]*brief[^/]*\.go$/,
  /^server\/internal\/handler\/agent\.go$/,
  /^server\/internal\/issueworkflow\/(?!.*_test\.go$)/,
];
const FLAG = /(\w+)\.(?:Persistent)?Flags\(\)\.([A-Z]\w*)\((.*)\)/;
const FLAG_KINDS = new Set(["String", "Bool", "Int", "StringSlice", "StringArray"]);
const FLAG_IGNORED = /^(?:Get\w*|Changed|Lookup|Set|Mark\w*|Visit\w*|Parse|Args|FlagUsages|ShorthandLookup)$/;
const OTHER_PFLAG_KINDS = new Set(["IP", "IPNet", "IPMask"]);
const flagRegistration = (method) => {
  if (FLAG_IGNORED.test(method)) return null;
  const variant = OTHER_PFLAG_KINDS.has(method) ? "" : ["VarP", "Var", "P"].find((suffix) => method.endsWith(suffix)) ?? "";
  const kind = variant ? method.slice(0, -variant.length) : method;
  return kind ? { kind, variant } : null;
};
const hasFlagDefinitions = (diff) => diff.split("\n").some((line) => {
  if (!line.startsWith("+") || line.startsWith("+++")) return false;
  const match = FLAG.exec(line);
  return Boolean(match && flagRegistration(match[2]) && goArguments(match[3]).length >= 3);
});

const short = (sha) => sha.slice(0, 12);

export function parseAgentFacing(body) {
  let agentFacing = null;
  let adoptionItem = null;
  for (const line of liveLines(typeof body === "string" ? body : "")) {
    const field = FIELD.exec(line);
    if (field && /^(yes|no)$/i.test(field[1].trim())) agentFacing = field[1].trim().toLowerCase();
    const item = ITEM.exec(line);
    const value = item?.[1].trim();
    if (value && !/^<.*>$/.test(value)) adoptionItem = value;
  }
  return { agentFacing, adoptionItem };
}

// The positive-use signal, activity base and target an agent-facing PR states (CHE-9922 W5). A placeholder counts as missing.
// An old-path count is optional and never enough alone (a count of 0 can mean no activity).
export function parseAdoptionSpec(body) {
  const spec = { signal: null, base: null, target: null, oldPath: null };
  for (const line of liveLines(typeof body === "string" ? body : "")) {
    for (const [key, re] of [["signal", SIGNAL], ["base", BASE], ["target", TARGET], ["oldPath", OLD_PATH]]) {
      const value = re.exec(line)?.[1].trim();
      if (value && !/^<.*>$/.test(value)) spec[key] = value;
    }
  }
  return spec;
}

export const touchesAgentSurface = (paths) => paths.some((path) => AGENT_SURFACE.some((re) => re.test(path)));

// How agents get the new path (CHE-7712 S1): one `Adoption mode:` line and, for default and refuse, the `Adoption proof:` path.
// A placeholder or an empty line counts as missing; filled mode lines are counted so the check can refuse a second one.
export function parseAdoptionMode(body) {
  const found = { mode: null, proof: null, count: 0 };
  for (const line of liveLines(typeof body === "string" ? body : "")) {
    const mode = MODE.exec(line)?.[1].trim();
    if (mode && !/^<.*>$/.test(mode)) {
      found.count += 1;
      found.mode = mode;
    }
    const proof = PROOF.exec(line)?.[1].trim().replace(/^`(.*)`$/, "$1");
    if (proof && !/^<.*>$/.test(proof)) found.proof = proof;
  }
  return found;
}

const RERUN = "Edit the PR body, then re-run this failed job (it reads the live body), or push.";
const MODES = "`default`, `refuse`, `none: <reason>` or `instruction: <skill name> — <why the product cannot use default or refuse>`";

function modeErrors(body, paths) {
  const { mode, proof, count } = parseAdoptionMode(body);
  if (count > 1) return ["A yes PR carries one `Adoption mode:` line; remove the extra lines."];
  if (!mode) return [`\`Agent-facing: yes\` needs an \`Adoption mode:\` line (${MODES}).`];
  if (mode === "default" || mode === "refuse") {
    if (!proof) return [`\`Adoption mode: ${mode}\` needs an \`Adoption proof: <path>\` line naming the test or file that shows it.`];
    if (!paths.includes(proof)) return [`\`Adoption proof: ${proof}\` is not in this PR's changed files; name a file this PR changes.`];
    return [];
  }
  if (/^none:/i.test(mode)) return /^none:\s*\S/i.test(mode) ? [] : ["`Adoption mode: none` needs a reason: `none: <reason>`."];
  const instruction = /^instruction:\s*(\S+)\s+(?:—|–|--?)\s*(\S.*)$/i.exec(mode);
  if (/^instruction:/i.test(mode)) {
    if (!instruction) return ["`Adoption mode: instruction` needs `instruction: <skill name> — <why the product cannot use default or refuse>`."];
    if (/[/\\~]/.test(instruction[1])) return ["This repo is public: name the skill by its name in `Adoption mode: instruction`, never a path."];
    return [];
  }
  return [`\`Adoption mode: ${mode}\` is not a mode; use ${MODES}.`];
}

export function checkAgentFacing(body, paths) {
  const { agentFacing, adoptionItem } = parseAgentFacing(body);
  // The path filter decides only whether the field is required; an explicit yes states a mode wherever the PR changes files.
  if (!touchesAgentSurface(paths)) return agentFacing === "yes" ? modeErrors(body, paths).map((error) => `${error} ${RERUN}`) : [];
  const errors = !agentFacing
    ? ["This PR touches CLI commands, the agent brief or the daemon: add `Agent-facing: yes` or `Agent-facing: no` to the description."]
    : agentFacing === "yes" && !adoptionItem
      ? ["`Agent-facing: yes` needs an `Adoption item:` line saying what agents must change."]
      : agentFacing === "yes" ? modeErrors(body, paths) : [];
  return errors.map((error) => `${error} ${RERUN}`);
}

function cobraCommands(sourceFiles) {
  const sources = Object.values(sourceFiles ?? {}).join("\n");
  if (!sources) throw new Error("CLI flag definitions need immutable Cobra source");
  const commands = new Map();
  for (const match of sources.matchAll(/\b(?:var\s+)?(\w+)\s*(?::=|=)\s*&cobra\.Command\s*\{([^}]*)\}/gs)) {
    const use = /\bUse\s*:\s*"([^"]+)"/.exec(match[2])?.[1].trim().split(/\s+/)[0];
    if (!use) continue;
    const paths = commands.get(match[1]) ?? new Set();
    paths.add(use);
    commands.set(match[1], paths);
  }
  const loopCommands = new Map();
  for (const match of sources.matchAll(/\bfor\s+(?:\w+\s*,\s*)?(\w+)\s*:=\s*range\s+\[\]\*cobra\.Command\s*\{([^}]*)\}/g)) {
    loopCommands.set(match[1], [...match[2].matchAll(/\b(\w+)\b/g)].map((item) => item[1]));
  }
  const parents = new Map();
  for (const match of sources.matchAll(/\b(\w+)\.AddCommand\(([^)]*)\)/g)) {
    for (const child of match[2].matchAll(/\b(\w+)\b/g)) {
      for (const name of loopCommands.get(child[1]) ?? [child[1]]) {
        const owners = parents.get(name) ?? new Set();
        owners.add(match[1]);
        parents.set(name, owners);
      }
    }
  }
  const resolveOne = (name, stack = new Set()) => {
    if (name === "rootCmd") return "";
    const uses = commands.get(name);
    if (!uses || uses.size !== 1 || stack.has(name)) return null;
    const use = [...uses][0];
    const owners = parents.get(name);
    if (!owners || owners.size !== 1) return null;
    const parent = [...owners][0];
    const parentPath = resolveOne(parent, new Set([...stack, name]));
    return parentPath === null ? null : [parentPath, use].filter(Boolean).join(" ");
  };
  return (name) => {
    const candidates = loopCommands.get(name) ?? [name];
    const paths = candidates.map((candidate) => resolveOne(candidate));
    return paths.some((path) => path === null) ? null : [...new Set(paths)];
  };
}

function goArguments(text) {
  const args = [];
  let start = 0;
  let depth = 0;
  let quoted = false;
  let escaped = false;
  for (let i = 0; i < text.length; i++) {
    const char = text[i];
    if (quoted) {
      if (escaped) escaped = false;
      else if (char === "\\") escaped = true;
      else if (char === '"') quoted = false;
    } else if (char === '"') quoted = true;
    else if (char === "(" || char === "[" || char === "{") depth++;
    else if (char === ")" || char === "]" || char === "}") depth--;
    else if (char === "," && depth === 0) { args.push(text.slice(start, i).trim()); start = i + 1; }
  }
  args.push(text.slice(start).trim());
  return args;
}

// Added pflag registrations only. Resolve command names from the immutable Cobra source tree.
export function newCliFlags(diff, sourceFiles) {
  const flags = [];
  let resolve;
  let file = "";
  for (const line of diff.split("\n")) {
    if (line.startsWith("+++ ")) file = line.slice(4).replace(/^b\//, "");
    if (!line.startsWith("+") || line.startsWith("+++")) continue;
    const match = FLAG.exec(line);
    if (!match) continue;
    const [, receiver, method, args] = match;
    const registration = flagRegistration(method);
    if (!registration || goArguments(args).length < 3) continue;
    const { kind, variant } = registration;
    if (!FLAG_KINDS.has(kind)) throw new Error(`unsupported pflag construction ${kind} in ${file}`);
    const nameIndex = variant === "Var" || variant === "VarP" ? 1 : 0;
    const flag = /^"([a-z][a-z0-9-]*)"$/.exec(goArguments(args)[nameIndex])?.[1];
    if (!flag || (nameIndex === 1 && !/^\s*&[\w.]+\s*,/.test(args))) continue;
    resolve ??= cobraCommands(sourceFiles);
    const commands = resolve(receiver);
    if (commands === null) throw new Error(`cannot resolve Cobra command for ${receiver} in ${file}`);
    flags.push(...commands.map((command) => ({ command, flag })));
  }
  return [...new Map(flags.map((item) => [`${item.command}\0${item.flag}`, item])).values()];
}

// Only an explicit `Agent-facing: yes` counts. A missing field on an agent surface is the PR check's job (pr-guards.yml).
function classify(pr) {
  const { agentFacing, adoptionItem } = parseAgentFacing(pr.body);
  return agentFacing === "yes" ? { pr, adoptionItem, spec: parseAdoptionSpec(pr.body) } : null;
}

// 0.5 h to read + 0.25 h per PR (+ 0.5 h for the per-host CLI build check), rounded up to 0.5 h, capped at the 2 h issue limit.
const estimate = (n, cliBuild) => Math.min(2, Math.ceil((0.5 + 0.25 * n + (cliBuild ? 0.5 : 0)) * 2) / 2);

// prs: merged PRs in prev..next {number,title,author,body,paths,diff,mergeCommit}; seen: PR numbers earlier issues listed.
export function buildDaily({ prev, next, prs, seen = new Set(), repo = "cheese-work/multica", previousTally = null }) {
  const range = `${short(prev)}..${short(next)}`;
  const listed = new Set();
  const agentPrs = prs.filter((pr) => !seen.has(pr.number) && !listed.has(pr.number) && listed.add(pr.number)).map(classify).filter(Boolean);
  if (agentPrs.length === 0) return { issue: false, log: `no agent-facing PR in ${range}; no adoption issue`, title: "", body: "", prs: [] };

  const lines = agentPrs.flatMap(({ pr, adoptionItem, spec }) => prRow({ pr, adoptionItem, spec, next }));
  const ownerRows = agentPrs.filter(({ pr }) => {
    const { mode } = parseAdoptionMode(pr.body);
    return mode === null || /^instruction:/i.test(mode);
  });
  const instruction = ownerRows.filter(({ pr }) => /^instruction:/i.test(parseAdoptionMode(pr.body).mode ?? "")).length;
  const missing = ownerRows.length - instruction;
  const previousCount = previousTally ? `${previousTally.instruction + previousTally.missing} of ${previousTally.total}` : "not recorded";
  const flags = agentPrs.flatMap(({ pr }) => newCliFlags(pr.diff ?? "", pr.cobraSource));
  const readback = flags.length === 0
    ? ["No new CLI flags in this range."]
    : [
        "Run each command on the host itself and paste the result. The command path is resolved from the Cobra command tree.",
        "",
        "| Host | Command | Result |",
        "| --- | --- | --- |",
        ...flags.flatMap(({ command, flag }) =>
          HOSTS.map((host) => `| ${host} | \`${["multica", command, "--help"].filter(Boolean).join(" ")} \\| grep -- --${flag}\` | pending |`)),
        "",
        "Do not apply any instruction before every host row reads back with its flag listed.",
      ];
  // The trigger is the CLI diff, not `paths`: gh lists only a PR's first 100 files, so a 3000-file upstream merge could be missed.
  const cliPrs = agentPrs.filter(({ pr }) => (pr.diff ?? "") !== "");
  const body = [
    `Estimate: ${estimate(agentPrs.length, cliPrs.length > 0)} h`,
    "",
    `<!-- agent-adoption-daily: sha:${next} -->`,
    `<!-- agent-adoption-mode: instruction=${instruction} missing=${missing} total=${agentPrs.length} -->`,
    `Deployed to C00: \`${next}\`. Previous adoption SHA: \`${prev}\`.`,
    "",
    "## Agent-facing PRs",
    ...lines,
    "",
    "## Owner lines needed",
    ...(ownerRows.length === 0
      ? ["No owner line is needed."]
      : ownerRows.map(({ pr, adoptionItem }) => `- #${pr.number} ${pr.title} — agents change: ${adoptionItem ?? "not stated"} — owner: ${pr.author} — mode: ${parseAdoptionMode(pr.body).mode ?? "missing"}`)),
    "",
    `${ownerRows.length} of ${agentPrs.length} rows need an owner line; previous issue: ${previousCount}`,
    "",
    "## CLI readback per host",
    ...readback,
    "",
    ...cliBuild(cliPrs.map(({ pr }) => pr), repo),
    ...EVIDENCE,
    "## Acceptance criteria",
    "1. Each row under `Owner lines needed` has an owner who states which agent instruction or skill changes, or `none` with a reason (`multica issue get` read-back).",
    "2. Each change for a row under `Owner lines needed` is applied through `multica-cheese-work-instruction-change` (cross-lab review), or the line records why none is needed.",
    "3. Every host row above reads back its flag (or the section says no new flags) before any instruction is applied.",
    "4. Each listed PR has one result line when its window ends (after the one 7-day extension at the latest), or this issue reports the gap.",
    ...(cliPrs.length > 0 ? ["5. Every host row in `CLI build per host` passes (or the section is absent) before any instruction is applied."] : []),
    "",
  ].join("\n");
  return { issue: true, log: `${agentPrs.length} agent-facing PR(s) in ${range}`, title: `Agent adoption: C00 deploy ${short(next)}`, body, prs: agentPrs.map(({ pr }) => pr.number) };
}

// A CLI change with no new flag (a usage string, a subcommand) gives the flag readback nothing to check. This section asks each host
// whether its CLI build contains every listed merge commit. A PR with no merge commit fails closed: an empty check would pass anything.
function cliBuild(prs, repo) {
  if (prs.length === 0) return [];
  const merges = prs.map((pr) => {
    if (!/^[0-9a-f]{40}$/.test(pr.mergeCommit ?? "")) throw new Error(`PR #${pr.number} changes CLI source but has no merge commit to check hosts against`);
    return `\`${pr.mergeCommit.slice(0, 10)}\``;
  });
  const command = `\`"$MULTICA_CLI_PATH" version\`, then \`git merge-base --is-ancestor <merge> <host commit>\` (exit 0 PASS, 1 behind, other exits or missing objects UNKNOWN/error)`;
  return [
    "## CLI build per host",
    `These PRs change CLI source: ${prs.map((pr, i) => `#${pr.number} (${merges[i]})`).join(", ")}. Run on each host; paste the commit and the compare result for every listed merge commit.`,
    "",
    "| Host | Commands | Must contain | Result |",
    "| --- | --- | --- | --- |",
    ...HOSTS.map((host) => `| ${host} | ${command} | ${merges.join(", ")} | pending |`),
    "",
    "Pass: `ahead` or `identical` for each listed commit. Do not apply any instruction before every host row passes.",
    "",
  ];
}

// One PR: the `- #N` line (lastAdoption reads PR numbers from it) and its indented signal, base, target and result lines.
function prRow({ pr, adoptionItem, spec, next }) {
  const linkedIssues = [...new Set([...String(pr.body ?? "").matchAll(/^(?:Closes|Fixes|Resolves|Refs)\s+([A-Z][A-Z0-9]*-\d+)\b/gim)].map((match) => match[1]))];
  const linkedIssue = linkedIssues.length === 1 ? linkedIssues[0] : null;
  const missing = ["signal", "base", "target"].filter((key) => !spec[key]).map((key) => `no ${key} line`);
  if (linkedIssues.length === 0) missing.push("no linked feature issue");
  else if (linkedIssues.length > 1) missing.push("ambiguous linked feature issues");
  const key = linkedIssue ?? "<KEY-N>";
  const mode = parseAdoptionMode(pr.body).mode ?? "missing";
  return [
    `- #${pr.number} ${pr.title} — agents change: ${adoptionItem ?? "not stated"} — owner: ${pr.author}`,
    `  - mode: ${mode}`,
    `  - signal: ${spec.signal ?? "not stated"}`,
    `  - base: ${spec.base ?? "not stated"}`,
    `  - target: ${spec.target ?? "not stated"}`,
    ...(spec.oldPath ? [`  - old path (optional, never enough alone): ${spec.oldPath}`] : []),
    missing.length > 0
      ? `  - result: unknown — reason: ${missing.join(", ")}`
      : `  - result: pending — the feature delivery issue ${key} owns the deployed write and adoption window; W5a feature metadata is required`,
    `  - result line: ADOPTION-RESULT feature=pr-${pr.number} issue=${key} deployed_sha=${next} window_start=<UTC> window_end=<UTC> verdict=<PASS|FAIL|unknown>`,
  ];
}

const EVIDENCE = [
  "## Evidence and result lines",
  "The read-only C00 lane runs the queries and writes one ADOPTION-RESULT line per feature, as a comment on this issue, when the window ends.",
  "Format and field rules: the adoption-reconcile format doc in the private store. Replace the slot above: `deployed_sha` and `window_start` are the `deployed_sha` and `deployed_at` of the issue's `deployed` write (the slot shows the deploy SHA; use the issue's value if it differs), `window_end` is the measurement time, `verdict` is PASS, FAIL or unknown. A line that does not match the format is ignored.",
  "",
  "A PASS or a FAIL is valid only when all four hold. If one fails, the verdict is `unknown` and the reason goes on the line's comment:",
  "- A1. Signal coverage. The query covers every entry point of the new path that the PR names: each CLI command, route, UI action and event.",
  "- A2. Full observation window. The data source holds the whole window. Log rotation, a missing or restarted container, or shorter retention makes the evidence incomplete.",
  "- A3. Positive control. The same data source shows events for a known-used feature in the same window.",
  "- A4. Instrumented. Each entry point of the new path writes a row, an event or a log line at the deployed SHA.",
  "",
  "Window: 7 days from the `deployed` write for a SHA that contains the PR. Measure at the end of the window.",
  "- A PR with no signal, base or target line has result `unknown` with that reason. An old-path count alone never gives PASS: `0 old-command calls` can mean no activity.",
  "- If the activity base is below its minimum, or A1 to A4 do not all hold, the verdict is `unknown`, the issue stays `deployed` and the window extends once by 7 days, then report the gap here.",
  "- Below target at the end of the window: the issue stays `deployed`. Record a product fix here (make the new path the default, or refuse the old path). Skill text alone is not adoption.",
  "",
];

const TITLE = /^Agent adoption: C00 deploy /;
const MAX_PAGES = 100;

// Newest adoption issue's SHA (the range anchor) and the PR numbers it listed. list(offset) -> one page of
// `multica issue list --project <id> --sort created_at --direction desc --output json`; newest first, so the first adoption issue
// is the checkpoint and the walk stops there. Fails closed on a page that does not parse, an empty page that
// claims more, or a walk past maxPages.
export function lastAdoption(list, { maxPages = MAX_PAGES } = {}) {
  let offset = 0;
  for (let page = 0; page < maxPages; page++) {
    const { issues, has_more: more } = JSON.parse(list(offset));
    if (!Array.isArray(issues)) throw new Error("issue list output has no issues array");
    const found = issues.find((i) => TITLE.test(i.title ?? "") && MARKER.test(i.description ?? ""));
    if (found) {
      const text = found.description;
      const tally = MODE_MARKER.exec(text);
      return {
        sha: MARKER.exec(text)[1],
        prs: new Set([...text.matchAll(/^- #(\d+) /gm)].map((m) => Number(m[1]))),
        tally: tally ? { instruction: Number(tally[1]), missing: Number(tally[2]), total: Number(tally[3]) } : null,
      };
    }
    if (!more) return { sha: null, prs: new Set() };
    if (issues.length === 0) throw new Error("issue list returned an empty page but reports more");
    offset += issues.length;
  }
  throw new Error(`issue list walk hit its ${maxPages} page limit before reaching the last adoption issue`);
}

// deps: liveShort() -> C00's short commit, resolve(short) -> full SHA, list(offset) -> issue list page JSON,
// initial() -> the explicit first boundary (full SHA) or null, relation(prev, next) -> "ahead" | "behind" | ...,
// ready(next) -> throws unless C00 is healthy and still runs `next`, collectPrs(prev, next), create({title, body}).
export function daily(deps) {
  const next = deps.resolve(deps.liveShort());
  const { sha, prs: seen, tally: previousTally } = lastAdoption(deps.list);
  const prev = sha ?? deps.initial();
  if (!prev) throw new Error("no adoption issue exists yet and no --initial-sha was given; pass the first boundary explicitly");
  if (prev === next) return { log: `C00 still runs ${short(next)}; nothing deployed since the last adoption issue`, created: null };
  const relation = deps.relation(prev, next);
  if (relation !== "ahead") throw new Error(`C00 runs ${short(next)}, which is ${relation} the checkpoint ${short(prev)}, not a descendant (rollback or unrelated revision); nothing opened`);
  deps.ready(next);
  const prs = deps.collectPrs(prev, next);
  const plan = buildDaily({ prev, next, prs, seen, repo: deps.repo, previousTally });
  if (!plan.issue) return { log: plan.log, created: null };
  return { log: plan.log, created: deps.create({ title: plan.title, body: plan.body, dueDate: dueDateICT(deps.now?.() ?? new Date(), estimate(plan.prs.length, plan.prs.some((number) => prs.find((pr) => pr.number === number)?.diff ?? ""))) }) };
}

export function dueDateICT(now, estimateHours) {
  const [year, month, day] = new Intl.DateTimeFormat("en-CA", { timeZone: "Asia/Bangkok", year: "numeric", month: "2-digit", day: "2-digit" }).format(now).split("-").map(Number);
  const cursor = new Date(Date.UTC(year, month - 1, day));
  const days = Math.max(1, Math.ceil(estimateHours / 4));
  let added = 0;
  while (added < days) {
    cursor.setUTCDate(cursor.getUTCDate() + 1);
    if (cursor.getUTCDay() !== 0 && cursor.getUTCDay() !== 6) added++;
  }
  return cursor.toISOString().slice(0, 10);
}

const gh = (...args) => execFileSync("gh", args, { encoding: "utf8", maxBuffer: 256 * 1024 * 1024 });

// Added hunks under server/cmd/multica only; the flag readback must not pick up flags from other Go code.
// Test files (`*_test.go`) register fixture flags (`test --help`), not CLI flags, so they are dropped.
const isCliSource = (file) => file.startsWith("server/cmd/multica/") && !file.endsWith("_test.go");
export const cliDiff = (diff) =>
  diff.split(/^(?=diff --git )/m).filter((part) => isCliSource(/^diff --git a\/(\S+)/.exec(part)?.[1] ?? "")).join("");

// `gh pr diff` refuses a PR over 300 files (HTTP 406, an upstream merge has about 3000). The files API pages them, with a patch each.
export const diffFromFiles = (files) =>
  files.filter((f) => isCliSource(f.filename) && f.patch).map((f) => `diff --git a/${f.filename} b/${f.filename}\n+++ b/${f.filename}\n${f.patch}\n`).join("");

function prCliDiff(number, repo) {
  try {
    return cliDiff(gh("pr", "diff", String(number), "--repo", repo));
  } catch (error) {
    if (!/too_large|exceeded the maximum number of files/.test(`${error.stderr ?? ""}${error.message}`)) throw error;
    return diffFromFiles(JSON.parse(gh("api", "--paginate", "--slurp", `repos/${repo}/pulls/${number}/files`)).flat());
  }
}

// All reads go through the GitHub API: the checkout on an agent host is shallow and blobless, so local diffs fetch
// one blob at a time (about 1.5 s each). One `gh pr list` read gives bodies and paths (first 100 files per PR); a
// PR's diff is read only when it is agent-facing.
export function collectPrs(prev, next, repo) {
  const since = gh("api", `repos/${repo}/commits/${prev}`, "--jq", ".commit.committer.date").trim().slice(0, 10);
  const listed = new Map(
    JSON.parse(gh("pr", "list", "--repo", repo, "--state", "merged", "--search", `merged:>=${since}`, "--limit", "1000", "--json", "number,title,body,author,files,mergeCommit"))
      .map((pr) => [pr.number, { title: pr.title, body: pr.body, author: pr.author?.login, paths: (pr.files ?? []).map((f) => f.path), mergeCommit: pr.mergeCommit?.oid }]),
  );
  const numbers = new Set();
  for (const subject of gh("api", "--paginate", `repos/${repo}/compare/${prev}...${next}`, "--jq", ".commits[].commit.message | split(\"\\n\")[0]").split("\n")) {
    const m = /\(#(\d+)\)$|^Merge pull request #(\d+)/.exec(subject);
    if (m) numbers.add(Number(m[1] ?? m[2]));
  }
  if (listed.size >= 1000) throw new Error("gh pr list hit its 1000 PR limit; the range is too wide to read in one call");
  // A `(#N)` commit with no merged PR in this repo is an upstream commit that came in with a sync merge: skipped.
  return [...numbers].filter((n) => listed.has(n)).sort((a, b) => a - b).map((n) => {
    const pr = listed.get(n);
    const out = { number: n, title: pr.title, author: pr.author, body: pr.body ?? "", paths: pr.paths, mergeCommit: pr.mergeCommit, diff: "" };
    if (classify(out)) {
      out.diff = prCliDiff(n, repo);
      if (hasFlagDefinitions(out.diff)) out.cobraSource = cobraSource(pr.mergeCommit, repo, out.diff);
    }
    return out;
  });
}

const cobraCache = new Map();
function cobraSource(commit, repo, diff) {
  const cacheKey = `${commit}:${diff}`;
  if (cobraCache.has(cacheKey)) return cobraCache.get(cacheKey);
  const tree = JSON.parse(gh("api", `repos/${repo}/git/trees/${commit}?recursive=1`));
  if (tree.truncated || !Array.isArray(tree.tree)) throw new Error(`Cobra source tree is incomplete at ${commit}`);
  const paths = new Map(tree.tree.filter((item) => item.type === "blob" && /^server\/cmd\/multica\/.*\.go$/.test(item.path) && !item.path.endsWith("_test.go")).map((item) => [item.path, item.sha]));
  const files = {};
  const pending = new Set([
    "server/cmd/multica/main.go",
    ...[...diff.matchAll(/^\+\+\+ b\/(server\/cmd\/multica\/[^\n]+\.go)$/gm)].map((match) => match[1]),
  ]);
  const targets = [...diff.matchAll(/^\+(?!\+).*?(\w+)\.(?:Persistent)?Flags\(\)\.(?:String|Bool|Int|StringSlice|StringArray)(?:P|Var|VarP)?\(/gm)].map((match) => match[1]);
  const read = (path) => {
    if (files[path] !== undefined) return;
    const sha = paths.get(path);
    if (!sha) throw new Error(`cannot locate Cobra source file ${path} at ${commit}`);
    const blob = JSON.parse(gh("api", `repos/${repo}/git/blobs/${sha}`));
    if (blob.encoding !== "base64") throw new Error(`unsupported Cobra source encoding for ${path} at ${commit}`);
    files[path] = Buffer.from(blob.content, "base64").toString("utf8");
  };
  for (const path of pending) read(path);
  const snake = (name) => name.replace(/Cmd$/, "").replace(/([A-Z]+)([A-Z][a-z])/g, "$1_$2").replace(/([a-z0-9])([A-Z])/g, "$1_$2").toLowerCase();
  const commandFile = (name) => name === "rootCmd" ? "server/cmd/multica/main.go" : `server/cmd/multica/cmd_${snake(name)}.go`;
  const resolvedTargets = new Set();
  while (targets.length) {
    const target = targets.pop();
    if (resolvedTargets.has(target)) continue;
    resolvedTargets.add(target);
    const loops = Object.values(files).flatMap((source) => [...source.matchAll(/\bfor\s+(?:\w+\s*,\s*)?(\w+)\s*:=\s*range\s+\[\]\*cobra\.Command\s*\{([^}]*)\}/g)].filter((match) => match[1] === target).flatMap((match) => [...match[2].matchAll(/\b(\w+)\b/g)].map((item) => item[1])));
    if (loops.length) {
      targets.push(...loops);
      continue;
    }
    const path = commandFile(target);
    const declared = Object.values(files).some((source) => new RegExp(`\\b(?:var\\s+)?${target}\\s*(?::=|=)\\s*&cobra\\.Command`).test(source));
    if (!declared) read(path);
    const source = Object.values(files).join("\n");
    const loopCommands = new Map([...source.matchAll(/\bfor\s+(?:\w+\s*,\s*)?(\w+)\s*:=\s*range\s+\[\]\*cobra\.Command\s*\{([^}]*)\}/g)]
      .map((match) => [match[1], [...match[2].matchAll(/\b(\w+)\b/g)].map((item) => item[1])]));
    for (const match of source.matchAll(/\b(\w+)\.AddCommand\(([^)]*)\)/g)) {
      const children = [...match[2].matchAll(/\b(\w+)\b/g)].map((item) => item[1]);
      if (children.some((child) => child === target || loopCommands.get(child)?.includes(target))) targets.push(match[1]);
    }
  }
  cobraCache.set(cacheKey, files);
  return files;
}

const c00Url = (env, path) => `${(env.C00_API_URL || DEFAULT_C00_API_URL).replace(/\/$/, "")}${path}`;

// Health and SHA readback for `next` (the same pair a deploy readback checks): /readyz must answer 200 (curl -f
// fails on 5xx, so a rolling or failing deploy throws), and the revision on /api/config must be `next` before and after.
function ready(next, env) {
  const same = () => {
    if (!next.startsWith(liveShort(env))) throw new Error(`C00 revision changed during the readback; expected ${short(next)}`);
  };
  same();
  execFileSync("curl", ["-fsS", "--max-time", "15", "-o", "/dev/null", c00Url(env, "/readyz")], { encoding: "utf8" });
  same();
}

function liveShort(env) {
  const url = c00Url(env, "/api/config");
  const out = execFileSync("curl", ["-fsS", "--max-time", "15", url], { encoding: "utf8" });
  const commit = JSON.parse(out).server_commit;
  if (!/^[0-9a-f]{7,40}$/.test(commit ?? "")) throw new Error(`C00 /api/config has no usable server_commit (got ${JSON.stringify(commit)})`);
  return commit;
}

function arg(argv, name) {
  const at = argv.indexOf(`--${name}`);
  if (at < 0 || !argv[at + 1]) throw new Error(`missing --${name}`);
  return argv[at + 1];
}

export function main(argv, env) {
  const [mode] = argv;
  if (mode === "check") {
    let paths;
    try {
      paths = readFileSync(arg(argv, "files"), "utf8").split("\n").filter(Boolean);
    } catch (error) {
      console.log(`::error::Could not read the changed-file list (${error.code ?? error.message}); re-run the check.`);
      return 1;
    }
    // The job passes the live body: the event body is frozen at trigger time, so a re-run after an edit would judge the old text.
    let body;
    if (argv.includes("--body")) {
      try {
        body = readFileSync(arg(argv, "body"), "utf8");
      } catch (error) {
        console.log(`::error::Could not read the live PR body; re-run the check (${error.code ?? error.message}).`);
        return 1;
      }
    } else {
      body = JSON.parse(readFileSync(arg(argv, "event"), "utf8")).pull_request.body ?? "";
    }
    const errors = checkAgentFacing(body, paths);
    for (const error of errors) console.log(`::error::${error}`);
    if (errors.length === 0) console.log("Agent-facing field: ok");
    return errors.length === 0 ? 0 : 1;
  }
  if (mode === "daily") {
    const repo = arg(argv, "repo");
    const dry = argv.includes("--dry-run");
    const multica = (...args) => execFileSync(multicaExecutable(env), args, { encoding: "utf8", maxBuffer: 256 * 1024 * 1024 });
    const out = daily({
      liveShort: () => liveShort(env),
      resolve: (shortSha) => gh("api", `repos/${repo}/commits/${shortSha}`, "--jq", ".sha").trim(),
      list: (offset) => multica("issue", "list", "--project", arg(argv, "project"), "--sort", "created_at", "--direction", "desc", "--limit", "100", "--offset", String(offset), "--output", "json"),
      initial: () => gh("api", `repos/${repo}/commits/${arg(argv, "initial-sha")}`, "--jq", ".sha").trim(),
      relation: (prev, next) => gh("api", `repos/${repo}/compare/${prev}...${next}`, "--jq", ".status").trim(),
      ready: (next) => ready(next, env),
      repo,
      collectPrs: (prev, next) => collectPrs(prev, next, repo),
      create: ({ title, body, dueDate }) => {
        if (dry) return `(dry run) ${title}\n${body}`;
        const file = join(mkdtempSync(join(tmpdir(), "adoption-")), "body.md");
        writeFileSync(file, body);
        // Project, assignee and Readiness at creation (CHE-466).
        const created = multica("issue", "create", "--title", title, "--description-file", file, "--allow-external-file", "--due-date", dueDate,
          "--project", arg(argv, "project"), "--assignee-id", arg(argv, "assignee-id"), "--status", "todo",
          "--property", "Readiness=ready", "--output", "json");
        return JSON.parse(created).identifier;
      },
    });
    console.log(out.log);
    if (out.created) console.log(`opened ${out.created}`);
    return 0;
  }
  console.error("usage: agent-adoption.mjs check --event <file> --files <list> [--body <file>] | daily --repo <owner/repo> --project <id> --assignee-id <id> --initial-sha <sha> [--dry-run]");
  return 2;
}

export const multicaExecutable = (env) => env.MULTICA_CLI_PATH || "multica";

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  process.exitCode = main(process.argv.slice(2), process.env);
}
