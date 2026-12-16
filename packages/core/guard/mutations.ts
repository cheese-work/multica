import { useMutation, useQueryClient } from "@tanstack/react-query";
import { api } from "../api";
import { guardKeys } from "./queries";
import { writeProtectedPathPolicy } from "./protected-path-save";

/**
 * Replace one protected-path policy with the owner's passkey. The list is refetched once the
 * server answers, also after a 409, so the page shows the version that won.
 */
export function useSetProtectedPathPolicy(wsId: string) {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (input: { name: string; patterns: string[]; base_sha256: string }) => writeProtectedPathPolicy(wsId, input),
    onSettled: () => qc.invalidateQueries({ queryKey: guardKeys.protectedPaths(wsId) }),
  });
}

/** Delete a stored policy with the owner's passkey so the built-in one applies again. */
export function useResetProtectedPathPolicy(wsId: string) {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (input: { name: string; base_sha256: string }) => writeProtectedPathPolicy(wsId, { ...input, delete: true }),
    onSettled: () => qc.invalidateQueries({ queryKey: guardKeys.protectedPaths(wsId) }),
  });
}

/** Revoke one exception; the list is refetched once the server answers. */
export function useRevokeProtectedPathException(wsId: string) {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (input: { issueId: string; grantId: string }) => api.revokeProtectedPathException(input.issueId, input.grantId),
    onSettled: () => qc.invalidateQueries({ queryKey: guardKeys.protectedPathExceptions(wsId) }),
  });
}
