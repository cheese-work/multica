package agent

import (
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// The cwd is part of Claude's system prompt, so a per-task cwd changes every
// byte after it and defeats the prompt cache. wrapStableCwd must make the
// child see the same cwd for different task dirs.
func TestWrapStableCwdShowsSameCwdForDifferentTaskDirs(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("bubblewrap is Linux-only")
	}
	if err := exec.Command("bwrap", "--dev-bind", "/", "/", "true").Run(); err != nil {
		t.Skipf("bwrap unusable here: %v", err)
	}
	root := t.TempDir()
	stable := filepath.Join(root, "stable")
	if err := os.Mkdir(stable, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, task := range []string{"task-a", "task-b"} {
		real := filepath.Join(root, task)
		if err := os.Mkdir(real, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(real, task+".marker"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("sh", "-c", "pwd -P; ls")
		cmd.Dir = real
		if err := wrapStableCwd(cmd, real, stable); err != nil {
			t.Fatalf("%s: wrap: %v", task, err)
		}
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s: run: %v", task, err)
		}
		want := stable + "\n" + task + ".marker\n"
		if string(out) != want {
			t.Errorf("%s: output %q, want %q", task, out, want)
		}
	}
	if entries, _ := os.ReadDir(stable); len(entries) != 0 {
		t.Errorf("host mount point must stay empty, has %d entries", len(entries))
	}
}

// Two Claude tasks on different issues share StableCwd under bwrap, while each
// task sees only its own workdir and gets its own isolated session (even with
// WarmPool enabled).
func TestClaudeExecuteStableCwdIsolatesWorkdirAndSessionAcrossIssues(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("bubblewrap is Linux-only")
	}
	if err := exec.Command("bwrap", "--dev-bind", "/", "/", "true").Run(); err != nil {
		t.Skipf("bwrap unusable here: %v", err)
	}

	root := t.TempDir()
	stable := filepath.Join(root, "stable")
	if err := os.Mkdir(stable, 0o755); err != nil {
		t.Fatal(err)
	}
	fakeClaude := filepath.Join(root, "claude")
	// Fake stream-json claude that reports pwd -P and ls inside its session_id
	// and result text, using a per-task marker file to mint distinct sessions.
	script := `#!/bin/sh
cwd="$(pwd -P)"
files="$(ls | tr '\n' ',')"
sid="sess-${files%%,*}"
IFS= read -r _
printf '{"type":"system","session_id":"%s"}\n' "$sid"
printf '{"type":"result","subtype":"success","is_error":false,"session_id":"%s","result":"%s|%s"}\n' "$sid" "$cwd" "$files"
`
	writeTestExecutable(t, fakeClaude, []byte(script))

	pool := NewWarmSessionPool(WarmSessionPoolConfig{IdleTTL: time.Minute, MaxIdle: 4})
	defer pool.Close()

	backend, err := New("claude", Config{
		ExecutablePath: fakeClaude,
		WarmPool:       pool,
		Logger:         slog.Default(),
	})
	if err != nil {
		t.Fatalf("new claude backend: %v", err)
	}

	runTask := func(issue string) Result {
		workDir := filepath.Join(root, issue)
		if err := os.Mkdir(workDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workDir, issue+".marker"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		sess, err := backend.Execute(ctx, "hello "+issue, ExecOptions{
			Cwd:       workDir,
			StableCwd: stable,
			Timeout:   5 * time.Second,
		})
		if err != nil {
			t.Fatalf("%s: execute: %v", issue, err)
		}
		go func() {
			for range sess.Messages {
			}
		}()
		select {
		case res := <-sess.Result:
			if res.Error != "" {
				t.Fatalf("%s: unexpected error: %s", issue, res.Error)
			}
			return res
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: timeout waiting for result", issue)
		}
		return Result{}
	}

	resA := runTask("issue-a")
	resB := runTask("issue-b")

	if resA.Output != stable+"|issue-a.marker," {
		t.Errorf("issue-a output = %q, want %q", resA.Output, stable+"|issue-a.marker,")
	}
	if resB.Output != stable+"|issue-b.marker," {
		t.Errorf("issue-b output = %q, want %q", resB.Output, stable+"|issue-b.marker,")
	}
	if resA.SessionID != "sess-issue-a.marker" || resB.SessionID != "sess-issue-b.marker" || resA.SessionID == resB.SessionID {
		t.Errorf("sessions not isolated: A=%q B=%q", resA.SessionID, resB.SessionID)
	}
}

func TestWrapStableCwdMissingBwrapErrors(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	err := wrapStableCwd(exec.Command("true"), "/a", "/b")
	if err == nil || !strings.Contains(err.Error(), "bwrap") {
		t.Fatalf("want bwrap lookup error, got %v", err)
	}
}
