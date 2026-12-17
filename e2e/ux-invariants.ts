/**
 * Zero-token UX invariants for a user-facing web flow (CHE-13224). Plain Playwright assertions, no model
 * call: any web E2E spec can import them and fail a PR on a broken screen before a person ever sees it.
 *
 * What a person must never meet on a decision card (the Doop feedback defects):
 *  1. A raw UUID, a raw JSON blob or a `snake.case` action slug above the fold, before Details is opened.
 *  2. Zero or two primary buttons on an open card (exactly one), or a live Approve / Reject on a decided card.
 *  3. More than two clicks (plus the virtual passkey) from the open card to the outcome.
 *  4. A console error, an HTTP 5xx, or a horizontal scrollbar at 390 px or 1440 px.
 */
import { expect, type Locator, type Page, type TestInfo } from "@playwright/test";

export const VIEWPORTS = {
  desktop: { width: 1440, height: 900 },
  phone: { width: 390, height: 844 },
} as const;

export const UUID_PATTERN = /[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}/i;
export const JSON_BLOB_PATTERN = /\{\s*"/;
/** `workspace.settings.patch`, `agent.instructions.set`: two or more dotted lower-case words. */
export const ACTION_SLUG_PATTERN = /\b[a-z][a-z0-9]*(?:_[a-z0-9]+)*(?:\.[a-z][a-z0-9]*(?:_[a-z0-9]+)*)+\b/;

/** The words a person reads on the card; hidden (collapsed) text is not part of it. */
export const visibleText = (scope: Locator) => scope.innerText();

/** Invariant 1: nothing raw above the fold. */
export async function expectNoRawInternals(card: Locator) {
  const text = await visibleText(card);
  expect(text, "raw UUID above the fold").not.toMatch(UUID_PATTERN);
  expect(text, "raw JSON blob above the fold").not.toMatch(JSON_BLOB_PATTERN);
  expect(text, "raw action slug above the fold").not.toMatch(ACTION_SLUG_PATTERN);
}

/** Invariant 2a: an open card that can be approved has exactly one primary call to action. */
export async function expectOnePrimaryCta(card: Locator, name = "Approve with passkey") {
  const primary = card.getByTestId("decision-primary-cta");
  await expect(primary).toHaveCount(1);
  await expect(primary).toBeVisible();
  await expect(primary).toHaveAccessibleName(name);
  await expect(card.getByRole("button", { name: "Reject", exact: true })).toBeVisible();
  await expect(card.getByRole("button", { name: "Comment / Discuss" })).toBeVisible();
}

/**
 * Invariant 1b: this element is really on screen without clicking anything. The card is put at the top of the
 * scroll area, as when a person opens the chat to it; the element must then be visible (a collapsed region is not)
 * and lie wholly inside the viewport at the current width, so a value pushed below a wall of text or wrapped past
 * the bottom edge fails. Match the element by its own role or test id, never by the card's whole text.
 */
export async function expectAboveTheFold(page: Page, card: Locator, element: Locator) {
  const target = element.first();
  await expect(target).toBeVisible();
  // A page that re-renders while it settles (the issue page rewrites its route after load) detaches a node for a
  // moment: scroll and measure again until the boxes exist, then judge them.
  await expect(async () => {
    await card.evaluate((node) => node.scrollIntoView({ block: "start", inline: "nearest" }));
    const [box, viewport] = [await target.boundingBox(), page.viewportSize()];
    expect(box && viewport, "element and viewport are measurable").toBeTruthy();
    expect(box!.width * box!.height, "element has a real size").toBeGreaterThan(0);
    expect(box!.y, "element starts inside the viewport").toBeGreaterThanOrEqual(0);
    expect(box!.y + box!.height, "element ends inside the viewport").toBeLessThanOrEqual(viewport!.height);
    expect(box!.x, "element starts inside the viewport width").toBeGreaterThanOrEqual(0);
    expect(box!.x + box!.width, "element ends inside the viewport width").toBeLessThanOrEqual(viewport!.width);
  }).toPass({ timeout: 10_000 });
}

/** Invariant 2b: a decided card (Applied, Approved, Rejected, expired) has no live Approve or Reject. */
export async function expectNoActiveDecisionButtons(card: Locator) {
  await expect(card.getByRole("button", { name: "Approve with passkey" })).toHaveCount(0);
  await expect(card.getByRole("button", { name: "Reject", exact: true })).toHaveCount(0);
  await expect(card.getByTestId("decision-primary-cta")).toHaveCount(0);
  await expect(card.getByRole("button", { name: "Comment / Discuss" })).toHaveCount(0);
}

/** Invariant 4a: the page does not scroll sideways at the current viewport. */
export async function expectNoHorizontalOverflow(page: Page) {
  const overflow = await page.evaluate(() => {
    const root = document.documentElement;
    return { scroll: root.scrollWidth, client: root.clientWidth };
  });
  expect(overflow.scroll, `horizontal overflow: scrollWidth ${overflow.scroll} > clientWidth ${overflow.client}`).toBeLessThanOrEqual(overflow.client);
}

/** Invariant 4b: collects console errors, uncaught page errors and HTTP 5xx until `expectClean` is called. */
export function watchHealth(page: Page) {
  const problems: string[] = [];
  page.on("console", (message) => {
    // A failed request shows as a console error too; the response listener below judges it by status.
    // The E2E proxy serves HTTP only: the realtime socket cannot connect there, which says nothing about the card.
    const text = message.text();
    if (message.type() === "error" && !text.includes("Failed to load resource") && !text.startsWith("WebSocket connection to")) problems.push(`console error: ${text}`);
  });
  page.on("pageerror", (error) => problems.push(`page error: ${error.message}`));
  page.on("response", (response) => {
    if (response.status() >= 500) problems.push(`HTTP ${response.status()} ${response.request().method()} ${new URL(response.url()).pathname}`);
  });
  return { expectClean: () => expect(problems, "console errors or HTTP 5xx").toEqual([]) };
}

declare global {
  interface Window {
    __uxClicks?: number;
  }
}

/** Invariant 3, part 1: counts the real (trusted) clicks a person would make. Call before `page.goto`. */
export async function trackClicks(page: Page) {
  await page.addInitScript(() => {
    window.__uxClicks = 0;
    document.addEventListener("click", (event) => { if (event.isTrusted) window.__uxClicks = (window.__uxClicks ?? 0) + 1; }, true);
  });
}

/** Invariant 3, part 2: the clicks since `trackClicks`; the virtual passkey needs none. */
export async function expectClicksToOutcome(page: Page, max = 2) {
  const clicks = await page.evaluate(() => window.__uxClicks ?? 0);
  expect(clicks, `clicks to the outcome (at most ${max}, plus the virtual passkey)`).toBeLessThanOrEqual(max);
}

/** The reviewable evidence: one screenshot of the card per viewport, attached to the test report. */
export async function captureCard(card: Locator, testInfo: TestInfo, name: string, viewport: keyof typeof VIEWPORTS) {
  const path = testInfo.outputPath(`${name}-${VIEWPORTS[viewport].width}.png`);
  try {
    await card.screenshot({ path });
  } catch {
    // A page that re-renders while it settles (a route rewrite after load) detaches the node once: look it up again.
    await expect(card).toBeVisible();
    await card.screenshot({ path });
  }
  await testInfo.attach(`${name}-${VIEWPORTS[viewport].width}px`, { path, contentType: "image/png" });
}

export interface CardInvariantOptions {
  /** Name of the screenshots: `<name>-1440.png`, `<name>-390.png`. */
  name: string;
  /** The card is open and its viewer can approve: one primary call to action. Default true. */
  pending?: boolean;
  /** Elements the person must see without opening anything: the named target and both the old and the new value. */
  aboveTheFold?: Locator[];
  /** The primary button's accessible name when the action names it for what it does. Default "Approve with passkey". */
  primaryName?: string;
}

/**
 * Runs invariants 1, 2 and 4a on a rendered card at 1440 px and 390 px and captures both screenshots.
 * Invariant 3 and 4b are per journey: `trackClicks` before the page loads, `watchHealth` around it.
 */
export async function expectCardInvariants(page: Page, card: Locator, testInfo: TestInfo, options: CardInvariantOptions) {
  const pending = options.pending ?? true;
  for (const viewport of ["desktop", "phone"] as const) {
    await page.setViewportSize(VIEWPORTS[viewport]);
    await expect(card).toBeVisible();
    for (const element of options.aboveTheFold ?? []) await expectAboveTheFold(page, card, element);
    await expectNoRawInternals(card);
    if (pending) await expectOnePrimaryCta(card, options.primaryName);
    else await expectNoActiveDecisionButtons(card);
    await expectNoHorizontalOverflow(page);
    await captureCard(card, testInfo, options.name, viewport);
  }
}
