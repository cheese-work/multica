import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { api, ApiError } from "@multica/core/api";
import { signPasskeyChallenge } from "@multica/core/auth/webauthn";
import { useProtectedPathDraftStore } from "@multica/core/settings/draft-stores";
import { renderWithI18n } from "../../test/i18n";
import { ProtectedPathsSection, validPattern } from "./protected-paths-section";

vi.mock("@multica/core/api", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@multica/core/api")>()),
  api: {
    listProtectedPathPolicies: vi.fn(), challengeProtectedPathPolicy: vi.fn(), setProtectedPathPolicy: vi.fn(), deleteProtectedPathPolicy: vi.fn(),
    listProtectedPathExceptions: vi.fn(), revokeProtectedPathException: vi.fn(),
  },
}));
vi.mock("@multica/core/auth/webauthn", () => ({ signPasskeyChallenge: vi.fn() }));
let role: "owner" | "admin" | "member" = "owner";
vi.mock("@multica/core/permissions", () => ({ useCurrentMember: () => ({ role }) }));
vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "ws" }));
const toastError = vi.fn();
vi.mock("sonner", () => ({ toast: { error: (...a: unknown[]) => toastError(...a) } }));

const list = vi.mocked(api.listProtectedPathPolicies);
const challenge = vi.mocked(api.challengeProtectedPathPolicy);
const sign = vi.mocked(signPasskeyChallenge);
const put = vi.mocked(api.setProtectedPathPolicy);
const BASE = "a".repeat(64);
const assertion = { challenge_id: "c1", credential: { id: "cred" } };
/** The write the screen sent: the patterns and base digest, signed with the passkey. */
const signed = (patterns: string[]) => ({ patterns, base_sha256: BASE, assertion });
const del = vi.mocked(api.deleteProtectedPathPolicy);
const listEx = vi.mocked(api.listProtectedPathExceptions);
const revokeEx = vi.mocked(api.revokeProtectedPathException);

const exception = (over: Partial<Awaited<ReturnType<typeof api.listProtectedPathExceptions>>[number]> = {}) => ({
  id: "g1", issue_id: "i1", name: "default", repo_id: "42", branch: "agent/x/task",
  head_sha: "0123456789abcdef0123456789abcdef01234567", paths: ["**/AGENTS.md"], reason: "Upstream sync line",
  expires_at: "2099-01-01T00:00:00Z", revoked_at: null, active: true, ...over,
});

const policy = (over: Partial<Awaited<ReturnType<typeof api.listProtectedPathPolicies>>[number]> = {}) => ({
  name: "default", patterns: ["a/**", "b/**"], source: "workspace" as const, updated_at: null, sha256: BASE, ...over,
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
  challenge.mockResolvedValue({ challenge_id: "c1", options: { publicKey: {} }, expires_at: "2099-01-01T00:00:00Z" });
  sign.mockResolvedValue(assertion);
  put.mockResolvedValue(undefined);
  del.mockResolvedValue(undefined);
  listEx.mockResolvedValue([]);
  revokeEx.mockResolvedValue(undefined);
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
  await waitFor(() => expect(put).toHaveBeenCalledWith("ws", "default", signed(["a/**", "b/**", "docs/**"])));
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
  await waitFor(() => expect(put).toHaveBeenCalledWith("ws", "default", signed(["b/**"])));
});

it("signs every write with the owner's passkey over the exact change and the digest the page read", async () => {
  mount();
  fireEvent.click(await screen.findByRole("button", { name: "Remove a/**" }));
  await waitFor(() => expect(put).toHaveBeenCalledTimes(1));
  expect(challenge).toHaveBeenCalledWith("ws", "default", { patterns: ["b/**"], base_sha256: BASE });
  expect(sign).toHaveBeenCalledTimes(1);
});

it("challenges a reset as a delete over the stored version", async () => {
  mount();
  fireEvent.click(await screen.findByRole("button", { name: "Reset to built-in" }));
  fireEvent.click(screen.getByRole("button", { name: "Reset" }));
  await waitFor(() => expect(del).toHaveBeenCalledTimes(1));
  expect(challenge).toHaveBeenCalledWith("ws", "default", { delete: true, base_sha256: BASE });
});

it("saves nothing and keeps the edit when the passkey prompt is dismissed", async () => {
  sign.mockRejectedValue(new Error("NotAllowedError"));
  mount();
  fireEvent.click(await screen.findByRole("button", { name: "Edit a/**" }));
  fireEvent.change(screen.getByLabelText("Edit pattern a/**"), { target: { value: "c/**" } });
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(toastError).toHaveBeenCalledWith(expect.stringMatching(/passkey prompt was closed/)));
  expect(put).not.toHaveBeenCalled();
  expect((screen.getByLabelText("Edit pattern a/**") as HTMLInputElement).value).toBe("c/**");
});

it("shows a refresh notice on a stale base, shows the current version, and keeps the unsent edit", async () => {
  const current = "b".repeat(64);
  challenge.mockRejectedValue(new ApiError("stale", 409, "Conflict", { code: "stale_base", current_sha256: current, patterns: ["new/**"], source: "workspace" }));
  mount();
  fireEvent.click(await screen.findByRole("button", { name: "Edit a/**" }));
  fireEvent.change(screen.getByLabelText("Edit pattern a/**"), { target: { value: "c/**" } });
  list.mockResolvedValue([policy({ patterns: ["new/**", "b/**"], sha256: current })]);
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  expect((await screen.findByRole("alert", {}, { timeout: 3000 })).textContent).toMatch(/changed since you opened the page/);
  expect(put).not.toHaveBeenCalled();
  expect(sign).not.toHaveBeenCalled();
  expect(await screen.findByText("new/**")).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: "Dismiss" }));
  expect(screen.queryByText(/changed since you opened the page/)).toBeNull();
});

it("shows an admin the policies read-only, with the reason and no write control", async () => {
  role = "admin";
  mount();
  expect(await screen.findByText("a/**")).toBeTruthy();
  expect(screen.getByText(/Only the workspace owner can change protected paths/)).toBeTruthy();
  for (const name of [/^Remove /, /^Edit /, "Add", "Reset to built-in"]) expect(screen.queryByRole("button", { name })).toBeNull();
  expect(screen.queryByLabelText("Add a pattern to policy default")).toBeNull();
});

it("lets an admin revoke an exception even though the policies are read-only", async () => {
  role = "admin";
  listEx.mockResolvedValue([exception()]);
  mount();
  fireEvent.click(await screen.findByRole("button", { name: /^Revoke the exception/ }));
  await waitFor(() => expect(revokeEx).toHaveBeenCalledWith("i1", "g1"));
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
  await waitFor(() => expect(del).toHaveBeenCalledWith("ws", "default", { base_sha256: BASE, assertion }));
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

it("shows an empty state when there is no active exception", async () => {
  mount();
  expect(await screen.findByText("No active one-time exceptions.")).toBeTruthy();
});

it("lists each active exception with branch, short commit, paths and reason", async () => {
  listEx.mockResolvedValue([exception(), exception({ id: "g2", branch: "agent/y/other", paths: ["docs/**"], reason: "Docs fix" })]);
  mount();
  const rows = await screen.findByRole("list", { name: "One-time exceptions" });
  expect(rows.textContent).toContain("agent/x/task @ 0123456789");
  expect(rows.textContent).toContain("agent/y/other @ 0123456789");
  expect(rows.textContent).not.toContain("0123456789a");
  expect(within(rows).getByText("**/AGENTS.md")).toBeTruthy();
  expect(within(rows).getByText("Upstream sync line")).toBeTruthy();
  expect(within(rows).getByText("docs/**")).toBeTruthy();
  expect(within(rows).getByText("Docs fix")).toBeTruthy();
});

it("hides an exception that is no longer active", async () => {
  listEx.mockResolvedValue([exception({ active: false, revoked_at: "2026-12-15T00:00:00Z" })]);
  mount();
  expect(await screen.findByText("No active one-time exceptions.")).toBeTruthy();
});

it("revokes an exception on its own issue and refetches the list", async () => {
  listEx.mockResolvedValueOnce([exception()]).mockResolvedValue([]);
  mount();
  fireEvent.click(await screen.findByRole("button", { name: "Revoke the exception for agent/x/task at 0123456789" }));
  await waitFor(() => expect(revokeEx).toHaveBeenCalledWith("i1", "g1"));
  expect(await screen.findByText("No active one-time exceptions.")).toBeTruthy();
  expect(listEx).toHaveBeenCalledTimes(2);
});

it("tells the person when a revoke fails and keeps the exception listed", async () => {
  listEx.mockResolvedValue([exception()]);
  revokeEx.mockRejectedValue(new Error("exception not found"));
  mount();
  fireEvent.click(await screen.findByRole("button", { name: /Revoke the exception/ }));
  await waitFor(() => expect(toastError).toHaveBeenCalledWith("exception not found"));
  expect(screen.getByText("agent/x/task", { exact: false })).toBeTruthy();
});

it("shows an error with a retry when the exceptions cannot load, while policies still show", async () => {
  listEx.mockRejectedValueOnce(new Error("boom")).mockResolvedValue([exception()]);
  mount();
  expect(await screen.findByText("Could not load the exceptions.")).toBeTruthy();
  expect(await screen.findByRole("list", { name: /Patterns of policy default/ })).toBeTruthy();
  fireEvent.click(within(screen.getByText("Could not load the exceptions.").closest("[role=alert]") as HTMLElement).getByRole("button"));
  expect(await screen.findByRole("list", { name: "One-time exceptions" })).toBeTruthy();
});

it("makes no exception request for a plain member", () => {
  role = "member";
  mount();
  expect(listEx).not.toHaveBeenCalled();
});

it("edits one pattern in place and saves all patterns in one write", async () => {
  mount();
  fireEvent.click(await screen.findByRole("button", { name: "Edit a/**" }));
  const box = screen.getByLabelText("Edit pattern a/**");
  fireEvent.change(box, { target: { value: " c/** " } });
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(put).toHaveBeenCalledTimes(1));
  expect(put).toHaveBeenCalledWith("ws", "default", signed(["c/**", "b/**"]));
});

it("refuses an edit to an invalid or duplicate pattern before any request", async () => {
  mount();
  fireEvent.click(await screen.findByRole("button", { name: "Edit a/**" }));
  const box = screen.getByLabelText("Edit pattern a/**");
  fireEvent.change(box, { target: { value: "../x" } });
  expect(screen.getByRole("alert").textContent).toMatch(/relative path/);
  expect((screen.getByRole("button", { name: "Save" }) as HTMLButtonElement).disabled).toBe(true);
  fireEvent.change(box, { target: { value: "b/**" } });
  expect(screen.getByRole("alert").textContent).toMatch(/already in the policy/);
  expect((screen.getByRole("button", { name: "Save" }) as HTMLButtonElement).disabled).toBe(true);
  expect(put).not.toHaveBeenCalled();
});

it("cannot save an unchanged pattern, and Cancel leaves the policy alone", async () => {
  mount();
  fireEvent.click(await screen.findByRole("button", { name: "Edit a/**" }));
  expect((screen.getByRole("button", { name: "Save" }) as HTMLButtonElement).disabled).toBe(true);
  fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
  expect(screen.queryByLabelText("Edit pattern a/**")).toBeNull();
  expect(put).not.toHaveBeenCalled();
});

it("keeps the edit open and reports the error when the save is refused", async () => {
  put.mockRejectedValue(new Error("forbidden"));
  mount();
  fireEvent.click(await screen.findByRole("button", { name: "Edit a/**" }));
  fireEvent.change(screen.getByLabelText("Edit pattern a/**"), { target: { value: "c/**" } });
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(toastError).toHaveBeenCalledWith("forbidden"));
  expect(screen.getByLabelText("Edit pattern a/**")).toBeTruthy();
});

it("keeps an unsent edit when another row is opened, and across a remount", async () => {
  const first = mount();
  fireEvent.click(await screen.findByRole("button", { name: "Edit a/**" }));
  fireEvent.change(screen.getByLabelText("Edit pattern a/**"), { target: { value: "keep/**" } });
  fireEvent.click(screen.getByRole("button", { name: "Edit b/**" }));
  expect((screen.getByLabelText("Edit pattern a/**") as HTMLInputElement).value).toBe("keep/**");
  expect((screen.getByLabelText("Edit pattern b/**") as HTMLInputElement).value).toBe("b/**");
  first.unmount();
  mount();
  expect(((await screen.findByLabelText("Edit pattern a/**")) as HTMLInputElement).value).toBe("keep/**");
  expect(put).not.toHaveBeenCalled();
});

it("drops the unsent edit only on Cancel or after a successful Save", async () => {
  mount();
  fireEvent.click(await screen.findByRole("button", { name: "Edit a/**" }));
  fireEvent.click(screen.getByRole("button", { name: "Edit b/**" }));
  fireEvent.click(within(screen.getByLabelText("Edit pattern a/**").closest("form") as HTMLElement).getByRole("button", { name: "Cancel" }));
  expect(screen.queryByLabelText("Edit pattern a/**")).toBeNull();
  expect(screen.getByLabelText("Edit pattern b/**")).toBeTruthy();
  fireEvent.change(screen.getByLabelText("Edit pattern b/**"), { target: { value: "z/**" } });
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(put).toHaveBeenCalledWith("ws", "default", signed(["a/**", "z/**"])));
  await waitFor(() => expect(screen.queryByLabelText("Edit pattern b/**")).toBeNull());
});

it("keeps an unsent row edit when another pattern is added", async () => {
  mount();
  fireEvent.click(await screen.findByRole("button", { name: "Edit a/**" }));
  fireEvent.change(screen.getByLabelText("Edit pattern a/**"), { target: { value: "keep/**" } });
  fireEvent.change(screen.getByLabelText("Add a pattern to policy default"), { target: { value: "docs/**" } });
  fireEvent.click(screen.getByRole("button", { name: "Add" }));
  await waitFor(() => expect(put).toHaveBeenCalledWith("ws", "default", signed(["a/**", "b/**", "docs/**"])));
  await waitFor(() => expect((screen.getByLabelText("Add a pattern to policy default") as HTMLInputElement).value).toBe(""));
  expect((screen.getByLabelText("Edit pattern a/**") as HTMLInputElement).value).toBe("keep/**");
});

it("shows no row editor and sends no write to an admin who has an owner's open edit in the draft", async () => {
  useProtectedPathDraftStore.getState().setDraft("ws:default", { "edit:a/**": "changed/**", pattern: "typed/**" });
  role = "admin";
  mount();
  expect(await screen.findByText("a/**")).toBeTruthy();
  expect(screen.queryByLabelText("Edit pattern a/**")).toBeNull();
  expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
  expect(put).not.toHaveBeenCalled();
  expect(challenge).not.toHaveBeenCalled();
});

describe("expiry while the panel stays open", () => {
  afterEach(() => vi.useRealTimers());

  it("drops a row when its expires_at passes, and keeps the later one", async () => {
    vi.useFakeTimers({ toFake: ["Date", "setTimeout", "clearTimeout"] });
    vi.setSystemTime(new Date("2026-12-15T10:00:00Z"));
    listEx.mockResolvedValue([
      exception({ id: "soon", branch: "agent/soon", expires_at: "2026-12-15T10:05:00Z" }),
      exception({ id: "later", branch: "agent/later", expires_at: "2026-12-15T11:00:00Z" }),
    ]);
    mount();
    await vi.waitFor(() => expect(screen.getByRole("list", { name: "One-time exceptions" })).toBeTruthy());
    expect(screen.getByRole("list", { name: "One-time exceptions" }).textContent).toContain("agent/soon");
    await act(async () => { await vi.advanceTimersByTimeAsync(5 * 60 * 1000 + 100); });
    const rows = screen.getByRole("list", { name: "One-time exceptions" }).textContent;
    expect(rows).not.toContain("agent/soon");
    expect(rows).toContain("agent/later");
    await act(async () => { await vi.advanceTimersByTimeAsync(55 * 60 * 1000); });
    expect(screen.getByText("No active one-time exceptions.")).toBeTruthy();
  });
});
