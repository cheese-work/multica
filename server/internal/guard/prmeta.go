package guard

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

// Local pre-flight for PR text (CHE-12319). `multica git pr create|edit` runs these before it asks GitHub for anything, so a PR
// that the `Changelog line` or `PR guard rules` check would refuse is stopped on the author's machine with one exact fix,
// not after a CI run. ChangelogProblems mirrors scripts/fork-changelog.mjs (the CI copy stays the authority); keep them in step.

const (
	changelogMaxRunes    = 140
	changelogMaxListed   = 5
	changelogSyncPrefix  = "upstream-sync/"
	changelogNoneFixHint = "Write one sentence a user understands in `Changelog:`, or use a non-user-facing type (for example `ci`, `test`, `chore`)."
)

var (
	changelogLineRe    = regexp.MustCompile(`^Changelog(?:\((feat|fix|perf)\))?:\s?([^\n]*)$`)
	changelogTitleRe   = regexp.MustCompile(`(?i)^([a-z]+)(?:\([^)]*\))?!?:`)
	changelogPlaceRe   = regexp.MustCompile(`<[^\s<>][^<>]*>`)
	changelogIssueRe   = regexp.MustCompile(`(?i)\bCHE-\d+\b`)
	changelogFenceRe   = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})")
	changelogFenceEnd  = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})\\s*$")
	changelogCommentRe = regexp.MustCompile(`(?s)<!--.*?(-->|$)`)
	changelogTokenRes  = []*regexp.Regexp{
		regexp.MustCompile(`ghp_[A-Za-z0-9]{10,}`),
		regexp.MustCompile(`github_pat_[A-Za-z0-9_]{10,}`),
		regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{10,}`),
		regexp.MustCompile(`\bAKIA[0-9A-Z]{12,}`),
		regexp.MustCompile(`\beyJ[\w-]+\.[\w-]+\.[\w-]+`),
	}
	changelogInternalPrefixes = []string{".github/", ".agents/", ".planning/", ".plans/", "deploy/", "scripts/", "docs/", "design/"}
	changelogInternalAnywhere = regexp.MustCompile(`(^|/)(__tests__|tests|e2e|fixtures)/`)
	changelogInternalFile     = regexp.MustCompile(`(\.md|_test\.go|\.test\.(ts|tsx|mjs)|\.spec\.[^/]+)$`)
)

func changelogInternalPath(p string) bool {
	for _, pre := range changelogInternalPrefixes {
		if strings.HasPrefix(p, pre) {
			return true
		}
	}
	return changelogInternalAnywhere.MatchString(p) || changelogInternalFile.MatchString(p)
}

// changelogLiveLines drops HTML comments and fenced code, as the CI check does.
func changelogLiveLines(body string) []string {
	body = strings.ReplaceAll(strings.ReplaceAll(body, "\r\n", "\n"), "\r", "\n")
	body = changelogCommentRe.ReplaceAllString(body, "")
	var out []string
	fence := ""
	for _, line := range strings.Split(body, "\n") {
		if fence != "" {
			if m := changelogFenceEnd.FindStringSubmatch(line); len(m) > 1 && m[1][0] == fence[0] && len(m[1]) >= len(fence) {
				fence = ""
			}
			continue
		}
		if m := changelogFenceRe.FindStringSubmatch(line); m != nil {
			fence = m[1]
			continue
		}
		out = append(out, line)
	}
	return out
}

func changelogClean(s string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(s) {
		if unicode.IsControl(r) && !unicode.IsSpace(r) || unicode.Is(unicode.Cf, r) {
			continue
		}
		b.WriteRune(r)
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// ChangelogProblems lists how a PR title, body and changed-file list break the `Changelog line` check. An empty list means
// the check would pass. title may be empty (a body-only edit): the type rule is then skipped and only a present line is judged.
// files is nil when the changed files are unknown: the `Changelog: none` file rule is then skipped, as CI does.
func ChangelogProblems(title, body, headRef string, files []string) []string {
	if strings.HasPrefix(headRef, changelogSyncPrefix) {
		return nil
	}
	typ := ""
	if m := changelogTitleRe.FindStringSubmatch(title); m != nil {
		typ = strings.ToLower(m[1])
	}
	required := typ == "feat" || typ == "fix" || typ == "perf"
	add := "add a body line `Changelog: <one sentence a user understands>` (or `Changelog: none` for internal-only changes)"

	var line string
	found := false
	for _, l := range changelogLiveLines(body) {
		if m := changelogLineRe.FindStringSubmatch(l); m != nil {
			line, found = m[2], true
			break
		}
	}
	cleaned := changelogClean(line)
	switch {
	case !found || cleaned == "":
		if required {
			return []string{"a `" + typ + "` PR needs a Changelog line: " + add}
		}
		return nil
	case changelogPlaceRe.MatchString(cleaned):
		if required {
			return []string{"the Changelog line still holds a <placeholder>: replace it with one sentence a user understands"}
		}
		return nil
	case strings.EqualFold(cleaned, "none"):
		if !required || files == nil {
			return nil
		}
		var user []string
		for _, f := range files {
			if !changelogInternalPath(f) {
				user = append(user, f)
			}
		}
		if len(user) == 0 {
			return nil
		}
		shown := strings.Join(user[:min(len(user), changelogMaxListed)], ", ")
		more := ""
		if len(user) > changelogMaxListed {
			more = fmt.Sprintf(", and %d more", len(user)-changelogMaxListed)
		}
		return []string{fmt.Sprintf("this `%s` PR changes user-facing code, so `Changelog: none` is refused. %s User-facing files: %s%s", typ, changelogNoneFixHint, shown, more)}
	}
	for _, re := range changelogTokenRes {
		if re.MatchString(cleaned) {
			return []string{"the Changelog line looks like a credential: replace it with one plain sentence"}
		}
	}
	if changelogIssueRe.MatchString(cleaned) {
		return []string{"the Changelog line names an issue id, which users cannot open: remove the CHE-NNN id"}
	}
	if n := len([]rune(cleaned)); n > changelogMaxRunes {
		return []string{fmt.Sprintf("the Changelog line is %d characters; the cap is %d: shorten it to one short sentence", n, changelogMaxRunes)}
	}
	return nil
}

// RepoRulesProblems judges a PR title and body against the text of a repository's `.github/agent-rules.yml`, the rules
// `multica guard check-pr` applies. A malformed file is an error: the caller skips the local check and lets CI judge.
func RepoRulesProblems(raw []byte, title, body string) ([]string, error) {
	rules, _, err := ParseRepoRules(raw)
	if err != nil {
		return nil, err
	}
	return rules.problems(title, body), nil
}
