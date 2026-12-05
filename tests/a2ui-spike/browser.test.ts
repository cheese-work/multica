// @vitest-environment node
import { spawn } from "node:child_process";
import { resolve } from "node:path";
import { chromium } from "@playwright/test";
import { describe, expect, it } from "vitest";

describe.skipIf(process.env.A2UI_BROWSER !== "1")("real browser activation", () => {
  it("rejects agent and synthetic actions but accepts a real click", async () => {
    const server = spawn("pnpm", ["exec", "vite", "--config", "vitest.config.ts", "--host", "127.0.0.1", "--port", "0"], { cwd: resolve(process.cwd(), "packages/views"), stdio: ["ignore", "pipe", "pipe"] });
    try {
      const url = await new Promise<string>((resolve, reject) => {
        const timer = setTimeout(() => reject(new Error("Vite did not start")), 20000);
        server.stdout.on("data", (chunk: Buffer) => {
          const match = chunk.toString().match(/http:\/\/127\.0\.0\.1:\d+\//);
          if (match) { clearTimeout(timer); resolve(match[0]); }
        });
        server.on("exit", (code) => { clearTimeout(timer); reject(new Error(`Vite exited ${code}`)); });
      });
      const browser = await chromium.launch({ executablePath: "/usr/bin/google-chrome", headless: true });
      try {
        const page = await browser.newPage();
        await page.goto(`${url}a2ui-spike/fixture.html`);
        const button = page.getByRole("button", { name: "Approve" });
        await button.waitFor();
        expect(await page.locator("body").getAttribute("data-agent-response")).toBe("INVALID_FUNCTION_CALL");
        await button.evaluate((element: HTMLElement) => element.click());
        expect(await page.locator("body").getAttribute("data-approved")).toBeNull();
        await button.click();
        expect(await page.locator("body").getAttribute("data-approved")).toBe("yes");
      } finally { await browser.close(); }
    } finally { server.kill(); }
  }, 30000);
});
