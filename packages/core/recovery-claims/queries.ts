import { queryOptions, useMutation, useQueryClient } from "@tanstack/react-query";
import { api } from "../api";

export const recoveryClaimKeys = {
  all: (wsId: string) => ["recovery-claims", wsId] as const,
};

/** Open recovery claims of the workspace; the same rows as `multica recovery-claim list`. */
export function recoveryClaimsOptions(wsId: string, enabled = true) {
  return queryOptions({
    queryKey: recoveryClaimKeys.all(wsId),
    queryFn: () => api.listRecoveryClaims(wsId),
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
