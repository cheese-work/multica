import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { beforeEach, expect, it, vi } from "vitest";
import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { api } from "@multica/core/api";
import type { RecoveryClaim } from "@multica/core/recovery-claims";
import { toast } from "sonner";
import { renderWithI18n } from "../../test/i18n";
import { RecoveryClaimsTab, formatClaimAge } from "./recovery-claims-tab";

vi.mock("@multica/core/api", () => ({
  api: { listRecoveryClaims: vi.fn(), reconcileRecoveryClaims: vi.fn() },
}));
vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "ws" }));
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn(), info: vi.fn() } }));

const list = vi.mocked(api.listRecoveryClaims);
const reconcile = vi.mocked(api.reconcileRecoveryClaims);

const stale = {
  id: "claim-stale", state: "ambiguous", mode: "fresh_replay", issue_id: "issue-1", failed_task_id: "task-failed",
  successor_task_id: null, claimed_at: "2026-12-10T10:00:00Z", age_seconds: 3700, stale: true, live: false, paced: true,
};
const live = {
  ...stale, id: "claim-live", state: "submitted", failed_task_id: "task-live", successor_task_id: "task-running", live: true,
};
const fresh = { ...stale, id: "claim-fresh", state: "claimed", failed_task_id: "task-fresh", age_seconds: 30, stale: false };

const page = (claims: RecoveryClaim[], next_cursor: string | null = null) => ({ claims, next_cursor });

function mount() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
  return renderWithI18n(
    <QueryClientProvider client={client}>
      <RecoveryClaimsTab />
    </QueryClientProvider>,
  );
}

beforeEach(() => {
  list.mockReset().mockResolvedValue(page([stale, live, fresh]));
  reconcile.mockReset().mockResolvedValue({ reconciled: 1, more: false });
  vi.mocked(toast.info).mockClear();
});

it("formats the age in the units the CLI prints", () => {
  expect(formatClaimAge(3700)).toBe("1h 1m");
  expect(formatClaimAge(90)).toBe("1m 30s");
  expect(formatClaimAge(42)).toBe("42s");
  expect(formatClaimAge(90_000)).toBe("1d 1h");
});

it("lists each claim with its state, tasks, age and status", async () => {
  mount();
  const row = (await screen.findByText("task-failed")).closest("tr")!;
  expect(within(row).getByText("Ambiguous")).toBeVisible();
  expect(within(row).getByText("issue-1")).toBeVisible();
  expect(within(row).getByText("1h 1m")).toBeVisible();
  expect(within(row).getByText("Stale")).toBeVisible();
  const liveRow = screen.getByText("task-live").closest("tr")!;
  expect(within(liveRow).getByText("task-running")).toBeVisible();
  expect(within(liveRow).getByText("Live")).toBeVisible();
});

it("offers Reconcile only on stale claims without live work", async () => {
  mount();
  await screen.findByText("task-failed");
  expect(screen.getByRole("button", { name: "Reconcile claim claim-stale" })).toBeVisible();
  expect(screen.queryByRole("button", { name: "Reconcile claim claim-live" })).toBeNull();
  expect(screen.queryByRole("button", { name: "Reconcile claim claim-fresh" })).toBeNull();
});

it("reconciles one claim only after the admin confirms", async () => {
  mount();
  fireEvent.click(await screen.findByRole("button", { name: "Reconcile claim claim-stale" }));
  expect(reconcile).not.toHaveBeenCalled();
  const dialog = await screen.findByRole("alertdialog");
  fireEvent.click(within(dialog).getByRole("button", { name: "Reconcile" }));
  await waitFor(() => expect(reconcile).toHaveBeenCalledWith("ws", "claim-stale"));
  await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
});

it("reconciles every stale claim from the page action", async () => {
  mount();
  await screen.findByText("task-failed");
  fireEvent.click(screen.getByRole("button", { name: "Reconcile stale claims" }));
  const dialog = await screen.findByRole("alertdialog");
  fireEvent.click(within(dialog).getByRole("button", { name: "Reconcile" }));
  await waitFor(() => expect(reconcile).toHaveBeenCalledWith("ws", undefined));
});

it("disables the page action when nothing is reconcilable", async () => {
  list.mockResolvedValue(page([live, fresh]));
  mount();
  await screen.findByText("task-live");
  expect(screen.getByRole("button", { name: "Reconcile stale claims" })).toBeDisabled();
});

it("loads the claims behind the first page on request", async () => {
  list.mockReset();
  list.mockResolvedValueOnce(page([live], "cursor-2")).mockResolvedValueOnce(page([stale]));
  mount();
  await screen.findByText("task-live");
  expect(screen.queryByText("task-failed")).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Load more" }));
  expect(await screen.findByText("task-failed")).toBeVisible();
  expect(list).toHaveBeenLastCalledWith("ws", "cursor-2");
  expect(screen.queryByRole("button", { name: "Load more" })).toBeNull();
});

it("keeps the page action enabled while unseen pages may hold stale claims", async () => {
  list.mockResolvedValue(page([live], "cursor-2"));
  mount();
  await screen.findByText("task-live");
  expect(screen.getByRole("button", { name: "Reconcile stale claims" })).toBeEnabled();
});

it("marks a native-resume claim as exempt from the cap and a paced one as counting", async () => {
  const exempt = { ...stale, id: "claim-native", mode: "native_resume", failed_task_id: "task-native", paced: false };
  list.mockResolvedValue(page([stale, exempt]));
  mount();
  const pacedRow = (await screen.findByText("task-failed")).closest("tr")!;
  expect(within(pacedRow).getByText("Counts toward cap")).toBeVisible();
  const exemptRow = screen.getByText("task-native").closest("tr")!;
  expect(within(exemptRow).getByText("Exempt (native resume)")).toBeVisible();
});

it("tells the admin when the bounded batch may have left stale claims", async () => {
  reconcile.mockResolvedValue({ reconciled: 200, more: true });
  mount();
  await screen.findByText("task-failed");
  fireEvent.click(screen.getByRole("button", { name: "Reconcile stale claims" }));
  const dialog = await screen.findByRole("alertdialog");
  fireEvent.click(within(dialog).getByRole("button", { name: "Reconcile" }));
  await waitFor(() => expect(toast.info).toHaveBeenCalledWith(expect.stringContaining("More stale claims may remain")));
});

it("keeps the dialog open when the reconcile fails", async () => {
  reconcile.mockRejectedValue(new Error("forbidden"));
  mount();
  fireEvent.click(await screen.findByRole("button", { name: "Reconcile claim claim-stale" }));
  const dialog = await screen.findByRole("alertdialog");
  fireEvent.click(within(dialog).getByRole("button", { name: "Reconcile" }));
  await waitFor(() => expect(reconcile).toHaveBeenCalled());
  expect(screen.getByRole("alertdialog")).toBeVisible();
});

it("shows the empty state and a retry on load failure", async () => {
  list.mockResolvedValueOnce(page([]));
  const first = mount();
  expect(await screen.findByText("No open recovery claims.")).toBeVisible();
  first.unmount();
  list.mockRejectedValueOnce(new Error("boom"));
  mount();
  expect(await screen.findByText("Could not load recovery claims.")).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Retry" }));
  expect(await screen.findByText("task-failed")).toBeVisible();
});
