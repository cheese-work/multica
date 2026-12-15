import { beforeEach, describe, expect, it, vi } from "vitest";
import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { api } from "@multica/core/api";
import type { Workspace } from "@multica/core/types";
import { renderWithI18n } from "../../test/i18n";
import { WipCapSection } from "./wip-cap-section";

vi.mock("@multica/core/api", () => ({ api: { updateWorkspace: vi.fn(), getWorkspace: vi.fn() } }));
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

const workspace = (settings: Record<string, unknown>) => ({ id: "ws", settings }) as unknown as Workspace;
let stored: Record<string, unknown> = {};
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
    stored = {};
    vi.mocked(api.getWorkspace).mockReset().mockImplementation(async () => ({ id: "ws", settings: stored }) as never);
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
    stored = { other_key: 1, wip_cap: { limit: 0, urgent_bypass: false } };
    mount(stored);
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

  it("merges the limit into the settings stored now, not the cached copy", async () => {
    const user = userEvent.setup();
    // The page cached {a:1}; another admin has since stored {a:1, b:2}.
    stored = { a: 1, b: 2, wip_cap: { limit: 0, finish_first: true } };
    mount({ a: 1, wip_cap: { limit: 0 } });
    const input = screen.getByRole("spinbutton", { name: LABEL });
    await user.clear(input);
    await user.type(input, "3");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() =>
      expect(api.updateWorkspace).toHaveBeenCalledWith("ws", {
        settings: { a: 1, b: 2, wip_cap: { limit: 3, finish_first: true } },
      }),
    );
  });

  it("keeps an edit typed while an earlier save is still in flight", async () => {
    const user = userEvent.setup();
    let release: (value: unknown) => void = () => {};
    vi.mocked(api.updateWorkspace).mockReturnValue(new Promise((resolve) => (release = resolve)) as never);
    mount({});
    const input = screen.getByRole("spinbutton", { name: LABEL });
    await user.clear(input);
    await user.type(input, "3");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(api.updateWorkspace).toHaveBeenCalled());
    // The field is locked during the save, so a newer edit cannot be lost.
    expect(input).toBeDisabled();
    release({ id: "ws", settings: { wip_cap: { limit: 3 } } });
    await waitFor(() => expect(input).not.toBeDisabled());
    expect(input).toHaveValue(0);
  });
});
