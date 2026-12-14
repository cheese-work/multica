import { mkdtempSync, readFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { expect, test, type Page } from "@playwright/test";
import { build } from "esbuild";

/**
 * Real-WebKit check of `useVisualViewportKeyboard` (CHE-12849). On iOS Safari
 * the keyboard pans the page and getBoundingClientRect() shifts with it; the
 * old code mixed that with vv.offsetTop and collapsed the chat panel to ~105px.
 * This bundles the real hook (set HOOK_SRC to bundle another copy, e.g. the
 * pre-fix file as a control), stubs ONLY window.visualViewport, and measures
 * in a real WebKit at the iPhone 402x874 @3x profile. No app server.
 * Run: `pnpm exec playwright test -c playwright.chat-vv-webkit.config.ts`.
 */

const root = path.resolve(import.meta.dirname, "..");
const hookSrc = process.env.HOOK_SRC ?? "./chat/components/use-visual-viewport-keyboard";

async function bundle(): Promise<string> {
  const outfile = path.join(mkdtempSync(path.join(tmpdir(), "chat-vv-")), "mount.js");
  await build({
    stdin: {
      contents: `
        import { createElement, useRef } from "react";
        import { createRoot } from "react-dom/client";
        import { useVisualViewportKeyboard } from ${JSON.stringify(hookSrc)};
        const Overlay = () => {
          const ref = useRef(null);
          const kb = useVisualViewportKeyboard(ref);
          window.kb = kb;
          const style = kb
            ? { position: "absolute", left: 0, right: 0, bottom: kb.occludedBottom, height: kb.viewportHeight,
                background: "rgba(0,160,90,.55)", outline: "2px solid #0a0" }
            : { position: "absolute", left: 0, right: 0, bottom: 0, height: 60, background: "rgba(120,120,120,.4)" };
          return createElement("div", { id: "ov", ref, style, "data-keyboard-open": kb ? "" : undefined }, kb ? "overlay " + kb.viewportHeight + "px" : "keyboard closed");
        };
        window.mount = () => createRoot(document.getElementById("root")).render(createElement(Overlay));`,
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

type Kb = { occludedBottom: number; viewportHeight: number } | null;
type Rects = { docTop: number; boxTop: number; boxBottom: number; scrollY: number };

/**
 * Shell = 874px tall with 62px top / 34px bottom padding (the safe-area insets);
 * #box is the overlay's containing block, so it stops short of the layout
 * viewport by those insets, as in the app. The shell drops its bottom padding
 * while the overlay carries data-keyboard-open (the hook re-measures through
 * its ResizeObserver). Filler below makes the page scrollable.
 */
const PAGE = `<!doctype html><html><head><meta name="viewport" content="width=device-width, initial-scale=1, viewport-fit=cover">
<style>
  html,body{margin:0}
  #shell{height:874px;box-sizing:border-box;padding:62px 0 34px;display:flex;background:#222}
  #box{position:relative;flex:1;background:#335}
  /* dashboard-layout.tsx: has-data-[keyboard-open]:pb-0 */
  #shell:has([data-keyboard-open]){padding-bottom:0}
  #filler{height:900px}
  /* Desktop WebKit reports env(safe-area-inset-*) as 0: force the probe to the iPhone values. */
  [data-safe-area-probe]{padding-top:62px !important;padding-bottom:34px !important}
</style></head><body>
<div id="shell"><div id="box"><div id="root"></div></div></div><div id="filler"></div></body></html>`;

async function setup(page: Page) {
  await page.setContent(PAGE);
  // Stub ONLY window.visualViewport; layout, scrolling and rects stay real WebKit.
  await page.evaluate(() => {
    const vv = Object.assign(new EventTarget(), { height: 874, offsetTop: 0, pageTop: 0, scale: 1 });
    Object.defineProperty(window, "visualViewport", { value: vv, configurable: true });
    (window as unknown as { vv: typeof vv }).vv = vv;
  });
  await page.addScriptTag({ content: await bundle() });
  await page.evaluate(() => (window as unknown as { mount: () => void }).mount());
}

const rects = (page: Page) =>
  page.evaluate<Rects>(() => {
    const box = document.getElementById("box")!.getBoundingClientRect();
    return {
      docTop: document.documentElement.getBoundingClientRect().top,
      boxTop: box.top,
      boxBottom: box.bottom,
      scrollY: window.scrollY,
    };
  });

/** Opens the keyboard: the page pans by 374 and the visual viewport shrinks to 500. */
async function openKeyboard(page: Page, offsetTop: number) {
  await page.evaluate((ot) => {
    window.scrollTo(0, 374);
    const w = window as unknown as { vv: Record<string, number> & EventTarget };
    w.vv.height = 500;
    w.vv.pageTop = 374;
    w.vv.offsetTop = ot;
    w.vv.dispatchEvent(new Event("resize"));
  }, offsetTop);
  await page.evaluate(() => new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r))));
}

const kb = (page: Page) => page.evaluate(() => (window as unknown as { kb: Kb }).kb);

test.beforeEach(async ({ page }) => setup(page));

test("WebKit viewport profile is iPhone 402x874 @3x", async ({ page }) => {
  const m = await page.evaluate(() => ({
    w: window.innerWidth,
    h: window.innerHeight,
    dpr: window.devicePixelRatio,
    clientHeight: document.documentElement.clientHeight,
  }));
  expect(m).toEqual({ w: 402, h: 874, dpr: 3, clientHeight: 874 });
  expect(await kb(page)).toBeNull();
});

for (const offsetTop of [0, 374]) {
  test(`pan 374 (vv.offsetTop ${offsetTop}): panel is ~438px, never ~105px, flush above the visual viewport bottom`, async ({ page }, testInfo) => {
    const before = await rects(page);
    await openKeyboard(page, offsetTop);
    const after = await rects(page);
    const result = await kb(page);
    testInfo.annotations.push({ type: "rects-before", description: JSON.stringify(before) });
    testInfo.annotations.push({ type: "rects-after", description: JSON.stringify(after) });
    testInfo.annotations.push({ type: "kb", description: JSON.stringify(result) });
    console.log(`[webkit] offsetTop=${offsetTop} before=${JSON.stringify(before)} after=${JSON.stringify(after)} kb=${JSON.stringify(result)}`);
    // The premise: real WebKit rects shift with the pan.
    expect(after.docTop - before.docTop).toBe(-374);
    expect(after.boxTop - before.boxTop).toBe(-374);
    expect(result).not.toBeNull();
    expect(Math.abs(result!.viewportHeight - 438)).toBeLessThanOrEqual(1);
    expect(result!.viewportHeight).not.toBeLessThan(200);
    expect(result!.occludedBottom).toBe(0);
    // The overlay's real bottom edge sits on the visual viewport's bottom (page y 874).
    const ovBottom = await page.evaluate(
      () => document.getElementById("ov")!.getBoundingClientRect().bottom - document.documentElement.getBoundingClientRect().top,
    );
    expect(Math.abs(ovBottom - 874)).toBeLessThanOrEqual(1);
    if (offsetTop === 374) await page.screenshot({ path: testInfo.outputPath("ios-keyboard-402x874.png") });
  });
}

test("keyboard closed again reports null", async ({ page }) => {
  await openKeyboard(page, 374);
  await page.evaluate(() => {
    window.scrollTo(0, 0);
    const w = window as unknown as { vv: Record<string, number> & EventTarget };
    w.vv.height = 874;
    w.vv.pageTop = 0;
    w.vv.offsetTop = 0;
    w.vv.dispatchEvent(new Event("resize"));
  });
  await page.evaluate(() => new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r))));
  expect(await kb(page)).toBeNull();
});

/**
 * The [data-app-shell] class string (dashboard-layout.tsx) with its Tailwind
 * utilities written out: h-dvh, min-h-0 (beats SidebarProvider's min-h-svh),
 * overflow-hidden and the safe-area padding, border-box as in Tailwind preflight.
 */
const shellCss = (minH: string, overflow: string) => `
  *{box-sizing:border-box} html,body{margin:0}
  #app{display:flex;height:100dvh;min-height:${minH};overflow:${overflow};width:100%;
       padding:62px 0 34px}
  #app > div{flex:1;min-height:0}`;

test("shell: tall content cannot overflow the document with the h-dvh min-h-0 overflow-hidden classes", async ({ page }) => {
  await page.setContent(`<style>${shellCss("0px", "hidden")}</style><div id="app"><div><div style="height:3000px"></div></div></div>`);
  const m = await page.evaluate(() => ({
    scrollHeight: document.documentElement.scrollHeight,
    innerHeight: window.innerHeight,
    appHeight: document.getElementById("app")!.getBoundingClientRect().height,
  }));
  console.log(`[webkit] shell(fixed) ${JSON.stringify(m)}`);
  expect(m.scrollHeight).toBeLessThanOrEqual(m.innerHeight);
  expect(m.appHeight).toBe(m.innerHeight);
});

test("shell control: without overflow-hidden the same content does overflow the document", async ({ page }) => {
  await page.setContent(`<style>${shellCss("0px", "visible")}</style><div id="app"><div><div style="height:3000px"></div></div></div>`);
  const m = await page.evaluate(() => ({ scrollHeight: document.documentElement.scrollHeight, innerHeight: window.innerHeight }));
  console.log(`[webkit] shell(control, no overflow-hidden) ${JSON.stringify(m)}`);
  expect(m.scrollHeight).toBeGreaterThan(m.innerHeight);
});
