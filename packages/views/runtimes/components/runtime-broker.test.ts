// @vitest-environment node
import { describe, expect, it } from "vitest";
import { getBrokerState } from "./runtime-broker";

describe("getBrokerState", () => {
  it("reads the broker readiness the daemon reported", () => {
    expect(getBrokerState({ daemon_sandbox: { broker: "ready" } })).toEqual({ ready: true, state: "ready" });
    expect(getBrokerState({ daemon_sandbox: { broker: "missing" } })).toEqual({ ready: false, state: "missing" });
  });

  it("reports nothing when the daemon sent no sandbox state", () => {
    expect(getBrokerState({})).toBeNull();
    expect(getBrokerState({ daemon_sandbox: "x" })).toBeNull();
    expect(getBrokerState({ daemon_sandbox: { broker: "" } })).toBeNull();
    expect(getBrokerState(undefined)).toBeNull();
  });
});
