# A3k · Preview loading, Keep checked

Copied from the doop frame `A3k · Preview loading, Keep checked · doc` (`_xFxLAqYiy`, `updatedAt` 2026-12-02T11:35:48.348Z UTC). Direction A, handoff dialog Revision 4.

## Purpose

Show the loading state when the person ticked Keep while the preview was still loading. It is the twin of A3, with Keep on.

## UX reasoning

A choice made during the wait must survive the wait. A3 and A3k are one state in two forms: ticking Keep in A3 moves to A3k, unticking in A3k moves back to A3. When the preview arrives, A3k goes to A5 (Keep checked) and A3 goes to A4 (Keep off), so the tick is never lost before Confirm. Confirm stays off until the preview arrives.

## UI reasoning

Same skeleton, same field and same warning as A3. Only the Keep row changes: filled checkbox and the consequence line, as in A5.

## Ergonomics

The Keep target is a real input of 16 px inside a full-width label row, so the whole row can be clicked. Nothing to aim at in the skeleton.

## States

Loading with Keep on. Loaded with Keep on is A5. Loading with Keep off is A3. Error with Retry is on frame S.

## Motion

preview-refresh: the skeleton pulses at 1.2 s per cycle and the text fades in over 150 ms. Reduced motion: no pulse, text appears at once. The consequence line appears with no animation here, because the person just saw it appear in A5 first.

## Accessibility

The checkbox is a native input with the label text as its name, and a visible 3 px focus ring. The preview region carries aria-busy, and a polite live region announces "Preview loaded". Disabled Confirm keeps its label and aria-disabled.
