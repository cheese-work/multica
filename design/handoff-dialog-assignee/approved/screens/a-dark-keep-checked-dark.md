# A-dark · Keep checked, dark

Copied from the doop frame `A-dark · Keep checked, dark · doc` (`8KpHDlq2Px`, `updatedAt` 2026-12-02T10:16:18.464Z UTC). Direction A, handoff dialog Revision 4.

## Purpose

Proves that the new parts hold up in the dark theme using only the product tokens.

## UX reasoning

The Hand to field, the preview, the pills and the Keep checkbox are all legible without special cases, so a person on the dark theme gets the same hierarchy.

## UI reasoning

Every colour comes from the dark values in the tokens frame: surface, foreground, muted, hover, border, input, primary and brand. Avatars use dark tints. The warning wash keeps its amber hue at low alpha.

## Ergonomics

Same sizes as light. Borders use a 10 percent white line, which stays visible on the surface.

## States

Keep checked shown. All other states follow the same token swap.

## Motion

No difference from light.

## Accessibility

Body text on surface is near white on near black. Muted text is at least 4.5 to 1 on the surface. The focus ring stays brand blue at 50 percent and is 3 px.
