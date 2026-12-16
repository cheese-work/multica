import { mkdtempSync, readFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { expect, test, type Page } from "@playwright/test";
import { build } from "esbuild";

/**
 * Real-WebKit check of the DM live-end latch on a touch flick (CHE-11028). On
 * iPhone Safari the flick's first `scroll` event, and the toolbar-collapse
 * resize, land AFTER `touchend` and after the frame that spent the input
 * claim. The real `useStickToBottom` hook used to read both as a system shift
 * and pin the reader back to the bottom. This bundles the real hook, mounts it
 * on a real scroller with `page.setContent` (no app server) and counts pins.
 * Run: `pnpm exec playwright test -c playwright.dm-scroll-webkit.config.ts`.
 */

const root = path.resolve(import.meta.dirname, "..");

async function bundle(): Promise<string> {
  const outfile = path.join(mkdtempSync(path.join(tmpdir(), "dm-scroll-")), "mount.js");
  await build({
    stdin: {
      contents: `
        import { createElement, useState } from "react";
        import { createRoot } from "react-dom/client";
        import { useStickToBottom } from "./chat/components/stick-to-bottom";
        window.pins = 0;
        const Scroller = () => {
          const [el, setEl] = useState(null);
          useStickToBottom(el, () => { window.pins += 1; });
          return createElement("div", { id: "s", ref: setEl, style: { height: 600, overflow: "auto" } },
            createElement("div", { style: { height: 5000 } }));
        };
        window.mount = () => createRoot(document.getElementById("root")).render(createElement(Scroller));`,
      resolveDir: path.join(root, "packages/views"),
      loader: "tsx",
    },
    bundle: true,
    platform: "browser",
    format: "iife",
    jsx: "automatic",
    outfile,
    absWorkingDir: root,
    logLevel: "error",
  });
  return readFileSync(outfile, "utf8");
}

const frames = (page: Page, n: number) =>
  page.evaluate(
    (count) =>
      new Promise<void>((resolve) => {
        const step = (left: number) => (left ? requestAnimationFrame(() => step(left - 1)) : resolve());
        step(count);
      }),
    n,
  );

/** A reader at the live end who flicks the list away, up to the moment the finger lifts. */
async function flickAndLift(page: Page) {
  await page.evaluate(() => {
    const el = document.getElementById("s")!;
    el.scrollTop = el.scrollHeight;
  });
  await frames(page, 3);
  await page.evaluate(() => {
    const el = document.getElementById("s")!;
    const touch = (type: string, y: number, live = true) => {
      const t = [{ identifier: 1, clientY: y }];
      el.dispatchEvent(Object.assign(new Event(type, { bubbles: true }), { touches: live ? t : [], changedTouches: t }));
    };
    (window as unknown as { liftFinger: () => void }).liftFinger = () => touch("touchend", 360, false);
    touch("touchstart", 300);
    touch("touchmove", 360); // finger down: content scrolls up, away from the live end
  });
  await frames(page, 2); // WebKit's compositor has not scrolled yet; the claim is spent
  await page.evaluate(() => (window as unknown as { liftFinger: () => void }).liftFinger());
  await page.evaluate(() => ((window as unknown as { pins: number }).pins = 0));
}

test.beforeEach(async ({ page }) => {
  await page.setContent(`<!doctype html><html><body style="margin:0"><div id="root"></div></body></html>`);
  await page.addScriptTag({ content: await bundle() });
  await page.evaluate(() => (window as unknown as { mount: () => void }).mount());
  await page.waitForSelector("#s");
});

const pins = (page: Page) => page.evaluate(() => (window as unknown as { pins: number }).pins);

test("a flick whose first scroll lands after touchend is not pinned back", async ({ page }) => {
  await flickAndLift(page);
  const before = await page.evaluate(() => document.getElementById("s")!.scrollTop);
  await page.evaluate(() => {
    document.getElementById("s")!.scrollTop -= 80; // the compositor's momentum scroll arrives
  });
  await frames(page, 4);
  expect(await pins(page)).toBe(0);
  expect(await page.evaluate(() => document.getElementById("s")!.scrollTop)).toBe(before - 80);
});

test("a toolbar-collapse resize during the coast is not pinned back", async ({ page }) => {
  await flickAndLift(page);
  await page.evaluate(() => {
    document.getElementById("s")!.style.height = "540px"; // Safari toolbar collapses
  });
  await frames(page, 4);
  expect(await pins(page)).toBe(0);
});

test("a system shift after the coast is still pinned back", async ({ page }) => {
  await flickAndLift(page);
  await page.waitForTimeout(600);
  await page.evaluate(() => {
    document.getElementById("s")!.scrollTop -= 300; // no input behind it
  });
  await frames(page, 4);
  expect(await pins(page)).toBeGreaterThan(0);
});
