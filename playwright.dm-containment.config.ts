import { defineConfig } from "@playwright/test";

/**
 * Local config for the self-contained DM message containment spec (CHE-12453):
 * it uses page.setContent and needs no app server. Same pattern as
 * playwright.dm-bulk-bar.config.ts. Not used by the main `make check` pipeline.
 */
export default defineConfig({
  testDir: "./e2e",
  testMatch: /chat-message-containment\.spec\.ts/,
  timeout: 90000,
  workers: 1,
  retries: 0,
  use: { headless: true },
  projects: [{ name: "chromium", use: { browserName: "chromium" } }],
});
