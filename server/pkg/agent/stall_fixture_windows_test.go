package agent

import "testing"

func stalledChild(t *testing.T) (string, string, func()) {
	t.Helper()
	t.Skip("POSIX shell fixture")
	return "", "", func() {}
}
