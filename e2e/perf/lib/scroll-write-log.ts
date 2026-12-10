import type { Page } from "@playwright/test";

/**
 * Write log, target tracker and command counter for the issue-timeline scroll
 * harness (CHE-10210, parent CHE-10209 "Proof").
 *
 * The write log records every programmatic scroll write on the scroller: the
 * channel (`index` = `scrollTo`, `compensation` = `scrollBy`, `app` = the
 * `scrollTop` setter), the frame, and the signed delta. The rules that turn
 * those writes into flags are pure functions so they can be tested without a
 * browser; the browser side only records.
 */

export type WriteChannel = "index" | "compensation" | "app";

export interface WriteEvent {
  channel: WriteChannel;
  /** Animation frame the write happened in (a counter, not a timestamp). */
  frame: number;
  /** Signed change of `scrollTop` the write caused, in CSS px. Zero writes are ignored. */
  delta: number;
  /** True once the reader has input or the landing has exited. */
  afterExit: boolean;
  /** True only for the anchor correction the app writes on purpose. */
  anchor: boolean;
}

export interface WriteLogFlags {
  /** Frames holding writes of both signs. */
  opposite_sign_frames: number;
  /** Frames where two or more channels wrote a non-zero delta. */
  mixed_channel_frames: number;
  /** `index` writes after input or exit. */
  late_index_writes: number;
  /** Non-anchor `app` writes after input or exit. */
  late_app_writes: number;
}

/** Pure rules over a recorded write log. */
export function evaluateWriteLog(events: readonly WriteEvent[]): WriteLogFlags {
  const byFrame = new Map<number, WriteEvent[]>();
  let late_index_writes = 0;
  let late_app_writes = 0;
  for (const e of events) {
    if (e.delta === 0) continue;
    const list = byFrame.get(e.frame) ?? [];
    list.push(e);
    byFrame.set(e.frame, list);
    if (e.afterExit && e.channel === "index") late_index_writes += 1;
    if (e.afterExit && e.channel === "app" && !e.anchor) late_app_writes += 1;
  }
  let opposite_sign_frames = 0;
  let mixed_channel_frames = 0;
  for (const list of byFrame.values()) {
    const signs = new Set(list.map((e) => Math.sign(e.delta)));
    if (signs.has(1) && signs.has(-1)) opposite_sign_frames += 1;
    if (new Set(list.map((e) => e.channel)).size > 1) mixed_channel_frames += 1;
  }
  return { opposite_sign_frames, mixed_channel_frames, late_index_writes, late_app_writes };
}

/** Largest allowed total unasked movement of the anchor or the target, in px. */
export const TOTAL_BOUND_PX = 2;
/** A target move over this many px counts as a step to its spot. */
export const TARGET_STEP_PX = 1;

export interface TargetSample {
  frame: number;
  /** Target's top relative to the scroller top, in px. */
  top: number;
}

export interface TargetTrack {
  /** Moves over `TARGET_STEP_PX` (the moves that reach the spot). */
  steps: number;
  /** Largest per-frame move after the spot was reached. */
  max_frame_move_px: number;
  /** Largest distance from the spot after the spot was reached. */
  total_move_px: number;
}

/**
 * Tracks one target. The spot is the position after its last step over
 * `TARGET_STEP_PX`; after that, every frame must stay near it.
 */
export function trackTarget(samples: readonly TargetSample[]): TargetTrack {
  if (samples.length < 2) return { steps: 0, max_frame_move_px: 0, total_move_px: 0 };
  let steps = 0;
  let spotIndex = 0;
  for (let i = 1; i < samples.length; i += 1) {
    if (Math.abs(samples[i].top - samples[i - 1].top) > TARGET_STEP_PX) {
      steps += 1;
      spotIndex = i;
    }
  }
  const spot = samples[spotIndex].top;
  let max_frame_move_px = 0;
  let total_move_px = 0;
  for (let i = spotIndex + 1; i < samples.length; i += 1) {
    max_frame_move_px = Math.max(max_frame_move_px, Math.abs(samples[i].top - samples[i - 1].top));
    total_move_px = Math.max(total_move_px, Math.abs(samples[i].top - spot));
  }
  return { steps, max_frame_move_px, total_move_px };
}

/** Throws when total unasked movement is over the bound. */
export function assertTotalBounded(totalPx: number, boundPx = TOTAL_BOUND_PX): void {
  if (totalPx > boundPx) {
    throw new Error(`total unasked movement ${totalPx}px exceeds the ${boundPx}px bound`);
  }
}

export interface WriteLog {
  /** Wraps the scroller's `scrollTo`, `scrollBy` and `scrollTop` setter. */
  install(): Promise<void>;
  /** The reader's first input (wheel, key, pointer or touch on the scroller) also marks this. */
  markInput(): Promise<void>;
  /** The landing has exited (`data-scroll-landing` left `pending`, or its equivalent). */
  markLandingExit(): Promise<void>;
  events(): Promise<WriteEvent[]>;
  flags(): Promise<WriteLogFlags>;
}

interface BrowserWriteLog {
  events: Array<Omit<WriteEvent, "afterExit"> & { afterExit: boolean }>;
  frame: number;
  readerInput: boolean;
  exited: boolean;
  anchorWrite(px: number): void;
  markInput(): void;
  markLandingExit(): void;
}

export function installWriteLog(page: Page, scroller: string): WriteLog {
  return {
    install: () =>
      page.evaluate((selector) => {
        const el = document.querySelector<HTMLElement>(selector);
        if (!el) throw new Error(`scroller not found: ${selector}`);
        const w = window as unknown as { __writeLog?: BrowserWriteLog };
        if (w.__writeLog) throw new Error("write log already installed");

        const log: BrowserWriteLog = {
          events: [],
          frame: 0,
          readerInput: false,
          exited: false,
          anchorWrite(px: number) {
            // Same registry key as packages/views/issues/hooks/anchor-correction.ts.
            // Inlined: this body is serialized into the page, so no outer constants.
            const g = globalThis as unknown as Record<symbol, number | undefined>;
            const key = Symbol.for("multica.anchorCorrectionDepth");
            g[key] = (g[key] ?? 0) + 1;
            try {
              el.scrollTop = el.scrollTop + px;
            } finally {
              g[key] = (g[key] ?? 1) - 1;
            }
          },
          markInput() {
            log.readerInput = true;
          },
          markLandingExit() {
            log.exited = true;
          },
        };
        w.__writeLog = log;

        const record = (channel: WriteChannel, before: number, after: number, anchor: boolean) => {
          const delta = after - before;
          if (delta === 0) return;
          log.events.push({ channel, frame: log.frame, delta, afterExit: log.readerInput || log.exited, anchor });
        };

        const nativeScrollTo = Element.prototype.scrollTo;
        const nativeScrollBy = Element.prototype.scrollBy;
        const topDesc = Object.getOwnPropertyDescriptor(Element.prototype, "scrollTop")!;

        el.scrollTo = function (this: HTMLElement, ...args: unknown[]) {
          const before = el.scrollTop;
          (nativeScrollTo as (...a: unknown[]) => void).apply(el, args);
          record("index", before, el.scrollTop, false);
        } as typeof el.scrollTo;
        el.scrollBy = function (this: HTMLElement, ...args: unknown[]) {
          const before = el.scrollTop;
          (nativeScrollBy as (...a: unknown[]) => void).apply(el, args);
          record("compensation", before, el.scrollTop, false);
        } as typeof el.scrollBy;
        Object.defineProperty(el, "scrollTop", {
          configurable: true,
          get() {
            return topDesc.get!.call(el);
          },
          set(value: number) {
            const before = topDesc.get!.call(el);
            topDesc.set!.call(el, value);
            const g = globalThis as unknown as Record<symbol, number | undefined>;
            record("app", before, topDesc.get!.call(el), (g[Symbol.for("multica.anchorCorrectionDepth")] ?? 0) > 0);
          },
        });

        for (const type of ["wheel", "keydown", "pointerdown", "touchstart"]) {
          el.addEventListener(type, () => { log.readerInput = true; }, { passive: true });
        }

        const tick = () => {
          log.frame += 1;
          requestAnimationFrame(tick);
        };
        requestAnimationFrame(tick);
      }, scroller),
    markInput: () =>
      page.evaluate(() => (window as unknown as { __writeLog: BrowserWriteLog }).__writeLog.markInput()),
    markLandingExit: () =>
      page.evaluate(() => (window as unknown as { __writeLog: BrowserWriteLog }).__writeLog.markLandingExit()),
    events: async () => {
      const raw = await page.evaluate(() => (window as unknown as { __writeLog: BrowserWriteLog }).__writeLog.events);
      return raw.map((e) => ({ ...e }));
    },
    flags: async () => evaluateWriteLog(await countedEvents(page)),
  };
}

async function countedEvents(page: Page): Promise<WriteEvent[]> {
  return page.evaluate(() => (window as unknown as { __writeLog: BrowserWriteLog }).__writeLog.events.map((e) => ({ ...e })));
}

export interface CommandCounter {
  install(): Promise<void>;
  count(): Promise<number>;
}

/** Counts `scrollToIndex` calls on the handle stored at `window[windowKey]`. */
export function countScrollToIndex(page: Page, windowKey: string): CommandCounter {
  return {
    install: () =>
      page.evaluate((key) => {
        const w = window as unknown as Record<string, unknown> & { __commandCount?: number };
        const handle = w[key] as { scrollToIndex: (...a: unknown[]) => unknown };
        if (!handle) throw new Error(`no handle at window.${key}`);
        w.__commandCount = 0;
        const original = handle.scrollToIndex;
        handle.scrollToIndex = function (this: unknown, ...args: unknown[]) {
          w.__commandCount = (w.__commandCount ?? 0) + 1;
          return original.apply(this, args);
        };
      }, windowKey),
    count: () => page.evaluate(() => (window as unknown as { __commandCount?: number }).__commandCount ?? 0),
  };
}
