import { defineConfig } from "@playwright/test";

/**
 * Self-contained real-WebKit spec for the DM reading-point hold on the real ChatMessageList (CHE-11028): it
 * uses page.setContent and needs no app server. Same pattern as
 * playwright.dm-bulk-bar.config.ts. Not used by the main `make check` pipeline.
 */
export default defineConfig({
  testDir: "./e2e",
  testMatch: /dm-scroll-virtuoso\.webkit\.spec\.ts/,
  timeout: 60000,
  workers: 1,
  retries: 0,
  use: { headless: true },
  projects: [{ name: "webkit", use: { browserName: "webkit" } }],
});
