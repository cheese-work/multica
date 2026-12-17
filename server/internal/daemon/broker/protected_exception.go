package broker

import (
	"context"
	"path"
	"strings"
	"time"
)

// Exception is a scoped, time-bounded grant that lets one exact commit on one
// exact branch change named protected paths (CHE-13084). It never edits the
// workspace policy: every path it does not name stays protected.
type Exception struct {
	ID        string
	Repo      string    // the only repository it covers: the numeric ID the pin holds
	Ref       string    // the only ref it covers, refs/heads/...
	SHA       string    // the only commit it covers: the one the remote would hold
	Paths     []string  // patterns in the policy's own syntax, matched against changed paths
	ExpiresAt time.Time // zero never matches: an exception without an end is no exception
	// Pins is the approved content of each protected path the approved commit
	// changed (CHE-13227). Without it the exception covers that exact commit only.
	Pins map[string]PathPin
}

// covers reports whether the exception allows a push of sha to ref to change
// path p, which the policy protects. Every condition must hold.
func (e Exception) covers(repo, ref, sha, p string, now time.Time) bool {
	return e.live(repo, ref, now) && strings.EqualFold(e.SHA, sha) && e.names(p)
}

// live reports whether the exception is unexpired and bound to this repository
// and ref, with a valid approved commit. It says nothing about which commit or
// path is pushed.
func (e Exception) live(repo, ref string, now time.Time) bool {
	if e.Repo == "" || e.Repo != repo || e.Ref == "" || e.Ref != ref || !validOID(e.SHA) {
		return false
	}
	return !e.ExpiresAt.IsZero() && now.Before(e.ExpiresAt)
}

// names reports whether one of the exception's path patterns matches p.
func (e Exception) names(p string) bool {
	for _, pat := range e.Paths {
		if matchException(pat, p) {
			return true
		}
	}
	return false
}

// matchException is matchProtected for an exception's path pattern, with the
// opposite answer for a malformed one: a policy pattern that does not parse
// refuses (fail closed), an exception pattern that does not parse allows
// nothing.
func matchException(pattern, p string) bool {
	if pattern == "" {
		return false
	}
	for _, seg := range strings.Split(pattern, "/") {
		if _, err := path.Match(seg, ""); err != nil {
			return false
		}
	}
	return matchProtected(pattern, p)
}

// exemption returns the check for one push: it reports whether a protected
// path p is covered by a live exception. The exceptions are read from the
// server at most once, and only when the push changes a protected path, so an
// outage there never blocks an ordinary push. A failed read covers nothing.
func (b *Broker) exemption(ctx context.Context, ref, sha string) func(p string) bool {
	ex := b.exemptionUsed(ctx, ref, sha, nil)
	if ex == nil {
		return nil
	}
	return func(p string) bool { return ex(p, nil) }
}

// exemptFn says whether a protected path p, changed by the push, is covered by
// a live exception. probe lets it check the pushed tree against the approved
// commit's tree; nil means only an exact-commit match can cover p.
type exemptFn func(p string, probe *pinProbe) bool

// exemptionUsed is exemption that also tells onUse which exception covered
// which path, with the path's content in the pushed tree (or why it has none), so the push can ask
// for the extra credential that path needs and record what was approved.
//
// An exception covers p in one of two ways. Exact: the push IS the approved
// commit. Pinned (CHE-13227): the push is a later commit on the same repo and
// ref, the exception recorded a pin for p, and p in the pushed tree still equals
// that pin (same mode and blob, or still deleted). A review fix that leaves the
// approved file alone then pushes without a second approval. Any other change
// to p, any path outside the pin map, and any exception without a map stay
// refused. onUse hears only of exact use: a pinned path is unchanged against the
// approved commit already on the remote, so it needs no extra credential.
func (b *Broker) exemptionUsed(ctx context.Context, ref, sha string, onUse func(e Exception, p string, cur PathPin, pinErr error)) exemptFn {
	if b.active.Exceptions == nil {
		return nil
	}
	var loaded bool
	var list []Exception
	return func(p string, probe *pinProbe) bool {
		if !loaded {
			loaded = true
			var err error
			if list, err = b.active.Exceptions(ctx); err != nil {
				b.log.Error("broker protected-path exceptions unavailable", "task", b.active.Task, "error", err)
				list = nil
			}
		}
		now := time.Now()
		for _, e := range list {
			if e.covers(b.active.Repo, ref, sha, p, now) {
				// The exact approved commit always passes. What it holds at p is
				// noted for the pin record; a path that cannot be pinned stays
				// exact-commit only.
				var cur PathPin
				var pinErr error
				if onUse != nil && probe != nil {
					if cur, pinErr = probe.current(p); pinErr != nil {
						b.log.Warn("broker cannot pin an excepted path", "task", b.active.Task, "path", p, "error", pinErr)
					}
				}
				b.log.Info("broker protected-path exception used", "task", b.active.Task, "exception", e.ID, "ref", ref, "sha", sha, "path", p)
				if onUse != nil {
					onUse(e, p, cur, pinErr)
				}
				return true
			}
		}
		if probe == nil {
			return false
		}
		for _, e := range list {
			if pin, ok := e.Pins[p]; ok && e.live(b.active.Repo, ref, now) && e.names(p) && probe.matches(p, pin) {
				b.log.Info("broker protected-path exception used by content pin", "task", b.active.Task, "exception", e.ID, "ref", ref, "approved", e.SHA, "sha", sha, "path", p)
				return true
			}
		}
		return false
	}
}

// WorkflowsDir is the directory GitHub guards with the Workflows permission: a
// push that adds, changes or deletes a file below it is refused unless the
// token carries workflows:write.
const WorkflowsDir = ".github/workflows/"

// MatchExceptionPath reports whether an exception's path pattern covers p,
// with the broker's own rule, so the server judges a token request by the same
// match the broker used to admit the push.
func MatchExceptionPath(pattern, p string) bool { return matchException(pattern, p) }

// MaxWorkflowPaths bounds the workflow paths one token request may name.
const MaxWorkflowPaths = 256

// ChangesWorkflows reports whether p is a workflow file path.
func ChangesWorkflows(p string) bool { return strings.HasPrefix(p, WorkflowsDir) }

// ExceptionRef names the one exception a workflows:write token is bound to.
// The server re-checks every field before it mints (CHE-13226).
type ExceptionRef struct {
	ID      string
	Branch  string   // short name, without refs/heads/
	HeadSHA string   // the commit this push puts on the branch
	Paths   []string // the workflow paths this push changes, all covered by the exception
}

// ExceptionTokenSource is a TokenSource that can also mint the
// workflows:write token of one exception. The local App-key path never
// implements it: only the server can verify the grant, so without a server
// source the broker refuses to widen a token.
type ExceptionTokenSource interface {
	// AuthorizePush tells the server which push the broker is about to make
	// under the exception; the server records it or refuses. MintForException
	// then honors a request that repeats that push, once.
	AuthorizePush(ctx context.Context, repoID int64, ex ExceptionRef) error
	MintForException(ctx context.Context, repoID int64, perms map[string]string, ex ExceptionRef) (string, time.Time, GitIdentity, error)
}

// workflowsPerms is the whole permission set of an exception-bound push token.
var workflowsPerms = map[string]string{"contents": "write", "workflows": "write"}
