package handler

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

// setCardLint stores decision_card_lint_mode for the test workspace.
func setCardLint(t *testing.T, mode string) {
	t.Helper()
	ctx := context.Background()
	if _, err := testPool.Exec(ctx, `UPDATE workspace SET settings = COALESCE(settings, '{}') || jsonb_build_object('decision_card_lint_mode', $1::text) WHERE id = $2`, mode, testWorkspaceID); err != nil {
		t.Fatalf("set decision_card_lint_mode: %v", err)
	}
	t.Cleanup(func() {
		testPool.Exec(ctx, `UPDATE workspace SET settings = settings - 'decision_card_lint_mode' WHERE id = $1`, testWorkspaceID)
	})
}

// weakConAsk is a card whose first option has only a time con.
func weakConAsk(fixture requestCoreFixture) map[string]any {
	ask := fixture.newShapeAsk()
	ask["options"].([]any)[0].(map[string]any)["cons"] = []string{"Takes 1 minute of your time"}
	return ask
}

func TestDecisionRequestCardLintBlockWarnOff(t *testing.T) {
	setCannotDo(t, "off", "")
	t.Run("block refuses with code and field path", func(t *testing.T) {
		setCardLint(t, "block")
		fixture := newRequestCoreFixture(t, false)
		res := testutil.Call(t, testHandler.RequestDecision, fixture.askRequest(t, weakConAsk(fixture))).Want(http.StatusBadRequest)
		if !strings.Contains(res.Text(), "ask.options[0].cons weak_cons:") {
			t.Errorf("400 body lacks code and field path: %s", res.Text())
		}
		fixture.assertCounts(t, 0)
	})
	t.Run("warn creates the card with a hint", func(t *testing.T) {
		setCardLint(t, "warn")
		fixture := newRequestCoreFixture(t, false)
		var created struct {
			Hints []string `json:"hints"`
		}
		testutil.Call(t, testHandler.RequestDecision, fixture.askRequest(t, weakConAsk(fixture))).Want(http.StatusCreated).JSON(&created)
		if len(created.Hints) == 0 || !strings.Contains(strings.Join(created.Hints, "\n"), "weak_cons") {
			t.Errorf("hints = %q, want weak_cons", created.Hints)
		}
	})
	t.Run("off leaves today's behaviour", func(t *testing.T) {
		fixture := newRequestCoreFixture(t, false)
		var created struct {
			Hints []string `json:"hints"`
		}
		testutil.Call(t, testHandler.RequestDecision, fixture.askRequest(t, weakConAsk(fixture))).Want(http.StatusCreated).JSON(&created)
		if strings.Contains(strings.Join(created.Hints, "\n"), "weak_cons") {
			t.Errorf("off must not lint: %q", created.Hints)
		}
	})
}

func TestValidateCardLintSetting(t *testing.T) {
	for value, ok := range map[string]any{"off": true, "warn": true, "block": true, "on": false, "": false} {
		if err := validateCardLintSetting(map[string]any{"decision_card_lint_mode": value}); (err == nil) != ok.(bool) {
			t.Errorf("%q: err = %v, want ok=%v", value, err, ok)
		}
	}
	if err := validateCardLintSetting(map[string]any{"decision_card_lint_mode": nil}); err == nil {
		t.Error("null must be refused")
	}
	if err := validateCardLintSetting(map[string]any{}); err != nil {
		t.Errorf("absent key must be valid: %v", err)
	}
}

func TestDecisionRequestCardLintAddsMissingMention(t *testing.T) {
	setCannotDo(t, "off", "")
	askComment := func(t *testing.T, fixture requestCoreFixture) string {
		t.Helper()
		var content string
		if err := testPool.QueryRow(context.Background(), `SELECT content FROM comment WHERE issue_id = $1 AND decision_request_id IS NOT NULL`, fixture.issueID).Scan(&content); err != nil {
			t.Fatalf("read ask comment: %v", err)
		}
		return content
	}
	for _, mode := range []string{"warn", "block"} {
		t.Run(mode+" adds the human mention", func(t *testing.T) {
			setCardLint(t, mode)
			fixture := newRequestCoreFixture(t, false)
			testutil.Call(t, testHandler.RequestDecision, fixture.askRequest(t, fixture.newShapeAsk())).Want(http.StatusCreated)
			if got := askComment(t, fixture); !strings.Contains(got, "mention://member/"+fixture.humanID+")") {
				t.Errorf("ask comment lacks the human mention: %s", got)
			}
		})
	}
	t.Run("off leaves the comment as written", func(t *testing.T) {
		fixture := newRequestCoreFixture(t, false)
		testutil.Call(t, testHandler.RequestDecision, fixture.askRequest(t, fixture.newShapeAsk())).Want(http.StatusCreated)
		if got := askComment(t, fixture); strings.Contains(got, "mention://member/"+fixture.humanID+")") {
			t.Errorf("off must not add a mention: %s", got)
		}
	})
}

// productDirectionRequest files the ask as class product_direction.
func (fixture requestCoreFixture) productDirectionRequest(t *testing.T, ask map[string]any) *http.Request {
	t.Helper()
	request := fixture.apiRequest()
	request.Body = ioBody(mustDecisionJSON(t, map[string]any{"issue_id": fixture.issueID, "session_id": fixture.sessionID, "escalation_class": "product_direction", "ask": ask}))
	return request
}

// CHE-13156: a product_direction card that only keeps, closes, parks or waives
// agent-owned work is refused in block mode; a real product choice is sent.
func TestDecisionRequestCardLintRefusesLifecycleOnlyProductDirection(t *testing.T) {
	setCannotDo(t, "off", "")
	setCardLint(t, "block")
	t.Run("keep or waive with an inert default is refused", func(t *testing.T) {
		fixture := newRequestCoreFixture(t, false)
		ask := fixture.newShapeAsk()
		ask["default_if_no_reply"] = "No action until you pick."
		res := testutil.Call(t, testHandler.RequestDecision, fixture.productDirectionRequest(t, ask)).Want(http.StatusBadRequest)
		if !strings.Contains(res.Text(), "ask.decision agent_ownable_direction:") {
			t.Errorf("400 body lacks the code and field path: %s", res.Text())
		}
		fixture.assertCounts(t, 0)
	})
	t.Run("a genuine product choice is sent", func(t *testing.T) {
		fixture := newRequestCoreFixture(t, false)
		ask := fixture.newShapeAsk()
		ask["decision"] = "Which direction should the roadmap take first?"
		options := ask["options"].([]any)
		options[0].(map[string]any)["label"], options[0].(map[string]any)["what_happens"] = "Mobile first", "The roadmap starts with the mobile app."
		options[1].(map[string]any)["label"], options[1].(map[string]any)["what_happens"] = "Web first", "The roadmap starts with the web app."
		ask["recommendation"], ask["recommended_option"] = "Mobile first", "Mobile first"
		ask["default_if_no_reply"] = "No action until you pick."
		testutil.Call(t, testHandler.RequestDecision, fixture.productDirectionRequest(t, ask)).Want(http.StatusCreated)
	})
	t.Run("the same card as class reversible is not linted by this rule", func(t *testing.T) {
		fixture := newRequestCoreFixture(t, false)
		testutil.Call(t, testHandler.RequestDecision, fixture.askRequest(t, fixture.newShapeAsk())).Want(http.StatusCreated)
	})
}
