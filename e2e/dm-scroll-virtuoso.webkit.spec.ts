import { mkdtempSync, readFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { expect, test, type Page } from "@playwright/test";
import { build } from "esbuild";

/**
 * Real-WebKit check of the DM reading-point hold on the REAL `ChatMessageList`
 * with the real Virtuoso (CHE-11028). A restored DM keeps its reading point by
 * writing `scrollTop` whenever a row above it resizes. When Virtuoso keeps
 * re-measuring against that write, the correction flips sign every frame and
 * the list shakes around one offset; under a finger it also fights the
 * compositor. This bundles the list, mounts it with `page.setContent` (no app
 * server, one routed page), resizes rows above the reader and counts the `scrollTop` writes.
 * Run: `pnpm exec playwright test -c playwright.dm-scroll-virtuoso.config.ts`.
 */

const root = path.resolve(import.meta.dirname, "..");

async function bundle(): Promise<string> {
  const outfile = path.join(mkdtempSync(path.join(tmpdir(), "dm-virtuoso-")), "mount.js");
  await build({
    stdin: {
      contents: `
        import { createElement, useState } from "react";
        import { createRoot } from "react-dom/client";
        import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
        import { I18nProvider } from "@multica/core/i18n/react";
        import enChat from "./locales/en/chat.json";
        import { ScrollRestorationProvider } from "./platform";
        import { ChatMessageList } from "./chat/components/chat-message-list";
        const messages = Array.from({ length: 60 }, (_, i) => ({
          id: "m" + i, chat_session_id: "s1", role: i % 2 ? "assistant" : "user",
          content: ("message " + i + " ").repeat(12 + (i % 5) * 10), task_id: null,
          created_at: "2026-10-01T10:00:00Z",
        }));
        const store = new Map([["chat::s1", JSON.stringify({ itemId: "m30", offsetInItemPx: 40, atLiveEnd: false })]]);
        const adapter = {
          get: () => undefined,
          getViewState: (k) => store.get(k),
          setViewState: (k, v) => (v === undefined ? store.delete(k) : store.set(k, v)),
        };
        const older = Array.from({ length: 20 }, (_, i) => ({
          id: "old" + i, chat_session_id: "s1", role: i % 2 ? "assistant" : "user",
          content: ("older message " + i + " ").repeat(10), task_id: null,
          created_at: "2026-10-01T09:00:00Z",
        }));
        function Demo() {
          const [items, setItems] = useState(messages);
          const [fetching, setFetching] = useState(false);
          window.prependOlder = () => {
            setFetching(true);
            setTimeout(() => { setItems((current) => [...older, ...current]); setFetching(false); }, 150);
          };
          return createElement(I18nProvider, { locale: "en", resources: { en: { chat: enChat } } },
            createElement(QueryClientProvider, { client: new QueryClient() },
              createElement(ScrollRestorationProvider, { adapter },
                createElement("div", { style: { height: 600, display: "flex", flexDirection: "column" } },
                  createElement(ChatMessageList, { sessionId: "s1", messages: items, hasOlderMessages: true,
                    isFetchingOlderMessages: fetching, pendingTask: null, availability: undefined })))));
        }
        let root;
        window.mount = () => { root = createRoot(document.getElementById("root")); root.render(createElement(Demo)); };
        window.unmount = () => { root.unmount(); };`,
      resolveDir: path.join(root, "packages/views"),
      loader: "tsx",
    },
    bundle: true,
    platform: "browser",
    format: "iife",
    jsx: "automatic",
    outfile,
    absWorkingDir: root,
    loader: { ".css": "empty", ".svg": "dataurl", ".png": "dataurl", ".woff2": "dataurl" },
    define: { "process.env.NODE_ENV": '"development"' },
    logLevel: "error",
  });
  return readFileSync(outfile, "utf8");
}

// The bundle drops the app's stylesheet; the list only needs its flex column and scroll box.
const LAYOUT_CSS = `
  .flex{display:flex}.flex-col{flex-direction:column}.flex-1{flex:1 1 0%}.min-h-0{min-height:0}
  .relative{position:relative}.h-5{height:1.25rem}.h-0{height:0}.shrink-0{flex-shrink:0}.items-center{align-items:center}.justify-center{justify-content:center}.overflow-hidden{overflow:hidden}.overflow-y-auto{overflow-y:auto}
  [data-tab-scroll-root]{overflow-y:auto}
  *{overflow-anchor:none}`; // WebKit has no scroll anchoring; make Chromium match

const frames = (page: Page, n: number) =>
  page.evaluate(
    (count) =>
      new Promise<void>((resolve) => {
        const step = (left: number) => (left ? requestAnimationFrame(() => step(left - 1)) : resolve());
        step(count);
      }),
    n,
  );

type W = Window & {
  mount: () => void;
  unmount: () => void;
  writes: number[];
  growAbove: (px: number) => void;
  hydrateInlineChip: () => number;
  anchorParagraph: HTMLParagraphElement;
  prependOlder: () => void;
};

test.beforeEach(async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 700 });
  // A real origin: the app reads storage, which about:blank (page.setContent) refuses.
  await page.route("http://dm.test/", (route) =>
    route.fulfill({ contentType: "text/html", body: `<!doctype html><html><head><style>${LAYOUT_CSS}</style></head><body style="margin:0"><div id="root"></div></body></html>` }),
  );
  await page.goto("http://dm.test/");
  await page.addScriptTag({ content: await bundle() });
  await page.evaluate(() => (window as unknown as W).mount());
  await page.waitForSelector("[data-tab-scroll-root] [data-message-id]");
  await page.waitForTimeout(1500); // the restore settles on its own (RESTORE_SETTLE_MS)
  // The reader takes over from the restore: input, then a scroll. The list anchors on the row at the top.
  await page.evaluate(() => {
    const el = document.querySelector<HTMLElement>("[data-tab-scroll-root]")!;
    el.dispatchEvent(new Event("wheel"));
    el.scrollTop -= 150;
  });
  await frames(page, 6);
  await page.evaluate(() => {
    const w = window as unknown as W;
    const el = document.querySelector<HTMLElement>("[data-tab-scroll-root]")!;
    // Every write to scrollTop from now on is a correction (or the reader).
    const native = Object.getOwnPropertyDescriptor(Element.prototype, "scrollTop")!;
    w.writes = [];
    Object.defineProperty(el, "scrollTop", {
      configurable: true,
      get: () => native.get!.call(el),
      set: (v: number) => {
        w.writes.push(v - native.get!.call(el));
        native.set!.call(el, v);
      },
    });
    // The row above the reader whose height Virtuoso keeps re-measuring: it
    // grows then shrinks, one step per frame, so the hold's correction flips sign.
    const top = el.getBoundingClientRect().top;
    const target = [...el.querySelectorAll<HTMLElement>("[data-message-id]")]
      .filter((row) => row.getBoundingClientRect().bottom <= top)
      .at(-1)!; // the row just above the reader, the same one on every step
    const natural = target.getBoundingClientRect().height;
    w.growAbove = (px: number) => {
      target.style.minHeight = px ? `${natural + px}px` : "";
    };
    w.hydrateInlineChip = () => {
      const row = [...el.querySelectorAll<HTMLElement>("[data-message-id]")]
        .find((candidate) => candidate.getBoundingClientRect().bottom > top)!;
      const paragraph = row.querySelector("p");
      const text = paragraph && [...paragraph.childNodes].find(
        (node) => node.nodeType === Node.TEXT_NODE && !!node.textContent?.trim(),
      );
      if (!paragraph || !text) throw new Error("visible message has no paragraph text to hydrate");
      const before = paragraph.getBoundingClientRect().top;
      w.anchorParagraph = paragraph;
      const spacer = document.createElement("div");
      spacer.style.height = "60px";
      paragraph.parentElement!.insertBefore(spacer, paragraph);
      const chip = document.createElement("span");
      chip.textContent = "hydrated issue chip";
      text.replaceWith(chip);
      return before;
    };
  });
});

const writes = (page: Page) => page.evaluate(() => (window as unknown as W).writes);
// One resize per animation frame, inside the page: the 30-60 Hz pace of the shake on a phone.
const oscillate = (page: Page, steps: number) =>
  page.evaluate(
    (count) =>
      new Promise<void>((resolve) => {
        const w = window as unknown as W;
        const step = (i: number) => {
          if (i === count) return setTimeout(resolve, 100);
          w.growAbove(i % 2 ? 0 : 80);
          requestAnimationFrame(() => step(i + 1));
        };
        step(0);
      }),
    steps,
  );

test("a row that grows above the reader is corrected once, by its growth", async ({ page }) => {
  await page.evaluate(() => (window as unknown as W).growAbove(80));
  await frames(page, 6);
  const w = await writes(page);
  expect(w).toHaveLength(1);
  expect(Math.abs(w[0]! - 80)).toBeLessThanOrEqual(2);
});

test("no scrollTop write under the reader's finger", async ({ page }) => {
  await page.evaluate(() => {
    const el = document.querySelector("[data-tab-scroll-root]")!;
    const t = [{ identifier: 1, clientY: 300 }];
    el.dispatchEvent(Object.assign(new Event("touchstart", { bubbles: true }), { touches: t, changedTouches: t }));
  });
  await oscillate(page, 8);
  expect(await writes(page)).toEqual([]);
});

test("keeps the reading block in place when async hydration replaces its text", async ({ page }) => {
  const before = await page.evaluate(() => (window as unknown as W).hydrateInlineChip());
  await frames(page, 8);
  const after = await page.evaluate(() => (window as unknown as W).anchorParagraph.getBoundingClientRect().top);
  expect(Math.abs(after - before)).toBeLessThanOrEqual(2);
});

// A row that straddles the viewport top hydrates a chip: the spacer above the reading paragraph grows
// the row while the paragraph's own text shrinks (net row delta < 0). Real Virtuoso also compensates a
// resize of a row above the viewport bottom with its own `scrollBy` while the reader scrolls up, so the
// hold and Virtuoso write the same scroller.
const straddleCase = (name: string, shrinkText: boolean) =>
  test(name, async ({ page }) => {
    // Virtuoso only compensates resizes while the reader scrolls up: pass a tall paragraph going down,
    // then come back up to it so it straddles the viewport top by 8px.
    await page.evaluate(() => {
      const w = window as unknown as W & { tall: HTMLElement };
      const el = document.querySelector<HTMLElement>("[data-tab-scroll-root]")!;
      el.dispatchEvent(new Event("wheel"));
      const top = el.getBoundingClientRect().top;
      w.tall = [...el.querySelectorAll<HTMLElement>("[data-message-id] p")].find(
        (candidate) => candidate.getBoundingClientRect().height > 120 && candidate.getBoundingClientRect().top > top,
      )!;
      el.scrollTop += w.tall.getBoundingClientRect().top - top + 60;
    });
    await frames(page, 8);
    await page.evaluate(() => {
      const w = window as unknown as W & { tall: HTMLElement };
      const el = document.querySelector<HTMLElement>("[data-tab-scroll-root]")!;
      el.dispatchEvent(new Event("wheel"));
      el.scrollTop += w.tall.getBoundingClientRect().top - el.getBoundingClientRect().top + 8;
    });
    await frames(page, 8);
    // Virtuoso compensates a resize only within 50 ms of an upward scroll, and the scroll event of a
    // reader moving in the frame a chip hydrates arrives before the resize is observed: do both at once.
    const before = await page.evaluate((shrink) => {
      const w = window as unknown as W;
      const el = document.querySelector<HTMLElement>("[data-tab-scroll-root]")!;
      el.dispatchEvent(new Event("wheel"));
      el.scrollTop -= 1;
      const top = el.getBoundingClientRect().top;
      const row = [...el.querySelectorAll<HTMLElement>("[data-message-id]")].find((r) => r.getBoundingClientRect().bottom > top)!;
      const paragraph = row.querySelector("p")!;
      w.anchorParagraph = paragraph;
      const before = paragraph.getBoundingClientRect().top;
      const spacer = document.createElement("div");
      spacer.style.height = "60px";
      paragraph.parentElement!.insertBefore(spacer, paragraph);
      if (shrink) {
        const text = [...paragraph.childNodes].find((n) => n.nodeType === Node.TEXT_NODE && !!n.textContent?.trim())!;
        const chip = document.createElement("span");
        chip.textContent = "hydrated issue chip";
        text.replaceWith(chip);
      }
      return before;
    }, shrinkText);
    await frames(page, 10);
    const after = await page.evaluate(() => (window as unknown as W).anchorParagraph.getBoundingClientRect().top);
    expect(Math.abs(after - before)).toBeLessThanOrEqual(2);
  });

straddleCase("holds the reading paragraph when a straddling row grows above it and its text shrinks", true);
straddleCase("holds the reading paragraph when a straddling row only grows above it", false);

// Leaving the DM and coming back (a kept-alive tab, DM -> issue -> Back) hides the list and shows it again:
// its rows measure 0 and then their height, with no reader input behind the scroll events in between.
test("a list hidden and shown again keeps the reading point", async ({ page }) => {
  const before = await page.evaluate(() => {
    const el = document.querySelector<HTMLElement>("[data-tab-scroll-root]")!;
    el.dispatchEvent(new Event("wheel"));
    el.scrollTop -= 40;
    const top = el.getBoundingClientRect().top;
    const row = [...el.querySelectorAll<HTMLElement>("[data-message-id]")].find((r) => r.getBoundingClientRect().bottom > top)!;
    (window as unknown as { reading: HTMLElement }).reading = row;
    return row.getBoundingClientRect().top;
  });
  await frames(page, 6);
  await page.evaluate(() => (document.getElementById("root")!.style.display = "none"));
  await frames(page, 6);
  await page.evaluate(() => (document.getElementById("root")!.style.display = ""));
  await frames(page, 20);
  const after = await page.evaluate(() => (window as unknown as { reading: HTMLElement }).reading.getBoundingClientRect().top);
  expect(Math.abs(after - before)).toBeLessThanOrEqual(2);
});

// Wheel input reaches the list before its scroll event, and the anchor captured on that input is still
// where the reader was. A Virtuoso `scrollBy` landing in between (rows mounting above measure as the
// reader scrolls up) must not make the hold pull the reader's own scroll back (mobile Safari
// DM -> issue -> Back drifted by hundreds of px).
test("a Virtuoso scrollBy between the reader's input and its scroll event does not undo the scroll", async ({ page }) => {
  const result = await page.evaluate(async () => {
    const el = document.querySelector<HTMLElement>("[data-tab-scroll-root]")!;
    const start = el.scrollTop;
    el.dispatchEvent(new Event("wheel"));
    el.scrollTop -= 300; // the reader's scroll; its scroll event is still queued
    el.scrollBy({ top: -10, behavior: "auto" }); // Virtuoso compensating a row it just measured above
    await new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)));
    return { moved: el.scrollTop - start };
  });
  expect(Math.abs(result.moved - -310)).toBeLessThanOrEqual(2);
});

// DM -> issue -> Back (mobile Safari gate): the list unmounts mid-reading and mounts again from the saved
// anchor. The reader scrolls up by wheel steps, as `scrollRootBy` does, then the page remounts the list.
test("remounting the list restores the reading point the reader left", async ({ page }) => {
  const top = (id: string) =>
    page.evaluate((target) => {
      const row = document.querySelector<HTMLElement>(`[data-message-id="${target}"]`);
      return row ? row.getBoundingClientRect().top : null;
    }, id);
  for (let i = 0; i < 6; i++) {
    await page.evaluate(() => {
      const el = document.querySelector<HTMLElement>("[data-tab-scroll-root]")!;
      el.dispatchEvent(new Event("wheel"));
      el.scrollTop += -300;
    });
    await page.waitForTimeout(80);
  }
  const target = await page.evaluate(() => {
    const el = document.querySelector<HTMLElement>("[data-tab-scroll-root]")!;
    const row = [...el.querySelectorAll<HTMLElement>("[data-message-id]")].find((r) => {
      const t = r.getBoundingClientRect().top;
      return t > 80 && t < 450;
    })!;
    return row.dataset.messageId!;
  });
  await page.waitForTimeout(500);
  const before = await top(target);
  expect(before).not.toBeNull();
  await page.evaluate(() => (window as unknown as W).unmount());
  await frames(page, 4);
  await page.evaluate(() => (window as unknown as W).mount());
  await page.waitForSelector(`[data-tab-scroll-root] [data-message-id="${target}"]`);
  await page.waitForTimeout(1500);
  const after = await top(target);
  expect(after).not.toBeNull();
  expect(Math.abs(after! - before!)).toBeLessThanOrEqual(4);
});

// The loading slot is reserved while older messages exist, so the fetch toggling changes no height.
const prependCase = (name: string, toTop: boolean) =>
  test(name, async ({ page }) => {
    if (toTop) {
      await page.evaluate(() => {
        const el = document.querySelector<HTMLElement>("[data-tab-scroll-root]")!;
        el.dispatchEvent(new Event("wheel"));
        el.scrollTop = 0;
      });
      await frames(page, 10);
      await page.waitForSelector('[data-tab-scroll-root] [data-message-id="m0"]');
    }
    const before = await page.evaluate(() => {
      const el = document.querySelector<HTMLElement>("[data-tab-scroll-root]")!;
      const top = el.getBoundingClientRect().top;
      const row = [...el.querySelectorAll<HTMLElement>("[data-message-id]")]
        .find((candidate) => candidate.getBoundingClientRect().bottom > top)!;
      const slot = el.querySelector<HTMLElement>("[data-older-loading-slot]")!;
      (window as unknown as W).anchorParagraph = row.querySelector("p")!;
      return { id: row.dataset.messageId!, top: row.getBoundingClientRect().top, slotHeight: slot.getBoundingClientRect().height };
    });
    expect(before.slotHeight).toBe(20);
    await page.evaluate(() => (window as unknown as W).prependOlder());
    await frames(page, 3); // inside the 150 ms fetch
    const during = await page.evaluate(() => {
      const slot = document.querySelector<HTMLElement>("[data-older-loading-slot]")!;
      return { height: slot.getBoundingClientRect().height, text: slot.textContent };
    });
    expect(during.text).not.toBe("");
    expect(during.height).toBe(before.slotHeight);
    await page.waitForTimeout(250);
    await frames(page, 8);
    const after = await page.evaluate((id) => {
      const el = document.querySelector<HTMLElement>("[data-tab-scroll-root]")!;
      const row = el.querySelector<HTMLElement>(`[data-message-id="${CSS.escape(id)}"]`)!;
      const slot = el.querySelector<HTMLElement>("[data-older-loading-slot]")!;
      return { top: row.getBoundingClientRect().top, slotHeight: slot.getBoundingClientRect().height };
    }, before.id);
    expect(Math.abs(after.top - before.top)).toBeLessThanOrEqual(2);
    expect(after.slotHeight).toBe(before.slotHeight);
  });

prependCase("keeps the visible message fixed while older same-day messages prepend", false);
// m0 carries the day separator; the prepend moves it to the older row (dayStart flips).
prependCase("keeps the oldest loaded message fixed when the day separator moves", true);

// The sign-alternating shake (CHE-11028): a row above the reader re-measures every frame, +80 then back.
// Converged = few corrections, at most one sign flip, and the reading point is on the same row afterwards.
// Desktop WebKit gives the same counts on the list from main, so this is a convergence bound, not a red test:
// the red test for the alternating guard is the unit test in chat-message-list.row-growth.test.tsx.
test("a row that re-measures every frame does not shake the reader", async ({ page }) => {
  const reading = () =>
    page.evaluate(() => {
      const el = document.querySelector<HTMLElement>("[data-tab-scroll-root]")!;
      const top = el.getBoundingClientRect().top;
      const row = [...el.querySelectorAll<HTMLElement>("[data-message-id]")].find((r) => r.getBoundingClientRect().bottom > top)!;
      return { id: row.dataset.messageId, off: Math.round(row.getBoundingClientRect().top - top) };
    });
  const before = await reading();
  await oscillate(page, 24); // 24 frames, ends on the natural height
  await frames(page, 10);
  const w = await writes(page);
  const flips = w.filter((v, i) => i && Math.sign(v) !== Math.sign(w[i - 1]!)).length;
  console.log(`corrections=${w.length} alternating=${flips} writes=${JSON.stringify(w.map(Math.round))}`);
  expect(w.length).toBeLessThanOrEqual(2);
  expect(flips).toBeLessThanOrEqual(1);
  expect(await reading()).toEqual(before);
});
