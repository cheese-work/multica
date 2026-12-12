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

func TestRouterSources_AuthorOverrideDoesNotPoison(t *testing.T) {
	cfg := RoutingAgentConfig{AgentID: rsRouter, Overrides: map[string]string{rsDeadWF + ":need_decision": rsEng}}
	authors := map[pgtype.UUID]string{rsID(t, rsEng): "capability_routing.chore.author"}

	got := routerSources(cfg, authors, nil)

	if _, poisoned := got[rsID(t, rsEng)]; poisoned {
		t.Fatalf("author %s is a Router through an override: %v", rsEng, got)
	}
	if got[rsID(t, rsRouter)] != routerSourcePrimary {
		t.Fatalf("the primary must stay a Router: %v", got)
	}
}

func TestRouterSources_OverrideOfUnusedWorkflowIsIgnored(t *testing.T) {
	cfg := RoutingAgentConfig{AgentID: rsRouter, Overrides: map[string]string{
		rsDeadWF + ":need_decision": rsOther,
		rsLiveWF + ":todo":          rsEng,
		"blocked":                   rsFallback,
	}}
	live := func(key string) bool { return !strings.HasPrefix(key, rsDeadWF) }

	got := routerSources(cfg, nil, live)

	if _, ok := got[rsID(t, rsOther)]; ok {
		t.Errorf("an override of an unused workflow made %s a Router: %v", rsOther, got)
	}
	if got[rsID(t, rsEng)] != routerSourceOverride(rsLiveWF+":todo") {
		t.Errorf("a live scoped override still routes: %v", got)
	}
	if got[rsID(t, rsFallback)] != routerSourceOverride("blocked") {
		t.Errorf("a status-wide override still routes: %v", got)
	}
}

// An override of a step that is not a routing step does not route, so its agent
// is no Router even on a live workflow.
func TestRouterSources_NonRoutingStepOverrideIsIgnored(t *testing.T) {
	cfg := RoutingAgentConfig{AgentID: rsRouter, Statuses: []string{"todo", "need_decision"}, Overrides: map[string]string{
		rsLiveWF + ":in_progress": rsOther,
		"in_review":               rsFallback,
		rsLiveWF + ":todo":        rsEng,
	}}

	got := routerSources(cfg, nil, func(string) bool { return true })

	if _, ok := got[rsID(t, rsOther)]; ok {
		t.Errorf("an in_progress override made %s a Router: %v", rsOther, got)
	}
	if _, ok := got[rsID(t, rsFallback)]; ok {
		t.Errorf("a bare in_review override made %s a Router: %v", rsFallback, got)
	}
	if got[rsID(t, rsEng)] != routerSourceOverride(rsLiveWF+":todo") {
		t.Errorf("an override of a routing step still routes: %v", got)
	}
}

func TestRouterSources_PrimaryAndFallbackAlwaysRouters(t *testing.T) {
	cfg := RoutingAgentConfig{AgentID: rsRouter, FallbackAgentID: rsEng}
	// Even when named as an author: a Router never implements (CHE-12075).
	got := routerSources(cfg, map[pgtype.UUID]string{rsID(t, rsRouter): "capability_routing.feat.author", rsID(t, rsEng): "capability_routing.feat.author"}, nil)
	if got[rsID(t, rsRouter)] != routerSourcePrimary || got[rsID(t, rsEng)] != routerSourceFallback {
		t.Fatalf("got %v", got)
	}
}

func TestRouterSources_RoutingOffMeansNoRouters(t *testing.T) {
	if got := routerSources(RoutingAgentConfig{Overrides: map[string]string{"todo": rsEng}}, nil, nil); len(got) != 0 {
		t.Fatalf("got %v, want none", got)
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
