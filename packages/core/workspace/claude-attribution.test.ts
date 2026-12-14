// @vitest-environment node
import { describe, expect, it } from "vitest";
import { readClaudeStripAttribution } from "./claude-attribution";

describe("readClaudeStripAttribution", () => {
  it("is on only for an explicit true", () => {
    expect(readClaudeStripAttribution({ claude_strip_attribution: true })).toBe(true);
  });

  it.each([undefined, {}, { claude_strip_attribution: false }, { claude_strip_attribution: "true" }, { claude_strip_attribution: 1 }, { claude_strip_attribution: null }])(
    "is off for %j",
    (settings) => {
      expect(readClaudeStripAttribution(settings as Record<string, unknown> | undefined)).toBe(false);
    },
  );
});
