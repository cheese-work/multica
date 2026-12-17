// @vitest-environment node

import { afterEach, describe, expect, it, vi } from "vitest";
import { ApiClient } from "./client";

afterEach(() => vi.unstubAllGlobals());

function stubFetch(body: unknown) {
  const fetchMock = vi.fn().mockResolvedValue(
    new Response(JSON.stringify(body), { status: 200, headers: { "Content-Type": "application/json" } }),
  );
  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
}

const preview = () => new ApiClient("https://api.example.test").previewWorkflowHandoff("issue-1", "in_review");

// The preview is what asks the person to confirm a handoff. A successful
// response the client cannot read must not turn into "nothing to confirm": the
// dialog applies a no-handoff preview on its own, and the server then applies
// the workflow's handoff with no confirmation shown.
describe("previewWorkflowHandoff", () => {
  it.each([
    ["a wrong-typed handoff flag", { handoff: "yes", previous_runs: 3 }],
    ["a missing handoff flag", { workflow_name: "Delivery", to_status: "in_review" }],
    ["an empty object", {}],
    ["null", null],
    ["a list", []],
  ])("rejects %s instead of reading it as no handoff", async (_name, body) => {
    stubFetch(body);
    await expect(preview()).rejects.toThrow();
  });

  it("reads a valid response without a handoff as no handoff", async () => {
    stubFetch({ handoff: false });
    const result = await preview();
    expect(result.handoff).toBe(false);
  });

  it("reads a valid handoff response with its handler", async () => {
    stubFetch({
      handoff: true,
      workflow_name: "Delivery",
      to_status: "in_review",
      handler_type: "agent",
      handler_id: "agent-1",
      previous_runs: [{ task_id: "t1", agent_id: "agent-0", status: "running", started_at: null }],
    });
    const result = await preview();
    expect(result.handoff).toBe(true);
    expect(result.handler_id).toBe("agent-1");
    expect(result.previous_runs).toHaveLength(1);
  });
});

// CHE-13188: a coded move to blocked routes by its code, so the preview must be
// asked with the same code and ref as the write.
describe("previewWorkflowHandoff for a coded move to blocked", () => {
  const url = (fetchMock: ReturnType<typeof stubFetch>) => new URL(String(fetchMock.mock.calls[0]?.[0]));

  it("sends the reason code and the ref", async () => {
    const fetchMock = stubFetch({ handoff: false });
    await new ApiClient("https://api.example.test").previewWorkflowHandoff("issue-1", "blocked", undefined, {
      reason_code: "dependency",
      blocked_on: "pr:merged",
    });
    expect(url(fetchMock).searchParams.get("status")).toBe("blocked");
    expect(url(fetchMock).searchParams.get("reason_code")).toBe("dependency");
    expect(url(fetchMock).searchParams.get("blocked_on")).toBe("pr:merged");
  });

  it("sends neither without a reason", async () => {
    const fetchMock = stubFetch({ handoff: false });
    await preview();
    expect(url(fetchMock).searchParams.has("reason_code")).toBe(false);
    expect(url(fetchMock).searchParams.has("blocked_on")).toBe(false);
  });
});
