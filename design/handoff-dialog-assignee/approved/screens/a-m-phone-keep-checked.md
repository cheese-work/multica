# A-M · Phone, Keep checked

Copied from the doop frame `A-M · Phone, Keep checked · doc` (`XLIx9rG8KG`, `updatedAt` 2026-12-02T10:16:06.920Z UTC). Direction A, handoff dialog Revision 4.

## Purpose

Direction A at 390 px wide. The dialog becomes a bottom sheet.

## UX reasoning

A bottom sheet keeps the decision within thumb reach. The order is the same as on desktop, so nothing is learnt twice. The picker opens as a second sheet over this one.

## UI reasoning

Controls grow to 44 px and the field text to 16 px, which also stops iOS from zooming on focus. Cancel and Confirm stack at full width with Confirm on top. Long names truncate with an ellipsis and keep the type pill.

## Ergonomics

Every target is at least 44 px high. The primary action sits in the lower third. The 12 px footer padding keeps it clear of the home indicator.

## States

Keep checked shown. The states of frame S apply unchanged at this width.

## Motion

The sheet rises over 200 ms with ease-out, and the picker sheet uses popover-open. Reduced motion: both appear at once.

## Accessibility

The sheet is a modal dialog that traps focus and returns it to the opener on close. Checkbox boxes grow to 20 px with a 44 px row. Text stays at or above 12 px.
