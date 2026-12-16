//go:build !linux && !darwin

package daemon

// probeFilesystems has no portable statfs here, so the breaker watches
// nothing and never holds claims on this platform.
func probeFilesystems(paths []string) []fsSample { return nil }
