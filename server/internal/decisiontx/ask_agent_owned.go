package decisiontx

import (
	"regexp"
	"strings"
	"unicode"
)

// agentOwnedStep matches a step an agent owns under Standing Delivery
// Authorization (CHE-4869): mark ready, retarget, rebase, rerun CI, close or
// link an issue or PR, or merge into a named branch. A merge into "the default
// branch" stays askable: the server does not know a repo's default, so a named
// target is refused and the asker says "the default branch" when it is one.
//
// "-B" is the short form of "--base"; lowercase "-b" is "--body", so that letter
// stays case-sensitive.
//
// A period ends a sentence only when whitespace follows it, so a dotted branch
// such as release/1.2 or v1.2.3-rc.1 stays inside the step.
const stepGap = `(?:[^.\n]|\.\S)`

// Per-step patterns. Each one has an exact command an agent runs itself, so a
// refusal can name it. agentOwnedStep is the union of all of them.
const (
	readyPattern    = `\bready for review\b|\bmark(?:ed|ing)?\b` + stepGap + `{0,30}\bready\b|\bundraft\b|\bgh pr ready\b`
	retargetPattern = `\bretarget\b|\bgh pr edit\b[^\n]*(?:--base\b|\s(?-i:-B))`
	rebasePattern   = `\brebase\b`
	ciRerunPattern  = `\bre-?run\b` + stepGap + `{0,40}\b(?:CI|checks?|workflow|jobs?|runs?)\b|\bgh run rerun\b|\bgit ci rerun\b`
	closePattern    = `\b(?:close|link)\b` + stepGap + `{0,30}(?:\b(?:issue|PR|pull request)\b|\b[A-Za-z][A-Za-z0-9]*-\d+\b|#\d+)`
	// Draft-PR rule (CHE-12607): pushing or updating a draft PR in a registered
	// workspace project repo is routine agent work, not a publish escalation.
	// Only the imperative and infinitive forms match: "pushed" reports a fact.
	draftPRPattern = `\b(?:push(?:ing)?|updat(?:e|ing)|amend(?:ing)?|force-?push(?:ing)?|authori[sz]e|publish(?:ing)?)\b` + stepGap + `{0,40}\bdraft\s+(?:PR|pull request)s?\b` +
		`|\bdraft\s+(?:PR|pull request)s?\b` + stepGap + `{0,30}\b(?:updates?|push|review[- ]?fix\w*)\b`
	prOpenPattern = `\bre-?open\b` + stepGap + `{0,30}\b(?:PR|pull request)\b` +
		`|\b(?:open|create|raise)\s+(?:a|an|a\s+new|the\s+new|new)\s+(?:draft\s+)?(?:PR|pull request)\b` +
		`|\bgh pr (?:create|reopen)\b`
)

var agentOwnedStep = regexp.MustCompile(`(?i)` + strings.Join([]string{readyPattern, retargetPattern, rebasePattern, ciRerunPattern, closePattern, draftPRPattern, prOpenPattern}, `|`))

// agentOwnedCommands names, in match order, the exact command that does each
// step. A step with no entry (rebase, link, merge) has no broker command, so
// its refusal carries the general rule only.
var agentOwnedCommands = []struct {
	step    *regexp.Regexp
	command string
}{
	{regexp.MustCompile(`(?i)` + ciRerunPattern), "multica git ci rerun [--pr <number>]"},
	{regexp.MustCompile(`(?i)` + draftPRPattern), "multica git push, then multica git pr edit --number <number> if the title or body changes"},
	{regexp.MustCompile(`(?i)` + prOpenPattern), "multica git pr create --draft"},
	{regexp.MustCompile(`(?i)` + readyPattern), "multica git pr ready --number <number>"},
	{regexp.MustCompile(`(?i)` + retargetPattern), "multica git pr edit --number <number> --base <branch>"},
	{regexp.MustCompile(`(?i)\b(?:close)\b` + stepGap + `{0,30}\b(?:PR|pull request)\b`), "multica git pr close --number <number>"},
}

// AgentOwnedCommand returns the exact `multica git ...` command that replaces
// an agent-owned step in text, "" when the step has none or text has no such step.
func AgentOwnedCommand(text string) string {
	for _, entry := range agentOwnedCommands {
		if entry.step.MatchString(text) {
			return entry.command
		}
	}
	return ""
}

var (
	mergeVerb  = regexp.MustCompile(`(?i)\b(?:merge|gộp)\b`)
	ghPRMerge  = regexp.MustCompile(`(?i)\bgh pr merge\b`)
	intoClause = regexp.MustCompile(`(?i)\binto\s+(?:the\s+)?(\S+)(\s+branch\b)?`)
)

// branchEdge holds the quotes, brackets and sentence punctuation around a target.
const branchEdge = "`'\"()[].,;:!?"

const agentOwnedMessage = "is an agent-owned step; do it yourself and ask a human only for spend, production deploy or release, public publication, an irreversible action or an open product choice"

// agentOwnedProblem is the refusal text for a step in text: the general rule,
// then the exact command when the step has one.
func agentOwnedProblem(text string) string {
	if command := AgentOwnedCommand(text); command != "" {
		return agentOwnedMessage + "; run: " + command
	}
	return agentOwnedMessage
}

// mergeClauses splits text at each merge verb. A clause ends at the next merge
// verb, a ";" or a period followed by whitespace or the end. "gh pr merge" is a
// command, not a verb, so it is blanked first.
func mergeClauses(text string) []string {
	text = ghPRMerge.ReplaceAllString(text, " ")
	starts := mergeVerb.FindAllStringIndex(text, -1)
	clauses := make([]string, 0, len(starts))
	for i, start := range starts {
		end := len(text)
		if i+1 < len(starts) {
			end = starts[i+1][0]
		}
		clauses = append(clauses, text[start[0]:clauseEnd(text, start[0], end)])
	}
	return clauses
}

func clauseEnd(text string, from, to int) int {
	for i := from; i < to; i++ {
		if text[i] == ';' || text[i] == '.' && (i+1 == len(text) || unicode.IsSpace(rune(text[i+1]))) {
			return i
		}
	}
	return to
}

// agentOwned reports whether text hands a human an agent-owned action. Every
// merge clause needs exactly one "into the default branch": a missing target, a
// second merge after an allowed first one or a second "into" in the clause is refused.
func agentOwned(text string) bool {
	if agentOwnedStep.MatchString(text) {
		return true
	}
	for _, clause := range mergeClauses(text) {
		intos := intoClause.FindAllStringSubmatch(clause, -1)
		if len(intos) != 1 {
			return true
		}
		into := intos[0]
		if into[2] == "" || !strings.EqualFold(strings.Trim(into[1], branchEdge), "default") {
			return true
		}
	}
	return false
}
