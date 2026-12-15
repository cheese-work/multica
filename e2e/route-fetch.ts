/**
 * `route.fetch` with a retry for the proxy in `serveOverHttps` (CHE-12991). No runtime imports, so a
 * plain Node test can load it (scripts/e2e-route-fetch.test.mjs).
 *
 * Playwright's `route.fetch` defaults to `maxRetries: 0`. When Next.js closes an idle keep-alive
 * socket just as a burst of `GET /_next/static/chunks/*.js` reuses it, the call rejects with
 * `socket hang up`, and the whole browser case fails. Only a request that throws is retried: an
 * HTTP 4xx/5xx comes back as a response and reaches the page unchanged.
 */
interface FetchableRoute<R> {
  request(): { method(): string };
  fetch(options?: { url?: string }): Promise<R>;
}

const IDEMPOTENT = new Set(["GET", "HEAD"]);
const TRANSIENT = /socket hang up|ECONNRESET|EPIPE/i;
// Playwright's own wording only. A bare "has been closed" would also swallow an upstream error such as
// "upstream connection has been closed unexpectedly", which must fail the test.
const TARGET_CLOSED = /Target page, context or browser has been closed|Target closed|\b(Browser|Context|Page) has been closed/;

export const ROUTE_FETCH_ATTEMPTS = 4;

function message(error: unknown): string {
  return error instanceof Error ? `${error.message} ${(error as { code?: string }).code ?? ""}` : String(error);
}

/** The error means the transport dropped the request, not that the server answered. */
export function isTransientFetchError(error: unknown): boolean {
  return TRANSIENT.test(message(error));
}

/** The page, context or browser went away while the request was in flight (test teardown). */
export function isTargetClosedError(error: unknown): boolean {
  return TARGET_CLOSED.test(message(error));
}

export async function fetchUpstream<R>(
  route: FetchableRoute<R>,
  options?: { url?: string },
  backoffMs = 100,
): Promise<R> {
  const attempts = IDEMPOTENT.has(route.request().method().toUpperCase()) ? ROUTE_FETCH_ATTEMPTS : 1;
  for (let attempt = 1; ; attempt++) {
    try {
      return await route.fetch(options);
    } catch (error) {
      if (attempt >= attempts || !isTransientFetchError(error)) throw error;
      await new Promise((resolve) => setTimeout(resolve, backoffMs * attempt));
    }
  }
}

/** Runs a route handler; a request that outlives the page it belongs to is dropped, any other error still fails the test. */
export async function ignoreClosedTarget(handler: () => Promise<void>): Promise<void> {
  try {
    await handler();
  } catch (error) {
    if (!isTargetClosedError(error)) throw error;
  }
}
