package daemon

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/gatesuite"
	"github.com/multica-ai/multica/server/internal/daemon/repocache"
	"github.com/multica-ai/multica/server/internal/daemon/sandbox"
)

// recordingLauncher is a runLauncher that leaves every command unchanged and
// records the specs it was handed.
type recordingLauncher struct {
	mu    sync.Mutex
	specs []sandbox.Spec
}

func (r *recordingLauncher) Wrap(cmd *exec.Cmd, spec sandbox.Spec) (*sandbox.Run, error) {
	r.mu.Lock()
	r.specs = append(r.specs, spec)
	r.mu.Unlock()
	return &sandbox.Run{Cmd: cmd}, nil
}
func (r *recordingLauncher) SelfCheck(context.Context) error { return nil }
func (r *recordingLauncher) wraps() int                      { r.mu.Lock(); defer r.mu.Unlock(); return len(r.specs) }

// fakeClaude is a test-created claude: it reports what it can see (pid 1 of
// its pid namespace, the broker socket variable) in its result, and touches
// $CAPTURE_FILE so a test can tell a start on the host from a start in bwrap.
const fakeClaude = `#!/bin/sh
case "$*" in *--version*) echo 9.9.9; exit 0;; esac
[ -n "$CAPTURE_FILE" ] && echo started > "$CAPTURE_FILE"
read -r p1 < /proc/1/comm
IFS= read -r _
printf '%s\n' '{"type":"system","session_id":"s1"}'
printf '{"type":"result","subtype":"success","is_error":false,"session_id":"s1","result":"pid1=%s sock=%s"}\n' "$p1" "$MULTICA_BROKER_SOCKET"
`

// launchDaemon is a Daemon able to run one fake claude task through runTask.
func launchDaemon(t *testing.T, mode sandbox.Mode, l runLauncher) (*Daemon, Task, string) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("sandbox launch is Linux-only")
	}
	capture := filepath.Join(t.TempDir(), "started")
	fake := filepath.Join(t.TempDir(), "claude")
	writeTestExecutable(t, fake, []byte(fakeClaude))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{}`)) }))
	t.Cleanup(srv.Close)
	gh := gatesuite.NewGitHub(t, gatesuite.GitHubOptions{Repos: map[string]int64{"o/r": 42}})
	brokerFakeTools(t)
	logger := quietLog()
	d := &Daemon{
		client: NewClient(srv.URL), logger: logger, localPathLocks: NewLocalPathLocker(),
		workspaces: make(map[string]*workspaceState), activeEnvRoots: make(map[string]int),
		runtimeIndex: map[string]Runtime{"rt": {ID: "rt", Provider: "claude"}},
		launcher:     l,
		cfg: Config{
			DaemonID: "daemon-launch", WorkspacesRoot: t.TempDir(), AgentTimeout: 20 * time.Second,
			ServerBaseURL: srv.URL, HealthPort: 19514, SandboxMode: mode, Broker: brokerTestConfig(t, gh),
			Agents: map[string]AgentEntry{"claude": {Path: fake}},
		},
	}
	d.activeStores, d.deletingStores = make(map[string]int), make(map[string]bool)
	d.activeStoresCond = sync.NewCond(&d.activeStoresMu)
	task := Task{
		ID: "task-launch", WorkspaceID: "ws-launch", RuntimeID: "rt", IssueID: "issue-launch",
		AgentID: "agent-launch", AuthToken: "mat_launch_test",
		Agent: &AgentData{ID: "agent-launch", Name: "launch", CustomEnv: map[string]string{"CAPTURE_FILE": capture}},
	}
	return d, task, capture
}

func hostSandbox(t *testing.T) *sandbox.Launcher {
	t.Helper()
	l := &sandbox.Launcher{Mode: sandbox.ModeOn}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := l.SelfCheck(ctx); err != nil {
		t.Skipf("host cannot run the sandbox: %v", err)
	}
	return l
}

// AC 1: under on with a passing self-check, a fake claude run through runTask
// gets MULTICA_BROKER_SOCKET and starts through bwrap (it is not pid 1's
// parent: its pid namespace's pid 1 is bwrap).
func TestRunTaskOnStartsFakeClaudeThroughBwrapWithBrokerSocket(t *testing.T) {
	d, task, _ := launchDaemon(t, sandbox.ModeOn, hostSandbox(t))
	res, err := d.runTask(context.Background(), task, "claude", 0, quietLog())
	if err != nil || res.Status != "completed" {
		t.Fatalf("runTask = %+v, %v", res, err)
	}
	if !strings.Contains(res.Comment, "pid1=bwrap") {
		t.Fatalf("fake claude did not start through bwrap: %q", res.Comment)
	}
	if !strings.Contains(res.Comment, "sock=/run/multica-broker/") {
		t.Fatalf("fake claude got no broker socket: %q", res.Comment)
	}
}

// AC 2: under off and audit nothing changes: no launcher use, no broker, the
// same host launch.
func TestRunTaskOffAndAuditLaunchUnchanged(t *testing.T) {
	for _, mode := range []sandbox.Mode{sandbox.ModeOff, sandbox.ModeAudit} {
		rec := &recordingLauncher{}
		d, task, _ := launchDaemon(t, mode, rec)
		res, err := d.runTask(context.Background(), task, "claude", 0, quietLog())
		if err != nil || res.Status != "completed" {
			t.Fatalf("%s: runTask = %+v, %v", mode, res, err)
		}
		if n := rec.wraps(); n != 0 {
			t.Errorf("%s: launcher wrapped %d commands, want none", mode, n)
		}
		if strings.Contains(res.Comment, "pid1=bwrap") || !strings.HasSuffix(res.Comment, "sock=") {
			t.Errorf("%s: launch changed: %q", mode, res.Comment)
		}
	}
}

// AC 3: under on with a failing self-check the task fails with a named error
// and nothing starts on the host.
func TestRunTaskOnFailingSelfCheckFailsAndStartsNothing(t *testing.T) {
	d, task, capture := launchDaemon(t, sandbox.ModeOn, &sandbox.Launcher{Mode: sandbox.ModeOn, BwrapPath: "/nonexistent/bwrap"})
	_, err := d.runTask(context.Background(), task, "claude", 0, quietLog())
	if !errors.Is(err, sandbox.ErrSelfCheck) {
		t.Fatalf("err = %v, want sandbox.ErrSelfCheck", err)
	}
	if _, statErr := os.Stat(capture); statErr == nil {
		t.Fatal("fake claude started on the host")
	}
	if d.isolated(context.Background()) {
		t.Fatal("isolated must be false when the self-check fails")
	}
}

// AC 4: under on, a provider other than claude and codex is refused before
// start, for a normal task and for a background task.
func TestRunTaskOnRefusesUnsupportedProvider(t *testing.T) {
	for name, background := range map[string]string{"normal": "", "background": "dm_title"} {
		rec := &recordingLauncher{}
		d, task, capture := launchDaemon(t, sandbox.ModeOn, rec)
		d.runtimeIndex["rt"] = Runtime{ID: "rt", Provider: "gemini"}
		task.BackgroundJob = background
		_, err := d.runTask(context.Background(), task, "gemini", 0, quietLog())
		if !errors.Is(err, errSandboxProviderUnsupported) {
			t.Errorf("%s: err = %v, want errSandboxProviderUnsupported", name, err)
		}
		if _, statErr := os.Stat(capture); statErr == nil || rec.wraps() != 0 {
			t.Errorf("%s: something started", name)
		}
	}
}

// isolated is derived: on, with a launcher whose self-check passes.
func TestIsolatedIsDerivedFromModeAndSelfCheck(t *testing.T) {
	ctx := context.Background()
	if (&Daemon{cfg: Config{SandboxMode: sandbox.ModeOff}}).isolated(ctx) {
		t.Error("off must not be isolated")
	}
	if (&Daemon{cfg: Config{SandboxMode: sandbox.ModeAudit}, launcher: &recordingLauncher{}}).isolated(ctx) {
		t.Error("audit must not be isolated")
	}
	if (&Daemon{cfg: Config{SandboxMode: sandbox.ModeOn}}).isolated(ctx) {
		t.Error("on without a launcher must not be isolated")
	}
	if !(&Daemon{cfg: Config{SandboxMode: sandbox.ModeOn}, launcher: &recordingLauncher{}}).isolated(ctx) {
		t.Error("on with a passing launcher must be isolated")
	}
}

func TestRunTaskOnClaudeMcpConfigReadableInsideBwrap(t *testing.T) {
	d, task, _ := launchDaemon(t, sandbox.ModeOn, hostSandbox(t))
	mcpClaude := `#!/bin/sh
case "$*" in *--version*) echo 9.9.9; exit 0;; esac
mcp=""
prev=""
for a in "$@"; do
  if [ "$prev" = "--mcp-config" ]; then mcp="$a"; break; fi
  prev="$a"
done
readable=no
if [ -n "$mcp" ] && [ -r "$mcp" ]; then readable=yes; fi
IFS= read -r _
printf '%s\n' '{"type":"system","session_id":"s1"}'
printf '{"type":"result","subtype":"success","is_error":false,"session_id":"s1","result":"mcp=%s readable=%s"}\n' "$mcp" "$readable"
`
	fake := filepath.Join(t.TempDir(), "claude")
	writeTestExecutable(t, fake, []byte(mcpClaude))
	d.cfg.Agents = map[string]AgentEntry{"claude": {Path: fake}}
	task.Agent.McpConfig = []byte(`{"mcpServers":{"test":{"command":"echo"}}}`)

	res, err := d.runTask(context.Background(), task, "claude", 0, quietLog())
	if err != nil || res.Status != "completed" {
		t.Fatalf("runTask = %+v, %v", res, err)
	}
	if !strings.Contains(res.Comment, "readable=yes") {
		t.Fatalf("mcp config not readable inside bwrap: %q", res.Comment)
	}
}

func TestRunTaskOnCodexPackageBinaryExecutesInsideBwrap(t *testing.T) {
	l := hostSandbox(t)
	f := newSpecFixture(t)
	pkgBin := filepath.Join(f.home, ".codex", "packages", "standalone", "releases", "0.172.0-x86_64-unknown-linux-musl", "bin")
	mkdirs(t, pkgBin)
	pkgCodex := filepath.Join(pkgBin, "codex")
	writeTestExecutable(t, pkgCodex, []byte("#!/bin/sh\necho ran-codex\n"))
	authFile := filepath.Join(f.home, ".codex", "auth.json")
	if err := os.WriteFile(authFile, []byte("codex-secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	in := f.in
	in.AgentExe = pkgCodex
	in.NoDaemonAPI = true
	spec, _ := buildRunSandboxSpec(in)
	spec.Argv = []string{"/bin/sh", "-c", `"` + pkgCodex + `" && [ ! -e "` + authFile + `" ] && echo secret-hidden`}
	run, err := l.Command(context.Background(), spec)
	if err != nil {
		t.Fatalf("Command: %v", err)
	}
	defer run.Close()
	out, err := run.Cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sandbox run failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ran-codex") || !strings.Contains(string(out), "secret-hidden") {
		t.Fatalf("unexpected output:\n%s", out)
	}
}

func TestRunTaskOnSkipsAbsentAndVanishedBareRepoObjectsPin(t *testing.T) {
	d, task, _ := launchDaemon(t, sandbox.ModeOn, hostSandbox(t))
	d.repoCache = repocache.New(t.TempDir(), quietLog())

	// Case 1: workspace repo is uncached on disk (e.g. private repo clone failed).
	task.Repos = []RepoData{{URL: "https://github.com/acme/private-repo.git"}}
	res, err := d.runTask(context.Background(), task, "claude", 0, quietLog())
	if err != nil || res.Status != "completed" {
		t.Fatalf("uncached repo broke sandbox launch: res=%+v err=%v", res, err)
	}

	// Case 2: a repo's objects dir existed when buildRunSandboxSpec ran, then vanished
	// before Launcher.Wrap ran (simulating concurrent clone cleanup / GC).
	f := newSpecFixture(t)
	ephemeralBare := filepath.Join(t.TempDir(), "ephemeral.git")
	ephemeralObjs := repocache.ObjectsDir(ephemeralBare)
	mkdirs(t, ephemeralObjs)
	in := f.in
	in.NoDaemonAPI = true
	in.Repos = []runSandboxRepo{{URL: "https://github.com/acme/private-repo.git", Bare: ephemeralBare}}
	spec, _ := buildRunSandboxSpec(in)
	hook := newRunLaunchHook(hostSandbox(t), spec, []string{ephemeralObjs})
	if err := os.RemoveAll(ephemeralBare); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/true")
	cmd.Dir = f.in.WorkDir
	if err := hook.Wrap(cmd); err != nil {
		t.Fatalf("Wrap failed after bare repo objects dir vanished: %v", err)
	}
	defer hook.close(quietLog())
	if err := cmd.Run(); err != nil {
		t.Fatalf("wrapped command failed: %v", err)
	}
}

// settingsClaude reports the --settings path it was launched with and whether
// that path is readable from where it runs.
const settingsClaude = `#!/bin/sh
case "$*" in *--version*) echo 9.9.9; exit 0;; esac
settings=""
prev=""
for a in "$@"; do
  if [ "$prev" = "--settings" ]; then settings="$a"; break; fi
  prev="$a"
done
readable=no
if [ -n "$settings" ] && [ -r "$settings" ]; then readable=yes; fi
IFS= read -r _
printf '%s\n' '{"type":"system","session_id":"s1"}'
printf '{"type":"result","subtype":"success","is_error":false,"session_id":"s1","result":"settings=%s readable=%s"}\n' "$settings" "$readable"
`

// claudeSettingsLaunchCases are the two causes of a daemon --settings file.
func claudeSettingsLaunchCases(d *Daemon, task *Task) map[string]func() {
	return map[string]func(){
		"strip attribution": func() {
			d.workspaces[task.WorkspaceID] = &workspaceState{settings: []byte(`{"claude_strip_attribution":true}`)}
		},
		"disabled runtime skill": func() {
			task.Agent.DisabledRuntimeSkills = []DisabledRuntimeSkillData{{RuntimeID: "rt", Provider: "claude", Root: "user", Key: "some-skill", Name: "some-skill"}}
		},
	}
}

// The generated --settings file sits in the task env root, outside every
// writable mount. runTask must hand exactly that path to the sandbox as a
// read-only bind, or a sandboxed claude exits with "Settings file not found".
func TestRunTaskOnBindsClaudeSettingsFileIntoSandboxSpec(t *testing.T) {
	probe, _, _ := launchDaemon(t, sandbox.ModeOn, &recordingLauncher{})
	for name := range claudeSettingsLaunchCases(probe, &Task{}) {
		t.Run(name, func(t *testing.T) {
			rec := &recordingLauncher{}
			d, task, _ := launchDaemon(t, sandbox.ModeOn, rec)
			fake := filepath.Join(t.TempDir(), "claude")
			writeTestExecutable(t, fake, []byte(settingsClaude))
			d.cfg.Agents = map[string]AgentEntry{"claude": {Path: fake}}
			claudeSettingsLaunchCases(d, &task)[name]()

			res, err := d.runTask(context.Background(), task, "claude", 0, quietLog())
			if err != nil || res.Status != "completed" {
				t.Fatalf("runTask = %+v, %v", res, err)
			}
			path := strings.TrimPrefix(strings.Fields(res.Comment)[0], "settings=")
			if path == "" || !filepath.IsAbs(path) {
				t.Fatalf("claude got no --settings path: %q", res.Comment)
			}
			rec.mu.Lock()
			defer rec.mu.Unlock()
			if len(rec.specs) == 0 {
				t.Fatal("no sandbox wrap recorded")
			}
			for _, spec := range rec.specs {
				if !containsPath(spec.ReadOnly, path) {
					t.Fatalf("--settings file %s not in sandbox read-only binds %v", path, spec.ReadOnly)
				}
			}
		})
	}
}

// Same path under a real bwrap: the --settings file must be readable inside.
func TestRunTaskOnClaudeSettingsFileReadableInsideBwrap(t *testing.T) {
	l := hostSandbox(t)
	probe, _, _ := launchDaemon(t, sandbox.ModeOn, l)
	for name := range claudeSettingsLaunchCases(probe, &Task{}) {
		t.Run(name, func(t *testing.T) {
			d, task, _ := launchDaemon(t, sandbox.ModeOn, l)
			fake := filepath.Join(t.TempDir(), "claude")
			writeTestExecutable(t, fake, []byte(settingsClaude))
			d.cfg.Agents = map[string]AgentEntry{"claude": {Path: fake}}
			claudeSettingsLaunchCases(d, &task)[name]()

			res, err := d.runTask(context.Background(), task, "claude", 0, quietLog())
			if err != nil || res.Status != "completed" {
				t.Fatalf("runTask = %+v, %v", res, err)
			}
			if !strings.Contains(res.Comment, "readable=yes") || strings.Contains(res.Comment, "settings= ") {
				t.Fatalf("--settings file not readable inside bwrap: %q", res.Comment)
			}
		})
	}
}
