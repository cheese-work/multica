import { describe, expect, it } from "vitest";
import { screen } from "@testing-library/react";
import type { Workspace } from "@multica/core/types";
import { renderWithI18n } from "../../test/i18n";
import { RunGuardsEffectiveRow } from "./run-guards-effective-row";

const base: Workspace = {
  id: "ws",
  name: "W",
  slug: "w",
  description: null,
  context: null,
  settings: {},
  repos: [],
  issue_prefix: "W",
  avatar_url: null,
  created_at: "",
  updated_at: "",
};

describe("RunGuardsEffectiveRow", () => {
  it("shows the modes and thresholds the server enforces", () => {
    renderWithI18n(
      <RunGuardsEffectiveRow
        workspace={{
          ...base,
          effective_run_guards: {
            runaway_mode: "block",
            run_budget_mode: "off",
            weekly_run_guard_mode: "off",
            weekly_max_runs: 30,
            stop_loss_mode: "off",
            stop_loss_runs: 20,
            stop_loss_tokens: 5000000,
          },
        }}
      />,
    );
    const text = screen.getByTestId("run-guards-effective").textContent ?? "";
    expect(text).toContain("Runaway block");
    expect(text).toContain("run budget off");
    expect(text).toContain("weekly off (max 30 runs)");
    expect(text).toContain("stop-loss off (20 runs");
  });

  it("renders nothing for a server without the field", () => {
    renderWithI18n(<RunGuardsEffectiveRow workspace={base} />);
    expect(screen.queryByTestId("run-guards-effective")).toBeNull();
  });
});
