import { useCallback, useEffect, useRef } from "react";
import { createCorrectionGuard, onUserScrollInput } from "../../common/scroll-guard";

// Bounds on the anchor search and on how many descendants of the anchor row are observed.
const MAX_DEPTH = 6;
const MAX_WATCHED_DESCENDANTS = 300;

/**
 * Reading anchor for the virtualized issue timeline (CHE-10900).
 *
 * Rows above the viewport keep changing height after the reader got there
 * (images, code blocks, cards measuring late), which moves the row they are
 * reading. Once the reader has scrolled, one element is held at its offset:
 * the first element that starts inside the viewport, else the deepest one that
 * reaches the viewport top. Growth of a block straddling the top then pushes the
 * text below it and is corrected. After anything resizes the anchor is put back
 * where it was, a measured position rather than a sum of deltas, so growth
 * below never moves the reader. Everything that can move the anchor is
 * observed, not just the wrapper: every row, the anchor row's descendants, and
 * the siblings before each ancestor of the anchor (header, description).
 * Balanced resizes leave the wrapper's height unchanged. Corrections that
 * alternate in sign (Virtuoso re-measuring against us) are damped by
 * `createCorrectionGuard`.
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
    let anchor: { el: Element; row: Element | null; top: number; rowTop: number | null; scrollTop: number } | null = null;
    const watched = new Set<Element>();
    const observer = new ResizeObserver(() => hold());
    const watch = (el: Element) => {
      if (watched.has(el)) return;
      watched.add(el);
      observer.observe(el);
    };
    const sync = () => {
      for (const el of watched) {
        if (el.isConnected) continue;
        watched.delete(el);
        observer.unobserve(el);
      }
      watch(contentEl);
      for (const row of scrollEl.querySelectorAll("[data-item-index]")) watch(row);
      if (anchor?.row) {
        let n = 0;
        for (const el of anchor.row.querySelectorAll("*")) {
          if (++n > MAX_WATCHED_DESCENDANTS) break;
          watch(el);
        }
      }
      if (anchor) {
        // Content before the anchor moves it when it resizes, even though the
        // timeline wrapper itself keeps its size.
        for (let node: Element | null = anchor.el; node && node !== scrollEl; node = node.parentElement) {
          watch(node);
          for (let sib = node.previousElementSibling; sib; sib = sib.previousElementSibling) watch(sib);
        }
      }
    };

    // The deepest descendant of `row` that still reaches the viewport top.
    const pick = (row: Element, viewportTop: number): Element => {
      let el = row;
      for (let depth = 0; depth < MAX_DEPTH; depth++) {
        const next = Array.from(el.children).find((c) => c.getBoundingClientRect().bottom > viewportTop);
        if (!next) break;
        el = next;
        if (next.getBoundingClientRect().top > viewportTop) break;
      }
      return el;
    };
    // The first non-empty element after `el` in document order, up to the scroller.
    const nextStart = (el: Element, viewportTop: number, viewportBottom: number): Element | null => {
      for (let node: Element | null = el; node && node !== scrollEl; node = node.parentElement) {
        for (let sib = node.nextElementSibling; sib; sib = sib.nextElementSibling) {
          const { top, bottom } = sib.getBoundingClientRect();
          if (bottom <= top) continue;
          return top >= viewportTop && top < viewportBottom ? sib : null;
        }
      }
      return null;
    };
    const capture = () => {
      anchor = null;
      const { top: viewportTop, bottom: viewportBottom } = scrollEl.getBoundingClientRect();
      for (const el of scrollEl.querySelectorAll(
        "#issue-decision-banner, [data-issue-scroll-anchor]",
      )) {
        const rect = el.getBoundingClientRect();
        if (rect.bottom > viewportTop && rect.top < viewportBottom) {
          anchor = { el, row: null, top: rect.top - viewportTop, rowTop: null, scrollTop: scrollEl.scrollTop };
          sync();
          return;
        }
      }
      for (const row of scrollEl.querySelectorAll("[data-item-index]")) {
        const { top, bottom } = row.getBoundingClientRect();
        if (bottom <= viewportTop) continue;
        // A first row still below the viewport top means the reader is above
        // the list (header, description): nothing to hold.
        if (top <= viewportTop) {
          const leaf = pick(row, viewportTop);
          const el =
            leaf.getBoundingClientRect().top <= viewportTop
              ? (nextStart(leaf, viewportTop, viewportBottom) ?? leaf)
              : leaf;
          anchor = {
            el,
            row,
            top: el.getBoundingClientRect().top - viewportTop,
            rowTop: row.getBoundingClientRect().top - viewportTop,
            scrollTop: scrollEl.scrollTop,
          };
        }
        break;
      }
      sync();
    };
    const hold = () => {
      sync();
      if (!state.current.active || !anchor) return;
      if (!anchor.el.isConnected) {
        if (!anchor.row?.isConnected || anchor.rowTop === null) return capture();
        const rowDelta =
          anchor.row.getBoundingClientRect().top - scrollEl.getBoundingClientRect().top - anchor.rowTop;
        if (Math.abs(rowDelta) >= 1 && guard.allow(rowDelta)) scrollEl.scrollTop += rowDelta;
        anchor = {
          el: anchor.row,
          row: anchor.row,
          top: anchor.rowTop,
          rowTop: anchor.rowTop,
          scrollTop: scrollEl.scrollTop,
        };
        return;
      }
      const expectedTop = anchor.top - (scrollEl.scrollTop - anchor.scrollTop);
      const delta = anchor.el.getBoundingClientRect().top - scrollEl.getBoundingClientRect().top - expectedTop;
      if (Math.abs(delta) < 1) return;
      if (!guard.allow(delta)) return capture();
      scrollEl.scrollTop += delta;
      anchor = { ...anchor, top: expectedTop, scrollTop: scrollEl.scrollTop };
    };

    let inputFrame: number | undefined;
    const stopInput = onUserScrollInput(scrollEl, () => {
      state.current.epoch += 1;
      state.current.active = true;
      // Keep the prior position until scroll or resize supplies the new one.
      // The anchor's scrollTop lets a resize callback account for movement in
      // the gap before the scroll event.
      if (!anchor) capture();
      if (inputFrame !== undefined) cancelAnimationFrame(inputFrame);
      inputFrame = requestAnimationFrame(() => {
        inputFrame = undefined;
        capture();
      });
    });
    const onScroll = () => {
      if (state.current.active) capture();
    };
    scrollEl.addEventListener("scroll", onScroll, { passive: true });
    sync();
    return () => {
      stopInput();
      if (inputFrame !== undefined) cancelAnimationFrame(inputFrame);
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
