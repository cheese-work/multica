/**
 * Helpers for the protected-path Allow once journey (CHE-13086). The agent half
 * is the real push broker, driven through server/cmd/e2e-protected-push; the
 * owner half is the DM card and a passkey, as in dm-budget-proposal-helpers.ts.
 */
import "./env";
import { execFile } from "node:child_process";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { promisify } from "node:util";
import { API_BASE, withDb, type DmBudgetSeed } from "./dm-budget-proposal-helpers";

const run = promisify(execFile);

export const REPO_ID = "129714106";
export const BRANCH = "agent/e2e-agent/che-13086-0123456789ab";
export const POLICY_PATTERNS = ["**/AGENTS.md", ".github/**"];

export interface PushResult {
  sha?: string;
  ok?: boolean;
  error?: string;
  remote_sha: string;
}

/** The compiled helper. CI builds it before the spec; locally `go build -o <path> ./cmd/e2e-protected-push` in server/. */
function helperPath(): string {
  const path = process.env.E2E_PROTECTED_PUSH_BIN;
  if (!path) throw new Error("Set E2E_PROTECTED_PUSH_BIN to the built server/cmd/e2e-protected-push binary");
  return path;
}

export class AgentRepo {
  readonly dir = mkdtempSync(join(tmpdir(), "e2e-ppa-"));

  private async call(args: string[]): Promise<PushResult> {
    // The real git must be first on PATH: a run's guard shim refuses a local remote.
    const { stdout } = await run(helperPath(), args, { env: process.env, timeout: 120_000 });
    return JSON.parse(stdout) as PushResult;
  }

  init() {
    return this.call(["init", "--dir", this.dir, "--branch", BRANCH]);
  }

  /** A second commit on top of the first, so the next push fast-forwards the branch and the exception's sha no longer matches. */
  followup() {
    return this.call(["followup", "--dir", this.dir]);
  }

  /** Pushes through the broker as the blocked run, which reads policy and exceptions from the API. */
  push(seed: DmBudgetSeed, taskId: string, token: string) {
    return this.call([
      "push", "--dir", this.dir, "--branch", BRANCH, "--repo-id", REPO_ID,
      "--api", API_BASE, "--token", token, "--workspace", seed.workspaceId, "--task", taskId,
    ]);
  }

  remove() {
    rmSync(this.dir, { recursive: true, force: true });
  }
}

/** The blocked run: a running task of the agent on the issue, the one the push broker reads exceptions for. */
export async function seedBlockedRun(seed: DmBudgetSeed): Promise<string> {
  return withDb(async (db) => {
    const row = (await db.query<{ runtime_id: string }>(`SELECT runtime_id::text FROM agent WHERE id = $1`, [seed.agentId])).rows[0]!;
    // The daemon routes only serve a run's own runtime owner; the broker reads as that person here.
    await db.query(`UPDATE agent_runtime SET owner_id = $2 WHERE id = $1`, [row.runtime_id, seed.userId]);
    return (await db.query<{ id: string }>(
      `INSERT INTO agent_task_queue (agent_id, runtime_id, issue_id, status, priority)
       VALUES ($1, $2, $3, 'running', 0) RETURNING id::text`,
      [seed.agentId, row.runtime_id, seed.issueId],
    )).rows[0]!.id;
  });
}

/** A stored `default` policy, so the journey does not lean on the built-in one. */
export async function seedPolicy(seed: DmBudgetSeed) {
  await withDb((db) =>
    db.query(
      `INSERT INTO protected_path_policy (workspace_id, name, patterns, updated_by_member_id)
       VALUES ($1, 'default', $2, (SELECT id FROM member WHERE workspace_id = $1 AND user_id = $3))
       ON CONFLICT (workspace_id, name) DO UPDATE SET patterns = EXCLUDED.patterns`,
      [seed.workspaceId, POLICY_PATTERNS, seed.userId],
    ),
  );
}

export async function readPolicy(seed: DmBudgetSeed) {
  return withDb(async (db) =>
    (await db.query<{ patterns: string[] }>(`SELECT patterns FROM protected_path_policy WHERE workspace_id = $1 AND name = 'default'`, [seed.workspaceId])).rows[0]?.patterns,
  );
}

/** The agent's `issue.protected_path.allow_once` proposal for the commit it was refused on: it lands as a card in the DM. */
export async function proposeAllowOnce(seed: DmBudgetSeed, headSha: string): Promise<string> {
  const response = await fetch(`${API_BASE}/api/decision-actions/proposals`, {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      Authorization: `Bearer ${seed.taskToken}`,
      "X-Workspace-ID": seed.workspaceId,
      "X-Agent-ID": seed.agentId,
      "X-Task-ID": seed.chatTaskId,
    },
    body: JSON.stringify({
      action_type: "issue.protected_path.allow_once",
      version: 1,
      issue_id: seed.issueId,
      reason: "The push was refused on AGENTS.md; the change is reviewed.",
      params: {
        issue_id: seed.issueId, repo_id: REPO_ID, branch: BRANCH, head_sha: headSha,
        paths: ["AGENTS.md"], ttl_seconds: 1800, reason: "Reviewed upstream AGENTS.md line",
      },
    }),
  });
  if (!response.ok) throw new Error(`proposal failed: ${response.status} ${await response.text()}`);
  return withDb(async (db) =>
    (await db.query<{ id: string }>(`SELECT id::text FROM decision_action WHERE requested_by_task_id = $1`, [seed.chatTaskId])).rows[0]!.id,
  );
}

export async function countExceptions(issueId: string) {
  return withDb(async (db) =>
    Number((await db.query(`SELECT count(*) FROM run_capability_grant WHERE issue_id = $1 AND pinned_branch IS NOT NULL`, [issueId])).rows[0].count),
  );
}

/** Rows this journey wrote beyond the budget seed's. */
export async function removeJourneyRows(seed: DmBudgetSeed, blockedTaskId: string) {
  await withDb(async (db) => {
    await db.query(`DELETE FROM run_capability_grant WHERE issue_id = $1`, [seed.issueId]);
    await db.query(`DELETE FROM protected_path_policy WHERE workspace_id = $1 AND name = 'default'`, [seed.workspaceId]);
    await db.query(`DELETE FROM agent_task_queue WHERE id = $1`, [blockedTaskId]);
  });
}
