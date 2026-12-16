package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const managedArtifactPatternPrefix = "managed:"

// artifactMatcher combines operator-configured basename matches with exact
// daemon-managed paths. Exact paths take precedence so a broad basename such
// as .sandbox-bin cannot double-count a managed directory.
type artifactMatcher struct {
	basenames      map[string]struct{}
	exactPaths     map[string]string
	exactLeafNames map[string]struct{}
}

func newArtifactMatcher(patterns, managedSubpaths []string) artifactMatcher {
	m := artifactMatcher{
		basenames:      buildPatternSet(patterns),
		exactPaths:     make(map[string]string, len(managedSubpaths)),
		exactLeafNames: make(map[string]struct{}, len(managedSubpaths)),
	}
	for _, subpath := range managedSubpaths {
		cleaned, ok := safeRelativePath(subpath)
		if !ok {
			continue
		}
		display := filepath.ToSlash(cleaned)
		m.exactPaths[cleaned] = managedArtifactPatternPrefix + display
		m.exactLeafNames[filepath.Base(cleaned)] = struct{}{}
	}
	return m
}

func (m artifactMatcher) matchDirectory(absRoot, path string, entry os.DirEntry) (string, bool) {
	_, exactCandidate := m.exactLeafNames[entry.Name()]
	_, basenameMatch := m.basenames[entry.Name()]
	if !exactCandidate && !basenameMatch {
		return "", false
	}

	// Rel and containment validation are only needed for a directory whose
	// leaf could actually match. Most workdir entries avoid this path entirely.
	rel, err := filepath.Rel(absRoot, path)
	if err != nil {
		return "", false
	}
	rel, ok := safeRelativePath(rel)
	if !ok {
		return "", false
	}
	if label, ok := m.exactPaths[rel]; ok {
		return label, true
	}
	// Basename artifact patterns (node_modules, target, .cache, etc.) apply
	// only beneath workdir/. Daemon-owned sibling subtrees such as output/,
	// logs/, codex-home/, and hermes-home/ are cleaned exclusively through
	// exact managed subpaths so deliverables and runtime state are never hit.
	if basenameMatch && isBelowWorkdir(rel) {
		return entry.Name(), true
	}
	return "", false
}

// evaluateArtifact applies the same eligibility policy to GC deletion and
// disk-usage accounting. A basename match alone is never sufficient for the
// language caches whose names can also occur in source trees.
func evaluateArtifact(ctx context.Context, taskRoot, path string, matcher artifactMatcher) (string, bool, error) {
	if ctx.Err() != nil {
		return "", false, context.Cause(ctx)
	}
	absRoot, err := filepath.Abs(taskRoot)
	if err != nil {
		return "", false, err
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", false, err
	}
	if !isPathWithin(absRoot, absPath) {
		return "", false, errors.New("artifact path escapes task root")
	}
	info, err := os.Lstat(absPath)
	if err != nil {
		return "", false, err
	}
	if info.Mode()&linkedDirModes != 0 || !info.IsDir() {
		return "", false, nil
	}
	entry := fileInfoDirEntry{FileInfo: info}
	label, matched := matcher.matchDirectory(absRoot, absPath, entry)
	if !matched {
		return "", false, nil
	}
	rel, err := filepath.Rel(absRoot, absPath)
	if err != nil {
		return "", false, err
	}
	if _, managed := matcher.exactPaths[rel]; managed {
		return label, true, nil
	}
	preserve, err := artifactDirectoryNeedsPreservation(ctx, absRoot, absPath)
	if err != nil || preserve {
		return label, false, err
	}

	switch info.Name() {
	case ".gradle", "build", "target", ".venv", "__pycache__", ".pytest_cache":
		eligible, err := conditionalLanguageArtifactEligible(ctx, absRoot, absPath, info.Name())
		return label, eligible, err
	default:
		return label, true, nil
	}
}

// fileInfoDirEntry adapts a single Lstat result so evaluateArtifact can reuse
// the walker's basename/exact-path matcher without a second filesystem walk.
type fileInfoDirEntry struct{ os.FileInfo }

func (e fileInfoDirEntry) Name() string               { return e.FileInfo.Name() }
func (e fileInfoDirEntry) IsDir() bool                { return e.FileInfo.IsDir() }
func (e fileInfoDirEntry) Type() os.FileMode          { return e.FileInfo.Mode().Type() }
func (e fileInfoDirEntry) Info() (os.FileInfo, error) { return e.FileInfo, nil }
func isBelowWorkdir(rel string) bool {
	return strings.HasPrefix(rel, "workdir"+string(filepath.Separator))
}

func (m artifactMatcher) managedSubpaths() []string {
	out := make([]string, 0, len(m.exactPaths))
	for rel := range m.exactPaths {
		out = append(out, filepath.ToSlash(rel))
	}
	sort.Strings(out)
	return out
}

func safeRelativePath(path string) (string, bool) {
	path = strings.TrimSpace(path)
	if path == "" || filepath.IsAbs(path) || filepath.VolumeName(path) != "" {
		return "", false
	}
	cleaned := filepath.Clean(path)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", false
	}
	return cleaned, true
}
