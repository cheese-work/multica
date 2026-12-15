import "./env";

import { expect, test, type Locator, type Page } from "@playwright/test";
import pg from "pg";
import { createTestApi } from "./helpers";
import type { TestApiClient } from "./fixtures";

type SeededDm = {
  sessionId: string;
  cleanup: () => Promise<void>;
};

async function seedDmSession(
  api: TestApiClient,
  messages: Array<{ role: "user" | "assistant"; content: string }>,
): Promise<SeededDm> {
  const databaseUrl = process.env.DATABASE_URL;
  if (!databaseUrl) throw new Error("DATABASE_URL missing");
  const database = new pg.Client(databaseUrl);
  await database.connect();

  let sessionId: string | undefined;
  let agentId: string | undefined;
  let runtimeId: string | undefined;

  try {
    const workspace = (await api.getWorkspaces())[0]!;
    api.setWorkspaceId(workspace.id);
    api.setWorkspaceSlug(workspace.slug);

    const user = await database.query<{ id: string }>(
      `SELECT id::text FROM "user" WHERE email = $1`,
      [api.getEmail()],
    );
    const runtime = await database.query<{ id: string }>(
      `INSERT INTO agent_runtime (workspace_id, name, runtime_mode, provider, status, device_info, metadata, last_seen_at)
       VALUES ($1, 'Mobile Safari E2E', 'cloud', 'e2e_safari', 'online', 'Mobile Safari E2E', '{}'::jsonb, now()) RETURNING id::text`,
      [workspace.id],
    );
    runtimeId = runtime.rows[0]!.id;

    const agent = await database.query<{ id: string }>(
      `INSERT INTO agent (workspace_id, name, description, instructions, runtime_mode, runtime_config, runtime_id, visibility, max_concurrent_tasks, owner_id)
       VALUES ($1, 'Safari Back Copilot', '', '', 'cloud', '{}'::jsonb, $2, 'workspace', 1, $3) RETURNING id::text`,
      [workspace.id, runtimeId, user.rows[0]!.id],
    );
    agentId = agent.rows[0]!.id;

    const session = await database.query<{ id: string }>(
      `INSERT INTO chat_session (workspace_id, agent_id, creator_id, title, status, explicitly_created_at)
       VALUES ($1, $2, $3, 'Mobile Safari Back Nav', 'active', now()) RETURNING id::text`,
      [workspace.id, agentId, user.rows[0]!.id],
    );
    sessionId = session.rows[0]!.id;

    await database.query(
      `INSERT INTO chat_message (chat_session_id, role, content, created_at)
       SELECT $1, m.role, m.content, now() - ($2 - m.ord) * interval '1 second'
       FROM unnest($3::text[], $4::text[]) WITH ORDINALITY AS m(role, content, ord)`,
      [
        sessionId,
        messages.length,
        messages.map((m) => m.role),
        messages.map((m) => m.content),
      ],
    );

    return {
      sessionId,
      cleanup: async () => {
        try {
          if (sessionId) {
            await database.query(`DELETE FROM chat_message WHERE chat_session_id = $1`, [sessionId]);
            await database.query(`DELETE FROM chat_session WHERE id = $1`, [sessionId]);
          }
          if (agentId) await database.query(`DELETE FROM agent WHERE id = $1`, [agentId]);
          if (runtimeId) await database.query(`DELETE FROM agent_runtime WHERE id = $1`, [runtimeId]);
        } finally {
          await database.end();
        }
      },
    };
  } catch (error) {
    try {
      if (sessionId) {
        await database.query(`DELETE FROM chat_message WHERE chat_session_id = $1`, [sessionId]);
        await database.query(`DELETE FROM chat_session WHERE id = $1`, [sessionId]);
      }
      if (agentId) await database.query(`DELETE FROM agent WHERE id = $1`, [agentId]);
      if (runtimeId) await database.query(`DELETE FROM agent_runtime WHERE id = $1`, [runtimeId]);
    } finally {
      await database.end();
    }
    throw error;
  }
}

async function scrollRootBy(page: Page, selector: string, deltaY: number) {
  await page.evaluate(
    ({ sel, dy }) => {
      const el = document.querySelector<HTMLElement>(sel);
      if (!el) throw new Error(`Missing scroll root: ${sel}`);
      el.dispatchEvent(new WheelEvent("wheel", { deltaY: dy, bubbles: true }));
      el.scrollTop += dy;
    },
    { sel: selector, dy: deltaY },
  );
}

async function readScrollTop(page: Page, selector: string): Promise<number> {
  return page.evaluate((sel) => {
    const el = document.querySelector<HTMLElement>(sel);
    if (!el) throw new Error(`Missing scroll root: ${sel}`);
    return el.scrollTop;
  }, selector);
}

// Bring a virtualized row into the viewport and wait until its layout stops
// moving. Virtuoso re-measures rows as they mount, which can detach the row
// being scrolled to ("Element is not attached to the DOM") or shift it out of
// the viewport right after scrollIntoViewIfNeeded resolved. Retry the scroll
// against a freshly resolved locator, then require the scroll position and the
// row's top to be identical across consecutive samples instead of sleeping.
async function settleInViewport(page: Page, link: Locator, scrollSelector: string) {
  await expect(async () => {
    await link.scrollIntoViewIfNeeded({ timeout: 2_000 });
    await expect(link).toBeInViewport({ timeout: 1_000 });
  }).toPass({ timeout: 20_000 });

  let previous = "";
  await expect
    .poll(
      async () => {
        const top = await link.evaluate((el) => Math.round(el.getBoundingClientRect().top));
        const current = `${await readScrollTop(page, scrollSelector)}:${top}`;
        const settled = current === previous;
        previous = current;
        return settled;
      },
      { intervals: [150], timeout: 10_000 },
    )
    .toBe(true);
  await expect(link).toBeInViewport({ timeout: 2_000 });
}

async function installPopstateSpy(page: Page) {
  await page.evaluate(() => {
    const w = window as unknown as {
      __popstateUrls?: string[];
      __popstateHandler?: () => void;
    };
    if (w.__popstateHandler) {
      window.removeEventListener("popstate", w.__popstateHandler);
    }
    w.__popstateUrls = [];
    w.__popstateHandler = () => {
      w.__popstateUrls!.push(`${window.location.pathname}${window.location.search}`);
    };
    window.addEventListener("popstate", w.__popstateHandler);
  });
}

async function readPopstateUrls(page: Page): Promise<string[]> {
  return page.evaluate(
    () => (window as unknown as { __popstateUrls?: string[] }).__popstateUrls ?? [],
  );
}

async function authPage(page: Page, token: string) {
  await page.addInitScript((authToken) => {
    localStorage.setItem("multica_token", authToken);
    localStorage.setItem("multica:chat:isOpen", "false");
  }, token);
}

// Mobile Safari / WebKit viewport regression gate (CHE-11309):
// Back navigation across Issue, DM, and Project Board must land on the exact
// origin route with a single popstate (no bounce) and preserve scroll position.
test.describe("Mobile Safari back navigation (WebKit iPhone)", () => {
  let api: TestApiClient;

  test.beforeEach(async () => {
    api = await createTestApi();
  });

  test.afterEach(async () => {
    await api?.cleanup();
  });

  test("Issue -> DM -> Back preserves issue scroll position without popstate bounce", async ({ page }) => {
    const stamp = Date.now();
    const workspace = (await api.getWorkspaces())[0]!;
    const dm = await seedDmSession(api, [
      { role: "assistant", content: `DM destination marker ${stamp}` },
    ]);

    try {
      const issue = await api.createIssue(`Safari Issue->DM ${stamp}`);
      const target = 30;
      for (let i = 0; i < 60; i++) {
        const body =
          i === target
            ? `Comment ${i} target: [Open DM](/${workspace.slug}/chat?session=${dm.sessionId})`
            : `Comment ${i}: ${"filler text ".repeat(25)}`;
        await api.createComment(issue.id, body);
      }

      await authPage(page, api.getToken()!);
      await page.goto(`/${workspace.slug}/issues/${issue.identifier}`, {
        waitUntil: "domcontentloaded",
      });
      await expect(
        page.getByRole("button", { name: issue.title, exact: true }),
      ).toBeVisible({ timeout: 30_000 });

      const scrollSelector = `[data-tab-scroll-root="main:${issue.id}"]`;
      const dmLink = page.getByRole("link", { name: "Open DM" }).first();
      for (let i = 0; i < 60 && (await dmLink.count()) === 0; i++) {
        await scrollRootBy(page, scrollSelector, 450);
        await page.waitForTimeout(80);
      }
      await expect(dmLink).toBeVisible({ timeout: 10_000 });
      await settleInViewport(page, dmLink, scrollSelector);

      const beforeScrollTop = await readScrollTop(page, scrollSelector);
      expect(beforeScrollTop).toBeGreaterThan(200);
      const beforeTop = await dmLink.evaluate(
        (el) => el.getBoundingClientRect().top,
      );

      await installPopstateSpy(page);
      await dmLink.click();

      await expect(page).toHaveURL(new RegExp(`/chat\\?session=${dm.sessionId}`), {
        timeout: 30_000,
      });
      await expect(page.getByText(`DM destination marker ${stamp}`)).toBeVisible({
        timeout: 30_000,
      });

      await page.goBack();
      await expect(page).toHaveURL(
        new RegExp(`/${workspace.slug}/issues/${issue.identifier}$`),
        { timeout: 30_000 },
      );
      await expect(
        page.getByRole("button", { name: issue.title, exact: true }),
      ).toBeVisible({ timeout: 30_000 });

      await page.waitForTimeout(1000);
      expect(await readPopstateUrls(page)).toHaveLength(1);
      await expect(page).toHaveURL(
        new RegExp(`/${workspace.slug}/issues/${issue.identifier}$`),
      );
      await expect(dmLink).toBeInViewport({ timeout: 10_000 });

      // Virtuoso unmeasured spacers above Comment 30 alter raw scrollTop on
      // remount, so assert both non-zero scrollTop and exact visual viewport position.
      const afterScrollTop = await readScrollTop(page, scrollSelector);
      expect(afterScrollTop).toBeGreaterThan(100);
      const afterTop = await dmLink.evaluate(
        (el) => el.getBoundingClientRect().top,
      );
      expect(Math.abs(afterTop - beforeTop)).toBeLessThanOrEqual(16);
    } finally {
      await dm.cleanup();
    }
  });

  test("Project Board -> Issue -> Back preserves board scroll position without popstate bounce", async ({ page }) => {
    const stamp = Date.now();
    const workspace = (await api.getWorkspaces())[0]!;
    const project = await api.createProject(`Safari Board ${stamp}`);

    const created: Array<{ id: string; identifier: string; title: string }> = [];
    for (let batch = 0; batch < 18; batch += 6) {
      const chunk = await Promise.all(
        Array.from({ length: 6 }, (_, offset) => {
          const idx = batch + offset;
          return api.createIssue(`Board card ${idx} ${stamp}`, {
            project_id: project.id,
            status: "backlog",
          });
        }),
      );
      created.push(...chunk);
    }

    await authPage(page, api.getToken()!);
    await page.goto(`/${workspace.slug}/projects/${project.id}?tab=issues`, {
      waitUntil: "domcontentloaded",
    });

    const boardColumnSelector = '[data-tab-scroll-root="board:status:backlog"]';
    await expect(page.locator(boardColumnSelector)).toBeVisible({ timeout: 30_000 });
    await expect
      .poll(
        () =>
          page.locator(`${boardColumnSelector} a[href*="/issues/"]`).count(),
        { timeout: 30_000 },
      )
      .toBe(created.length);

    for (let step = 0; step < 3; step++) {
      await scrollRootBy(page, boardColumnSelector, 180);
      await page.waitForTimeout(80);
    }
    await page.waitForTimeout(300);

    const beforeScrollTop = await readScrollTop(page, boardColumnSelector);
    expect(beforeScrollTop).toBeGreaterThan(150);

    const targetHref = await page.evaluate((sel) => {
      const links = [
        ...document.querySelectorAll<HTMLAnchorElement>(`${sel} a[href*="/issues/"]`),
      ];
      const match = links.find((a) => {
        const rect = a.getBoundingClientRect();
        return rect.top >= 150 && rect.bottom <= window.innerHeight - 60;
      });
      return match?.getAttribute("href") ?? null;
    }, boardColumnSelector);
    if (!targetHref) {
      throw new Error("No visible board card link after scrolling Backlog column");
    }
    const targetIdentifier = targetHref.split("/issues/")[1]!;
    const targetIssue = created.find((item) => item.identifier === targetIdentifier)!;
    expect(targetIssue).toBeDefined();

    const targetCardLink = page
      .locator(`${boardColumnSelector} a[href="${targetHref}"]`)
      .first();
    await expect(targetCardLink).toBeInViewport();

    await installPopstateSpy(page);
    await targetCardLink.click();

    await expect(page).toHaveURL(
      new RegExp(`/${workspace.slug}/issues/${targetIssue.identifier}$`),
      { timeout: 30_000 },
    );
    await expect(
      page.getByRole("button", { name: targetIssue.title, exact: true }),
    ).toBeVisible({ timeout: 30_000 });

    await page.goBack();
    await expect(page).toHaveURL(
      new RegExp(`/${workspace.slug}/projects/${project.id}\\?tab=issues`),
      { timeout: 30_000 },
    );
    await expect(page.locator(boardColumnSelector)).toBeVisible({ timeout: 30_000 });

    await page.waitForTimeout(1000);
    expect(await readPopstateUrls(page)).toHaveLength(1);
    await expect(page).toHaveURL(
      new RegExp(`/${workspace.slug}/projects/${project.id}\\?tab=issues`),
    );
    await expect(targetCardLink).toBeInViewport({ timeout: 10_000 });

    const afterScrollTop = await readScrollTop(page, boardColumnSelector);
    expect(afterScrollTop).toBeGreaterThan(100);
    expect(Math.abs(afterScrollTop - beforeScrollTop)).toBeLessThanOrEqual(4);
  });

  test("DM -> Issue -> Back preserves DM scroll position without popstate bounce", async ({ page }) => {
    const stamp = Date.now();
    const workspace = (await api.getWorkspaces())[0]!;
    const linked = await api.createIssue(`Safari DM->Issue ${stamp}`);

    const target = 30;
    const messages = Array.from({ length: 60 }, (_, i) => ({
      role: "assistant" as const,
      content:
        i === target
          ? `Target message ${i}: see [${linked.identifier}](mention://issue/${linked.id})\n\n${"filler text ".repeat(25)}`
          : `Message ${i}: ${"filler text ".repeat(25)}`,
    }));

    const dm = await seedDmSession(api, messages);

    try {
      await authPage(page, api.getToken()!);
      await page.goto(`/${workspace.slug}/chat?session=${dm.sessionId}`, {
        waitUntil: "domcontentloaded",
      });
      await expect(page.getByText("Message 59:")).toBeVisible({ timeout: 30_000 });

      const onScreen = () =>
        page.evaluate((idx) => {
          const row = [...document.querySelectorAll("[data-message-id]")].find(
            (n) => n.textContent?.includes(`Target message ${idx}:`),
          );
          if (!row) return false;
          const { top } = row.getBoundingClientRect();
          return top > 80 && top < 450;
        }, target);

      for (let i = 0; i < 100 && !(await onScreen()); i++) {
        await scrollRootBy(page, "[data-tab-scroll-root]", -300);
        await page.waitForTimeout(80);
      }
      expect(await onScreen()).toBe(true);
      await page.waitForTimeout(500);

      const targetText = page.getByText(`Target message ${target}:`).first();
      const beforeTop = await targetText.evaluate(
        (el) => el.getBoundingClientRect().top,
      );

      await installPopstateSpy(page);
      await page.getByRole("link", { name: linked.identifier }).first().click();

      await expect(page).toHaveURL(
        new RegExp(`/${workspace.slug}/issues/${linked.identifier}$`),
        { timeout: 30_000 },
      );
      await expect(
        page.getByRole("button", { name: linked.title, exact: true }),
      ).toBeVisible({ timeout: 30_000 });

      await page.goBack();
      await expect(page).toHaveURL(new RegExp(`/chat\\?session=${dm.sessionId}`), {
        timeout: 30_000,
      });
      await expect.poll(onScreen, { timeout: 15_000 }).toBe(true);

      await page.waitForTimeout(1000);
      expect(await readPopstateUrls(page)).toHaveLength(1);
      await expect(page).toHaveURL(new RegExp(`/chat\\?session=${dm.sessionId}`));

      const afterTop = await targetText.evaluate(
        (el) => el.getBoundingClientRect().top,
      );
      expect(Math.abs(afterTop - beforeTop)).toBeLessThanOrEqual(4);
    } finally {
      await dm.cleanup();
    }
  });
});
