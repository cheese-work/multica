import { defineConfig } from "@playwright/test";

/**
 * Local config for the self-contained DM session header layout spec
 * (CHE-12727): it uses page.setContent and needs no app server. Same pattern
 * as playwright.dm-bulk-bar.config.ts. Not used by the main `make check`
 * pipeline.
 */
export default defineConfig({
  testDir: "./e2e",
  testMatch: /chat-session-header-fit\.spec\.ts/,
  timeout: 20000,
  workers: 1,
  retries: 0,
  use: { headless: true },
  projects: [{ name: "chromium", use: { browserName: "chromium" } }],
});
