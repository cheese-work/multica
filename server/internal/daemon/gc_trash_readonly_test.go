package daemon

import (
	"archive/zip"
	"bytes"
	"context"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// makeReadOnlyModcacheTree builds a tree shaped like a Go module cache
// (`go mod download` without -modcacherw): every directory 0555, every file
// 0444. A plain os.RemoveAll fails on it with EACCES.
//
// beforeLock runs after the tree is built and before it is made read-only, for
// fixtures (such as a symlink) that cannot be created inside a locked directory.
func makeReadOnlyModcacheTree(t *testing.T, root string, beforeLock ...func()) {
	t.Helper()
	dirs := []string{
		filepath.Join(root, "pkg", "mod", "example.com", "dep@v1.0.0", "sub"),
		filepath.Join(root, "pkg", "mod", "example.com", "dep@v1.0.0", "deeper", "still"),
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{
		filepath.Join(dirs[0], "a.go"),
		filepath.Join(dirs[1], "b.go"),
		filepath.Join(root, "pkg", "mod", "example.com", "dep@v1.0.0", "go.mod"),
	} {
		if err := os.WriteFile(f, []byte("package x\n"), 0o444); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range beforeLock {
		f()
	}
	lockTree(t, root, 0o555)
	t.Cleanup(func() { unlockTree(root) })
}

func lockTree(t *testing.T, root string, dirMode fs.FileMode) {
	t.Helper()
	var dirs []string
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			dirs = append(dirs, p)
		}
		return nil
	})
	for i := len(dirs) - 1; i >= 0; i-- { // children first, so the walk stays readable
		if err := os.Chmod(dirs[i], dirMode); err != nil {
			t.Fatal(err)
		}
	}
}

func unlockTree(root string) {
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if d != nil && d.IsDir() {
			_ = os.Chmod(p, 0o755)
		}
		return nil
	})
}

func skipIfRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permission checks")
	}
}

func TestRemoveTreeLinkSafe_ReadOnlyModcacheTree(t *testing.T) {
	skipIfRoot(t)
	base := t.TempDir()
	victim := filepath.Join(base, "victim")
	makeReadOnlyModcacheTree(t, victim)

	// Sanity: the fixture really defeats os.RemoveAll, so a pass below proves
	// the chmod retry rather than an easy fixture.
	probe := filepath.Join(base, "probe")
	makeReadOnlyModcacheTree(t, probe)
	if err := os.RemoveAll(probe); err == nil {
		t.Fatal("fixture too weak: os.RemoveAll succeeded on a 0555 tree")
	}

	if err := removeTreeLinkSafe(victim); err != nil {
		t.Fatalf("removeTreeLinkSafe: %v", err)
	}
	if _, err := os.Lstat(victim); !os.IsNotExist(err) {
		t.Fatalf("victim still present: %v", err)
	}
}

func TestRemoveTreeLinkSafe_ChmodRetryDoesNotFollowSymlinks(t *testing.T) {
	skipIfRoot(t)
	base := t.TempDir()
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(filepath.Join(outside, "inner"), 0o755); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(outside, "inner", "keep.txt")
	if err := os.WriteFile(keep, []byte("keep"), 0o444); err != nil {
		t.Fatal(err)
	}
	lockTree(t, outside, 0o555)
	t.Cleanup(func() { unlockTree(outside) })

	victim := filepath.Join(base, "victim")
	// The link sits in a directory the daemon must chmod: removal has to unlink
	// it, never chmod or descend through it. It is created before the tree is
	// locked, because a 0555 directory refuses new entries.
	makeReadOnlyModcacheTree(t, victim, func() {
		if err := os.Symlink(outside, filepath.Join(victim, "pkg", "mod", "link-out")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
	})
	if fi, err := os.Stat(filepath.Join(victim, "pkg", "mod")); err != nil || fi.Mode().Perm() != 0o555 {
		t.Fatalf("fixture directory not locked: %v %v", fi, err)
	}
	if err := removeTreeLinkSafe(victim); err != nil {
		t.Fatalf("removeTreeLinkSafe: %v", err)
	}
	if _, err := os.Lstat(victim); !os.IsNotExist(err) {
		t.Fatalf("victim still present: %v", err)
	}
	if b, err := os.ReadFile(keep); err != nil || string(b) != "keep" {
		t.Fatalf("outside target damaged: %q %v", b, err)
	}
	for _, p := range []string{outside, filepath.Join(outside, "inner")} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o555 {
			t.Fatalf("outside dir %s mode changed to %v (chmod followed a symlink)", p, fi.Mode().Perm())
		}
	}
}

func TestTrashManagerDrainOnce_ReadOnlyTreeConverges(t *testing.T) {
	skipIfRoot(t)
	root := t.TempDir()
	tm := newTrashManager(root, slog.Default())
	trash := tm.trashDir()
	if err := os.MkdirAll(trash, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"gc-trash-1-aa-one", "gc-trash-2-bb-two"} {
		makeReadOnlyModcacheTree(t, filepath.Join(trash, name))
	}
	removed, failed := tm.DrainOnce(context.Background())
	if removed != 2 || failed != 0 {
		t.Fatalf("DrainOnce removed=%d failed=%d, want 2/0", removed, failed)
	}
	if count, _ := tm.Stats(); count != 0 {
		t.Fatalf("trash still holds %d entries", count)
	}
}

func TestTrashManagerEnqueue_ReadOnlyTreeDrains(t *testing.T) {
	skipIfRoot(t)
	root := t.TempDir()
	tm := newTrashManager(root, slog.Default())
	target := filepath.Join(root, "ws", "task")
	makeReadOnlyModcacheTree(t, filepath.Join(target, "home", "go"))
	if _, err := tm.Enqueue(target); err != nil {
		t.Fatal(err)
	}
	removed, failed := tm.DrainOnce(context.Background())
	if removed != 1 || failed != 0 {
		t.Fatalf("DrainOnce removed=%d failed=%d, want 1/0", removed, failed)
	}
}

// writeFileModuleProxy lays out a minimal GOPROXY=file:// tree serving
// example.com/dep v1.0.0 (two packages, so the cache has nested directories).
func writeFileModuleProxy(t *testing.T, dir string) {
	t.Helper()
	v := filepath.Join(dir, "example.com", "dep", "@v")
	if err := os.MkdirAll(v, 0o755); err != nil {
		t.Fatal(err)
	}
	gomod := "module example.com/dep\n\ngo 1.22\n"
	files := map[string]string{
		"example.com/dep@v1.0.0/go.mod":          gomod,
		"example.com/dep@v1.0.0/dep.go":          "package dep\n",
		"example.com/dep@v1.0.0/sub/deeper/d.go": "package deeper\n",
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(body))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string][]byte{
		"list":        []byte("v1.0.0\n"),
		"v1.0.0.info": []byte(`{"Version":"v1.0.0","Time":"2024-01-01T00:00:00Z"}`),
		"v1.0.0.mod":  []byte(gomod),
		"v1.0.0.zip":  buf.Bytes(),
	} {
		if err := os.WriteFile(filepath.Join(v, name), body, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// Real-path check: a module cache written by the actual Go toolchain (no
// -modcacherw) must be removed by DrainOnce with failed=0, and a symlink to an
// outside directory inside that tree must leave its target untouched.
func TestTrashManagerDrainOnce_RealGoModDownloadTree(t *testing.T) {
	skipIfRoot(t)
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go toolchain not on PATH")
	}
	proxy := t.TempDir()
	writeFileModuleProxy(t, proxy)

	root := t.TempDir()
	tm := newTrashManager(root, slog.Default())
	task := filepath.Join(root, "ws", "task")
	home := filepath.Join(task, "home")
	modcache := filepath.Join(home, "go", "pkg", "mod")
	proj := filepath.Join(task, "proj")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, "go.mod"), []byte("module probe\n\ngo 1.22\n\nrequire example.com/dep v1.0.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "precious"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(goBin, "mod", "download", "example.com/dep")
	cmd.Dir = proj
	cmd.Env = append(os.Environ(),
		"HOME="+home, "GOPATH="+filepath.Join(home, "go"), "GOMODCACHE="+modcache,
		"GOFLAGS=-mod=mod", "GOPROXY=file://"+proxy, "GOSUMDB=off", "GONOSUMDB=*", "GOTOOLCHAIN=local", "GOWORK=off",
	)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("offline go mod download failed: %v\n%s", err, b)
	}
	t.Cleanup(func() { unlockTree(task) })

	fi, err := os.Stat(filepath.Join(modcache, "example.com", "dep@v1.0.0", "sub", "deeper"))
	if err != nil {
		t.Fatalf("module not extracted: %v", err)
	}
	if fi.Mode().Perm()&0o200 != 0 {
		t.Fatalf("fixture not read-only (mode %v): not the real failure shape", fi.Mode().Perm())
	}
	if err := os.Symlink(outside, filepath.Join(home, "go", "link-out")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	if _, err := tm.Enqueue(task); err != nil {
		t.Fatal(err)
	}
	removed, failed := tm.DrainOnce(context.Background())
	if removed != 1 || failed != 0 {
		t.Fatalf("DrainOnce removed=%d failed=%d, want 1/0", removed, failed)
	}
	if b, err := os.ReadFile(filepath.Join(outside, "precious")); err != nil || string(b) != "keep" {
		t.Fatalf("outside target damaged: %q %v", b, err)
	}
}

// cleanManagedTaskArtifacts is the GC path for completed and idle tasks. It
// must delete a read-only sandbox module cache and account for its bytes; a
// bare os.RemoveAll fails here with EACCES and the cache stays for good.
func TestCleanManagedTaskArtifacts_ReadOnlyHomeGoCache(t *testing.T) {
	skipIfRoot(t)
	d := newGCTestDaemon(t, http.NewServeMux())
	taskDir := t.TempDir()
	goDir := filepath.Join(taskDir, "home", "go")
	makeReadOnlyModcacheTree(t, goDir)
	writeFile(t, filepath.Join(taskDir, "home", ".claude", "settings.json"), 16)
	writeFile(t, filepath.Join(taskDir, "workdir", "repo", "main.go"), 16)
	want := dirSize(goDir)
	if want == 0 {
		t.Fatal("fixture has no bytes")
	}

	removed, bytes, perPattern := d.cleanManagedTaskArtifacts(taskDir)
	if removed != 1 || bytes != want {
		t.Fatalf("removed=%d bytes=%d, want 1/%d (perPattern=%v)", removed, bytes, want, perPattern)
	}
	if perPattern[managedArtifactPatternPrefix+"home/go"] != 1 {
		t.Fatalf("perPattern=%v, want home/go counted once", perPattern)
	}
	assertGone(t, taskDir, "home/go")
	assertKept(t, taskDir, "home/.claude/settings.json", "workdir/repo/main.go")
}
