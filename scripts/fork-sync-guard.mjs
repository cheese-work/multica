import { execFileSync } from "node:child_process";
import { readFileSync } from "node:fs";
import { posix } from "node:path";
import { pathToFileURL } from "node:url";

export function isUpstreamSync({ title = "", headRef = "", changes = [] }) {
  return headRef.startsWith("upstream-sync/")
    || /\b(?:sync|merge)\s+(?:with\s+)?upstream\b/i.test(title)
    || changes.some((change) => change.path === "UPSTREAM_VERSION" || change.previousPath === "UPSTREAM_VERSION");
}

export function sourcePaths(ledger) {
  const sources = [];
  for (const line of ledger.split("\n")) {
    const feature = /^\|\s*([A-Z]\d+)\s/.exec(line)?.[1];
    const source = line.split("Source:")[1];
    if (!feature || !source) continue;
    let directory = ".";
    for (const match of source.matchAll(/`([^`]+)`/g)) {
      const path = match[1].includes("/") ? match[1] : posix.join(directory, match[1]);
      directory = path.endsWith("/") ? path.slice(0, -1) : posix.dirname(path);
      const escaped = path.replace(/[.+?^${}()|[\]\\]/g, "\\$&").replaceAll("*", "[^/]*");
      sources.push({ feature, entry: match[1], pattern: new RegExp(`^${escaped}${path.endsWith("/") ? ".*" : ""}$`) });
    }
  }
  if (sources.length === 0) throw new Error("No Source paths found in the base fork feature ledger");
  return sources;
}

// Body lines outside HTML comments and code fences: quoted, fenced or commented examples never count.
function* bodyLines(body) {
  let fence = null;
  for (const line of body.replace(/\r\n?/g, "\n").replace(/<!--[\s\S]*?(-->|$)/g, "").split("\n")) {
    if (fence) {
      const close = /^ {0,3}(`{3,}|~{3,})\s*$/.exec(line);
      if (close && close[1][0] === fence[0] && close[1].length >= fence.length) fence = null;
      continue;
    }
    const open = /^ {0,3}(`{3,}|~{3,})/.exec(line);
    if (open) {
      fence = open[1];
      continue;
    }
    if (/^ {0,3}>/.test(line)) continue;
    yield line;
  }
}

function portedPaths(body, headFiles) {
  const ports = new Set();
  const files = new Set(headFiles);
  for (const line of bodyLines(body)) {
    const port = /^ {0,3}(?:[-*] )?Ported:\s+`?([^`\s]+)`?\s+->\s+`?([^`\s]+)`?\s*$/.exec(line);
    if (port && port[1] !== port[2] && files.has(port[2])) ports.add(port[1]);
  }
  return ports;
}

export const OVERLAP_LEDGER = "docs/fork/UPSTREAM-OVERLAP.md";

const DISPOSITION_HEADING = /^ {0,3}(#{2,4})\s+(?:upstream\s+)?overlap(?:\s+(?:disposition|decisions?|table))?\s*#*\s*$/i;
const DISPOSITION_DECISION = /\b(?:keep\s+fork|adopt\s+upstream|coexist)\b/i;
const COEXIST = /\bcoexist\b/i;
const FOLLOW_UP = /\b[A-Z][A-Z0-9]*-\d+\b|https?:\/\/|(?<![\w&])#\d+\b/;
const NO_OVERLAPS = /none\s*\(no new overlaps\)/i;

// The text of the PR body's `## Upstream Overlap Disposition` section (or `## Overlap`, `## Upstream Overlap`), or null.
function dispositionSection(body) {
  let level = 0;
  const lines = [];
  for (const line of bodyLines(body)) {
    const heading = /^ {0,3}(#{1,6})\s/.exec(line);
    if (level && heading && heading[1].length <= level) break;
    if (level) lines.push(line);
    else {
      const match = DISPOSITION_HEADING.exec(line);
      if (match) level = match[1].length;
    }
  }
  return level ? lines : null;
}

// Decision items of a disposition section: one per bullet, table body row or plain line. Blank lines, `Ported:` lines, the
// table header row (with or without outer pipes) and the `---` separator row are scaffolding. A bullet or table row always
// starts a new item; only an indented plain line continues the item above it.
function dispositionItems(lines) {
  const items = [];
  const isSeparator = (line) => /^\s*\|?\s*:?-{2,}:?\s*(?:\|\s*:?-{2,}:?\s*)*\|?\s*$/.test(line);
  lines.forEach((line, index) => {
    if (!line.trim() || isSeparator(line) || /^\s*(?:[-*+] )?Ported:/.test(line)) return;
    if (line.includes("|") && isSeparator(lines[index + 1] ?? "")) return;
    const starts = /^\s*(?:[-*+]|\d+[.)])\s/.test(line) || line.includes("|");
    if (!starts && /^\s{2,}\S/.test(line) && items.length) items[items.length - 1] += ` ${line.trim()}`;
    else items.push(line.trim());
  });
  return items;
}

const FOOTER = /^(?:closes|fixes|resolves|refs?|issue|agent|changelog|requested by)\b/i;
// A field value that says the audit is unfinished is not a check or a result. Negated phrases ("not yet run") always count;
// bare status words (pending, TBD) count outside code spans and quotes, and in a value that is only a status, but not in a Check that is a bare command, so a
// literal search term such as `git grep -n pending` stays valid.
const NEGATION = /\bnot\s+(?:yet\s+)?(?:run|done|started|checked|verified|available|completed|finished)\b|\bnot\s+yet\b|\bnever\s+run\b|\bno\s+audit\b/i;
const STATUS = /\b(?:tbd|todo|to\s+do|n\/a|na|pending|unknown|unfinished|wip|later|skipped|fill\s+in|placeholder|in\s+progress)\b/i;

const WHOLE_STATUS = new RegExp(`^(?:${STATUS.source}|${NEGATION.source})$`, "i");

// A value that is only a status (even in backticks, quotes or bold) is unfinished. Otherwise a status outside code spans and
// quotes is unfinished too; a Check that is a bare command is exempt, so its arguments stay literal search terms.
function unfinished(value, { command = false } = {}) {
  const plain = value.replace(/[`"'*_~]/g, "").replace(/[\s.,;:!()[\]-]+/g, " ").trim();
  if (WHOLE_STATUS.test(plain)) return true;
  const outside = value.replace(/`[^`]*`|"[^"]*"|'[^']*'/g, " ");
  if (NEGATION.test(outside)) return true;
  if (command && /^\s*(?:git|rg|grep|egrep|ag|find|diff|gh|node|jq|ls|cat|sed|awk)\s/.test(value)) return false;
  return STATUS.test(outside);
}

const strip = (item) => item.replace(/^[-*+|\s]+|^\d+[.)]\s+/, "").replace(/[|\s]+$/, "");
const isOverlapItem = (item) => /^\s*(?:[-*+]|\d+[.)])\s/.test(item) || item.includes("|") || DISPOSITION_DECISION.test(item) || /^[A-Z]\d+\b/.test(strip(item));

// The `Check:` and `Result:` fields of a `None (no new overlaps)` claim (CHE-12177 decision: separate fields). A field is a
// line (bullet or table row) that starts with its label, or a label inside the None line. Returns the two values, or null.
function noneFields(items) {
  const fields = {};
  for (const item of items) {
    for (const segment of strip(item).split(/\s+(?=(?:check|result)\s*[:|])/i)) {
      const field = /^(check|result)\s*[:|]\s*(.*)$/is.exec(segment);
      if (field) fields[field[1].toLowerCase()] ??= field[2].replace(/[|\s]+$/, "");
    }
  }
  return fields;
}

const realWords = (text) => (text.match(/[A-Za-z0-9_]{2,}/g) ?? []).length;

function pinMatches(pin, upstreamVersion, upstreamSha) {
  const version = upstreamVersion.replaceAll(".", "\\.");
  if (new RegExp(`(?<![\\w.])v?${version}(?!\\.?\\d)`).test(pin)) return true;
  return Boolean(upstreamSha) && (pin.match(/\b[0-9a-f]{10,40}\b/g) ?? []).some((sha) => upstreamSha.startsWith(sha));
}

function overlapViolations({ changes, body = "", upstreamVersion, upstreamSha, overlap }) {
  const violations = [];
  const touched = changes.some((change) => change.path === OVERLAP_LEDGER && !change.status.startsWith("D"));
  if (!touched) {
    violations.push(`${OVERLAP_LEDGER} was not updated: an upstream sync PR must refresh the overlap ledger (docs/fork/PROCESS.md, Ledger refresh)`);
  }
  if (touched && !upstreamVersion) {
    violations.push("UPSTREAM_VERSION is missing at the PR head: cannot check the overlap ledger pin");
  } else if (touched) {
    // Only the newest refresh counts: the first bullet of the intro above the first "##" heading. An older refresh or a
    // later TODO naming the target version does not pin it.
    const intro = (overlap ?? "").split(/^## /m)[0].split("\n");
    const first = intro.findIndex((line) => /^\s*[-*]\s/.test(line));
    const rest = first === -1 ? [] : intro.slice(first + 1);
    const end = rest.findIndex((line) => /^\s*[-*]\s|^\s*$/.test(line));
    const bullet = first === -1 ? "" : [intro[first], ...(end === -1 ? rest : rest.slice(0, end))].join("\n");
    if (!pinMatches(bullet, upstreamVersion, upstreamSha)) {
      violations.push(`${OVERLAP_LEDGER} newest refresh (the first bullet above the first "##" heading) does not reference the target UPSTREAM_VERSION ${upstreamVersion}: name v${upstreamVersion} or the upstream tag commit SHA in that bullet`);
    }
  }
  const section = dispositionSection(body ?? "");
  if (section === null) {
    violations.push("PR body has no '## Upstream Overlap Disposition' section: list each overlap decision (Keep fork / Adopt upstream / Coexist with follow-up) or write 'None (no new overlaps)' with evidence");
    return violations;
  }
  const items = dispositionItems(section);
  if (items.some((item) => NO_OVERLAPS.test(item))) {
    const fieldItem = (item) => /^(?:check|result)\s*[:|]/i.test(strip(item));
    const others = items.filter((item) => !NO_OVERLAPS.test(item) && !fieldItem(item) && !FOOTER.test(strip(item)));
    const overlap = others.find(isOverlapItem);
    const { check, result } = noneFields(items);
    if (overlap) {
      violations.push(`'None (no new overlaps)' cannot be mixed with overlap items: ${overlap.slice(0, 80)}`);
    }
    if (!check || unfinished(check, { command: true }) || realWords(check) < 2) {
      violations.push("'None (no new overlaps)' needs a 'Check:' field with the search you ran (for example the git grep against the upstream tag); an empty, unfinished or placeholder value does not count");
    }
    if (!result || unfinished(result) || realWords(result) < 1 || result === check) {
      violations.push("'None (no new overlaps)' needs a 'Result:' field with the completed outcome of that check; an empty, unfinished or placeholder value does not count");
    }
    return violations;
  }
  if (items.length === 0) {
    violations.push("'## Upstream Overlap Disposition' lists no decision: use Keep fork / Adopt upstream / Coexist with follow-up per overlap, or 'None (no new overlaps)' with evidence");
  }
  for (const item of items) {
    if (!DISPOSITION_DECISION.test(item)) {
      violations.push(`Upstream Overlap Disposition item has no decision (Keep fork / Adopt upstream / Coexist with follow-up): ${item.slice(0, 80)}`);
    } else if (COEXIST.test(item) && !FOLLOW_UP.test(item)) {
      violations.push(`Upstream Overlap Disposition item says Coexist without a follow-up issue or link: ${item.slice(0, 80)}`);
    }
  }
  return violations;
}

export function checkForkSync(input) {
  if (!isUpstreamSync(input)) return { sync: false, violations: [] };
  const sources = sourcePaths(input.ledger);
  const ports = portedPaths(input.body ?? "", input.headFiles);
  const forkTests = new Set(input.forkTests);
  const violations = [];
  for (const change of input.changes) {
    const lostPath = change.status === "D" ? change.path : change.status.startsWith("R") ? change.previousPath : null;
    if (!lostPath || ports.has(lostPath)) continue;
    const features = [...new Set(sources.filter((source) => source.pattern.test(lostPath)).map((source) => source.feature))];
    const owners = [...features, ...(forkTests.has(lostPath) ? ["fork-authored test"] : [])];
    if (owners.length) violations.push(`${owners.join(", ")}: ${lostPath} was ${change.status === "D" ? "deleted" : `renamed to ${change.path}`}`);
  }
  violations.push(...overlapViolations(input));
  return { sync: true, violations };
}

const UPSTREAM_URL = "https://github.com/multica-ai/multica.git";

// The commit of the target upstream tag, or null when the tag cannot be resolved: then only the version pins the ledger.
function upstreamCommit(git, version, upstreamUrl) {
  if (!/^\d+\.\d+\.\d+$/.test(version)) return null;
  const tag = `refs/tags/v${version}`;
  const resolve = () => git("rev-parse", "--verify", `${tag}^{commit}`).trim();
  try {
    return resolve();
  } catch {
    try {
      git("fetch", "--no-tags", upstreamUrl, `${tag}:${tag}`);
      return resolve();
    } catch {
      return null;
    }
  }
}

export function collectForkSync(pullRequest, cwd = process.cwd(), upstreamUrl = UPSTREAM_URL) {
  const git = (...args) => execFileSync("git", args, { cwd, encoding: "utf8", stdio: ["ignore", "pipe", "pipe"], maxBuffer: 64 * 1024 * 1024 });
  const base = pullRequest.base.sha;
  const head = pullRequest.head.sha;
  if (![base, head].every((sha) => /^[a-f0-9]{40}$/.test(sha))) throw new Error("Expected full PR base and head SHAs");
  const fields = git("diff", "--find-renames", "--name-status", "-z", `${base}...${head}`).split("\0");
  const changes = [];
  while (fields[0]) {
    const status = fields.shift();
    const path = fields.shift();
    changes.push(status.startsWith("R") || status.startsWith("C")
      ? { status, previousPath: path, path: fields.shift() }
      : { status, path });
  }
  const input = { title: pullRequest.title, body: pullRequest.body, headRef: pullRequest.head.ref, changes };
  if (!isUpstreamSync(input)) return input;
  const show = (ref, path) => {
    try {
      return git("show", `${ref}:${path}`);
    } catch {
      return null;
    }
  };
  const version = git("show", `${base}:UPSTREAM_VERSION`).trim();
  if (!/^\d+\.\d+\.\d+$/.test(version)) throw new Error("Invalid base UPSTREAM_VERSION; cannot identify fork-authored tests");
  const upstream = `refs/tags/v${version}`;
  try {
    git("rev-parse", "--verify", `${upstream}^{commit}`);
  } catch {
    // Read-only: origin may lack the upstream release tag, and pushing it would start a release run (CHE-6097).
    try {
      git("fetch", "--no-tags", upstreamUrl, `${upstream}:${upstream}`);
    } catch (error) {
      throw new Error(`Could not fetch upstream tag v${version} from ${upstreamUrl}: ${error.stderr?.trim() || error.message}`);
    }
  }
  const upstreamVersion = show(head, "UPSTREAM_VERSION")?.trim() ?? "";
  return {
    ...input,
    upstreamVersion,
    upstreamSha: upstreamCommit(git, upstreamVersion, upstreamUrl),
    overlap: show(head, OVERLAP_LEDGER),
    ledger: git("show", `${base}:docs/fork/FORK-FEATURES.md`),
    forkTests: git("diff", "--no-renames", "--name-only", "--diff-filter=AM", "-z", upstream, base).split("\0")
      .filter((path) => /[._-](?:test|spec)\.[^/]+$|(?:^|\/)test_[^/]+\.py$/.test(path)),
    headFiles: git("ls-tree", "-r", "--name-only", "-z", head).split("\0").filter(Boolean),
  };
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  try {
    const event = JSON.parse(readFileSync(process.env.GITHUB_EVENT_PATH, "utf8"));
    const result = checkForkSync(collectForkSync(event.pull_request));
    if (result.violations.length) {
      console.error(`Fork sync guard FAILED:\n${result.violations.join("\n")}\nFor lost fork files, add one Ported: <old path> -> <new path> line per file to the PR body; each destination must exist at the PR head. For overlap findings, refresh ${OVERLAP_LEDGER} (pin the target version) and add an "## Upstream Overlap Disposition" section to the PR body.`);
      process.exitCode = 1;
    } else {
      console.log(result.sync ? "Fork sync guard PASSED: no unacknowledged fork file losses and the overlap ledger is refreshed." : "Not an upstream sync PR; guard not applicable.");
    }
  } catch (error) {
    console.error(`Fork sync guard could not verify the PR: ${error.message}`);
    process.exitCode = 1;
  }
}
