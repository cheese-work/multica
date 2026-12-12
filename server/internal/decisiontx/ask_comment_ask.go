package decisiontx

import (
	"regexp"
	"slices"
	"strings"
)

// askCue marks a comment as a request to a person: "please", "you need to",
// "Cheese,", "steps for you", and the Vietnamese and Chinese forms.
var askCue = regexp.MustCompile(`(?i)\b(?:please|you\s+(?:need|must|should|have)\s+to|can\s+you|could\s+you|cheese|human\s+action|owner\s+action|steps\s+for\s+you)\b|vui lòng|请`)

// personCue names a person as the reader. An agent audience or a verdict never
// excuses a comment that has it.
var personCue = regexp.MustCompile(`(?i)\b(?:human\s+action|owner\s+action|steps\s+for\s+you)\b`)

// noActionNeeded is a report that no person acts: "Human action: none".
var noActionNeeded = regexp.MustCompile(`(?i)\b(?:human|owner)\s+action\s*(?:[:=\-–]|is)?\s*(?:none|n/?a|no|nil|not\s+(?:required|needed))\b`)

// verdictLine opens a review verdict: "Verdict PASS", "## Verdict: FAIL".
var verdictLine = regexp.MustCompile(`(?im)^[ \t]*(?:#{1,6}[ \t]*)?(?:\*\*)?(?:review[ \t]+)?verdict\b[ \t:*\-]*(?:pass|fail|approve|changes|blocked|reject)`)

// statusLine opens a status comment: "Status: ...", "## Status sweep".
var statusLine = regexp.MustCompile(`(?im)^[ \t]*(?:#{1,6}[ \t]*)?(?:\*\*)?status\b[ \t]*(?:sweep|update|report|summary)?[ \t]*(?::|\*\*|[ \t]-|,|$)`)

// directInstruction marks a sentence, line or list item that opens with an
// imperative UI or shell verb: "Open Settings → X.", "1. Click ...", "Run `x`".
// It needs no cue word: the instruction is the ask. The past tense ("Opened",
// "ran") is a report and does not match.
var directInstruction = regexp.MustCompile(`(?im)(?:^|[.!?:;]\s+)[ \t]*(?:[-*•][ \t]+|\d+[.)][ \t]+)?(?:(?:then|next|now),?[ \t]+)?(?:open|click|run|execute|go[ \t]+to|navigate[ \t]+to|select|choose|paste|press|tap|toggle|enable|disable|download)\b`)

// uiStep is one arrow step of a UI path, one word either side, so words added
// around an old path do not make it look new.
var uiStep = regexp.MustCompile(`([\p{L}\p{N}]+)\s*(?:→|›|»|->|>)\s*([\p{L}\p{N}]+)`)

// CheckCommentAsk refuses a plain comment that asks a person to act and cites
// a UI path, a repo file, a command or a placeholder (CHE-5753). A comment has
// no observed, files or dry_run fields, so the evidence is always missing:
// the caller sends the ask as a decision request instead.
func CheckCommentAsk(content string) error {
	return CheckCommentAskFor(content, CommentAudience{})
}

// CommentAudience is what the structure of a comment says about its reader,
// read from typed fields and links, never from the text (CHE-9902).
type CommentAudience struct {
	// NoAsk is the author's declaration that no person acts next.
	NoAsk bool
	// MentionsAgent: the comment mentions an agent or squad (a handoff).
	MentionsAgent bool
	// ReplyToAgent: the comment replies under an agent's comment.
	ReplyToAgent bool
	// AsksPerson: the author named a member who acts next (--ask). An explicit
	// human audience overrides every other signal above.
	AsksPerson bool
}

// CheckCommentAskFor is CheckCommentAsk for a comment with a known audience.
// A review verdict, an agent-to-agent handoff and a status comment cite
// commands and files as findings and instructions for an agent, not as asks.
// They are allowed unless the author named a member to act next or the text
// names a person as its reader ("human action", "steps for you"); then the ask
// rules apply in full.
func CheckCommentAskFor(content string, audience CommentAudience) error {
	content = noActionNeeded.ReplaceAllString(content, "")
	if !audience.AsksPerson && !personCue.MatchString(content) {
		if audience.NoAsk || audience.MentionsAgent || audience.ReplyToAgent || verdictLine.MatchString(content) || statusLine.MatchString(content) {
			return nil
		}
	}
	if !askCue.MatchString(content) && !directInstruction.MatchString(content) {
		return nil
	}
	return askEvidence{}.check("comment", "comment", []askText{{field: "comment", text: content}})
}

// AskItems lists the commands, repo files and UI steps a comment cites, the
// things CheckCommentAsk finds unproven. An edit that keeps an ask the comment
// already had adds no item to it.
func AskItems(content string) []string {
	var items []string
	for _, command := range commandsIn(content) {
		items = append(items, "cmd:"+strings.TrimSpace(command))
	}
	for _, name := range repoFiles(content) {
		items = append(items, "file:"+strings.TrimPrefix(name, "./"))
	}
	for _, m := range uiStep.FindAllStringSubmatch(uiText(askText{text: content}), -1) {
		items = append(items, "ui:"+strings.ToLower(m[1]+">"+m[2]))
	}
	return items
}

// AddsAskItem reports whether newContent cites a command, file or UI step that
// oldContent did not.
func AddsAskItem(oldContent, newContent string) bool {
	had := AskItems(oldContent)
	for _, item := range AskItems(newContent) {
		if !slices.Contains(had, item) {
			return true
		}
	}
	return false
}
