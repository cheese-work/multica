//go:build linux

package sandbox

import (
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestPreviewCandidateViteHMR(t *testing.T) {
	work := os.Getenv("CHE11626_VITE_FIXTURE")
	if work == "" {
		t.Skip("CHE11626_VITE_FIXTURE not set")
	}
	if !filepath.IsAbs(work) {
		t.Fatal("fixture path must be absolute")
	}
	l := bridgeLauncher()
	requireSandbox(t, l)
	ly := newLayout(t)
	control, err := os.MkdirTemp("/tmp", "preview-vite-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(control) })
	profile, err := newPreviewProfile(previewInputs{declared: true, isolated: true, kind: "http", blockStart: 41560, port: 41567})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/usr/bin/node", filepath.Join(work, "node_modules/vite/bin/vite.js"), "--config", filepath.Join(work, "vite.config.js"))
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	logPath := filepath.Join(ly.root, "vite.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout, cmd.Stderr = logFile, logFile
	t.Cleanup(func() {
		_ = logFile.Close()
		if b, err := os.ReadFile(logPath); err == nil && len(b) > 0 {
			t.Logf("Vite process output: %s", b)
		}
	})
	run, socket, err := l.WrapPreview(cmd, Spec{WorkDir: work, Home: ly.home, TempDir: ly.tmp, NoDaemonAPI: true}, control, profile)
	if err != nil {
		t.Fatal(err)
	}
	defer run.Close()
	if err := cmd.Start(); err != nil {
		run.Started()
		t.Fatal(err)
	}
	run.Started()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	exited := false
	defer func() {
		if !exited {
			_ = run.Kill()
			<-done
		}
	}()
	client := http.Client{Transport: &http.Transport{Dial: func(_, _ string) (net.Conn, error) { return net.Dial("unix", socket) }}, Timeout: time.Second}
	var body []byte
	var lastErr error
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		select {
		case err := <-done:
			exited = true
			t.Fatalf("Vite sandbox process exited before readiness: %v", err)
		default:
		}
		resp, e := client.Get("http://localhost:41567/")
		lastErr = e
		if e == nil {
			body, _ = io.ReadAll(resp.Body)
			resp.Body.Close()
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(string(body), "/@vite/client") {
		t.Fatalf("Vite readiness/HTTP failed: %q; last error: %v", body, lastErr)
	}
	resp, err := client.Get("http://localhost:41567/@vite/client")
	if err != nil {
		t.Fatal(err)
	}
	clientScript, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	match := regexp.MustCompile(`const wsToken = "([^"]+)"`).FindSubmatch(clientScript)
	if len(match) != 2 {
		t.Fatal("Vite client did not provide an HMR token")
	}
	dialer := websocket.Dialer{Subprotocols: []string{"vite-hmr"}, NetDial: func(_, _ string) (net.Conn, error) { return net.Dial("unix", socket) }}
	header := http.Header{"Origin": []string{"http://localhost:41567"}}
	ws, _, err := dialer.Dial("ws://localhost:41567/?token="+string(match[1]), header)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	_ = ws.SetReadDeadline(time.Now().Add(10 * time.Second))
	_, first, err := ws.ReadMessage()
	if err != nil || !strings.Contains(string(first), `"type":"connected"`) {
		t.Fatalf("HMR initial frame %q, %v", first, err)
	}
	path := filepath.Join(work, "main.js")
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer os.WriteFile(path, original, 0644)
	if err := os.WriteFile(path, append(append([]byte{}, original...), []byte("\n// hmr-check\n")...), 0644); err != nil {
		t.Fatal(err)
	}
	for {
		_, msg, e := ws.ReadMessage()
		if e != nil {
			t.Fatalf("HMR update: %v", e)
		}
		if strings.Contains(string(msg), `"type":"update"`) {
			t.Logf("Vite readiness HTTP and HMR update through relay: %s", msg)
			break
		}
	}
}
