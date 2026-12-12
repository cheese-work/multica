package ghstack

import (
	"fmt"
	"sort"
)

// Health is what the caller read about one open ancestor PR. A PR with no
// entry in the health map is unknown, and unknown is unhealthy (fail closed).
type Health struct {
	Conflicting bool
	Unknown     bool // mergeability not computed yet; fails closed
	ChecksOK    bool
	ChecksWhy   string // why ChecksOK is false
}

// Blocker is the first unhealthy thing below a PR on its base_ref chain.
// The zero value means the chain is ready.
type Blocker struct {
	Ancestor int    // PR number; 0 when the problem is a base branch, not a PR
	Reason   string // the text after "ancestor #N " or the whole line when Ancestor is 0
}

// Ready reports whether nothing blocks the chain.
func (b Blocker) Ready() bool { return b.Reason == "" }

// Line is the one-line refusal text, empty when ready.
func (b Blocker) Line() string {
	switch {
	case b.Ready():
		return ""
	case b.Ancestor == 0:
		return b.Reason
	}
	return fmt.Sprintf("ancestor #%d %s", b.Ancestor, b.Reason)
}

// Readiness walks the full base_ref chain below f.N, linked into a native
// stack or not, and returns the bottom-most (first to land) unhealthy
// ancestor. Pure: the caller supplies facts and per-PR health. A PR whose base
// is the default branch, or that is missing, closed or from a fork, is ready
// (nothing to check). The chain is never truncated; only a loop stops it.
func Readiness(f Facts, health map[int]Health) Blocker {
	byNum := make(map[int]PR, len(f.PRs))
	for _, p := range f.PRs {
		byNum[p.Number] = p
	}
	n, ok := byNum[f.N]
	if !ok || n.Fork || n.Base == f.Default {
		return Blocker{}
	}
	var ancestors []PR   // top first
	var terminal Blocker // problem below the last ancestor, if any
	seen := map[string]bool{n.Head: true}
	for cur := n; cur.Base != f.Default; {
		var open []PR
		var closed, merged *PR
		for i, p := range f.PRs {
			if p.Head != cur.Base || p.Fork {
				continue
			}
			switch p.State {
			case Open:
				open = append(open, p)
			case Closed:
				closed = &f.PRs[i]
			case Merged:
				merged = &f.PRs[i]
			}
		}
		switch {
		case len(open) > 1:
			terminal = Blocker{Reason: fmt.Sprintf("base branch %s has several open PRs", cur.Base)}
		case len(open) == 0 && closed != nil:
			terminal = Blocker{Ancestor: closed.Number, Reason: "is CLOSED"}
		case len(open) == 0 && merged != nil:
			terminal = Blocker{Ancestor: merged.Number, Reason: "is MERGED; retarget this PR"}
		case len(open) == 0:
			terminal = Blocker{Reason: fmt.Sprintf("base branch %s has no open PR", cur.Base)}
		case seen[open[0].Head]:
			terminal = Blocker{Reason: "base chain loops back on itself"}
		}
		if terminal.Reason != "" {
			break
		}
		a := open[0]
		seen[a.Head] = true
		ancestors = append(ancestors, a)
		cur = a
	}
	if terminal.Reason != "" {
		return terminal // below every ancestor: lands first
	}
	for i := len(ancestors) - 1; i >= 0; i-- { // bottom first
		a := ancestors[i]
		h, known := health[a.Number]
		switch {
		case !known:
			return Blocker{Ancestor: a.Number, Reason: "health is unknown"}
		case h.Conflicting:
			return Blocker{Ancestor: a.Number, Reason: "is CONFLICTING"}
		case h.Unknown:
			return Blocker{Ancestor: a.Number, Reason: "mergeability is unknown"}
		case !h.ChecksOK:
			why := h.ChecksWhy
			if why == "" {
				why = "unknown"
			}
			return Blocker{Ancestor: a.Number, Reason: "checks are not green (" + why + ")"}
		}
	}
	return Blocker{}
}

// CheckResult is one check run or commit status on a head SHA.
type CheckResult struct {
	Name       string
	Done       bool   // completed (check run) or final (status)
	Conclusion string // success, failure, skipped, neutral, ...
}

// RequiredCheckProblems lists each required check that has no `success` on
// the head. skipped and neutral never satisfy a required check, and a check
// that never ran is a problem however green the other checks are (phantom
// green). Output order follows required, duplicates dropped.
func RequiredCheckProblems(required []string, results []CheckResult) []string {
	got := map[string]string{} // name -> best explanation; "" = success
	for _, r := range results {
		why := r.Conclusion
		if !r.Done {
			why = "not completed"
		}
		if prev, seen := got[r.Name]; seen && prev == "" {
			continue
		}
		if r.Done && r.Conclusion == "success" {
			got[r.Name] = ""
		} else {
			got[r.Name] = why
		}
	}
	var out []string
	done := map[string]bool{}
	for _, name := range required {
		if done[name] {
			continue
		}
		done[name] = true
		why, ran := got[name]
		switch {
		case ran && why == "":
		case !ran:
			out = append(out, fmt.Sprintf("required check %s has no success on the head (not run)", name))
		default:
			out = append(out, fmt.Sprintf("required check %s has no success on the head (%s)", name, why))
		}
	}
	return out
}

// SortedUnion returns the sorted union of name lists.
func SortedUnion(lists ...[]string) []string {
	set := map[string]bool{}
	for _, l := range lists {
		for _, s := range l {
			set[s] = true
		}
	}
	out := make([]string, 0, len(set))
	for s := range set {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}
