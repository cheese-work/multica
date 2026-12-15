/** Box of an issue chip. Shared with the loading box so both render the same
 *  border, padding, gap and line height. */
export const ISSUE_CHIP_BOX_CLASS =
  "inline-flex min-w-0 max-w-[min(18rem,100%)] items-center gap-1.5 rounded-md border mx-0.5 px-2 py-0.5 text-caption";

/** The resolved chip's box plus the `issue-mention` marker. The loading box
 *  wears `ISSUE_CHIP_BOX_CLASS` alone: it is not a chip yet, so selectors and
 *  counts of `.issue-mention` (e2e/perf R2) see no chip until it resolves. */
export const ISSUE_CHIP_BASE_CLASS = `issue-mention ${ISSUE_CHIP_BOX_CLASS}`;
