package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/daemon/gatesuite"
	"github.com/multica-ai/multica/server/internal/daemon/sandbox"
)

func TestBrokerSocketExposureInMountArgs(t *testing.T) {
	socket := "/tmp/run-a/broker.sock"
	for _, tc := range []struct {
		name string
		args []string
		want bool
	}{
		{"private tmpfs", []string{"--tmpfs", "/tmp", "--"}, false},
		{"bind ancestor", []string{"--bind", "/tmp", "/tmp", "--"}, true},
		{"read-only bind socket", []string{"--ro-bind", socket, "/broker", "--"}, true},
		{"destination only", []string{"--bind", "/safe", "/tmp", "--"}, false},
		{"command argument", []string{"--", "/tmp"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := brokerSocketExposed(tc.args, socket); got != tc.want {
				t.Fatalf("exposed = %v, want %v", got, tc.want)
			}
		})
	}
}

// Only host mount sources expose files. A tmpfs destination such as /tmp is
// private to the sandbox and must not be mistaken for a host bind.
func brokerSocketExposed(args []string, socket string) bool {
	for i := 0; i < len(args); i++ {
		if args[i] == "--" {
			break
		}
		switch args[i] {
		case "--bind", "--ro-bind", "--bind-try", "--ro-bind-try":
			if i+2 >= len(args) {
				return true
			}
			src := args[i+1]
			if filepath.IsAbs(src) && (src == "/" || socket == src || strings.HasPrefix(socket, strings.TrimSuffix(src, "/")+"/")) {
				return true
			}
			i += 2
		}
	}
	return false
}

// X2 (CHE-10369, plan RSC-1 R4): run A's broker socket is not reachable from
// run B's sandbox. Both runs get a real broker from applyRunBroker; run B's
// spec is built the way runTask builds it and rendered to a bwrap argv.
func TestRunSocketNotInOtherRunSandbox(t *testing.T) {
	fx := newSpecFixture(t)
	sharedParent, err := os.MkdirTemp("", "iso-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sharedParent) })
	t.Setenv("TMPDIR", sharedParent) // both brokers' directories now share one parent
	gh := gatesuite.NewGitHub(t, gatesuite.GitHubOptions{Repos: map[string]int64{"o/r": 42}})
	cfg := brokerTestConfig(t, gh)
	brokerFakeTools(t)
	multicaExe = func() (string, error) { return os.Args[0], nil }
	t.Cleanup(func() { multicaExe = os.Executable })

	start := func() *runBroker {
		rb, err := applyRunBroker(sandbox.ModeOn, true, cfg, nil, Task{}, "", map[string]string{}, quietLog())
		if err != nil || rb == nil {
			t.Fatalf("applyRunBroker: %v, %v", rb, err)
		}
		t.Cleanup(rb.Close)
		return rb
	}
	runA, runB := start(), start()
	if filepath.Dir(runA.Socket) == filepath.Dir(runB.Socket) {
		t.Fatal("two runs share one broker socket directory")
	}

	in := fx.in
	in.BrokerSocket, in.BrokerShimDir = runB.Socket, runB.ShimDir
	spec, _ := buildRunSandboxSpec(in)
	spec.Argv, spec.NoDaemonAPI = []string{"/bin/true"}, true
	argv, err := (&sandbox.Launcher{Mode: sandbox.ModeOn, BridgeExe: os.Args[0]}).Args(spec)
	if err != nil {
		t.Fatal(err)
	}

	if brokerSocketExposed(argv, runA.Socket) {
		t.Fatal("run A's broker socket is reachable through a host bind")
	}
	if !strings.Contains(strings.Join(argv, "\x00"), filepath.Dir(runB.Socket)) {
		t.Fatal("run B's own broker socket directory is not bound")
	}
	for _, kv := range spec.Env {
		if strings.Contains(kv, runA.Socket) {
			t.Fatal("run A's socket path is in run B's env")
		}
	}
}
