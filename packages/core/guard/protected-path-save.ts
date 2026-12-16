import { api, ApiError } from "../api";
import { signPasskeyChallenge } from "../auth/webauthn";
import type { PasskeyAssertionEnvelope } from "../api/passkey-schema";
import type { ProtectedPathPolicy } from "../types/guard";

/** The policy a write is based on: the digest the page read, and the change to make. */
export type ProtectedPathWrite = { name: string; base_sha256: string } & ({ patterns: string[]; delete?: false } | { delete: true });

/** The policy changed since the page read it: the version now stored. */
export class ProtectedPathPolicyConflict extends Error {
  constructor(readonly current: Pick<ProtectedPathPolicy, "patterns" | "source" | "sha256">) {
    super("protected-path policy changed");
    this.name = "ProtectedPathPolicyConflict";
  }
}

/** The person closed or timed out the passkey prompt: nothing was sent. */
export class ProtectedPathWriteCancelled extends Error {
  constructor() {
    super("passkey cancelled");
    this.name = "ProtectedPathWriteCancelled";
  }
}

function conflictFrom(error: unknown): ProtectedPathPolicyConflict | null {
  if (!(error instanceof ApiError) || error.status !== 409) return null;
  const body = error.body as { code?: unknown; current_sha256?: unknown; patterns?: unknown; source?: unknown } | undefined;
  if (body?.code !== "stale_base" || typeof body.current_sha256 !== "string") return null;
  const patterns = Array.isArray(body.patterns) ? body.patterns.filter((p): p is string => typeof p === "string") : [];
  return new ProtectedPathPolicyConflict({ patterns, source: body.source === "initial" ? "initial" : "workspace", sha256: body.current_sha256 });
}

/**
 * Challenge over the exact change, sign with the owner's passkey, write. The
 * challenge binds the base digest, so the server refuses a stale base before the
 * signature is spent. Throws `ProtectedPathPolicyConflict` on 409 and
 * `ProtectedPathWriteCancelled` when the prompt is dismissed.
 */
export async function writeProtectedPathPolicy(wsId: string, change: ProtectedPathWrite): Promise<void> {
  const { name, base_sha256 } = change;
  try {
    const challenge = await api.challengeProtectedPathPolicy(
      wsId, name, change.delete ? { delete: true, base_sha256 } : { patterns: change.patterns, base_sha256 },
    );
    let assertion: PasskeyAssertionEnvelope;
    try {
      assertion = await signPasskeyChallenge(challenge);
    } catch {
      throw new ProtectedPathWriteCancelled();
    }
    if (change.delete) await api.deleteProtectedPathPolicy(wsId, name, { base_sha256, assertion });
    else await api.setProtectedPathPolicy(wsId, name, { patterns: change.patterns, base_sha256, assertion });
  } catch (error) {
    throw conflictFrom(error) ?? error;
  }
}
