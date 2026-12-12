package issueworkflow

import (
	"regexp"
	"strings"
)

// intake_po and outcome_measured (CHE-12607): the two entry
// gates of the PO 2-gate lifecycle. Both are mechanical: they read lines that
// the author wrote and never ask a person to sign. Every value that cannot be
// read fails closed.
//
//   - intake_po holds for a feat, plan or epic issue that states the problem,
//     the Web GUI parity and the post-deploy metric. Every other title type
//     (bug, fix, ci, chore, ...) passes.
//   - outcome_measured holds once the issue records Deployed, Applied and
//     Measured evidence since it entered merged (the Definition of Done,
//     locked in CHE-12607). It applies to every issue type: the locked rule names no
//     exemption, and a person can still override a block gate with a reason.

const (
	GuardIntakePO        = "intake_po"
	GuardOutcomeMeasured = "outcome_measured"
)

// POIntakeTypes are the title types that intake_po checks.
var POIntakeTypes = []string{"feat", "plan", "epic"}

// POIntakeLines are the lines intake_po reads.
var POIntakeLines = []string{"Problem", "GUI parity", "Metric"}

// OutcomeLines are the lines outcome_measured reads.
var OutcomeLines = []string{"Deployed", "Applied", "Measured"}

var (
	poLineRe      = regexp.MustCompile(`(?i)^[\s>*_\-]*(Problem|GUI parity|Metric|Deployed|Applied|Measured|Source)[\s*_]*:[\s*_]*(.*?)[\s*_]*$`)
	revisionRe    = regexp.MustCompile(`(?i)\b[0-9a-f]{7,40}\b`)
	inlineSrcRe   = regexp.MustCompile(`(?i)\bsource[\s*_]*:[\s*_]*(\S.*?)\s*$`)
	placeholderRe = regexp.MustCompile(`(?i)^(?:n/?a|none|nil|null|no|tbd|todo|\?+|-+|\.+|…|unknown|pending|later|soon)$`)
)

// POLines are the intake and outcome lines found in text, keyed by canonical
// name. A later line replaces an earlier one, an empty one too: the newest
// answer governs and an empty answer reads as missing.
type POLines map[string]string

// ParsePOLines reads the PO lines of text. In an outcome comment the Measured
// line may carry its reading and an inline "source: ..."; a separate "Source:"
// line of the same text counts too.
func ParsePOLines(text string) POLines {
	out := POLines{}
	for _, line := range strings.Split(text, "\n") {
		m := poLineRe.FindStringSubmatch(strings.TrimRight(line, "\r"))
		if len(m) < 3 {
			continue
		}
		for _, name := range append(append([]string{"Source"}, POIntakeLines...), OutcomeLines...) {
			if strings.EqualFold(name, m[1]) {
				out[name] = m[2]
			}
		}
	}
	return out
}

func isPlaceholder(v string) bool {
	v = strings.TrimSpace(v)
	return v == "" || placeholderRe.MatchString(v) || (strings.HasPrefix(v, "<") && strings.HasSuffix(v, ">"))
}

// HasPOIntakeType reports whether the title's type is one intake_po checks.
func HasPOIntakeType(title string) bool {
	typ, ok := TitleType(title)
	if !ok {
		return false
	}
	for _, t := range POIntakeTypes {
		if t == typ {
			return true
		}
	}
	return false
}

// POIntakeFacts is what intake_po reads.
type POIntakeFacts struct {
	// Err is a failed read; the gate fails closed.
	Err string
	// Title is the issue title; its Conventional-Commit type decides whether
	// the gate applies.
	Title string
	// Lines holds the newest value of each intake line, from the description
	// and then the comments, oldest first.
	Lines POLines
}

// Refusal is empty when the issue passes intake_po.
func (f *POIntakeFacts) Refusal() string {
	if f == nil {
		return "PO intake facts were not loaded"
	}
	if f.Err != "" {
		return f.Err
	}
	if !HasPOIntakeType(f.Title) {
		return ""
	}
	var facts []string
	for _, name := range POIntakeLines {
		if isPlaceholder(f.Lines[name]) {
			facts = append(facts, name+": line is missing or empty")
		}
	}
	return strings.Join(facts, "; ")
}

func intakePOFix() string {
	return "add the lines Problem:, GUI parity: and Metric: to the description or a comment (what hurts, which Web GUI surface carries it or why none, and the reading after deploy that proves it worked), or use a bug, fix, ci or chore title"
}

// OutcomeFacts is what outcome_measured reads.
type OutcomeFacts struct {
	// Err is a failed read; the gate fails closed.
	Err string
	// Merged is true when the issue entered merged or one of its pull requests
	// merged. Without a merge there is nothing for evidence to follow, so the
	// gate refuses.
	Merged bool
	// Bodies are the comments written since the merge, oldest first.
	Bodies []string
}

// Refusal is empty when Deployed, Applied and Measured evidence is recorded.
func (f *OutcomeFacts) Refusal() string {
	if f == nil {
		return "outcome facts were not loaded"
	}
	if f.Err != "" {
		return f.Err
	}
	if !f.Merged {
		return "Merged: the issue has not entered merged and none of its pull requests is merged, so there is no merge for the evidence to follow"
	}
	var deployed, applied, measured string
	var measuredSource bool
	for _, body := range f.Bodies {
		lines := ParsePOLines(body)
		if v, ok := lines["Deployed"]; ok {
			deployed = v
		}
		if v, ok := lines["Applied"]; ok {
			applied = v
		}
		if v, ok := lines["Measured"]; ok {
			measured = v
			measuredSource = hasSource(v, lines["Source"])
		}
	}
	var facts []string
	if !revisionRe.MatchString(deployed) && !httpURLRe.MatchString(strings.TrimSpace(deployed)) {
		facts = append(facts, "Deployed: no comment since merged names the live revision (a 7-40 character hex SHA) or a URL")
	}
	if isPlaceholder(applied) {
		facts = append(facts, "Applied: no comment since merged says which flag or workflow is active")
	}
	switch {
	case isPlaceholder(measured):
		facts = append(facts, "Measured: no comment since merged records a reading")
	case !measuredSource:
		facts = append(facts, "Measured: the reading has no source: (a URL, query or receipt id)")
	}
	return strings.Join(facts, "; ")
}

// hasSource reports whether a Measured value carries an inline "source: x", or
// the same comment has a Source: line with a real value.
func hasSource(measured, sourceLine string) bool {
	if m := inlineSrcRe.FindStringSubmatch(measured); len(m) > 1 && !isPlaceholder(m[1]) {
		return true
	}
	return !isPlaceholder(sourceLine)
}

func outcomeFix() string {
	return "after the merge, comment the lines Deployed: (live revision and host), Applied: (the flag or workflow now active) and Measured: (the reading, with source: <url or id>) on the issue"
}
