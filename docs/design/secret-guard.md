# Secret guard: settings and refusal contract proposal

Status: proposal for review; this document is not an approved UI design lock.
The approved execution plan is `plan-r2.md`, SHA-256
`44114823b6fdcff5f3f0d84ff6eae048f2cf221887534f6b8d7a50438d48da1e`.
No merge SHA exists yet. UI implementation remains held until this design is
approved and its merge SHA is recorded.

## Scope

This contract covers API write policy and managed Git policy in a workspace.
The shared Guard settings surface exposes policy state and safe refusal
information. It does not add per-agent or per-project exceptions, editable
detector rules, or a new bypass.

The initial effective defaults are `block` for API writes by both agents and
human members, and `block` for managed Git operations. A human owner or admin
can change the API mode to `off`, `redact`, or `block`, and the Git mode to
`off` or `block`, through the existing governed settings path. These defaults
take effect only when the feature is activated. Missing policy uses the
versioned default; malformed or incompatible policy fails closed.

```mermaid
flowchart LR
  A[Authorize request] --> B[Resolve effective policy]
  B --> C[Scan final candidate]
  C -->|clean or redacted| D[Commit one guarded operation]
  C -->|finding| E[422 safe refusal]
  B -->|policy unavailable| F[503 safe refusal]
  D --> G[Read back saved and applied state]
```

## Settings contract

`workspace.settings.secret_guard` is a versioned object containing:

| Field | Values | Rule |
| --- | --- | --- |
| `version` | supported integer version | Unknown versions are unavailable, never clean. |
| `api_mode` | `off`, `redact`, `block` | Applies equally to agent task-token and human member writes. |
| `git_mode` | `off`, `block` | Does not rewrite the index, commits, refs, or history. |
| `detector_version` | fixed supported version | Callers cannot tune thresholds or rules. |

The existing settings merge and row-lock path must preserve unrelated settings.
Validation applies to case variants, null/reset values, typed decision patches,
and concurrent writes. Agent task tokens cannot add, remove, replace, weaken,
or broaden exclusions. Any Git fixture exclusion is an owner-managed exact
path/rule pair; API writes have no inline fixture escape hatch. An owning human
ID or caller-supplied actor header does not grant policy authority. Decision
backed changes retain the existing passkey and approver controls.

Saved policy and daemon-applied policy are distinct states. Daemon capability
readback identifies the effective policy version and digest. A disconnected,
stale, unsupported, or unreadable daemon is visibly unqualified; a settings
save alone is not proof of enforcement.

## API result contract

Authorization precedes scanning. Scan final changed text after normal
normalization and merge. Status-only edits do not rescan unchanged historical
prose. A refusal leaves the caller's draft and revision base intact and causes
no persistence or downstream effects.

| Result | HTTP | Safe response |
| --- | --- | --- |
| Blocked finding | `422` | `code: "secret_detected"`, safe field enums, stable rule IDs, bounded count. |
| Required scan unavailable or incomplete | `503` | `code: "secret_scan_unavailable"`. |
| Invalid policy | `400` | Existing safe settings validation response. |
| Redacted success | existing success status | Optional `secret_guard` action and safe rule IDs. |

Responses, telemetry, and audit records never contain matched bytes, snippets,
offsets, token digests, original text, or user-controlled filenames. Redacted
bytes are the only bytes persisted, distributed, hashed, or used for size
accounting. `off` is an explicit authorized setting and never a fallback when
scanning fails.

Final-write coverage includes quick and regular issue create/update, batch
updates, string-valued issue metadata, comments and decision-record/veto
branches, direct chat normal/keyed/decision/preset branches, workspace upload
creation/revisions, and any internal writer of the same user-authored fields.
The guard belongs at the final authorized service boundary. Batch refusal
preserves per-item results and prevents effects for the refused item; it does
not promise whole-batch atomicity.

## Chat and upload rules

For keyed chat sends, authenticate and authorize before recognizing an
accepted replay. Replay returns the existing receipt without rescanning or
repeating effects. A new submission retains raw-request fingerprint semantics,
then scans before creating a session, message, task, attachment binding,
command action, or notification. A raced retry returns one existing receipt or
a safe refusal, never duplicate tasks.

For uploads, authorize workspace and target ownership first. Scan eligible
text and filename metadata before deduplication, revision allocation, quota
consumption, hashing, object storage, or attachment creation. Text eligibility
uses sniffed bytes, extension, and UTF-8 validity, not the client MIME header.
The existing 100 MiB envelope requires bounded streaming with chunk overlap
and fail-closed completion. Invalid UTF-8, oversize, timeout, or incomplete
scan is refused. Opaque binary, images, OCR, archives, and encrypted files are
out of scope and visibly unscanned. The no-workspace avatar remains image-only.

## Managed Git rules

The standalone scanner accepts exactly one of `--staged` or `--range OLD..NEW`.
Exit `0` means complete and clean, `1` means findings, and `2` means invalid,
unavailable, or incomplete scan. Output uses rule IDs and safe file ordinals;
it contains no match excerpts or secret-bearing paths. It reads final staged
blobs, renames, symlink target text, and available commit-message input without
following symlinks. Unsupported, binary, oversized, shallow, missing, or
budget-exhausted content has an explicit coverage result and cannot count as
clean in block mode.

Pre-push scans the union of objects introduced by every ref update, including
new branches, force updates, tags, and intermediate commits. New refs without
a trusted old boundary scan reachable history; deletion-only updates introduce
no objects. Git arguments are passed as arrays, filenames are NUL-safe, and
object IDs are verified. Scanning needs no network, package download, provider,
or model call. Refusal preserves the user's index, worktree, and history.

Managed hooks provide early feedback, with task-owned dispatch and non-
destructive coexistence. The broker's credentialed push requires a fresh
daemon-authenticated effective policy and a completed scan of translated
objects before authorization, write, and outbound push. Hook or client proof
cannot satisfy the broker boundary. Missing policy, scanner, or budget refuses
safely. Existing protected-path, pin, lease, elevation, and token controls
remain independent required checks.

## Test-first contract matrix

These are required failing-before implementation cases. Tests must generate
synthetic values at runtime; no raw credential fixtures are checked in.

| Path | Refusal assertion | No-effect assertion |
| --- | --- | --- |
| Issue/comment final writes | Safe `422`; body has only enum fields and rule IDs. | No row, revision, event, mention, or decision effect. |
| Batch issue update | Refused item has safe per-item result. | No effects for that item; other item semantics remain unchanged. |
| Chat new/replay/race | New secret submission refuses; accepted replay returns its receipt. | No session/task/message/link/notification on refusal; one task for a raced accepted send. |
| Text upload | Secret body or filename refuses before storage. | No object, row, quota, hash, or revision allocation. |
| Settings authority | Task token, spoofed actor, null, case variant, and decision bypass refuse. | Existing settings remain unchanged. |
| Git scanner/broker | Secret in an intermediate object or translated push refuses safely. | Remote refs and objects remain unchanged; local work is preserved. |

Negative controls include references used as the entire value, SHA-40,
UUID-36, regex syntax, ordinary tables/prose, and a literal credential inside
a regex. Opaque candidates require at least 44 characters, mixed character
classes, and calibrated measured entropy; the initial candidate threshold is
4.5 bits per character and is not enabled in block decisions until corpus
calibration passes. Chunk-boundary positives, truncated PEM, flags, URLs,
authorization headers, and all existing provider token families remain
positive coverage.

## Inventory and approval gates

The source inventory and search receipt are separate review evidence attached
to this issue. Source consumers include `server/pkg/redact`, the WeCom
streaming detector, issue/comment/chat/attachment handlers and services,
settings and decision patch paths, daemon synchronization, the broker, CLI,
and managed-worktree commit/push paths. This proposal does not claim runtime
coverage or a successful red/green test before implementation.

The next design state is approved only after reviewer and project-owner review of
this exact content. Record the merged design SHA on the issue before step 11
UI work. The project has no `Review gates:` line. No OS is qualified by this
document; unavailable real-path proof remains NOT-RUN or blocked.
