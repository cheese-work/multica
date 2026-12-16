// Mirrors server/internal/planreview: settings.plan_review.max_rounds.
export const PLAN_REVIEW_MAX_ROUNDS_MIN = 1;
export const PLAN_REVIEW_MAX_ROUNDS_MAX = 5;
export const PLAN_REVIEW_DEFAULT_MAX_ROUNDS = 2;

export function isValidPlanReviewMaxRounds(value: number): boolean {
  return (
    Number.isInteger(value) &&
    value >= PLAN_REVIEW_MAX_ROUNDS_MIN &&
    value <= PLAN_REVIEW_MAX_ROUNDS_MAX
  );
}

/** The saved cap; anything unreadable or out of range is the default. */
export function readPlanReviewMaxRounds(
  settings: Record<string, unknown> | undefined,
): number {
  const raw = settings?.plan_review;
  if (!raw || typeof raw !== "object") return PLAN_REVIEW_DEFAULT_MAX_ROUNDS;
  const value = (raw as { max_rounds?: unknown }).max_rounds;
  return typeof value === "number" && isValidPlanReviewMaxRounds(value)
    ? value
    : PLAN_REVIEW_DEFAULT_MAX_ROUNDS;
}
