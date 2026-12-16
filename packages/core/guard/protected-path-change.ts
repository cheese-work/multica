import { queryOptions } from "@tanstack/react-query";
import { api, ApiError } from "../api";
import { signPasskeyChallenge } from "../auth/webauthn";
import type { ProtectedPathPolicyChange } from "../api/passkey-schema";

export const protectedPathChangeKeys = {
  pending: (wsId: string) => ["guard", wsId, "protected-path-changes"] as const,
};

/** Changes the command line opened that wait for the owner's passkey. */
export function pendingProtectedPathChangesOptions(wsId: string) {
  return queryOptions({
    queryKey: protectedPathChangeKeys.pending(wsId),
    queryFn: () => api.listProtectedPathPolicyChanges(wsId),
    enabled: !!wsId,
    staleTime: 0,
  });
}

/** The person closed or timed out the passkey prompt: nothing was sent. */
export class ProtectedPathPasskeyCancelled extends Error {
  constructor() {
    super("passkey cancelled");
    this.name = "ProtectedPathPasskeyCancelled";
  }
}

/** The change is no longer signable: it ended (`status`) or the policy moved on (`stale`). */
export class ProtectedPathChangeClosed extends Error {
  constructor(readonly status: string) {
    super(`protected-path change ${status}`);
    this.name = "ProtectedPathChangeClosed";
  }
}

function closedFrom(error: unknown): ProtectedPathChangeClosed | null {
  if (!(error instanceof ApiError) || error.status !== 409) return null;
  const body = error.body as { status?: unknown; code?: unknown } | undefined;
  if (typeof body?.status === "string") return new ProtectedPathChangeClosed(body.status);
  return body?.code === "stale_base" ? new ProtectedPathChangeClosed("stale") : null;
}

/**
 * Challenge over the exact stored change, sign with the passkey, apply. Throws
 * `ProtectedPathPasskeyCancelled` when the prompt is dismissed and
 * `ProtectedPathChangeClosed` when the change ended or went stale first.
 */
export async function approveProtectedPathChange(wsId: string, changeId: string): Promise<ProtectedPathPolicyChange> {
  try {
    const challenge = await api.challengeProtectedPathPolicyChange(wsId, changeId);
    let assertion;
    try {
      assertion = await signPasskeyChallenge(challenge);
    } catch {
      throw new ProtectedPathPasskeyCancelled();
    }
    return await api.approveProtectedPathPolicyChange(wsId, changeId, assertion);
  } catch (error) {
    throw closedFrom(error) ?? error;
  }
}

/** Says no to a pending change; ended changes are reported as closed. */
export async function rejectProtectedPathChange(wsId: string, changeId: string): Promise<ProtectedPathPolicyChange> {
  try {
    return await api.rejectProtectedPathPolicyChange(wsId, changeId);
  } catch (error) {
    throw closedFrom(error) ?? error;
  }
}
