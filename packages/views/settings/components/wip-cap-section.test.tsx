import { beforeEach, describe, expect, it, vi } from "vitest";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { api } from "@multica/core/api";
import type { Workspace } from "@multica/core/types";
import { renderWithI18n } from "../../test/i18n";
import { workspaceKeys } from "@multica/core/workspace/queries";
import { useQuery } from "@tanstack/react-query";
import { WipCapSection } from "./wip-cap-section";

vi.mock("@multica/core/api", () => ({ api: { updateWorkspace: vi.fn() } }));
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

const workspace = (settings: Record<string, unknown>) => ({ id: "ws", settings }) as unknown as Workspace;
const LIMIT = "Started issues per owner";
const MODE = "Stale work decay";
const FINISH_FIRST = "Finish started work first";
const IN_PROGRESS_HOURS = "Park idle started issues after (hours)";
const BLOCKED_HOURS = "Park idle blocked issues after (hours)";
const MAX_WAIT = "Fresh work waits at most (minutes)";

function mount(settings: Record<string, unknown>, canEdit = true) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return renderWithI18n(
    <QueryClientProvider client={client}>
      <WipCapSection workspace={workspace(settings)} canEdit={canEdit} />
    </QueryClientProvider>,
  );
}

async function typeInto(user: ReturnType<typeof userEvent.setup>, name: string, text: string) {
  const input = screen.getByRole("spinbutton", { name });
  await user.clear(input);
  await user.type(input, text);
  return input;
}

describe("WipCapSection", () => {
  beforeEach(() => {
    vi.mocked(api.updateWorkspace).mockReset().mockResolvedValue({ id: "ws", settings: {} } as never);
  });

  it("shows everything off by default with no Save until a number changes", () => {
    mount({});
    expect(screen.getByRole("spinbutton", { name: LIMIT })).toHaveValue(0);
    expect(screen.getByRole("spinbutton", { name: IN_PROGRESS_HOURS })).toHaveValue(24);
    expect(screen.getByRole("spinbutton", { name: BLOCKED_HOURS })).toHaveValue(72);
    expect(screen.getByRole("switch", { name: FINISH_FIRST })).not.toBeChecked();
    expect(screen.queryByRole("spinbutton", { name: MAX_WAIT })).toBeNull();
    // The decay mode reads Off, and so does the limit.
    expect(screen.getAllByText("Off")).toHaveLength(2);
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
  });

  it("lists the rollout order and marks where the saved settings are", () => {
    mount({ wip_decay: { mode: "shadow" } });
    const steps = within(screen.getByRole("list")).getAllByRole("listitem");
    expect(steps.map((li) => li.textContent)).toEqual([
      "1. Ship with the limit and decay off",
      "2. Set decay to Shadow for one day and read what it would park — you are here",
      "3. Set decay to Act",
      "4. Set the owner limit to 3",
    ]);
    expect(steps[1]).toHaveAttribute("aria-current", "step");
  });

  it("warns when the limit is on but decay does not park stale work", () => {
    mount({ wip_cap: { limit: 3 } });
    expect(screen.getByRole("status")).toHaveTextContent("decay is not set to Act");
  });

  it("saves the limit through the wip_cap patch, never the whole settings object", async () => {
    const user = userEvent.setup();
    mount({ other_key: 1, wip_cap: { limit: 0, urgent_bypass: false } });
    await typeInto(user, LIMIT, "3");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(api.updateWorkspace).toHaveBeenCalledWith("ws", { wip_cap: { limit: 3 } }));
    expect(vi.mocked(api.updateWorkspace).mock.calls[0]![1]).not.toHaveProperty("settings");
  });

  it("sends only the numbers that changed, each to its own patch", async () => {
    const user = userEvent.setup();
    mount({ wip_cap: { limit: 3, finish_first: true, max_wait_minutes: 60 } });
    await typeInto(user, MAX_WAIT, "45");
    await typeInto(user, BLOCKED_HOURS, "48");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() =>
      expect(api.updateWorkspace).toHaveBeenCalledWith("ws", {
        wip_cap: { max_wait_minutes: 45 },
        wip_decay: { blocked_hours: 48 },
      }),
    );
  });

  it("saves the finish-first toggle at once through the wip_cap patch", async () => {
    const user = userEvent.setup();
    mount({});
    await user.click(screen.getByRole("switch", { name: FINISH_FIRST }));
    await waitFor(() => expect(api.updateWorkspace).toHaveBeenCalledWith("ws", { wip_cap: { finish_first: true } }));
  });

  it("saves the decay mode at once through the wip_decay patch", async () => {
    const user = userEvent.setup();
    mount({});
    await user.click(screen.getByRole("combobox", { name: MODE }));
    await user.click(await screen.findByRole("option", { name: "Shadow (log only)" }));
    await waitFor(() => expect(api.updateWorkspace).toHaveBeenCalledWith("ws", { wip_decay: { mode: "shadow" } }));
  });

  it("will not send a value the server would refuse", async () => {
    const user = userEvent.setup();
    mount({});
    await typeInto(user, LIMIT, "-2");
    expect(screen.getByText("Enter a whole number from 0 to 50. 0 turns the cap off.")).toBeInTheDocument();
    await typeInto(user, IN_PROGRESS_HOURS, "0");
    expect(screen.getByText("Enter hours above 0 and at most 720.")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
    expect(api.updateWorkspace).not.toHaveBeenCalled();
  });

  it("shows a member the saved values read-only", () => {
    mount({ wip_cap: { limit: 3, finish_first: true }, wip_decay: { mode: "act" } }, false);
    expect(screen.getByRole("spinbutton", { name: LIMIT })).toBeDisabled();
    expect(screen.getByRole("spinbutton", { name: LIMIT })).toHaveValue(3);
    expect(screen.getByRole("switch", { name: FINISH_FIRST })).toHaveAttribute("aria-disabled", "true");
    expect(screen.getByText("Act (park)")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
  });

  it("keeps an edit typed while an earlier save is still in flight", async () => {
    const user = userEvent.setup();
    let release: (value: unknown) => void = () => {};
    vi.mocked(api.updateWorkspace).mockReturnValue(new Promise((resolve) => (release = resolve)) as never);
    mount({});
    const input = await typeInto(user, LIMIT, "3");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(api.updateWorkspace).toHaveBeenCalled());
    // The fields are locked during the save, so a newer edit cannot be lost.
    expect(input).toBeDisabled();
    release({ id: "ws", settings: { wip_cap: { limit: 3 } } });
    await waitFor(() => expect(input).not.toBeDisabled());
    // The cached workspace prop still says 0; the draft was cleared because it was the one submitted.
    expect(input).toHaveValue(0);
  });

  it("keeps an unsent or invalid edit when another field saves", async () => {
    const user = userEvent.setup();
    mount({});
    await typeInto(user, LIMIT, "3");
    // 0 hours is invalid, so it is never sent and its message must stay.
    await typeInto(user, BLOCKED_HOURS, "0");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(api.updateWorkspace).toHaveBeenCalledWith("ws", { wip_cap: { limit: 3 } }));
    expect(screen.getByRole("spinbutton", { name: BLOCKED_HOURS })).toHaveValue(0);
    expect(screen.getByText("Enter hours above 0 and at most 720.")).toBeInTheDocument();
  });
});

// The save answer lands in the workspace query and the form reads it back.
describe("WipCapSection save round trip", () => {
  // Plays the server: the patch merges named keys into what is stored.
  const stored: Record<string, unknown> = {};
  function Harness() {
    const { data } = useQuery({
      queryKey: workspaceKeys.list(),
      queryFn: async () => [{ id: "ws", settings: structuredClone(stored) } as unknown as Workspace],
      staleTime: Infinity,
    });
    const workspace = data?.[0];
    return workspace ? <WipCapSection workspace={workspace} canEdit /> : null;
  }

  beforeEach(() => {
    for (const key of Object.keys(stored)) delete stored[key];
    Object.assign(stored, { other_key: { keep: true }, wip_cap: { limit: 0, urgent_bypass: false } });
    vi.mocked(api.updateWorkspace).mockReset().mockImplementation((async (_id: string, body: Record<string, Record<string, unknown>>) => {
      if (body.wip_cap) stored.wip_cap = { ...(stored.wip_cap as object), ...body.wip_cap };
      if (body.wip_decay) stored.wip_decay = { ...(stored.wip_decay as object), ...body.wip_decay };
      return { id: "ws", settings: structuredClone(stored) };
    }) as never);
  });

  it("shows the saved cap and decay values and keeps unrelated settings", async () => {
    const user = userEvent.setup();
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    renderWithI18n(
      <QueryClientProvider client={client}>
        <Harness />
      </QueryClientProvider>,
    );
    await user.click(await screen.findByRole("combobox", { name: MODE }));
    await user.click(await screen.findByRole("option", { name: "Act (park)" }));
    await waitFor(() => expect(screen.getByRole("combobox", { name: MODE })).toHaveTextContent("Act (park)"));
    await typeInto(user, LIMIT, "3");
    await typeInto(user, BLOCKED_HOURS, "48");
    await user.click(screen.getByRole("button", { name: "Save" }));

    await waitFor(() => expect(screen.queryByRole("button", { name: "Save" })).toBeNull());
    expect(screen.getByRole("spinbutton", { name: LIMIT })).toHaveValue(3);
    expect(screen.getByRole("spinbutton", { name: BLOCKED_HOURS })).toHaveValue(48);
    // The rollout list now marks the last step, and the warning is gone.
    expect(screen.getByRole("list").querySelector('[aria-current="step"]')).toHaveTextContent("4. Set the owner limit to 3");
    expect(screen.queryByRole("status")).toBeNull();
    // What the server holds: the named keys changed, everything else is as it was.
    expect(stored).toEqual({
      other_key: { keep: true },
      wip_cap: { limit: 3, urgent_bypass: false },
      wip_decay: { mode: "act", blocked_hours: 48 },
    });
    // A reload reads the same values from the query.
    expect(client.getQueryData<Workspace[]>(workspaceKeys.list())?.[0]?.settings).toEqual(stored);
  });
});
