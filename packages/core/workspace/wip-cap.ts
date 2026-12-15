// Mirrors server/internal/service/wip_cap.go: settings.wip_cap.limit is the
// per-owner limit L of started issues (CHE-12943). 0 or absent is off.
export const WIP_CAP_LIMIT_MAX = 50;

/** A value the form may save: a whole number, 0 (off) to the maximum. */
export function isValidWipCapLimit(value: number): boolean {
  return Number.isInteger(value) && value >= 0 && value <= WIP_CAP_LIMIT_MAX;
}

/** The saved limit; anything the server reads as off is 0. */
export function readWipCapLimit(
  settings: Record<string, unknown> | undefined,
): number {
  const raw = settings?.wip_cap;
  if (!raw || typeof raw !== "object") return 0;
  const value = (raw as { limit?: unknown }).limit;
  return typeof value === "number" && Number.isInteger(value) && value > 0
    ? value
    : 0;
}

/** settings with wip_cap.limit replaced; every other key is kept. */
export function withWipCapLimit(
  settings: Record<string, unknown>,
  limit: number,
): Record<string, unknown> {
  const current =
    settings.wip_cap && typeof settings.wip_cap === "object"
      ? (settings.wip_cap as Record<string, unknown>)
      : {};
  return { ...settings, wip_cap: { ...current, limit } };
}
