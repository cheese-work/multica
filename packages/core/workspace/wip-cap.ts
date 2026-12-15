// Mirrors server/internal/service/wip_cap.go (CHE-12943), the finish-first rank
// (migration wip_finish_first_tier, CHE-12944) and server/internal/handler/wip_decay.go:
// settings.wip_cap.{limit, finish_first, max_wait_minutes} and
// settings.wip_decay.{mode, in_progress_hours, blocked_hours}. They are written
// through the `wip_cap` and `wip_decay` workspace patch fields (CHE-13096), never
// by replacing the whole settings object.
export const WIP_CAP_LIMIT_MAX = 50;
export const WIP_CAP_MAX_WAIT_MIN = 1;
export const WIP_CAP_MAX_WAIT_MAX = 99999;
/** Minutes a finish-first run waits before it outranks started work, when unset. */
export const WIP_CAP_MAX_WAIT_DEFAULT = 120;
export const WIP_DECAY_HOURS_MAX = 24 * 30;
export const WIP_DECAY_IN_PROGRESS_DEFAULT = 24;
export const WIP_DECAY_BLOCKED_DEFAULT = 72;
export const WIP_DECAY_MODES = ["off", "shadow", "act"] as const;
export type WipDecayMode = (typeof WIP_DECAY_MODES)[number];

function readObject(
  settings: Record<string, unknown> | undefined,
  key: string,
): Record<string, unknown> {
  const raw = settings?.[key];
  return raw && typeof raw === "object" && !Array.isArray(raw)
    ? (raw as Record<string, unknown>)
    : {};
}

/** A value the form may save: a whole number, 0 (off) to the maximum. */
export function isValidWipCapLimit(value: number): boolean {
  return Number.isInteger(value) && value >= 0 && value <= WIP_CAP_LIMIT_MAX;
}

export function isValidWipMaxWait(value: number): boolean {
  return (
    Number.isInteger(value) &&
    value >= WIP_CAP_MAX_WAIT_MIN &&
    value <= WIP_CAP_MAX_WAIT_MAX
  );
}

/** Decay TTLs are hours above 0, at most 30 days; fractions are allowed. */
export function isValidWipDecayHours(value: number): boolean {
  return Number.isFinite(value) && value > 0 && value <= WIP_DECAY_HOURS_MAX;
}

/** The saved limit; anything the server reads as off is 0. */
export function readWipCapLimit(
  settings: Record<string, unknown> | undefined,
): number {
  const value = readObject(settings, "wip_cap").limit;
  return typeof value === "number" && Number.isInteger(value) && value > 0
    ? value
    : 0;
}

export interface WipCapSettings {
  limit: number;
  finishFirst: boolean;
  maxWaitMinutes: number;
}

/** Saved cap settings with the server's defaults: finish-first off, 120 minutes. */
export function readWipCapSettings(
  settings: Record<string, unknown> | undefined,
): WipCapSettings {
  const cap = readObject(settings, "wip_cap");
  const wait = cap.max_wait_minutes;
  return {
    limit: readWipCapLimit(settings),
    finishFirst: cap.finish_first === true,
    maxWaitMinutes:
      typeof wait === "number" && isValidWipMaxWait(wait)
        ? wait
        : WIP_CAP_MAX_WAIT_DEFAULT,
  };
}

export interface WipDecaySettings {
  mode: WipDecayMode;
  inProgressHours: number;
  blockedHours: number;
}

/** Saved decay settings; an unreadable value is off with the default TTLs. */
export function readWipDecaySettings(
  settings: Record<string, unknown> | undefined,
): WipDecaySettings {
  const decay = readObject(settings, "wip_decay");
  const hours = (value: unknown, fallback: number) =>
    typeof value === "number" && isValidWipDecayHours(value) ? value : fallback;
  return {
    mode: decay.mode === "shadow" || decay.mode === "act" ? decay.mode : "off",
    inProgressHours: hours(decay.in_progress_hours, WIP_DECAY_IN_PROGRESS_DEFAULT),
    blockedHours: hours(decay.blocked_hours, WIP_DECAY_BLOCKED_DEFAULT),
  };
}

/** The safe rollout order: ship off, decay shadow for a day, decay act, then the cap. */
export type WipRolloutStep = "off" | "decay_shadow" | "decay_act" | "cap";

/** Where the saved settings sit on the rollout path; the next step follows it. */
export function wipRolloutStep(
  settings: Record<string, unknown> | undefined,
): WipRolloutStep {
  if (readWipCapLimit(settings) > 0) return "cap";
  const { mode } = readWipDecaySettings(settings);
  if (mode === "act") return "decay_act";
  if (mode === "shadow") return "decay_shadow";
  return "off";
}

/**
 * True when the cap is on but stale started issues are not yet parked: they
 * keep their slots, so the cap would hold fresh work behind dead work.
 */
export function wipCapOutrunsDecay(
  settings: Record<string, unknown> | undefined,
): boolean {
  return (
    readWipCapLimit(settings) > 0 &&
    readWipDecaySettings(settings).mode !== "act"
  );
}
