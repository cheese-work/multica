//go:build linux

package sandbox

import (
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// An owned same-UID decoy replaces only the task's relay pathname. A consumer
// must not treat the substituted socket as the original generation.
func TestPreviewCandidateSocketSubstitution(t *testing.T) {
	l := bridgeLauncher()
	requireSandbox(t, l)
	ly := newLayout(t)
	control, err := os.MkdirTemp("/tmp", "preview-substitution-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(control) })
	profile, err := newPreviewProfile(previewInputs{declared: true, isolated: true, kind: "http", blockStart: 41560, port: 41567})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bridgeMount, "__preview-fixture")
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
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
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, Dial: func(_, _ string) (net.Conn, error) { return net.Dial("unix", socket) }}, Timeout: time.Second}
	ready := false
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		resp, e := client.Get("http://fixture/ready")
		if e == nil {
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if string(b) == "fixture-ready" {
				ready = true
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !ready {
		t.Fatal("original relay did not become ready")
	}
	if err := os.Remove(socket); err != nil {
		t.Fatal(err)
	}
	decoy, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer decoy.Close()
	requests := make(chan struct{}, 1)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { requests <- struct{}{}; _, _ = w.Write([]byte("decoy")) })}
	defer srv.Close()
	go srv.Serve(decoy)
	resp, err := client.Get("http://fixture/ready")
	if err == nil {
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if strings.Contains(string(b), "decoy") {
			t.Error("consumer accepted substituted relay response")
		}
	}
	select {
	case <-requests:
		t.Error("substituted socket received consumer request")
	default:
	}
}
