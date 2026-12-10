package decisiontx

import (
	"regexp"
	"strings"
)

// A release integration branch (release/<version>) is long-lived: feature and
// fix PRs target it, and the one release PR (release/* to the default branch)
// is the release cut. A card that asks a person to merge that branch into the
// default branch to close a feature or fix issue asks for the release cut, not
// for the issue's work.
var (
	releaseBranchPattern = regexp.MustCompile(`(?i)\brelease/[A-Za-z0-9][A-Za-z0-9._\-]*[A-Za-z0-9]`)
	// The verb is matched as a word: merge, merged, merging (agents write Vietnamese around the English verb).
	mergeVerbPattern = regexp.MustCompile(`(?i)\b(?:merge[ds]?|merging)\b`)
	// The default branch is named, or described as "the default branch".
	defaultBranchPattern = regexp.MustCompile("(?i)(?:^|[^A-Za-z0-9/._\\-])(?:main|master|trunk)(?:$|[^A-Za-z0-9/._\\-])|\\bdefault branch\\b")
)

// ReleaseIntegrationMergeBranch returns the release/* branch that the texts ask
// to merge into the default branch, or "" when they do not ask that. The texts
// of one card are read together: the verb, the release branch and the default
// branch may sit in different fields.
func ReleaseIntegrationMergeBranch(texts ...string) string {
	all := strings.Join(texts, "\n")
	if !mergeVerbPattern.MatchString(all) || !defaultBranchPattern.MatchString(all) {
		return ""
	}
	return releaseBranchPattern.FindString(all)
}

// ReleaseIntegrationMergeBranch reads every visible prose field and option label of the ask.
func (ask Ask) ReleaseIntegrationMergeBranch() string {
	fields := ask.proseFields()
	texts := make([]string, 0, len(fields))
	for _, field := range fields {
		texts = append(texts, field.text)
	}
	return ReleaseIntegrationMergeBranch(texts...)
}
