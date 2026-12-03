# A3 · Preview loading

Copied from the doop frame `A3 · Preview loading · doc` (`Qr-u7UHmij`, `updatedAt` 2026-12-02T11:35:48.690Z UTC). Direction A, handoff dialog Revision 4.

## Purpose

Show that the preview of what the new assignee receives is being fetched after the choice changed.

## UX reasoning

The choice shows at once. Only the preview waits. Confirm is off while it loads, so nobody confirms against the previous person's brief. The wait is short, so a skeleton is enough and a spinner is not needed.

## UI reasoning

Three skeleton lines hold the height of the brief, so the dialog does not jump when the text arrives. This replaces the old centred spinner.

## Ergonomics

Nothing to aim at while loading. Focus stays on the field, so a second change can follow without a click. The Keep for this step on this issue checkbox is a real input and stays usable while the preview loads; its state is kept when the preview arrives: ticking Keep here moves to A3k (same screen, Keep on), which ends in A5, so the choice is never dropped before Confirm.

## States

Loading shown. Loaded is A4. Error with Retry is on frame S. A newer choice cancels the pending fetch.

## Motion

preview-refresh: the skeleton pulses at 1.2 s per cycle and the text fades in over 150 ms. Reduced motion: no pulse, text appears at once.

## Accessibility

The preview region carries aria-busy and a label naming the person. A polite live region announces "Preview loaded" when it ends. Disabled Confirm keeps its label and aria-disabled.
