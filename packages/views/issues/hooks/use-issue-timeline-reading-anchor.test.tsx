import { useState } from "react";
import { act, fireEvent, render } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { anchorCorrectionDepth } from "./anchor-correction";
import { useTimelineReadingAnchor } from "./use-issue-timeline-reading-anchor";

// Row geometry is modelled from `heights`: a row resizing above the viewport
// moves every later row, exactly like layout would. The ResizeObserver stub
// only reports what the hook actually observes: the timeline wrapper when the
// total height changed, and any observed element whose own size changed.

const VIEWPORT_TOP = 100;
const ROW = 100;
let heights: number[];
let rows: HTMLElement[];
let scroller: HTMLElement;
let observerCallbacks: (() => void)[];
let observed: Set<Element>;
// Row 2 is made of two blocks: `a` (above the viewport top) and `b` (straddling it).
let blockA: HTMLElement;
let blockB: HTMLElement;
let innerA: number;
// Content above the timeline inside the same scroller (header, description).
let headerH: number;
let header: HTMLElement;
let decisionBanner: HTMLElement;
let beginLanding: ReturnType<typeof useTimelineReadingAnchor>["beginLanding"];

function Harness() {
  const [scrollEl, setScrollEl] = useState<HTMLElement | null>(null);
  const [contentEl, setContentEl] = useState<HTMLElement | null>(null);
  ({ beginLanding } = useTimelineReadingAnchor(scrollEl, contentEl));
  return (
    <div ref={setScrollEl} data-testid="scroller">
      <div data-testid="header" />
      <div id="issue-decision-banner" data-testid="decision-banner" />
      <div ref={setContentEl}>
        {heights.map((_h, i) => (
          <div key={i} data-item-index={i}>
            {i === 2 ? (
              <>
                <div data-block="a" />
                <div data-block="b" />
              </>
            ) : null}
          </div>
        ))}
      </div>
    </div>
  );
}

const rowTop = (i: number) =>
  VIEWPORT_TOP - scroller.scrollTop + headerH + heights.slice(0, i).reduce((a, b) => a + b, 0);

const total = () => heights.reduce((a, b) => a + b, 0);

function resizeHeader(px: number) {
  act(() => {
    headerH += px;
    if (observed.has(header)) for (const cb of observerCallbacks) cb();
  });
}

// Applies every change, then reports to the observer only what it watches.
function resizeAll(changes: [row: number, px: number][]) {
  act(() => {
    const before = total();
    const grew = changes.filter(([, px]) => px !== 0).map(([i]) => rows[i]!);
    for (const [i, px] of changes) heights[i]! += px;
    const wrapperResized = total() !== before && observed.has(rows[0]!.parentElement!);
    if (wrapperResized || grew.some((r) => observed.has(r))) for (const cb of observerCallbacks) cb();
  });
}
const resize = (i: number, px: number) => resizeAll([[i, px]]);

function mount(scrollTop = 250) {
  const view = render(<Harness />);
  scroller = view.getByTestId("scroller");
  scroller.getBoundingClientRect = () => ({ top: VIEWPORT_TOP, bottom: VIEWPORT_TOP + 800 }) as DOMRect;
  header = view.getByTestId("header");
  decisionBanner = view.getByTestId("decision-banner");
  headerH = 0;
  decisionBanner.getBoundingClientRect = () =>
    ({ top: VIEWPORT_TOP - scroller.scrollTop + headerH, bottom: VIEWPORT_TOP - scroller.scrollTop + headerH + 40, height: 40 }) as DOMRect;
  Object.defineProperty(scroller, "scrollTop", { value: scrollTop, writable: true, configurable: true });
  rows = Array.from(scroller.querySelectorAll<HTMLElement>("[data-item-index]"));
  rows.forEach((row, i) => {
    row.getBoundingClientRect = () =>
      ({ top: rowTop(i), bottom: rowTop(i) + heights[i]!, height: heights[i]! }) as DOMRect;
  });
  innerA = 30;
  blockA = rows[2]!.querySelector<HTMLElement>("[data-block=a]")!;
  blockB = rows[2]!.querySelector<HTMLElement>("[data-block=b]")!;
  blockA.getBoundingClientRect = () =>
    ({ top: rowTop(2), bottom: rowTop(2) + innerA, height: innerA }) as DOMRect;
  blockB.getBoundingClientRect = () =>
    ({ top: rowTop(2) + innerA, bottom: rowTop(2) + heights[2]!, height: heights[2]! - innerA }) as DOMRect;
  return view;
}

const scrollTo = (top: number) => {
  scroller.scrollTop = top;
  fireEvent.scroll(scroller);
};

// Records every `scrollTop` write with whether the anchor marker was set, the
// same signal the browser write log reads (CHE-10210).
function recordWrites() {
  let value = scroller.scrollTop;
  const writes: { top: number; anchor: boolean }[] = [];
  Object.defineProperty(scroller, "scrollTop", {
    configurable: true,
    get: () => value,
    set: (v: number) => {
      value = v;
      writes.push({ top: v, anchor: anchorCorrectionDepth() > 0 });
    },
  });
  return writes;
}

beforeEach(() => {
  vi.useFakeTimers();
  heights = Array.from({ length: 6 }, () => ROW);
  observerCallbacks = [];
  observed = new Set();
  vi.stubGlobal(
    "ResizeObserver",
    class {
      constructor(cb: () => void) {
        observerCallbacks.push(cb);
      }
      observe(el: Element) {
        observed.add(el);
      }
      unobserve(el: Element) {
        observed.delete(el);
      }
      disconnect() {
        observed.clear();
      }
    },
  );
});

afterEach(() => {
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

describe("useTimelineReadingAnchor", () => {
  it("keeps the visible row's viewport offset when a row above it grows", () => {
    mount(); // row 2 straddles the viewport top, 50 px above it
    fireEvent.wheel(scroller);
    resize(0, 80);
    expect(rowTop(2) - VIEWPORT_TOP).toBe(-50);
    expect(scroller.scrollTop).toBe(330);
  });

  it("holds the reading point when row resizes above balance out and the wrapper height is unchanged", () => {
    mount();
    fireEvent.wheel(scroller);
    resizeAll([
      [0, 80],
      [4, -80],
    ]);
    expect(rowTop(2) - VIEWPORT_TOP).toBe(-50);
    expect(scroller.scrollTop).toBe(330);
  });

  it("holds the reading point inside a tall row when content above the visible text grows", () => {
    mount(); // viewport top is 20 px into block b of row 2
    fireEvent.wheel(scroller);
    act(() => {
      innerA += 80;
      heights[2]! += 80;
      for (const cb of observerCallbacks) cb();
    });
    expect(blockB.getBoundingClientRect().top - VIEWPORT_TOP).toBe(-20);
    expect(scroller.scrollTop).toBe(330);
  });

  it("holds the reading point when content above the timeline grows late", () => {
    mount();
    fireEvent.wheel(scroller);
    resizeHeader(80);
    expect(rowTop(2) - VIEWPORT_TOP).toBe(-50);
    expect(scroller.scrollTop).toBe(330);
  });

  it("holds the text below a growing block that straddles the viewport top", () => {
    mount(); // block b of row 2 straddles the viewport top and the next row is on screen
    fireEvent.wheel(scroller);
    resize(2, 80);
    expect(rowTop(3) - VIEWPORT_TOP).toBe(50);
    expect(scroller.scrollTop).toBe(330);
  });

  it("ignores growth below the visible row", () => {
    mount();
    fireEvent.wheel(scroller);
    resize(4, 80);
    expect(scroller.scrollTop).toBe(250);
  });

  it("follows the reader: the anchor moves with their scrolling", () => {
    mount();
    fireEvent.wheel(scroller);
    scrollTo(400); // row 4 now straddles the top, at -0 offset
    resize(0, 80);
    expect(scroller.scrollTop).toBe(480);
  });

  it("does nothing before the reader has scrolled (landing and restore own the position)", () => {
    mount();
    resize(0, 80);
    expect(scroller.scrollTop).toBe(250);
  });

  it("does not shift a reader who is above the list", () => {
    mount(0);
    // The header is still on screen: the first row starts below the viewport top.
    rows[0]!.getBoundingClientRect = () =>
      ({ top: VIEWPORT_TOP + 60, bottom: VIEWPORT_TOP + 160, height: ROW }) as DOMRect;
    fireEvent.wheel(scroller);
    resize(0, 80);
    expect(scroller.scrollTop).toBe(0);
  });

  it("keeps the decision banner in place when content above it grows", () => {
    mount(0);
    fireEvent.wheel(scroller);
    resizeHeader(80);
    expect(decisionBanner.getBoundingClientRect().top).toBe(VIEWPORT_TOP);
    expect(scroller.scrollTop).toBe(80);
  });

  it("stops writing when Virtuoso answers every correction with the opposite resize", () => {
    mount();
    fireEvent.wheel(scroller);
    const seen: number[] = [];
    for (let i = 0; i < 12; i++) {
      resize(0, i % 2 ? -80 : 80);
      seen.push(scroller.scrollTop);
      act(() => {
        vi.advanceTimersByTime(16);
      });
    }
    const writes = seen.filter((top, i) => top !== (i ? seen[i - 1] : 250)).length;
    expect(writes).toBeLessThanOrEqual(2);
    expect(new Set(seen.slice(-6)).size).toBe(1);
  });

  describe("write log contract (CHE-10210)", () => {
    it("marks the hook's own correction so the harness does not flag it as a late write", () => {
      mount();
      fireEvent.wheel(scroller);
      const writes = recordWrites();
      resize(0, 80);
      expect(writes.length).toBeGreaterThan(0);
      expect(writes.every((w) => w.anchor)).toBe(true);
      expect(anchorCorrectionDepth()).toBe(0);
    });

    it("leaves a genuine late app write after input unmarked, so the harness flags it", () => {
      mount();
      fireEvent.wheel(scroller);
      const writes = recordWrites();
      scroller.scrollTop = 120;
      expect(writes).toEqual([{ top: 120, anchor: false }]);
    });
  });

  describe("beginLanding", () => {
    it("reports the reader taking over once they scroll", () => {
      mount();
      const tookOver = beginLanding(Symbol("jump"));
      expect(tookOver()).toBe(false);
      fireEvent.wheel(scroller);
      expect(tookOver()).toBe(true);
    });

    it("keeps the takeover for the same landing when its effect re-runs", () => {
      mount();
      const landing = Symbol("jump");
      beginLanding(landing);
      fireEvent.keyDown(scroller, { key: "PageDown" });
      expect(beginLanding(landing)()).toBe(true);
    });

    it("starts a new landing fresh, and holds the anchor off while it runs", () => {
      mount();
      fireEvent.wheel(scroller);
      expect(beginLanding(Symbol("jump"))()).toBe(false);
      resize(0, 80); // the landing loop owns the position, not the anchor
      expect(scroller.scrollTop).toBe(250);
    });

    it("ignores keys that do not scroll", () => {
      mount();
      const tookOver = beginLanding(Symbol("jump"));
      fireEvent.keyDown(scroller, { key: "a" });
      expect(tookOver()).toBe(false);
    });
  });
});
