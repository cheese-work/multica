//go:build linux

package sandbox

import (
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// The candidate creates the listener itself. A caller-supplied descriptor is
// refused before any listener or process is created.
func TestPreviewCandidateWrapRejectsCallerFD(t *testing.T) {
	ly := newLayout(t)
	cmd := exec.Command("/bin/true")
	cmd.ExtraFiles = []*os.File{os.Stdin}
	profile, err := newPreviewProfile(previewInputs{declared: true, isolated: true, kind: "http", blockStart: 41560, port: 41567})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = bridgeLauncher().WrapPreview(cmd, Spec{WorkDir: ly.work, Home: ly.home, TempDir: ly.tmp, NoDaemonAPI: true}, ly.root, profile)
	if err == nil || !strings.Contains(err.Error(), "ExtraFiles") {
		t.Fatalf("expected ExtraFiles refusal, got %v", err)
	}
}

func TestPreviewCandidateRejectsPortOutsideAllocation(t *testing.T) {
	_, err := newPreviewProfile(previewInputs{declared: true, isolated: true, kind: "http", blockStart: 41560, port: 41570})
	if err == nil || !strings.Contains(err.Error(), "allocated block") {
		t.Fatalf("expected allocated block refusal, got %v", err)
	}
}

func TestPreviewCandidateRejectsSymlinkParent(t *testing.T) {
	ly := newLayout(t)
	parent, err := os.MkdirTemp("/tmp", "preview-parent-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(parent) })
	link := filepath.Join(ly.root, "parent-link")
	if err := os.Symlink(parent, link); err != nil {
		t.Fatal(err)
	}
	profile, err := newPreviewProfile(previewInputs{declared: true, isolated: true, kind: "http", blockStart: 41560, port: 41567})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = bridgeLauncher().WrapPreview(exec.Command("/bin/true"), Spec{WorkDir: ly.work, Home: ly.home, TempDir: ly.tmp, NoDaemonAPI: true}, link, profile)
	if err == nil || !strings.Contains(err.Error(), "symlinks") {
		t.Fatalf("expected symlink refusal, got %v", err)
	}
	entries, err := os.ReadDir(parent)
	if err != nil || len(entries) != 0 {
		t.Fatalf("unexpected allocation: %v, %v", entries, err)
	}
}

func TestPreviewCandidateEligibility(t *testing.T) {
	valid := previewInputs{declared: true, isolated: true, kind: "http", blockStart: 41560, port: 41567}
	cases := []struct {
		name   string
		mutate func(*previewInputs)
		reason string
	}{
		{"detected-only", func(p *previewInputs) { p.declared = false }, "not declared"},
		{"docker", func(p *previewInputs) { p.kind = "docker" }, "HTTP profile"},
		{"desktop", func(p *previewInputs) { p.kind = "desktop" }, "HTTP profile"},
		{"worker", func(p *previewInputs) { p.kind = "worker" }, "HTTP profile"},
		{"unsandboxed", func(p *previewInputs) { p.isolated = false }, "isolated"},
		{"out-of-block", func(p *previewInputs) { p.port = 41570 }, "allocated block"},
		{"repository-url", func(p *previewInputs) { p.repositoryURL = "http://127.0.0.1:41567" }, "repository URL"},
	}
	if _, err := newPreviewProfile(valid); err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := valid
			tc.mutate(&p)
			if _, err := newPreviewProfile(p); err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("got %v; want %q", err, tc.reason)
			}
		})
	}
}

func TestPreviewCandidateUsesPrivateNetwork(t *testing.T) {
	l := bridgeLauncher()
	requireSandbox(t, l)
	ly := newLayout(t)
	const port = 41567
	control, err := os.MkdirTemp("/tmp", "preview-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(control) })
	decoy, err := net.Listen("tcp4", "127.0.0.1:41567")
	if err != nil {
		t.Fatal(err)
	}
	defer decoy.Close()
	// The owned decoy detector must observe a deliberately misrouted client.
	wrong, err := net.DialTimeout("tcp4", "127.0.0.1:41567", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	seen, err := decoy.Accept()
	if err != nil {
		t.Fatal(err)
	}
	_ = wrong.Close()
	_ = seen.Close()
	t.Log("negative control: host decoy detected a deliberately misrouted connection")
	cmd := exec.Command(bridgeMount, "__preview-fixture")
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	profile, err := newPreviewProfile(previewInputs{declared: true, isolated: true, kind: "http", blockStart: 41560, port: port})
	if err != nil {
		t.Fatal(err)
	}
	run, socket, err := l.WrapPreview(cmd, Spec{WorkDir: ly.work, Home: ly.home, TempDir: ly.tmp, NoDaemonAPI: true}, control, profile)
	if err != nil {
		t.Fatal(err)
	}
	defer run.Close()
	if err = cmd.Start(); err != nil {
		run.Started()
		t.Fatal(err)
	}
	run.Started()
	defer func() { _ = run.Kill(); _ = cmd.Wait() }()
	client := http.Client{Transport: &http.Transport{Dial: func(_, _ string) (net.Conn, error) { return net.Dial("unix", socket) }}, Timeout: time.Second}
	var body []byte
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		resp, e := client.Get("http://fixture/ready")
		if e == nil {
			body, _ = io.ReadAll(resp.Body)
			resp.Body.Close()
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if string(body) != "fixture-ready" {
		t.Fatalf("private app not reached: %q", body)
	}
	dialer := websocket.Dialer{NetDial: func(_, _ string) (net.Conn, error) { return net.Dial("unix", socket) }}
	ws, _, err := dialer.Dial("ws://fixture/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := ws.WriteMessage(websocket.TextMessage, []byte("relay-echo")); err != nil {
		t.Fatal(err)
	}
	_, echo, err := ws.ReadMessage()
	_ = ws.Close()
	if err != nil || string(echo) != "relay-echo" {
		t.Fatalf("websocket echo = %q, %v", echo, err)
	}
	fds, err := os.ReadFile(filepath.Join(ly.work, "fd-inventory"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(fds), "socket:[") {
		t.Fatalf("application inherited socket descriptor: %s", fds)
	}
	helperAccess, err := os.ReadFile(filepath.Join(ly.work, "helper-fd-access"))
	if err != nil {
		t.Fatal(err)
	}
	if string(helperAccess) != "denied" {
		t.Fatalf("application can inspect helper descriptors: %s", helperAccess)
	}
	privateNS, err := os.ReadFile(filepath.Join(ly.work, "netns"))
	if err != nil {
		t.Fatal(err)
	}
	hostNS, err := os.Readlink("/proc/self/ns/net")
	if err != nil {
		t.Fatal(err)
	}
	if string(privateNS) == hostNS {
		t.Fatalf("application shares host network namespace: %s", hostNS)
	}
	t.Logf("network namespaces: host %s, application %s; helper descriptors denied", hostNS, privateNS)
	if err := decoy.(*net.TCPListener).SetDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if c, err := decoy.Accept(); err == nil {
		c.Close()
		t.Fatal("host decoy received a request")
	}
	t.Log("readiness and WebSocket echo used the relay; host decoy connections after control: 0")
	if filepath.Dir(socket) == ly.work {
		t.Fatal("relay socket in repository-writable directory")
	}
	if err := run.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	if err := run.Close(); err != nil {
		t.Fatal(err)
	}
	if c, err := net.DialTimeout("unix", socket, time.Second); err == nil {
		c.Close()
		t.Fatal("retired relay still reachable")
	}
	if _, err := client.Get("http://fixture/ready"); err == nil {
		t.Fatal("readiness succeeded after relay retirement")
	}
}

func TestPreviewCandidateRetiresGenerationOnPortReuse(t *testing.T) {
	l := bridgeLauncher()
	requireSandbox(t, l)
	ly := newLayout(t)
	control, err := os.MkdirTemp("/tmp", "preview-reuse-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(control) })
	profile, err := newPreviewProfile(previewInputs{declared: true, isolated: true, kind: "http", blockStart: 41560, port: 41567})
	if err != nil {
		t.Fatal(err)
	}
	start := func() (*Run, *exec.Cmd, string) {
		cmd := exec.Command(bridgeMount, "__preview-fixture")
		cmd.Env = []string{"PATH=/usr/bin:/bin"}
		run, socket, err := l.WrapPreview(cmd, Spec{WorkDir: ly.work, Home: ly.home, TempDir: ly.tmp, NoDaemonAPI: true}, control, profile)
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			run.Started()
			run.Close()
			t.Fatal(err)
		}
		run.Started()
		return run, cmd, socket
	}
	ready := func(socket string) bool {
		client := http.Client{Transport: &http.Transport{DisableKeepAlives: true, Dial: func(_, _ string) (net.Conn, error) { return net.Dial("unix", socket) }}, Timeout: time.Second}
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
			resp, err := client.Get("http://fixture/ready")
			if err == nil {
				b, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				if string(b) == "fixture-ready" {
					return true
				}
			}
			time.Sleep(50 * time.Millisecond)
		}
		return false
	}
	first, firstCmd, old := start()
	if !ready(old) {
		first.Kill()
		firstCmd.Wait()
		first.Close()
		t.Fatal("first generation not ready")
	}
	if err := first.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = firstCmd.Wait()
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second, secondCmd, current := start()
	defer func() { _ = second.Kill(); _ = secondCmd.Wait(); _ = second.Close() }()
	if current == old {
		t.Fatal("generation reused socket pathname")
	}
	if !ready(current) {
		t.Fatal("replacement not ready")
	}
	if c, err := net.DialTimeout("unix", old, time.Second); err == nil {
		c.Close()
		t.Fatal("stale socket reached replacement")
	}
	t.Log("replacement reached on same numeric port; stale generation socket refused")
}
