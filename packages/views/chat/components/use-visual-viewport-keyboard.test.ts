import { describe, it, expect, beforeEach, afterEach, vi } from "vitest";
import { act, renderHook } from "@testing-library/react";
import { useVisualViewportKeyboard } from "./use-visual-viewport-keyboard";

class FakeVisualViewport extends EventTarget {
  height: number;
  offsetTop = 0;
  pageTop: number | undefined;
  scale = 1;
  constructor(height: number) {
    super();
    this.height = height;
  }
  resize(next: Partial<Pick<FakeVisualViewport, "height" | "offsetTop" | "pageTop" | "scale">>) {
    Object.assign(this, next);
    this.dispatchEvent(new Event("resize"));
  }
}

describe("useVisualViewportKeyboard", () => {
  let vv: FakeVisualViewport;

  beforeEach(() => {
    // iOS Safari shrinks window.innerHeight together with the visual
    // viewport when the keyboard opens, so the hook must key off the stable
    // documentElement.clientHeight. Model that worst case: innerHeight
    // always mirrors the visual viewport height.
    Object.defineProperty(document.documentElement, "clientHeight", {
      configurable: true,
      value: 800,
    });
    vv = new FakeVisualViewport(800);
    Object.defineProperty(window, "innerHeight", {
      configurable: true,
      get: () => vv.height,
    });
    Object.defineProperty(window, "visualViewport", {
      configurable: true,
      value: vv,
    });
  });

  afterEach(() => {
    Reflect.deleteProperty(document.documentElement, "clientHeight");
    Reflect.deleteProperty(window, "innerHeight");
    Reflect.deleteProperty(window, "visualViewport");
  });

  it("reports null while the visual viewport matches the layout viewport", () => {
    const { result } = renderHook(() => useVisualViewportKeyboard());
    expect(result.current).toBeNull();
  });

  it("ignores small browser-chrome height changes below the keyboard threshold", () => {
    const { result } = renderHook(() => useVisualViewportKeyboard());
    act(() => vv.resize({ height: 740 }));
    expect(result.current).toBeNull();
  });

  it("reports geometry when the keyboard shrinks the visual viewport", () => {
    const { result } = renderHook(() => useVisualViewportKeyboard());
    act(() => vv.resize({ height: 500 }));
    expect(result.current).toEqual({ occludedBottom: 300, viewportHeight: 500 });
  });

  it("keeps viewportHeight while a pan moves the occluded bottom", () => {
    const { result } = renderHook(() => useVisualViewportKeyboard());
    act(() => vv.resize({ height: 500, offsetTop: 120 }));
    expect(result.current).toEqual({ occludedBottom: 180, viewportHeight: 500 });
  });

  it("still reports the keyboard after a full iOS pan (occludedBottom 0)", () => {
    const { result } = renderHook(() => useVisualViewportKeyboard());
    act(() => vv.resize({ height: 500, offsetTop: 300 }));
    expect(result.current).toEqual({ occludedBottom: 0, viewportHeight: 500 });
  });

  it("returns to null when the keyboard closes", () => {
    const { result } = renderHook(() => useVisualViewportKeyboard());
    act(() => vv.resize({ height: 500 }));
    act(() => vv.resize({ height: 800, offsetTop: 0 }));
    expect(result.current).toBeNull();
  });

  it("ignores pinch-zoom (scale != 1)", () => {
    const { result } = renderHook(() => useVisualViewportKeyboard());
    act(() => vv.resize({ height: 400, scale: 2 }));
    expect(result.current).toBeNull();
  });

  describe("measured from an overlay's containing block", () => {
    // The app shell keeps its content inside the safe area, so the box a
    // chat panel is positioned in can end above the layout viewport's
    // bottom edge (Android's navigation bar, the iPhone home indicator) and
    // start below its top edge (status bar).
    function overlayIn(box: { top: number; bottom: number }) {
      const parent = document.createElement("div");
      parent.getBoundingClientRect = () => new DOMRect(0, box.top, 400, box.bottom - box.top);
      const overlay = document.createElement("div");
      Object.defineProperty(overlay, "offsetParent", { configurable: true, value: parent });
      return { current: overlay };
    }

    it("glues the overlay to the keyboard when its box ends above the layout bottom", () => {
      const ref = overlayIn({ top: 0, bottom: 752 });
      const { result } = renderHook(() => useVisualViewportKeyboard(ref));
      act(() => vv.resize({ height: 500 }));
      expect(result.current).toEqual({ occludedBottom: 252, viewportHeight: 500 });
    });

    it("keeps the overlay below its box's top edge", () => {
      const ref = overlayIn({ top: 47, bottom: 800 });
      const { result } = renderHook(() => useVisualViewportKeyboard(ref));
      act(() => vv.resize({ height: 500 }));
      expect(result.current).toEqual({ occludedBottom: 300, viewportHeight: 453 });
    });

    it("tracks a pan against the box", () => {
      const ref = overlayIn({ top: 47, bottom: 752 });
      const { result } = renderHook(() => useVisualViewportKeyboard(ref));
      act(() => vv.resize({ height: 500, offsetTop: 120 }));
      expect(result.current).toEqual({ occludedBottom: 132, viewportHeight: 500 });
    });

    it("falls back to the layout viewport while the overlay has no containing block", () => {
      const { result } = renderHook(() =>
        useVisualViewportKeyboard({ current: document.createElement("div") }),
      );
      act(() => vv.resize({ height: 500 }));
      expect(result.current).toEqual({ occludedBottom: 300, viewportHeight: 500 });
    });
  });

  describe("iPhone 402 x 874 with the soft keyboard up (CHE-12849)", () => {
    // vv.height 500 after the ~374px keyboard; iOS pans the visual viewport
    // down by the same 374px. The app shell's content box spans the page
    // below the 62px Dynamic Island strip.
    // The shell drops its 34px bottom safe-area padding while the keyboard is
    // up (data-keyboard-open), so the box ends at the page bottom (874).
    const PAGE = { top: 62, bottom: 874 };
    const SAFE = { top: 62 };
    let originalGetComputedStyle: typeof window.getComputedStyle;

    beforeEach(() => {
      Object.defineProperty(document.documentElement, "clientHeight", {
        configurable: true,
        value: 874,
      });
      vv.height = 874;
      originalGetComputedStyle = window.getComputedStyle;
      vi.spyOn(window, "getComputedStyle").mockImplementation((el, pseudo) =>
        el instanceof HTMLElement && el.hasAttribute("data-safe-area-probe")
          ? ({ paddingTop: `${SAFE.top}px` } as CSSStyleDeclaration)
          : originalGetComputedStyle(el, pseudo),
      );
    });

    afterEach(() => {
      vi.restoreAllMocks();
      Object.defineProperty(window, "scrollY", { configurable: true, writable: true, value: 0 });
      document.documentElement.getBoundingClientRect = Element.prototype.getBoundingClientRect;
    });

    /** `shift` is how far the engine moves client rects up from page coords. */
    function overlayAt(shift: number, boxBottom = PAGE.bottom) {
      document.documentElement.getBoundingClientRect = () => new DOMRect(0, -shift, 402, 874);
      const parent = document.createElement("div");
      parent.getBoundingClientRect = () =>
        new DOMRect(0, PAGE.top - shift, 402, boxBottom - PAGE.top);
      const overlay = document.createElement("div");
      Object.defineProperty(overlay, "offsetParent", { configurable: true, value: parent });
      return { current: overlay };
    }

    it("WebKit: client rects are visual-viewport-relative (shifted by the pan)", () => {
      const ref = overlayAt(374);
      const { result } = renderHook(() => useVisualViewportKeyboard(ref));
      act(() => vv.resize({ height: 500, offsetTop: 374, pageTop: 374 }));
      expect(result.current).toEqual({ occludedBottom: 0, viewportHeight: 438 });
    });

    it("Chromium: client rects are layout-viewport-relative (scrollY 0, no shift)", () => {
      const ref = overlayAt(0);
      const { result } = renderHook(() => useVisualViewportKeyboard(ref));
      act(() => vv.resize({ height: 500, offsetTop: 374 })); // no pageTop: falls back to scrollY + offsetTop
      expect(result.current).toEqual({ occludedBottom: 0, viewportHeight: 438 });
    });

    it("Chromium scrolled by the pan: rects shift with scrollY", () => {
      Object.defineProperty(window, "scrollY", { configurable: true, value: 374 });
      const ref = overlayAt(374);
      const { result } = renderHook(() => useVisualViewportKeyboard(ref));
      act(() => vv.resize({ height: 500, offsetTop: 0 }));
      expect(result.current).toEqual({ occludedBottom: 0, viewportHeight: 438 });
    });

    it("never pushes the overlay past an overflow-hidden box (occludedBottom >= 0)", () => {
      // Before the shell's bottom padding collapses the box still ends at 840.
      const ref = overlayAt(374, 840);
      const { result } = renderHook(() => useVisualViewportKeyboard(ref));
      act(() => vv.resize({ height: 500, offsetTop: 374, pageTop: 374 }));
      expect(result.current).toEqual({ occludedBottom: 0, viewportHeight: 404 });
    });

    it("re-measures when the box grows after the shell padding collapses", () => {
      let notify: () => void = () => {};
      vi.stubGlobal(
        "ResizeObserver",
        class {
          constructor(cb: () => void) {
            notify = cb;
          }
          observe() {}
          disconnect() {}
        },
      );
      let boxBottom = 840;
      const ref = overlayAt(374, boxBottom);
      const parent = ref.current.offsetParent as HTMLElement;
      parent.getBoundingClientRect = () => new DOMRect(0, PAGE.top - 374, 402, boxBottom - PAGE.top);
      const { result } = renderHook(() => useVisualViewportKeyboard(ref));
      act(() => vv.resize({ height: 500, offsetTop: 374, pageTop: 374 }));
      expect(result.current).toEqual({ occludedBottom: 0, viewportHeight: 404 });
      boxBottom = 874;
      act(() => notify());
      expect(result.current).toEqual({ occludedBottom: 0, viewportHeight: 438 });
      vi.unstubAllGlobals();
    });

    it.each([
      // pageTop, expected top of the overlay below the unsafe strip
      [0, 62],
      [31, 93],
      [62, 124],
      [374, 436],
    ])("keeps the header below the unsafe strip at pageTop %i", (pageTop, top) => {
      const ref = overlayAt(pageTop);
      const { result } = renderHook(() => useVisualViewportKeyboard(ref));
      act(() => vv.resize({ height: 500, offsetTop: pageTop, pageTop }));
      // Visible bottom is the box bottom (874) clamped by vv bottom.
      const bottom = Math.min(874, pageTop + 500);
      expect(result.current).toEqual({
        occludedBottom: 874 - bottom,
        viewportHeight: bottom - top,
      });
    });

    it("never collapses to the 105px strip of the double-pan bug", () => {
      const ref = overlayAt(374);
      const { result } = renderHook(() => useVisualViewportKeyboard(ref));
      act(() => vv.resize({ height: 500, offsetTop: 374, pageTop: 374 }));
      expect(result.current!.viewportHeight).toBeGreaterThan(400);
    });

    it("reserves no top safe area while the page is not panned past the box", () => {
      const ref = overlayAt(0);
      const { result } = renderHook(() => useVisualViewportKeyboard(ref));
      act(() => vv.resize({ height: 500, offsetTop: 0, pageTop: 0 }));
      // visible strip is page y 62..500 (box top is the top edge).
      expect(result.current).toEqual({ occludedBottom: 374, viewportHeight: 438 });
    });

    it("without an overlay ref, still reserves the top inset once panned", () => {
      const { result } = renderHook(() => useVisualViewportKeyboard());
      act(() => vv.resize({ height: 500, offsetTop: 374, pageTop: 374 }));
      expect(result.current).toEqual({ occludedBottom: 0, viewportHeight: 438 });
    });
  });

  it("supports browsers without visualViewport", () => {
    Reflect.deleteProperty(window, "visualViewport");
    const { result } = renderHook(() => useVisualViewportKeyboard());
    expect(result.current).toBeNull();
  });
});
