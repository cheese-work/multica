import { useCallback, useEffect, useRef } from "react";
import { createCorrectionGuard, onUserScrollInput } from "../../common/scroll-guard";

/**
 * Reading anchor for the virtualized issue timeline (CHE-10900).
 *
 * Rows above the viewport keep changing height after the reader got there
 * (images, code blocks, cards measuring late), which moves the row they are
 * reading. Once the reader has scrolled, the row at the viewport top is held at
 * its offset: after the timeline resizes it is put back where it was, a
 * measured position rather than a sum of deltas, so growth below never moves
 * the reader. Corrections that alternate in sign (Virtuoso re-measuring against
 * us) are damped by `createCorrectionGuard`.
 *
 * Landing loops (deep link, reply jump, run jump) own the position until the
 * reader takes it: `beginLanding` hands each loop a `tookOver()` check that
 * flips on the reader's first wheel/touch/pointer/scroll-key input, and keeps
 * the anchor off while a landing runs.
 */
export function useTimelineReadingAnchor(
  scrollEl: HTMLElement | null,
  contentEl: HTMLElement | null,
) {
  // `active`: the reader has scrolled and no landing owns the position.
  const state = useRef<{ epoch: number; active: boolean; landing: unknown; landingEpoch: number }>({
    epoch: 0,
    active: false,
    landing: undefined,
    landingEpoch: 0,
  });

  useEffect(() => {
    if (!scrollEl || !contentEl || typeof ResizeObserver === "undefined") return;
    const guard = createCorrectionGuard();
    let anchor: { row: Element; top: number } | null = null;

    const capture = () => {
      anchor = null;
      const viewportTop = scrollEl.getBoundingClientRect().top;
      for (const row of scrollEl.querySelectorAll("[data-item-index]")) {
        const { top, bottom } = row.getBoundingClientRect();
        if (bottom <= viewportTop) continue;
        // A first row still below the viewport top means the reader is above
        // the list (header, description): nothing to hold.
        if (top <= viewportTop) anchor = { row, top: top - viewportTop };
        return;
      }
    };
    const hold = () => {
      if (!state.current.active || !anchor) return;
      if (!anchor.row.isConnected) return capture();
      const delta = anchor.row.getBoundingClientRect().top - scrollEl.getBoundingClientRect().top - anchor.top;
      if (Math.abs(delta) < 1) return;
      if (!guard.allow(delta)) return capture();
      scrollEl.scrollTop += delta;
    };

    const stopInput = onUserScrollInput(scrollEl, () => {
      state.current.epoch += 1;
      state.current.active = true;
      capture();
    });
    const onScroll = () => {
      if (state.current.active) capture();
    };
    scrollEl.addEventListener("scroll", onScroll, { passive: true });
    const observer = new ResizeObserver(hold);
    observer.observe(contentEl);
    return () => {
      stopInput();
      scrollEl.removeEventListener("scroll", onScroll);
      observer.disconnect();
    };
  }, [scrollEl, contentEl]);

  /**
   * Start a landing loop. `landing` identifies the request: an effect that
   * re-runs for the same request shares the first run's takeover verdict.
   */
  const beginLanding = useCallback((landing: unknown) => {
    const s = state.current;
    if (s.landing !== landing) {
      s.landing = landing;
      s.landingEpoch = s.epoch;
      s.active = false;
    }
    const epoch = s.landingEpoch;
    return () => s.epoch !== epoch;
  }, []);

  return { beginLanding };
}
