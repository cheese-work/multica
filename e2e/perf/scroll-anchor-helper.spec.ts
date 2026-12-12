/**
 * Self-test of the scroll-anchor meter (CHE-3231, A0).
 *
 * The scroll-stability scenarios are only worth reading if the meter can tell
 * a list that moves under the reader from one that does not. This runs the
 * meter, in assert mode, against a synthetic virtualized list with a switch:
 * content inserted above the anchor row (unstable), none (stable), or the same
 * insert with the scroll offset corrected (stable). Browser scroll anchoring is
 * off in the fixture, as it is in Virtuoso. No app, API or server.
 */
import { expect, test, type Page } from "@playwright/test";
import { assertStable, createAnchorMeter } from "./lib/scroll-anchor";
import {
  assertTotalBounded,
  countScrollToIndex,
  evaluateWriteLog,
  installWriteLog,
  trackTarget,
  TOTAL_BOUND_PX,
  type WriteEvent,
} from "./lib/scroll-write-log";
import { MockSocket } from "./lib/mock-socket";

const PAGE = `<!doctype html><body style="margin:0">
<div id="scroller" style="height:400px;overflow-y:auto;overflow-anchor:none"><div id="list"></div></div>
<script>
  const list = document.getElementById("list");
  const scroller = document.getElementById("scroller");
  const row = (id) => {
    const el = document.createElement("div");
    el.dataset.rowId = id;
    el.style.cssText = "height:50px;box-sizing:border-box;border-bottom:1px solid #ccc";
    el.textContent = id;
    return el;
  };
  for (let i = 0; i < 40; i++) list.appendChild(row("row-" + i));
  scroller.scrollTop = 500;
  window.insertAbove = (compensate) => {
    list.insertBefore(row("inserted-" + Math.random()), list.firstChild);
    if (compensate) scroller.scrollTop += 50;
  };
  // Re-keys the row at the top of the viewport; every other row stays put.
  window.replaceTopRow = () => {
    const rows = [...list.children];
    const top = rows.find((el) => el.getBoundingClientRect().bottom > scroller.getBoundingClientRect().top);
    list.replaceChild(row("replaced-" + Math.random()), top);
  };
</script></body>`;

const options = { scroller: "#scroller", rows: "[data-row-id]", idAttr: "data-row-id" };

const nextFrames = (page: Page, n: number) =>
  page.evaluate((count) => new Promise<void>((done) => {
    const tick = (left: number) => (left === 0 ? done() : requestAnimationFrame(() => tick(left - 1)));
    tick(count);
  }), n);

async function measure(page: Page, action: "none" | "insert" | "insert-compensated" | "replace-top") {
  await page.setContent(PAGE);
  await nextFrames(page, 3);
  const meter = createAnchorMeter(page, options);
  await meter.start();
  await nextFrames(page, 3);
  if (action === "replace-top") {
    await page.evaluate(() => (window as unknown as { replaceTopRow: () => void }).replaceTopRow());
  } else if (action !== "none") {
    await page.evaluate((compensate) => (window as unknown as {
      insertAbove: (c: boolean) => void;
    }).insertAbove(compensate), action === "insert-compensated");
  }
  await nextFrames(page, 3);
  return meter.stop();
}

test("reports a jump when content is inserted above the anchor row", async ({ page }) => {
  const summary = await measure(page, "insert");
  expect(summary.jump_count, JSON.stringify(summary)).toBeGreaterThan(0);
  expect(summary.max_delta_px).toBeGreaterThan(1);
});

test("reports no jump when nothing moves", async ({ page }) => {
  const summary = await measure(page, "none");
  expect(summary.frames).toBeGreaterThan(0);
  expect(summary.jump_count).toBe(0);
  expect(() => assertStable(summary)).not.toThrow();
});

test("reports no jump when the offset is corrected for the insert", async ({ page }) => {
  const summary = await measure(page, "insert-compensated");
  expect(summary.jump_count).toBe(0);
  expect(() => assertStable(summary)).not.toThrow();
});

test("reports a jump when the row the reader is on disappears and the rest stays put", async ({ page }) => {
  const summary = await measure(page, "replace-top");
  expect(summary.jump_count, JSON.stringify(summary)).toBeGreaterThan(0);
});

test("a stimulus sent with no connected socket fails instead of vanishing", () => {
  expect(() => new MockSocket().send("task:running", {})).toThrow(/not connected/);
});

/*
 * CHE-10210 stage 1: write log, target tracker, total-movement bound and
 * command counter (CHE-10209 Proof). Pure-logic cases need no page; browser
 * cases run on a synthetic scroller in the same runner.
 */

const ev = (over: Partial<WriteEvent>): WriteEvent => ({
  channel: "app", frame: 1, delta: 5, afterExit: false, anchor: false, ...over,
});

test.describe("write-log rules (pure)", () => {
  test("opposite-sign writes in one frame are flagged", () => {
    const flags = evaluateWriteLog([ev({ frame: 3, delta: 5 }), ev({ frame: 3, delta: -5, channel: "compensation" })]);
    expect(flags.opposite_sign_frames).toBe(1);
  });

  test("non-zero writes from two channels in one frame are flagged", () => {
    const flags = evaluateWriteLog([ev({ frame: 4, channel: "index", delta: 7 }), ev({ frame: 4, channel: "app", delta: 7 })]);
    expect(flags.mixed_channel_frames).toBe(1);
    expect(flags.opposite_sign_frames).toBe(0);
  });

  test("an index write after the exit is flagged, one before it is not", () => {
    expect(evaluateWriteLog([ev({ channel: "index", afterExit: true })]).late_index_writes).toBe(1);
    expect(evaluateWriteLog([ev({ channel: "index", afterExit: false })]).late_index_writes).toBe(0);
  });

  test("a non-anchor app write after the exit is flagged; the anchor correction is not", () => {
    expect(evaluateWriteLog([ev({ afterExit: true, anchor: false })]).late_app_writes).toBe(1);
    expect(evaluateWriteLog([ev({ afterExit: true, anchor: true })]).late_app_writes).toBe(0);
  });

  test("zero-delta writes never count", () => {
    const flags = evaluateWriteLog([ev({ frame: 2, delta: 0, channel: "index", afterExit: true }), ev({ frame: 2, delta: 0, channel: "app" })]);
    expect(flags).toEqual({ opposite_sign_frames: 0, mixed_channel_frames: 0, late_index_writes: 0, late_app_writes: 0 });
  });
});

test.describe("target tracker (pure)", () => {
  test("one step to the spot (30), then a slow drift to 28: 1 step, max frame move 0.5, total from spot 2", () => {
    const tops = [100, 100, 30, 29.5, 29, 28.5, 28];
    const t = trackTarget(tops.map((top, frame) => ({ frame, top })));
    expect(t.steps).toBe(1);
    expect(t.max_frame_move_px).toBeCloseTo(0.5, 5);
    expect(t.total_move_px).toBeCloseTo(2, 5);
  });

  test("a 0.5 px per frame drift for 20 frames breaks the 2 px total bound", () => {
    expect(TOTAL_BOUND_PX).toBe(2);
    const t = trackTarget(Array.from({ length: 21 }, (_, frame) => ({ frame, top: 200 - frame * 0.5 })));
    expect(t.total_move_px).toBeCloseTo(10, 5);
    expect(() => assertTotalBounded(t.total_move_px)).toThrow(/total/);
  });
});

test("the meter reports total unasked movement, and a 0.5 px per frame drift fails the total bound", async ({ page }) => {
  await page.setContent(PAGE);
  await nextFrames(page, 3);
  const meter = createAnchorMeter(page, options);
  await meter.start();
  await page.evaluate(() => new Promise<void>((done) => {
    const list = document.getElementById("list")!;
    let shift = 0;
    const tick = (left: number) => {
      if (left === 0) return done();
      shift += 0.5;
      list.style.transform = `translateY(${-shift}px)`;
      requestAnimationFrame(() => tick(left - 1));
    };
    tick(20);
  }));
  await nextFrames(page, 3);
  const summary = await meter.stop();
  expect(summary.jump_count, JSON.stringify(summary)).toBe(0);
  expect(summary.total_px, JSON.stringify(summary)).toBeGreaterThanOrEqual(9);
  expect(() => assertTotalBounded(summary.total_px)).toThrow(/total/);
});

test("the write log flags a same-frame opposite-sign pair in the browser", async ({ page }) => {
  await page.setContent(PAGE);
  await nextFrames(page, 3);
  const log = installWriteLog(page, "#scroller");
  await log.install();
  await page.evaluate(() => {
    const el = document.getElementById("scroller")!;
    el.scrollBy(0, 5);
    el.scrollBy(0, -5);
  });
  await nextFrames(page, 2);
  expect((await log.flags()).opposite_sign_frames).toBe(1);
});

test("the write log flags index and app writes that land in one frame", async ({ page }) => {
  await page.setContent(PAGE);
  await nextFrames(page, 3);
  const log = installWriteLog(page, "#scroller");
  await log.install();
  await page.evaluate(() => {
    const el = document.getElementById("scroller")!;
    el.scrollTo(0, el.scrollTop + 10);
    el.scrollTop = el.scrollTop + 10;
  });
  await nextFrames(page, 2);
  expect((await log.flags()).mixed_channel_frames).toBe(1);
});

test("the write log flags an index write and a non-anchor app write after the exit, not the anchor correction", async ({ page }) => {
  await page.setContent(PAGE);
  await nextFrames(page, 3);
  const log = installWriteLog(page, "#scroller");
  await log.install();
  await log.markLandingExit();
  await page.evaluate(() => document.getElementById("scroller")!.scrollTo(0, 600));
  await nextFrames(page, 2);
  await page.evaluate(() => { document.getElementById("scroller")!.scrollTop = 650; });
  await nextFrames(page, 2);
  await page.evaluate(() => (window as unknown as { __writeLog: { anchorWrite(px: number): void } }).__writeLog.anchorWrite(3));
  await nextFrames(page, 2);
  const flags = await log.flags();
  expect(flags.late_index_writes).toBe(1);
  expect(flags.late_app_writes).toBe(1);
});

test("a clean run has no flags: single-channel writes before any input or exit", async ({ page }) => {
  await page.setContent(PAGE);
  await nextFrames(page, 3);
  const log = installWriteLog(page, "#scroller");
  await log.install();
  await page.evaluate(() => document.getElementById("scroller")!.scrollTo(0, 540));
  await nextFrames(page, 2);
  await page.evaluate(() => { document.getElementById("scroller")!.scrollTop = 560; });
  await nextFrames(page, 2);
  expect(await log.flags()).toEqual({ opposite_sign_frames: 0, mixed_channel_frames: 0, late_index_writes: 0, late_app_writes: 0 });
});

test("the command counter counts scrollToIndex calls on the handle", async ({ page }) => {
  await page.setContent(`<script>window.__virtuoso = { scrollToIndex() {} };</script>`);
  const counter = countScrollToIndex(page, "__virtuoso");
  await counter.install();
  await page.evaluate(() => {
    const h = (window as unknown as { __virtuoso: { scrollToIndex(o: unknown): void } }).__virtuoso;
    h.scrollToIndex({ index: 1 });
    h.scrollToIndex({ index: 2 });
  });
  expect(await counter.count()).toBe(2);
});
