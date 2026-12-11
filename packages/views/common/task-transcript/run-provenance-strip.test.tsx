import { afterEach, describe, expect, it } from "vitest";
import { cleanup, screen } from "@testing-library/react";
import type { TaskProvenance } from "@multica/core/types";
import { renderWithI18n } from "../../test/i18n";
import { RunProvenanceStrip } from "./run-provenance-strip";

const prov = (over: Partial<TaskProvenance> = {}): TaskProvenance => ({
  runtime_name: "example-host",
  host_name: "example-host.local",
  model: "claude-sonnet-5-5",
  preset_name: "Deep",
  thinking_level: "high",
  context_cap: "--ctx 200k",
  ...over,
});

describe("RunProvenanceStrip", () => {
  afterEach(cleanup);

  it("shows runtime · model · reasoning · preset with the full record on hover", () => {
    renderWithI18n(<RunProvenanceStrip provenance={prov()} />);
    const el = screen.getByTestId("run-provenance");
    expect(el).toHaveTextContent("example-host · claude-sonnet-5-5 · high · preset: Deep");
    expect(el.getAttribute("title")).toContain("Host: example-host.local");
    expect(el.getAttribute("title")).toContain("Context cap: --ctx 200k");
  });

  it("skips unrecorded parts on a legacy run but keeps the default preset", () => {
    renderWithI18n(
      <RunProvenanceStrip
        provenance={prov({ runtime_name: null, host_name: null, model: null, thinking_level: null, context_cap: null, preset_name: "default" })}
      />,
    );
    expect(screen.getByTestId("run-provenance")).toHaveTextContent(/^preset: default$/);
  });

  it("renders nothing when the backend omits provenance", () => {
    renderWithI18n(<RunProvenanceStrip />);
    expect(screen.queryByTestId("run-provenance")).toBeNull();
  });
});
