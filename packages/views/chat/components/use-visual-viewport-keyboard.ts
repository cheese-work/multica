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

/** Resolves env(safe-area-inset-top/bottom) to px (0 where unsupported). */
function readSafeAreaInsets(): { top: number; bottom: number } {
  const probe = document.createElement("div");
  probe.setAttribute("data-safe-area-probe", "");
  probe.style.cssText =
    "position:fixed;visibility:hidden;pointer-events:none;" +
    "padding-top:env(safe-area-inset-top);padding-bottom:env(safe-area-inset-bottom)";
  document.body.appendChild(probe);
  const style = window.getComputedStyle(probe);
  const top = parseFloat(style.paddingTop) || 0;
  const bottom = parseFloat(style.paddingBottom) || 0;
  probe.remove();
  return { top, bottom };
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
          const rect = offsetParent.getBoundingClientRect();
          boxTop = rect.top - docTop;
          boxBottom = rect.bottom - docTop;
        } else {
          boxTop = window.scrollY;
          boxBottom = window.scrollY + layoutHeight;
        }
        const vvTop = typeof vv.pageTop === "number" ? vv.pageTop : window.scrollY + vv.offsetTop;
        const vvBottom = vvTop + vv.height;
        const inset = readSafeAreaInsets();
        // Once the browser has panned the page past the box's top edge, the
        // status bar / Dynamic Island sits over the page's top safe-area
        // strip, which has scrolled out of view with the rest of the page.
        const visibleTop = vvTop > boxTop ? vvTop + inset.top : boxTop;
        // The keyboard replaces the home-indicator strip, so the box's bottom
        // safe-area padding is dead space while it is up: let the overlay
        // reach the visible bottom through it.
        const visibleBottom = Math.min(vvBottom, boxBottom + inset.bottom);
        next = {
          occludedBottom: Math.round(boxBottom - visibleBottom),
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
      vv.removeEventListener("resize", update);
      vv.removeEventListener("scroll", update);
    };
  }, [overlayRef]);

  return keyboard;
}
