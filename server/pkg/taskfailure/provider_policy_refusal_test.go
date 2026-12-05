package taskfailure

import "testing"

func TestProviderPolicyRefusal(t *testing.T) {
	for _, tc := range []struct {
		output string
		want   bool
	}{
		{"This content was flagged for possible cybersecurity risk. If this seems wrong, try rephrasing your request.", true},
		{"The cybersecurity risk is discussed in this spec.", false},
		{"// This code checks cybersecurity risk", false},
	} {
		if got := ProviderPolicyRefusalCompletion(tc.output); got != tc.want {
			t.Errorf("ProviderPolicyRefusalCompletion(%q) = %v, want %v", tc.output, got, tc.want)
		}
		if got := Classify(tc.output) == ReasonAgentProviderPolicyRefusal; got != tc.want {
			t.Errorf("Classify(%q) policy refusal = %v, want %v", tc.output, got, tc.want)
		}
	}
}
