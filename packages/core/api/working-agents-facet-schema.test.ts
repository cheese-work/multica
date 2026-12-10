// @vitest-environment node
import { describe, expect, it } from "vitest";
import { IssueTableFacetsResponseSchema } from "./schemas";

function parse(values: unknown[]) {
  return IssueTableFacetsResponseSchema.parse({
    query_fingerprint: "fp",
    total: 0,
    facets: [{ kind: "working_agents", values }],
  }).facets[0]!.values;
}

describe("working_agents facet breakdown schema", () => {
  it("keeps a well-formed breakdown", () => {
    const [value] = parse([
      {
        key: "agent-1",
        count: 2,
        breakdown: [
          { host_name: "host-a", runtime_name: "rt-a", model: "model-x", preset_name: "default", count: 2 },
        ],
      },
    ]);
    expect(value?.breakdown).toEqual([
      { host_name: "host-a", runtime_name: "rt-a", model: "model-x", preset_name: "default", count: 2 },
    ]);
  });

  it("accepts an older server that sends no breakdown", () => {
    const [value] = parse([{ key: "agent-1", count: 1 }]);
    expect(value?.count).toBe(1);
    expect(value?.breakdown).toBeUndefined();
  });

  it("drops a malformed breakdown without dropping the agent row", () => {
    const [value] = parse([{ key: "agent-1", count: 1, breakdown: "nope" }]);
    expect(value).toMatchObject({ key: "agent-1", count: 1 });
    expect(value?.breakdown).toBeUndefined();
  });

  it("defaults unresolved text fields to empty strings", () => {
    const [value] = parse([
      { key: "agent-1", count: 1, breakdown: [{ host_name: null, count: 1 }] },
    ]);
    expect(value?.breakdown?.[0]).toMatchObject({ host_name: "", model: "", preset_name: "", count: 1 });
  });
});
