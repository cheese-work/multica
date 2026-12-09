package repocache

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type recordedGitHTTPRequest struct {
	Method string
	Path   string
	Query  string
	Status int
	Auth   string
}

type authHTTPSGitServer struct {
	srv      *httptest.Server
	caPEM    string
	caFile   string
	root     string
	mu       sync.Mutex
	requests []recordedGitHTTPRequest
	tokens   map[string]string // token -> allowed repo path (e.g. "/git/o/r.git") or "*"
	allowAll atomic.Bool
	fail500  atomic.Bool
}

func newAuthHTTPSGitServer(t *testing.T) *authHTTPSGitServer {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("private CA bundles are not applied on Windows")
	}
	gitPath := "/usr/bin/git"
	if _, err := os.Stat(gitPath); err != nil {
		var lerr error
		gitPath, lerr = exec.LookPath("git")
		if lerr != nil {
			t.Fatalf("git not available: %v", lerr)
		}
	}
	t.Setenv("PATH", filepath.Dir(gitPath)+":/usr/bin:/bin")
	execPath, err := exec.Command(gitPath, "--exec-path").Output()
	if err != nil {
		t.Fatalf("git --exec-path failed: %v", err)
	}
	backend := filepath.Join(strings.TrimSpace(string(execPath)), "git-http-backend")
	if _, err := os.Stat(backend); err != nil {
		t.Fatalf("git-http-backend not available at %s: %v", backend, err)
	}

	root := t.TempDir()
	cert, certPEM := newServerCert(t, "127.0.0.1")
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	sysCA := readSystemCABundle()
	combined := append(append([]byte{}, sysCA...), '\n')
	combined = append(combined, []byte(certPEM)...)
	if err := os.WriteFile(caFile, combined, 0o600); err != nil {
		t.Fatal(err)
	}

	s := &authHTTPSGitServer{
		caPEM:  certPEM,
		caFile: caFile,
		root:   root,
		tokens: make(map[string]string),
	}
	cgiHandler := &cgi.Handler{
		Path:   backend,
		Root:   "/git",
		Args:   []string{"http-backend"},
		Stderr: io.Discard,
		Env:    []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1"},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/git/{owner}/{repo}/{rest...}", func(w http.ResponseWriter, r *http.Request) {
		repoSlug := r.PathValue("owner") + "/" + strings.TrimSuffix(r.PathValue("repo"), ".git")
		if s.fail500.Load() {
			s.recordReq(r, http.StatusInternalServerError, "")
			http.Error(w, "injected outage", http.StatusInternalServerError)
			return
		}
		if s.allowAll.Load() {
			s.recordReq(r, http.StatusOK, r.Header.Get("Authorization"))
			cgiHandler.ServeHTTP(w, r)
			return
		}
		_, pass, ok := r.BasicAuth()
		s.mu.Lock()
		allowedRepo, known := s.tokens[pass]
		s.mu.Unlock()
		if !ok || !known || (allowedRepo != "*" && allowedRepo != repoSlug) {
			status := http.StatusUnauthorized
			if ok && known && allowedRepo != repoSlug {
				status = http.StatusNotFound
			}
			s.recordReq(r, status, r.Header.Get("Authorization"))
			if status == http.StatusUnauthorized {
				w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
			}
			http.Error(w, http.StatusText(status), status)
			return
		}
		s.recordReq(r, http.StatusOK, r.Header.Get("Authorization"))
		cgiHandler.ServeHTTP(w, r)
	})
	srv := httptest.NewUnstartedServer(mux)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	s.srv = srv
	return s
}

func (s *authHTTPSGitServer) recordReq(r *http.Request, status int, auth string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, recordedGitHTTPRequest{
		Method: r.Method,
		Path:   r.URL.Path,
		Query:  r.URL.RawQuery,
		Status: status,
		Auth:   auth,
	})
}

func (s *authHTTPSGitServer) Requests() []recordedGitHTTPRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

func (s *authHTTPSGitServer) ClearRequests() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = nil
}

func (s *authHTTPSGitServer) InitRepo(t *testing.T, ownerRepo string, allowFilter bool) (barePath string, workDir string) {
	t.Helper()
	barePath = filepath.Join(s.root, ownerRepo+".git")
	if err := os.MkdirAll(filepath.Dir(barePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "init", "--bare", "-b", "main", barePath).CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %s: %v", out, err)
	}
	if allowFilter {
		if out, err := exec.Command("git", "-C", barePath, "config", "uploadpack.allowFilter", "true").CombinedOutput(); err != nil {
			t.Fatalf("uploadpack.allowFilter: %s: %v", out, err)
		}
	}
	workDir = t.TempDir()
	run := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@test.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@test.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s: %v", args, out, err)
		}
		return strings.TrimSpace(string(out))
	}
	run(workDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(workDir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(workDir, "add", "README.md")
	run(workDir, "commit", "-m", "initial")
	run(workDir, "remote", "add", "origin", barePath)
	run(workDir, "push", "-u", "origin", "main")
	return barePath, workDir
}

func (s *authHTTPSGitServer) RepoURL(ownerRepo string) string {
	return s.srv.URL + "/git/" + ownerRepo + ".git"
}

func (s *authHTTPSGitServer) Grant(tok, ownerRepo string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokens[tok] = ownerRepo
}

func (s *authHTTPSGitServer) RevokeToken(tok string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.tokens, tok)
}

func (s *authHTTPSGitServer) TLSClient() *http.Client {
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM([]byte(s.caPEM))
	return &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}
}

type fakeAuthProvider struct {
	srv           *authHTTPSGitServer
	mu            sync.Mutex
	seq           int
	minted        []string
	revoked       []string
	revokeCtxErrs []error
	mintErr       error
	revokeErr     error
	allowedRepos  map[string]string // repoURL -> ownerRepo
}

func (p *fakeAuthProvider) AuthorizeRemoteRead(ctx context.Context, repoURL string) (RemoteAuthGrant, error) {
	if p.mintErr != nil {
		return RemoteAuthGrant{}, p.mintErr
	}
	ownerRepo, ok := p.allowedRepos[repoURL]
	if !ok {
		return RemoteAuthGrant{}, fmt.Errorf("%w: missing RepoID for %s", ErrRemoteAuthUnavailable, repoURL)
	}
	scope, err := OriginScopeURL(repoURL)
	if err != nil {
		return RemoteAuthGrant{}, err
	}
	p.mu.Lock()
	p.seq++
	tok := fmt.Sprintf("ghs_repocache_secret_%d_%012d", p.seq, p.seq*1337)
	p.minted = append(p.minted, tok)
	p.mu.Unlock()
	p.srv.Grant(tok, ownerRepo)

	return RemoteAuthGrant{
		Token:    tok,
		ScopeURL: scope,
		Header:   "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+tok)),
		Revoke: func(rctx context.Context) error {
			p.mu.Lock()
			p.revokeCtxErrs = append(p.revokeCtxErrs, rctx.Err())
			p.mu.Unlock()
			if p.revokeErr != nil {
				return p.revokeErr
			}
			p.srv.RevokeToken(tok)
			p.mu.Lock()
			p.revoked = append(p.revoked, tok)
			p.mu.Unlock()
			return nil
		},
	}, nil
}

func (p *fakeAuthProvider) Stats() (minted, revoked []string, revokeCtxErrs []error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.minted), slices.Clone(p.revoked), slices.Clone(p.revokeCtxErrs)
}

func commitInWorkDir(t *testing.T, workDir, filename, content, msg string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(workDir, filename), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", workDir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@test.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@test.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s: %v", args, out, err)
		}
		return strings.TrimSpace(string(out))
	}
	run("add", filename)
	run("commit", "-m", msg)
	return run("rev-parse", "HEAD")
}

func pushInWorkDir(t *testing.T, workDir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", workDir, "push"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git push %v: %s: %v", args, out, err)
	}
}

func assertNoSecretsOnDiskOrLogs(t *testing.T, root string, logText string, tokens []string) {
	t.Helper()
	var forbidden []string
	for _, tok := range tokens {
		forbidden = append(forbidden,
			tok,
			base64.StdEncoding.EncodeToString([]byte("x-access-token:"+tok)),
			base64.StdEncoding.EncodeToString([]byte(tok)),
		)
	}
	for _, needle := range forbidden {
		if strings.Contains(logText, needle) {
			t.Fatalf("captured logs contain secret/encoded form %q", needle)
		}
	}
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil || info.Size() > 1<<20 {
			return nil
		}
		b, rerr := os.ReadFile(path)
		if rerr != nil {
			return nil
		}
		for _, needle := range forbidden {
			if bytes.Contains(b, []byte(needle)) {
				t.Fatalf("file %s on disk contains secret/encoded form %q", path, needle)
			}
		}
		return nil
	})
}

func TestRemoteAuth_ColdCloneAndWarmFetch_RealHTTPS(t *testing.T) {
	clearGitConfigEnv(t)
	srv := newAuthHTTPSGitServer(t)
	t.Setenv("GIT_SSL_CAINFO", srv.caFile)
	_, originWork := srv.InitRepo(t, "o/r", false)
	repoURL := srv.RepoURL("o/r")

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	prov := &fakeAuthProvider{srv: srv, allowedRepos: map[string]string{repoURL: "o/r"}}
	cache := NewWithAuth(t.TempDir(), logger, RemoteAuthRequired, prov)
	if cache == nil {
		t.Fatal("NewWithAuth returned nil")
	}

	ctx := WithRemoteAuth(context.Background(), prov)
	if err := cache.SyncContext(ctx, "ws-1", []RepoInfo{{URL: repoURL}}); err != nil {
		t.Fatalf("cold SyncContext failed: %v", err)
	}
	minted, revoked, _ := prov.Stats()
	if len(minted) != 1 || len(revoked) != 1 || minted[0] != revoked[0] {
		t.Fatalf("after cold clone: minted=%v revoked=%v, want 1 matched revoke", minted, revoked)
	}
	reqs := srv.Requests()
	if !slices.ContainsFunc(reqs, func(r recordedGitHTTPRequest) bool {
		return r.Method == "GET" && strings.Contains(r.Query, "service=git-upload-pack") && r.Status == 200
	}) {
		t.Fatalf("expected authenticated discovery request, got %+v", reqs)
	}
	if !slices.ContainsFunc(reqs, func(r recordedGitHTTPRequest) bool {
		return r.Method == "POST" && strings.HasSuffix(r.Path, "/git-upload-pack") && r.Status == 200
	}) {
		t.Fatalf("expected authenticated upload-pack POST, got %+v", reqs)
	}

	// Push new commit to origin, then warm fetch via CreateWorktreeContext.
	newSHA := commitInWorkDir(t, originWork, "second.txt", "two\n", "second commit")
	pushInWorkDir(t, originWork, "origin", "main")
	srv.ClearRequests()

	res, err := cache.CreateWorktreeContext(ctx, WorktreeParams{
		WorkspaceID:         "ws-1",
		RepoURL:             repoURL,
		WorkDir:             t.TempDir(),
		AgentName:           "x99-agy-hydrogen",
		TaskID:              "01a25696-2603-71f7-a984-728f4a65233f",
		IsolatedGitMetadata: true,
	})
	if err != nil {
		t.Fatalf("CreateWorktreeContext warm fetch failed: %v", err)
	}
	if res.FetchError != "" {
		t.Fatalf("unexpected FetchError: %s", res.FetchError)
	}
	headOut, err := exec.Command("git", "-C", res.Path, "rev-parse", "HEAD").Output()
	if err != nil || strings.TrimSpace(string(headOut)) != newSHA {
		t.Fatalf("worktree HEAD = %q (err=%v), want %s", strings.TrimSpace(string(headOut)), err, newSHA)
	}
	minted, revoked, _ = prov.Stats()
	if len(minted) != 2 || len(revoked) != 2 {
		t.Fatalf("after warm fetch: minted=%d revoked=%d, want 2/2", len(minted), len(revoked))
	}
	assertNoSecretsOnDiskOrLogs(t, cache.root, logBuf.String(), minted)
	assertNoSecretsOnDiskOrLogs(t, res.Path, logBuf.String(), minted)
}

func TestRemoteAuth_RefspecMigrationAndUnshallow_RealHTTPS(t *testing.T) {
	clearGitConfigEnv(t)
	srv := newAuthHTTPSGitServer(t)
	t.Setenv("GIT_SSL_CAINFO", srv.caFile)
	_, originWork := srv.InitRepo(t, "o/mig", false)
	_ = commitInWorkDir(t, originWork, "c2.txt", "c2\n", "commit 2")
	pushInWorkDir(t, originWork, "origin", "main")
	repoURL := srv.RepoURL("o/mig")

	prov := &fakeAuthProvider{srv: srv, allowedRepos: map[string]string{repoURL: "o/mig"}}
	cache := NewWithAuth(t.TempDir(), testLogger(), RemoteAuthRequired, prov)
	if cache == nil {
		t.Fatal("NewWithAuth returned nil")
	}

	// Seed a legacy mirror-refspec shallow bare cache.
	barePath := cache.BarePath("ws-mig", repoURL)
	if err := os.MkdirAll(filepath.Dir(barePath), 0o755); err != nil {
		t.Fatal(err)
	}
	srv.allowAll.Store(true)
	if out, err := runGitCombinedOutput("clone", "--bare", "--depth=1", repoURL, barePath); err != nil {
		t.Fatalf("seed shallow legacy cache: %s: %v", out, err)
	}
	srv.allowAll.Store(false)
	srv.ClearRequests()

	c3 := commitInWorkDir(t, originWork, "c3.txt", "c3\n", "commit 3")
	pushInWorkDir(t, originWork, "origin", "main")

	ctx := WithRemoteAuth(context.Background(), prov)
	res, err := cache.CreateWorktreeContext(ctx, WorktreeParams{
		WorkspaceID: "ws-mig",
		RepoURL:     repoURL,
		WorkDir:     t.TempDir(),
		AgentName:   "agent",
		TaskID:      "11111111-1111-1111-1111-111111111111",
	})
	if err != nil {
		t.Fatalf("CreateWorktreeContext failed: %v", err)
	}
	if res.FetchError != "" {
		t.Fatalf("unexpected FetchError: %s", res.FetchError)
	}
	refspec, err := readFetchRefspec(barePath)
	if err != nil || refspec != modernFetchRefspec {
		t.Fatalf("refspec = %q (err=%v), want %q", refspec, err, modernFetchRefspec)
	}
	if out, _ := runGitOutput("-C", barePath, "rev-parse", "--is-shallow-repository"); strings.TrimSpace(string(out)) != "false" {
		t.Fatalf("expected unshallowed bare cache, got %q", strings.TrimSpace(string(out)))
	}
	headOut, _ := exec.Command("git", "-C", res.Path, "rev-parse", "HEAD").Output()
	if strings.TrimSpace(string(headOut)) != c3 {
		t.Fatalf("HEAD = %q, want %s", strings.TrimSpace(string(headOut)), c3)
	}
	minted, revoked, _ := prov.Stats()
	if len(minted) == 0 || len(minted) != len(revoked) {
		t.Fatalf("minted=%d revoked=%d", len(minted), len(revoked))
	}
}

func TestRemoteAuth_PartialCloneRepairAndRemotePruneAndIsolatedFallback_CHE11886(t *testing.T) {
	clearGitConfigEnv(t)
	srv := newAuthHTTPSGitServer(t)
	t.Setenv("GIT_SSL_CAINFO", srv.caFile)
	originBare, originWork := srv.InitRepo(t, "o/partial", true)
	repoURL := srv.RepoURL("o/partial")

	// Add a branch we can delete on origin later.
	cmd := exec.Command("git", "-C", originWork, "checkout", "-b", "stale-branch")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("checkout stale-branch: %s: %v", out, err)
	}
	_ = commitInWorkDir(t, originWork, "stale.txt", "stale\n", "stale commit")
	pushInWorkDir(t, originWork, "origin", "stale-branch")
	if out, err := exec.Command("git", "-C", originWork, "checkout", "main").CombinedOutput(); err != nil {
		t.Fatalf("checkout main: %s: %v", out, err)
	}
	mainHead := commitInWorkDir(t, originWork, "main2.txt", "main2\n", "main2")
	pushInWorkDir(t, originWork, "origin", "main")

	prov := &fakeAuthProvider{srv: srv, allowedRepos: map[string]string{repoURL: "o/partial"}}
	cache := NewWithAuth(t.TempDir(), testLogger(), RemoteAuthRequired, prov)
	if cache == nil {
		t.Fatal("NewWithAuth returned nil")
	}

	// Seed blobless partial cache via HTTPS.
	barePath := cache.BarePath("ws-p", repoURL)
	if err := os.MkdirAll(filepath.Dir(barePath), 0o755); err != nil {
		t.Fatal(err)
	}
	srv.allowAll.Store(true)
	if out, err := runGitCombinedOutput("clone", "--bare", "--filter=blob:none", repoURL, barePath); err != nil {
		t.Fatalf("seed blobless: %s: %v", out, err)
	}
	if err := ensureRemoteTrackingLayout(barePath); err != nil {
		t.Fatal(err)
	}
	srv.allowAll.Store(false)

	// Delete stale-branch on origin and inject a ghost commit (missing tree,
	// non-promisor loose commit) in barePath so syncIsolatedCheckoutRefsWithOptionsContext
	// reliably triggers fallbackIsolatedPromisorSyncContext.
	if out, err := exec.Command("git", "-C", originBare, "branch", "-D", "stale-branch").CombinedOutput(); err != nil {
		t.Fatalf("delete branch on origin: %s: %v", out, err)
	}
	if out, err := exec.Command("git", "-C", originWork, "checkout", "--orphan", "ghost").CombinedOutput(); err != nil {
		t.Fatalf("checkout orphan ghost: %s: %v", out, err)
	}
	ghostCommit := commitInWorkDir(t, originWork, "ghost.txt", "ghost\n", "ghost")
	rawGhostCommit, err := exec.Command("git", "-C", originWork, "cat-file", "commit", ghostCommit).Output()
	if err != nil {
		t.Fatalf("cat-file ghostCommit: %v", err)
	}
	if out, err := exec.Command("git", "-C", originWork, "checkout", "main").CombinedOutput(); err != nil {
		t.Fatalf("checkout main: %s: %v", out, err)
	}
	hashCmd := exec.Command("git", "-C", barePath, "hash-object", "-t", "commit", "-w", "--stdin")
	hashCmd.Stdin = bytes.NewReader(rawGhostCommit)
	if out, err := hashCmd.CombinedOutput(); err != nil {
		t.Fatalf("seed loose ghostCommit in barePath: %s: %v", out, err)
	}
	if err := runGit("-C", barePath, "update-ref", "refs/remotes/origin/broken-ghost", ghostCommit); err != nil {
		t.Fatalf("seed broken-ghost ref: %v", err)
	}

	// 1. Authenticated remote-prune + isolated-checkout origin fallback (partial_clone.go:112-130).
	// Skip bare fetch on this call so broken-ghost stays in barePath until fallback runs remote prune.
	cache.gitFetch = func(context.Context, string) error { return nil }
	srv.ClearRequests()
	ctx := WithRemoteAuth(context.Background(), prov)
	res, err := cache.CreateWorktreeContext(ctx, WorktreeParams{
		WorkspaceID:         "ws-p",
		RepoURL:             repoURL,
		WorkDir:             t.TempDir(),
		AgentName:           "agent",
		TaskID:              "22222222-2222-2222-2222-222222222222",
		IsolatedGitMetadata: true,
	})
	if err != nil {
		t.Fatalf("isolated fallback over HTTPS failed: %v", err)
	}
	if len(srv.Requests()) == 0 {
		t.Fatal("expected authenticated HTTP requests during remote prune and origin fallback")
	}
	if got, _ := exec.Command("git", "-C", res.Path, "rev-parse", "HEAD").Output(); strings.TrimSpace(string(got)) != mainHead {
		t.Fatalf("HEAD = %q, want %s", strings.TrimSpace(string(got)), mainHead)
	}
	// remote prune origin must have deleted stale-branch from barePath.
	if err := runGit("-C", barePath, "show-ref", "--verify", "--quiet", "refs/remotes/origin/stale-branch"); err == nil {
		t.Fatal("stale-branch still present in barePath after authenticated remote prune")
	}
	minted, revoked, _ := prov.Stats()
	if len(minted) == 0 || len(minted) != len(revoked) {
		t.Fatalf("minted=%d revoked=%d", len(minted), len(revoked))
	}

	// 2. repairPartialCloneFetchContext over HTTPS.
	cache.gitFetch = nil
	srv.ClearRequests()
	authCtx, cancelAuth := context.WithTimeout(ctx, 30*time.Second)
	defer cancelAuth()
	if err := cache.withRemoteReadAuth(authCtx, repoURL, func(aCtx context.Context) error {
		return repairPartialCloneFetchContext(aCtx, barePath, errors.New("promisor object missing"))
	}); err != nil {
		t.Fatalf("repairPartialCloneFetchContext failed: %v", err)
	}

	// 3. Cached-only local recovery (:144): when authorization is unavailable (no grant),
	// first prove an uncached blob fails closed under GIT_NO_LAZY_FETCH=1 with 0 HTTP calls,
	// then populate main's objects locally in the still-partial barePath and verify
	// fallbackIsolatedPromisorSyncContext recovers baseRef from barePath alone with 0 HTTP calls.
	if err := runGit("-C", barePath, "update-ref", "refs/remotes/origin/broken-local-only", ghostCommit); err != nil {
		t.Fatal(err)
	}
	srv.ClearRequests()
	noGrantProv := &fakeAuthProvider{srv: srv, allowedRepos: map[string]string{}} // missing RepoID -> no grant
	noGrantCtx := WithRemoteAuth(context.Background(), noGrantProv)
	cache.gitFetch = func(context.Context, string) error { return nil }
	if _, err := cache.CreateWorktreeContext(noGrantCtx, WorktreeParams{
		WorkspaceID:         "ws-p",
		RepoURL:             repoURL,
		WorkDir:             t.TempDir(),
		AgentName:           "agent",
		TaskID:              "33333333-3333-3333-3333-333333333333",
		IsolatedGitMetadata: true,
	}); err == nil {
		t.Fatal("expected uncached partial checkout without grant to fail closed under GIT_NO_LAZY_FETCH=1")
	}
	if len(srv.Requests()) != 0 {
		t.Fatalf("no-grant uncached partial checkout contacted origin: %+v", srv.Requests())
	}

	// Materialize mainHead's blobs in barePath (barePath remains a partial clone with broken-local-only)
	// and verify :144 cached-only recovery succeeds without contacting origin or needing a grant.
	if out, err := runGitCombinedOutput("-C", barePath, "fetch", "--refetch", "--no-tags", "file://"+originWork, mainHead); err != nil {
		t.Fatalf("seed cached objects for mainHead: %s: %v", out, err)
	}
	srv.ClearRequests()
	resLocal, err := cache.CreateWorktreeContext(noGrantCtx, WorktreeParams{
		WorkspaceID:         "ws-p",
		RepoURL:             repoURL,
		WorkDir:             t.TempDir(),
		AgentName:           "agent",
		TaskID:              "33333333-3333-3333-3333-333333333334",
		IsolatedGitMetadata: true,
	})
	if err != nil {
		t.Fatalf("cached-only local recovery (:144) failed: %v", err)
	}
	if len(srv.Requests()) != 0 {
		t.Fatalf("cached-only recovery contacted origin: %+v", srv.Requests())
	}
	if got, _ := exec.Command("git", "-C", resLocal.Path, "rev-parse", "HEAD").Output(); strings.TrimSpace(string(got)) != mainHead {
		t.Fatalf("local recovery HEAD = %q, want %s", strings.TrimSpace(string(got)), mainHead)
	}
}

func TestRemoteAuth_MissingMappingAndNoTaskAndPreservesValidCache(t *testing.T) {
	clearGitConfigEnv(t)
	srv := newAuthHTTPSGitServer(t)
	t.Setenv("GIT_SSL_CAINFO", srv.caFile)
	_, originWork := srv.InitRepo(t, "o/pub", false)
	repoURL := srv.RepoURL("o/pub")

	// Even when the remote is public (allowAll=true), missing RepoID / missing installation / no task
	// MUST fail explicitly with zero unauthenticated Git calls!
	srv.allowAll.Store(true)

	provMissingID := &fakeAuthProvider{srv: srv, allowedRepos: map[string]string{}}
	cache := NewWithAuth(t.TempDir(), testLogger(), RemoteAuthRequired, provMissingID)
	if cache == nil {
		t.Fatal("NewWithAuth returned nil")
	}

	// Cold clone missing RepoID -> explicit error, zero HTTP calls, no bare cache published.
	err := cache.SyncContext(WithRemoteAuth(context.Background(), provMissingID), "ws-1", []RepoInfo{{URL: repoURL}})
	if !errors.Is(err, ErrRemoteAuthUnavailable) {
		t.Fatalf("cold SyncContext missing RepoID err = %v, want ErrRemoteAuthUnavailable", err)
	}
	if len(srv.Requests()) != 0 {
		t.Fatalf("missing RepoID made %d unauthenticated Git HTTP calls: %+v", len(srv.Requests()), srv.Requests())
	}
	if cache.Lookup("ws-1", repoURL) != "" {
		t.Fatal("failed cold clone published bare cache")
	}

	// Missing installation (mint error) -> explicit error, zero HTTP calls.
	provNoInstall := &fakeAuthProvider{srv: srv, mintErr: fmt.Errorf("%w: no installation", ErrRemoteAuthUnavailable)}
	err = cache.SyncContext(WithRemoteAuth(context.Background(), provNoInstall), "ws-1", []RepoInfo{{URL: repoURL}})
	if !errors.Is(err, ErrRemoteAuthUnavailable) {
		t.Fatalf("cold SyncContext missing installation err = %v, want ErrRemoteAuthUnavailable", err)
	}
	if len(srv.Requests()) != 0 {
		t.Fatalf("missing installation made unauthenticated Git HTTP calls: %+v", srv.Requests())
	}

	// No task context in RemoteAuthRequired mode -> explicit error, zero HTTP calls.
	err = cache.SyncContext(context.Background(), "ws-1", []RepoInfo{{URL: repoURL}})
	if !errors.Is(err, ErrRemoteAuthUnavailable) {
		t.Fatalf("no-task SyncContext err = %v, want ErrRemoteAuthUnavailable", err)
	}
	if len(srv.Requests()) != 0 {
		t.Fatalf("no-task SyncContext made unauthenticated Git HTTP calls: %+v", srv.Requests())
	}

	// Now seed a valid warm cache, push a newer commit, and fail auth on warm fetch:
	// valid cache must remain intact and worktree gets explicit FetchError (stale).
	goodProv := &fakeAuthProvider{srv: srv, allowedRepos: map[string]string{repoURL: "o/pub"}}
	cache.SetRemoteAuth(RemoteAuthRequired, goodProv)
	srv.allowAll.Store(false)
	if err := cache.SyncContext(WithRemoteAuth(context.Background(), goodProv), "ws-1", []RepoInfo{{URL: repoURL}}); err != nil {
		t.Fatalf("seed warm cache: %v", err)
	}
	_ = commitInWorkDir(t, originWork, "newer.txt", "newer\n", "newer")
	pushInWorkDir(t, originWork, "origin", "main")
	srv.ClearRequests()
	srv.allowAll.Store(true)

	res, err := cache.CreateWorktreeContext(WithRemoteAuth(context.Background(), provMissingID), WorktreeParams{
		WorkspaceID: "ws-1",
		RepoURL:     repoURL,
		WorkDir:     t.TempDir(),
		AgentName:   "agent",
		TaskID:      "44444444-4444-4444-4444-444444444444",
	})
	if err != nil {
		t.Fatalf("warm stale fallback failed: %v", err)
	}
	if res.FetchError == "" {
		t.Fatal("expected non-empty FetchError on warm cache when auth unavailable")
	}
	if len(srv.Requests()) != 0 {
		t.Fatalf("warm fetch without auth made unauthenticated Git HTTP calls: %+v", srv.Requests())
	}
	if cache.Lookup("ws-1", repoURL) == "" {
		t.Fatal("valid warm cache was lost after auth failure")
	}

	// Foreign repo grant (token for o/other, accessing o/pub) -> intended HTTP 404/auth failure.
	srv.allowAll.Store(false)
	foreignProv := &fakeAuthProvider{srv: srv, allowedRepos: map[string]string{repoURL: "o/other"}}
	resForeign, err := cache.CreateWorktreeContext(WithRemoteAuth(context.Background(), foreignProv), WorktreeParams{
		WorkspaceID: "ws-1",
		RepoURL:     repoURL,
		WorkDir:     t.TempDir(),
		AgentName:   "agent",
		TaskID:      "66666666-6666-6666-6666-666666666666",
	})
	if err != nil {
		t.Fatalf("unexpected CreateWorktree err: %v", err)
	}
	if resForeign.FetchError == "" {
		t.Fatal("expected FetchError when foreign repo token rejected by server")
	}
}

func TestRemoteAuth_GitEnvPreservesConfigCountCATrustAndNoHostFallback(t *testing.T) {
	clearGitConfigEnv(t)
	srv := newAuthHTTPSGitServer(t)
	srv.InitRepo(t, "o/env", false)
	repoURL := srv.RepoURL("o/env")

	// Host global gitconfig with a host PAT header and credential helper: must NOT be used!
	globalCfg := filepath.Join(t.TempDir(), "host-gitconfig")
	if err := os.WriteFile(globalCfg, []byte("[http]\n\textraHeader = Authorization: Bearer host_pat_secret\n[credential]\n\thelper = !echo username=x password=host_pat_secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", globalCfg)
	t.Setenv("GH_TOKEN", "host_gh_token")
	t.Setenv("GITHUB_TOKEN", "host_github_token")
	t.Setenv("GIT_TRACE_CURL", "1")
	t.Setenv("GIT_CURL_VERBOSE", "1")
	t.Setenv("GIT_CONFIG_COUNT", "2")
	t.Setenv("GIT_CONFIG_KEY_0", "http.sslCAInfo")
	t.Setenv("GIT_CONFIG_VALUE_0", srv.caFile)
	t.Setenv("GIT_CONFIG_KEY_1", "custom.preserved")
	t.Setenv("GIT_CONFIG_VALUE_1", "yes")

	prov := &fakeAuthProvider{srv: srv, allowedRepos: map[string]string{repoURL: "o/env"}}
	cache := NewWithAuth(t.TempDir(), testLogger(), RemoteAuthRequired, prov)
	if cache == nil {
		t.Fatal("NewWithAuth returned nil")
	}

	// Verify gitEnvWithRemoteAuth preserves existing GIT_CONFIG_COUNT entries,
	// CA trust, safe.directory=*, disables credential.helper, and strips tracing/host tokens.
	scope, _ := OriginScopeURL(repoURL)
	grant := &RemoteAuthGrant{Token: "tok123", ScopeURL: scope, Header: "Authorization: Basic dGVzdDp0b2sxMjM="}
	env := gitEnvWithRemoteAuth(grant, true)
	envMap := map[string]string{}
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if ok {
			envMap[k] = v
		}
	}
	if envMap["GIT_CONFIG_KEY_0"] != "http.sslCAInfo" || envMap["GIT_CONFIG_VALUE_0"] != srv.caFile {
		t.Fatalf("lost pre-existing GIT_CONFIG_0: %+v", envMap)
	}
	if envMap["GIT_CONFIG_KEY_1"] != "custom.preserved" || envMap["GIT_CONFIG_VALUE_1"] != "yes" {
		t.Fatalf("lost pre-existing GIT_CONFIG_1: %+v", envMap)
	}
	count, err := strconv.Atoi(envMap["GIT_CONFIG_COUNT"])
	if err != nil || count < 5 {
		t.Fatalf("GIT_CONFIG_COUNT = %q, want >= 5", envMap["GIT_CONFIG_COUNT"])
	}
	if _, leaked := envMap["GIT_TRACE_CURL"]; leaked {
		t.Fatal("GIT_TRACE_CURL survived into remote git env")
	}
	if _, leaked := envMap["GH_TOKEN"]; leaked {
		t.Fatal("GH_TOKEN survived into remote git env")
	}

	// Concurrent SyncContext across goroutines under -race; also verifies CA trust via GIT_CONFIG_0 works
	// and host PAT/helper never reach the HTTPS server.
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ws := fmt.Sprintf("ws-conc-%d", idx)
			errs <- cache.SyncContext(WithRemoteAuth(context.Background(), prov), ws, []RepoInfo{{URL: repoURL}})
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent SyncContext failed: %v", err)
		}
	}
	for _, r := range srv.Requests() {
		if strings.Contains(r.Auth, "host_pat_secret") || strings.Contains(r.Auth, "host_gh_token") {
			t.Fatalf("host secret leaked in HTTP Authorization header: %+v", r)
		}
	}

	// Negative control: unauthenticated env (no grant) must fail HTTPS upload-pack even with host global config present.
	out, uerr := runRemoteGitCombinedOutputContext(remoteAuthWithRequired(context.Background(), true), "ls-remote", repoURL)
	if uerr == nil {
		t.Fatalf("expected unauthenticated ls-remote to fail without injection, got output: %s", out)
	}
}

func TestRemoteAuth_CancelAndRevokeFailureAndSecretScan(t *testing.T) {
	clearGitConfigEnv(t)
	srv := newAuthHTTPSGitServer(t)
	t.Setenv("GIT_SSL_CAINFO", srv.caFile)
	srv.InitRepo(t, "o/rev", false)
	repoURL := srv.RepoURL("o/rev")

	// 1. Cancellation mid-operation still revokes with a fresh non-cancelled cleanup context.
	provCancel := &fakeAuthProvider{srv: srv, allowedRepos: map[string]string{repoURL: "o/rev"}}
	cacheCancel := NewWithAuth(t.TempDir(), testLogger(), RemoteAuthRequired, provCancel)
	if cacheCancel == nil {
		t.Fatal("NewWithAuth returned nil")
	}
	cctx, cancel := context.WithCancel(WithRemoteAuth(context.Background(), provCancel))
	// Cancel immediately inside a slow/cancelled run by cancelling after authorize or wrapping srv.
	cancel()
	_ = cacheCancel.withRemoteReadAuth(cctx, repoURL, func(authCtx context.Context) error {
		return context.Canceled
	})
	_, revoked, revokeCtxErrs := provCancel.Stats()
	if len(revoked) != 1 {
		t.Fatalf("expected revocation on cancelled context, got revoked=%v", revoked)
	}
	if len(revokeCtxErrs) != 1 || revokeCtxErrs[0] != nil {
		t.Fatalf("revoke used cancelled context instead of fresh bounded cleanup context: %v", revokeCtxErrs)
	}

	// 2. Revoke failure on cold clone fails and publishes NO cache.
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	provRevFail := &fakeAuthProvider{
		srv:          srv,
		allowedRepos: map[string]string{repoURL: "o/rev"},
		revokeErr:    errors.New("github 500 during revoke"),
	}
	cacheFail := NewWithAuth(t.TempDir(), logger, RemoteAuthRequired, provRevFail)
	err := cacheFail.SyncContext(WithRemoteAuth(context.Background(), provRevFail), "ws-rev", []RepoInfo{{URL: repoURL}})
	if !errors.Is(err, ErrTokenRevokeFailed) {
		t.Fatalf("cold clone revoke failure err = %v, want ErrTokenRevokeFailed", err)
	}
	if cacheFail.Lookup("ws-rev", repoURL) != "" {
		t.Fatal("cold clone published cache despite revoke failure")
	}
	mintedFail, _, _ := provRevFail.Stats()
	assertNoSecretsOnDiskOrLogs(t, cacheFail.root, logBuf.String()+err.Error(), mintedFail)

	// 3. Revoke failure on warm cache CreateWorktreeContext fails explicitly (does NOT downgrade to FetchError)
	// and keeps existing valid bare cache intact.
	provOK := &fakeAuthProvider{srv: srv, allowedRepos: map[string]string{repoURL: "o/rev"}}
	cacheFail.SetRemoteAuth(RemoteAuthRequired, provOK)
	if err := cacheFail.SyncContext(WithRemoteAuth(context.Background(), provOK), "ws-rev", []RepoInfo{{URL: repoURL}}); err != nil {
		t.Fatalf("seed warm cache: %v", err)
	}
	cacheFail.SetRemoteAuth(RemoteAuthRequired, provRevFail)
	_, err = cacheFail.CreateWorktreeContext(WithRemoteAuth(context.Background(), provRevFail), WorktreeParams{
		WorkspaceID: "ws-rev",
		RepoURL:     repoURL,
		WorkDir:     t.TempDir(),
		AgentName:   "agent",
		TaskID:      "77777777-7777-7777-7777-777777777777",
	})
	if !errors.Is(err, ErrTokenRevokeFailed) {
		t.Fatalf("warm CreateWorktreeContext revoke failure err = %v, want ErrTokenRevokeFailed", err)
	}
	if cacheFail.Lookup("ws-rev", repoURL) == "" {
		t.Fatal("valid warm cache was damaged on revoke failure")
	}
}
