package taskfailure

import "strings"

// ProviderPolicyRefusalCompletion recognizes the provider's standalone notice,
// not a specification or report that quotes it as part of a longer answer.
func ProviderPolicyRefusalCompletion(output string) bool {
	s := strings.ToLower(strings.TrimSpace(output))
	const notice = "this content was flagged for possible cybersecurity risk"
	return len(s) <= 1000 && (strings.TrimRight(s, ". ") == notice || (strings.HasPrefix(s, notice+".") && strings.Contains(s, "if this seems wrong, try rephrasing your request")))
}
