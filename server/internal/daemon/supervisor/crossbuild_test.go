package supervisor

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// The overlap machinery, the handover transaction and the reload request
// handler live in Linux-only files. This proves, per target, that a Darwin or
// Windows build compiles the stub instead, so no overlap can activate there.
func TestOverlapMachineryIsLinuxOnly(t *testing.T) {
	goBin := filepath.Join(runtime.GOROOT(), "bin", "go")
	if _, err := os.Stat(goBin); err != nil {
		var lerr error
		if goBin, lerr = exec.LookPath("go"); lerr != nil {
			t.Skip("NOT RUN: no go tool to list the files of another GOOS")
		}
	}
	linuxOnly := []string{"supervisor_linux.go", "handover_linux.go", "channel_linux.go", "identity_linux.go"}
	for _, goos := range []string{"darwin", "windows"} {
		t.Run(goos, func(t *testing.T) {
			cmd := exec.Command(goBin, "list", "-f", `{{join .GoFiles "\n"}}`, ".")
			cmd.Env = append(os.Environ(), "GOOS="+goos, "GOARCH=amd64", "CGO_ENABLED=0")
			out, err := cmd.Output()
			if err != nil {
				var stderr []byte
				if ee, ok := err.(*exec.ExitError); ok {
					stderr = ee.Stderr
				}
				t.Fatalf("go list for %s: %v: %s", goos, err, stderr)
			}
			files := strings.Fields(string(out))
			for _, f := range linuxOnly {
				if slices.Contains(files, f) {
					t.Errorf("%s build compiles %s: the overlap machinery would be active", goos, f)
				}
			}
			for _, f := range files {
				if strings.HasSuffix(f, "_linux.go") {
					t.Errorf("%s build compiles Linux-only file %s", goos, f)
				}
			}
			if !slices.Contains(files, "supervisor_other.go") {
				t.Errorf("%s build lacks the unsupported-platform stub: %v", goos, files)
			}
		})
	}
}
