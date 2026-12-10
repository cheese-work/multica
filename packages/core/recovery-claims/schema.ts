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
});
export type RecoveryClaim = z.infer<typeof RecoveryClaimSchema>;

/** `GET .../recovery-claims` answers `{claims: [...]}`; the schema unwraps it. */
export const RecoveryClaimListSchema = z
  .object({ claims: z.array(RecoveryClaimSchema).nullish().transform((v) => v ?? []) })
  .transform((o) => o.claims);
export const EMPTY_RECOVERY_CLAIMS: RecoveryClaim[] = [];

export const RecoveryClaimReconcileSchema = z.object({ reconciled: z.number().default(0) });
export type RecoveryClaimReconcileResult = z.infer<typeof RecoveryClaimReconcileSchema>;
