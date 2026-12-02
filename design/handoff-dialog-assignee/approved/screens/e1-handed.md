# E1 · handed (shared)

Copied from the doop frame `E1 · handed (shared) · doc` (`-QqpbzmWrq`, `updatedAt` 2026-12-02T10:16:27.563Z UTC). Direction A, handoff dialog Revision 4.

## Purpose

The result after a one-off handoff: the issue page with a toast. Both directions end here.

## UX reasoning

The toast repeats who got the step, so the person can check the outcome. The issue page shows the new handler without a label, because nothing is kept.

## UI reasoning

The product's existing toast on the issue properties. No new component.

## Ergonomics

No action is needed. The toast does not cover any control.

## States

Success only. Failure keeps the dialog open (frame S, refused).

## Motion

The toast fades in over 150 ms and leaves after 4 s. Reduced motion: no fade.

## Accessibility

The toast uses role status, so it is announced without moving focus. It stays long enough to read.
