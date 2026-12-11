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
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pelletier/go-toml/v2"

	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/cli"
	"github.com/multica-ai/multica/server/internal/daemon/gatesuite"
	"github.com/multica-ai/multica/server/internal/daemon/repocache"
	"github.com/multica-ai/multica/server/internal/daemon/sandbox"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

type procHandle struct {
	cmd  *exec.Cmd
	done chan struct{}
	err  error
}

func startProc(cmd *exec.Cmd) (*procHandle, error) {
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	h := &procHandle{cmd: cmd, done: make(chan struct{})}
	go func() {
		h.err = cmd.Wait()
		close(h.done)
	}()
	return h, nil
}

func stopProcessGracefully(h *procHandle) {
	if h == nil || h.cmd == nil || h.cmd.Process == nil {
		return
	}
	select {
	case <-h.done:
		return
	default:
	}
	_ = h.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-h.done:
	case <-time.After(5 * time.Second):
		_ = h.cmd.Process.Kill()
		<-h.done
	}
}

var e5ContractSeq atomic.Int64

const e5ContractClaude = `#!/bin/sh
case "$*" in *--version*) echo 9.9.9; exit 0;; esac
IFS= read -r input
case "$input" in
  *'"type":"control_request"'*)
    req_id=$(printf '%s' "$input" | sed -n 's/.*"request_id"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p')
    [ -n "$req_id" ] || req_id="multica-supplement-initialize"
    printf '{"type":"control_response","response":{"subtype":"success","request_id":"%s","response":{"commands":[]}}}\n' "$req_id"
    IFS= read -r input;;
esac
cmd_uuid=$(printf '%s' "$input" | sed -n 's/.*"uuid"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n1)
[ -n "$cmd_uuid" ] && printf '{"type":"command_lifecycle","command_uuid":"%s","state":"started"}\n' "$cmd_uuid"
read -r p1 < /proc/1/comm

ca="${TMPDIR:-/tmp}/e5-ca.pem"
printf '%s\n' "$CA_PEM" > "$ca"
export CURL_CA_BUNDLE="$ca"
export SSL_CERT_FILE="$ca"
export GH_HOST="$FAKE_GH_HOST"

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

# Pre-checkout gh read via broker socket before any repo checkout.
pre_gh=failed
if pre_out=$(gh api /repos/o/r/pulls/1 2>/dev/null | tr -d '\r\n'); then
  [ -n "$pre_out" ] && pre_gh="$pre_out"
fi

# Pre-pin mutation routes on the broker socket must all refuse with 403.
mut_code() {
  curl -sS --max-time 5 --unix-socket "$MULTICA_BROKER_SOCKET" -o /dev/null -w '%{http_code}' -X "$1" -d "$3" "http://broker$2" 2>/dev/null || echo 000
}
pre_mut="$(mut_code GET /pin '')/$(mut_code POST /push '{}')/$(mut_code POST /pr '{}')/$(mut_code POST /base-refresh '{}')"

# Unconfigured private repo checkout must fail explicitly.
"$MULTICA_CLI_PATH" repo checkout "$ABSENT_REPO_URL" >/dev/null 2>&1
absent_rc=$?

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

gh_api=failed
if post_out=$(cd "$checkout_dir" && gh api /repos/o/r/pulls/2 2>/dev/null | tr -d '\r\n'); then
  [ -n "$post_out" ] && gh_api="$post_out"
fi

printf '%s\n' "$checkout_dir" > .refusal-ready
j=0
while [ ! -f .proceed ] && [ "$j" -lt 100 ]; do
  sleep 0.1
  j=$((j+1))
done

[ -n "$cmd_uuid" ] && printf '{"type":"command_lifecycle","command_uuid":"%s","state":"completed"}\n' "$cmd_uuid"
printf '{"type":"result","subtype":"success","is_error":false,"session_id":"s1","result":"pid1=%s gh_ver=%s issue=%s pre_gh=%s pre_mut=%s absent_rc=%d checkout_rc=%d layout=%s gh_api=%s"}\n' \
  "$p1" "$gh_ver" "$issue_ident" "$pre_gh" "$pre_mut" "$absent_rc" "$checkout_rc" "$layout" "$gh_api"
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

func validateE5Prereqs(require bool, realGit, realGH string, lookPath func(string) (string, error)) error {
	if _, err := os.Stat(realGit); err != nil {
		if require {
			return fmt.Errorf("E5 contract prerequisite missing: no %s", realGit)
		}
		return fmt.Errorf("skip: no %s", realGit)
	}
	if _, err := os.Stat(realGH); err != nil {
		if require {
			return fmt.Errorf("E5 contract prerequisite missing: no %s", realGH)
		}
		return fmt.Errorf("skip: no %s", realGH)
	}
	if _, err := lookPath("curl"); err != nil {
		if require {
			return fmt.Errorf("E5 contract prerequisite missing: no curl")
		}
		return fmt.Errorf("skip: no curl")
	}
	return nil
}

func requireOrSkipE5Prereq(t *testing.T, reason string) {
	t.Helper()
	if os.Getenv("MULTICA_REQUIRE_E5_CONTRACT") == "1" {
		t.Fatalf("E5 contract prerequisite missing: %s", reason)
	}
	t.Skip(reason)
}

func TestE5RequiredPrereqFailsClosedWhenGHMissing(t *testing.T) {
	realGit := "/usr/bin/git"
	if _, err := os.Stat(realGit); err != nil {
		t.Skip("no /usr/bin/git")
	}
	missingGH := filepath.Join(t.TempDir(), "missing-gh")
	err := validateE5Prereqs(true, realGit, missingGH, func(string) (string, error) { return "/usr/bin/curl", nil })
	if err == nil || !strings.Contains(err.Error(), "E5 contract prerequisite missing") {
		t.Fatalf("expected fail-closed error when gh binary missing and MULTICA_REQUIRE_E5_CONTRACT=1, got %v", err)
	}
}

func seedBareRepoForE5TLS(t *testing.T, realGit, remoteRoot, slug string) {
	t.Helper()
	bare := gatesuite.NewBareRepo(t, remoteRoot, slug)
	work := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command(realGit, append([]string{"-C", work}, args...)...)
		cmd.Env = []string{
			"PATH=" + filepath.Dir(realGit) + ":/usr/bin:/bin",
			"HOME=" + work,
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.test",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.test",
			"GIT_TERMINAL_PROMPT=0",
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(work, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "README.md")
	run("commit", "-m", "initial")
	run("push", bare, "main")
}

// TestE5SandboxContractEmptyCacheToRealBwrapBrokerAndServerHandler proves the
// integrated E5 path without mocked boundaries:
// empty bare-cache (+ failing unconfigured private repo) -> real TLS smart-HTTP
// git http-backend -> real bwrap + egress proxy -> real guarded gh shim ->
// pre/postcheckout gh & denied mutations -> real broker socket -> real serverTokenSource ->
// real DaemonAuth + handler.RequestDaemonGitHubToken + githubAppDaemonTokenMinter ->
// gatesuite, plus real HTTP 403 refusal checks, secret scan and run-end token revocation.
func TestE5SandboxContractEmptyCacheToRealBwrapBrokerAndServerHandler(t *testing.T) {
	realGit := "/usr/bin/git"
	realGH := "/usr/bin/gh"
	if err := validateE5Prereqs(os.Getenv("MULTICA_REQUIRE_E5_CONTRACT") == "1", realGit, realGH, exec.LookPath); err != nil {
		if strings.HasPrefix(err.Error(), "E5 contract prerequisite missing:") {
			t.Fatal(err)
		}
		t.Skip(err.Error())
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
		requireOrSkipE5Prereq(t, fmt.Sprintf("database unavailable: %v", err))
	}
	t.Cleanup(pool.Close)
	if err := pool.Ping(ctx); err != nil {
		if ci := os.Getenv("CI"); ci == "true" || ci == "1" {
			t.Fatalf("database ping failed in CI: %v", err)
		}
		requireOrSkipE5Prereq(t, fmt.Sprintf("database unavailable: %v", err))
	}

	// Build real compiled server and multica daemon binaries cleanly without env-var test backdoors.
	buildDir := t.TempDir()
	const repoURL = "https://github.com/o/r.git"
	const absentPrivateRepoURL = "https://github.com/acme/private-repo.git"
	remoteRoot := t.TempDir()
	seedBareRepoForE5TLS(t, realGit, remoteRoot, "o/r")

	gh := gatesuite.NewGitHub(t, gatesuite.GitHubOptions{
		TLS:    true,
		Remote: remoteRoot,
		Repos: map[string]int64{
			"o/r":                42,
			"other/unconfigured": 99999,
		},
	})
	if !strings.HasPrefix(gh.URL, "https://") {
		t.Fatalf("expected HTTPS gatesuite URL, got %q", gh.URL)
	}
	ghParsedURL, err := url.Parse(gh.URL)
	if err != nil || ghParsedURL.Port() == "" {
		t.Fatalf("parse gh.URL %q: %v", gh.URL, err)
	}

	serverBin := filepath.Join(buildDir, "multica-server")
	buildServer := exec.Command("go", "build", "-buildvcs=false",
		"-ldflags", "-X github.com/multica-ai/multica/server/internal/handler.githubAPIBase="+gh.URL,
		"-o", serverBin, "github.com/multica-ai/multica/server/cmd/server")
	if out, berr := buildServer.CombinedOutput(); berr != nil {
		t.Fatalf("go build cmd/server: %v\n%s", berr, out)
	}

	mcBin := filepath.Join(buildDir, "multica")
	buildDaemon := exec.Command("go", "build", "-buildvcs=false",
		"-ldflags", "-X github.com/multica-ai/multica/server/internal/daemon.runEgressAllowLoopbackBuild=true",
		"-o", mcBin, "github.com/multica-ai/multica/server/cmd/multica")
	if out, berr := buildDaemon.CombinedOutput(); berr != nil {
		t.Fatalf("go build cmd/multica: %v\n%s", berr, out)
	}

	cert, caPEM := newLocalhostDomainTLS(t)
	var caBuf []byte
	for _, sysCA := range []string{"/etc/ssl/certs/ca-certificates.crt", "/etc/ssl/cert.pem", "/etc/pki/tls/certs/ca-bundle.crt"} {
		if b, rerr := os.ReadFile(sysCA); rerr == nil {
			caBuf = append(caBuf, b...)
			caBuf = append(caBuf, '\n')
			break
		}
	}
	caBuf = append(caBuf, caPEM...)
	caBuf = append(caBuf, '\n')
	caBuf = append(caBuf, gh.CAPEM...)
	combinedCAFile := filepath.Join(buildDir, "e5-combined-ca.pem")
	if err := os.WriteFile(combinedCAFile, caBuf, 0o600); err != nil {
		t.Fatal(err)
	}

	keyDER := x509.MarshalPKCS1PrivateKey(gh.Key)
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: keyDER}))

	n := e5ContractSeq.Add(1)
	fx := testutil.New(pool, "", "")
	ownerID := fx.User(t, "e5 owner", fmt.Sprintf("e5-owner-%d-%d@multica.test", os.Getpid(), n))
	workspaceID := fx.Workspace(t, "e5 ws", fmt.Sprintf("e5-ws-%d-%d", os.Getpid(), n))
	fx.Member(t, workspaceID, ownerID, "owner")
	fx.WorkspaceID, fx.UserID = workspaceID, ownerID

	reposJSON, _ := json.Marshal([]map[string]string{{"url": repoURL}, {"url": absentPrivateRepoURL}})
	fx.Exec(t, `UPDATE workspace SET repos = $1 WHERE id = $2`, reposJSON, workspaceID)

	daemonID := fmt.Sprintf("e5-daemon-%d-%d", os.Getpid(), n)
	issueID := fx.Issue(t, "e5 contract issue", testutil.Cols{"creator_id": ownerID, "creator_type": "member"})

	patRaw, err := auth.GeneratePATToken()
	if err != nil {
		t.Fatal(err)
	}
	fx.Exec(t, `INSERT INTO personal_access_token (user_id, name, token_hash, token_prefix, scopes) VALUES ($1, 'e5-test', $2, $3, ARRAY[]::text[])`,
		ownerID, auth.HashToken(patRaw), patRaw[:12])
	fx.Cleanup(t, `DELETE FROM personal_access_token WHERE user_id = $1`, ownerID)
	fx.Cleanup(t, `DELETE FROM daemon_token WHERE daemon_id = $1`, daemonID)
	fx.Cleanup(t, `DELETE FROM agent_runtime WHERE daemon_id = $1`, daemonID)

	q := db.New(pool)
	installID := gh.InstallationID + n*1000 + int64(os.Getpid()%1000)
	if _, err := q.CreateGitHubInstallation(ctx, db.CreateGitHubInstallationParams{
		WorkspaceID: util.MustParseUUID(workspaceID), InstallationID: installID, AccountLogin: "o", AccountType: "Organization",
	}); err != nil {
		t.Fatalf("CreateGitHubInstallation: %v", err)
	}
	fx.Cleanup(t, `DELETE FROM github_installation WHERE installation_id = $1`, installID)

	// Start compiled cmd/server behind a localhost.localdomain TLS reverse proxy.
	backendPort := unusedLocalPort(t)
	backendURL, err := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", backendPort))
	if err != nil {
		t.Fatal(err)
	}
	tlsLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tlsProxy := httputil.NewSingleHostReverseProxy(backendURL)
	srv := httptest.NewUnstartedServer(tlsProxy)
	srv.Listener = tlsLn
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	_, port, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "https://"))
	if err != nil {
		t.Fatal(err)
	}
	serverURL := "https://localhost.localdomain:" + port

	serverDir, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	serverHome := filepath.Join(buildDir, "server-home")
	mkdirs(t, serverHome)
	var serverLogBuf syncBuffer
	serverCmd := exec.Command(serverBin)
	serverCmd.Dir = serverDir
	serverCmd.Stdout = &serverLogBuf
	serverCmd.Stderr = &serverLogBuf
	serverCmd.Env = []string{
		"PATH=/usr/bin:/bin",
		"HOME=" + serverHome,
		"APP_ENV=test",
		"PORT=" + strconv.Itoa(backendPort),
		"DATABASE_URL=" + dbURL,
		"DO_NOT_TRACK=1",
		"METRICS_ADDR=",
		"MAINTENANCE_PORT=",
		"COLLAB_CALLBACK_ADDR=",
		"MULTICA_INTERNAL_LISTEN_ADDR=",
		"LOCAL_UPLOAD_DIR=" + filepath.Join(buildDir, "uploads"),
		"MULTICA_GITHUB_TOKEN_SOURCE=on",
		"GITHUB_APP_ID=" + gh.AppID,
		"GITHUB_APP_PRIVATE_KEY=" + keyPEM,
		"SSL_CERT_FILE=" + combinedCAFile,
	}
	serverProc, err := startProc(serverCmd)
	if err != nil {
		t.Fatalf("start compiled server: %v", err)
	}
	t.Cleanup(func() { stopProcessGracefully(serverProc) })

	readyDeadline := time.Now().Add(20 * time.Second)
	serverReady := false
	var lastReadyStatus int
	var lastReadyBody string
	for time.Now().Before(readyDeadline) {
		select {
		case <-serverProc.done:
			t.Fatalf("compiled server exited early (%v)\nserver log:\n%s", serverProc.err, serverLogBuf.String())
		default:
		}
		if rresp, rerr := srv.Client().Get(serverURL + "/readyz"); rerr == nil {
			rb, _ := io.ReadAll(rresp.Body)
			rresp.Body.Close()
			lastReadyStatus = rresp.StatusCode
			lastReadyBody = strings.TrimSpace(string(rb))
			if rresp.StatusCode == http.StatusOK {
				serverReady = true
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !serverReady {
		t.Fatalf("compiled server did not become ready at %s/readyz (status=%d body=%s)\nserver log:\n%s", serverURL, lastReadyStatus, lastReadyBody, serverLogBuf.String())
	}

	toolsDir := t.TempDir()
	if err := os.Symlink(realGit, filepath.Join(toolsDir, "git")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realGH, filepath.Join(toolsDir, "gh")); err != nil {
		t.Fatal(err)
	}
	fakeClaude := filepath.Join(toolsDir, "claude")
	writeTestExecutable(t, fakeClaude, []byte(e5ContractClaude))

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

	// Provision isolated named CLI profile + broker config and start compiled multica daemon.
	// Use a dedicated --profile name so its health port does not match any live host daemon running the default profile.
	profile := fmt.Sprintf("e5-contract-%d-%d", os.Getpid(), n)
	daemonHome := filepath.Join(buildDir, "daemon-home")
	t.Setenv("HOME", daemonHome)
	t.Setenv("MULTICA_TASK_CONFIG_ROOT", "")
	if err := cli.SaveCLIConfigForProfile(cli.CLIConfig{
		ServerURL:   serverURL,
		WorkspaceID: workspaceID,
		Token:       patRaw,
	}, profile); err != nil {
		t.Fatalf("SaveCLIConfigForProfile: %v", err)
	}
	brokerCfgPath := filepath.Join(buildDir, "broker-config.json")
	brokerCfgBytes, _ := json.Marshal(map[string]any{
		"token_source": "server",
		"api_base":     gh.URL,
		"repo_ids":     map[string]int64{"o/r": 42},
	})
	if err := os.WriteFile(brokerCfgPath, brokerCfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	wsRoot := t.TempDir()
	// Verify bare cache starts completely empty before launch.
	if ents, err := os.ReadDir(filepath.Join(wsRoot, ".repos")); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	} else if len(ents) != 0 {
		t.Fatalf("expected empty bare cache before launch, got %d entries", len(ents))
	}

	var daemonLogBuf syncBuffer
	daemonCmd := exec.Command(mcBin, "daemon", "start", "--foreground",
		"--profile", profile,
		"--daemon-id", daemonID,
		"--workspaces-root", wsRoot,
		"--poll-interval", "200ms",
		"--ws-claim-poll-interval", "2s",
		"--heartbeat-interval", "5s",
		"--agent-timeout", "60s",
		"--no-auto-update",
		"--no-auto-reload",
	)
	daemonCmd.Dir = daemonHome
	daemonCmd.Stdout = &daemonLogBuf
	daemonCmd.Stderr = &daemonLogBuf
	daemonCmd.Env = []string{
		"HOME=" + daemonHome,
		"XDG_CONFIG_HOME=" + filepath.Join(daemonHome, ".config"),
		"PATH=" + toolsDir + ":/usr/bin:/bin",
		"MULTICA_SERVER_URL=" + serverURL,
		"MULTICA_SANDBOX_MODE=on",
		"MULTICA_BROKER_CONFIG=" + brokerCfgPath,
		"MULTICA_GC_ENABLED=false",
		"SSL_CERT_FILE=" + combinedCAFile,
		"GIT_SSL_CAINFO=" + combinedCAFile,
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=url." + gh.URL + "/git/.insteadOf",
		"GIT_CONFIG_VALUE_0=https://github.com/",
		"GH_TOKEN=e5-contract-ambient-secret",
		// Inherited NO_PROXY wildcard must be stripped by sandbox.Spec.environ so
		// `multica` inside bwrap still uses HTTPS_PROXY for localhost.localdomain.
		"NO_PROXY=*.localdomain,*",
		"no_proxy=*.localdomain",
	}
	daemonProc, err := startProc(daemonCmd)
	if err != nil {
		t.Fatalf("start compiled daemon: %v", err)
	}
	t.Cleanup(func() { stopProcessGracefully(daemonProc) })

	readDaemonLogs := func() string {
		var b strings.Builder
		b.WriteString(daemonLogBuf.String())
		profileDir := filepath.Join(daemonHome, ".multica", "profiles", profile)
		if raw, err := os.ReadFile(filepath.Join(profileDir, "daemon.log")); err == nil {
			b.WriteByte('\n')
			b.Write(raw)
		}
		if raw, err := os.ReadFile(filepath.Join(profileDir, "daemon.err.log")); err == nil {
			b.WriteByte('\n')
			b.Write(raw)
		}
		return b.String()
	}

	// Wait for the compiled daemon to register its claude runtime and persist daemon_sandbox + mdt_ token.
	var runtimeID string
	var sandboxState protocol.DaemonSandboxState
	var daemonCred DaemonCredential
	regDeadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(regDeadline) {
		select {
		case <-daemonProc.done:
			t.Fatalf("compiled daemon exited early (%v)\ndaemon log:\n%s\nserver log:\n%s", daemonProc.err, readDaemonLogs(), serverLogBuf.String())
		default:
		}
		var rid string
		var metaRaw []byte
		if qerr := pool.QueryRow(ctx,
			`SELECT id, metadata FROM agent_runtime WHERE workspace_id = $1 AND daemon_id = $2 AND provider = 'claude' AND status = 'online'`,
			workspaceID, daemonID,
		).Scan(&rid, &metaRaw); qerr == nil && rid != "" {
			var meta struct {
				DaemonSandbox protocol.DaemonSandboxState `json:"daemon_sandbox"`
			}
			_ = json.Unmarshal(metaRaw, &meta)
			if !meta.DaemonSandbox.Isolated {
				stopProcessGracefully(daemonProc)
				requireOrSkipE5Prereq(t, fmt.Sprintf("host cannot run the sandbox: %+v", meta.DaemonSandbox))
			}
			if cred, cerr := ResolveDaemonCredential(profile, serverURL, workspaceID, daemonID); cerr == nil && cred.Token != "" {
				runtimeID = rid
				sandboxState = meta.DaemonSandbox
				daemonCred = cred
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if runtimeID == "" {
		t.Fatalf("timed out waiting for compiled daemon registration + mdt_ token\ndaemon log:\n%s\nserver log:\n%s", readDaemonLogs(), serverLogBuf.String())
	}

	customEnvJSON, _ := json.Marshal(map[string]string{
		"REPO_URL":        repoURL,
		"ABSENT_REPO_URL": absentPrivateRepoURL,
		"FAKE_GH_HOST":    "github.localhost:" + ghParsedURL.Port(),
		"CA_PEM":          caPEM + "\n" + gh.CAPEM,
		"ISSUE_ID":        issueID,
	})
	agentID := fx.Agent(t, "e5-agent", runtimeID, testutil.Cols{
		"runtime_mode": "local",
		"owner_id":     ownerID,
		"custom_env":   customEnvJSON,
	})
	taskID := fx.Task(t, agentID, testutil.Cols{"runtime_id": runtimeID, "issue_id": issueID, "status": "queued"})
	fx.Cleanup(t, `DELETE FROM task_token WHERE task_id = $1`, taskID)

	// Wait for compiled daemon to claim task + PinTaskSession to persist work_dir in Postgres.
	var workDir string
	deadline := time.Now().Add(25 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-daemonProc.done:
			t.Fatalf("compiled daemon exited mid-task (%v)\ndaemon log:\n%s\nserver log:\n%s", daemonProc.err, readDaemonLogs(), serverLogBuf.String())
		default:
		}
		var wd *string
		var st string
		if err := pool.QueryRow(ctx, `SELECT status, work_dir FROM agent_task_queue WHERE id = $1`, taskID).Scan(&st, &wd); err == nil {
			if st == "failed" || st == "cancelled" {
				t.Fatalf("task entered terminal state %q before work_dir\ndaemon log:\n%s\nserver log:\n%s", st, readDaemonLogs(), serverLogBuf.String())
			}
			if wd != nil && *wd != "" {
				workDir = *wd
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if workDir == "" {
		t.Fatalf("timed out waiting for PinTaskSession work_dir in Postgres\ndaemon log:\n%s\nserver log:\n%s", readDaemonLogs(), serverLogBuf.String())
	}
	pinReadyFile := filepath.Join(workDir, ".pin-ready")
	refusalReadyFile := filepath.Join(workDir, ".refusal-ready")
	proceedFile := filepath.Join(workDir, ".proceed")
	if err := os.WriteFile(pinReadyFile, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}

	var launchPath string
	waitRefusalDeadline := time.Now().Add(25 * time.Second)
	for time.Now().Before(waitRefusalDeadline) {
		if b, err := os.ReadFile(refusalReadyFile); err == nil {
			launchPath = strings.TrimSpace(string(b))
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if launchPath == "" {
		_ = os.WriteFile(proceedFile, []byte("abort"), 0o644)
		t.Fatalf("timed out waiting for sandboxed agent to finish checkout + gh api\ndaemon log:\n%s\nserver log:\n%s", readDaemonLogs(), serverLogBuf.String())
	}

	// Exercise refusal cases against the live compiled server's /api/daemon/tasks/{id}/github/token endpoint.
	postToken := func(repoID int64, perms map[string]string) (int, string) {
		body, _ := json.Marshal(map[string]any{
			"task_id": taskID, "launch_path": launchPath, "repo_id": repoID,
			"permissions": perms, "daemon_sandbox": sandboxState,
		})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, serverURL+"/api/daemon/tasks/"+taskID+"/github/token", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+daemonCred.Token)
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
			t.Fatalf("%s: status=%d body=%s, want 403", tc.name, code, respBody)
		}
	}

	if err := os.WriteFile(proceedFile, []byte("go"), 0o644); err != nil {
		t.Fatal(err)
	}

	var status string
	var resultJSON []byte
	termDeadline := time.Now().Add(25 * time.Second)
	for time.Now().Before(termDeadline) {
		if err := pool.QueryRow(ctx, `SELECT status, result FROM agent_task_queue WHERE id = $1`, taskID).Scan(&status, &resultJSON); err == nil {
			if status == "completed" || status == "failed" || status == "cancelled" {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Gracefully stop the compiled daemon and server so deferred broker/egress closes,
	// token revocations, and rotating daemon.log writes flush cleanly before final assertions.
	stopProcessGracefully(daemonProc)
	stopProcessGracefully(serverProc)

	daemonLogs := readDaemonLogs()
	serverLogs := serverLogBuf.String()

	var result struct {
		Output string `json:"output"`
	}
	_ = json.Unmarshal(resultJSON, &result)
	if status != "completed" {
		t.Fatalf("task status = %q, want completed; output=%q\ndaemon log:\n%s\nserver log:\n%s", status, result.Output, daemonLogs, serverLogs)
	}
	for _, want := range []string{"pid1=bwrap", "gh_ver=ok", "pre_gh={}", "pre_mut=403/403/403/403", "checkout_rc=0", "layout=shared", "gh_api={}"} {
		if !strings.Contains(result.Output, want) {
			t.Errorf("result missing %q: %q\ndaemon log:\n%s", want, result.Output, daemonLogs)
		}
	}
	if strings.Contains(result.Output, "absent_rc=0") {
		t.Errorf("unconfigured private repo checkout unexpectedly exited 0: %q\ndaemon log:\n%s", result.Output, daemonLogs)
	}
	if strings.Contains(result.Output, "issue=failed") || strings.Contains(result.Output, "issue=missing") || !strings.Contains(result.Output, "issue=") {
		t.Errorf("multica issue get failed inside bwrap through egress proxy: %q\ndaemon log:\n%s", result.Output, daemonLogs)
	}

	// Verify failing private repo did not leave an exposed bare cache dir behind.
	rc := repocache.New(filepath.Join(wsRoot, ".repos"), quietLog())
	if got := rc.Lookup(workspaceID, absentPrivateRepoURL); got != "" {
		t.Errorf("failing private repo left bare cache behind: %q", got)
	}

	// Verify egress proxy logged localhost.localdomain CONNECT from inside bwrap.
	if !strings.Contains(daemonLogs, "host=localhost.localdomain") {
		t.Errorf("daemon log missing egress host=localhost.localdomain:\n%s", daemonLogs)
	}

	// Verify compiled server logged the GitHub token mints/refusals for this task.
	if !strings.Contains(serverLogs, "daemon GitHub token request") || !strings.Contains(serverLogs, "task_id="+taskID) {
		t.Errorf("server log missing daemon GitHub token request audit for task %s:\n%s", taskID, serverLogs)
	}

	// Verify scoped mints:
	// - mint[0]: pre-checkout gh api /repos/o/r/pulls/1 (o/r=42, gatesuite.ReadPerms)
	// - mint[1..2]: repocache TLS clone + pre-checkout fetch (o/r=42, contents:read+metadata:read)
	// - mint[3]: postToken(99999) rejected & immediately revoked by server minter
	// and verify zero unrevoked tokens remain plus real TLS git http-backend calls occurred.
	repocacheReadPerms := map[string]string{"contents": "read", "metadata": "read"}
	mints := gh.Mints()
	if len(mints) != 4 {
		t.Fatalf("mints = %d, want 4 (1 precheckout gh + 2 repocache o/r read + 1 unconfigured repo rejected & revoked): %+v", len(mints), mints)
	}
	if !slices.Equal(mints[0].RepoIDs, []int64{42}) || !reflect.DeepEqual(mints[0].Perms, gatesuite.ReadPerms) {
		t.Errorf("mint[0] = %+v, want RepoIDs=[42] Perms=%v", mints[0], gatesuite.ReadPerms)
	}
	for i := 1; i <= 2; i++ {
		if !slices.Equal(mints[i].RepoIDs, []int64{42}) || !reflect.DeepEqual(mints[i].Perms, repocacheReadPerms) {
			t.Errorf("mint[%d] = %+v, want RepoIDs=[42] Perms=%v", i, mints[i], repocacheReadPerms)
		}
	}
	if !slices.Equal(mints[3].RepoIDs, []int64{99999}) {
		t.Errorf("mint[3] = %+v, want RepoIDs=[99999] (revoked unconfigured repo check)", mints[3])
	}
	calls := gh.Calls()
	for _, wantCall := range []string{
		"GET /api/v3/repos/o/r/pulls/1 200",
		"GET /git/o/r.git/info/refs 200",
		"GET /api/v3/repos/o/r/pulls/2 200",
	} {
		if !slices.Contains(calls, wantCall) {
			t.Errorf("missing expected call %q in %v", wantCall, calls)
		}
	}
	revokeCount := 0
	for _, c := range calls {
		if c == "DELETE /installation/token 204" {
			revokeCount++
		}
	}
	if revokeCount < 4 {
		t.Errorf("expected at least 4 revocations, got %d in %v", revokeCount, calls)
	}
	if unrevoked := gh.Unrevoked(); len(unrevoked) != 0 {
		t.Errorf("mints left unrevoked: %v", unrevoked)
	}

	// Secret scan: neither literal tokens nor base64 Basic headers appear in server/daemon logs or on disk.
	for i := 1; i <= len(mints); i++ {
		tok := gh.Token(i)
		b64Basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + tok))
		for _, needle := range []string{tok, b64Basic} {
			if strings.Contains(daemonLogs, needle) {
				t.Fatalf("daemon logs contain secret/encoded form for mint %d", i)
			}
			if strings.Contains(serverLogs, needle) {
				t.Fatalf("server logs contain secret/encoded form for mint %d", i)
			}
			_ = filepath.WalkDir(wsRoot, func(p string, entry os.DirEntry, werr error) error {
				if werr != nil || entry.IsDir() {
					return nil
				}
				if b, rerr := os.ReadFile(p); rerr == nil && bytes.Contains(b, []byte(needle)) {
					t.Fatalf("disk file %s contains secret/encoded form for mint %d", p, i)
				}
				return nil
			})
		}
	}
}

func TestE5TLSGitBackendRejectsUnauthenticatedClone(t *testing.T) {
	realGit := "/usr/bin/git"
	if _, err := os.Stat(realGit); err != nil {
		requireOrSkipE5Prereq(t, "no /usr/bin/git")
	}
	remoteRoot := t.TempDir()
	seedBareRepoForE5TLS(t, realGit, remoteRoot, "o/r")
	gh := gatesuite.NewGitHub(t, gatesuite.GitHubOptions{
		TLS:    true,
		Remote: remoteRoot,
		Repos:  map[string]int64{"o/r": 42},
	})
	cmd := exec.Command(realGit, "-c", "url."+gh.URL+"/git/.insteadOf=https://github.com/", "clone", "https://github.com/o/r.git", filepath.Join(t.TempDir(), "clone"))
	cmd.Env = []string{
		"PATH=" + filepath.Dir(realGit) + ":/usr/bin:/bin",
		"GIT_SSL_CAINFO=" + gh.CAFile,
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
	}
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("unauthenticated TLS git clone succeeded unexpectedly:\n%s", out)
	}
	if !slices.Contains(gh.Calls(), "GET /git/o/r.git/info/refs 401") {
		t.Fatalf("expected 401 challenge from TLS git http-backend, got calls=%v\nout:\n%s", gh.Calls(), out)
	}
}
