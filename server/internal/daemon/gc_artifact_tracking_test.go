package daemon

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestRecognizedPythonMagic(t *testing.T) {
	for _, magic := range [][]byte{
		{0xf3, 0x0d, 0x0d, 0x0a}, // Python 3.13
		{0x2b, 0x0e, 0x0d, 0x0a}, // Python 3.14
	} {
		if !recognizedPythonMagic(magic) {
			t.Errorf("recognizedPythonMagic(% x) = false, want true", magic)
		}
	}
	if recognizedPythonMagic([]byte{0xff, 0x0d, 0x0d, 0x0a}) {
		t.Error("recognizedPythonMagic accepted an unknown Python magic")
	}
}

func TestDefaultGCArtifactPatternsIncludeConditionalLanguageCaches(t *testing.T) {
	patterns := make(map[string]struct{}, len(DefaultGCArtifactPatterns))
	for _, pattern := range DefaultGCArtifactPatterns {
		patterns[pattern] = struct{}{}
	}

	for _, name := range []string{
		"node_modules", ".next", ".turbo",
		".gradle", "build", "target", ".venv", "__pycache__", ".pytest_cache",
	} {
		if _, ok := patterns[name]; !ok {
			t.Errorf("DefaultGCArtifactPatterns missing %q", name)
		}
	}
}

func TestEvaluateArtifactConditionalLanguageCaches(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		candidate string
		setup     func(t *testing.T, root, path string)
		tracked   bool
		wantMatch bool
	}{
		{
			name:      "gradle cache with project marker",
			candidate: ".gradle",
			setup: func(t *testing.T, root, path string) {
				writeFile(t, filepath.Join(root, "build.gradle.kts"), 1)
				writeFile(t, filepath.Join(path, "caches", "payload"), 8)
			},
			wantMatch: true,
		},
		{
			name:      "build output with project marker",
			candidate: "build",
			setup: func(t *testing.T, root, path string) {
				writeFile(t, filepath.Join(root, "build.gradle"), 1)
				writeFile(t, filepath.Join(path, "classes", "Main.class"), 8)
			},
			wantMatch: true,
		},
		{
			name:      "rust target with manifest",
			candidate: "target",
			setup: func(t *testing.T, root, path string) {
				writeFile(t, filepath.Join(root, "Cargo.toml"), 1)
				writeFile(t, filepath.Join(path, "debug", "artifact"), 8)
			},
			wantMatch: true,
		},
		{
			name:      "venv with regular marker",
			candidate: ".venv",
			setup: func(t *testing.T, root, path string) {
				writeFile(t, filepath.Join(path, "pyvenv.cfg"), 1)
				writeFile(t, filepath.Join(path, "bin", "python"), 8)
			},
			wantMatch: true,
		},
		{
			name:      "python bytecode cache",
			candidate: "__pycache__",
			setup: func(t *testing.T, root, path string) {
				if err := os.MkdirAll(path, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(path, "module.pyc"), []byte{0xa7, 0x0d, 0x0d, 0x0a, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0}, 0o644); err != nil {
					t.Fatal(err)
				}
			},
			wantMatch: true,
		},
		{
			name:      "pytest cache signatures",
			candidate: ".pytest_cache",
			setup: func(t *testing.T, root, path string) {
				if err := os.MkdirAll(path, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(path, "CACHEDIR.TAG"), []byte("Signature: 8a477f597d28d172789f06886806bc55\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(path, "README.md"), []byte("pytest cache directory\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			wantMatch: true,
		},
		{
			name:      "generic build directory has no project marker",
			candidate: "build",
			setup: func(t *testing.T, root, path string) {
				writeFile(t, filepath.Join(path, "source.c"), 8)
			},
			wantMatch: false,
		},
		{
			name:      "tracked rust target is retained",
			candidate: "target",
			setup: func(t *testing.T, root, path string) {
				writeFile(t, filepath.Join(root, "Cargo.toml"), 1)
				writeFile(t, filepath.Join(path, "source.c"), 8)
			},
			tracked:   true,
			wantMatch: false,
		},
		{
			name:      "venv without marker is retained",
			candidate: ".venv",
			setup: func(t *testing.T, root, path string) {
				writeFile(t, filepath.Join(path, "bin", "python"), 8)
			},
			wantMatch: false,
		},
		{
			name:      "nonignored target is retained",
			candidate: "target",
			setup: func(t *testing.T, root, path string) {
				writeFile(t, filepath.Join(root, "Cargo.toml"), 1)
				writeFile(t, filepath.Join(path, "debug", "artifact"), 8)
				if err := os.WriteFile(filepath.Join(root, ".gitignore"), nil, 0o644); err != nil {
					t.Fatal(err)
				}
			},
			wantMatch: false,
		},
		{
			name:      "python cache with foreign entry is retained",
			candidate: "__pycache__",
			setup: func(t *testing.T, root, path string) {
				if err := os.MkdirAll(path, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(path, "module.pyc"), []byte{0xa7, 0x0d, 0x0d, 0x0a, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0}, 0o644); err != nil {
					t.Fatal(err)
				}
				writeFile(t, filepath.Join(path, "notes.txt"), 1)
			},
			wantMatch: false,
		},
		{
			name:      "pytest cache with invalid tag is retained",
			candidate: ".pytest_cache",
			setup: func(t *testing.T, root, path string) {
				if err := os.MkdirAll(path, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(path, "CACHEDIR.TAG"), []byte("foreign cache\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(path, "README.md"), []byte("pytest cache directory\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			wantMatch: false,
		},
		{
			name:      "pytest cache with foreign entry is retained",
			candidate: ".pytest_cache",
			setup: func(t *testing.T, root, path string) {
				if err := os.MkdirAll(path, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(path, "CACHEDIR.TAG"), []byte("Signature: 8a477f597d28d172789f06886806bc55\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(path, "README.md"), []byte("pytest cache directory\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				writeFile(t, filepath.Join(path, "notes.txt"), 1)
			},
			wantMatch: false,
		},
		{
			name:      "nested checkout is retained",
			candidate: "target",
			setup: func(t *testing.T, root, path string) {
				writeFile(t, filepath.Join(root, "Cargo.toml"), 1)
				runGitForGC(t, root, "add", "Cargo.toml")
				if err := os.MkdirAll(path, 0o755); err != nil {
					t.Fatal(err)
				}
				runGitForGC(t, path, "init")
				writeFile(t, filepath.Join(path, "debug", "artifact"), 8)
			},
			wantMatch: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			repo := filepath.Join(root, "workdir")
			if err := os.MkdirAll(repo, 0o755); err != nil {
				t.Fatal(err)
			}
			runGitForGC(t, repo, "init")
			ignore := []byte(".gradle/\nbuild/\ntarget/\n.venv/\n__pycache__/\n.pytest_cache/\n")
			if err := os.WriteFile(filepath.Join(repo, ".gitignore"), ignore, 0o644); err != nil {
				t.Fatal(err)
			}
			candidate := filepath.Join(repo, tt.candidate)
			tt.setup(t, repo, candidate)
			if tt.tracked {
				runGitForGC(t, repo, "add", "-f", "--", ":(literal)"+tt.candidate)
			}

			matcher := newArtifactMatcher([]string{tt.candidate}, nil)
			// evaluateArtifact takes the task root; basename patterns match only
			// below its workdir/ (upstream v0.15.0).
			_, eligible, err := evaluateArtifact(context.Background(), root, candidate, matcher)
			if err != nil {
				t.Fatalf("evaluateArtifact: %v", err)
			}
			if eligible != tt.wantMatch {
				t.Fatalf("eligible = %v, want %v", eligible, tt.wantMatch)
			}
		})
	}
}

func TestConditionalArtifactBytesMatchCleanup(t *testing.T) {
	t.Parallel()

	makeRepo := func(t *testing.T, root string) string {
		repo := filepath.Join(root, "workdir")
		if err := os.MkdirAll(repo, 0o755); err != nil {
			t.Fatal(err)
		}
		runGitForGC(t, repo, "init")
		if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("target/\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(repo, "Cargo.toml"), 1)
		writeFile(t, filepath.Join(repo, "target", "debug", "artifact"), 100)
		return repo
	}

	cleanupRoot := t.TempDir()
	makeRepo(t, cleanupRoot)
	d := newGCTestDaemon(t, http.NewServeMux())
	removed, reclaimed, _ := d.cleanTaskArtifacts(context.Background(), cleanupRoot, []string{"target"})
	if removed != 1 || reclaimed != 100 {
		t.Fatalf("cleanup removed=%d bytes=%d, want 1 directory and 100 bytes", removed, reclaimed)
	}

	usageRepo := makeRepo(t, t.TempDir())
	_, artifactBytes := taskSize(filepath.Dir(usageRepo), newArtifactMatcher([]string{"target"}, nil))
	if artifactBytes != reclaimed {
		t.Fatalf("disk usage artifact bytes=%d, cleanup reclaimed=%d", artifactBytes, reclaimed)
	}
}

func TestIneligibleLanguageDirectoryIsNotTraversedByCleanupOrDiskUsage(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "workdir")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitForGC(t, repo, "init")
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("build/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(repo, "build", "source.c"), 8)
	writeFile(t, filepath.Join(repo, "build", "node_modules", "nested-cache"), 16)

	patterns := []string{"build", "node_modules"}
	d := newGCTestDaemon(t, http.NewServeMux())
	removed, reclaimed, _ := d.cleanTaskArtifacts(context.Background(), repo, patterns)
	if removed != 0 || reclaimed != 0 {
		t.Fatalf("cleanup removed=%d bytes=%d below an ineligible source directory", removed, reclaimed)
	}
	totalBytes, artifactBytes := taskSize(repo, newArtifactMatcher(patterns, nil))
	if artifactBytes != 0 {
		t.Fatalf("disk usage counted %d bytes below an ineligible source directory", artifactBytes)
	}
	if wantTotal := dirSize(repo); totalBytes != wantTotal {
		t.Fatalf("disk usage total bytes=%d, want all retained source bytes %d", totalBytes, wantTotal)
	}
}

func TestExplicitLanguagePatternStillRequiresConditionalEvidence(t *testing.T) {
	t.Setenv("MULTICA_GC_ARTIFACT_PATTERNS", "build")
	root := t.TempDir()
	repo := filepath.Join(root, "workdir")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitForGC(t, repo, "init")
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("build/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(repo, "build", "source.c"), 8)

	_, eligible, err := evaluateArtifact(context.Background(), repo, filepath.Join(repo, "build"), newArtifactMatcher(ArtifactPatternsFromEnv(), nil))
	if err != nil {
		t.Fatalf("evaluateArtifact: %v", err)
	}
	if eligible {
		t.Fatal("explicitly configured build pattern was eligible without Gradle project evidence")
	}
}

func TestCleanTaskArtifacts_PreservesCheckoutBoundaries(t *testing.T) {
	t.Parallel()

	for _, layout := range []string{"clone", "linked worktree"} {
		for _, location := range []struct {
			name  string
			repo  string
			outer bool
		}{
			{name: "matched root", repo: "workdir/target"},
			{name: "nested checkout", repo: "workdir/node_modules/dependency"},
			{name: "nested checkout inside another repo", repo: "workdir/outer/node_modules/dependency", outer: true},
		} {
			t.Run(layout+"/"+location.name, func(t *testing.T) {
				d := newGCTestDaemon(t, http.NewServeMux())
				root := t.TempDir()
				repo := filepath.Join(root, filepath.FromSlash(location.repo))
				if location.outer {
					outer := filepath.Join(root, "workdir", "outer")
					if err := os.MkdirAll(outer, 0o755); err != nil {
						t.Fatal(err)
					}
					runGitForGC(t, outer, "init")
				}
				source := repo
				if layout == "linked worktree" {
					source = t.TempDir()
				}
				file := filepath.Join(source, "src", "main.go")
				if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, []byte("tracked source"), 0o644); err != nil {
					t.Fatal(err)
				}
				runGitForGC(t, source, "init")
				runGitForGC(t, source, "add", "src/main.go")
				runGitForGC(t, source, "-c", "commit.gpgsign=false", "commit", "-m", "tracked source")
				if layout == "linked worktree" {
					runGitForGC(t, source, "worktree", "add", "--detach", repo)
				}
				writeFile(t, filepath.Join(root, "workdir", ".turbo", "cache"), 8)

				removed, bytes, perPattern := d.cleanTaskArtifacts(context.Background(), root, []string{"target", "node_modules", ".turbo"})
				if removed != 1 || bytes != 8 || perPattern[".turbo"] != 1 {
					t.Fatalf("removed=%d bytes=%d patterns=%v, want only the unrelated cache removed", removed, bytes, perPattern)
				}
				if got, err := os.ReadFile(filepath.Join(repo, "src", "main.go")); err != nil || string(got) != "tracked source" {
					t.Fatalf("checkout source was removed: data=%q err=%v", got, err)
				}
				if _, err := os.Lstat(filepath.Join(repo, ".git")); err != nil {
					t.Fatalf("checkout metadata was removed: %v", err)
				}
			})
		}
	}
}

func TestCleanTaskArtifacts_UsesLiteralTrackedPaths(t *testing.T) {
	t.Parallel()

	for _, prefix := range []string{":(top)fixture", ":(exclude)fixture", "dist[1]", "star*fixture"} {
		t.Run(prefix, func(t *testing.T) {
			if runtime.GOOS == "windows" && strings.ContainsAny(prefix, ":*") {
				t.Skip("the fixture name is not valid on Windows")
			}
			d := newGCTestDaemon(t, http.NewServeMux())
			root := t.TempDir()
			repo := filepath.Join(root, "workdir", "repo")
			rel := filepath.Join(prefix, ".next", "server", "page.js")
			tracked := filepath.Join(repo, rel)
			if err := os.MkdirAll(filepath.Dir(tracked), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(tracked, []byte("tracked output"), 0o644); err != nil {
				t.Fatal(err)
			}
			runGitForGC(t, repo, "init")
			runGitForGC(t, repo, "add", "--", ":(literal)"+filepath.ToSlash(rel))
			writeFile(t, filepath.Join(repo, "node_modules", "cache"), 8)

			removed, bytes, perPattern := d.cleanTaskArtifacts(context.Background(), root, []string{".next", "node_modules"})
			if removed != 1 || bytes != 8 || perPattern["node_modules"] != 1 {
				t.Fatalf("removed=%d bytes=%d patterns=%v, want only untracked node_modules removed", removed, bytes, perPattern)
			}
			if got, err := os.ReadFile(tracked); err != nil || string(got) != "tracked output" {
				t.Fatalf("literal tracked path was removed: data=%q err=%v", got, err)
			}
		})
	}
}

func TestCleanTaskArtifacts_PreservesInvalidGitMetadata(t *testing.T) {
	t.Parallel()

	d := newGCTestDaemon(t, http.NewServeMux())
	root := t.TempDir()
	repo := filepath.Join(root, "workdir", "repo")
	writeFile(t, filepath.Join(repo, ".next", "cache"), 8)
	if err := os.WriteFile(filepath.Join(repo, ".git"), []byte("gitdir: missing"), 0o644); err != nil {
		t.Fatal(err)
	}
	if removed, _, _ := d.cleanTaskArtifacts(context.Background(), root, []string{".next"}); removed != 0 {
		t.Fatalf("removed=%d, want fail-closed retention", removed)
	}
}

func TestCleanTaskArtifacts_CancellationPreservesArtifacts(t *testing.T) {
	t.Parallel()

	d := newGCTestDaemon(t, http.NewServeMux())
	root := t.TempDir()
	artifact := filepath.Join(root, "workdir", "node_modules", "cache")
	writeFile(t, artifact, 8)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if removed, _, _ := d.cleanTaskArtifacts(ctx, root, []string{"node_modules"}); removed != 0 {
		t.Fatalf("removed=%d after cancellation, want 0", removed)
	}
	if _, err := os.Stat(artifact); err != nil {
		t.Fatalf("cancelled cleanup removed artifact: %v", err)
	}
}

func TestCleanTaskArtifacts_DebugLogsRetainedBytes(t *testing.T) {
	t.Parallel()

	d := newGCTestDaemon(t, http.NewServeMux())
	var logs bytes.Buffer
	d.logger = slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	root := t.TempDir()
	repo := filepath.Join(root, "workdir", "repo")
	writeFile(t, filepath.Join(repo, ".next", "tracked"), 8)
	writeFile(t, filepath.Join(repo, ".next", "cache"), 16)
	runGitForGC(t, repo, "init")
	runGitForGC(t, repo, "add", ".next/tracked")
	if removed, _, _ := d.cleanTaskArtifacts(context.Background(), root, []string{".next"}); removed != 0 {
		t.Fatalf("removed=%d, want tracked directory retained", removed)
	}
	if log := logs.String(); !strings.Contains(log, `"level":"DEBUG"`) || !strings.Contains(log, `"retained_bytes":24`) {
		t.Fatalf("missing debug retention byte count: %s", log)
	}
}
