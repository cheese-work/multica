import { infiniteQueryOptions, useMutation, useQueryClient } from "@tanstack/react-query";
import { api } from "../api";

export const recoveryClaimKeys = {
  all: (wsId: string) => ["recovery-claims", wsId] as const,
};

/**
 * Open recovery claims of the workspace, one page at a time (oldest first); the
 * same rows as `multica recovery-claim list`. A page ends with the cursor of the
 * next, so no occupant is hidden behind older ones.
 */
export function recoveryClaimsOptions(wsId: string, enabled = true) {
  return infiniteQueryOptions({
    queryKey: recoveryClaimKeys.all(wsId),
    queryFn: ({ pageParam }) => api.listRecoveryClaims(wsId, pageParam),
    initialPageParam: null as string | null,
    getNextPageParam: (last) => last.next_cursor,
    enabled: enabled && !!wsId,
    // A 403 for a non-admin will not change on retry.
    retry: false,
    refetchInterval: 30_000,
  });
}

/** Owner/admin only on the server; the write is audited there. `claimId` narrows it to one claim. */
export function useReconcileRecoveryClaims(wsId: string) {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (claimId?: string) => api.reconcileRecoveryClaims(wsId, claimId),
    onSettled: () => qc.invalidateQueries({ queryKey: recoveryClaimKeys.all(wsId) }),
  });
}
