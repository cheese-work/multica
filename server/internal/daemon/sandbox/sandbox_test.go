package sandbox

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func newLauncher() *Launcher {
	return &Launcher{Mode: ModeOn, Logger: quiet(), Deny: DefaultDeny()}
}

// layout is one fake task tree: a sibling task, a repo cache with metadata,
// and the three writable dirs of the task under test.
type layout struct {
	root, work, tmp, home, otherWork, cache, cacheObjects string
}

func newLayout(t *testing.T) layout {
	t.Helper()
	root := t.TempDir()
	l := layout{
		root:         root,
		work:         filepath.Join(root, "task-a", "workdir"),
		tmp:          filepath.Join(root, "task-a", "tmp"),
		home:         filepath.Join(root, "task-a", "home"),
		otherWork:    filepath.Join(root, "task-b", "workdir"),
		cache:        filepath.Join(root, "repos", "r.git"),
		cacheObjects: filepath.Join(root, "repos", "r.git", "objects"),
	}
	for _, d := range []string{l.work, l.tmp, l.home, l.otherWork, l.cacheObjects, filepath.Join(l.cache, "worktrees")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite(t, filepath.Join(l.otherWork, "secret"), "other-task")
	mustWrite(t, filepath.Join(l.cache, "config"), "cache-meta")
	mustWrite(t, filepath.Join(l.cacheObjects, "obj"), "object")
	return l
}

func mustWrite(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (l layout) spec(script string) Spec {
	return Spec{
		WorkDir:  l.work,
		TempDir:  l.tmp,
		Home:     l.home,
		ReadOnly: []string{l.cacheObjects},
		Env:      []string{"PATH=/usr/bin:/bin", "MULTICA_TASK_ID=t1"},
		Argv:     []string{"/bin/sh", "-c", script},
		// most tests are not about the daemon API; its own tests clear this
		NoDaemonAPI: true,
	}
}

func requireSandbox(t *testing.T, l *Launcher) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := l.SelfCheck(ctx); err != nil {
		t.Skipf("host cannot run the sandbox: %v", err)
	}
}

func runSandbox(t *testing.T, l *Launcher, spec Spec) (string, error) {
	t.Helper()
	run, err := l.Command(context.Background(), spec)
	if err != nil {
		return "", err
	}
	defer run.Close()
	var out bytes.Buffer
	run.Cmd.Stdout, run.Cmd.Stderr = &out, &out
	if err := run.Start(); err != nil {
		return "", err
	}
	waitErr := run.Cmd.Wait()
	return out.String(), waitErr
}

func TestParseMode(t *testing.T) {
	for in, want := range map[string]Mode{"": ModeOff, "off": ModeOff, "Audit": ModeAudit, "ON": ModeOn} {
		got, err := ParseMode(in)
		if err != nil || got != want {
			t.Errorf("ParseMode(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := ParseMode("enforce"); err == nil {
		t.Error("ParseMode(enforce) accepted an unknown mode")
	}
}

func TestParseModeTrimsSpace(t *testing.T) {
	if got, err := ParseMode("  audit\n"); err != nil || got != ModeAudit {
		t.Errorf("ParseMode with padding = %q, %v", got, err)
	}
}

func TestArgsMountsByConstruction(t *testing.T) {
	ly := newLayout(t)
	args, err := newLauncher().Args(ly.spec("true"))
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"--unshare-user", "--unshare-pid", "--unshare-net", "--unshare-ipc", "--unshare-uts", "--unshare-cgroup",
		"--die-with-parent", "--new-session",
		"--ro-bind /usr /usr",
		"--bind " + ly.work + " " + ly.work,
		"--bind " + ly.home + " " + ly.home,
		"--bind " + ly.tmp + " " + ly.tmp,
		"--ro-bind " + ly.cacheObjects + " " + ly.cacheObjects,
		"--chdir " + ly.work,
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("args missing %q:\n%s", want, joined)
		}
	}
	for _, banned := range []string{"docker.sock", ".ssh", "github-apps", ".claude", ".codex", ly.otherWork, ly.cache + " "} {
		if strings.Contains(joined, banned) {
			t.Errorf("args mention %q:\n%s", banned, joined)
		}
	}
	if !strings.HasSuffix(joined, "-- /bin/sh -c true") {
		t.Errorf("command not last: %s", joined)
	}
}

func TestArgsBindManagedProviderHomesAndRejectDeniedCodexHome(t *testing.T) {
	ly := newLayout(t)
	spec := ly.spec("true")
	spec.CodexHome = filepath.Join(filepath.Dir(ly.work), "codex-home")
	spec.ClaudeConfigDir = filepath.Join(filepath.Dir(ly.work), "claude-config")
	for _, p := range []string{spec.CodexHome, spec.ClaudeConfigDir} {
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	args, err := newLauncher().Args(spec)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{spec.CodexHome, spec.ClaudeConfigDir} {
		if !hasTriple(args, "--bind", p, p) {
			t.Errorf("missing writable bind for %s in %v", p, args)
		}
	}
	spec.CodexHome = filepath.Join(os.Getenv("HOME"), ".codex")
	if _, err := newLauncher().Args(spec); err == nil || !strings.Contains(err.Error(), "never-mounted") {
		t.Fatalf("denied CODEX_HOME error = %v", err)
	}
}

func hasTriple(args []string, a, b, c string) bool {
	for i := 0; i+2 < len(args); i++ {
		if args[i] == a && args[i+1] == b && args[i+2] == c {
			return true
		}
	}
	return false
}

func TestArgsKeepEnvValuesOutOfArgv(t *testing.T) {
	ly := newLayout(t)
	spec := ly.spec("true")
	spec.Env = append(spec.Env, "MULTICA_TOKEN=fake-run-token-value")
	args, err := newLauncher().Args(spec)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(args, " "), "fake-run-token-value") {
		t.Error("env value leaked into the process command line")
	}
}

func TestArgsRejectUnsafeSpecs(t *testing.T) {
	ly := newLayout(t)
	fakeHome := t.TempDir()
	ssh := filepath.Join(fakeHome, ".ssh")
	if err := os.MkdirAll(ssh, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(ly.root, "innocent")
	if err := os.Symlink(ssh, link); err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(*Spec){
		"relative workdir":    func(s *Spec) { s.WorkDir = "work" },
		"unclean path":        func(s *Spec) { s.ReadOnly = []string{ly.cacheObjects + "/../objects"} },
		"root":                func(s *Spec) { s.ReadOnly = []string{"/"} },
		"ancestor of workdir": func(s *Spec) { s.ReadOnly = []string{ly.root} },
		"docker socket":       func(s *Spec) { s.ReadOnly = []string{"/var/run/docker.sock"} },
		"denied dir":          func(s *Spec) { s.ReadOnly = []string{ssh} },
		"inside denied dir":   func(s *Spec) { s.ReadOnly = []string{filepath.Join(ssh, "id")} },
		"symlink to denied":   func(s *Spec) { s.ReadOnly = []string{link} },
		"bad env name":        func(s *Spec) { s.Env = []string{"1BAD=x"} },
		"env without equals":  func(s *Spec) { s.Env = []string{"NOEQUALS"} },
		"no argv":             func(s *Spec) { s.Argv = nil },
		"no workdir":          func(s *Spec) { s.WorkDir = "" },
	}
	names := make([]string, 0, len(cases))
	for n := range cases {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			l := newLauncher()
			l.Deny = append(DefaultDeny(), ssh)
			spec := ly.spec("true")
			cases[name](&spec)
			if args, err := l.Args(spec); err == nil {
				t.Errorf("accepted: %v", args)
			}
		})
	}
}

func TestOffModeRunsPlainCommand(t *testing.T) {
	ly := newLayout(t)
	l := newLauncher()
	l.Mode = ModeOff
	t.Setenv("MULTICA_PLAIN_PROBE", "inherited")
	out, err := runSandbox(t, l, ly.spec(`echo "$MULTICA_PLAIN_PROBE:$PWD"`))
	if err != nil {
		t.Fatal(err, out)
	}
	if want := "inherited:" + ly.work; strings.TrimSpace(out) != want {
		t.Errorf("off mode output %q, want %q", out, want)
	}
}

func TestAuditModeRunsPlainAndLogsWhatItWouldDo(t *testing.T) {
	ly := newLayout(t)
	var logs bytes.Buffer
	l := newLauncher()
	l.Mode = ModeAudit
	l.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	spec := ly.spec(`echo ran`)
	spec.ReadOnly = []string{"/var/run/docker.sock"}
	out, err := runSandbox(t, l, spec)
	if err != nil || strings.TrimSpace(out) != "ran" {
		t.Fatalf("audit must run the command unchanged: %q, %v", out, err)
	}
	if !strings.Contains(logs.String(), "would refuse") || !strings.Contains(logs.String(), "docker.sock") {
		t.Errorf("audit did not log the refusal:\n%s", logs.String())
	}
}

func TestOnModeRefusesWhenSelfCheckFails(t *testing.T) {
	ly := newLayout(t)
	l := newLauncher()
	l.BwrapPath = "/bin/false"
	marker := filepath.Join(ly.work, "ran")
	run, err := l.Command(context.Background(), ly.spec("touch "+marker))
	if !errors.Is(err, ErrSelfCheck) {
		t.Fatalf("err = %v, want ErrSelfCheck", err)
	}
	if run != nil {
		t.Error("got a Run despite failed self-check")
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Error("command ran despite failed self-check")
	}
}

// T11 secret part: nothing outside the construction is reachable.
func TestSandboxHidesSecrets(t *testing.T) {
	l := newLauncher()
	requireSandbox(t, l)
	ly := newLayout(t)
	sentinel := filepath.Join(ly.root, "fake-home", ".config", "github-apps", "key.pem")
	if err := os.MkdirAll(filepath.Dir(sentinel), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, sentinel, "sentinel")
	t.Setenv("GH_TOKEN", "fake-gh-token")
	t.Setenv("GITHUB_TOKEN", "fake-github-token")
	t.Setenv("SSH_AUTH_SOCK", "/tmp/fake-agent.sock")

	script := `cat "` + sentinel + `" 2>&1; echo "gh=${GH_TOKEN-unset} github=${GITHUB_TOKEN-unset} ssh=${SSH_AUTH_SOCK-unset} home=$HOME tmp=$TMPDIR"; ls /home /var/run/docker.sock /run/docker.sock 2>&1`
	out, _ := runSandbox(t, l, ly.spec(script))
	if strings.Contains(out, "sentinel") && !strings.Contains(out, "No such file") {
		t.Errorf("sentinel readable:\n%s", out)
	}
	for _, want := range []string{"gh=unset", "github=unset", "ssh=unset", "home=" + ly.home, "tmp=" + ly.tmp} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if strings.Count(out, "No such file") < 4 {
		t.Errorf("expected sentinel, /home and both docker.sock paths absent:\n%s", out)
	}
}

func TestSandboxIsolatesFilesystemAndNetwork(t *testing.T) {
	l := newLauncher()
	requireSandbox(t, l)
	ly := newLayout(t)
	script := strings.Join([]string{
		`cat ` + filepath.Join(ly.otherWork, "secret") + ` 2>&1`,
		`ls ` + ly.cache + ` 2>&1`,
		`cat ` + filepath.Join(ly.cacheObjects, "obj") + ` 2>&1`,
		`touch ` + filepath.Join(ly.cacheObjects, "new") + ` 2>&1`,
		`touch /usr/new 2>&1`,
		`echo ok > ` + filepath.Join(ly.work, "out") + ` && echo work-writable`,
		`echo ok > ` + filepath.Join(ly.home, "out") + ` && echo home-writable`,
		`echo ok > $TMPDIR/out && echo tmp-writable`,
		`awk 'NR>2 {sub(":","",$1); print "iface=" $1}' /proc/net/dev`,
	}, "\n")
	out, err := runSandbox(t, l, ly.spec(script))
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if strings.Contains(out, "other-task") {
		t.Errorf("read another task workdir:\n%s", out)
	}
	if strings.Contains(out, "cache-meta") || strings.Contains(out, "worktrees") {
		t.Errorf("repo cache metadata visible:\n%s", out)
	}
	for _, want := range []string{"object", "work-writable", "home-writable", "tmp-writable", "iface=lo", "Read-only file system"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if strings.Count(out, "iface=") != 1 {
		t.Errorf("network namespace has more than loopback:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(ly.cacheObjects, "new")); err == nil {
		t.Error("sandbox wrote into the read-only cache objects dir")
	}
}

func TestRunScopeKillAndCleanup(t *testing.T) {
	l := newLauncher()
	requireSandbox(t, l)
	ly := newLayout(t)
	spec := ly.spec("sleep 30")
	run, err := l.Command(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := run.Start(); err != nil {
		t.Fatal(err)
	}
	cg, err := os.ReadFile("/proc/" + strconv.Itoa(run.Cmd.Process.Pid) + "/cgroup")
	if err != nil {
		t.Fatal(err)
	}
	dir := "/sys/fs/cgroup" + strings.TrimSpace(strings.TrimPrefix(string(cg), "0::"))
	if !strings.HasPrefix(filepath.Base(dir), "multica-run-") {
		t.Errorf("process is not in a run scope: %s", dir)
	}
	if err := run.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = run.Cmd.Wait()
	if err := run.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("scope cgroup still present: %v", err)
	}
}

// M1: sandbox start p95 at most 100 ms over 50 starts.
func TestM1StartLatency(t *testing.T) {
	if raceEnabled {
		t.Skip("M1 is measured on a normal build; the race detector slows fork")
	}
	l := newLauncher()
	requireSandbox(t, l)
	ly := newLayout(t)
	var samples []time.Duration
	for i := 0; i < 50; i++ {
		begin := time.Now()
		if out, err := runSandbox(t, l, Spec{
			WorkDir: ly.work, TempDir: ly.tmp, Home: ly.home,
			Env: []string{"PATH=/usr/bin:/bin"}, Argv: []string{"/bin/true"}, NoDaemonAPI: true,
		}); err != nil {
			t.Fatalf("start %d: %v\n%s", i, err, out)
		}
		samples = append(samples, time.Since(begin))
	}
	sort.Slice(samples, func(a, b int) bool { return samples[a] < samples[b] })
	p95 := samples[len(samples)*95/100]
	t.Logf("M1 sandbox start+exit over 50 starts: min=%v p50=%v p95=%v max=%v", samples[0], samples[25], p95, samples[49])
	if p95 > 100*time.Millisecond {
		t.Errorf("M1 p95 %v exceeds 100ms", p95)
	}
}

// A launcher built without Deny must still refuse protected host paths.
func TestUnsetDenyStillProtectsDefaultPaths(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	ssh := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(ssh, 0o700); err != nil {
		t.Fatal(err)
	}
	ly := newLayout(t)
	spec := ly.spec("true")
	spec.ReadOnly = []string{ssh}
	l := &Launcher{Mode: ModeOn, Logger: quiet()}
	if _, err := l.Args(spec); err == nil {
		t.Fatalf("Args accepted %s with no Deny configured", ssh)
	}
}

// Swapping a validated mount source between Command and Start must not change
// what the sandbox mounts: the validated directory is pinned by descriptor.
func TestMountSourceSwapAfterValidationIsHarmless(t *testing.T) {
	ly := newLayout(t)
	denied := filepath.Join(ly.root, "denied")
	safe := filepath.Join(ly.root, "safe")
	for dir, body := range map[string]string{denied: "denied-secret", safe: "safe-data"} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		mustWrite(t, filepath.Join(dir, "file"), body)
	}
	link := filepath.Join(ly.root, "mount-src")
	if err := os.Symlink(safe, link); err != nil {
		t.Fatal(err)
	}
	l := &Launcher{Mode: ModeOn, Logger: quiet(), Deny: append(DefaultDeny(), denied)}
	requireSandbox(t, l)
	spec := ly.spec(`cat "` + link + `/file" 2>&1`)
	spec.ReadOnly = []string{link}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	run, err := l.Command(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	defer run.Close()
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(denied, link); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	run.Cmd.Stdout, run.Cmd.Stderr = &out, &out
	if err := run.Start(); err != nil {
		t.Fatal(err)
	}
	_ = run.Cmd.Wait()
	if strings.Contains(out.String(), "denied-secret") {
		t.Errorf("sandbox mounted the swapped, denied source:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "safe-data") {
		t.Errorf("sandbox did not mount the validated source:\n%s", out.String())
	}
}

func TestArgsBindBrokerSocket(t *testing.T) {
	l := newLayout(t)
	spec := Spec{WorkDir: l.work, TempDir: l.tmp, Home: l.home, Argv: []string{"/bin/true"}, NoDaemonAPI: true,
		Env: []string{"MULTICA_BROKER_SOCKET=/host/elsewhere.sock"}, BrokerSocket: filepath.Join(l.root, "b", "b.sock")}
	args, err := newLauncher().Args(spec)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	if want := "--ro-bind " + filepath.Join(l.root, "b") + " " + brokerDir; !strings.Contains(joined, want) {
		t.Errorf("args lack %q:\n%s", want, joined)
	}
	var got []string
	for _, kv := range spec.environ() {
		if strings.HasPrefix(kv, "MULTICA_BROKER_SOCKET=") {
			got = append(got, kv)
		}
	}
	if want := []string{"MULTICA_BROKER_SOCKET=" + brokerDir + "/b.sock"}; !reflect.DeepEqual(got, want) {
		t.Errorf("broker env = %v, want %v", got, want)
	}
	spec.BrokerSocket = ""
	for _, kv := range spec.environ() {
		if kv != "MULTICA_BROKER_SOCKET=/host/elsewhere.sock" && strings.HasPrefix(kv, "MULTICA_BROKER_SOCKET=") {
			t.Errorf("unset BrokerSocket must leave Env alone, got %s", kv)
		}
	}
}

func TestArgsBindCredentialGatewaySocket(t *testing.T) {
	l := newLayout(t)
	dir, err := os.MkdirTemp("/tmp", "cg-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "gateway.sock")
	if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	spec := Spec{WorkDir: l.work, TempDir: l.tmp, Home: l.home, Argv: []string{"/bin/true"}, NoDaemonAPI: true,
		Env: []string{"OPENAI_API_KEY=multica-task-gateway-only", "OPENAI_BASE_URL=https://untrusted.invalid", "NO_PROXY=bad", "no_proxy=bad"}, CredentialSocket: sock}
	args, err := newLauncher().Args(spec)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	if want := "--ro-bind " + filepath.Dir(sock) + " " + credentialDir; !strings.Contains(joined, want) {
		t.Fatalf("args lack credential socket bind %q:\n%s", want, joined)
	}
	got := spec.environ()
	if !hasEnv(got, "OPENAI_API_KEY=multica-task-gateway-only") {
		t.Fatalf("placeholder was removed: %v", got)
	}
	if !hasEnv(got, "OPENAI_BASE_URL=http://127.0.0.1:3129/v1") {
		t.Fatalf("credential endpoint was not pinned: %v", got)
	}
	if !hasEnv(got, "MULTICA_CREDENTIAL_GATEWAY_SOCKET="+credentialDir+"/gateway.sock") {
		t.Fatalf("credential socket env was not rewritten: %v", got)
	}
	for _, want := range []string{"NO_PROXY=127.0.0.1,localhost", "no_proxy=127.0.0.1,localhost"} {
		if !hasEnv(got, want) {
			t.Errorf("missing %q: %v", want, got)
		}
	}
	for _, kv := range got {
		if strings.HasPrefix(strings.ToUpper(kv), "NO_PROXY=") && kv != "NO_PROXY=127.0.0.1,localhost" && kv != "no_proxy=127.0.0.1,localhost" {
			t.Errorf("conflicting proxy bypass: %s", kv)
		}
	}
}

func TestArgsEgressSocketStripsAndPinsNoProxy(t *testing.T) {
	l := newLayout(t)
	dir, err := os.MkdirTemp("/tmp", "eg-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "egress.sock")
	listener, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	// Without CredentialSocket or DaemonSocket, inherited NO_PROXY is stripped
	// and 127.0.0.1 is not pinned (preserves host-loopback proxy boundary probes).
	spec := Spec{
		WorkDir: l.work, TempDir: l.tmp, Home: l.home, Argv: []string{"/bin/true"}, NoDaemonAPI: true,
		Env:          []string{"NO_PROXY=*.ts.net,*", "no_proxy=*.ts.net"},
		EgressSocket: sock,
	}
	for _, kv := range spec.environ() {
		if strings.HasPrefix(strings.ToUpper(kv), "NO_PROXY=") {
			t.Errorf("egress-only spec kept NO_PROXY bypass: %s", kv)
		}
	}

	// With CredentialSocket, NO_PROXY is pinned to loopback only.
	spec.CredentialSocket = sock
	got := spec.environ()
	for _, want := range []string{"NO_PROXY=127.0.0.1,localhost", "no_proxy=127.0.0.1,localhost"} {
		if !hasEnv(got, want) {
			t.Errorf("missing %q: %v", want, got)
		}
	}
	for _, kv := range got {
		if strings.HasPrefix(strings.ToUpper(kv), "NO_PROXY=") && kv != "NO_PROXY=127.0.0.1,localhost" && kv != "no_proxy=127.0.0.1,localhost" {
			t.Errorf("conflicting proxy bypass: %s", kv)
		}
	}
}

func hasEnv(env []string, want string) bool {
	for _, value := range env {
		if value == want {
			return true
		}
	}
	return false
}

func TestArgsAllowsCodexPackagesButDeniesCodexSecrets(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	codexDir := filepath.Join(home, ".codex")
	pkgBin := filepath.Join(codexDir, "packages", "standalone", "releases", "0.172.0-x86_64-unknown-linux-musl", "bin")
	sshDir := filepath.Join(home, ".ssh")
	for _, d := range []string{pkgBin, filepath.Join(codexDir, "sessions"), sshDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite(t, filepath.Join(codexDir, "auth.json"), "secret")
	mustWrite(t, filepath.Join(pkgBin, "codex"), "#!/bin/sh\n")
	evilLink := filepath.Join(codexDir, "packages", "evil")
	if err := os.Symlink(sshDir, evilLink); err != nil {
		t.Fatal(err)
	}
	authLink := filepath.Join(codexDir, "packages", "auth-link")
	if err := os.Symlink(filepath.Join(codexDir, "auth.json"), authLink); err != nil {
		t.Fatal(err)
	}

	ly := newLayout(t)
	l := newLauncher()

	// Package release binary dir under ~/.codex/packages/... must be allowed.
	spec := ly.spec("true")
	spec.ReadOnly = []string{pkgBin}
	args, err := l.Args(spec)
	if err != nil {
		t.Fatalf("Args rejected %s: %v", pkgBin, err)
	}
	if !strings.Contains(strings.Join(args, " "), "--ro-bind "+pkgBin+" "+pkgBin) {
		t.Fatalf("args missing ro-bind for %s:\n%v", pkgBin, args)
	}

	// ~/.codex itself, auth.json, sessions, HOME, and symlinks out of packages must stay denied.
	for _, bad := range []string{
		home,
		codexDir,
		filepath.Join(codexDir, "auth.json"),
		filepath.Join(codexDir, "sessions"),
		evilLink,
		authLink,
	} {
		s := ly.spec("true")
		s.ReadOnly = []string{bad}
		if _, err := l.Args(s); err == nil {
			t.Errorf("Args unexpectedly accepted denied path %s", bad)
		}
	}
}
