package workflowfailover

import (
	"fmt"
	"strings"
	"testing"
)

const (
	primary   = "a1111111-1111-4111-8111-11111111111b"
	alternate = "c2222222-2222-4222-8222-22222222222d"
	runtime   = "e3333333-3333-4333-8333-33333333333f"
)

func route(agent, rt string) string {
	return fmt.Sprintf(`{"agent_id":%q,"runtime_id":%q}`, agent, rt)
}

func config(enabled bool, routes string) string {
	return fmt.Sprintf(`{"enabled":%t,"routes":{%s}}`, enabled, routes)
}

func uuidN(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }

func TestParseAcceptsRoutesInOrder(t *testing.T) {
	second := uuidN(7)
	cfg, err := Parse([]byte(config(true, fmt.Sprintf(`%q:[%s,%s]`, primary, route(alternate, runtime), route(second, runtime)))))
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.Routes[primary]
	if !cfg.Enabled || len(got) != 2 || got[0] != (Alternative{AgentID: alternate, RuntimeID: runtime}) || got[1].AgentID != second {
		t.Fatalf("parsed %+v; want enabled with the configured order kept", cfg)
	}
}

func TestParseKeepsDisabledAndEmptyTables(t *testing.T) {
	for _, raw := range []string{
		config(false, ``),
		config(true, ``),
		config(false, fmt.Sprintf(`%q:[%s]`, primary, route(alternate, runtime))),
	} {
		if _, err := Parse([]byte(raw)); err != nil {
			t.Errorf("Parse(%s) = %v; want ok", raw, err)
		}
	}
	cfg, _ := Parse([]byte(config(false, fmt.Sprintf(`%q:[%s]`, primary, route(alternate, runtime)))))
	if cfg.Enabled {
		t.Fatal("enabled=false parsed as enabled")
	}
}

func TestParseRefusesMalformedConfig(t *testing.T) {
	okRoute := route(alternate, runtime)
	for name, raw := range map[string]string{
		"not an object":         `[]`,
		"null":                  `null`,
		"missing enabled":       `{"routes":{}}`,
		"missing routes":        `{"enabled":false}`,
		"enabled not a bool":    `{"enabled":"yes","routes":{}}`,
		"routes null":           `{"enabled":false,"routes":null}`,
		"unknown config key":    `{"enabled":false,"routes":{},"extra":1}`,
		"route not a list":      config(true, fmt.Sprintf(`%q:%s`, primary, okRoute)),
		"route null":            config(true, fmt.Sprintf(`%q:null`, primary)),
		"empty route":           config(true, fmt.Sprintf(`%q:[]`, primary)),
		"unknown route key":     config(true, fmt.Sprintf(`%q:[{"agent_id":%q,"runtime_id":%q,"x":1}]`, primary, alternate, runtime)),
		"missing runtime pin":   config(true, fmt.Sprintf(`%q:[{"agent_id":%q}]`, primary, alternate)),
		"null runtime pin":      config(true, fmt.Sprintf(`%q:[{"agent_id":%q,"runtime_id":null}]`, primary, alternate)),
		"missing agent":         config(true, fmt.Sprintf(`%q:[{"runtime_id":%q}]`, primary, runtime)),
		"primary not a uuid":    config(true, fmt.Sprintf(`"nope":[%s]`, okRoute)),
		"alternate not a uuid":  config(true, fmt.Sprintf(`%q:[%s]`, primary, route("nope", runtime))),
		"runtime not a uuid":    config(true, fmt.Sprintf(`%q:[%s]`, primary, route(alternate, "nope"))),
		"self route":            config(true, fmt.Sprintf(`%q:[%s]`, primary, route(primary, runtime))),
		"duplicate alternate":   config(true, fmt.Sprintf(`%q:[%s,%s]`, primary, okRoute, route(alternate, uuidN(9)))),
		"duplicate primary":     config(true, fmt.Sprintf(`%q:[%s],%q:[%s]`, primary, okRoute, strings.ToUpper(primary), okRoute)),
		"trailing data":         config(true, ``) + `{}`,
		"disabled still strict": config(false, fmt.Sprintf(`%q:[]`, primary)),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(raw)); err == nil {
				t.Fatalf("Parse(%s) succeeded", raw)
			}
		})
	}
}

func TestParseEnforcesBounds(t *testing.T) {
	alternatives := func(n int) string {
		parts := make([]string, n)
		for i := range parts {
			parts[i] = route(uuidN(1000+i), runtime)
		}
		return strings.Join(parts, ",")
	}
	if _, err := Parse([]byte(config(true, fmt.Sprintf(`%q:[%s]`, primary, alternatives(MaxAlternatives))))); err != nil {
		t.Fatalf("%d alternatives refused: %v", MaxAlternatives, err)
	}
	if _, err := Parse([]byte(config(true, fmt.Sprintf(`%q:[%s]`, primary, alternatives(MaxAlternatives+1))))); err == nil {
		t.Fatalf("%d alternatives accepted", MaxAlternatives+1)
	}
	primaries := func(n int) string {
		parts := make([]string, n)
		for i := range parts {
			parts[i] = fmt.Sprintf(`%q:[%s]`, uuidN(2000+i), route(alternate, runtime))
		}
		return strings.Join(parts, ",")
	}
	if _, err := Parse([]byte(config(true, primaries(MaxPrimaries)))); err != nil {
		t.Fatalf("%d primaries refused: %v", MaxPrimaries, err)
	}
	if _, err := Parse([]byte(config(true, primaries(MaxPrimaries+1)))); err == nil {
		t.Fatalf("%d primaries accepted", MaxPrimaries+1)
	}
}

func TestParseCanonicalisesUUIDs(t *testing.T) {
	cfg, err := Parse([]byte(config(true, fmt.Sprintf(`%q:[%s]`, strings.ToUpper(primary), route(strings.ToUpper(alternate), strings.ToUpper(runtime))))))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Routes[primary]; len(got) != 1 || got[0] != (Alternative{AgentID: alternate, RuntimeID: runtime}) {
		t.Fatalf("routes %+v; want lower-case canonical ids", cfg.Routes)
	}
}

func TestFromSettingsDefaultsToDisabled(t *testing.T) {
	for name, settings := range map[string]map[string]any{
		"nil map":   nil,
		"missing":   {},
		"null":      {SettingsKey: nil},
		"disabled":  {SettingsKey: map[string]any{"enabled": false, "routes": map[string]any{}}},
		"unrelated": {"capability_routing": map[string]any{}},
	} {
		cfg, err := FromSettings(settings)
		if err != nil || cfg.Enabled || len(cfg.Routes) != 0 {
			t.Errorf("%s: FromSettings = %+v, %v; want disabled, no error", name, cfg, err)
		}
	}
}

func TestFromSettingsFailsClosedOnMalformedStoredValue(t *testing.T) {
	for name, value := range map[string]any{
		"string":         "on",
		"bad route key":  map[string]any{"enabled": true, "routes": map[string]any{"nope": []any{}}},
		"unknown key":    map[string]any{"enabled": true, "routes": map[string]any{}, "extra": 1},
		"mismatched pin": map[string]any{"enabled": true, "routes": map[string]any{primary: []any{map[string]any{"agent_id": alternate}}}},
	} {
		cfg, err := FromSettings(map[string]any{SettingsKey: value})
		if err == nil || cfg.Enabled || len(cfg.Routes) != 0 {
			t.Errorf("%s: FromSettings = %+v, %v; want disabled with a diagnostic", name, cfg, err)
		}
	}
}

func TestFromSettingsReadsAnEnabledTable(t *testing.T) {
	cfg, err := FromSettings(map[string]any{SettingsKey: map[string]any{
		"enabled": true,
		"routes":  map[string]any{primary: []any{map[string]any{"agent_id": alternate, "runtime_id": runtime}}},
	}})
	if err != nil || !cfg.Enabled || len(cfg.Routes[primary]) != 1 {
		t.Fatalf("FromSettings = %+v, %v", cfg, err)
	}
}
