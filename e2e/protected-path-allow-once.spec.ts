import "./env";

import { expect, test, type Page } from "@playwright/test";
import { createTestApi } from "./helpers";
import type { TestApiClient } from "./fixtures";
import {
  HTTPS_ORIGIN,
  addVirtualAuthenticator,
  readOutcome,
  removeSeed,
  seedDmBudgetIssue,
  seedPasskey,
  serveOverHttps,
  type DmBudgetSeed,
} from "./dm-budget-proposal-helpers";
import {
  AgentRepo,
  BRANCH,
  POLICY_PATTERNS,
  countExceptions,
  proposeAllowOnce,
  readPolicy,
  removeJourneyRows,
  seedBlockedRun,
  seedPolicy,
} from "./protected-path-allow-once-helpers";

// CHE-13086: the whole protected-path journey on the real parts. An agent's push
// is refused by the push broker on a protected path, the refusal names the
// remedy, the agent proposes the exception, the owner clicks "Allow once for
// this branch/commit" in the DM and signs with a passkey (Chromium's virtual
// authenticator), and the same push then lands. A different commit on the same
// branch stays refused, and the workspace policy never changes.

let api: TestApiClient;
let seed: DmBudgetSeed;
let blockedTaskId: string;
let repo: AgentRepo;

async function openDm(page: Page) {
  await page.addInitScript((token) => {
    localStorage.setItem("multica_token", token);
    localStorage.setItem("multica:chat:isOpen", "false");
  }, api.getToken()!);
  await serveOverHttps(page.context());
  await page.goto(`${HTTPS_ORIGIN}/${seed.workspaceSlug}/chat?session=${seed.chatSessionId}`, { waitUntil: "domcontentloaded" });
}

test.beforeEach(async ({}, testInfo) => {
  api = await createTestApi();
  seed = await seedDmBudgetIssue(api, `ppa-${testInfo.workerIndex}-${Date.now().toString(36)}`);
  blockedTaskId = await seedBlockedRun(seed);
  await seedPolicy(seed);
  repo = new AgentRepo();
});

test.afterEach(async () => {
  repo.remove();
  await removeJourneyRows(seed, blockedTaskId);
  await removeSeed(seed);
  await api.cleanup();
});

test("a refused protected-path push is allowed once from the DM card, and only for that commit", async ({ page }) => {
  const { sha } = await repo.init();
  expect(sha).toMatch(/^[0-9a-f]{40}$/);

  // 1. The broker refuses the push and says how to get unblocked.
  const refused = await repo.push(seed, blockedTaskId, api.getToken()!);
  expect(refused.ok).toBe(false);
  expect(refused.error).toContain("403");
  expect(refused.error).toContain('protected path "AGENTS.md"');
  expect(refused.error).toContain("Allow once");
  expect(refused.error).toContain("Settings > Guards > Protected Paths");
  expect(refused.remote_sha).toBe("");

  // 2. The agent proposes the exception for the commit it was refused on; nothing is minted yet.
  const actionId = await proposeAllowOnce(seed, sha!);
  expect(await countExceptions(seed.issueId)).toBe(0);

  // 3. The owner sees one button on the card and clicks it; the passkey signs the approval.
  const passkey = await seedPasskey(seed.userId);
  await addVirtualAuthenticator(page, passkey);
  await openDm(page);
  const allow = page.getByRole("button", { name: "Allow once for this branch/commit" });
  await expect(allow).toBeVisible({ timeout: 30_000 });
  await expect(page.getByTestId("decision-request-action-preview")).toContainText(BRANCH);
  await allow.click();
  // The approval is decided, so the card cannot press it again: the action buttons are gone.
  await expect(allow).toBeHidden({ timeout: 30_000 });
  await expect.poll(async () => (await readOutcome(api, seed, actionId)).state, { timeout: 30_000 }).toBe("executed");

  // 4. Exactly one exception exists, and the policy is untouched.
  expect(await countExceptions(seed.issueId)).toBe(1);
  expect(await readPolicy(seed)).toEqual(POLICY_PATTERNS);

  // 5. The retried push lands on the exact branch and commit.
  const landed = await repo.push(seed, blockedTaskId, api.getToken()!);
  expect(landed.error ?? "").toBe("");
  expect(landed.ok).toBe(true);
  expect(landed.remote_sha).toBe(sha);

  // 6. A follow-up commit fast-forwards the branch but is a different sha: the protected path refuses it again, remote unchanged.
  const changed = await repo.followup();
  expect(changed.sha).not.toBe(sha);
  const stillRefused = await repo.push(seed, blockedTaskId, api.getToken()!);
  expect(stillRefused.ok).toBe(false);
  expect(stillRefused.error).toContain("403");
  expect(stillRefused.error).toContain('protected path "AGENTS.md"');
  expect(stillRefused.remote_sha).toBe(sha);
  expect(await readPolicy(seed)).toEqual(POLICY_PATTERNS);
});
