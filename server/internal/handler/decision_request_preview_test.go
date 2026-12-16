package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/testutil"
)

func previewDecisionRequestForTest(id string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := newRequest(http.MethodGet, "/api/decision-requests/"+id+"/preview", nil)
	r = withURLParam(r, "id", id)
	testHandler.GetDecisionRequestPreview(w, r)
	return w
}

func TestDecisionRequestCardLinkFallsBackWithoutPingMessage(test *testing.T) {
	sessionID := parseUUID("00000000-0000-4000-8000-000000000001")
	if got, want := decisionRequestCardLink("", "workspace", sessionID, pgtype.UUID{}), "/workspace/chat?session=00000000-0000-4000-8000-000000000001"; got != want {
		test.Fatalf("fallback card link = %q, want %q", got, want)
	}
}

func TestGetDecisionRequestPreview(test *testing.T) {
	fixture := newRequestCoreFixture(test, false)
	var created map[string]any
	testutil.Call(test, testHandler.RequestDecision, fixture.apiRequest()).Want(http.StatusCreated).JSON(&created)
	requestID := created["id"].(string)

	test.Run("authorized member gets human-readable scoped preview", func(test *testing.T) {
		w := previewDecisionRequestForTest(requestID)
		if w.Code != http.StatusOK {
			test.Fatalf("status %d: %s", w.Code, w.Body.String())
		}
		var preview map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &preview); err != nil {
			test.Fatal(err)
		}
		for _, key := range []string{"id", "issue_id", "issue_identifier", "decision", "escalation_class", "status", "chat_session_id", "ping_message_id", "card_link"} {
			if _, ok := preview[key]; !ok {
				test.Errorf("missing %q in preview: %+v", key, preview)
			}
		}
		if preview["id"] != requestID || preview["issue_id"] != fixture.issueID || preview["decision"] != fixture.input().Ask {
			test.Fatalf("unexpected preview: %+v", preview)
		}
		messageID := preview["ping_message_id"].(string)
		if !strings.Contains(preview["card_link"].(string), "message="+messageID) {
			test.Fatalf("card_link does not target ping message %q: %q", messageID, preview["card_link"])
		}
	})

	test.Run("unknown request is 404", func(test *testing.T) {
		w := previewDecisionRequestForTest("00000000-0000-4000-8000-000000000000")
		if w.Code != http.StatusNotFound {
			test.Fatalf("status %d, want 404: %s", w.Code, w.Body.String())
		}
	})

	test.Run("non-member workspace is 404 without decision text", func(test *testing.T) {
		request := newRequest(http.MethodGet, "/api/decision-requests/"+requestID+"/preview", nil)
		request = withURLParam(request, "id", requestID)
		request.Header.Set("X-Workspace-ID", "00000000-0000-4000-8000-000000000000")
		w := httptest.NewRecorder()
		testHandler.GetDecisionRequestPreview(w, request)
		if w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), fixture.input().Ask) {
			test.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
	})
}

func TestGetDecisionRequestPreviewHidesPrivateProjectAsk(test *testing.T) {
	private := newPrivateProjectFixture(test)
	fixture := newRequestCoreFixture(test, false)
	dbfx.Exec(test, `UPDATE issue SET project_id = $2 WHERE id = $1`, fixture.issueID, private.projectID)
	var created map[string]any
	testutil.Call(test, testHandler.RequestDecision, fixture.apiRequest()).Want(http.StatusCreated).JSON(&created)
	requestID := created["id"].(string)

	request := newRequest(http.MethodGet, "/api/decision-requests/"+requestID+"/preview", nil)
	request = withURLParam(asUser(request, private.outsider), "id", requestID)
	w := httptest.NewRecorder()
	testHandler.GetDecisionRequestPreview(w, request)
	if w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), fixture.input().Ask) {
		test.Fatalf("status=%d body=%s; want 404 without decision text", w.Code, w.Body.String())
	}
}
