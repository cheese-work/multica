import "./env";

import { expect, test, type Page, type TestInfo } from "@playwright/test";
import pg from "pg";
import { createTestApi } from "./helpers";

/**
 * Full-app DM containment (CHE-12453): the real ChatPage -> IssuePeekHost
 * (docked and float/narrow) -> ChatMessageList path in real Chromium, with
 * triggering content (wide table, long <pre>, long unbreakable token) in a user
 * and an assistant message. Bubble and blocks must stay inside the conversation
 * column and scroll inside their own scrollers; the list must not overflow
 * sideways (that overflow is what clips the right edge).
 *
 * Known limit (CHE-12453): on this content this spec passes on the pre-fix base
 * (a0739b157b) in every case below, so it guards containment on the real path
 * but does not reproduce the reported clip. Needs a running stack
 * (`multica env start web`); run with playwright.dm-containment-app.config.ts.
 */

const WIDE_HEAD = "| " + Array.from({ length: 14 }, (_, i) => `column-number-${i}`).join(" | ") + " |";
const WIDE_SEP = "|" + "---|".repeat(14);
const WIDE_ROW = "| " + Array.from({ length: 14 }, (_, i) => `value-${i}-with-a-long-cell`).join(" | ") + " |";
const body = (mention: string) =>
  `See ${mention}\n\n${WIDE_HEAD}\n${WIDE_SEP}\n${WIDE_ROW}\n\n` +
  "```\n" + `const aVeryLongLine = ${"'x'.repeat(400)"}; // ${"y".repeat(300)}\n` + "```\n\n" +
  "z".repeat(240) +
  `\n\nInline \`${"c".repeat(200)}\` and https://example.com/${"path-segment/".repeat(25)}end\n\n` +
  `> quoted ${"q".repeat(220)}\n\n- item ${"i".repeat(220)}\n  - nested ${"n".repeat(220)}\n\n` +
  `1. step\n\n   ${WIDE_HEAD}\n   ${WIDE_SEP}\n   ${WIDE_ROW}\n\n` +
  `<details><summary>toggle</summary>\n\n${"w".repeat(220)}\n\n</details>\n\n:::callout\n${"k".repeat(220)}\n:::`;

const CASES: { name: string; width: number; height: number; peek: boolean; window?: boolean }[] = [
  { name: "docked-1440", width: 1440, height: 900, peek: true },
  { name: "docked-1100", width: 1100, height: 900, peek: true },
  { name: "float-narrow-900", width: 900, height: 900, peek: true },
  { name: "no-peek-1440", width: 1440, height: 900, peek: false },
  { name: "mobile-390", width: 390, height: 844, peek: true },
  { name: "window-1280", width: 1280, height: 900, peek: false, window: true },
];

test.describe("DM message containment in the full app", () => {
  let database: pg.Client;
  let api: Awaited<ReturnType<typeof createTestApi>>;
  let seed: { slug: string; sessionId: string; agentId: string; runtimeId: string; issueId: string };

  test.beforeAll(async () => {
    const databaseUrl = process.env.DATABASE_URL;
    if (!databaseUrl) throw new Error("DATABASE_URL required");
    api = await createTestApi();
    database = new pg.Client(databaseUrl);
    await database.connect();
    const workspace = (await api.getWorkspaces())[0]!;
    api.setWorkspaceId(workspace.id);
    api.setWorkspaceSlug(workspace.slug);
    const user = await database.query<{ id: string }>(`SELECT id::text FROM "user" WHERE email = $1`, [api.getEmail()]);
    const runtime = await database.query<{ id: string }>(
      `INSERT INTO agent_runtime (workspace_id, name, runtime_mode, provider, status, device_info, metadata, last_seen_at)
       VALUES ($1, 'Contain E2E', 'cloud', 'e2e_contain', 'online', 'Contain E2E', '{}'::jsonb, now()) RETURNING id::text`,
      [workspace.id],
    );
    const agent = await database.query<{ id: string }>(
      `INSERT INTO agent (workspace_id, name, description, instructions, runtime_mode, runtime_config, runtime_id, visibility, max_concurrent_tasks, owner_id)
       VALUES ($1, 'Contain Bot', '', '', 'cloud', '{}'::jsonb, $2, 'workspace', 1, $3) RETURNING id::text`,
      [workspace.id, runtime.rows[0]!.id, user.rows[0]!.id],
    );
    const issue = await api.createIssue("Containment peek target");
    const mention = `[${(issue as { identifier?: string }).identifier ?? "ISS-1"}](mention://issue/${issue.id})`;
    const session = await database.query<{ id: string }>(
      `INSERT INTO chat_session (workspace_id, agent_id, creator_id, title, status, explicitly_created_at)
       VALUES ($1, $2, $3, 'Containment DM', 'active', now()) RETURNING id::text`,
      [workspace.id, agent.rows[0]!.id, user.rows[0]!.id],
    );
    await database.query(
      `INSERT INTO chat_message (chat_session_id, role, content, created_at) VALUES
       ($1, 'user', $2, now() - interval '2 minute'), ($1, 'assistant', $2, now() - interval '1 minute')`,
      [session.rows[0]!.id, body(mention)],
    );
    seed = { slug: workspace.slug, sessionId: session.rows[0]!.id, agentId: agent.rows[0]!.id, runtimeId: runtime.rows[0]!.id, issueId: issue.id };
  });

  test.afterAll(async () => {
    await database.query(`DELETE FROM chat_message WHERE chat_session_id = $1`, [seed.sessionId]);
    await database.query(`DELETE FROM chat_session WHERE id = $1`, [seed.sessionId]);
    await database.query(`DELETE FROM agent WHERE id = $1`, [seed.agentId]);
    await database.query(`DELETE FROM agent_runtime WHERE id = $1`, [seed.runtimeId]);
    await database.end();
    await api.cleanup();
  });

  for (const c of CASES) {
    test(c.name, async ({ page }, testInfo) => {
      await page.addInitScript(({ t, open, key, session }) => {
        localStorage.setItem("multica_token", t);
        localStorage.setItem("multica:chat:isOpen", open);
        localStorage.setItem(key, session);
      }, { t: api.getToken()!, open: c.window ? "true" : "false", key: `multica:chat:activeSessionId:${seed.slug}`, session: seed.sessionId });
      await page.setViewportSize({ width: c.width, height: c.height });
      await page.goto(c.window ? `/${seed.slug}/issues` : `/${seed.slug}/chat?session=${seed.sessionId}`, { waitUntil: "domcontentloaded" });
      const scroller = page.locator("[data-tab-scroll-root]:has([data-message-id])").first();
      await expect(scroller).toBeVisible({ timeout: 45_000 });
      const toTop = () => scroller.evaluate((el) => { el.scrollTop = 0; });
      await expect(async () => {
        await toTop();
        await expect(page.getByTestId("chat-user-message").first()).toBeVisible({ timeout: 2_000 });
      }).toPass({ timeout: 45_000 });
      await expect(page.locator("table").first()).toBeVisible();
      if (c.peek) {
        await page.locator("[data-message-id] a[href*='/issues/']").first().click({ modifiers: ["Shift"], timeout: 15_000 });
        await expect(page.locator("[data-peek-open]")).toHaveCount(1);
        await page.waitForTimeout(800);
      }
      await toTop();
      await page.waitForTimeout(300);
      const top = await measure(page);
      await shot(page, testInfo, `${c.name}-user`);
      console.log(`MEASURE ${c.name} user ${JSON.stringify(top)}`);
      expectContained(top);
      await scroller.evaluate((el) => { el.scrollTop = el.scrollHeight; });
      await page.waitForTimeout(500);
      const bottom = await measure(page);
      await shot(page, testInfo, `${c.name}-assistant`);
      console.log(`MEASURE ${c.name} assistant ${JSON.stringify(bottom)}`);
      expectContained(bottom, false);
    });
  }
});

async function shot(page: Page, testInfo: TestInfo, name: string) {
  const p = testInfo.outputPath(`${name}.png`);
  await page.screenshot({ path: p });
  await testInfo.attach(name, { path: p, contentType: "image/png" });
}

const measure = (page: Page) =>
  page.evaluate(() => {
    const root = document.querySelector<HTMLElement>("[data-tab-scroll-root]:has([data-message-id])")!;
    const rr = root.getBoundingClientRect();
    const host = document.querySelector<HTMLElement>("[data-peek-layout]");
    const right = (el: Element) => el.getBoundingClientRect().right;
    const scrollerOf = (el: Element) => {
      for (let n = el.parentElement; n; n = n.parentElement) {
        const o = getComputedStyle(n).overflowX;
        if (o === "auto" || o === "scroll") return n;
      }
      return null;
    };
    const asScroller = (el: Element) => {
      const s = el.tagName === "PRE" && ["auto", "scroll"].includes(getComputedStyle(el).overflowX) ? el : scrollerOf(el);
      return s ? { scrolls: s.scrollWidth > s.clientWidth, insideList: right(s) <= rr.right + 0.5, isListRoot: s === root } : null;
    };
    // Any text-bearing leaf drawn past the list's right edge (and not inside a scroller of its own) is clipped.
    const leaks = [...root.querySelectorAll("[data-message-id] *")].filter((el) => {
      if (el.children.length || !el.textContent?.trim()) return false;
      const s = scrollerOf(el);
      return right(el) > rr.right + 0.5 && (!s || s === root);
    }).length;
    const bubbles = [...document.querySelectorAll("[data-testid='chat-user-message']")];
    const peek = document.querySelector("[data-issue-peek-panel], [data-testid='issue-peek-panel']");
    return {
      layout: host?.getAttribute("data-peek-layout") ?? null,
      listLeft: rr.left, listRight: rr.right, listClientW: root.clientWidth, listScrollW: root.scrollWidth,
      listOverflowsX: root.scrollWidth > root.clientWidth + 1,
      peekLeft: peek ? peek.getBoundingClientRect().left : null,
      bubbles: bubbles.map((b) => ({ insideList: right(b) <= rr.right + 0.5, ratio: b.getBoundingClientRect().width / rr.width })),
      tables: [...document.querySelectorAll("table")].map(asScroller),
      pres: [...document.querySelectorAll("pre")].map((p) => ({ insideList: right(p) <= rr.right + 0.5 })),
      leaks,
      viewportOverflowsX: document.documentElement.scrollWidth > document.documentElement.clientWidth,
    };
  });

function expectContained(m: Awaited<ReturnType<typeof measure>>, user = true) {
  expect(m.listOverflowsX, "message list overflows sideways (right edge clipped)").toBe(false);
  expect(m.viewportOverflowsX).toBe(false);
  if (user) expect(m.bubbles.length).toBeGreaterThan(0);
  for (const b of m.bubbles) {
    expect(b.insideList, "user bubble leaves the list").toBe(true);
    expect(b.ratio).toBeLessThanOrEqual(0.82);
  }
  expect(m.leaks, "text drawn past the list's right edge").toBe(0);
  for (const p of m.pres) expect(p.insideList, "code block leaves the list").toBe(true);
  for (const s of m.tables) {
    expect(s, "block has no scroller").not.toBeNull();
    expect(s!.isListRoot, "block scrolls the whole list instead of itself").toBe(false);
    expect(s!.insideList, "scroller extends past the list").toBe(true);
    expect(s!.scrolls, "wide block does not scroll inside its own scroller").toBe(true);
  }
  if (m.peekLeft !== null && m.layout === "dock") expect(m.listRight).toBeLessThanOrEqual(m.peekLeft + 1);
}
