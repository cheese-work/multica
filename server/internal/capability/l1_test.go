package capability

import "testing"

func TestL1Table(t *testing.T) {
	cases := []struct {
		p       Provider
		s       Surface
		control bool
		allowed bool
		def     Value
	}{
		{ProviderClaude, SurfaceIssue, true, true, ValueOn},
		{ProviderClaude, SurfaceAutopilot, true, true, ValueOn},
		{ProviderClaude, SurfaceDM, true, true, ValueOn},
		{ProviderCodex, SurfaceIssue, true, true, ValueOff},
		{ProviderCodex, SurfaceAutopilot, true, true, ValueOff},
		{ProviderCodex, SurfaceDM, true, false, ValueOff}, // CHE-778
		{ProviderAntigravity, SurfaceIssue, false, false, ValueInherit},
		{ProviderAntigravity, SurfaceAutopilot, false, false, ValueInherit},
		{ProviderAntigravity, SurfaceDM, false, false, ValueInherit},
		{"hermes", SurfaceIssue, false, false, ValueInherit},
		{"hermes", SurfaceDM, false, false, ValueInherit},
	}
	for _, c := range cases {
		got := L1(c.p, c.s)
		want := L1Entry{Controlled: c.control, Allowed: c.allowed, Default: c.def}
		if got != want {
			t.Errorf("L1(%s,%s) = %+v, want %+v", c.p, c.s, got, want)
		}
	}
}

// A controlled provider on an unknown surface fails closed.
func TestL1UnknownSurfaceFailsClosed(t *testing.T) {
	for _, p := range []Provider{ProviderClaude, ProviderCodex} {
		got := L1(p, "")
		if !got.Controlled || got.Allowed || got.Default != ValueOff {
			t.Errorf("L1(%s, \"\") = %+v", p, got)
		}
	}
}
