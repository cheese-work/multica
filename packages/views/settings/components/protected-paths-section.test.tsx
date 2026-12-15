import { beforeEach, expect, it, vi } from "vitest";
import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { api } from "@multica/core/api";
import { useProtectedPathDraftStore } from "@multica/core/settings/draft-stores";
import { renderWithI18n } from "../../test/i18n";
import { ProtectedPathsSection, validPattern } from "./protected-paths-section";

vi.mock("@multica/core/api", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@multica/core/api")>()),
  api: { listProtectedPathPolicies: vi.fn(), setProtectedPathPolicy: vi.fn(), deleteProtectedPathPolicy: vi.fn() },
}));
let role: "owner" | "admin" | "member" = "owner";
vi.mock("@multica/core/permissions", () => ({ useCurrentMember: () => ({ role }) }));
vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "ws" }));
vi.mock("sonner", () => ({ toast: { error: vi.fn() } }));

const list = vi.mocked(api.listProtectedPathPolicies);
const put = vi.mocked(api.setProtectedPathPolicy);
const del = vi.mocked(api.deleteProtectedPathPolicy);

const policy = (over: Partial<Awaited<ReturnType<typeof api.listProtectedPathPolicies>>[number]> = {}) => ({
  name: "default", patterns: ["a/**", "b/**"], source: "workspace" as const, updated_at: null, ...over,
});

function mount() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return renderWithI18n(
    <QueryClientProvider client={client}>
      <ProtectedPathsSection />
    </QueryClientProvider>,
  );
}

beforeEach(() => {
  vi.clearAllMocks();
  role = "owner";
  useProtectedPathDraftStore.setState({ drafts: {} });
  list.mockResolvedValue([policy()]);
  put.mockImplementation(async (_ws, name, patterns) => policy({ name, patterns }));
  del.mockResolvedValue(undefined);
});

it("lists each policy with its patterns and source", async () => {
  list.mockResolvedValue([policy(), policy({ name: "extra", patterns: ["x/**"], source: "initial" })]);
  mount();
  const items = await screen.findByRole("list", { name: /default/ });
  expect(within(items).getByText("a/**")).toBeTruthy();
  expect(within(items).getByText("b/**")).toBeTruthy();
  expect(screen.getByText("Built-in")).toBeTruthy();
  expect(screen.getByText("Stored but not enforced")).toBeTruthy();
});

it("is hidden from a plain member and makes no request", () => {
  role = "member";
  mount();
  expect(screen.queryByText("Protected paths")).toBeNull();
  expect(list).not.toHaveBeenCalled();
});

it("is shown to an admin", async () => {
  role = "admin";
  mount();
  expect(await screen.findByText("Protected paths")).toBeTruthy();
});

it("adds a pattern to the existing ones", async () => {
  mount();
  const box = await screen.findByLabelText("Add a pattern to policy default");
  fireEvent.change(box, { target: { value: " docs/** " } });
  fireEvent.click(screen.getByRole("button", { name: "Add" }));
  await waitFor(() => expect(put).toHaveBeenCalledWith("ws", "default", ["a/**", "b/**", "docs/**"]));
});

it("refuses an invalid or duplicate pattern before any request", async () => {
  mount();
  const box = await screen.findByLabelText("Add a pattern to policy default");
  fireEvent.change(box, { target: { value: "../x" } });
  expect(screen.getByRole("alert").textContent).toMatch(/relative path/);
  expect((screen.getByRole("button", { name: "Add" }) as HTMLButtonElement).disabled).toBe(true);
  fireEvent.change(box, { target: { value: "a/**" } });
  expect(screen.getByRole("alert").textContent).toMatch(/already in the policy/);
  expect(put).not.toHaveBeenCalled();
});

it("removes one pattern and keeps the rest", async () => {
  mount();
  fireEvent.click(await screen.findByRole("button", { name: "Remove a/**" }));
  await waitFor(() => expect(put).toHaveBeenCalledWith("ws", "default", ["b/**"]));
});

it("cannot remove the last pattern", async () => {
  list.mockResolvedValue([policy({ patterns: ["only/**"] })]);
  mount();
  const remove = (await screen.findByRole("button", { name: "Remove only/**" })) as HTMLButtonElement;
  expect(remove.disabled).toBe(true);
  expect(remove.title).toMatch(/at least one pattern/);
});

it("resets a stored policy after a confirmation, and offers no reset for the built-in one", async () => {
  mount();
  fireEvent.click(await screen.findByRole("button", { name: "Reset to built-in" }));
  expect(del).not.toHaveBeenCalled();
  fireEvent.click(screen.getByRole("button", { name: "Reset" }));
  await waitFor(() => expect(del).toHaveBeenCalledWith("ws", "default"));
});

it("offers no reset when the policy is the built-in one", async () => {
  list.mockResolvedValue([policy({ source: "initial" })]);
  mount();
  await screen.findByText("Built-in");
  expect(screen.queryByRole("button", { name: "Reset to built-in" })).toBeNull();
});

it("keeps the typed pattern when the section remounts", async () => {
  const first = mount();
  fireEvent.change(await screen.findByLabelText("Add a pattern to policy default"), { target: { value: "keep/**" } });
  first.unmount();
  mount();
  expect(((await screen.findByLabelText("Add a pattern to policy default")) as HTMLInputElement).value).toBe("keep/**");
});

it("mirrors the server pattern rule", () => {
  expect(validPattern("docs/**")).toBe(true);
  for (const bad of ["", "/etc/**", "a/../b", "..", "a\0b"]) expect(validPattern(bad)).toBe(false);
});
