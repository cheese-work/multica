# K · Keyboard and focus

Copied from the doop frame `K · Keyboard and focus (both directions) · doc` (`5NgS8scYX1`, `updatedAt` 2026-12-02T11:38:09.251Z UTC). Direction A, handoff dialog Revision 4.

## Purpose

Shows how a person with a keyboard or a screen reader completes the handoff without a pointer, in both directions.

## UX reasoning

The handoff is a quick decision. Tab, arrows and Enter should finish it in under ten key presses. B keeps the choices in one radio group so the arrows replace three tab stops.

## UI reasoning

The focus ring uses the same ring token on every control, so the person learns one signal. The checkbox is a real input hidden by opacity, so its ring draws on the visible box. Frame K carries a live block ("Try it with the keyboard"): a native radio group (one tab stop, arrows move and pick), the Keep checkbox (Space toggles) and Cancel and Confirm buttons, so the order and keys can be tried in the prototype player. The same native radio group is in the real B flow: B1, B2, B3, B4 and B-M use one radio input per choice inside one group, so in the prototype player ↑ ↓ move and pick, Space picks, and Tab goes on to the Keep checkbox and Confirm. In A, A3 and A3k carry a native Keep checkbox, so Space toggles it while the preview loads and the checked state survives the loading screen. The result screens E0, E1 and E2 give their Back to start button the same focus ring.

## Ergonomics

Targets are 32 px on desktop and 44 px on phone. Focus order follows the reading order top to bottom, ending on Confirm.

## States

Default, focused, checked, disabled (Confirm while the preview loads). Disabled controls stay out of the tab order only when they are not actionable.

## Motion

The focus ring appears at once, with no transition, so it never lags the key press. Reduced motion changes nothing here.

## Accessibility

Dialog role with a label, radio group with a label, checkbox inputs with names, search input with a label, status and alert roles for the preview. Focus returns to the opener on close.
