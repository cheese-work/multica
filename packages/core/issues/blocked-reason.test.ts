// @vitest-environment node
import { describe, expect, it } from "vitest";
import {
  BLOCKED_REASON_CODES,
  blockedReasonOf,
  blockedReasonRequest,
  isBlockedOnRef,
} from "./blocked-reason";

const ID = "0192f7c4-1d3a-7b9e-8a55-3c1f2e4d5a6b";

describe("blockedReasonOf", () => {
  it("reads a known code from metadata", () => {
    for (const code of BLOCKED_REASON_CODES) {
      expect(blockedReasonOf({ blocked_reason_code: code })).toBe(code);
    }
  });

  it("ignores an unknown, non-string or missing value", () => {
    expect(blockedReasonOf({ blocked_reason_code: "future_code" })).toBeNull();
    expect(blockedReasonOf({ blocked_reason_code: 3 })).toBeNull();
    expect(blockedReasonOf({})).toBeNull();
    expect(blockedReasonOf(undefined)).toBeNull();
  });
});

describe("isBlockedOnRef", () => {
  it("accepts every ref form the server accepts", () => {
    for (const ref of [
      `issue:${ID}`,
      `issue:${ID}@in_review`,
      "pr:merged",
      "children",
      "children@2",
      "gh-run:cheese-work/multica:12345",
      `decision:${ID}`,
    ]) {
      expect(isBlockedOnRef(ref), ref).toBe(true);
    }
  });

  it("rejects malformed refs", () => {
    for (const ref of ["", "CHE-1", "issue:abc", `issue:${ID}@todo`, "pr:open", "children@0", "gh-run:a/b:0"]) {
      expect(isBlockedOnRef(ref), ref).toBe(false);
    }
  });
});

describe("blockedReasonRequest", () => {
  it("sends nothing without a code", () => {
    expect(blockedReasonRequest(null, "pr:merged")).toEqual({ ok: true, fields: {} });
  });

  it("sends only reason_code for a code that needs no ref", () => {
    expect(blockedReasonRequest("host", "pr:merged")).toEqual({ ok: true, fields: { reason_code: "host" } });
  });

  it("requires a valid blocked_on for dependency", () => {
    expect(blockedReasonRequest("dependency", "  ")).toEqual({ ok: false, error: "blocked_on_required" });
    expect(blockedReasonRequest("dependency", "nope")).toEqual({ ok: false, error: "blocked_on_invalid" });
    expect(blockedReasonRequest("dependency", " pr:merged ")).toEqual({
      ok: true,
      fields: { reason_code: "dependency", blocked_on: "pr:merged" },
    });
  });
});
