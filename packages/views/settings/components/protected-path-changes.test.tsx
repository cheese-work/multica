import { beforeEach, expect, it, vi } from "vitest";
import { fireEvent, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { api, ApiError } from "@multica/core/api";
import { signPasskeyChallenge } from "@multica/core/auth/webauthn";
import { renderWithI18n } from "../../test/i18n";
import { ProtectedPathChanges } from "./protected-path-changes";

vi.mock("@multica/core/api", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@multica/core/api")>()),
  api: {
    listProtectedPathPolicyChanges: vi.fn(),
    challengeProtectedPathPolicyChange: vi.fn(),
    approveProtectedPathPolicyChange: vi.fn(),
    rejectProtectedPathPolicyChange: vi.fn(),
  },
}));
vi.mock("@multica/core/auth/webauthn", () => ({ signPasskeyChallenge: vi.fn() }));
vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "ws" }));

const list = vi.mocked(api.listProtectedPathPolicyChanges);
const challenge = vi.mocked(api.challengeProtectedPathPolicyChange);
const approve = vi.mocked(api.approveProtectedPathPolicyChange);
const reject = vi.mocked(api.rejectProtectedPathPolicyChange);
const sign = vi.mocked(signPasskeyChallenge);

const REPLACE = { id: "c1", name: "default", status: "pending", delete: false, patterns: [".github/**", "skills/**"] };
const REMOVE = { id: "c2", name: "default", status: "pending", delete: true, patterns: null };

function mount() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return renderWithI18n(
    <QueryClientProvider client={client}>
      <ProtectedPathChanges />
    </QueryClientProvider>,
  );
}

beforeEach(() => {
  list.mockReset().mockResolvedValue([REPLACE]);
  challenge.mockReset().mockResolvedValue({ challenge_id: "ch1", options: { publicKey: {} }, expires_at: "2026-12-16T00:00:00Z" });
  sign.mockReset().mockResolvedValue({ challenge_id: "ch1", credential: { id: "cred" } });
  approve.mockReset().mockResolvedValue({ ...REPLACE, status: "applied" });
  reject.mockReset().mockResolvedValue({ ...REPLACE, status: "rejected" });
});

it("shows nothing when no change waits", async () => {
  list.mockResolvedValue([]);
  const { container } = mount();
  await waitFor(() => expect(list).toHaveBeenCalled());
  expect(container).toBeEmptyDOMElement();
});

it("shows the exact patterns the command line asked for", async () => {
  mount();
  expect(await screen.findByText(/Replace protected-path policy "default" with:/)).toBeVisible();
  expect(screen.getByText(".github/**")).toBeVisible();
  expect(screen.getByText("skills/**")).toBeVisible();
});

it("says a delete resets to the built-in policy", async () => {
  list.mockResolvedValue([REMOVE]);
  mount();
  expect(await screen.findByText(/to the built-in policy/)).toBeVisible();
});

it("signs the change with a passkey and applies it", async () => {
  mount();
  fireEvent.click(await screen.findByRole("button", { name: "Sign with passkey" }));
  expect(await screen.findByText("Signed. The policy change is live.")).toBeVisible();
  expect(challenge).toHaveBeenCalledWith("ws", "c1");
  expect(approve).toHaveBeenCalledWith("ws", "c1", { challenge_id: "ch1", credential: { id: "cred" } });
  expect(screen.queryByRole("button", { name: "Sign with passkey" })).toBeNull();
});

it("leaves the change pending when the passkey prompt is dismissed", async () => {
  sign.mockRejectedValue(new Error("NotAllowedError"));
  mount();
  fireEvent.click(await screen.findByRole("button", { name: "Sign with passkey" }));
  expect(await screen.findByText("Passkey cancelled or timed out. Nothing was changed.")).toBeVisible();
  expect(approve).not.toHaveBeenCalled();
  expect(screen.getByRole("button", { name: "Sign with passkey" })).toBeEnabled();
});

it("reports a stale change without applying it", async () => {
  approve.mockRejectedValue(new ApiError("stale", 409, "Conflict", { code: "stale_base", current_sha256: "x" }));
  mount();
  fireEvent.click(await screen.findByRole("button", { name: "Sign with passkey" }));
  expect(await screen.findByText(/The policy changed after this request was opened/)).toBeVisible();
});

it("reports a change that ended before it was signed", async () => {
  challenge.mockRejectedValue(new ApiError("closed", 409, "Conflict", { code: "change_cancelled", status: "cancelled" }));
  mount();
  fireEvent.click(await screen.findByRole("button", { name: "Sign with passkey" }));
  expect(await screen.findByText(/no longer pending \(cancelled\)/)).toBeVisible();
  expect(sign).not.toHaveBeenCalled();
});

it("rejects a change without a passkey", async () => {
  mount();
  fireEvent.click(await screen.findByRole("button", { name: "Reject" }));
  expect(await screen.findByText("Rejected. The policy was not changed.")).toBeVisible();
  expect(reject).toHaveBeenCalledWith("ws", "c1");
  expect(challenge).not.toHaveBeenCalled();
});
