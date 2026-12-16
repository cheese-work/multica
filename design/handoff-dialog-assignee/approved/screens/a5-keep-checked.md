# A5 · Keep checked

Copied from the doop frame `A5 · Keep checked · doc` (`NSLVSPO1xm`, `updatedAt` 2026-12-02T10:15:17.341Z UTC). Direction A, handoff dialog Revision 4.

## Purpose

The person ticks Keep for this step on this issue and sees what that will do before they confirm.

## UX reasoning

Keep changes later handoffs, not only this one, so the consequence is spelled out in one sentence with the person's name and the step. Unchecking restores the one-off meaning. The choice is reversible later by changing Hand to again.

## UI reasoning

The caption under the label reads "Later handoffs into Implement on CHE-5493 go to Ana Nguyen until you change it." It appears only when checked, in the muted colour at 12 px, so the unchecked dialog stays quiet.

## Ergonomics

Space toggles when the box has focus. The caption does not move the footer: space is reserved for one line.

## States

Checked shown, with Confirm enabled. Confirm leads to E2, which names the kept assignee.

## Motion

consequence-reveal: the caption opens over 150 ms with ease-out. Reduced motion: it shows at once.

## Accessibility

The caption is the accessible description of the checkbox, so a screen reader reads the consequence with the label. The state change is not colour only: the box fills and shows a check mark.
