import type { BlockedReasonCode, IssueMetadata } from "../types";

/**
 * The closed set of reasons a move to `blocked` can carry. It mirrors the
 * server enum; the server routes each code (a decision wait, a wakeup-bound
 * wait, a reviewer re-pick, a close) without a recovery run where it can.
 */
export const BLOCKED_REASON_CODES = [
  "human",
  "dependency",
  "host",
  "access",
  "review_gate",
  "obsolete",
  "other",
] as const satisfies readonly BlockedReasonCode[];

export const BLOCKED_REASON_METADATA_KEY = "blocked_reason_code";
export const BLOCKED_ON_METADATA_KEY = "blocked_on";

export function isBlockedReasonCode(value: unknown): value is BlockedReasonCode {
  return typeof value === "string" && (BLOCKED_REASON_CODES as readonly string[]).includes(value);
}

/**
 * The reason code recorded on a blocked issue. An unknown value (a newer
 * server) reads as `null` so the badge simply does not show.
 */
export function blockedReasonOf(metadata: IssueMetadata | undefined): BlockedReasonCode | null {
  const value = metadata?.[BLOCKED_REASON_METADATA_KEY];
  return isBlockedReasonCode(value) ? value : null;
}

const UUID = "[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}";

// The ref forms the server accepts for `blocked_on` (each is the target of an
// existing wakeup condition). The server stays the authority; this check only
// stops an obviously malformed ref before the round trip.
const BLOCKED_ON_FORMS = [
  new RegExp(`^issue:${UUID}(?:@(?:done|ended|in_review|blocked))?$`),
  /^pr:(?:checks|merged|conflicts|dequeued)$/,
  /^children(?:@[1-9][0-9]{0,8})?$/,
  /^gh-run:[A-Za-z0-9._-]+\/[A-Za-z0-9._-]+:[1-9][0-9]{0,17}$/,
  new RegExp(`^decision:${UUID}$`),
];

export function isBlockedOnRef(ref: string): boolean {
  return BLOCKED_ON_FORMS.some((form) => form.test(ref));
}

export interface BlockedReasonSelection {
  reason_code?: BlockedReasonCode;
  blocked_on?: string;
}

/**
 * The request fields for a chosen reason. `dependency` needs a valid
 * `blocked_on`; any other code sends only `reason_code`, and no code sends
 * nothing (an uncoded block, as before).
 */
export function blockedReasonRequest(
  code: BlockedReasonCode | null,
  blockedOn: string,
): { ok: true; fields: BlockedReasonSelection } | { ok: false; error: "blocked_on_required" | "blocked_on_invalid" } {
  if (!code) return { ok: true, fields: {} };
  if (code !== "dependency") return { ok: true, fields: { reason_code: code } };
  const ref = blockedOn.trim();
  if (!ref) return { ok: false, error: "blocked_on_required" };
  if (!isBlockedOnRef(ref)) return { ok: false, error: "blocked_on_invalid" };
  return { ok: true, fields: { reason_code: code, blocked_on: ref } };
}
