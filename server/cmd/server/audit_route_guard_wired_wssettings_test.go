package main

// CHE-5655 (E4 of CHE-4807): the last workspace-settings routes. The wired
// routes write the audit row in the mutation's transaction; the exempt routes
// change no audited state, or record it in their own audit table.
func init() {
	for route, kind := range map[string]string{
		"PUT /api/workspaces/{id}/protected-path-policies/{name}":    "workspace.protected_path_policy.update",
		"DELETE /api/workspaces/{id}/protected-path-policies/{name}": "workspace.protected_path_policy.delete",
		"DELETE /api/workspaces/{id}/share-links/{linkId}":           "share_link.revoke",
		"POST /api/workspaces/":                                      "workspace.create",
		"PUT /api/workspaces/{id}/qoder":                             "qoder.save",
		"POST /api/workspaces/{id}/qoder/resume":                     "qoder.resume",
		"PUT /api/github/stack-autolink":                             "workspace.update",
		"PUT /api/projects/{id}/workflow-split":                      "project.workflow_split.update",
		"DELETE /api/projects/{id}/workflow-split":                   "project.workflow_split.clear",
		"PUT /api/workspaces/{id}/guard-policy":                      "workspace.guard_policy.update",
	} {
		auditedRoutes[route] = kind
		delete(auditPendingL5b, route)
	}

	for route, reason := range map[string]string{
		"POST /api/workspaces/{id}/guard-policy/challenge":                             "issues a one-time passkey challenge and changes no workspace state; the signed policy change is audited as workspace.guard_policy.update",
		"POST /api/workspaces/{id}/protected-path-policies/{name}/challenge":           "issues a one-time passkey challenge for a proposed write and changes no policy; the signed write is audited as workspace.protected_path_policy.update or .delete",
		"POST /api/workspaces/{id}/protected-path-policies/{name}/changes":             "opens a pending change in protected_path_policy_change and writes no policy; the signed write that applies it is audited as workspace.protected_path_policy.update or .delete",
		"POST /api/workspaces/{id}/protected-path-policy-changes/{changeId}/cancel":    "ends a pending change in protected_path_policy_change and writes no policy",
		"POST /api/workspaces/{id}/protected-path-policy-changes/{changeId}/reject":    "ends a pending change in protected_path_policy_change and writes no policy",
		"POST /api/workspaces/{id}/protected-path-policy-changes/{changeId}/challenge": "issues a one-time passkey challenge for a pending change and writes no policy",
		"POST /api/workspaces/{id}/protected-path-policy-changes/{changeId}/approve":   "applies a pending change through the signed write, which audits it as workspace.protected_path_policy.update or .delete in the same transaction",
		"POST /api/workspaces/{id}/qoder/check":                                        "calls the Qoder API with a PAT to test it and stores nothing; the PAT is saved, and audited, by qoder.save",
		"POST /api/workspaces/{id}/qoder/environments":                                 "lists Qoder environments with a PAT and stores nothing; the chosen environment is saved, and audited, by qoder.save",
		"PUT /api/github/dispatch-halt":                                                "records the halt and its actor in github_dispatch_halt_audit in the same transaction",
		"POST /api/github/intake/revisions/{id}/approve":                               "records the approver and snapshot hash in github_snapshot_approval in the same transaction",
	} {
		auditExemptRoutes[route] = reason
		delete(auditPendingL5b, route)
	}
}
