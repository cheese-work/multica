//go:build linux

package sandbox

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// An owned same-UID decoy binds the old pathname pattern before launch. A
// deliberate pathname dial proves the detector works; the consumer must use
// only DialPreview and leave the decoy count unchanged.
func TestPreviewCandidateSocketSubstitution(t *testing.T) {
	l := bridgeLauncher()
	requireSandbox(t, l)
	ly := newLayout(t)
	control, err := os.MkdirTemp("/tmp", "preview-substitution-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(control) })
	path := filepath.Join(control, "relay.sock")
	decoy, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = io.WriteString(w, "decoy")
	})}
	go func() { _ = srv.Serve(decoy) }()
	t.Cleanup(func() { _ = srv.Close() })

	// Negative control: a pathname-routed consumer is detected by the decoy.
	controlClient := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", path)
	}}, Timeout: time.Second}
	resp, err := controlClient.Get("http://fixture/ready")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || string(body) != "decoy" || requests.Load() != 1 {
		t.Fatalf("pathname negative control = %q, requests=%d, err=%v", body, requests.Load(), err)
	}

	profile, err := newPreviewProfile(previewInputs{declared: true, isolated: true, kind: "http", blockStart: 41560, port: 41567})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bridgeMount, "__preview-fixture")
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	run, err := l.WrapPreview(cmd, Spec{WorkDir: ly.work, Home: ly.home, TempDir: ly.tmp, NoDaemonAPI: true}, profile)
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		run.Started()
		_ = run.Close()
		t.Fatal(err)
	}
	run.Started()
	defer func() { _ = run.Kill(); _ = cmd.Wait(); _ = run.Close() }()
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return run.DialPreview(ctx)
	}}, Timeout: time.Second}
	ready := false
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		resp, err := client.Get("http://fixture/ready")
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if string(body) == "fixture-ready" {
				ready = true
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !ready {
		t.Fatal("DialPreview did not reach the fixture")
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("pathname decoy received %d requests after negative control, want 1", got)
	}
}
