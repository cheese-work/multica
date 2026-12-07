package main

// Chat-integration routes (CHE-5650). The installs and uninstalls write their
// audit row in the transaction that applies them. The two begin routes only
// open an in-memory device-flow session and write nothing to the database.
func init() {
	for route, kind := range map[string]string{
		"POST /api/workspaces/{id}/slack/install/byo":                                                 "slack.install",
		"DELETE /api/workspaces/{id}/slack/installations/{installationId}":                            "slack.uninstall",
		"DELETE /api/workspaces/{id}/lark/installations/{installationId}":                             "lark.uninstall",
		"POST /api/workspaces/{id}/telegram/install":                                                  "telegram.install",
		"DELETE /api/workspaces/{id}/telegram/installations/{installationId}":                         "telegram.uninstall",
		"POST /api/workspaces/{id}/wecom/install/byo":                                                 "wecom.install",
		"DELETE /api/workspaces/{id}/wecom/installations/{installationId}":                            "wecom.uninstall",
		"POST /api/workspaces/{id}/dingtalk/install/byo":                                              "dingtalk.install",
		"DELETE /api/workspaces/{id}/dingtalk/installations/{installationId}":                         "dingtalk.uninstall",
		"DELETE /api/workspaces/{id}/dingtalk/installations/{installationId}/groups/{conversationId}": "dingtalk.group.forget",
		"POST /api/workspaces/{id}/weixin/logins/{loginId}/poll":                                      "weixin.install",
		"DELETE /api/workspaces/{id}/weixin/installations/{installationId}":                           "weixin.uninstall",
	} {
		auditedRoutes[route] = kind
		delete(auditPendingL5b, route)
	}

	const larkBegin = "POST /api/workspaces/{id}/lark/install/begin"
	auditExemptRoutes[larkBegin] = "begin only opens an in-memory device-flow session and writes no row; the installation is written when the scan completes, and that transaction writes lark.install (lark.RegistrationServiceConfig.AuditInstall)"
	delete(auditPendingL5b, larkBegin)
	const weixinBegin = "POST /api/workspaces/{id}/weixin/logins"
	auditExemptRoutes[weixinBegin] = "begin only opens a transient QR login session; it writes no installation row or workspace setting"
	delete(auditPendingL5b, weixinBegin)
	const weixinCancel = "DELETE /api/workspaces/{id}/weixin/logins/{loginId}"
	auditExemptRoutes[weixinCancel] = "cancel only removes a transient QR login session; it writes no installation row or workspace setting"
	delete(auditPendingL5b, weixinCancel)

	// Not part of CHE-5650's 11 routes; classified here because the guard was red on main.
	const wecomBegin = "POST /api/workspaces/{id}/wecom/install/begin"
	auditExemptRoutes[wecomBegin] = "begin only opens an in-memory scan session and writes no row. Gap: the scan-completion install path does not write an audit row yet (follow-up)"

	for _, weixinRoute := range []string{
		"POST /api/workspaces/{id}/weixin/logins",
		"POST /api/workspaces/{id}/weixin/logins/{loginId}/poll",
		"DELETE /api/workspaces/{id}/weixin/logins/{loginId}",
		"DELETE /api/workspaces/{id}/weixin/installations/{installationId}",
	} {
		auditExemptRoutes[weixinRoute] = "WeChat QR login session lifecycle and installation revocation from upstream v0.14.1; audit kinds not yet wired (follow-up)"
		delete(auditPendingL5b, weixinRoute)
	}
}
