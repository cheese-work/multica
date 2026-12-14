import { mkdtempSync, readFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { expect, test, type Page } from "@playwright/test";
import { build } from "esbuild";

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
                display: "flex", flexDirection: "column", background: "#222", outline: "2px solid #0a0" }
            : { position: "absolute", left: 0, right: 0, bottom: 0, top: 0,
                display: "flex", flexDirection: "column", background: "#222" };
          return createElement("section", { id: "ov", ref, style, "data-keyboard-open": kb ? "" : undefined },
            createElement("header", { id: "header" }, "Chat session"),
            createElement("div", { id: "messages" }, "Message list"),
            createElement("div", { id: "composer" },
              createElement("textarea", { id: "textarea", "aria-label": "Message" }),
              createElement("button", { id: "send" }, "Send")));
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
type Geometry = {
  docTop: number;
  pageTop: number;
  shellBottomPadding: number;
  wrapperBottom: number;
  overlayTop: number;
  overlayBottom: number;
  headerTop: number;
  textareaBottom: number;
  sendBottom: number;
  keyboard: Kb;
};

const PAGE = `<!doctype html><html><head><meta name="viewport" content="width=device-width, initial-scale=1, viewport-fit=cover">
<style>
  *{box-sizing:border-box} html,body{margin:0} body{min-height:1800px}
  [data-app-shell]{height:874px;min-height:0;overflow:hidden;display:flex;flex-direction:column;padding:62px 0 34px;background:#222}
  [data-app-shell]:has([data-keyboard-open]){padding-bottom:0}
  #shell-content{display:flex;flex:1;min-height:0}
  main{position:relative;display:flex;flex:1;min-width:0;min-height:0;overflow:hidden}
  #card{position:relative;display:flex;flex:1;min-width:0;min-height:0;flex-direction:column;overflow:hidden}
  #root{display:flex;flex:1;min-height:0}
  #ov{min-height:0;overflow:hidden}
  #header{height:60px;flex:none;background:#445;color:white}
  #messages{flex:1;min-height:0;overflow:auto;color:white}
  #composer{flex:none;padding:8px;background:#334;color:white}
  #textarea{display:block;width:100%;height:72px}
  #send{display:block;height:44px;margin-top:8px}
  #filler{height:1000px}
  /* WebKit on Linux reports zero safe-area env values; preserve the iPhone probe values. */
  [data-safe-area-probe]{padding-top:62px !important;padding-bottom:34px !important}
</style></head><body>
<div data-app-shell id="shell"><div id="shell-content"><main><div id="card"><div id="root"></div></div></main></div></div><div id="filler"></div></body></html>`;

async function setup(page: Page) {
  await page.setContent(PAGE);
  await page.evaluate(() => {
    const vv = Object.assign(new EventTarget(), { height: 874, offsetTop: 0, pageTop: 0, scale: 1 });
    Object.defineProperty(window, "visualViewport", { value: vv, configurable: true });
    (window as unknown as { vv: typeof vv }).vv = vv;
  });
  await page.addScriptTag({ content: await bundle() });
  await page.evaluate(() => (window as unknown as { mount: () => void }).mount());
}

async function setViewportPan(page: Page, pageTop: number, height = 500) {
  await page.evaluate(({ pageTop: top, height: vvHeight }) => {
    window.scrollTo(0, top);
    const w = window as unknown as { vv: Record<string, number> & EventTarget };
    w.vv.height = vvHeight;
    w.vv.pageTop = top;
    w.vv.offsetTop = top;
    w.vv.dispatchEvent(new Event("resize"));
  }, { pageTop, height });
  await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))));
  // Let the shell padding change reach the hook's ResizeObserver before reading its second measurement.
  await page.waitForTimeout(100);
}

async function geometry(page: Page): Promise<Geometry> {
  return page.evaluate(() => {
    const docTop = document.documentElement.getBoundingClientRect().top;
    const pageY = (id: string, edge: "top" | "bottom") =>
      document.getElementById(id)!.getBoundingClientRect()[edge] - docTop;
    return {
      docTop,
      pageTop: (window as unknown as { vv: { pageTop: number } }).vv.pageTop,
      shellBottomPadding: parseFloat(getComputedStyle(document.getElementById("shell")!).paddingBottom),
      wrapperBottom: pageY("card", "bottom"),
      overlayTop: pageY("ov", "top"),
      overlayBottom: pageY("ov", "bottom"),
      headerTop: pageY("header", "top"),
      textareaBottom: pageY("textarea", "bottom"),
      sendBottom: pageY("send", "bottom"),
      keyboard: (window as unknown as { kb: Kb }).kb,
    };
  });
}

test.beforeEach(async ({ page }) => setup(page));

test("WebKit iPhone viewport profile is 402x874 @3x", async ({ page }) => {
  console.log(`[webkit] engine=${page.context().browser()?.version()}`);
  const m = await page.evaluate(() => ({ width: innerWidth, height: innerHeight, dpr: devicePixelRatio, clientHeight: document.documentElement.clientHeight }));
  expect(m).toEqual({ width: 402, height: 874, dpr: 3, clientHeight: 874 });
  expect((await geometry(page)).keyboard).toBeNull();
});

for (const pageTop of [0, 31, 62, 374]) {
  test(`pan ${pageTop}: header safe, composer unclipped, overlay flush`, async ({ page }, testInfo) => {
    await setViewportPan(page, pageTop);
    const m = await geometry(page);
    console.log(`[webkit] pan=${pageTop} ${JSON.stringify(m)}`);
    testInfo.annotations.push({ type: "geometry", description: JSON.stringify(m) });
    expect(m.keyboard).not.toBeNull();
    expect(m.overlayTop).toBeGreaterThanOrEqual(pageTop + 62);
    expect(m.textareaBottom).toBeLessThanOrEqual(m.wrapperBottom);
    expect(m.sendBottom).toBeLessThanOrEqual(m.wrapperBottom);
    expect(Math.abs(m.overlayBottom - (pageTop + 500))).toBeLessThanOrEqual(1);
    if (pageTop === 374) await page.screenshot({ path: testInfo.outputPath("ios-keyboard-402x874.png") });
  });
}

test("keyboard close restores shell bottom safe area and null geometry", async ({ page }) => {
  await setViewportPan(page, 374);
  await setViewportPan(page, 0, 874);
  await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))));
  const m = await geometry(page);
  console.log(`[webkit] closed ${JSON.stringify(m)}`);
  expect(m.keyboard).toBeNull();
  expect(m.shellBottomPadding).toBe(34);
});
