import { useMutation, useQueryClient } from "@tanstack/react-query";
import { api } from "../api";
import { guardKeys } from "./queries";

/** Replace one protected-path policy; the list is refetched once the server answers. */
export function useSetProtectedPathPolicy(wsId: string) {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (input: { name: string; patterns: string[] }) => api.setProtectedPathPolicy(wsId, input.name, input.patterns),
    onSettled: () => qc.invalidateQueries({ queryKey: guardKeys.protectedPaths(wsId) }),
  });
}

/** Delete a stored policy so the built-in one applies again. */
export function useResetProtectedPathPolicy(wsId: string) {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (name: string) => api.deleteProtectedPathPolicy(wsId, name),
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
