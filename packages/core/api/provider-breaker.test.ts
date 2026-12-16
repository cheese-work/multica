// @vitest-environment node
import { afterEach, expect, it, vi } from "vitest";
import { ApiClient } from "./client";
afterEach(() => vi.unstubAllGlobals());
const client = new ApiClient("https://api.example.test");

it("parses breakers and treats an unknown state as open", async () => {
  vi.stubGlobal(
    "fetch",
    vi.fn().mockResolvedValue(
      new Response(
        JSON.stringify({
          breakers: [
            { provider: "openai", state: "open", failure_count: 3, opened_at: "2026-11-07T02:00:00Z", next_probe_at: null, last_success_at: null, trip_evidence: null },
            { provider: "x", state: "melted" },
          ],
        }),
      ),
    ),
  );
  const [first, second] = await client.listProviderBreakers("ws");
  expect(first).toMatchObject({ provider: "openai", state: "open", failure_count: 3, trip_evidence: [], open_reason: "" });
  expect(second!.state).toBe("open");
});

it("parses draining state and probe fields, and defaults them for an older server", async () => {
  vi.stubGlobal(
    "fetch",
    vi.fn().mockResolvedValue(
      new Response(
        JSON.stringify({
          breakers: [
            { provider: "a", state: "draining", last_probe_at: "2026-11-07T02:10:00Z", probe_mode: "probe" },
            { provider: "b", state: "closed" },
            { provider: "c", state: "half_open", probe_mode: "future-mode" },
          ],
        }),
      ),
    ),
  );
  const [a, b, c] = await client.listProviderBreakers("ws");
  expect(a).toMatchObject({ state: "draining", last_probe_at: "2026-11-07T02:10:00Z", probe_mode: "probe" });
  expect(b).toMatchObject({ last_probe_at: null, probe_mode: "" });
  expect(c).toMatchObject({ state: "half_open", probe_mode: "" });
});

it("does not present a malformed body as no breakers", async () => {
  vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response('{"breakers":"nope"}')));
  await expect(client.listProviderBreakers("ws")).rejects.toThrow("Could not load provider breakers");
});

it("posts the reset to the provider path", async () => {
  const fetchMock = vi.fn().mockResolvedValue(new Response("{}"));
  vi.stubGlobal("fetch", fetchMock);
  await client.resetProviderBreaker("ws", "open ai");
  const [url, init] = fetchMock.mock.calls[0]!;
  expect(String(url)).toBe("https://api.example.test/api/workspaces/ws/provider-breakers/open%20ai/reset");
  expect(init.method).toBe("POST");
});

it("parses route-scoped breakers and derives the route for an older server", async () => {
  vi.stubGlobal(
    "fetch",
    vi.fn().mockResolvedValue(
      new Response(
        JSON.stringify({
          breakers: [
            { provider: "anthropic@group-7", base_provider: "anthropic", route: "group-7", state: "open" },
            { provider: "anthropic@group-9", state: "closed" },
            { provider: "openai", state: "closed" },
          ],
        }),
      ),
    ),
  );
  const [a, b, c] = await client.listProviderBreakers("ws");
  expect(a).toMatchObject({ provider: "anthropic@group-7", base_provider: "anthropic", route: "group-7" });
  expect(b).toMatchObject({ provider: "anthropic@group-9", base_provider: "anthropic", route: "group-9" });
  expect(c).toMatchObject({ provider: "openai", base_provider: "openai", route: "" });
});

it("resets a route-scoped breaker by its full key", async () => {
  const fetchMock = vi.fn().mockResolvedValue(new Response("{}"));
  vi.stubGlobal("fetch", fetchMock);
  await client.resetProviderBreaker("ws", "anthropic@group-7");
  expect(String(fetchMock.mock.calls[0]![0])).toBe("https://api.example.test/api/workspaces/ws/provider-breakers/anthropic%40group-7/reset");
});
