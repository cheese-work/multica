# S · States

Copied from the doop frame `S · States (loading, empty, error, disconnected, refused, paused, kept) · doc` (`Mo562MkEbM`, `updatedAt` 2026-12-02T10:16:23.624Z UTC). Direction A, handoff dialog Revision 4.

## Purpose

Show every state of the Hand to field and the receives preview that the happy path hides.

## UX reasoning

Each state says what happened and what to do. Loading holds Confirm. Empty explains that the step has no handler. Error offers Retry and lets the handoff go on, because the brief only informs. Offline holds Confirm and keeps the choice. A refused assignee keeps the dialog open and the checkbox as set.

## UI reasoning

States reuse the existing inline alert with Retry, the dashed empty box and the amber notice. The kept state uses a brand pill reading "kept for this step" in the field.

## Ergonomics

Retry is a 28 px button inside the alert, next to the message. Nothing needs a scroll to find.

## States

Loading, empty, error, disconnected, refused (handoff_assignee_not_invocable), paused agent in the list, and the existing kept assignee.

## Motion

The loading skeleton pulses at 1.2 s per cycle. Other states appear at once. Reduced motion: no pulse.

## Accessibility

Errors use role alert. Offline uses role status. The skeleton region has aria-busy. Disabled Confirm keeps its label and aria-disabled so it is still announced.
