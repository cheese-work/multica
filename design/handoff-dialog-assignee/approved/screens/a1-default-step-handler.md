# A1 · Default, step handler

Copied from the doop frame `A1 · Default, step handler · doc` (`0U0dXZ-gGw`, `updatedAt` 2026-12-02T10:14:53.472Z UTC). Direction A, handoff dialog Revision 4.

## Purpose

The confirmation dialog as it opens. Hand to shows the step handler, so confirming without touching anything behaves exactly as today.

## UX reasoning

Most handoffs keep the default. A filled field takes one glance and zero clicks. The checkbox is hidden because the default needs no keeping: there is nothing to remember.

## UI reasoning

The field sits between the heading and the preview, as the first decision of the dialog. A type pill names what kind of assignee it is. The existing title, stop-run box and footer are unchanged.

## Ergonomics

Field height is 32 px, matching the product controls. The whole row is the target. Confirm stays at the bottom right where the thumb and the pointer already expect it.

## States

Default shown here. Loading, empty, error, disconnected and refused are on frame S. Picker open is A2.

## Motion

No motion on this screen. Opening the field plays popover-open (120 ms, ease-out), described on the motion page.

## Accessibility

The field is a button with aria-haspopup listbox and a visible label. Tab reaches it after the title. Focus uses a 3 px ring. Enter or Space opens the list.
