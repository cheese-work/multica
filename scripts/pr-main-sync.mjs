// Keeps open PR branches current with `main`: when a PR is behind, merge `main` into it with
// GitHub's update-branch (a merge commit, no rebase, no force-push).
// Usage: node scripts/pr-main-sync.mjs --repo owner/name [--base main] [--dry-run] [--pr 12,34] [--verified-drafts]  (--pr limits the run to those PRs)
// Safety: an issue with an active author run is skipped; every push is pinned to the PR head
// we read (`expected_head_sha`), so an author commit made in between is never overwritten and
// the call is rejected instead. A conflict pushes nothing, converts a ready PR back to draft (CHE-12788: a
// conflicting PR must not sit ready for review while agents resolve it) and opens one task for the PR author.
// Draft PRs (CHE-12779): skipped, except with --verified-drafts. Then a draft is synced only when it is behind, merges cleanly, is idle,
// links one issue, is not part of a stack, is not on a paused project, has no active run or hold, and a trusted
// lookup (scripts/security-gate/security_gate.py --exact-head, read-only) finds a signed cross-lab PASS for its exact head.
// Green CI, labels and PR prose never count. A draft's conflict opens no task. If the lookup is unavailable the drafts are skipped.
// Needs a token that can push to PR branches (GH_TOKEN = the ci-app-token App token, not the Actions token,
// or the new head would not start CI).
import { spawnSync } from "node:child_process";
import { pathToFileURL } from "node:url";

// Branch first (agent branches carry it), then title, then body.
export const issueIdOf = (pr) => {
  const m = [pr.head.ref, pr.title, pr.body].map((s) => /\bche-(\d+)/i.exec(s ?? "")).find(Boolean);
  return m && `CHE-${m[1]}`;
};

// The PR author is the agent named in `agent/<name>/...`; the issue assignee may be a reviewer or a human.
export const authorOf = (pr) => /^agent\/([^/]+)\//.exec(pr.head.ref)?.[1];

// The branch's agent; else the issue assignee as the responsible owner; else fail so the job goes red
// instead of leaving a task nobody owns.
export const taskOwner = (author, agents, issue) => {
  const owner = agents.find((a) => a.name === author)?.id ?? issue.assignee_id;
  if (!owner) throw new Error(`no owner for the conflict task: author ${author ?? "(not an agent branch)"}, issue has no assignee`);
  return owner;
};

// The issue identifiers the PR is linked to: the branch and title name it; the body is read only when they name none,
// because a body often cites related issues (Refs, Closes). Two different identifiers make the link ambiguous.
export const issueIdsOf = (pr) => {
  const ids = (texts) => [...new Set(texts.flatMap((s) => [...(s ?? "").matchAll(/\bche-(\d+)/gi)].map((m) => `CHE-${m[1]}`)))];
  const own = ids([pr.head.ref, pr.title]);
  return own.length ? own : ids([pr.body]);
};

// The trusted review lookup could not run (missing checkout, script error, bad output). Drafts are then skipped, not failed.
export class ReviewLookupUnavailable extends Error {}

// security_gate.py prints one JSON line. A PASS is `success` for this exact head with the gate's own `PASS on <head12>` text:
// the workflow's `security gate off` status is also `success` and must never read as a PASS.
export const parseGateOutput = (out, head) => {
  let v;
  try {
    v = JSON.parse(out.trim().split("\n").pop());
  } catch {
    throw new ReviewLookupUnavailable("trusted review lookup returned unreadable output");
  }
  const reason = String(v?.description ?? "");
  return { pass: v?.state === "success" && v.sha === head && reason.startsWith(`PASS on ${head.slice(0, 12)}`), sha: v?.sha, reason };
};

const HOLD_LABEL = /hold|do[- ]?not|paused|wip|blocked|supersed|stack/i;
const CLOSED_ISSUE = new Set(["done", "cancelled", "agent_accepted", "merged", "blocked", "need_decision", "backlog"]);
const PAUSED_PROJECT = new Set(["paused", "cancelled", "archived"]);
const QUIET_MS = 15 * 60 * 1000; // a draft touched more recently than this may be under active edit
const DRAFT_CHECKS = 5; // PASS lookups per run: each reads comments and a diff
const DRAFT_BUDGET_MS = 4 * 60 * 1000; // wall clock for the draft pass: about 5 s of CLI calls per linked issue, and the job has 10 min

// The App installation shares one API budget (CHE-4242): a run costs about one compare call per ready PR.
const rateLimited = (e) => /rate limit/i.test(e.message);

// Converts a PR to draft; a transient GitHub error gets two more tries. Throws the last error, naming the PR.
const DRAFT_TRIES = 3;
const convertToDraft = async (gh, pr, print) => {
  for (let i = 1; ; i++) {
    try {
      return await gh.convertToDraft(pr);
    } catch (e) {
      if (rateLimited(e) || i >= DRAFT_TRIES) throw new Error(`convert PR #${pr.number} to draft failed after ${i} ${i === 1 ? "try" : "tries"}: ${e.message}`);
      print(`#${pr.number}: convert to draft failed (${e.message}), retrying`);
    }
  }
};

export async function syncPrs({ gh, multica, repo, base, only, print = console.log, drafts }) {
  const failures = [];
  let all, prs;
  try {
    all = await gh.openPrs();
    prs = all.filter((p) => !only || only.includes(p.number));
    if (gh.remaining) {
      // Drafts cost up to three calls each (CHE-12779): compare, a mergeable warm-up and a mergeable read.
      const need = prs.filter((p) => !p.draft).length * 2 + (drafts ? prs.filter((p) => p.draft).length * 3 : 0) + 50;
      const left = await gh.remaining();
      if (left < need) return print(`skipped: low API budget (${left} left, need ${need})`);
    }
  } catch (e) {
    // CHE-9846: the budget can be spent before the first call; that is not a sync defect.
    if (rateLimited(e)) return print("stopped: API rate limit hit before the first PR; the next main push retries");
    throw e;
  }
  for (const pr of prs) {
    try {
      // Fork branches are not ours to push to; a PR with no linked issue cannot be checked for an active run.
      // A draft is synced on the first main-build run after it is marked ready (CHE-4963): keeps PR CI load down.
      if (pr.draft || pr.base.ref !== base || pr.head.repo?.full_name !== repo) continue;
      if (!(await gh.behindBy(pr.head.sha))) continue;
      const id = issueIdOf(pr);
      if (!id) {
        print(`#${pr.number}: skip, no linked issue`);
        continue;
      }
      if ((await multica.activeRuns(id)).length) {
        print(`#${pr.number}: skip, active run on ${id}`);
        continue;
      }
      const result = await gh.updateBranch(pr.number, pr.head.sha);
      print(`#${pr.number}: ${result}`);
      // A dry run reports the same split without writing: "would-conflict" opens (prints) the task it would create.
      if (result === "would-conflict") print(`#${pr.number}: would convert to draft`);
      if (result === "conflict") {
        // Draft first, and no task unless it worked: agents must never start resolving a PR that is still ready
        // for review. A failure is retried, then reported (the job goes red); the PR stays ready and conflicting, so
        // the next main push tries again.
        await convertToDraft(gh, pr, print);
        print(`#${pr.number}: converted to draft`);
      }
      if ((result === "conflict" || result === "would-conflict") && !(await multica.findConflictTask(pr.number))) await multica.createConflictTask(pr, id);
    } catch (e) {
      if (rateLimited(e)) return print(`#${pr.number}: stopped, API rate limit hit; the next main push retries`);
      print(`#${pr.number}: error ${e.message}`);
      failures.push(e);
    }
  }
  if (drafts && (await syncDrafts({ gh, multica, repo, base, prs, all, drafts, print, failures })) === "stop") return;
  if (failures.length) throw failures[0];
}

// CHE-12779: the narrow draft exception. Cheapest checks first; the PASS lookup is last and capped. Never opens a conflict task.
// Pass 1 filters on what the list already says plus one compare call. GitHub computes `mergeable` lazily and a main push voids it,
// so pass 1 also asks for it (warm) and pass 2 reads it after the other drafts were warmed, not 6 s per draft in a row.
async function syncDrafts({ gh, multica, repo, base, prs, all, drafts, print, failures }) {
  const now = drafts.now?.() ?? Date.now();
  const maxChecks = drafts.maxChecks ?? DRAFT_CHECKS;
  const quietMs = drafts.quietMs ?? QUIET_MS;
  const clock = drafts.clock ?? Date.now;
  const startedAt = clock();
  const overBudget = () => clock() - startedAt > (drafts.budgetMs ?? DRAFT_BUDGET_MS);
  const parents = new Set(all.map((p) => p.base.ref)); // a branch some other open PR is based on: a stack parent
  const perIssue = new Map();
  for (const p of all) for (const id of issueIdsOf(p)) perIssue.set(id, (perIssue.get(id) ?? 0) + 1);
  const list = prs.filter((p) => p.draft);
  const tally = { synced: 0, skipped: 0, unchecked: 0 };
  const skip = (n, why) => {
    tally.skipped++;
    print(`#${n}: skip draft, ${why}`);
  };
  const stopped = (e, n) => {
    if (!rateLimited(e)) return false;
    print(`#${n}: stopped, API rate limit hit; the next main push retries`);
    return true;
  };
  const candidates = [];
  for (const [i, pr] of list.entries()) {
    if (overBudget()) {
      print("draft time cap reached; the next main push continues");
      tally.unchecked = list.length - i;
      break;
    }
    try {
      if (pr.base.ref !== base || pr.head.repo?.full_name !== repo) continue;
      const labels = (pr.labels ?? []).map((l) => l.name ?? l);
      const touched = Date.parse(pr.updated_at);
      const ids = issueIdsOf(pr);
      const why = labels.some((l) => HOLD_LABEL.test(l)) ? "hold label"
        : Number.isNaN(touched) ? "activity time unknown"
        : now - touched < quietMs ? "edited recently, may be under active edit"
        : ids.length !== 1 ? (ids.length ? `ambiguous issue links (${ids.join(", ")})` : "no linked issue")
        : perIssue.get(ids[0]) > 1 ? `another open PR links ${ids[0]} (superseded or ambiguous)`
        : parents.has(pr.head.ref) ? "stack parent: another open PR is based on this branch"
        : undefined;
      if (why) {
        skip(pr.number, why);
        continue;
      }
      if (!(await gh.behindBy(pr.head.sha))) continue;
      candidates.push({ pr, id: ids[0] });
    } catch (e) {
      if (stopped(e, pr.number)) return "stop";
      skip(pr.number, `error ${e.message}`);
    }
  }
  try {
    for (const { pr } of candidates) await gh.warmMergeable?.(pr.number);
  } catch (e) {
    if (stopped(e, "-")) return "stop";
  }
  let checks = 0;
  for (const [i, { pr, id }] of candidates.entries()) {
    if (overBudget()) {
      print("draft time cap reached; the next main push continues");
      tally.unchecked += candidates.length - i;
      break;
    }
    try {
      if ((await gh.mergeable(pr.number)) !== true) {
        skip(pr.number, "not known to merge cleanly");
        continue;
      }
      const state = await multica.issueState(id);
      if (!state || CLOSED_ISSUE.has(state.status) || !state.projectStatus || PAUSED_PROJECT.has(state.projectStatus)) {
        skip(pr.number, `${id} is ${state?.status ?? "unreadable"}, project ${state?.projectStatus ?? "unreadable"}`);
        continue;
      }
      if ((await multica.activeRuns(id)).length) {
        skip(pr.number, `active run on ${id}`);
        continue;
      }
      if (checks >= maxChecks) {
        print(`draft check cap reached (${maxChecks}); the next main push continues`);
        tally.unchecked += candidates.length - i;
        break;
      }
      checks++;
      let review;
      try {
        review = await drafts.review.passOnHead(pr);
      } catch (e) {
        if (!(e instanceof ReviewLookupUnavailable)) throw e;
        print(`#${pr.number}: skip draft, trusted review lookup unavailable (${e.message}); remaining drafts not checked`);
        tally.skipped++;
        tally.unchecked += candidates.length - i - 1;
        break;
      }
      if (review?.sha && review.sha !== pr.head.sha) {
        skip(pr.number, `PASS is for ${review.sha.slice(0, 12)}, head is ${pr.head.sha.slice(0, 12)}`);
        continue;
      }
      if (review?.pass !== true) {
        skip(pr.number, `no PASS on the current head (${review?.reason ?? "unknown"})`);
        continue;
      }
      const result = await gh.updateBranch(pr.number, pr.head.sha);
      print(`#${pr.number}: ${result} (draft, ${review.reason})`);
      if (result === "merged" || result === "would-merge") tally.synced++;
    } catch (e) {
      if (stopped(e, pr.number)) return "stop";
      // A failed read skips the draft; only a failed write is a sync defect.
      if (/update-branch/.test(e.message)) failures.push(e);
      skip(pr.number, `error ${e.message}`);
    }
  }
  print(`drafts: ${list.length} open, ${candidates.length} behind and linked once, ${tally.synced} synced, ${tally.skipped} skipped, ${checks} PASS lookups, ${tally.unchecked} not read after a stop`);
}

const run = (cmd, args, input) => {
  const r = spawnSync(cmd, args, { input, encoding: "utf8", maxBuffer: 1 << 28 });
  return { ok: r.status === 0, out: r.stdout, err: `${r.stderr}${r.stdout}` };
};
const must = (cmd, args, input) => {
  const r = run(cmd, args, input);
  if (!r.ok) throw new Error(`${cmd} ${args.slice(0, 3).join(" ")} failed: ${r.err}`);
  return r.out;
};

// GitHub computes `mergeable` (the PR merges into base without conflict, the same condition update-branch needs) lazily.
export const mergeOutcome = (mergeable) => {
  if (mergeable === null || mergeable === undefined) throw new Error("mergeable not computed yet");
  return mergeable ? "would-merge" : "would-conflict";
};

// Active-run check and conflict tasks need the multica CLI and a token. Without them the run fails closed (dry run too):
// a sync with no active-run check could merge main under an author's running agent.
export const requireMultica = (env = process.env, probe = () => spawnSync("multica", ["--version"])) => {
  if (!env.MULTICA_TOKEN) throw new Error("MULTICA_TOKEN is not set: the active-run check and conflict tasks need it");
  if (probe().error) throw new Error("multica CLI not found on PATH: the active-run check and conflict tasks need it");
};

export const taskTitle = (n) => `main-sync conflict: PR #${n}`;

// GitHub refuses update-branch for a stacked PR (its base is another PR branch): nothing to sync, not a failure (CHE-9846).
export const classifyUpdateError = (err) => {
  if (/stacked PR/i.test(err)) return "stacked";
  if (/merge conflict/i.test(err)) return "conflict";
  if (/expected head sha|head ref/i.test(err)) return "moved";
};

// GitHub has no REST endpoint to convert a PR to draft; GraphQL does (the same call as `gh pr ready --undo`).
// Needs the PR's node id, which the open-PR list already carries.
export const draftMutation = "mutation($id: ID!) { convertPullRequestToDraft(input: {pullRequestId: $id}) { pullRequest { id isDraft } } }";

// First read starts GitHub's computation and returns null: retry a few times, 2 s apart. Still null: unknown.
const readMergeable = (repo, number, retries = 3) => {
  for (let i = 0; ; i++) {
    const v = must("gh", ["api", `repos/${repo}/pulls/${number}`, "--jq", ".mergeable"]).trim();
    if (v !== "null") return v === "true";
    if (i >= retries) return null;
    Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, 2000);
  }
};

export const ghFor = (repo, base, dryRun) => ({
  convertToDraft: async (pr) => {
    if (dryRun) return;
    const r = run("gh", ["api", "graphql", "-f", `query=${draftMutation}`, "-f", `id=${pr.node_id}`, "--jq", ".data.convertPullRequestToDraft.pullRequest.isDraft"]);
    if (!r.ok || r.out.trim() !== "true") throw new Error(`graphql convertPullRequestToDraft failed: ${r.err}`);
  },
  remaining: async () => Number(must("gh", ["api", "rate_limit", "--jq", ".resources.core.remaining"])),
  openPrs: async () => must("gh", ["api", "--paginate", `repos/${repo}/pulls?state=open&per_page=100`, "--jq", ".[] | @json"]).split("\n").filter(Boolean).map((l) => JSON.parse(l)),
  warmMergeable: async (number) => void must("gh", ["api", `repos/${repo}/pulls/${number}`, "--jq", ".mergeable"]),
  mergeable: async (number) => readMergeable(repo, number, 1),
  behindBy: async (sha) => Number(must("gh", ["api", `repos/${repo}/compare/${base}...${sha}`, "--jq", ".behind_by"])),
  updateBranch: async (number, expectedHeadSha) => {
    if (dryRun) return mergeOutcome(readMergeable(repo, number));
    const r = run("gh", ["api", "-X", "PUT", `repos/${repo}/pulls/${number}/update-branch`, "-f", `expected_head_sha=${expectedHeadSha}`]);
    if (r.ok) return "merged";
    const outcome = classifyUpdateError(r.err);
    if (outcome) return outcome;
    throw new Error(`update-branch PR #${number} failed: ${r.err}`);
  },
});

export const multicaCli = (repo, dryRun, projects = new Map()) => ({
  activeRuns: async (id) => JSON.parse(must("multica", ["issue", "runs", id, "--active", "--output", "json"])),
  // The issue's status and its project's status; "none" for an issue with no project. An unreadable one throws.
  issueState: async (id) => {
    const issue = JSON.parse(must("multica", ["issue", "get", id, "--output", "json"]));
    if (!issue.project_id) return { status: issue.status, projectStatus: "none" };
    if (!projects.has(issue.project_id)) {
      const project = JSON.parse(must("multica", ["project", "get", issue.project_id, "--output", "json"]));
      projects.set(issue.project_id, project.archived_at ? "archived" : project.status);
    }
    return { status: issue.status, projectStatus: projects.get(issue.project_id) };
  },
  // Closed tasks do not count: search hides done and cancelled issues by default.
  findConflictTask: async (n) =>
    JSON.parse(must("multica", ["issue", "search", taskTitle(n), "--output", "json"])).issues.find((i) => i.title === taskTitle(n)),
  createConflictTask: async (pr, id) => {
    if (dryRun) return console.log(`#${pr.number}: would open "${taskTitle(pr.number)}" under ${id}`);
    const issue = JSON.parse(must("multica", ["issue", "get", id, "--output", "json"]));
    const agents = JSON.parse(must("multica", ["agent", "list", "--output", "json"]));
    const owner = taskOwner(authorOf(pr), Array.isArray(agents) ? agents : agents.agents, issue);
    const body = `PR https://github.com/${repo}/pull/${pr.number} (${id}) conflicts with the base branch. Merge the base branch into \`${pr.head.ref}\`, resolve the conflict, push. Nothing was pushed by the sync job.`;
    must("multica", ["issue", "create", "--title", taskTitle(pr.number), "--parent", issue.id, "--assignee-id", owner,
      ...(issue.project_id ? ["--project", issue.project_id] : []), "--status", "todo", "--description-stdin"], body);
  },
});

// Trusted review lookup (CHE-12779): the security gate's own read-only evaluator, in exact-head mode, run from this checkout of
// the default branch. It reads the PR's comments, keeps only verdicts signed by registered workspace bots, applies the
// cross-lab signer rules (RGS-1) and the secret scan, and prints one JSON line; nothing is posted. Needs `python3`, `gh`
// and `git` on PATH and a checkout with full history (the PR diff needs the merge base).
const lastLine = (t) => t.trim().split("\n").pop().slice(0, 200); // a traceback's last line names the cause
export const gateReview = (repo, base) => ({
  passOnHead: async (pr) => {
    const pull = JSON.parse(must("gh", ["api", `repos/${repo}/pulls/${pr.number}`]));
    if (pull.head.sha !== pr.head.sha) return { pass: false, sha: pull.head.sha, reason: "head moved since the list was read" };
    const fetched = run("git", ["fetch", "--no-tags", "--quiet", "origin", pull.base.sha, `+refs/pull/${pr.number}/head`]);
    if (!fetched.ok) throw new ReviewLookupUnavailable(`git fetch of PR #${pr.number} failed: ${lastLine(fetched.err)}`);
    const r = run("python3", ["scripts/security-gate/security_gate.py", "--repo", ".", "--github", repo, "--pr", String(pr.number),
      "--default-branch", base, "--exact-head"]);
    if (!r.ok) throw new ReviewLookupUnavailable(`scripts/security-gate/security_gate.py failed: ${lastLine(r.err)}`);
    return parseGateOutput(r.out, pr.head.sha);
  },
});

if (import.meta.url === pathToFileURL(process.argv[1] ?? "").href) {
  const arg = (k, d) => (process.argv.includes(k) ? process.argv[process.argv.indexOf(k) + 1] : d);
  const repo = arg("--repo");
  const base = arg("--base", "main");
  const dryRun = process.argv.includes("--dry-run");
  const only = arg("--pr")?.split(",").map(Number);
  requireMultica();
  const drafts = process.argv.includes("--verified-drafts") ? { review: gateReview(repo, base) } : undefined;
  await syncPrs({ gh: ghFor(repo, base, dryRun), multica: multicaCli(repo, dryRun), repo, base, only, drafts });
}
