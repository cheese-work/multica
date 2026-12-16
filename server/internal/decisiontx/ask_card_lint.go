package decisiontx

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/text/unicode/norm"
)

// CHE-5993 card lint (decision-screen plan r4, section 3.2): a card whose option
// text is weak, markdown-heavy or points at the recommendation is refused with a
// reason code and a field path. English and Vietnamese patterns; agents write both.
// Card text is matched, never the typed fields of CHE-5902.

const SettingCardLintMode = "decision_card_lint_mode"

// escalationClasses never carry a default that names an option.
var escalationClasses = []string{"spend", "deploy", "publish", "irreversible", "product_direction"}

// CardLintModeFromSettings reads decision_card_lint_mode (off, warn or block; default
// off) from a workspace.settings value. A malformed value is an error: callers must not guess.
func CardLintModeFromSettings(raw []byte) (string, error) {
	if len(raw) == 0 {
		return "off", nil
	}
	var settings map[string]json.RawMessage
	if err := json.Unmarshal(raw, &settings); err != nil {
		return "", fmt.Errorf("workspace settings: %w", err)
	}
	value, ok := settings[SettingCardLintMode]
	if !ok {
		return "off", nil
	}
	var mode *string // null is not a mode
	if err := json.Unmarshal(value, &mode); err != nil || mode == nil || *mode != "off" && *mode != "warn" && *mode != "block" {
		return "", fmt.Errorf("%s must be off, warn or block", SettingCardLintMode)
	}
	return *mode, nil
}

// ponytail: patterns match the cost phrasing seen in real cards; add one when a new phrasing slips through.
var (
	// A con that is only the human's time or one more check: the whole statement,
	// so a real cost beside the time ("... and deletes the backup") is not refused.
	weakCon = regexp.MustCompile(`(?i)^(?:(?:it )?(?:takes|costs|needs|requires|mất|tốn) )?(?:(?:about |around |~)?\d+ ?(?:minutes?|mins?|seconds?|hours?|phút|giây|giờ)(?: of)?(?: your (?:time|attention)| của bạn)?|your (?:time|attention)|thời gian của bạn|(?:one|1|an?) (?:more|extra|additional) (?:check|review|step|approval|click)|thêm (?:một|1) lần (?:kiểm tra|duyệt|xem lại|review))$`)

	mdTableRule = regexp.MustCompile(`(?m)^\s*\|?\s*:?-{3,}:?\s*(?:\|\s*:?-{3,}:?\s*)+\|?\s*$`)
	mdHeading   = regexp.MustCompile(`(?m)^\s{0,3}#{1,6}\s`)
	mdImage     = regexp.MustCompile(`!\[[^\]]*\]\(`)
	mdHTML      = regexp.MustCompile(`</?[A-Za-z][^>]*>|<!--`)
	mdFence     = regexp.MustCompile("(?m)^\\s*(?:```|~~~)")
	inlineCode  = regexp.MustCompile("`[^`\n]*`")

	leakWord = regexp.MustCompile(`(?i)\brecommended\b|khuyến nghị|\(rec\)`)
	boldSpan = regexp.MustCompile(`\*\*[^*]+\*\*|__[^_]+__`)

	noActionPhrase = regexp.MustCompile(`(?i)no action until you pick`)
)

// optionTexts yields the option fields the markdown rule reads, with their paths.
func optionTexts(index int, option AskOption) (fields []string, texts []string) {
	prefix := fmt.Sprintf("ask.options[%d]", index)
	fields = append(fields, prefix+".label", prefix+".what_happens")
	texts = append(texts, option.Label, option.WhatHappens)
	for _, list := range []struct {
		name  string
		items []string
	}{{"pros", option.Pros}, {"cons", option.Cons}} {
		for _, item := range list.items {
			fields = append(fields, prefix+"."+list.name)
			texts = append(texts, item)
		}
	}
	return fields, texts
}

// CheckCard applies the card lint to an option card. class is the escalation class
// of the request. Mode off checks nothing; warn returns one hint per finding; block
// returns the first finding as an AskError whose Problem starts with the reason code.
func (ask Ask) CheckCard(mode, class string) (hints []string, err error) {
	if mode == "off" {
		return nil, nil
	}
	var found []AskError
	add := func(field, code, problem string) { found = append(found, AskError{field, code + ": " + problem}) }

	boldLabels := -1
	for index, option := range ask.Options {
		prefix := fmt.Sprintf("ask.options[%d]", index)
		if weak(option.Cons) {
			add(prefix+".cons", "weak_cons", "every con is only your time or one more check; name a real cost of this option")
		}
		fields, texts := optionTexts(index, option)
		markdownFound, leakFound := false, false
		for at, text := range texts {
			if kind := markdownKind(text); kind != "" && !markdownFound {
				add(fields[at], "option_markdown", kind+" is not allowed in option text; use bold, italic, inline code, lists or links")
				markdownFound = true
			}
			if leakWord.MatchString(text) && !leakFound {
				add(fields[at], "option_leak", "option text must not mark the recommendation; recommended_option names it")
				leakFound = true
			}
		}
		if boldSpan.MatchString(option.Label) {
			if boldLabels == -1 {
				boldLabels = index
			} else {
				boldLabels = -2 // more than one bold label: not a leak
			}
		}
	}
	if boldLabels >= 0 && len(ask.Options) > 1 {
		add(fmt.Sprintf("ask.options[%d].label", boldLabels), "option_leak", "bold on one label only marks the recommendation; bold every label or none")
	}
	if class == "product_direction" && ask.onlyAgentOwnableLifecycle() {
		add("ask.decision", "agent_ownable_direction", "every option only keeps, closes, finishes, parks, waives or splits agent-owned work, which is not a product choice; do it and record it, or if a person must still pick, file class reversible with a default that names an option and an expiry of 168h")
	}
	if slices.Contains(escalationClasses, class) {
		if label, ok := ask.defaultNamesOption(); ok {
			add("ask.default_if_no_reply", "default_leak", fmt.Sprintf("names the option %q; for class %s the default is \"No action until you pick.\"", label, class))
		}
	}
	if mode == "block" {
		if len(found) > 0 {
			return nil, &found[0]
		}
		return nil, nil
	}
	for _, finding := range found {
		hints = append(hints, finding.Error())
	}
	return hints, nil
}

// lifecycleLabel matches an option label that is only a lifecycle or gate step
// an agent owns under Standing Delivery Authorization: keep, close, finish,
// park, waive, split, cancel, defer and their Vietnamese forms, alone or with a
// filler that names the agent-owned object ("keep open", "close it", "split the
// step"). A negation ("do not waive") counts. A verb on any other object ("keep
// saved searches") is a product choice and does not match. Letters outside
// ASCII break \b, so the label is anchored at both ends.
var lifecycleLabel = regexp.MustCompile(`(?i)^(?:(?:do not|don't|not|no|please|không)\s+)?(?:keep|close|finish|park|waive|refuse|split|step[- ]?split|cancel|abandon|drop|defer|archive|leave|hold|pause|finali[sz]e|complete|giữ|đóng|hoàn tất|tạm dừng|hoãn|hủy|bỏ qua|chia)(?:\s+(?:the\s+|this\s+|that\s+|current\s+)?(?:it|this|that|them|open|closed|issue|pr|pull request|work|step|steps|one step|two steps|hold|waiver|as is|as-is|for now|later|lại|này|issue này))?[\s.!]*$`)

// productChoice marks text that names a real product decision or a class a person keeps.
var productChoice = regexp.MustCompile(`(?i)\b(?:pricing|price|plan tiers?|tier|ux|ui|layout|copy|brand\w*|feature|roadmap|positioning|naming|onboarding|user[- ]facing|product|direction|strategy|mobile|web)\b`)

// agentNoun names agent-owned work or a gate.
const agentNoun = `(?:issues?|sub-?issues?|prs?|pull[- ]requests?|briefs?|tickets?|tasks?|work|steps?|branch(?:es)?|gates?|waiv(?:e|es|ed|er|ers|ing)|red runs?|runs?|reviews?|checks?|stages?|workflows?|autopilots?|wakeups?|follow-?ups?|(?:CHE|MUL)-\d+)`

// agentOwnedLabel is the positive evidence a label can give: the label names
// agent-owned work or a gate. A bare "Keep" / "Drop" gives none.
var agentOwnedLabel = regexp.MustCompile(`(?i)\b` + agentNoun + `\b|(?:^|[^\p{L}])(?:việc|bước)(?:$|[^\p{L}])`)

// lifecycleVerb is a lifecycle or gate verb an agent owns.
const lifecycleVerb = `(?:keep|close|finish|park|waive|refuse|split|cancel|abandon|drop|defer|archive|leave|hold|pause|finali[sz]e|complete|giữ|đóng|hoàn tất|tạm dừng|hoãn|hủy|bỏ qua|chia)`

// firstLifecycleVerb finds the first lifecycle verb in the decision text.
var firstLifecycleVerb = regexp.MustCompile(`(?i)(?:^|[^\p{L}])` + lifecycleVerb + `(?:$|[^\p{L}])`)

// verbActsOnAgentWork matches text that starts at the first lifecycle verb and
// shows the verb (or a chain such as "keep or cancel") acting on agent-owned
// work: an optional determiner and up to two modifiers, then an agent noun.
// "keep saved searches after they close a task" does not match: the first verb
// acts on a product capability, and the task is only mentioned.
var verbActsOnAgentWork = regexp.MustCompile(`(?i)^[^\p{L}]?` + lifecycleVerb + `(?:\s+(?:or|and|hay|hoặc)\s+` + lifecycleVerb + `)*(?:\s+(?:the|this|that|current|our|my|a|an))?(?:\s+[\p{L}-]+){0,2}?\s+` + agentNoun + `\b`)

// actsOnAgentWork reports a decision whose first lifecycle verb acts on agent-owned work.
func actsOnAgentWork(decision string) bool {
	at := firstLifecycleVerb.FindStringIndex(decision)
	if at == nil {
		return false
	}
	rest := decision[at[0]:]
	// Stop at the first sentence end: a later sentence is not the verb's object.
	if end := strings.IndexAny(rest, "?.!\n"); end >= 0 {
		rest = rest[:end]
	}
	return verbActsOnAgentWork.MatchString(rest)
}

// onlyAgentOwnableLifecycle reports a card whose every option label is a
// lifecycle or gate step, whose decision or labels name an agent-owned subject,
// and whose question and options name no product topic and none of the
// escalation classes. A single other option makes it a choice.
func (ask Ask) onlyAgentOwnableLifecycle() bool {
	if len(ask.Options) < 2 {
		return false
	}
	text := []string{ask.Decision}
	var labels []string
	for _, option := range ask.Options {
		label := strings.TrimSpace(strings.Trim(norm.NFC.String(option.Label), "*_` "))
		if !lifecycleLabel.MatchString(label) {
			return false
		}
		text = append(text, option.Label, option.WhatHappens)
		labels = append(labels, option.Label)
	}
	if !actsOnAgentWork(ask.Decision) && !agentOwnedLabel.MatchString(strings.Join(labels, "\n")) {
		return false
	}
	joined := notIrreversible.ReplaceAllString(strings.Join(text, "\n"), " ")
	return !productChoice.MatchString(joined) && !escalationClass.MatchString(joined)
}

// weak reports a con list whose every nonblank item is only the human's time or one more check.
func weak(cons []string) bool {
	seen := false
	for _, con := range cons {
		if strings.TrimSpace(con) == "" {
			continue
		}
		if !weakCon.MatchString(strings.TrimRight(norm.NFC.String(strings.TrimSpace(con)), ".! ")) {
			return false
		}
		seen = true
	}
	return seen
}

// markdownKind names the first forbidden markup in text, or "".
func markdownKind(text string) string {
	if mdFence.MatchString(text) {
		return "a fenced code or Mermaid block"
	}
	text = inlineCode.ReplaceAllString(text, " ")
	switch {
	case mdTableRule.MatchString(text):
		return "a table"
	case mdHeading.MatchString(text):
		return "a heading"
	case mdImage.MatchString(text):
		return "an image"
	case mdHTML.MatchString(text):
		return "HTML"
	}
	return ""
}

// defaultNamesOption finds an option label in default_if_no_reply, ignoring the allowed phrase.
func (ask Ask) defaultNamesOption() (string, bool) {
	text := noActionPhrase.ReplaceAllString(ask.DefaultIfNoReply, " ")
	for _, option := range ask.Options {
		label := strings.TrimSpace(option.Label)
		if label == "" {
			continue
		}
		if regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}])` + regexp.QuoteMeta(label) + `(?:$|[^\p{L}\p{N}])`).MatchString(text) {
			return label, true
		}
	}
	return "", false
}

// MentionHuman appends a mention of the asked human to a card's issue comment
// unless it already carries one (plan section 3.2 mention_missing: the server adds
// the mention, it does not refuse). added reports whether it changed content.
func MentionHuman(content, name, id string) (string, bool) {
	if strings.Contains(content, "mention://member/"+id+")") {
		return content, false
	}
	name = strings.NewReplacer("[", "", "]", "").Replace(strings.TrimSpace(name))
	return content + "\n\n[@" + name + "](mention://member/" + id + ")", true
}
