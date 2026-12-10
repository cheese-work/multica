/**
 * Marks the scroll write the reading anchor makes on purpose.
 *
 * The perf harness flags every other programmatic `scrollTop` write after the
 * reader's first input as a late write (CHE-10210). It reads this depth from
 * the global symbol so a real correction is not reported as a violation. The
 * marker only increments a counter; it changes nothing for users.
 */
export const ANCHOR_CORRECTION_DEPTH_KEY = Symbol.for("multica.anchorCorrectionDepth");

export function anchorCorrectionDepth(): number {
  return (globalThis as Record<symbol, number | undefined>)[ANCHOR_CORRECTION_DEPTH_KEY] ?? 0;
}

export function markAnchorCorrection(write: () => void): void {
  const g = globalThis as Record<symbol, number | undefined>;
  g[ANCHOR_CORRECTION_DEPTH_KEY] = anchorCorrectionDepth() + 1;
  try {
    write();
  } finally {
    g[ANCHOR_CORRECTION_DEPTH_KEY] = anchorCorrectionDepth() - 1;
  }
}
