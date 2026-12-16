// @vitest-environment node

import { beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError, api } from "../api";
import { signPasskeyChallenge } from "../auth/webauthn";
import { ProtectedPathPolicyConflict, ProtectedPathWriteCancelled, writeProtectedPathPolicy } from "./protected-path-save";

vi.mock("../api", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../api")>()),
  api: { challengeProtectedPathPolicy: vi.fn(), setProtectedPathPolicy: vi.fn(), deleteProtectedPathPolicy: vi.fn() },
}));
vi.mock("../auth/webauthn", () => ({ signPasskeyChallenge: vi.fn() }));

const challenge = { challenge_id: "c1", options: { publicKey: {} }, expires_at: "2099-01-01T00:00:00Z" };
const assertion = { challenge_id: "c1", credential: { id: "cred" } };
const BASE = "a".repeat(64);

beforeEach(() => {
  vi.clearAllMocks();
  vi.mocked(api.challengeProtectedPathPolicy).mockResolvedValue(challenge);
  vi.mocked(signPasskeyChallenge).mockResolvedValue(assertion);
  vi.mocked(api.setProtectedPathPolicy).mockResolvedValue(undefined);
  vi.mocked(api.deleteProtectedPathPolicy).mockResolvedValue(undefined);
});

describe("writeProtectedPathPolicy", () => {
  it("challenges the exact replace, signs it, then writes with the assertion", async () => {
    await writeProtectedPathPolicy("ws", { name: "default", patterns: ["a/**"], base_sha256: BASE });
    expect(api.challengeProtectedPathPolicy).toHaveBeenCalledWith("ws", "default", { patterns: ["a/**"], base_sha256: BASE });
    expect(signPasskeyChallenge).toHaveBeenCalledWith(challenge);
    expect(api.setProtectedPathPolicy).toHaveBeenCalledWith("ws", "default", { patterns: ["a/**"], base_sha256: BASE, assertion });
  });

  it("challenges and writes a delete with no patterns", async () => {
    await writeProtectedPathPolicy("ws", { name: "default", delete: true, base_sha256: BASE });
    expect(api.challengeProtectedPathPolicy).toHaveBeenCalledWith("ws", "default", { delete: true, base_sha256: BASE });
    expect(api.deleteProtectedPathPolicy).toHaveBeenCalledWith("ws", "default", { base_sha256: BASE, assertion });
    expect(api.setProtectedPathPolicy).not.toHaveBeenCalled();
  });

  it("sends nothing when the person dismisses the passkey prompt", async () => {
    vi.mocked(signPasskeyChallenge).mockRejectedValue(new Error("NotAllowedError"));
    await expect(writeProtectedPathPolicy("ws", { name: "default", patterns: ["a/**"], base_sha256: BASE })).rejects.toBeInstanceOf(ProtectedPathWriteCancelled);
    expect(api.setProtectedPathPolicy).not.toHaveBeenCalled();
  });

  it("turns a stale base into a conflict that carries the current version, without asking for a signature", async () => {
    const body = { code: "stale_base", current_sha256: "b".repeat(64), patterns: ["x/**"], source: "workspace" };
    vi.mocked(api.challengeProtectedPathPolicy).mockRejectedValue(new ApiError("stale", 409, "Conflict", body));
    const error = await writeProtectedPathPolicy("ws", { name: "default", patterns: ["a/**"], base_sha256: BASE }).catch((e: unknown) => e);
    expect(error).toBeInstanceOf(ProtectedPathPolicyConflict);
    expect((error as ProtectedPathPolicyConflict).current).toEqual({ patterns: ["x/**"], source: "workspace", sha256: "b".repeat(64) });
    expect(signPasskeyChallenge).not.toHaveBeenCalled();
  });

  it("also reads a conflict that the write itself answers", async () => {
    vi.mocked(api.setProtectedPathPolicy).mockRejectedValue(new ApiError("stale", 409, "Conflict", { code: "stale_base", current_sha256: "c".repeat(64), patterns: null, source: "initial" }));
    const error = await writeProtectedPathPolicy("ws", { name: "default", patterns: ["a/**"], base_sha256: BASE }).catch((e: unknown) => e);
    expect((error as ProtectedPathPolicyConflict).current).toEqual({ patterns: [], source: "initial", sha256: "c".repeat(64) });
  });

  it("passes any other failure through", async () => {
    const boom = new ApiError("forbidden", 403, "Forbidden", { error: "only an owner" });
    vi.mocked(api.challengeProtectedPathPolicy).mockRejectedValue(boom);
    await expect(writeProtectedPathPolicy("ws", { name: "default", patterns: ["a/**"], base_sha256: BASE })).rejects.toBe(boom);
  });
});
