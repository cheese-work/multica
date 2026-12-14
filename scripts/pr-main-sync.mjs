// Keeps open PR branches current with `main`: when a PR is behind, merge `main` into it with
// GitHub's update-branch (a merge commit, no rebase, no force-push).
// Usage: node scripts/pr-main-sync.mjs --repo owner/name [--base main] [--dry-run] [--pr 12,34]  (--pr limits the run to those PRs)
// Safety: an issue with an active author run is skipped; every push is pinned to the PR head
// we read (`expected_head_sha`), so an author commit made in between is never overwritten and
// the call is rejected instead. A conflict pushes nothing, converts the PR back to draft (CHE-12788: a
// conflicting PR must not sit ready for review while agents resolve it) and opens one task for the PR author.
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

// The App installation shares one API budget (CHE-4242): a run costs about one compare call per ready PR.
const rateLimited = (e) => /rate limit/i.test(e.message);

export async function syncPrs({ gh, multica, repo, base, only, print = console.log }) {
  const failures = [];
  let prs;
  try {
    prs = (await gh.openPrs()).filter((p) => !only || only.includes(p.number));
    if (gh.remaining) {
      const need = prs.filter((p) => !p.draft).length * 2 + 50;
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
      let draftError;
      if (result === "conflict") {
        // Draft first so the PR leaves review before an agent starts on the conflict; a failed conversion
        // must not stop the task, so the author still hears about the conflict, and the run reports it at the end.
        try {
          await gh.convertToDraft(pr);
          print(`#${pr.number}: converted to draft`);
        } catch (e) {
          draftError = new Error(`convert PR #${pr.number} to draft failed: ${e.message}`);
        }
      }
      if ((result === "conflict" || result === "would-conflict") && !(await multica.findConflictTask(pr.number))) await multica.createConflictTask(pr, id);
      if (draftError) throw draftError;
    } catch (e) {
      if (rateLimited(e)) return print(`#${pr.number}: stopped, API rate limit hit; the next main push retries`);
      print(`#${pr.number}: error ${e.message}`);
      failures.push(e);
    }
  }
  if (failures.length) throw failures[0];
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

export const ghFor = (repo, base, dryRun) => ({
  convertToDraft: async (pr) => {
    if (dryRun) return;
    const r = run("gh", ["api", "graphql", "-f", `query=${draftMutation}`, "-f", `id=${pr.node_id}`, "--jq", ".data.convertPullRequestToDraft.pullRequest.isDraft"]);
    if (!r.ok || r.out.trim() !== "true") throw new Error(`graphql convertPullRequestToDraft failed: ${r.err}`);
  },
  remaining: async () => Number(must("gh", ["api", "rate_limit", "--jq", ".resources.core.remaining"])),
  openPrs: async () => must("gh", ["api", "--paginate", `repos/${repo}/pulls?state=open&per_page=100`, "--jq", ".[] | @json"]).split("\n").filter(Boolean).map((l) => JSON.parse(l)),
  behindBy: async (sha) => Number(must("gh", ["api", `repos/${repo}/compare/${base}...${sha}`, "--jq", ".behind_by"])),
  updateBranch: async (number, expectedHeadSha) => {
    if (dryRun) {
      // First read starts the computation and returns null: retry a few times, 2 s apart.
      for (let i = 0; ; i++) {
        const v = must("gh", ["api", `repos/${repo}/pulls/${number}`, "--jq", ".mergeable"]).trim();
        try {
          return mergeOutcome(v === "null" ? null : v === "true");
        } catch (e) {
          if (i >= 3) throw e;
          Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, 2000);
        }
      }
    }
    const r = run("gh", ["api", "-X", "PUT", `repos/${repo}/pulls/${number}/update-branch`, "-f", `expected_head_sha=${expectedHeadSha}`]);
    if (r.ok) return "merged";
    const outcome = classifyUpdateError(r.err);
    if (outcome) return outcome;
    throw new Error(`update-branch PR #${number} failed: ${r.err}`);
  },
});

export const multicaCli = (repo, dryRun) => ({
  activeRuns: async (id) => JSON.parse(must("multica", ["issue", "runs", id, "--active", "--output", "json"])),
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

if (import.meta.url === pathToFileURL(process.argv[1] ?? "").href) {
  const arg = (k, d) => (process.argv.includes(k) ? process.argv[process.argv.indexOf(k) + 1] : d);
  const repo = arg("--repo");
  const base = arg("--base", "main");
  const dryRun = process.argv.includes("--dry-run");
  const only = arg("--pr")?.split(",").map(Number);
  requireMultica();
  await syncPrs({ gh: ghFor(repo, base, dryRun), multica: multicaCli(repo, dryRun), repo, base, only });
}
