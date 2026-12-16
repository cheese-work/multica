// @vitest-environment node
import { afterEach, describe, expect, it, vi } from "vitest";
import { ApiClient } from "./client";

afterEach(() => vi.unstubAllGlobals());

function respond(body: unknown) {
  const fetch = vi.fn().mockResolvedValue(Response.json(body));
  vi.stubGlobal("fetch", fetch);
  return fetch;
}

const client = () => new ApiClient("https://api.example.test");

describe("WIP read model client calls (CHE-13096)", () => {
  it("sends wip_owner on the issue list", async () => {
    const fetch = respond({ issues: [], total: 0 });
    await client().listIssues({ wip_owner: "agent-1", limit: 50 });
    const url = new URL(fetch.mock.calls[0]![0]);
    expect(url.pathname).toBe("/api/issues");
    expect(url.searchParams.get("wip_owner")).toBe("agent-1");
  });

  it("posts the resume to the parked issue and returns the issue", async () => {
    const issue = { id: "i-1", status: "in_progress", wip: { started_at: "t", owner_id: "a", hold: null, parked: null } };
    const fetch = respond(issue);
    await expect(client().resumeWipParkedIssue("i-1")).resolves.toEqual(issue);
    const [url, init] = fetch.mock.calls[0]!;
    expect(new URL(url).pathname).toBe("/api/issues/i-1/wip/resume");
    expect(init.method).toBe("POST");
  });

  it("patches wip_cap and wip_decay without sending the settings blob", async () => {
    const fetch = respond({ id: "w-1" });
    await client().updateWorkspace("w-1", { wip_cap: { limit: 3, finish_first: true }, wip_decay: { mode: "shadow" } });
    const [url, init] = fetch.mock.calls[0]!;
    expect(new URL(url).pathname).toBe("/api/workspaces/w-1");
    expect(init.method).toBe("PATCH");
    expect(JSON.parse(init.body)).toEqual({ wip_cap: { limit: 3, finish_first: true }, wip_decay: { mode: "shadow" } });
  });
});
