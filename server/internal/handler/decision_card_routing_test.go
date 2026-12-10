package handler

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
)

// CHE-12192: card routing guards. Each runs with decision_card_lint_mode unset
// (off): a refused card is refused in every workspace.

func passkeyPromiseAsk(fixture requestCoreFixture) map[string]any {
	ask := fixture.newShapeAsk()
	ask["options"].([]any)[0].(map[string]any)["what_happens"] = "Approve now. The passkey card applies the patch."
	return ask
}

func androidDeviceAsk(fixture requestCoreFixture) map[string]any {
	ask := fixture.newShapeAsk()
	ask["decision"] = "Provide access to a test phone for the Android proof?"
	return ask
}

// seedAndroidDeviceSquad adds an active squad that owns Android devices and removes it at cleanup.
func seedAndroidDeviceSquad(t *testing.T, name, description string) string {
	t.Helper()
	id := dbfx.Squad(t, name+" "+workflowTestSuffix(), seededReadyAgentID(t), testutil.Cols{"description": description})
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM squad WHERE id = $1`, util.MustParseUUID(id))
	})
	return id
}

func TestDecisionRequestRefusesUnboundPasskeyPromise(t *testing.T) {
	setCannotDo(t, "off", "")
	fixture := newRequestCoreFixture(t, false)
	res := testutil.Call(t, testHandler.RequestDecision, fixture.askRequest(t, passkeyPromiseAsk(fixture))).Want(http.StatusBadRequest)
	for _, want := range []string{"unbound_passkey_promise", "ask.options[0].what_happens", "--action-file", "multica decision propose"} {
		if !strings.Contains(res.Text(), want) {
			t.Errorf("400 body lacks %q: %s", want, res.Text())
		}
	}
	fixture.assertCounts(t, 0)
}

func TestDecisionRequestAllowsCardWithoutPasskeyPromise(t *testing.T) {
	setCannotDo(t, "off", "")
	fixture := newRequestCoreFixture(t, false)
	testutil.Call(t, testHandler.RequestDecision, fixture.askRequest(t, fixture.newShapeAsk())).Want(http.StatusCreated)
}

func TestDecisionRequestRefusesAndroidDeviceAskWhenSquadExists(t *testing.T) {
	setCannotDo(t, "off", "")
	squadID := seedAndroidDeviceSquad(t, "android device squad", "Owns the connected phones")
	fixture := newRequestCoreFixture(t, false)
	res := testutil.Call(t, testHandler.RequestDecision, fixture.askRequest(t, androidDeviceAsk(fixture))).Want(http.StatusBadRequest)
	for _, want := range []string{"android_device_squad_bypass", "ask.decision", squadID, "--until-issue"} {
		if !strings.Contains(res.Text(), want) {
			t.Errorf("400 body lacks %q: %s", want, res.Text())
		}
	}
	fixture.assertCounts(t, 0)
}

func TestDecisionRequestAllowsAndroidDeviceAskWithoutSquad(t *testing.T) {
	setCannotDo(t, "off", "")
	fixture := newRequestCoreFixture(t, false)
	testutil.Call(t, testHandler.RequestDecision, fixture.askRequest(t, androidDeviceAsk(fixture))).Want(http.StatusCreated)
}

func TestDecisionRequestAllowsHumanOnlyAskWhenAndroidSquadExists(t *testing.T) {
	setCannotDo(t, "off", "")
	seedAndroidDeviceSquad(t, "android device squad", "")
	fixture := newRequestCoreFixture(t, false)
	ask := fixture.newShapeAsk()
	ask["decision"] = "Provide the billing account for the paid plan?"
	testutil.Call(t, testHandler.RequestDecision, fixture.askRequest(t, ask)).Want(http.StatusCreated)
}
