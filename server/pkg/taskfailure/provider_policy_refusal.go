package taskfailure

import "strings"

// ProviderPolicyRefusalCompletion recognizes the provider's standalone notice,
// not a specification or report that quotes it as part of a longer answer.
func ProviderPolicyRefusalCompletion(output string) bool {
	s := strings.ToLower(strings.TrimSpace(output))
	return len(s) <= 1000 && strings.HasPrefix(s, "this content was flagged for possible cybersecurity risk")
}
