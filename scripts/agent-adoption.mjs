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
//   The same run first reconciles superseded deploy issues (CHE-12238): an open issue in the project whose title scopes a C00 deploy and
//     which states a full target SHA (`commit <sha>`, `target <sha>`, `C <sha>` or a SHA in the title) that C00's verified live revision already contains gets ONE `--notify-only` comment carrying
//     the superseded-deploy marker (re-runs find the marker and post nothing; `--dry-run` only prints the plan). It never
//     closes an issue or changes a status, caps at 20 comments per run, and a read error is logged as a warning and skipped.
//   Applies no instruction; that stays in `multica-cheese-work-instruction-change`.
import { execFileSync } from "node:child_process";
import { closeSync, existsSync, mkdtempSync, openSync, readFileSync, unlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve as resolvePath } from "node:path";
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
HOSTS.splice(1, 0, "E5");
const MARKER = /<!-- agent-adoption-daily: sha:([0-9a-f]{40}) -->/;
const MODE_MARKER = /<!-- agent-adoption-mode: instruction=(\d+) missing=(\d+) total=(\d+) -->/;
const DEFAULT_C00_API_URL = "https://congvc-c00.taila6fa8a.ts.net:19444";
// CLI commands, the daemon (which renders the agent brief), server-side brief builders, and bundled builtin skills; tests excluded.
const AGENT_SURFACE = [
  /^server\/cmd\/multica\/(?!.*_test\.go$)/,
  /^server\/internal\/daemon\/(?!.*_test\.go$)/,
  /^server\/internal\/handler\/[^/]*brief[^/]*\.go$/,
  /^server\/internal\/handler\/agent\.go$/,
  /^server\/internal\/issueworkflow\/(?!.*_test\.go$)/,
  /^server\/internal\/service\/builtin_skills\/(?!.*_test\.go$)/,
];
const UPSTREAM_CHECKLIST_CATEGORIES = ["CLI", "Daemon", "Skills", "Limits"];
const UPSTREAM_CHECKLIST_LINE = /^\s*-\s*\[([ xX])\]\s*(CLI|Daemon|Skills|Limits)\s*:\s*(.*)$/i;
const FLAG = /(\w+)\.(?:Persistent)?Flags\(\)\.([A-Z]\w*)\((.*)\)/;
const FLAG_KINDS = new Set([
  "String",
  "Bool",
  "Int",
  "Int32",
  "Int64",
  "Uint",
  "Uint32",
  "Uint64",
  "Float64",
  "Duration",
  "StringSlice",
  "StringArray",
]);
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

const distinctAgentSurfaces = (paths) => AGENT_SURFACE.filter((re) => paths.some((path) => re.test(path))).length;

export function isUpstreamSyncPr(body, paths = [], meta = {}) {
  const { title = "", headRef = "", commits } = meta ?? {};
  const lines = liveLines(typeof body === "string" ? body : "");
  return paths.includes("UPSTREAM_VERSION")
    || String(headRef).startsWith("upstream-sync/")
    || /\b(?:sync|merge)\s+(?:with\s+)?upstream\b/i.test(title)
    || /^chore\(upstream\):/i.test(title)
    || lines.some((line) => /^##\s+Upstream merge waiver\b/i.test(line.trim()))
    || ((commits === undefined || commits > 1) && paths.length >= 50 && distinctAgentSurfaces(paths) >= 2);
}

export function parseUpstreamChecklist(body) {
  const items = new Map();
  for (const line of liveLines(typeof body === "string" ? body : "")) {
    const match = UPSTREAM_CHECKLIST_LINE.exec(line);
    if (!match) continue;
    const checked = match[1].toLowerCase() === "x";
    const key = UPSTREAM_CHECKLIST_CATEGORIES.find((cat) => cat.toLowerCase() === match[2].toLowerCase());
    const detail = match[3].trim();
    if (checked && key && detail && !/^<.*>$/.test(detail)) {
      items.set(key, detail);
    }
  }
  const missing = UPSTREAM_CHECKLIST_CATEGORIES.filter((cat) => !items.has(cat));
  return { items: Object.fromEntries(items), missing };
}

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

export function checkAgentFacing(body, paths, meta = {}) {
  const { agentFacing, adoptionItem } = parseAgentFacing(body);
  const upstreamSync = isUpstreamSyncPr(body, paths, meta);
  // The path filter decides only whether the field is required; an explicit yes states a mode wherever the PR changes files.
  if (!touchesAgentSurface(paths)) return agentFacing === "yes" ? modeErrors(body, paths).map((error) => `${error} ${RERUN}`) : [];
  const errors = !agentFacing
    ? ["This PR touches CLI commands, the agent brief or the daemon: add `Agent-facing: yes` or `Agent-facing: no` to the description."]
    : agentFacing === "yes" && !adoptionItem
      ? ["`Agent-facing: yes` needs an `Adoption item:` line saying what agents must change."]
      : agentFacing === "yes" ? modeErrors(body, paths) : [];
  if (errors.length === 0 && upstreamSync) {
    const { mode } = parseAdoptionMode(body);
    if (agentFacing === "no" || /^none:/i.test(mode ?? "")) {
      const { missing } = parseUpstreamChecklist(body);
      if (missing.length > 0) {
        errors.push(
          `Upstream sync PRs touching agent surfaces cannot use bare \`Adoption mode: none\` or \`Agent-facing: no\` without an itemized checked upstream adoption checklist (\`- [x] CLI: ...\`, \`- [x] Daemon: ...\`, \`- [x] Skills: ...\`, \`- [x] Limits: ...\`); missing: ${missing.join(", ")}.`,
        );
      }
    }
  }
  return errors.map((error) => `${error} ${RERUN}`);
}

function cobraCommands(sourceFiles) {
  const entries = Object.entries(sourceFiles ?? {});
  if (entries.length === 0 || entries.every(([, src]) => !src)) throw new Error("CLI flag definitions need immutable Cobra source");

  const globalCommands = new Map();
  const fileCommands = new Map();
  const fileLoops = new Map();
  const fileParents = new Map();
  const globalParents = new Map();
  const constructorReturns = new Map();

  for (const [filePath, source] of entries) {
    const localCmds = new Map();
    const localLoops = new Map();
    const localParents = new Map();
    fileCommands.set(filePath, localCmds);
    fileLoops.set(filePath, localLoops);
    fileParents.set(filePath, localParents);

    for (const fnMatch of source.matchAll(/\bfunc\s+(\w+)\s*\([^)]*\)\s*\*cobra\.Command\s*\{([\s\S]*?)\n\}/g)) {
      const ret = /\breturn\s+(\w+)\b/.exec(fnMatch[2])?.[1];
      if (ret) constructorReturns.set(fnMatch[1], { file: filePath, name: ret });
    }

    for (const match of source.matchAll(/\b(var\s+)?(\w+)\s*(:=|=)\s*&cobra\.Command\s*\{([^}]*)\}/gs)) {
      const use = /\bUse\s*:\s*"([^"]+)"/.exec(match[4])?.[1].trim().split(/\s+/)[0];
      if (!use) continue;
      const isShortDecl = match[3] === ":=" && !match[1];
      const targetMap = isShortDecl ? localCmds : globalCommands;
      const set = targetMap.get(match[2]) ?? new Set();
      set.add(use);
      targetMap.set(match[2], set);
      if (!isShortDecl) {
        const localSet = localCmds.get(match[2]) ?? new Set();
        localSet.add(use);
        localCmds.set(match[2], localSet);
      }
    }

    for (const match of source.matchAll(/\bfor\s+(?:\w+\s*,\s*)?(\w+)\s*:=\s*range\s+\[\]\*cobra\.Command\s*\{([^}]*)\}/g)) {
      localLoops.set(match[1], [...match[2].matchAll(/\b(\w+)\b/g)].map((item) => item[1]));
    }

    for (const match of source.matchAll(/\b(\w+)\.AddCommand\(([^)]*)\)/g)) {
      const parentName = match[1];
      for (const child of match[2].matchAll(/\b(\w+)\b/g)) {
        const rawName = child[1];
        const expanded = localLoops.get(rawName) ?? [rawName];
        for (const name of expanded) {
          const ctor = constructorReturns.get(name);
          if (ctor) {
            const targetLocal = fileParents.get(ctor.file) ?? new Map();
            fileParents.set(ctor.file, targetLocal);
            const owners = targetLocal.get(ctor.name) ?? new Set();
            owners.add(`${filePath}\0${parentName}`);
            targetLocal.set(ctor.name, owners);
          } else {
            const lOwners = localParents.get(name) ?? new Set();
            lOwners.add(`${filePath}\0${parentName}`);
            localParents.set(name, lOwners);
            const gOwners = globalParents.get(name) ?? new Set();
            gOwners.add(`${filePath}\0${parentName}`);
            globalParents.set(name, gOwners);
          }
        }
      }
    }
  }

  // Second pass for cross-file constructor calls (e.g. main.go calling newWakeupDefinitionCommand() declared in another file).
  for (const [filePath, source] of entries) {
    const localLoops = fileLoops.get(filePath) ?? new Map();
    for (const match of source.matchAll(/\b(\w+)\.AddCommand\(([^)]*)\)/g)) {
      const parentName = match[1];
      for (const child of match[2].matchAll(/\b(\w+)\b/g)) {
        for (const name of localLoops.get(child[1]) ?? [child[1]]) {
          const ctor = constructorReturns.get(name);
          if (!ctor) continue;
          const targetLocal = fileParents.get(ctor.file);
          const owners = targetLocal.get(ctor.name) ?? new Set();
          owners.add(`${filePath}\0${parentName}`);
          targetLocal.set(ctor.name, owners);
        }
      }
    }
  }

  const resolveOne = (name, fileHint, stack = new Set()) => {
    if (name === "rootCmd") return "";
    const key = `${fileHint ?? ""}\0${name}`;
    if (stack.has(key)) return null;
    const localUses = fileHint ? fileCommands.get(fileHint)?.get(name) : null;
    const uses = localUses ?? globalCommands.get(name);
    if (!uses || uses.size !== 1) return null;
    const use = [...uses][0];
    const localOwnerSet = fileHint && localUses && !globalCommands.has(name)
      ? fileParents.get(fileHint)?.get(name)
      : (globalParents.get(name) ?? (fileHint ? fileParents.get(fileHint)?.get(name) : null));
    if (!localOwnerSet || localOwnerSet.size !== 1) return null;
    const [parentFile, parentName] = [...localOwnerSet][0].split("\0");
    const parentPath = resolveOne(parentName, parentFile, new Set([...stack, key]));
    return parentPath === null ? null : [parentPath, use].filter(Boolean).join(" ");
  };

  return (name, fileHint = "") => {
    const localLoop = fileHint ? fileLoops.get(fileHint)?.get(name) : null;
    const fallbackLoops = !localLoop
      ? [...fileLoops.entries()].filter(([, m]) => m.has(name))
      : [];
    const effectiveFile = localLoop ? fileHint : (fallbackLoops.length === 1 ? fallbackLoops[0][0] : fileHint);
    const candidates = localLoop ?? (fallbackLoops.length === 1 ? fallbackLoops[0][1].get(name) : [name]);
    const resolvedFile = effectiveFile || [...fileCommands.entries()].find(([, m]) => m.has(name))?.[0] || "";
    const paths = candidates.map((candidate) => resolveOne(candidate, resolvedFile));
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
    const commands = resolve(receiver, file);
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
export function buildDaily({ prev, next, prs, seen = new Set(), repo = "cheese-work/multica", previousTally = null, hosts = HOSTS }) {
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
          hosts.map((host) => `| ${host} | \`${["multica", command, "--help"].filter(Boolean).join(" ")} \\| grep -- --${flag}\` | pending |`)),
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
    ...cliBuild(cliPrs.map(({ pr }) => pr), repo, hosts),
    ...hostDaemonVersion(next, hosts),
    ...EVIDENCE,
    "## Acceptance criteria",
    "1. Each row under `Owner lines needed` has an owner who states which agent instruction or skill changes, or `none` with a reason (`multica issue get` read-back).",
    "2. Each change for a row under `Owner lines needed` is applied through `multica-cheese-work-instruction-change` (cross-lab review), or the line records why none is needed.",
    "3. Every host row above reads back its CLI/daemon binary version against the deployed commit and its flag (or the flag section says no new flags) before any instruction is applied.",
    "4. Each listed PR has one result line when its window ends (after the one 7-day extension at the latest), or this issue reports the gap.",
    ...(cliPrs.length > 0 ? ["5. Every host row in `CLI build per host` passes (or the section is absent) before any instruction is applied."] : []),
    "",
  ].join("\n");
  return { issue: true, log: `${agentPrs.length} agent-facing PR(s) in ${range}`, title: `Agent adoption: C00 deploy ${short(next)}`, body, prs: agentPrs.map(({ pr }) => pr.number) };
}

// A CLI change with no new flag (a usage string, a subcommand) gives the flag readback nothing to check. This section asks each host
// whether its CLI build contains every listed merge commit. A PR with no merge commit fails closed: an empty check would pass anything.
function cliBuild(prs, repo, hosts = HOSTS) {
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
    ...hosts.map((host) => `| ${host} | ${command} | ${merges.join(", ")} | pending |`),
    "",
    "Pass: `ahead` or `identical` for each listed commit. Do not apply any instruction before every host row passes.",
    "",
  ];
}

function hostDaemonVersion(next, hosts = HOSTS) {
  const deployed = short(next);
  const command = `\`"$MULTICA_CLI_PATH" version\` and \`"$MULTICA_CLI_PATH" daemon status --output json\` (\`git merge-base --is-ancestor ${deployed} <commit>\` for CLI and running daemon \`cli_commit\`)`;
  return [
    "## Host CLI and daemon version per host",
    `Verify on every host that the installed CLI binary and running daemon binary contain deployed commit \`${deployed}\` (\`${next}\`).`,
    "",
    "| Host | Commands | Deployed commit | Result |",
    "| --- | --- | --- | --- |",
    ...hosts.map((host) => `| ${host} | ${command} | \`${deployed}\` | pending |`),
    "",
    "Do not close adoption before every host row confirms CLI and running daemon commits contain the deployed revision (or records an active `UPDATE_FREEZE` packet).",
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
  const plan = buildDaily({ prev, next, prs, seen, repo: deps.repo, previousTally, hosts: deps.hosts ?? HOSTS });
  if (!plan.issue) return { log: plan.log, created: null };
  const latest = lastAdoption(deps.list);
  if (latest.sha === next || (latest.sha && latest.sha !== prev && deps.relation(next, latest.sha) === "ahead")) {
    return { log: `adoption issue for ${short(next)} was already opened concurrently (checkpoint ${short(latest.sha)}); skipping duplicate`, created: null };
  }
  return { log: plan.log, created: deps.create({ title: plan.title, body: plan.body, dueDate: dueDateICT(deps.now?.() ?? new Date(), estimate(plan.prs.length, plan.prs.some((number) => prs.find((pr) => pr.number === number)?.diff ?? ""))) }) };
}

// Notify-only reconcile of open deploy issues whose target commit C00 already runs (or has passed).
// It never closes, re-statuses or reassigns an issue; it posts one marked comment per (issue, target) and stays silent on any read error.
const OPEN_STATUSES = ["backlog", "todo", "in_progress", "in_review", "blocked", "need_decision", "agent_review", "approved", "investigating", "merged"];
const CLOSED_STATUSES = new Set(["done", "cancelled", "agent_accepted"]);
// An issue is a C00 deploy issue only when its title or description says C00 (or cd-deploy) and deploy together; a plan for another environment is not.
const DEPLOY_SCOPE = /\bc00\b[^\n]{0,30}\bdeploy|\bdeploy\w*\b[^\n]{0,30}\bc00\b|\bcd-deploy\b/i;
const FULL_SHA_G = /\b[0-9a-f]{40}\b/gi;
// A target is stated, never guessed: the full SHA must directly follow a target word (`target commit`, `commit`, `C`, `deploy`, `of`, `C00`, ...).
// A SHA that follows a history word within 40 characters (previous, from, was, rollback, ...) is a reference, not the target.
const TARGET_LEAD = /(?:\btarget(?:\s+commit)?|\bcommit|\bsha|\bdeploy(?:ing|ment)?|\bof|\bc00|\bcd-deploy|\bC)[\s:=`]*$/i;
const HISTORY_WORD = /\b(?:previous|prior|prev|old|older|from|base|before|since|rollback|ancestor|last|was|supersed\w*)\b/i;
// An explicit target (`C = <sha>`, `target [commit] <sha>`, `deploy candidate <sha>`) beats an incidental commit mention (`merge commit <sha>`).
const EXPLICIT_LEAD = /(?:\bC|\b[Tt]arget(?:\s+commit)?|\bdeploy\s+candidate)[\s:=`*]*$/;
// An adoption issue only refers to a deploy that already happened; it is never a deploy plan. A readback step inside a plan is not an adoption.
const ADOPTION_TITLE = /\badoption\b/i;
const ADOPTION_NEAR = /\badoption\b/i;
// A SHA directly after the word deploy (`C00 deploy <sha>`) names the deployment itself, so a previous target elsewhere does not hide it.
const DIRECT_LEAD = /\bdeploy(?:ing|ment)?[\s:=`]*$/i;
const DEPLOY_ENV = "c00";
// The marker carries the deployment environment as a field, so each environment has its own notice per target (decision of 14 Dec 2026).
const SUPERSEDED_MARKER = (target) => `<!-- deploy-superseded env=${DEPLOY_ENV} sha=${target} -->`;
const RECONCILE_MAX_POSTS = 20;
const RECONCILE_MAX_PAGES = 20;

// The one target commit a C00 deploy issue states (see TARGET_LEAD / EXPLICIT_LEAD / HISTORY_WORD), from the title or the description.
// An explicit target wins over a commit mention. Once an explicit target is seen, an unclear one (two different, or one that is excluded)
// is never replaced by a merge commit; a unique direct `deploy <sha>` still counts when only a previous target was explicit. No target, an adoption issue, or no C00 deploy scope: null, and the issue is skipped.
export function deployTarget(issue) {
  const title = issue.title ?? "";
  const text = `${title}\n${issue.description ?? ""}`;
  if (TITLE.test(title) || ADOPTION_TITLE.test(title)) return null;
  const titleScoped = DEPLOY_SCOPE.test(title);
  const explicit = new Set();
  const incidental = new Set();
  const direct = new Set();
  let sawExplicit = false;
  for (const line of text.split("\n")) {
    // The deploy scope must come from the title or sit on the same line as the SHA; a C00 mention elsewhere does not scope a quoted SHA.
    if (!titleScoped && !DEPLOY_SCOPE.test(line)) continue;
    for (const match of line.matchAll(FULL_SHA_G)) {
      const before = line.slice(0, match.index);
      const near = before.slice(-40);
      const isExplicit = EXPLICIT_LEAD.test(before);
      if (isExplicit) sawExplicit = true;
      if (HISTORY_WORD.test(near) || ADOPTION_NEAR.test(near)) continue;
      if (isExplicit) explicit.add(match[0].toLowerCase());
      else if (TARGET_LEAD.test(before)) {
        incidental.add(match[0].toLowerCase());
        if (DIRECT_LEAD.test(before)) direct.add(match[0].toLowerCase());
      }
    }
  }
  // After an explicit target was seen only an explicit or a direct `deploy <sha>` one may win; a merge commit never does.
  const winners = !sawExplicit ? incidental : explicit.size ? explicit : direct;
  return winners.size === 1 ? [...winners][0] : null;
}

// deps: live (full SHA C00 runs), listOpen(status, offset) -> issue list page JSON, compare(target, live) -> {status, ahead_by, behind_by},
// comments(identifier) -> comment list JSON, notify({identifier, body}), dry. Never throws: a read error is logged as a warning and skipped.
export function reconcileSupersededDeployIssues({ live, listOpen, compare, comments, notify, dry = false }) {
  const out = { notified: [], planned: [], log: [] };
  const seen = new Set();
  const relations = new Map();
  let posts = 0;
  const handle = (issue) => {
    const target = deployTarget(issue);
    if (!target) return;
    if (!relations.has(target)) relations.set(target, compare(target, live));
    const rel = relations.get(target);
    if (!["identical", "ahead"].includes(rel?.status) || rel.behind_by !== 0) return;
    const marker = SUPERSEDED_MARKER(target);
    const list = JSON.parse(comments(issue.identifier));
    if ((Array.isArray(list) ? list : list.comments ?? []).some((c) => String(c.content ?? "").includes(marker))) return;
    if (posts >= RECONCILE_MAX_POSTS) {
      out.log.push(`post cap ${RECONCILE_MAX_POSTS} reached; ${issue.identifier} waits for the next run`);
      return;
    }
    const passed = rel.status === "identical" ? "the target itself" : `${rel.ahead_by} commits past the target`;
    const body = `${marker}\nC00 already runs \`${short(live)}\`, the target \`${short(target)}\` of this issue (${passed}), so this deploy is superseded. Owner or coordinator: reconcile this issue, close it if it is superseded, and lift any hold that waits on it. This notice changes no status.`;
    posts++;
    if (dry) {
      out.planned.push(issue.identifier);
      out.log.push(`dry run: would notify ${issue.identifier} (target ${short(target)}, live ${short(live)})`);
      return;
    }
    notify({ identifier: issue.identifier, body });
    out.notified.push(issue.identifier);
    out.log.push(`notified ${issue.identifier}: target ${short(target)} superseded by live ${short(live)}`);
  };
  for (const status of OPEN_STATUSES) {
    let offset = 0;
    try {
      for (let page = 0; page < RECONCILE_MAX_PAGES; page++) {
        const { issues, has_more: more } = JSON.parse(listOpen(status, offset));
        if (!Array.isArray(issues)) throw new Error("issue list output has no issues array");
        for (const issue of issues) {
          if (CLOSED_STATUSES.has(issue.status) || seen.has(issue.identifier)) continue;
          seen.add(issue.identifier);
          try {
            handle(issue);
          } catch (error) {
            out.log.push(`warning: skipped ${issue.identifier}: ${error.message}`);
          }
        }
        if (!more || issues.length === 0) break;
        offset += issues.length;
      }
    } catch (error) {
      out.log.push(`warning: could not list ${status} issues: ${error.message}`);
    }
  }
  return out;
}

const heldLocks = new Set();

export function withAdoptionLock(lockPath, fn) {
  const key = resolvePath(lockPath);
  if (heldLocks.has(key)) return null;
  const acquire = () => {
    const fd = openSync(key, "wx", 0o600);
    try {
      writeFileSync(fd, `${process.pid}\n`);
    } finally {
      closeSync(fd);
    }
  };
  try {
    acquire();
  } catch (error) {
    if (error.code !== "EEXIST") throw error;
    let ownerPid = 0;
    try {
      ownerPid = Number.parseInt(readFileSync(key, "utf8").trim(), 10);
    } catch {
      ownerPid = 0;
    }
    if (ownerPid > 0 && ownerPid !== process.pid) {
      try {
        process.kill(ownerPid, 0);
        return null;
      } catch (killErr) {
        if (killErr.code !== "ESRCH") return null;
      }
    } else if (ownerPid === process.pid) {
      return null;
    } else {
      return null;
    }
    try {
      unlinkSync(key);
      acquire();
    } catch {
      return null;
    }
  }
  heldLocks.add(key);
  try {
    return fn();
  } finally {
    heldLocks.delete(key);
    try {
      if (existsSync(key)) unlinkSync(key);
    } catch {
      // Best-effort cleanup of our lock file.
    }
  }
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
  const flagKindPattern = [...FLAG_KINDS].join("|");
  const flagTargetRe = new RegExp(`^\\+(?!\\+).*?(\\w+)\\.(?:Persistent)?Flags\\(\\)\\.(?:${flagKindPattern})(?:P|Var|VarP)?\\(`, "gm");
  const targets = [...diff.matchAll(flagTargetRe)].map((match) => match[1]);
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
    if (!declared && paths.has(path)) read(path);
    const source = Object.values(files).join("\n");
    const loopCommands = new Map([...source.matchAll(/\bfor\s+(?:\w+\s*,\s*)?(\w+)\s*:=\s*range\s+\[\]\*cobra\.Command\s*\{([^}]*)\}/g)]
      .map((match) => [match[1], [...match[2].matchAll(/\b(\w+)\b/g)].map((item) => item[1])]));
    const ctorNames = new Map();
    for (const fnMatch of source.matchAll(/\bfunc\s+(\w+)\s*\([^)]*\)\s*\*cobra\.Command\s*\{([\s\S]*?)\n\}/g)) {
      const ret = /\breturn\s+(\w+)\b/.exec(fnMatch[2])?.[1];
      if (ret) ctorNames.set(ret, fnMatch[1]);
    }
    const matchTarget = ctorNames.get(target) ?? target;
    for (const match of source.matchAll(/\b(\w+)\.AddCommand\(([^)]*)\)/g)) {
      const children = [...match[2].matchAll(/\b(\w+)\b/g)].map((item) => item[1]);
      if (children.some((child) => child === target || child === matchTarget || loopCommands.get(child)?.includes(target))) targets.push(match[1]);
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

function optArg(argv, name) {
  const at = argv.indexOf(`--${name}`);
  return at >= 0 && argv[at + 1] && !argv[at + 1].startsWith("--") ? argv[at + 1] : null;
}

function resolveProjectId(argv, env, multica) {
  const explicit = optArg(argv, "project") || env.ADOPTION_PROJECT_ID;
  if (explicit) return explicit;
  const projectTitle = optArg(argv, "project-title") || env.ADOPTION_PROJECT_TITLE || "Multica Sync";
  const raw = JSON.parse(multica("project", "list", "--output", "json"));
  const projects = Array.isArray(raw) ? raw : (raw.projects ?? []);
  const found = projects.find((p) => p.title === projectTitle);
  if (!found?.id) throw new Error(`missing --project and could not find project "${projectTitle}"`);
  return found.id;
}

function resolveAssigneeId(argv, env, multica, projectId) {
  const explicit = optArg(argv, "assignee-id") || env.ADOPTION_ASSIGNEE_ID;
  if (explicit) return explicit;
  const workflows = JSON.parse(multica("workflow", "list", "--output", "json"));
  const list = Array.isArray(workflows) ? workflows : (workflows.workflows ?? []);
  const wf = list.find((w) => Array.isArray(w.project_ids) && w.project_ids.includes(projectId)) ?? list.find((w) => w.is_default);
  for (const stepKey of ["in_progress", "todo"]) {
    const step = wf?.steps?.find((s) => s.status_key === stepKey);
    if (step?.handler?.type === "agent" && step.handler.id) return step.handler.id;
  }
  throw new Error("missing --assignee-id and could not resolve an agent handler from project workflow");
}

// Runs after C00's live SHA is read back healthy. Any failure is a warning: the adoption flow never depends on it.
function runReconcile({ repo, projectId, dry, env, multica }) {
  try {
    const live = gh("api", `repos/${repo}/commits/${liveShort(env)}`, "--jq", ".sha").trim();
    ready(live, env);
    const out = reconcileSupersededDeployIssues({
      live,
      dry,
      listOpen: (status, offset) => multica("issue", "list", "--project", projectId, "--status", status, "--limit", "100", "--offset", String(offset), "--output", "json"),
      compare: (target, head) => JSON.parse(gh("api", `repos/${repo}/compare/${target}...${head}`, "--jq", "{status,ahead_by,behind_by}")),
      comments: (identifier) => multica("issue", "comment", "list", identifier, "--full", "--compact", "--output", "json"),
      notify: ({ identifier, body }) => {
        const file = join(mkdtempSync(join(tmpdir(), "deploy-superseded-")), "comment.md");
        writeFileSync(file, body);
        multica("issue", "comment", "add", identifier, "--notify-only", "--content-file", file, "--allow-external-file", "--output", "table");
      },
    });
    for (const line of out.log) console.log(`reconcile: ${line}`);
  } catch (error) {
    console.log(`reconcile: warning: skipped superseded-deploy reconcile: ${error.message}`);
  }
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
    let eventPr = {};
    if (argv.includes("--event")) {
      try {
        eventPr = JSON.parse(readFileSync(arg(argv, "event"), "utf8")).pull_request ?? {};
      } catch {
        eventPr = {};
      }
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
    const meta = {
      title: eventPr.title ?? "",
      headRef: eventPr.head?.ref ?? "",
      commits: typeof eventPr.commits === "number" ? eventPr.commits : undefined,
    };
    const errors = checkAgentFacing(body, paths, meta);
    for (const error of errors) console.log(`::error::${error}`);
    if (errors.length === 0) console.log("Agent-facing field: ok");
    return errors.length === 0 ? 0 : 1;
  }
  if (mode === "daily") {
    const repo = arg(argv, "repo");
    const dry = argv.includes("--dry-run");
    const hostsRaw = optArg(argv, "hosts") || env.ADOPTION_HOSTS;
    const hosts = hostsRaw ? hostsRaw.split(",").map((h) => h.trim()).filter(Boolean) : HOSTS;
    const lockFile = optArg(argv, "lock-file") || env.ADOPTION_LOCK_FILE || join(tmpdir(), "agent-adoption-daily.lock");
    const reconcileScript = optArg(argv, "reconcile-script") || env.ADOPTION_RECONCILE_SCRIPT;
    const multica = (...args) => execFileSync(multicaExecutable(env), args, { encoding: "utf8", maxBuffer: 256 * 1024 * 1024 });
    const runOnce = () => {
      const projectId = resolveProjectId(argv, env, multica);
      const initialSha = optArg(argv, "initial-sha") || env.ADOPTION_INITIAL_SHA;
      // Runs before the adoption flow so a fail-closed adoption run cannot hide a superseded deploy issue; it never throws.
      runReconcile({ repo, projectId, dry, env, multica });
      const out = daily({
        liveShort: () => liveShort(env),
        resolve: (shortSha) => gh("api", `repos/${repo}/commits/${shortSha}`, "--jq", ".sha").trim(),
        list: (offset) => multica("issue", "list", "--project", projectId, "--sort", "created_at", "--direction", "desc", "--limit", "100", "--offset", String(offset), "--output", "json"),
        initial: () => initialSha ? gh("api", `repos/${repo}/commits/${initialSha}`, "--jq", ".sha").trim() : null,
        relation: (prev, next) => gh("api", `repos/${repo}/compare/${prev}...${next}`, "--jq", ".status").trim(),
        ready: (next) => ready(next, env),
        repo,
        hosts,
        collectPrs: (prev, next) => collectPrs(prev, next, repo),
        create: ({ title, body, dueDate }) => {
          if (dry) return `(dry run) ${title}\n${body}`;
          const assigneeId = resolveAssigneeId(argv, env, multica, projectId);
          const file = join(mkdtempSync(join(tmpdir(), "adoption-")), "body.md");
          writeFileSync(file, body);
          // Project, assignee and Readiness at creation (CHE-466).
          const created = multica("issue", "create", "--title", title, "--description-file", file, "--allow-external-file", "--due-date", dueDate,
            "--project", projectId, "--assignee-id", assigneeId, "--status", "todo",
            "--property", "Readiness=ready", "--output", "json");
          return JSON.parse(created).identifier;
        },
      });
      console.log(out.log);
      if (out.created) console.log(`opened ${out.created}`);
      if (reconcileScript) {
        const pyArgs = [reconcileScript, "--project", projectId, "--repo", repo];
        if (!dry && env.ADOPTION_RECONCILE_WRITE === "true") pyArgs.push("--write");
        const recOut = execFileSync("python3", pyArgs, { encoding: "utf8", env, maxBuffer: 64 * 1024 * 1024 });
        process.stdout.write(recOut);
      }
      return 0;
    };
    if (dry || argv.includes("--no-lock")) return runOnce();
    const result = withAdoptionLock(lockFile, runOnce);
    if (result === null) {
      console.log(`another agent-adoption daily run holds ${lockFile}; skipping duplicate run`);
      return 0;
    }
    return result;
  }
  console.error("usage: agent-adoption.mjs check --event <file> --files <list> [--body <file>] | daily --repo <owner/repo> [--project <id>] [--assignee-id <id>] [--initial-sha <sha>] [--hosts <csv>] [--lock-file <path>] [--reconcile-script <path>] [--dry-run]");
  return 2;
}

export const multicaExecutable = (env) => env.MULTICA_CLI_PATH || "multica";

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  process.exitCode = main(process.argv.slice(2), process.env);
}
