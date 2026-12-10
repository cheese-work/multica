import { beforeEach, describe, expect, it, vi } from "vitest";
import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { api } from "@multica/core/api";
import type { Workspace } from "@multica/core/types";
import { renderWithI18n } from "../../test/i18n";
import { PlanReviewSection } from "./plan-review-section";

vi.mock("@multica/core/api", () => ({ api: { updateWorkspace: vi.fn() } }));
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

const workspace = (settings: Record<string, unknown>) => ({ id: "ws", settings }) as unknown as Workspace;

function mount(settings: Record<string, unknown>, canEdit = true) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return renderWithI18n(
    <QueryClientProvider client={client}>
      <PlanReviewSection workspace={workspace(settings)} canEdit={canEdit} />
    </QueryClientProvider>,
  );
}

describe("PlanReviewSection", () => {
  beforeEach(() => {
    vi.mocked(api.updateWorkspace).mockReset().mockResolvedValue({ id: "ws", settings: {} } as never);
  });

  it("shows the default of two rounds and no Save until the value changes", () => {
    mount({});
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
    expect(screen.getByRole("spinbutton", { name: "Max plan review rounds" })).toHaveValue(2);
  });

  it("saves the new cap and keeps the other settings", async () => {
    const user = userEvent.setup();
    mount({ other_key: 1 });
    const input = screen.getByRole("spinbutton", { name: "Max plan review rounds" });
    await user.clear(input);
    await user.type(input, "3");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() =>
      expect(api.updateWorkspace).toHaveBeenCalledWith("ws", {
        settings: { other_key: 1, plan_review: { max_rounds: 3 } },
      }),
    );
  });

  it("will not send a value the server refuses", async () => {
    const user = userEvent.setup();
    mount({});
    const input = screen.getByRole("spinbutton", { name: "Max plan review rounds" });
    await user.clear(input);
    await user.type(input, "9");
    expect(screen.getByText("Enter a whole number from 1 to 5.")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
    expect(api.updateWorkspace).not.toHaveBeenCalled();
  });

  it("shows a member the saved value read-only", () => {
    mount({ plan_review: { max_rounds: 4 } }, false);
    expect(screen.getByRole("spinbutton", { name: "Max plan review rounds" })).toBeDisabled();
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
  });
});
