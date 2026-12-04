# E0 · handed to step handler (shared)

Copied from the doop frame `E0 · handed to step handler (shared) · doc` (`H-qtZit6hw`, `updatedAt` 2026-12-02T10:19:27.110Z UTC). Direction A, handoff dialog Revision 4.

## Purpose

The result when the person confirms with the default step handler. Both directions reach it from their first screen.

## UX reasoning

The default path stays one click. The toast names the step handler, so the person can see that the default was used and nothing was changed by hand.

## UI reasoning

Same page and toast as E1. The handler row has no label, because there is nothing sticky to explain.

## Ergonomics

No action is needed. A Back to start button in the corner returns to the prototype start, and is not part of the product.

## States

Success only. Failure keeps the dialog open (frame S, refused).

## Motion

Toast fade 150 ms, leaves after 4 s. Reduced motion: no fade.

## Accessibility

The toast uses role status, so it is announced without moving focus.
