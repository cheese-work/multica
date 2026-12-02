Locked from doop page [CHE-10864 handoff dialog assignee](https://congvc-c00.taila6fa8a.ts.net:34443/c/mRAnnjvGod?frame=nsRo5ehxVI) (file https://congvc-c00.taila6fa8a.ts.net:34443/c/mRAnnjvGod), page `XbNAXwSmFl`. Issue [CHE-10864](mention://issue/01a235e4-b0c0-752a-9394-c2544cf2ea07). Implementation issue: CHE-5493 (slice S7 of CHE-2299).

Direction A, selected by Cheese in a native comment on the issue (`01a2374a-3fb2-7319-9438-6efc7a8f2cab`, "chọn A"), first recorded from DM `01a236b2-17c6-7116-9beb-91cd09bc19bd` in comments `01a236b2-972b-702c-977d-7f4c7091b025` and `01a2370d-f4d3-7a5a-9eee-4e5dece2bcfc`. Version: Revision 4, the 13 frames in `LOCK.json` at the listed `updatedAt`.

## What is locked

Direction A of the "Hand to" picker and "Keep for this step on this issue" checkbox in the handoff confirmation dialog (`packages/views/workflows/handoff-confirm-dialog.tsx`): A1 default, A2 picker open, A3 and A3k preview loading (Keep unchecked and checked), A4 preview loaded, A5 Keep checked, A-M phone 390, A-dark, S shared states, E0 to E2 shared results, K keyboard and focus. Each frame has its screen doc in `screens/`.

`pattern.yml` holds the four new patterns of Direction A (`assignee-trigger`, `assignee-option`, `receives-preview`, `keep-for-step`; doop version token `rev4` in the `DESIGN.md` row). The ledger PR after the merge copies them into `design/patterns.yml`. Reused patterns: `property-picker`, `dialogs`, `inline-retry`, `inline-notice`, `buttons`, `ui-copy`.

Not exported: Direction B frames, the pick frame `P0` (prototype start `2ApKESZPp4`), the recon frame `R` and the wireframe `W`. K is shared and still shows B's radio group next to A; read A's parts only.

## This lock is a waiver, not a PASS

The last UX verdict on Revision 4 is a HOLD (comment `01a23695-554e-7dc8-a215-76235398f79f`, x99-codex-terra-ux, OpenAI), not a PASS. Provisional Direction A scores are 7, 8, 7, 6, 7 and 8 out of 10. Cheese waived the following for these exact frame versions only (DM `01a23757-3df9-7ebd-88a5-c1b3d3290634`, 2 Dec 2026 22:19 ICT, recorded in issue comment `01a23757-ef78-7a25-a15b-47d57b8d41d3`):

- G4 decision-card validation (CHE-6628) is not live.
- G3 attestation `t3pHFmEIP9HhqPPbV42ai` is incomplete: `motion_page_missing` and `req_not_checked` (doop server has no Multica config), seven `component_states_missing` and three `motion_per_micro_interaction` findings that belong to other issues on the shared Components page.
- The interactive keyboard pass in the prototype player was not run (reviewer reached the doop sign-in).
- Sloplint: 39 of 39 frames submitted, 605 findings, unadjudicated (no Hallmark stamp, no `overflow-x: clip`, no `lang`/`<title>`, colour literals outside tokens in doc frames, no `:active` styling).

Because there is no exact-version PASS, merge condition 2 of the agent-merge exception is not met. Cheese merges this PR.

Implementation must still check, because the mockup does not prove them: arrow-key selection in the picker, Keep staying checked through the preview reload (A3k to A5), scrolling in the phone sheet, and measured contrast. Frame-local `--color-ho-*` tokens equal tokens frame `0Gewee8alS`; use `packages/ui/styles/tokens.css` in code.

Lock PR publishes this record. The topic's last implementing PR deletes the `*.html` reference files; `screens/` stays.
