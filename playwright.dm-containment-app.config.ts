import "./e2e/env";
import { defineConfig } from "@playwright/test";

/**
 * Full-app DM containment spec (CHE-12453): drives the real ChatPage with the
 * real IssuePeekHost against a running dev stack (`multica env start web` or
 * `make up`); no globalSetup. Run:
 * `pnpm exec playwright test -c playwright.dm-containment-app.config.ts`.
 */
export default defineConfig({
  testDir: "./e2e",
  testMatch: /chat-dm-containment-app\.spec\.ts/,
  timeout: 120000,
  workers: 1,
  retries: 0,
  use: {
    baseURL: process.env.PLAYWRIGHT_BASE_URL ?? process.env.FRONTEND_ORIGIN ?? "http://localhost:3000",
    headless: true,
  },
  projects: [{ name: "chromium", use: { browserName: "chromium" } }],
});
