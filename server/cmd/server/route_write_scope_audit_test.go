package main

import (
	"net/http"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/multica-ai/multica/server/internal/analytics"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/realtime"
)

// A5b (CHE-2216 plan 3.2; T16 Multica part): every non-read route of the real
// router is audited against the task-token write scope. A new route family, or
// a route added to an audited family, fails here until someone decides whether
// it changes an issue. Behavior of the issue-touching routes is tested in
// internal/handler (TestTaskTokenWriteScope*).

type writeFamily struct {
	writes int
	why    string
}

// scopedWriteRoutes are every write of the families that can change an issue
// without naming it in an /api/issues path; the middleware resolves each one to
// its issue (task_token_write_scope_indirect.go). The four human-only,
// per-user or task-derived ones (comment sub-issues, feed ack,
// retry-source-context, decision ask, jev-answer) resolve to no issue and are pinned so a
// change is reviewed; decision ask names its issue only through the running
// task, never a body field, and jev-answer gates strictly on the registered Jev agent in live mode. POST /api/decisions/ci names its issue in the body
// but needs a decisions:ci_request PAT (requireScopedPATOwner), which a run
// token never is, so it resolves to no issue here.
var scopedWriteRoutes = []string{
	"DELETE /api/attachments/{id}",
	"DELETE /api/comments/{commentId}/",
	"DELETE /api/comments/{commentId}/keep-replies",
	"DELETE /api/comments/{commentId}/pin",
	"DELETE /api/comments/{commentId}/reactions",
	"DELETE /api/comments/{commentId}/resolve",
	"DELETE /api/plugin-bridge/v1/storage/{scope}/{key}",
	"DELETE /api/tasks/{taskId}/messages",
	"PATCH /api/plugin-bridge/v1/issues/{issue_ref}",
	"POST /api/comments/{commentId}/pin",
	"POST /api/comments/{commentId}/reactions",
	"POST /api/comments/{commentId}/resolve",
	"POST /api/comments/{commentId}/sub-issues",
	"POST /api/decisions/feed/{id}/ack",
	"POST /api/tasks/{taskId}/reassign",
	"POST /api/tasks/{taskId}/retry-source-context",
	"POST /api/decisions/",
	"POST /api/decisions/ask",
	"POST /api/decisions/ci",
	"POST /api/decisions/open/archive-stale",
	"POST /api/decisions/{id}/jev-answer",
	"POST /api/decisions/{id}/supersede",
	"POST /api/decisions/{id}/withdraw",
	"POST /api/plugin-bridge/v1/hooks/{key}",
	"POST /api/plugin-bridge/v1/issues/{issue_ref}/comments",
	"POST /api/tasks/{taskId}/cancel",
	"POST /api/tasks/{taskId}/rerun",
	"POST /api/upload-file",
	"PUT /api/comments/{commentId}/",
	"PUT /api/plugin-bridge/v1/storage/{scope}/{key}",
}

// deniedRunTokenRoutes change issues or tasks of other runs without naming
// them (agent cancel/archive cascade to tasks, a project workflow remaps issue
// statuses, pausing a project cancels its tasks, deleting a project, label,
// squad, runtime, chat session, workspace or member detaches, reassigns or
// cancels, clearing a chat's queue cancels its tasks, prioritizing one reorders them and steering one cancels it; approving a GitHub revision projects comments onto linked issues). A run token answers 403 on each
// (DenyTaskTokenWrites); TestTaskTokenDeniedOnCrossIssueRoutes drives them.
var deniedRunTokenRoutes = []string{
	"DELETE /api/chat/sessions/{sessionId}/",
	"DELETE /api/chat/sessions/{sessionId}/queued-tasks",
	"DELETE /api/projects/{id}/",
	"POST /api/chat/sessions/{sessionId}/queued-tasks/{taskId}/prioritize",
	"POST /api/github/intake/revisions/{id}/approve",
	"DELETE /api/labels/{id}/",
	"DELETE /api/runtimes/{runtimeId}/",
	"DELETE /api/squads/{id}/",
	"DELETE /api/workspaces/{id}/",
	"DELETE /api/workspaces/{id}/members/{memberId}/",
	"PATCH /api/chat/sessions/{sessionId}/archive",
	"POST /api/agents/{id}/archive",
	"POST /api/agents/{id}/cancel-tasks",
	"POST /api/projects/{id}/workflow", // card-only: TaskTokenCardOnly
	"POST /api/projects/workflow",      // card-only: TaskTokenCardOnly
	"PUT /api/projects/{id}/",
	"POST /api/runtimes/{runtimeId}/archive-agents-and-delete",
	"POST /api/runtimes/{runtimeId}/revoke-workspace-access",
	"POST /api/runtimes/{runtimeId}/unbind-agents-and-delete",
	"POST /api/workspaces/{id}/leave",
}

const (
	byHuman     = "human-only route (RequireHumanActor) or an account/billing/auth surface a run token never holds"
	byDaemon    = "daemon-token routes (DaemonAuth), never a run token"
	byPublic    = "public route with its own credential (signature, token, login)"
	byWorkspace = "workspace or agent configuration; the writes left here change no issue or task of another run"
	byOwnRow    = "bound to its own row (chat session, inbox item, pin, view, wakeup), not to an issue"
	byMCP       = "public MCP gateway: MCPAuthWithPublicURL admits only moa_ OAuth and mul_ PAT bearers, never a run token (TestMCPAuth_EnforcesPATOnlyAndStampsMCPActorSource)"
)

// otherWriteFamilies need no issue check. writes pins the route count so a new
// route in the family is reviewed.
var otherWriteFamilies = map[string]writeFamily{
	"api/agent-builder":            {3, byWorkspace},
	"api/agent-decisions":          {3, byHuman + "; POST /brief reads metrics with a large jev_ask list in the body instead of an oversized URL"},
	"api/agents":                   {25, byWorkspace},
	"api/auth":                     {2, byPublic},
	"api/autopilots":               {12, byWorkspace},
	"api/chat":                     {31, byOwnRow},
	"api/docs":                     {11, byOwnRow + "; document edits and comments are scoped to their document ACL, not an issue"},
	"api/doc-folders":              {4, byOwnRow + "; folder operations are scoped to document-folder access, not an issue"},
	"api/app-requests":             {2, byHuman},
	"api/cli-login-code":           {1, byHuman},
	"api/cli-token":                {1, byHuman},
	"api/client-usage":             {1, byHuman},
	"api/cloud-billing":            {2, byHuman},
	"api/cloud-subscriptions":      {9, byHuman},
	"api/contact-sales":            {1, byPublic},
	"api/daemon":                   {58, byDaemon + "; POST /tasks/{taskId}/github-budget/reservations[/{reservationId}/...] reserve, recheck, complete and release the shared GitHub API budget for a task it holds (requireDaemonTaskAccessWithWorkspace) and only on the task workspace's installations, POST /tasks/{id}/ci-rerun-receipts stores a CI rerun receipt for a running task it holds (requireDaemonTaskAccessWithWorkspace), POST /tasks/{taskId}/protected-path-exceptions/workflows-push records a push the server authorizes for a running task it holds (requireDaemonTaskAccessWithWorkspace and the daemon-token path), POST /tasks/{taskId}/protected-path-exceptions/{grantId}/pins records the approved content of one exception for a running task it holds (requireDaemonTaskAccessWithWorkspace and the daemon-token path), POST /tasks/{taskId}/guard-decisions uploads the daemon's own guard decisions, POST /tasks/{taskId}/github-rate-limit schedules a resume for a task it holds (requireDaemonTaskAccessWithWorkspace) POST /workspaces/{workspaceId}/github/repo-token mints a repository token for the daemon's own checkout and POST /workspaces/{workspaceId}/gc-check only reads which chat sessions, autopilot runs and tasks of a workspace still exist"},
	"api/decision-actions":         {7, byHuman + "; the two run-token routes, POST /proposals (a running task on its issue_id, ProposeDecisionAction) and POST /proposals/batch (a running chat task, ProposeDecisionActionBatch)"},
	"api/decision-answers":         {1, byHuman},
	"api/decision-requests":        {7, byHuman + "; POST /{id}/undo is RequireHumanActor and reverts a person's own answer inside the undo grace"},
	"api/dingtalk":                 {1, byPublic},
	"api/feedback":                 {1, byOwnRow},
	"api/github":                   {6, byWorkspace},
	"api/inbox":                    {14, byOwnRow},
	"api/integrations":             {2, byWorkspace},
	"api/invitations":              {2, byOwnRow},
	"api/issue-statuses":           {4, byWorkspace},
	"api/issue-view-preferences":   {1, byOwnRow},
	"api/issue-views":              {3, byOwnRow},
	"api/issue-workflows":          {9, byWorkspace},
	"api/labels":                   {2, byWorkspace},
	"api/lark":                     {1, byPublic},
	"api/me":                       {12, byOwnRow + "; DELETE /github unlinks the caller's own GitHub identity and is RequireHumanActor"},
	"api/mcp":                      {7, byMCP},
	"api/w":                        {7, byMCP},
	"api/oauth":                    {2, byHuman + "; MCP OAuth consent and grant revoke are RequireHumanActor"},
	"mcp":                          {7, byMCP},
	"oauth/register":               {1, byPublic + "; MCP OAuth dynamic client registration, rate limited"},
	"oauth/revoke":                 {1, byPublic + "; MCP OAuth token revocation (RFC 7009) with the token itself"},
	"oauth/token":                  {1, byPublic + "; MCP OAuth token endpoint (authorization code or refresh token)"},
	"w/{slug}":                     {7, byMCP},
	"api/notification-channels":    {1, byOwnRow},
	"api/notification-preferences": {3, byOwnRow},
	"api/passkeys":                 {6, byHuman},
	"api/pins":                     {3, byOwnRow},
	"api/projects":                 {19, byWorkspace},
	"api/properties":               {2, byWorkspace},
	"api/provenance":               {1, byHuman},
	"api/push":                     {2, byHuman},
	"api/quick-actions":            {3, byWorkspace},
	"api/project-folders":          {5, byOwnRow + "; folder operations are scoped to project-folder access, not an issue"},
	"api/runtimes":                 {13, byWorkspace},
	"api/search-index":             {1, byHuman},
	"api/share-links":              {1, byOwnRow},
	"api/skills":                   {10, byWorkspace},
	"api/site":                     {1, byPublic},
	"api/apps":                     {16, byWorkspace},
	"api/slack":                    {1, byPublic},
	"api/squads":                   {5, byWorkspace},
	"api/system1":                  {2, "System 1 labels: the labeller agent's running task labels an observation and the owner assigns the labeller; neither names an issue or task of another run"},
	"api/system-wakeups":           {1, byWorkspace},
	"api/telegram":                 {1, byPublic},
	"api/tokens":                   {3, byHuman},
	"api/wakeup-definitions":       {4, byWorkspace},
	"api/webhooks":                 {5, byPublic},
	"api/wecom":                    {1, byPublic},
	"api/workspaces":               {93, byWorkspace + "; the browser gateway credential issue and revoke routes and the GitHub repository ID sync are RequireHumanActor, the browser login lease routes (mint, renew, release), the guard-policy, protected-path-policy and decision-gate passkey edits, provider-breaker reset, recovery-claim reconcile and workspace preset create, update and delete are RequireHumanActor, and the scheduling pause or resume and browser-lease revoke-all routes refuse agent and machine credentials in the handler"},
	"auth/cli-login":               {1, byPublic + "; exchanges a one-time CLI login code for a token, rate limited"},
	"auth/google":                  {1, byPublic},
	"auth/logout":                  {1, byPublic},
	"auth/send-code":               {1, byPublic},
	"auth/verify-code":             {1, byPublic},
	"v1/issues":                    {2, "Public Plugin API: accepts only mpi_/mpc_ plugin tokens (PluginBearerOnly)"},
	"v1/storage":                   {2, "Public Plugin API: accepts only mpi_/mpc_ plugin tokens (PluginBearerOnly)"},
}

func TestRouterWriteRoutesAuditedAgainstTaskWriteScope(t *testing.T) {
	// The MCP/OAuth surface is default-off; this audit must still see it.
	t.Setenv("MULTICA_MCP_ENABLED", "true")
	router := NewRouter(testPool, realtime.NewHub(), events.New(), analytics.NoopClient{}, nil)
	families := map[string][]string{}
	var scoped, denied []string
	_ = chi.Walk(router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions {
			return nil
		}
		entry := method + " " + route
		segs := strings.Split(strings.Trim(route, "/"), "/")
		family := strings.Join(segs[:min(2, len(segs))], "/")
		switch {
		case slices.Contains(deniedRunTokenRoutes, entry):
			denied = append(denied, entry)
		case family == "api/issues": // path-resolved by TaskTokenWriteScope itself
		case isScopedFamily(family):
			scoped = append(scoped, entry)
		default:
			families[family] = append(families[family], entry)
		}
		return nil
	})

	if want := sorted(deniedRunTokenRoutes); !slices.Equal(sorted(denied), want) {
		t.Errorf("denied run-token routes changed; they must exist in the router and stay behind DenyTaskTokenWrites\n got: %q\nwant: %q", sorted(denied), want)
	}
	sort.Strings(scoped)
	if want := sorted(scopedWriteRoutes); !slices.Equal(scoped, want) {
		t.Errorf("issue-touching write routes changed; audit them in task_token_write_scope_indirect.go and update scopedWriteRoutes\n got: %q\nwant: %q", scoped, want)
	}
	for family, routes := range families {
		known, ok := otherWriteFamilies[family]
		switch {
		case !ok:
			t.Errorf("unaudited write family %s: %q\nDoes it change an issue? If yes, resolve it in task_token_write_scope_indirect.go and add it to scopedWriteRoutes; if no, add it to otherWriteFamilies with the reason.", family, routes)
		case len(routes) != known.writes:
			t.Errorf("write family %s has %d routes, audited %d (%s): %q", family, len(routes), known.writes, known.why, routes)
		}
	}
	for family := range otherWriteFamilies {
		if _, ok := families[family]; !ok {
			t.Errorf("audited family %s has no write routes any more; remove it from otherWriteFamilies", family)
		}
	}
}

// isScopedFamily is true for the families whose every write route is issue-touching.
func isScopedFamily(family string) bool {
	switch family {
	case "api/comments", "api/attachments", "api/tasks", "api/decisions", "api/upload-file", "api/plugin-bridge":
		return true
	}
	return false
}

func sorted(in []string) []string {
	out := slices.Clone(in)
	sort.Strings(out)
	return out
}
