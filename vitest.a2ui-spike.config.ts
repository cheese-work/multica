import { defineConfig } from "vitest/config";

export default defineConfig({
  test: {
    environment: "node",
    include: ["tests/a2ui-spike/browser.test.ts"],
  },
});
