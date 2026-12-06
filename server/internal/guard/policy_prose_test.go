package guard

import (
	"strings"
	"testing"
)

func TestProseGuardPolicyValidation(t *testing.T) {
	t.Run("absent prose section defaults off", func(t *testing.T) {
		pol, err := ParsePolicy([]byte(`{"version":1,"plugins":[]}`))
		if err != nil {
			t.Fatalf("ParsePolicy: %v", err)
		}
		if pol.Prose != nil {
			t.Fatalf("Prose = %+v, want nil", pol.Prose)
		}
		if pol.SHA256() == "" {
			t.Fatal("SHA256() empty on parsed policy")
		}
	})

	t.Run("valid shadow and deny prose sections", func(t *testing.T) {
		raw := `{"version":1,"plugins":[],"prose":{"version":1,"mode":"deny","active_deny_rules":["semicolon"],"checker_sha256":"` + strings.Repeat("a", 64) + `","timeout_ms":1500}}`
		pol, err := ParsePolicy([]byte(raw))
		if err != nil {
			t.Fatalf("ParsePolicy: %v", err)
		}
		if pol.Prose == nil || pol.Prose.Mode != "deny" || len(pol.Prose.ActiveDenyRules) != 1 {
			t.Fatalf("Prose = %+v", pol.Prose)
		}
		resolved := pol.Resolve(Target{Repo: "acme/app"})
		if resolved.Prose == nil || resolved.Prose.Mode != "deny" || resolved.SHA256() != pol.SHA256() {
			t.Fatalf("Resolve lost Prose or SHA256: %+v sha=%q", resolved.Prose, resolved.SHA256())
		}
	})

	for name, raw := range map[string]string{
		"unsupported prose version": `{"version":1,"plugins":[],"prose":{"version":2,"mode":"shadow"}}`,
		"unknown prose mode":        `{"version":1,"plugins":[],"prose":{"version":1,"mode":"warn"}}`,
		"invalid rule token":        `{"version":1,"plugins":[],"prose":{"version":1,"mode":"deny","active_deny_rules":["BAD RULE"]}}`,
		"bad checker digest":        `{"version":1,"plugins":[],"prose":{"version":1,"mode":"shadow","checker_sha256":"1234"}}`,
		"negative timeout":          `{"version":1,"plugins":[],"prose":{"version":1,"mode":"shadow","timeout_ms":-5}}`,
		"excessive timeout":         `{"version":1,"plugins":[],"prose":{"version":1,"mode":"shadow","timeout_ms":99999}}`,
		"unknown prose field":       `{"version":1,"plugins":[],"prose":{"version":1,"mode":"shadow","script":"bad.py"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ParsePolicy([]byte(raw)); err == nil {
				t.Fatalf("ParsePolicy(%s) succeeded, want validation error", name)
			}
		})
	}
}
