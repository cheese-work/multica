package daemon

import (
	"strings"
	"unicode"

	"github.com/multica-ai/multica/server/internal/daemon/repocache"
)

// Intake-run pinning (CHE-2216 plan 3.6). A run an intake item dispatched works
// on the same-repository PR's head ref and no other. The server resolves the
// pin at claim; the daemon enforces it here, so a fork ref never reaches the
// checkout or the push broker.

// validPinnedBranch accepts only a plain branch name. Anything git itself would
// reject, or that could read as a ref, option or remote:branch pair, is refused.
func validPinnedBranch(name string) bool {
	if name == "" || strings.HasPrefix(name, "-") || strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") ||
		strings.HasPrefix(name, "refs/") || strings.HasSuffix(name, ".lock") || strings.HasSuffix(name, ".") ||
		strings.Contains(name, "..") || strings.Contains(name, "//") || strings.Contains(name, "@{") {
		return false
	}
	return !strings.ContainsFunc(name, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r) || strings.ContainsRune(":?*[\\~^", r)
	})
}

// pinAllowsRef reports whether ref is exactly the pinned head ref. The empty or
// malformed pin allows nothing; the push broker (A3a) calls this for every
// fetch and push.
func pinAllowsRef(pinnedBranch, ref string) bool {
	return validPinnedBranch(pinnedBranch) && ref == "refs/heads/"+pinnedBranch
}

// pinAllowsRepo reports whether repoURL is the pinned PR repository. The empty
// pin allows nothing.
func pinAllowsRepo(pinnedRepo, repoURL string) bool {
	return pinnedRepo != "" && repocache.RepoIdentity(repoURL) == pinnedRepo
}

// continuesPR reports whether this run continues its issue's open PR in the
// repository repoURL names: a valid agent head ref, never an intake run. A
// checkout of any other repository keeps the ordinary task branch.
func (t activeRepoCheckoutTask) continuesPR(repoURL string) bool {
	return !t.IntakeRun && t.ContinuePR && validPinnedBranch(t.PinnedBranch) &&
		strings.HasPrefix(t.PinnedBranch, "agent/") && pinAllowsRepo(t.PinnedRepo, repoURL)
}

// sameIssueRefBranch returns the branch a checkout --ref names when it is a
// task branch of the issue this run works on, in a form the branch pin takes;
// otherwise "". The ref may be a plain branch name, refs/heads/<name>,
// origin/<name> or refs/remotes/origin/<name>. Other issues' branches, the
// default branch and any non-task name give "" and keep the ordinary checkout.
func sameIssueRefBranch(ref, issueIdentifier string) string {
	name := strings.TrimSpace(ref)
	for _, prefix := range []string{"refs/remotes/origin/", "refs/heads/", "origin/"} {
		if rest, ok := strings.CutPrefix(name, prefix); ok {
			name = rest
			break
		}
	}
	if !validPinnedBranch(name) || !repocache.IsSameIssueTaskBranch(name, issueIdentifier) {
		return ""
	}
	return name
}
