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
		{"This content was flagged for possible cybersecurity risk during an internal audit; investigate the report.", false},
	} {
		if got := ProviderPolicyRefusalCompletion(tc.output); got != tc.want {
			t.Errorf("ProviderPolicyRefusalCompletion(%q) = %v, want %v", tc.output, got, tc.want)
		}
		if got := Classify(tc.output) == ReasonAgentProviderPolicyRefusal; got != tc.want {
			t.Errorf("Classify(%q) policy refusal = %v, want %v", tc.output, got, tc.want)
		}
	}
}

func TestNormalizeProviderPolicyRefusalFromOlderDaemon(t *testing.T) {
	const notice = "This content was flagged for possible cybersecurity risk. If this seems wrong, try rephrasing your request."
	for _, legacy := range []string{"", "agent_error", "agent_error.unknown", "agent_error.process_failure"} {
		if got := NormalizeDaemonReason(legacy, notice); got != ReasonAgentProviderPolicyRefusal {
			t.Errorf("%q: got %s", legacy, got)
		}
	}
	if got := NormalizeDaemonReason("timeout", notice); got != ReasonTimeout {
		t.Errorf("specific reason changed: %s", got)
	}
}
