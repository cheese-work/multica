//go:build linux

package sandbox

import (
	"context"
	"io"
	"net"
	"net/http"
	"os/exec"
	"testing"
	"time"
)

func TestPreviewCandidateDialPreviewUsesLauncherBroker(t *testing.T) {
	l := bridgeLauncher()
	requireSandbox(t, l)
	ly := newLayout(t)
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
		t.Fatal(err)
	}
	run.Started()
	defer func() {
		_ = run.Kill()
		_ = cmd.Wait()
		_ = run.Close()
	}()
	client := http.Client{
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return run.DialPreview(ctx)
		}},
		Timeout: time.Second,
	}
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		resp, err := client.Get("http://fixture/ready")
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if string(body) == "fixture-ready" {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("DialPreview did not reach the fixture through the launcher broker")
}
