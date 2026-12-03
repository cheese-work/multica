# A4 · Preview loaded, Keep off

Copied from the doop frame `A4 · Preview loaded, Keep off · doc` (`rJimvuteEh`, `updatedAt` 2026-12-02T10:15:12.110Z UTC). Direction A, handoff dialog Revision 4.

## Purpose

A different assignee is chosen and the preview shows what they will receive. The Keep checkbox is offered and is off.

## UX reasoning

Keep appears only when the choice differs from the step handler, because only then is there something to keep. It is off by default: the safe reading of a one-off handoff. The line under the label says what a check does, so there is no surprise later.

## UI reasoning

The checkbox is the last item before the footer, plain text with a caption in the muted colour. It is 16 px with the product's 3 px corner radius. No box, no banner, so the dialog does not gain clutter.

## Ergonomics

The label is part of the target, so the whole line toggles. Tab order: field, preview toggle, stop-run, Keep, Cancel, Confirm.

## States

Unchecked shown. Checked is A5. Disabled while a request is sending. If the server refuses the assignee, the box keeps its value.

## Motion

preview-refresh: the new text fades in over 150 ms. Reduced motion: it appears at once.

## Accessibility

A native checkbox with a programmatic label and a described-by caption. Focus uses the 3 px ring. The state is announced as "not checked" and the caption is read after the label.
