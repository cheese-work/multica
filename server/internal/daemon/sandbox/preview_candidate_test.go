//go:build linux

package sandbox

import (
	"context"
	"errors"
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
	"golang.org/x/sys/unix"
)

// The launcher creates the broker itself. A caller-supplied descriptor is
// refused before any process is created.
func TestPreviewCandidateWrapRejectsCallerFD(t *testing.T) {
	ly := newLayout(t)
	cmd := exec.Command("/bin/true")
	cmd.ExtraFiles = []*os.File{os.Stdin}
	profile, err := newPreviewProfile(previewInputs{declared: true, isolated: true, kind: "http", blockStart: 41560, port: 41567})
	if err != nil {
		t.Fatal(err)
	}
	_, err = bridgeLauncher().WrapPreview(cmd, Spec{WorkDir: ly.work, Home: ly.home, TempDir: ly.tmp, NoDaemonAPI: true}, profile)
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

func TestPreviewCandidateControlSocketHasNoPathname(t *testing.T) {
	ly := newLayout(t)
	profile, err := newPreviewProfile(previewInputs{declared: true, isolated: true, kind: "http", blockStart: 41560, port: 41567})
	if err != nil {
		t.Fatal(err)
	}
	run, err := bridgeLauncher().WrapPreview(exec.Command("/bin/true"), Spec{WorkDir: ly.work, Home: ly.home, TempDir: ly.tmp, NoDaemonAPI: true}, profile)
	if err != nil {
		t.Fatal(err)
	}
	defer run.Close()
	addr, err := unix.Getsockname(int(run.previewControl.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := addr.(*unix.SockaddrUnix); !ok || (got.Name != "" && got.Name != "@") {
		t.Fatalf("preview control socket has a pathname: %#v", addr)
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
	run, err := l.WrapPreview(cmd, Spec{WorkDir: ly.work, Home: ly.home, TempDir: ly.tmp, NoDaemonAPI: true}, profile)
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
	client := http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return run.DialPreview(ctx) }}, Timeout: time.Second}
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
	dialer := websocket.Dialer{NetDialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return run.DialPreview(ctx) }}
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
	if err := run.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	if err := run.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := run.DialPreview(context.Background()); !errors.Is(err, ErrClosed) {
		t.Fatalf("DialPreview after close = %v, want ErrClosed", err)
	}
	if _, err := client.Get("http://fixture/ready"); err == nil {
		t.Fatal("readiness succeeded after relay retirement")
	}
}

func TestPreviewCandidateRetiresGenerationOnPortReuse(t *testing.T) {
	l := bridgeLauncher()
	requireSandbox(t, l)
	ly := newLayout(t)
	profile, err := newPreviewProfile(previewInputs{declared: true, isolated: true, kind: "http", blockStart: 41560, port: 41567})
	if err != nil {
		t.Fatal(err)
	}
	start := func() (*Run, *exec.Cmd) {
		cmd := exec.Command(bridgeMount, "__preview-fixture")
		cmd.Env = []string{"PATH=/usr/bin:/bin"}
		run, err := l.WrapPreview(cmd, Spec{WorkDir: ly.work, Home: ly.home, TempDir: ly.tmp, NoDaemonAPI: true}, profile)
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			run.Started()
			run.Close()
			t.Fatal(err)
		}
		run.Started()
		return run, cmd
	}
	ready := func(run *Run) bool {
		client := http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return run.DialPreview(ctx) }}, Timeout: time.Second}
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
	first, firstCmd := start()
	if !ready(first) {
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
	second, secondCmd := start()
	defer func() { _ = second.Kill(); _ = secondCmd.Wait(); _ = second.Close() }()
	if !ready(second) {
		t.Fatal("replacement not ready")
	}
	if _, err := first.DialPreview(context.Background()); !errors.Is(err, ErrClosed) {
		t.Fatalf("stale broker handle = %v, want ErrClosed", err)
	}
	t.Log("replacement reached on same numeric port; stale broker handle refused")
}
