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
}

// covers reports whether the exception allows a push of sha to ref to change
// path p, which the policy protects. Every condition must hold.
func (e Exception) covers(repo, ref, sha, p string, now time.Time) bool {
	if e.Repo == "" || e.Repo != repo || e.Ref == "" || e.Ref != ref || !validOID(e.SHA) || !strings.EqualFold(e.SHA, sha) {
		return false
	}
	if e.ExpiresAt.IsZero() || !now.Before(e.ExpiresAt) {
		return false
	}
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
	return b.exemptionUsed(ctx, ref, sha, nil)
}

// exemptionUsed is exemption that also tells onUse which exception covered
// which path, so the push can ask for the extra credential that path needs.
func (b *Broker) exemptionUsed(ctx context.Context, ref, sha string, onUse func(e Exception, p string)) func(p string) bool {
	if b.active.Exceptions == nil {
		return nil
	}
	var loaded bool
	var list []Exception
	return func(p string) bool {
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
				b.log.Info("broker protected-path exception used", "task", b.active.Task, "exception", e.ID, "ref", ref, "sha", sha, "path", p)
				if onUse != nil {
					onUse(e, p)
				}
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
