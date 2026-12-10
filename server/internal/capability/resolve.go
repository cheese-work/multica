package capability

// CodexGuard decides whether Codex subagents may be stamped on. Step 9 of the
// plan replaces the default with the runtime-cap check under the runtime
// claim lock (plan 4.5).
type CodexGuard func(Input) bool

// DefaultCodexGuard returns false: until step 9 merges, Codex "on" is stamped
// off with source ref runtime_guard_pending (plan 4.5, item 4).
func DefaultCodexGuard(Input) bool { return false }

// Resolve returns the effective stamp for in, using DefaultCodexGuard.
func Resolve(in Input) Stamp { return ResolveWithGuard(in, DefaultCodexGuard) }

// ResolveWithGuard is Resolve with an explicit Codex guard.
func ResolveWithGuard(in Input, guard CodexGuard) Stamp { return Stamp{} }
