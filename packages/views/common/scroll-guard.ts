// Shared guards for lists that correct `scrollTop` while the reader scrolls
// (CHE-10900). Two writers on one scroller — a reading-anchor hold and the
// browser/Virtuoso re-measuring rows — can chase each other: our write moves
// content, the measure moves it back, the next ResizeObserver batch corrects
// again, one flip per frame. The guard recognises that pattern by the sign of
// the corrections and stops writing until the list has been quiet.

/** Corrections of opposite sign closer together than this are one pendulum. */
const FLIP_WINDOW_MS = 100;
/** A second flip inside the window is an oscillation, not a one-off settle. */
const MAX_FLIPS = 1;
/** After damping, no correction until the scroller has been this quiet. */
const QUIET_MS = 250;

export interface CorrectionGuard {
  /**
   * Whether a correction of `delta` px may be written now. Returns false while
   * the correction is part of an alternating-sign loop; the caller should then
   * re-capture its anchor at the current position instead of writing.
   */
  allow(delta: number): boolean;
}

export function createCorrectionGuard(now: () => number = () => Date.now()): CorrectionGuard {
  let lastSign = 0;
  let lastAt = -Infinity;
  let flips = 0;
  let mutedUntil = -Infinity;
  return {
    allow(delta) {
      const t = now();
      if (t < mutedUntil) {
        // Still oscillating: keep the mute alive while corrections keep coming.
        mutedUntil = t + QUIET_MS;
        return false;
      }
      const sign = Math.sign(delta);
      if (t - lastAt > FLIP_WINDOW_MS) flips = 0;
      else if (sign !== lastSign) flips += 1;
      lastSign = sign;
      lastAt = t;
      if (flips > MAX_FLIPS) {
        mutedUntil = t + QUIET_MS;
        flips = 0;
        return false;
      }
      return true;
    },
  };
}

const SCROLL_KEYS = new Set(["ArrowUp", "ArrowDown", "PageUp", "PageDown", "Home", "End", " "]);

/**
 * Calls `onInput` for every reader-driven scroll input on `el`: wheel, touch,
 * pointer press (scrollbar drag) and scroll keys. Returns the unsubscribe.
 */
export function onUserScrollInput(el: HTMLElement, onInput: () => void): () => void {
  const onKey = (e: KeyboardEvent) => {
    if (SCROLL_KEYS.has(e.key)) onInput();
  };
  el.addEventListener("wheel", onInput, { passive: true });
  el.addEventListener("touchstart", onInput, { passive: true });
  el.addEventListener("pointerdown", onInput, { passive: true });
  el.addEventListener("keydown", onKey);
  return () => {
    el.removeEventListener("wheel", onInput);
    el.removeEventListener("touchstart", onInput);
    el.removeEventListener("pointerdown", onInput);
    el.removeEventListener("keydown", onKey);
  };
}
