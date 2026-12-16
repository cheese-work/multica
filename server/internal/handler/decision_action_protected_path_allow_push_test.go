package handler

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon"
	"github.com/multica-ai/multica/server/internal/daemon/broker"
)

// pushRig is a local bare "GitHub" remote, a bare cache and a task checkout on
// the exception branch, as the broker's own tests build them.
type pushRig struct {
	remote, cache, work, base string
	socket                    string
}

func runGit(test *testing.T, dir string, args ...string) string {
	test.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		test.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func newPushRig(test *testing.T, branch string) *pushRig {
	test.Helper()
	for key, value := range map[string]string{
		// The real git: a run's PATH fronts git with a guard shim that would refuse the local remote.
		"PATH":              "/usr/bin:/bin",
		"GIT_CONFIG_GLOBAL": "/dev/null", "GIT_CONFIG_SYSTEM": "/dev/null", "GIT_CONFIG_COUNT": "2",
		"GIT_CONFIG_KEY_0": "gc.auto", "GIT_CONFIG_VALUE_0": "0", "GIT_CONFIG_KEY_1": "maintenance.auto", "GIT_CONFIG_VALUE_1": "false",
		"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@example.com", "GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@example.com",
	} {
		test.Setenv(key, value)
	}
	root, err := os.MkdirTemp("", "ppa")
	if err != nil {
		test.Fatal(err)
	}
	test.Cleanup(func() { os.RemoveAll(root) })
	rig := &pushRig{remote: filepath.Join(root, "remote.git"), cache: filepath.Join(root, "cache.git"), work: filepath.Join(root, "work"), socket: filepath.Join(root, "b.sock")}
	seed := filepath.Join(root, "seed")
	if err := os.MkdirAll(seed, 0o755); err != nil {
		test.Fatal(err)
	}
	runGit(test, seed, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "AGENTS.md"), []byte("rules\n"), 0o644); err != nil {
		test.Fatal(err)
	}
	runGit(test, seed, "add", ".")
	runGit(test, seed, "commit", "-m", "base")
	rig.base = runGit(test, seed, "rev-parse", "HEAD")
	runGit(test, root, "clone", "--bare", seed, rig.remote)
	runGit(test, root, "clone", "--bare", rig.remote, rig.cache)
	runGit(test, root, "clone", "--shared", "--no-checkout", rig.cache, rig.work)
	runGit(test, rig.work, "checkout", "-b", branch, rig.base)
	runGit(test, rig.work, "remote", "remove", "origin")
	if err := os.WriteFile(filepath.Join(rig.work, "AGENTS.md"), []byte("reviewed upstream line\n"), 0o644); err != nil {
		test.Fatal(err)
	}
	runGit(test, rig.work, "commit", "-am", "AGENTS.md: upstream line")
	return rig
}

func (rig *pushRig) remoteRef(test *testing.T, ref string) string {
	test.Helper()
	out, _ := exec.Command("git", "-C", rig.remote, "rev-parse", "--verify", "--quiet", ref).Output()
	return strings.TrimSpace(string(out))
}

// CHE-13086 AC4: a real push through the push broker is refused on a protected
// path, the owner approves the Allow once card, and the same push then lands.
// The broker reads the exception the way the daemon does: through the daemon
// client, from the server handler that serves the task's live exceptions.
func TestAllowOnceTurnsARefusedProtectedPathPushIntoAnAcceptedOne(test *testing.T) {
	rig := newPushRig(test, exceptionBranch)
	head := runGit(test, rig.work, "rev-parse", "HEAD")
	pending := newPendingAllowOnceFor(test, func(params map[string]any) { params["head_sha"] = head })

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		testHandler.GetDaemonTaskProtectedPathExceptions(writer, withURLParam(newOwnerDaemonRequest(http.MethodGet, request.URL.Path, nil), "taskId", pending.taskID))
	}))
	test.Cleanup(server.Close)

	pin := broker.Pin{
		Repo: "129714106", Ref: "refs/heads/" + exceptionBranch, Base: rig.base, RemoteURL: rig.remote,
		Objects: filepath.Join(rig.cache, "objects"), Task: pending.taskID,
		Policy:     func(context.Context) ([]string, error) { return []string{"**/AGENTS.md"}, nil },
		Exceptions: daemon.NewClient(server.URL).BrokerExceptions(pending.taskID),
	}
	instance, err := broker.New(pin, rig.socket, nil)
	if err != nil {
		test.Fatal(err)
	}
	test.Cleanup(func() { instance.Close() })

	push := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		return broker.Push(ctx, rig.socket, rig.work, &bytes.Buffer{})
	}
	if err := push(); err == nil || !strings.Contains(err.Error(), "protected") {
		test.Fatalf("push before the approval = %v, want a protected-path refusal", err)
	}
	if got := rig.remoteRef(test, pin.Ref); got != "" {
		test.Fatalf("remote branch at %q after a refused push, want none", got)
	}

	pending.approveAccepted(test)

	if err := push(); err != nil {
		test.Fatalf("push after the approval: %v", err)
	}
	if got := rig.remoteRef(test, pin.Ref); got != head {
		test.Fatalf("remote branch at %q, want the approved commit %s", got, head)
	}
}
