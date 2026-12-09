//go:build linux

package daemon

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pelletier/go-toml/v2"

	"github.com/multica-ai/multica/server/internal/analytics"
	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/daemon/gatesuite"
	"github.com/multica-ai/multica/server/internal/daemon/sandbox"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/handler"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/realtime"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	"github.com/multica-ai/multica/server/pkg/agent"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

var e5ContractSeq atomic.Int64

const e5ContractClaude = `#!/bin/sh
case "$*" in *--version*) echo 9.9.9; exit 0;; esac
IFS= read -r _
read -r p1 < /proc/1/comm

ca="${TMPDIR:-/tmp}/e5-ca.pem"
printf '%s\n' "$CA_PEM" > "$ca"

gh_ver=failed
if gh --version >/dev/null 2>&1; then gh_ver=ok; fi

issue_ident=failed
issue_json=$(env -i \
  PATH="$PATH" \
  HTTP_PROXY="$HTTP_PROXY" HTTPS_PROXY="$HTTPS_PROXY" NO_PROXY="$NO_PROXY" \
  http_proxy="$http_proxy" https_proxy="$https_proxy" no_proxy="$no_proxy" \
  SSL_CERT_FILE="$ca" \
  MULTICA_TOKEN="$MULTICA_TOKEN" MULTICA_SERVER_URL="$MULTICA_SERVER_URL" \
  "$MULTICA_CLI_PATH" issue get "$ISSUE_ID" --output json 2>/dev/null)
if [ $? -eq 0 ]; then
  issue_ident=$(printf '%s' "$issue_json" | sed -n 's/.*"identifier"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n1)
  [ -n "$issue_ident" ] || issue_ident=missing
fi

printf '%s\n' '{"type":"system","session_id":"s1"}'

checkout_dir=$("$MULTICA_CLI_PATH" repo checkout "$REPO_URL" 2>/dev/null)
checkout_rc=$?
layout=missing
if [ "$checkout_rc" -eq 0 ] && [ -d "$checkout_dir/.git" ] && [ -f "$checkout_dir/.git/objects/info/alternates" ]; then
  layout=shared
fi

i=0
while [ ! -f .pin-ready ] && [ "$i" -lt 100 ]; do
  sleep 0.1
  i=$((i+1))
done

gh_api=$(gh api /repos/o/r/pulls/1 2>/dev/null | tr -d '\r\n')
[ -n "$gh_api" ] || gh_api=failed

printf '%s\n' "$checkout_dir" > .refusal-ready
j=0
while [ ! -f .proceed ] && [ "$j" -lt 100 ]; do
  sleep 0.1
  j=$((j+1))
done

printf '{"type":"result","subtype":"success","is_error":false,"session_id":"s1","result":"pid1=%s gh_ver=%s issue=%s checkout_rc=%d layout=%s gh_api=%s"}\n' \
  "$p1" "$gh_ver" "$issue_ident" "$checkout_rc" "$layout" "$gh_api"
`

func newLocalhostDomainTLS(t *testing.T) (tls.Certificate, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "localhost.localdomain"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:              []string{"localhost.localdomain", "localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1"), net.IPv6loopback},
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return cert, string(certPEM)
}

// TestE5SandboxContractEmptyCacheToRealBwrapBrokerAndServerHandler proves the
// integrated E5 path without mocked boundaries:
// empty bare-cache (+ failing private repo) -> real bwrap + egress proxy ->
// real guarded gh shim -> real broker socket -> real serverTokenSource ->
// real DaemonAuth + handler.RequestDaemonGitHubToken + githubAppDaemonTokenMinter ->
// gatesuite, plus real HTTP 403 refusal checks and run-end token revocation.
func TestE5SandboxContractEmptyCacheToRealBwrapBrokerAndServerHandler(t *testing.T) {
	realGit := "/usr/bin/git"
	if _, err := os.Stat(realGit); err != nil {
		t.Skip("no /usr/bin/git")
	}
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("no curl")
	}

	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		dbURL = "postgres://multica:multica@localhost:5432/multica_test?sslmode=disable"
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		if ci := os.Getenv("CI"); ci == "true" || ci == "1" {
			t.Fatalf("database unavailable in CI: %v", err)
		}
		t.Skipf("database unavailable: %v", err)
	}
	t.Cleanup(pool.Close)
	if err := pool.Ping(ctx); err != nil {
		if ci := os.Getenv("CI"); ci == "true" || ci == "1" {
			t.Fatalf("database ping failed in CI: %v", err)
		}
		t.Skipf("database unavailable: %v", err)
	}

	// Build real multica CLI binary before narrowing PATH.
	mc := guardMulticaBin(t)
	origResolve, origExe := resolveSelfExecutable, multicaExe
	resolveSelfExecutable = func() (string, error) { return mc, nil }
	multicaExe = func() (string, error) { return mc, nil }
	t.Cleanup(func() { resolveSelfExecutable, multicaExe = origResolve, origExe })

	const repoURL = "https://github.com/o/r.git"
	const absentPrivateRepoURL = "https://github.com/acme/private-repo.git"
	localBare, _ := initLocalBareRepo(t, realGit)
	failingRemote := filepath.Join(t.TempDir(), "does-not-exist.git")

	t.Setenv("GIT_CONFIG_COUNT", "2")
	t.Setenv("GIT_CONFIG_KEY_0", "url."+localBare+".insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", repoURL)
	t.Setenv("GIT_CONFIG_KEY_1", "url."+failingRemote+".insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_1", absentPrivateRepoURL)
	t.Setenv("GH_TOKEN", "e5-contract-ambient-secret")
	// Inherited NO_PROXY wildcard must be stripped by sandbox.Spec.environ so
	// `multica` inside bwrap still uses HTTPS_PROXY for localhost.localdomain.
	t.Setenv("NO_PROXY", "*.localdomain,*")
	t.Setenv("no_proxy", "*.localdomain")

	gh := gatesuite.NewGitHub(t, gatesuite.GitHubOptions{Repos: map[string]int64{
		"o/r":                42,
		"other/unconfigured": 99999,
	}})
	keyDER := x509.MarshalPKCS1PrivateKey(gh.Key)
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: keyDER}))

	t.Setenv("MULTICA_GITHUB_TOKEN_SOURCE", "on")
	t.Setenv("GITHUB_APP_ID", gh.AppID)
	t.Setenv("GITHUB_APP_PRIVATE_KEY", keyPEM)
	t.Cleanup(handler.OverrideGitHubAPIBaseForTesting(gh.URL))

	runEgressAllowLoopback = true
	t.Cleanup(func() { runEgressAllowLoopback = false })

	n := e5ContractSeq.Add(1)
	fx := testutil.New(pool, "", "")
	ownerID := fx.User(t, "e5 owner", fmt.Sprintf("e5-owner-%d-%d@multica.test", os.Getpid(), n))
	workspaceID := fx.Workspace(t, "e5 ws", fmt.Sprintf("e5-ws-%d-%d", os.Getpid(), n))
	fx.Member(t, workspaceID, ownerID, "owner")
	fx.WorkspaceID, fx.UserID = workspaceID, ownerID

	reposJSON, _ := json.Marshal([]map[string]string{{"url": repoURL}, {"url": absentPrivateRepoURL}})
	fx.Exec(t, `UPDATE workspace SET repos = $1 WHERE id = $2`, reposJSON, workspaceID)

	daemonID := fmt.Sprintf("e5-daemon-%d-%d", os.Getpid(), n)
	sandboxState := protocol.DaemonSandboxState{Mode: "on", Isolated: true, Broker: "ready", UnsandboxedPaths: []string{}}
	rtMeta, _ := json.Marshal(map[string]any{"daemon_sandbox": sandboxState})
	runtimeID := fx.Runtime(t, "e5-rt", testutil.Cols{
		"daemon_id": daemonID, "runtime_mode": "local", "provider": "claude",
		"metadata": testutil.Raw("'" + string(rtMeta) + "'::jsonb"), "owner_id": ownerID,
	})
	agentID := fx.Agent(t, "e5-agent", runtimeID, testutil.Cols{"runtime_mode": "local", "owner_id": ownerID})
	issueID := fx.Issue(t, "e5 contract issue", testutil.Cols{"creator_id": ownerID, "creator_type": "member"})

	patRaw, err := auth.GeneratePATToken()
	if err != nil {
		t.Fatal(err)
	}
	fx.Exec(t, `INSERT INTO personal_access_token (user_id, name, token_hash, token_prefix, scopes) VALUES ($1, 'e5-test', $2, $3, ARRAY[]::text[])`,
		ownerID, auth.HashToken(patRaw), patRaw[:12])
	fx.Cleanup(t, `DELETE FROM personal_access_token WHERE user_id = $1`, ownerID)
	fx.Cleanup(t, `DELETE FROM daemon_token WHERE daemon_id = $1`, daemonID)

	q := db.New(pool)
	installID := gh.InstallationID + n*1000 + int64(os.Getpid()%1000)
	if _, err := q.CreateGitHubInstallation(ctx, db.CreateGitHubInstallationParams{
		WorkspaceID: util.MustParseUUID(workspaceID), InstallationID: installID, AccountLogin: "o", AccountType: "Organization",
	}); err != nil {
		t.Fatalf("CreateGitHubInstallation: %v", err)
	}
	fx.Cleanup(t, `DELETE FROM github_installation WHERE installation_id = $1`, installID)

	taskID := fx.Task(t, agentID, testutil.Cols{"runtime_id": runtimeID, "issue_id": issueID, "status": "queued"})
	fx.Cleanup(t, `DELETE FROM task_token WHERE task_id = $1`, taskID)

	hub := realtime.NewHub()
	go hub.Run()
	bus := events.New()
	h := handler.New(q, pool, hub, bus, service.NewEmailService(), nil, nil, analytics.NoopClient{}, handler.Config{})

	r := chi.NewRouter()
	r.Route("/api/daemon", func(r chi.Router) {
		r.Use(middleware.DaemonAuth(q, nil, nil))
		r.Get("/workspaces/{workspaceId}/repos", h.GetDaemonWorkspaceRepos)
		r.Get("/workspaces/{workspaceId}/protected-path-policies/{name}", h.GetDaemonProtectedPathPolicy)
		r.Post("/tasks/{id}/github/token", h.RequestDaemonGitHubToken)
		r.Post("/runtimes/{runtimeId}/tasks/claim", h.ClaimTaskByRuntime)
		r.Post("/runtimes/{runtimeId}/tasks/{taskId}/prepare-lease", h.ExtendTaskPrepareLease)
		r.Post("/runtimes/{runtimeId}/tasks/{taskId}/skill-bundles/resolve", h.ResolveTaskSkillBundles)
		r.Get("/tasks/{taskId}/status", h.GetTaskStatus)
		r.Post("/tasks/{taskId}/start", h.StartTask)
		r.Post("/tasks/{taskId}/session", h.PinTaskSession)
		r.Post("/tasks/{taskId}/supplements/claim", h.ClaimTaskSupplement)
		r.Post("/tasks/{taskId}/pr-events/claim", h.ClaimTaskPREvent)
		r.Get("/tasks/{taskId}/elevation", h.GetTaskElevation)
		r.Post("/tasks/{taskId}/context-receipt", h.ReportTaskContextReceipt)
		r.Post("/tasks/{taskId}/guard-decisions", h.ReportGuardDecisions)
		r.Post("/tasks/{taskId}/rate-limits", h.ReportTaskRateLimits)
		r.Post("/tasks/{taskId}/progress", h.ReportTaskProgress)
		r.Post("/tasks/{taskId}/applied-settings", h.ReportAppliedSettings)
		r.Post("/tasks/{taskId}/complete", h.CompleteTask)
		r.Post("/tasks/{taskId}/fail", h.FailTask)
		r.Post("/tasks/{taskId}/usage", h.ReportTaskUsage)
		r.Post("/tasks/{taskId}/messages", h.ReportTaskMessages)
		r.Post("/tasks/{taskId}/external-read", h.MarkTaskExternalRead)
	})
	r.Group(func(r chi.Router) {
		r.Use(middleware.Auth(q, nil, nil))
		r.Use(middleware.RequireWorkspaceMember(q))
		r.Get("/api/issues/{id}", h.GetIssue)
	})

	cert, caPEM := newLocalhostDomainTLS(t)
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(r)
	srv.Listener = ln
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	_, port, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "https://"))
	if err != nil {
		t.Fatal(err)
	}
	serverURL := "https://localhost.localdomain:" + port

	toolsDir := t.TempDir()
	if err := os.Symlink(realGit, filepath.Join(toolsDir, "git")); err != nil {
		t.Fatal(err)
	}
	ghStub := `#!/bin/sh
if [ "$1" = "--version" ]; then echo "gh version 2.99.0"; exit 0; fi
` + strings.TrimPrefix(fakeGHAPI, "#!/bin/sh\n")
	writeTestExecutable(t, filepath.Join(toolsDir, "gh"), []byte(ghStub))
	t.Setenv("PATH", toolsDir+":/usr/bin:/bin")

	fakeClaude := filepath.Join(t.TempDir(), "claude")
	writeTestExecutable(t, fakeClaude, []byte(e5ContractClaude))

	wsRoot := t.TempDir()
	cfg := Config{
		DaemonID: daemonID, WorkspacesRoot: wsRoot, AgentTimeout: 30 * time.Second,
		ServerBaseURL: serverURL, HealthPort: unusedLocalPort(t), SandboxMode: sandbox.ModeOn,
		Broker: &BrokerConfig{TokenSource: "server", APIBase: gh.URL, RepoIDs: map[string]int64{"o/r": 42}},
		Agents: map[string]AgentEntry{"claude": {Path: fakeClaude}},
	}
	logger, logBuf := egressTestLog()
	d := New(cfg, logger)
	t.Cleanup(func() { agent.SetRestrictedEnv(false) })
	if !d.sandboxState.Isolated {
		t.Skipf("host cannot run the sandbox: %+v", d.sandboxState)
	}
	d.client.token = patRaw
	d.client.client = srv.Client()
	d.client.bundleClient = srv.Client()
	d.cancelPollInterval = time.Hour
	d.runtimeIndex[runtimeID] = Runtime{ID: runtimeID, Provider: "claude"}
	d.workspaces[workspaceID] = newWorkspaceState(workspaceID, nil, "v1", []RepoData{{URL: repoURL}, {URL: absentPrivateRepoURL}}, nil)
	t.Cleanup(d.waitBackgroundSyncs)

	// Prove Codex shell_environment_policy keeps proxy env vars under sandbox=on.
	codexHome := filepath.Join(t.TempDir(), "codex-home")
	mkdirs(t, codexHome)
	codexEnv := codexShellEnvForLaunch("codex", sandbox.ModeOn, map[string]string{
		"PATH":               toolsDir + ":/usr/bin:/bin",
		"CODEX_HOME":         codexHome,
		"MULTICA_TOKEN":      "mat_preview",
		"MULTICA_SERVER_URL": serverURL,
	}, false)
	if err := configureCodexTaskShellEnvironment("codex", codexHome, nil, codexEnv, nil, quietLog()); err != nil {
		t.Fatalf("configureCodexTaskShellEnvironment: %v", err)
	}
	cfgBytes, err := os.ReadFile(filepath.Join(codexHome, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	var parsedCfg struct {
		ShellEnvironmentPolicy struct {
			IncludeOnly []string `toml:"include_only"`
		} `toml:"shell_environment_policy"`
	}
	if err := toml.Unmarshal(cfgBytes, &parsedCfg); err != nil {
		t.Fatalf("parse codex config.toml: %v", err)
	}
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "MULTICA_SERVER_URL", "MULTICA_TOKEN"} {
		if !slices.Contains(parsedCfg.ShellEnvironmentPolicy.IncludeOnly, k) {
			t.Fatalf("codex include_only missing %s: %v", k, parsedCfg.ShellEnvironmentPolicy.IncludeOnly)
		}
	}

	task, err := d.client.ClaimTask(ctx, runtimeID)
	if err != nil || task == nil {
		t.Fatalf("ClaimTask: task=%v err=%v", task, err)
	}
	if task.RemoteMCPDaemonToken == "" {
		t.Fatal("ClaimTask did not mint RemoteMCPDaemonToken")
	}

	task.Repos = []RepoData{{URL: repoURL}, {URL: absentPrivateRepoURL}}
	task.Agent.CustomEnv = map[string]string{
		"REPO_URL":    repoURL,
		"FAKE_GH_API": gh.URL,
		"CA_PEM":      caPEM,
		"ISSUE_ID":    issueID,
	}

	// Verify bare cache starts completely empty before launch.
	if ents, err := os.ReadDir(filepath.Join(wsRoot, ".repos")); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	} else if len(ents) != 0 {
		t.Fatalf("expected empty bare cache before launch, got %d entries", len(ents))
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		d.handleTask(ctx, *task, newTestTaskSlot(0))
	}()

	// Wait for PinTaskSession to persist work_dir in Postgres, then signal inside work_dir (mounted rw in bwrap).
	var workDir string
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		var wd *string
		if err := pool.QueryRow(ctx, `SELECT work_dir FROM agent_task_queue WHERE id = $1`, task.ID).Scan(&wd); err == nil && wd != nil && *wd != "" {
			workDir = *wd
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if workDir == "" {
		<-done
		t.Fatalf("timed out waiting for PinTaskSession work_dir in Postgres\nlog:\n%s", logBuf.String())
	}
	pinReadyFile := filepath.Join(workDir, ".pin-ready")
	refusalReadyFile := filepath.Join(workDir, ".refusal-ready")
	proceedFile := filepath.Join(workDir, ".proceed")
	if err := os.WriteFile(pinReadyFile, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}

	var launchPath string
	waitRefusalDeadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(waitRefusalDeadline) {
		if b, err := os.ReadFile(refusalReadyFile); err == nil {
			launchPath = strings.TrimSpace(string(b))
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if launchPath == "" {
		_ = os.WriteFile(proceedFile, []byte("abort"), 0o644)
		<-done
		t.Fatalf("timed out waiting for sandboxed agent to finish checkout + gh api\nlog:\n%s", logBuf.String())
	}

	// Exercise refusal cases against the live running task on handler.RequestDaemonGitHubToken.
	postToken := func(repoID int64, perms map[string]string) (int, string) {
		body, _ := json.Marshal(map[string]any{
			"task_id": task.ID, "launch_path": launchPath, "repo_id": repoID,
			"permissions": perms, "daemon_sandbox": sandboxState,
		})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, serverURL+"/api/daemon/tasks/"+task.ID+"/github/token", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+task.RemoteMCPDaemonToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}
	for _, tc := range []struct {
		name   string
		repoID int64
		perms  map[string]string
	}{
		{"unconfigured repo", 99999, map[string]string{"contents": "read"}},
		{"disallowed write permission", 42, map[string]string{"checks": "write"}},
		{"mixed read and push", 42, map[string]string{"contents": "read", "pull_requests": "write"}},
	} {
		code, respBody := postToken(tc.repoID, tc.perms)
		if code != http.StatusForbidden {
			_ = os.WriteFile(proceedFile, []byte("abort"), 0o644)
			<-done
			t.Fatalf("%s: status=%d body=%s, want 403", tc.name, code, respBody)
		}
	}

	if err := os.WriteFile(proceedFile, []byte("go"), 0o644); err != nil {
		t.Fatal(err)
	}
	<-done

	var status string
	var resultJSON []byte
	if err := pool.QueryRow(ctx, `SELECT status, result FROM agent_task_queue WHERE id = $1`, task.ID).Scan(&status, &resultJSON); err != nil {
		t.Fatalf("read finished task: %v", err)
	}
	var result struct {
		Output string `json:"output"`
	}
	_ = json.Unmarshal(resultJSON, &result)
	if status != "completed" {
		t.Fatalf("task status = %q, want completed; output=%q\nlog:\n%s", status, result.Output, logBuf.String())
	}
	for _, want := range []string{"pid1=bwrap", "gh_ver=ok", "checkout_rc=0", "layout=shared", "gh_api=200"} {
		if !strings.Contains(result.Output, want) {
			t.Errorf("result missing %q: %q\nlog:\n%s", want, result.Output, logBuf.String())
		}
	}
	if strings.Contains(result.Output, "issue=failed") || strings.Contains(result.Output, "issue=missing") || !strings.Contains(result.Output, "issue=") {
		t.Errorf("multica issue get failed inside bwrap through egress proxy: %q\nlog:\n%s", result.Output, logBuf.String())
	}

	// Verify failing private repo did not leave an exposed bare cache dir behind.
	if got := d.repoCache.Lookup(workspaceID, absentPrivateRepoURL); got != "" {
		t.Errorf("failing private repo left bare cache behind: %q", got)
	}

	// Verify egress proxy logged localhost.localdomain CONNECT from inside bwrap.
	if !strings.Contains(logBuf.String(), "host=localhost.localdomain") {
		t.Errorf("egress log missing localhost.localdomain:\n%s", logBuf.String())
	}

	// Verify scoped mint (repocache clone + pre-checkout fetch for o/r=42 with
	// contents:read+metadata:read, plus 1 broker o/r=42 read perms mint for gh api,
	// plus 1 rejected+revoked mint for unconfigured repo 99999; 0 mints for write/mixed perms),
	// and verify every minted token was revoked.
	repocacheReadPerms := map[string]string{"contents": "read", "metadata": "read"}
	mints := gh.Mints()
	if len(mints) != 4 {
		t.Fatalf("mints = %d, want 4 (2 repocache o/r read + 1 broker o/r read + 1 unconfigured repo rejected & revoked): %+v", len(mints), mints)
	}
	for i := 0; i < 2; i++ {
		if !slices.Equal(mints[i].RepoIDs, []int64{42}) || !reflect.DeepEqual(mints[i].Perms, repocacheReadPerms) {
			t.Errorf("mint[%d] = %+v, want RepoIDs=[42] Perms=%v", i, mints[i], repocacheReadPerms)
		}
	}
	if !slices.Equal(mints[2].RepoIDs, []int64{42}) || !reflect.DeepEqual(mints[2].Perms, gatesuite.ReadPerms) {
		t.Errorf("mint[2] = %+v, want RepoIDs=[42] Perms=%v", mints[2], gatesuite.ReadPerms)
	}
	if !slices.Equal(mints[3].RepoIDs, []int64{99999}) {
		t.Errorf("mint[3] = %+v, want RepoIDs=[99999] (revoked unconfigured repo check)", mints[3])
	}
	calls := gh.Calls()
	if !slices.Contains(calls, "GET /repos/o/r/pulls/1 200") {
		t.Errorf("missing expected gh api call in %v", calls)
	}
	revokeCount := 0
	for _, c := range calls {
		if c == "DELETE /installation/token 204" {
			revokeCount++
		}
	}
	if revokeCount < 4 {
		t.Errorf("expected at least 4 revocations (2 repocache + 1 unconfigured + 1 run-end), got %d in %v", revokeCount, calls)
	}
}
