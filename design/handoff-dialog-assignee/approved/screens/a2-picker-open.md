# A2 · Picker open

Copied from the doop frame `A2 · Picker open · doc` (`xK4n_aAo80`, `updatedAt` 2026-12-02T10:14:59.747Z UTC). Direction A, handoff dialog Revision 4.

## Purpose

Let the person choose who gets the step: the step handler, the current assignee, any member, agent or squad.

## UX reasoning

The two likeliest answers come first and are labelled, so a person who only wants to keep the current assignee never scrolls. Search covers a long roster. Paused agents stay visible but dimmed, so the reason they are missing is clear.

## UI reasoning

It reuses the existing assignee picker list: search row, group headings, 32 px rows, a check on the selected row. The popover opens under the field and pushes nothing in the dialog.

## Ergonomics

Rows are 32 px high with the full width as target. Arrow keys move the highlight, Enter picks, Esc closes and returns focus to the field. Typing starts the search at once.

## States

Open with a highlighted row, a selected row and a disabled row (paused agent). Empty search results show "No match". Loading and error of the list follow the existing picker.

## Motion

popover-open: opacity and a 4 px rise, 120 ms, ease-out. Reduced motion: instant.

## Accessibility

A listbox with option roles. aria-selected marks the choice and aria-disabled the paused agent. The highlight uses a 3 px ring plus a background, so it does not rely on colour alone.
