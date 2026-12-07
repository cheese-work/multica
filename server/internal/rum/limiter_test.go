package rum

import (
	"testing"
	"time"
)

func TestInstallationLimitBoundsAggregateRequestsAndBytes(t *testing.T) {
	limiter := NewLimiter()
	now := time.Unix(1_800_000_000, 0)
	for i := 0; i < InstallationRequestLimit; i++ {
		if !limiter.AllowInstallation(1, now) {
			t.Fatalf("request %d unexpectedly refused", i+1)
		}
	}
	if limiter.AllowInstallation(1, now) {
		t.Fatal("request beyond installation ceiling was accepted")
	}
	if limiter.AllowInstallation(InstallationByteLimit+1, now.Add(time.Minute)) {
		t.Fatal("request beyond installation byte ceiling was accepted")
	}
	if !limiter.AllowInstallation(InstallationByteLimit, now.Add(time.Minute)) {
		t.Fatal("byte ceiling was not reset with the window")
	}
	if limiter.AllowInstallation(1, now.Add(time.Minute)) {
		t.Fatal("request beyond installation byte ceiling was accepted")
	}
}
