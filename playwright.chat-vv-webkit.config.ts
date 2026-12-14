import { defineConfig, devices } from "@playwright/test";

/**
 * Self-contained real-WebKit spec for the chat keyboard geometry (CHE-12849):
 * it uses page.setContent and needs no app server. Same pattern as
 * playwright.dm-scroll-webkit.config.ts. Not used by the main `make check`
 * pipeline.
 * Run: `pnpm exec playwright test -c playwright.chat-vv-webkit.config.ts`.
 */
export default defineConfig({
  testDir: "./e2e",
  testMatch: /chat-visual-viewport(-shell)?\.webkit\.spec\.ts/,
  timeout: 60000,
  workers: 1,
  retries: 0,
  use: { headless: true },
  projects: [
    {
      name: "webkit",
      use: {
        browserName: "webkit",
        viewport: { width: 402, height: 874 },
        deviceScaleFactor: 3,
        isMobile: true,
        hasTouch: true,
        userAgent: devices["iPhone 15"].userAgent,
      },
    },
  ],
});
