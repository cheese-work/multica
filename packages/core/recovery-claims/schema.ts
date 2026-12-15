import { z } from "zod";

// States and modes stay plain strings: a value the server adds later must
// render, not fail the whole panel.
export const RecoveryClaimSchema = z.object({
  id: z.string(),
  state: z.string(),
  mode: z.string().default(""),
  issue_id: z.string().nullish().transform((v) => v ?? null),
  failed_task_id: z.string(),
  successor_task_id: z.string().nullish().transform((v) => v ?? null),
  claimed_at: z.string(),
  age_seconds: z.number().default(0),
  stale: z.boolean().default(false),
  live: z.boolean().default(false),
  // An older server omits it; every claim then counts as paced.
  paced: z.boolean().default(true),
});
export type RecoveryClaim = z.infer<typeof RecoveryClaimSchema>;

/**
 * `GET .../recovery-claims` answers one page, `{claims: [...], next_cursor}`;
 * `next_cursor` is null on the last page.
 */
export const RecoveryClaimPageSchema = z.object({
  claims: z.array(RecoveryClaimSchema).nullish().transform((v) => v ?? []),
  next_cursor: z.string().nullish().transform((v) => v ?? null),
});
export type RecoveryClaimPage = z.infer<typeof RecoveryClaimPageSchema>;
export const EMPTY_RECOVERY_CLAIM_PAGE: RecoveryClaimPage = { claims: [], next_cursor: null };

export const RecoveryClaimReconcileSchema = z.object({
  reconciled: z.number().default(0),
  // True when the server's per-run batch bound was hit and another stale claim may remain.
  more: z.boolean().default(false),
});
export type RecoveryClaimReconcileResult = z.infer<typeof RecoveryClaimReconcileSchema>;
