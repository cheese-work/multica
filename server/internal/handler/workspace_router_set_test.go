package handler

import (
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/util"
)

// CHE-12670: only the primary, the fallback and overrides that still route
// make an agent a Router. The set logic is pure, so these need no database.

const (
	rsRouter   = "00000000-0000-4000-8000-000000000001"
	rsFallback = "00000000-0000-4000-8000-000000000002"
	rsEng      = "00000000-0000-4000-8000-000000000003"
	rsOther    = "00000000-0000-4000-8000-000000000004"
	rsDeadWF   = "00000000-0000-4000-8000-0000000000aa"
	rsLiveWF   = "00000000-0000-4000-8000-0000000000bb"
)

func rsID(t *testing.T, s string) pgtype.UUID {
	t.Helper()
	id, err := util.ParseUUID(s)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestRouterSource_NamesTheSettingForTheScope(t *testing.T) {
	cfg := RoutingAgentConfig{AgentID: rsRouter, FallbackAgentID: rsFallback, Overrides: map[string]string{
		rsLiveWF + ":todo": rsEng,
		rsDeadWF + ":todo": rsOther,
		"blocked":          rsOther,
	}}
	cases := []struct {
		name, scope, agent, want string
	}{
		{"primary", rsLiveWF, rsRouter, routerSourcePrimary},
		{"fallback", rsLiveWF, rsFallback, routerSourceFallback},
		{"own workflow override", rsLiveWF, rsEng, routerSourceOverride(rsLiveWF + ":todo")},
		{"other workflow override does not route here", rsLiveWF, rsOther, routerSourceOverride("blocked")},
		{"scoped override is not a source with no workflow", "", rsEng, ""},
		{"unrelated agent", rsLiveWF, "00000000-0000-4000-8000-0000000000ff", ""},
	}
	for _, tc := range cases {
		if got := routerSource(cfg, tc.scope, rsID(t, tc.agent)); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
	if got := routerSource(RoutingAgentConfig{Overrides: map[string]string{"todo": rsEng}}, "", rsID(t, rsEng)); got != "" {
		t.Errorf("routing off: got %q, want none", got)
	}
}

func TestRouterHasNoAuthorError_NamesAgentAndSetting(t *testing.T) {
	err := &routerHasNoAuthorError{AgentID: rsEng, Source: routerSourceOverride("wf:need_decision"), IssueType: "chore", Author: rsEng}
	msg := err.Error()
	for _, want := range []string{rsEng, `background_agents.routing.overrides["wf:need_decision"]`, `"chore"`, "capability_routing names author " + rsEng} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q lacks %q", msg, want)
		}
	}
	if strings.Contains(msg, "configure an author in capability routing") {
		t.Errorf("message still blames missing capability_routing: %q", msg)
	}
	if !isRouterHasNoAuthor(err) {
		t.Error("errors.Is must still match errRouterHasNoAuthor")
	}
	none := (&routerHasNoAuthorError{AgentID: rsEng, Source: routerSourcePrimary}).Error()
	if !strings.Contains(none, "names no author") {
		t.Errorf("message %q must say capability_routing names no author", none)
	}
}

func isRouterHasNoAuthor(err error) bool { return errors.Is(err, errRouterHasNoAuthor) }
