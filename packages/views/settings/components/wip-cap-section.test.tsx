import { beforeEach, describe, expect, it, vi } from "vitest";
import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { api } from "@multica/core/api";
import type { Workspace } from "@multica/core/types";
import { renderWithI18n } from "../../test/i18n";
import { WipCapSection } from "./wip-cap-section";

vi.mock("@multica/core/api", () => ({ api: { updateWorkspace: vi.fn() } }));
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

const workspace = (settings: Record<string, unknown>) => ({ id: "ws", settings }) as unknown as Workspace;
const LABEL = "Started issues per owner";

function mount(settings: Record<string, unknown>, canEdit = true) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return renderWithI18n(
    <QueryClientProvider client={client}>
      <WipCapSection workspace={workspace(settings)} canEdit={canEdit} />
    </QueryClientProvider>,
  );
}

describe("WipCapSection", () => {
  beforeEach(() => {
    vi.mocked(api.updateWorkspace).mockReset().mockResolvedValue({ id: "ws", settings: {} } as never);
  });

  it("shows the cap as off (0) by default and no Save until the value changes", () => {
    mount({});
    expect(screen.getByRole("spinbutton", { name: LABEL })).toHaveValue(0);
    expect(screen.getByText("Off")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
  });

  it("saves the owner limit and keeps the other wip_cap keys and settings", async () => {
    const user = userEvent.setup();
    mount({ other_key: 1, wip_cap: { limit: 0, urgent_bypass: false } });
    const input = screen.getByRole("spinbutton", { name: LABEL });
    await user.clear(input);
    await user.type(input, "3");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() =>
      expect(api.updateWorkspace).toHaveBeenCalledWith("ws", {
        settings: { other_key: 1, wip_cap: { limit: 3, urgent_bypass: false } },
      }),
    );
  });

  it("will not send a value the server would read as off or refuse", async () => {
    const user = userEvent.setup();
    mount({});
    const input = screen.getByRole("spinbutton", { name: LABEL });
    await user.clear(input);
    await user.type(input, "-2");
    expect(screen.getByText("Enter a whole number from 0 to 50. 0 turns the cap off.")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
    expect(api.updateWorkspace).not.toHaveBeenCalled();
  });

  it("shows a member the saved value read-only", () => {
    mount({ wip_cap: { limit: 3 } }, false);
    expect(screen.getByRole("spinbutton", { name: LABEL })).toBeDisabled();
    expect(screen.getByRole("spinbutton", { name: LABEL })).toHaveValue(3);
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
  });
});
