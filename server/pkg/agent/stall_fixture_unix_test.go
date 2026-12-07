//go:build unix

package agent

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// stalledChild blocks on a private FIFO until the test releases it. The child
// does not consume its stdin; cleanup also releases children left by failures.
func stalledChild(t *testing.T) (string, string, func()) {
	t.Helper()
	fifo := filepath.Join(t.TempDir(), "stall")
	ready := fifo + ".ready"
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	hold, err := os.OpenFile(fifo, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	release := func() { _ = hold.Close() }
	t.Cleanup(release)
	child := "exec 3<" + shellQuote(fifo) + "; : > " + shellQuote(ready) + "; read -r unused <&3"
	return "sh -c " + shellQuote(child), ready, release
}

func TestStalledChildRelease(t *testing.T) {
	command, ready, release := stalledChild(t)
	cmd := exec.Command("sh", "-c", command)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	waitForTestFile(t, ready)
	select {
	case err := <-done:
		t.Fatalf("child exited before release: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	release()
	select {
	case <-done: // read returns nonzero on EOF, which is expected.
	case <-time.After(5 * time.Second):
		t.Fatal("child did not exit after release")
	}
}
