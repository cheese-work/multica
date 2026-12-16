// @vitest-environment node
import { afterEach, expect, it, vi } from "vitest";
import { ApiClient } from "./client";

afterEach(() => vi.unstubAllGlobals());
const client = new ApiClient("https://api.example.test");

function respond(body: unknown) {
  const fetchMock = vi.fn().mockResolvedValue(new Response(JSON.stringify(body)));
  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
}

it("reads the receipts of an issue", async () => {
  const fetchMock = respond({
    receipts: [
      {
        id: "r1", issue_id: "i1", task_id: null, repo: "acme/app", pr: 7, head_sha: "abc",
        run_id: 11, attempt: 2, state: "refused", outcome: "refused", reason: "budget",
        started_at: "2026-12-16T00:00:00Z", closed_at: "2026-12-16T00:00:01Z",
      },
    ],
  });
  const res = await client.listIssueCIRerunReceipts("i1");
  expect(String(fetchMock.mock.calls[0]![0])).toBe("https://api.example.test/api/issues/i1/ci-rerun-receipts");
  expect(res.receipts).toHaveLength(1);
  expect(res.receipts[0]).toMatchObject({ state: "refused", reason: "budget", task_id: null, closed_at: "2026-12-16T00:00:01Z" });
});

it("reads a state this client does not know as unknown, not as a drop", async () => {
  respond({ receipts: [{ id: "r1", state: "queued_by_newer_server" }] });
  const res = await client.listIssueCIRerunReceipts("i1");
  expect(res.receipts).toHaveLength(1);
  expect(res.receipts[0]!.state).toBe("unknown");
});

it("falls back to no receipts on a malformed body", async () => {
  respond({ receipts: "nope" });
  await expect(client.listIssueCIRerunReceipts("i1")).resolves.toEqual({ receipts: [] });
});
