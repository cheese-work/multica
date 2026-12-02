# E2 · handed and kept (shared)

Copied from the doop frame `E2 · handed and kept (shared) · doc` (`feh2bhcPdZ`, `updatedAt` 2026-12-02T10:16:32.065Z UTC). Direction A, handoff dialog Revision 4.

## Purpose

The result after a handoff with Keep ticked. The issue page marks the assignee as kept for this step.

## UX reasoning

A small "kept for this step" pill on the handler row makes the sticky choice visible where the person will look next time. The toast says the same in words.

## UI reasoning

A brand-tinted pill beside the name, the same pill used as the default label in the dialog. One visual for one idea.

## Ergonomics

The pill is read-only text. Changing the choice is done in the dialog on the next handoff.

## States

Success only. The pill disappears when a later handoff is confirmed with Keep off.

## Motion

Toast fade 150 ms. The pill appears with the page, no motion. Reduced motion: no fade.

## Accessibility

The pill is text, read after the name. The toast uses role status. The pill uses brand text on a light wash at 4.5 to 1 or better.
