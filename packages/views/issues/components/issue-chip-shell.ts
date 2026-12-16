/** Box of an issue chip. Shared with the loading box so both render the same
 *  border, padding, gap and line height. */
export const ISSUE_CHIP_BOX_CLASS =
  "inline-flex min-w-0 max-w-[min(18rem,100%)] items-center gap-1.5 rounded-md border mx-0.5 px-2 py-0.5 text-caption";

/** The resolved chip's box plus the `issue-mention` marker. The loading box
 *  wears `ISSUE_CHIP_BOX_CLASS` alone: it is not a chip yet, so selectors and
 *  counts of `.issue-mention` (e2e/perf R2) see no chip until it resolves. */
export const ISSUE_CHIP_BASE_CLASS = `issue-mention ${ISSUE_CHIP_BOX_CLASS}`;

/** Wrappers around the chip. All three stay plain boxes: a flex or `w-fit` wrapper drops the chip's
 *  percentage cap while sizing itself, so the link outgrows the chip and leaves a clickable gap
 *  (CHE-13327). `e2e/issue-mention-chip-gap.spec.ts` renders these exact strings in a browser. */
export const ISSUE_MENTION_WRAPPER_CLASS = "inline align-middle";
export const ISSUE_MENTION_LINK_CLASS = "issue-mention align-middle";
export const ISSUE_MENTION_TRIGGER_CLASS = "self-start max-w-[calc(min(18rem,100%)+0.25rem)]";
