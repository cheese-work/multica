import { createRequire } from "node:module";
import { mkdtempSync, readFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { expect, test, type Page } from "@playwright/test";
import { build } from "esbuild";
import postcss from "postcss";

/**
 * Real-Chromium containment test for DM messages (CHE-12453). jsdom has no
 * layout, so this compiles the real Tailwind + prose CSS, bundles the real
 * ChatWindowMessages (which mounts the real ChatMessageList and RichContent)
 * and mounts it in a flex row beside a docked-peek-sized sibling, at a given
 * width. A wide table and a wide code block, in a user and an assistant
 * message, must stay inside the column (and the user bubble inside its 80%
 * cap) and scroll inside their own scrollers, also after the host is resized.
 * Run: `pnpm exec playwright test -c playwright.dm-containment.config.ts`.
 * Known limit: on this content the spec also passes on the pre-fix base
 * (a0739b157b), so it guards containment but does not by itself reproduce the report.
 */

const root = path.resolve(import.meta.dirname, "..");
const chat = JSON.parse(readFileSync(path.join(root, "packages/views/locales/en/chat.json"), "utf8"));
const webRequire = createRequire(path.join(root, "apps/web/package.json"));

const WIDE_ROW = "| " + Array.from({ length: 12 }, (_, i) => `column-number-${i}`).join(" | ") + " |";
const WIDE_SEP = "|" + "---|".repeat(12);
const WIDE_CELLS = "| " + Array.from({ length: 12 }, (_, i) => `value-${i}-with-a-long-cell`).join(" | ") + " |";
const CONTENT =
  `${WIDE_ROW}\n${WIDE_SEP}\n${WIDE_CELLS}\n\n` +
  "```\n" + "const aVeryLongLine = " + '"x".repeat(400)' + "; // " + "y".repeat(300) + "\n```\n\n" +
  "z".repeat(200);

async function compileCss(): Promise<string> {
  const entry = `@import "tailwindcss";
@source "${root}/packages/views/chat";
@source "${root}/packages/views/editor";
@source "${root}/packages/ui/components";
${readFileSync(path.join(root, "packages/ui/styles/tokens.css"), "utf8")}
${readFileSync(path.join(root, "packages/views/editor/styles/prose.css"), "utf8")}`;
  const out = await postcss([webRequire("@tailwindcss/postcss")()]).process(entry, {
    from: path.join(root, "apps/web/app/globals.css"),
  });
  return out.css;
}

async function bundle(): Promise<string> {
  const outfile = path.join(mkdtempSync(path.join(tmpdir(), "dm-contain-")), "mount.js");
  await build({
    stdin: {
      contents: `
        import { createElement } from "react";
        import { createRoot } from "react-dom/client";
        import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
        import { I18nProvider } from "@multica/core/i18n/react";
        import { TooltipProvider } from "@multica/ui/components/ui/tooltip";
        import { chatKeys } from "@multica/core/chat/queries";
        import { ChatWindowMessages } from "./chat/components/chat-window-messages";
        window.mount = (content) => {
          const qc = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
          const msg = (id, role) => ({ id, chat_session_id: "s1", role, content, task_id: null, created_at: "2026-10-20T00:00:00Z" });
          qc.setQueryData(chatKeys.messagesPage("s1"), {
            pages: [{ messages: [msg("u1", "user"), msg("a1", "assistant")], limit: 50, has_more: false }],
            pageParams: [null],
          });
          createRoot(document.getElementById("pane")).render(
            createElement(I18nProvider, { locale: "en", resources: { en: { chat: window.__chat } } },
              createElement(QueryClientProvider, { client: qc },
                createElement(TooltipProvider, null,
                  createElement(ChatWindowMessages, {
                    sessionId: "s1", session: null, sessions: [], interactiveLoginRequired: false,
                    pendingTask: null, pendingTaskLoading: false, availability: "online",
                    onQuickAction: () => {}, quickActionsDisabled: false, quickActionsPendingMessageId: null,
                  }, null)))));
        };`,
      resolveDir: path.join(root, "packages/views"),
      loader: "tsx",
    },
    bundle: true,
    platform: "browser",
    format: "iife",
    jsx: "automatic",
    outfile,
    loader: { ".css": "empty", ".svg": "dataurl", ".png": "dataurl", ".webp": "dataurl", ".jpg": "dataurl", ".gif": "dataurl", ".woff2": "dataurl" },
    absWorkingDir: root,
    logLevel: "error",
  });
  return readFileSync(outfile, "utf8");
}

async function load(page: Page, width: number) {
  const [css, js] = await Promise.all([compileCss(), bundle()]);
  await page.setViewportSize({ width: 1400, height: 800 });
  // host = a flex row (like IssuePeekHost docked): the pane takes the width left beside a fixed sibling.
  // A real origin (not about:blank) so localStorage works for the app code.
  await page.route("http://dm.test/", (r) => r.fulfill({ contentType: "text/html", body: `<!doctype html><html><head><style>${css}</style></head><body style="margin:0">
    <div id="host" style="display:flex;width:${width}px;height:700px;overflow:hidden">
      <div id="pane" style="display:flex;flex:1 1 0%;flex-direction:column;min-height:0"></div>
      <div style="flex:none;width:40px"></div>
    </div></body></html>` }));
  await page.goto("http://dm.test/");
  await page.evaluate((c) => ((window as unknown as { __chat: unknown }).__chat = c), chat);
  await page.addScriptTag({ content: js });
  await page.evaluate((c) => (window as unknown as { mount: (c: string) => void }).mount(c), CONTENT);
  await page.locator("[data-testid='chat-user-message']").waitFor();
  await page.locator("table").nth(1).waitFor();
}

const measure = (page: Page) =>
  page.evaluate(() => {
    const pane = document.getElementById("pane")!.getBoundingClientRect();
    const right = (el: Element) => el.getBoundingClientRect().right;
    const bubble = document.querySelector<HTMLElement>("[data-testid='chat-user-message']")!;
    const tables = [...document.querySelectorAll("table")];
    const pres = [...document.querySelectorAll("pre")];
    const scrollerOf = (el: Element) => {
      for (let n = el.parentElement; n; n = n.parentElement) {
        const o = getComputedStyle(n).overflowX;
        if (o === "auto" || o === "scroll") return n;
      }
      return null;
    };
    const asScroller = (el: Element) => {
      const s = el.tagName === "PRE" && ["auto", "scroll"].includes(getComputedStyle(el).overflowX) ? el : scrollerOf(el);
      return s ? { scrolls: s.scrollWidth > s.clientWidth, insidePane: right(s) <= pane.right + 0.5 } : null;
    };
    return {
      paneWidth: pane.width,
      bubbleInsidePane: right(bubble) <= pane.right + 0.5,
      bubbleWidthRatio: bubble.getBoundingClientRect().width / pane.width,
      pageOverflowsX: document.documentElement.scrollWidth > document.documentElement.clientWidth,
      tables: tables.map(asScroller),
      pres: pres.map(asScroller),
    };
  });

function expectContained(m: Awaited<ReturnType<typeof measure>>) {
  expect(m.bubbleInsidePane, "user bubble overflows the pane").toBe(true);
  expect(m.bubbleWidthRatio).toBeLessThanOrEqual(0.8 + 0.02);
  expect(m.pageOverflowsX).toBe(false);
  // user + assistant: two tables and two code blocks
  expect(m.tables).toHaveLength(2);
  expect(m.pres).toHaveLength(2);
  for (const s of [...m.tables, ...m.pres]) {
    expect(s, "block has no horizontal scroller").not.toBeNull();
    expect(s!.insidePane, "scroller extends past the pane").toBe(true);
    expect(s!.scrolls, "wide block does not scroll inside its own scroller").toBe(true);
  }
}

for (const width of [420, 720, 1000]) {
  test(`${width}px pane: wide table and code stay contained, before and after a resize`, async ({ page }) => {
    await load(page, width);
    expectContained(await measure(page));
    // Resize the host narrower (dock opening) and re-check.
    await page.evaluate((w) => (document.getElementById("host")!.style.width = `${Math.round(w * 0.7)}px`), width);
    await page.waitForTimeout(150);
    expectContained(await measure(page));
  });
}
