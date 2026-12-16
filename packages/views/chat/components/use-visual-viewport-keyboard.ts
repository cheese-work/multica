"use client";

import { useEffect, useState, type RefObject } from "react";

/** Geometry of the visual viewport while the mobile soft keyboard is up. */
export interface VisualViewportKeyboard {
  /**
   * Distance (px) from the bottom edge of the box the overlay is positioned
   * in (the layout viewport unless an overlay ref is given) up to the visual
   * viewport's bottom edge. A bottom-anchored overlay offset by this much
   * sits exactly on the visible bottom edge, wherever the browser has
   * panned the page.
   */
  occludedBottom: number;
  /**
   * Visible height (px) of that box — the tallest an overlay can be and stay
   * on screen.
   */
  viewportHeight: number;
}

/**
 * iOS Safari's chrome expanding/collapsing also shrinks the visual viewport
 * by a few tens of px; only gaps at least this tall are treated as a
 * keyboard. Every mobile keyboard is well above this.
 */
const KEYBOARD_MIN_PX = 100;

/** Resolves env(safe-area-inset-top) to px (0 where unsupported). */
function readSafeAreaTop(): number {
  const probe = document.createElement("div");
  probe.setAttribute("data-safe-area-probe", "");
  probe.style.cssText =
    "position:fixed;visibility:hidden;pointer-events:none;" +
    "padding-top:env(safe-area-inset-top)";
  document.body.appendChild(probe);
  const style = window.getComputedStyle(probe);
  const top = parseFloat(style.paddingTop) || 0;
  probe.remove();
  return top;
}

/**
 * Reports visual-viewport geometry while the soft keyboard is open, null
 * otherwise (desktop, keyboard closed, pinch-zoomed, or no API).
 *
 * Mobile browsers do not shrink the layout viewport when the keyboard opens —
 * they shrink the *visual* viewport and, on iOS, pan it to keep the caret
 * visible. A bottom-anchored overlay therefore needs BOTH numbers: the pan
 * makes "distance to the visible bottom" differ from the keyboard's height,
 * and the shrunken height bounds how tall the overlay may stay.
 *
 * The layout height baseline must be documentElement.clientHeight, not
 * window.innerHeight: iOS Safari shrinks innerHeight together with the
 * visual viewport when the keyboard opens (observed 547 -> 385 on iOS
 * 17.5), which would make an innerHeight-based keyboard measure read near
 * zero exactly when the keyboard is up.
 *
 * Pass `overlayRef` for an absolutely positioned overlay: its geometry is then
 * measured against the overlay's containing block, which inside the app shell
 * stops short of the layout viewport by the safe-area insets (status bar,
 * Android navigation bar, home indicator).
 */
export function useVisualViewportKeyboard(
  overlayRef?: RefObject<HTMLElement | null>,
): VisualViewportKeyboard | null {
  const [keyboard, setKeyboard] = useState<VisualViewportKeyboard | null>(null);

  useEffect(() => {
    const vv = window.visualViewport;
    if (!vv) return;

    // Re-measure when the overlay's containing block changes size without
    // any visual-viewport event (the shell collapses its bottom padding once
    // the keyboard state lands). Observing an element twice is a no-op.
    const resizeObserver =
      typeof ResizeObserver === "undefined" ? null : new ResizeObserver(() => update());

    const update = () => {
      const zoomed = Math.abs(vv.scale - 1) > 0.01;
      const layoutHeight = document.documentElement.clientHeight;
      const keyboardHeight = layoutHeight - vv.height;
      let next: VisualViewportKeyboard | null = null;
      if (!zoomed && keyboardHeight >= KEYBOARD_MIN_PX) {
        // Work in the document ("page") frame. getBoundingClientRect() is
        // relative to a different viewport per engine (WebKit reports it
        // against the visual viewport, already shifted by the keyboard pan),
        // so mixing it with vv.offsetTop double-subtracts the pan and
        // collapses the panel. Rebasing both rects on the document's own
        // rect, and the visual viewport on its page offset, is invariant.
        const docTop = document.documentElement.getBoundingClientRect().top;
        const offsetParent = overlayRef?.current?.offsetParent;
        let boxTop: number;
        let boxBottom: number;
        if (offsetParent) {
          // The box itself resizes when the shell's padding changes.
          resizeObserver?.observe(offsetParent);
          const rect = offsetParent.getBoundingClientRect();
          boxTop = rect.top - docTop;
          boxBottom = rect.bottom - docTop;
        } else {
          boxTop = window.scrollY;
          boxBottom = window.scrollY + layoutHeight;
        }
        const vvTop = typeof vv.pageTop === "number" ? vv.pageTop : window.scrollY + vv.offsetTop;
        const vvBottom = vvTop + vv.height;
        const safeTop = readSafeAreaTop();
        // The status bar / Dynamic Island covers the top safe-area strip of
        // whatever part of the page is currently visible. The strip travels
        // with the visual viewport, so the overlay must start `safeTop`
        // below the visible top whenever that lands below the box's top.
        const visibleTop = Math.max(boxTop, vvTop + safeTop);
        // Never extend past the box: an overlay pushed beyond it is clipped
        // by the card's overflow-hidden. The shell drops its bottom
        // safe-area padding while the keyboard is up (data-keyboard-open on
        // the overlay), the box grows, and the ResizeObserver below
        // re-measures against the larger box.
        const visibleBottom = Math.min(vvBottom, boxBottom);
        next = {
          occludedBottom: Math.max(0, Math.round(boxBottom - visibleBottom)),
          viewportHeight: Math.max(0, Math.round(visibleBottom - visibleTop)),
        };
      }
      setKeyboard((prev) =>
        prev?.occludedBottom === next?.occludedBottom &&
        prev?.viewportHeight === next?.viewportHeight
          ? prev
          : next,
      );
    };

    update();
    vv.addEventListener("resize", update);
    vv.addEventListener("scroll", update);
    return () => {
      resizeObserver?.disconnect();
      vv.removeEventListener("resize", update);
      vv.removeEventListener("scroll", update);
    };
  }, [overlayRef]);

  return keyboard;
}
