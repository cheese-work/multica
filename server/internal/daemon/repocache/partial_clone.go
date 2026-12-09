package repocache

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// isPromisorError reports whether a git command failed due to a missing or
// unreadable partial-clone promisor object or an interrupted upload-pack stream
// caused by one.
func isPromisorError(out []byte, err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(string(out) + "\n" + err.Error())
	for _, marker := range []string{
		"promisor",
		"lazy fetching disabled",
		"bad pack header",
		"pack has bad object",
		"did not send all necessary objects",
		"unable to read tree",
		"could not read ",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// repairPartialCloneFetchContext retries a failed bare-cache fetch on a
// blobless partial clone with `--filter=blob:none --prune` (and `--refetch` if
// needed) so stale deleted remote-tracking refs or missing promisor objects in
// the cache self-heal deterministically.
func repairPartialCloneFetchContext(ctx context.Context, barePath string, fetchErr error) error {
	if fetchErr == nil || !isPartialCloneContext(ctx, barePath) || !isPromisorError(nil, fetchErr) {
		return fetchErr
	}
	if out, err := runRemoteGitCombinedOutputContext(ctx, "-C", barePath, "fetch", "--filter="+partialCloneFilter, "--prune", "origin"); err == nil {
		return nil
	} else if !isPromisorError(out, err) {
		return fetchErr
	}
	out, err := runRemoteGitCombinedOutputContext(ctx, "-C", barePath, "fetch", "--filter="+partialCloneFilter, "--prune", "--refetch", "origin")
	if err == nil {
		return nil
	}
	return fmt.Errorf("git fetch partial-clone repair: %s: %w", strings.TrimSpace(string(out)), err)
}

// syncPartialCloneObjectsContext links or copies any new pack, index, promisor
// marker, or loose object files from barePath into a non-alternates isolated
// checkout before ref synchronization. Without the `.promisor` companion files
// for newly fetched commits, `git fetch <barePath>` forces `git-upload-pack`
// (which runs with GIT_NO_LAZY_FETCH=1) to materialize missing blobs and fail
// with "could not fetch ... from promisor remote" / "bad pack header".
func syncPartialCloneObjectsContext(barePath, checkoutPath string) error {
	if hasAlternates(checkoutPath) {
		return nil
	}
	cacheObjects, err := filepath.EvalSymlinks(ObjectsDir(barePath))
	if err != nil {
		return err
	}
	dstObjects := filepath.Join(checkoutPath, ".git", "objects")
	return filepath.WalkDir(cacheObjects, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(cacheObjects, path)
		if err != nil {
			return err
		}
		if rel == "info" || strings.HasPrefix(rel, "info"+string(filepath.Separator)) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		dst := filepath.Join(dstObjects, rel)
		switch {
		case d.IsDir():
			return os.MkdirAll(dst, 0o755)
		case !d.Type().IsRegular() || strings.HasPrefix(d.Name(), "tmp_"):
			return nil
		}
		if _, err := os.Stat(dst); err == nil {
			return nil
		}
		if runtime.GOOS != "windows" && os.Link(path, dst) == nil {
			return nil
		}
		return copyObjectFile(path, dst)
	})
}

// fallbackIsolatedPromisorSyncContext repairs ref synchronization for an
// isolated checkout backed by a partial-clone bare cache when bulk ref sync
// from barePath hits a missing promisor object (for example on a stale deleted
// remote-tracking branch). It fetches refs bloblessly from origin with pruning,
// prunes stale remote-tracking refs in barePath best-effort, and falls back to
// importing only baseRef when origin is unreachable.
func fallbackIsolatedPromisorSyncContext(ctx context.Context, barePath, checkoutPath, baseRef string, syncErr error) error {
	originURL, _ := isolatedCheckoutOriginContext(ctx, checkoutPath)
	if originURL == "" {
		originURL, _ = isolatedCheckoutOriginContext(ctx, barePath)
	}
	errRemoteSyncFailed := errors.New("isolated origin promisor sync failed")
	remoteErr := withRemoteReadAuth(ctx, RemoteAuthAmbient, nil, originURL, func(authCtx context.Context) error {
		// Prune deleted upstream branches in the bare cache best-effort so later
		// checkouts do not trip over stale unreferenced promisor refs.
		_, _ = runRemoteGitCombinedOutputContext(authCtx, "-C", barePath, "remote", "prune", "origin")

		originArgs := []string{
			"-C", checkoutPath,
			"fetch", "--filter=" + partialCloneFilter, "--force", "--prune", "--no-tags",
			"origin",
			"+refs/heads/*:refs/remotes/origin/*",
			"+refs/tags/*:refs/tags/*",
		}
		if _, err := runRemoteGitCombinedOutputContext(authCtx, originArgs...); err == nil {
			// Ensure baseRef itself is resolvable in checkoutPath (for example when
			// baseRef is a raw commit SHA or non-branch ref).
			if strings.HasPrefix(baseRef, "refs/remotes/origin/") || strings.HasPrefix(baseRef, "refs/tags/") {
				if gitRefExistsContext(ctx, checkoutPath, baseRef+"^{commit}") {
					return nil
				}
			}
			if _, berr := runRemoteGitCombinedOutputContext(authCtx, "-C", checkoutPath, "fetch", "--filter="+partialCloneFilter, "--force", "--no-tags", "origin", baseRef); berr == nil {
				return nil
			}
			if gitRefExistsContext(ctx, checkoutPath, baseRef+"^{commit}") {
				return nil
			}
		}
		return errRemoteSyncFailed
	})
	if remoteErr == nil {
		return nil
	}
	if errors.Is(remoteErr, ErrTokenRevokeFailed) {
		return remoteErr
	}

	// Offline / cached-only fallback: import only baseRef from barePath so an
	// unrelated broken remote-tracking ref in barePath cannot block checkout or
	// merge-ancestry verification of a cached commit. Cannot contact origin and
	// needs no remote grant.
	targetSpec := baseRef
	if strings.HasPrefix(baseRef, "refs/") {
		targetSpec = baseRef + ":" + baseRef
	}
	offlineFetch := runGitCombinedOutputContext
	if remoteAuthRequiredFromContext(ctx) {
		offlineFetch = runGitNoLazyFetchCombinedOutputContext
	}
	if _, err := offlineFetch(ctx, "-C", checkoutPath, "fetch", "--force", "--no-tags", barePath, targetSpec); err == nil {
		return nil
	}
	if errors.Is(remoteErr, ErrRemoteAuthUnavailable) {
		return fmt.Errorf("%w: %w", remoteErr, syncErr)
	}
	return syncErr
}
