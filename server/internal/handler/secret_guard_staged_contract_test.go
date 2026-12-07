//go:build secretguard_contract

package handler

import (
	"bytes"
	"encoding/base64"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/entitlement"
	"github.com/multica-ai/multica/server/internal/testutil"
)

func safeSecretGuardResponse(body, credential string) string {
	return strings.ReplaceAll(body, credential, "[redacted]")
}

// These contracts describe the Stage 1 refusal boundary before guard
// implementation. Run explicitly with -tags=secretguard_contract; they are
// intentionally excluded from the default suite while the guard is absent.
func TestSecretGuardIssueCreateCredentialContract(t *testing.T) {
	credential := "ghp_" + strings.Repeat("k", 36)
	title := "credential " + credential
	t.Cleanup(func() {
		testPool.Exec(t.Context(), `DELETE FROM issue WHERE workspace_id = $1 AND title = $2`, testWorkspaceID, title)
	})
	response := testutil.Call(t, testHandler.CreateIssue, newRequest(http.MethodPost,
		"/api/issues?workspace_id="+testWorkspaceID,
		map[string]any{"title": title, "description": "ordinary description"},
	))
	if response.Code != http.StatusUnprocessableEntity {
		t.Errorf("credential issue create = %d %s, want safe 422 refusal", response.Code, safeSecretGuardResponse(response.Body.String(), credential))
	}
	if strings.Contains(response.Body.String(), credential) {
		t.Error("issue-create refusal echoed the credential")
	}
	if got := dbfx.Count(t, `SELECT count(*) FROM issue WHERE workspace_id = $1 AND title = $2`, testWorkspaceID, title); got != 0 {
		t.Errorf("matching issues after refusal = %d, want 0", got)
	}
}

func TestSecretGuardIssueDescriptionAndBatchCredentialContracts(t *testing.T) {
	issueID := dbfx.Issue(t, "secret guard batch seed", nil)
	t.Cleanup(func() { testPool.Exec(t.Context(), `DELETE FROM issue WHERE id = $1`, issueID) })
	var original string
	dbfx.QueryRow(t, `SELECT COALESCE(description, '') FROM issue WHERE id = $1`, issueID).Scan(&original)
	credential := "ghp_" + strings.Repeat("m", 36)

	description := testutil.Call(t, testHandler.UpdateIssue, withURLParam(newRequest(http.MethodPut,
		"/api/issues/"+issueID, map[string]any{"description": "credential " + credential}), "id", issueID))
	if description.Code != http.StatusUnprocessableEntity || strings.Contains(description.Body.String(), credential) {
		t.Errorf("credential description update = %d %s, want safe 422 refusal", description.Code, safeSecretGuardResponse(description.Body.String(), credential))
	}
	var afterDescription string
	dbfx.QueryRow(t, `SELECT COALESCE(description, '') FROM issue WHERE id = $1`, issueID).Scan(&afterDescription)
	if afterDescription != original {
		t.Errorf("description after refusal = %q, want original %q", afterDescription, original)
	}

	batch := testutil.Call(t, testHandler.BatchUpdateIssues, newRequest(http.MethodPut,
		"/api/issues/batch", map[string]any{"issue_ids": []string{issueID}, "updates": map[string]any{"description": "credential " + credential}}))
	if batch.Code != http.StatusUnprocessableEntity || strings.Contains(batch.Body.String(), credential) {
		t.Errorf("credential batch update = %d %s, want safe 422 refusal", batch.Code, safeSecretGuardResponse(batch.Body.String(), credential))
	}
	var afterBatch string
	dbfx.QueryRow(t, `SELECT COALESCE(description, '') FROM issue WHERE id = $1`, issueID).Scan(&afterBatch)
	if afterBatch != original {
		t.Errorf("description after batch refusal = %q, want original %q", afterBatch, original)
	}
}

func TestSecretGuardDecisionRequestCredentialContract(t *testing.T) {
	fixture := newSingleCallFixture(t)
	credential := "ghp_" + strings.Repeat("n", 36)
	ask := fixture.details
	ask.Decision = "Apply this change using token " + credential
	body := fixture.body()
	body["ask"] = ask

	response := testutil.Call(t, testHandler.RequestDecision, fixture.call(body))
	if response.Code != http.StatusUnprocessableEntity {
		t.Errorf("credential decision request = %d, want safe 422 refusal", response.Code)
	}
	if strings.Contains(response.Body.String(), credential) || strings.Contains(response.Body.String(), base64.StdEncoding.EncodeToString([]byte(credential))) {
		t.Error("decision request refusal echoed the credential")
	}
	if requests := dbfx.Count(t, `SELECT count(*) FROM decision_request WHERE issue_id = $1`, fixture.issueID); requests != 0 {
		t.Errorf("decision requests after refusal = %d, want 0", requests)
	}
	comments, messages, pings := fixture.counts(t)
	if comments != 0 || messages != 0 || pings != 0 {
		t.Errorf("secondary writes after refusal: comments=%d messages=%d pings=%d; want none", comments, messages, pings)
	}
}

func TestSecretGuardChatReplayCredentialContract(t *testing.T) {
	dm := newAttentionDM(t)
	const clientMessageID = "secret-guard-replay"
	first := dm.sendWith(t, "ordinary message", map[string]any{"client_message_id": clientMessageID})
	if first.Code != http.StatusCreated {
		t.Fatalf("authorized initial chat send = %d, want 201", first.Code)
	}
	credential := "ghp_" + strings.Repeat("r", 36)
	replay := dm.sendWith(t, "copied token: "+credential, map[string]any{"client_message_id": clientMessageID})
	if replay.Code != http.StatusUnprocessableEntity {
		t.Errorf("credential chat replay = %d, want safe 422 refusal", replay.Code)
	}
	if strings.Contains(replay.Body.String(), credential) {
		t.Error("chat replay refusal echoed the credential")
	}
	if got := dbfx.Count(t, `SELECT count(*) FROM chat_message WHERE chat_session_id = $1 AND role = 'user'`, dm.sessionID); got != 1 {
		t.Errorf("user messages after credential replay = %d, want original only", got)
	}
	if got := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE chat_session_id = $1`, dm.sessionID); got != 1 {
		t.Errorf("tasks after credential replay = %d, want original only", got)
	}
}

func TestSecretGuardCommentDecisionIntentCredentialContract(t *testing.T) {
	fixture := newIntentFixture(t)
	credential := "ghp_" + strings.Repeat("s", 36)
	response := fixture.post(t, "task_token", fixture.taskID, fixture.mention()+" Please use token "+credential, nil)
	if response.Code != http.StatusUnprocessableEntity {
		t.Errorf("credential decision-intent comment = %d, want safe 422 refusal", response.Code)
	}
	if strings.Contains(response.Body.String(), credential) {
		t.Error("decision-intent refusal echoed the credential")
	}
	if got := dbfx.Count(t, `SELECT count(*) FROM comment WHERE issue_id = $1`, fixture.issueID); got != 0 {
		t.Errorf("comments after refusal = %d, want 0", got)
	}
	if got := dbfx.Count(t, `SELECT count(*) FROM decision_intent WHERE issue_id = $1`, fixture.issueID); got != 0 {
		t.Errorf("decision intents after refusal = %d, want 0", got)
	}
	if got := dbfx.Count(t, `SELECT count(*) FROM decision_intent_target target JOIN decision_intent intent ON intent.id = target.decision_intent_id WHERE intent.issue_id = $1`, fixture.issueID); got != 0 {
		t.Errorf("decision-intent targets after refusal = %d, want 0", got)
	}
}

func TestSecretGuardChatAttachmentFilenameCredentialContract(t *testing.T) {
	dm := newAttentionDM(t)
	credential := "ghp_" + strings.Repeat("t", 36)
	attachmentID := dbfx.Insert(t, "attachment", map[string]any{
		"workspace_id": testWorkspaceID, "chat_session_id": dm.sessionID,
		"uploader_type": "member", "uploader_id": testUserID,
		"filename": "notes-" + credential + ".txt", "url": "https://cdn.example/secret-guard.txt",
		"content_type": "text/plain", "size_bytes": 12,
	})
	t.Cleanup(func() { testPool.Exec(t.Context(), `DELETE FROM attachment WHERE id = $1`, attachmentID) })
	response := dm.sendWith(t, "review this file", map[string]any{"attachment_ids": []string{attachmentID}})
	if response.Code != http.StatusUnprocessableEntity {
		t.Errorf("credential chat attachment = %d, want safe 422 refusal", response.Code)
	}
	if strings.Contains(response.Body.String(), credential) {
		t.Error("chat attachment refusal echoed the credential")
	}
	if got := dbfx.Count(t, `SELECT count(*) FROM chat_message WHERE chat_session_id = $1 AND role = 'user'`, dm.sessionID); got != 0 {
		t.Errorf("user messages after refusal = %d, want 0", got)
	}
	if got := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE chat_session_id = $1`, dm.sessionID); got != 0 {
		t.Errorf("tasks after refusal = %d, want 0", got)
	}
	if got := dbfx.Count(t, `SELECT count(*) FROM attachment WHERE id = $1 AND chat_message_id IS NULL`, attachmentID); got != 1 {
		t.Errorf("unlinked attachment rows after refusal = %d, want 1", got)
	}
}

func TestSecretGuardCommentCopiedTextCredentialContract(t *testing.T) {
	issueID := dbfx.Issue(t, "secret guard copied comment contract", nil)
	t.Cleanup(func() { testPool.Exec(t.Context(), `DELETE FROM issue WHERE id = $1`, issueID) })
	credential := "ghp_" + strings.Repeat("u", 36)
	response := testutil.Call(t, testHandler.CreateComment, withURLParam(newRequest(http.MethodPost,
		"/api/issues/"+issueID+"/comments", map[string]any{"content": "copied text: " + credential}), "id", issueID))
	if response.Code != http.StatusUnprocessableEntity {
		t.Errorf("credential copied comment = %d, want safe 422 refusal", response.Code)
	}
	if strings.Contains(response.Body.String(), credential) {
		t.Error("copied-comment refusal echoed the credential")
	}
	if got := dbfx.Count(t, `SELECT count(*) FROM comment WHERE issue_id = $1`, issueID); got != 0 {
		t.Errorf("comments after refusal = %d, want 0", got)
	}
}

func TestSecretGuardUploadRevisionCredentialContract(t *testing.T) {
	withMockStorage(t)
	store := testHandler.Storage.(*mockStorage)
	issueID := dbfx.Issue(t, "secret guard upload revision contract", nil)
	t.Cleanup(func() { testPool.Exec(t.Context(), `DELETE FROM issue WHERE id = $1`, issueID) })
	_, original := uploadRev(t, issueID, "notes.md", "ordinary notes\n", "")
	var originalHash string
	dbfx.QueryRow(t, `SELECT sha256 FROM attachment WHERE id = $1`, original.ID).Scan(&originalHash)
	credential := "ghp_" + strings.Repeat("v", 36)
	response, _ := uploadRev(t, issueID, "notes.md", "copied credential: "+credential, original.ID)
	if response.Code != http.StatusUnprocessableEntity {
		t.Errorf("credential replacement upload = %d, want safe 422 refusal", response.Code)
	}
	if strings.Contains(response.Body.String(), credential) {
		t.Error("replacement upload refusal echoed the credential")
	}
	if got := dbfx.Count(t, `SELECT count(*) FROM attachment WHERE issue_id = $1`, issueID); got != 1 {
		t.Errorf("attachments after refused replacement = %d, want original only", got)
	}
	if got := dbfx.Count(t, `SELECT count(*) FROM attachment WHERE id = $1 AND revision = 1 AND revision_of IS NULL`, original.ID); got != 1 {
		t.Errorf("original revision after refusal = %d matching rows, want 1", got)
	}
	var hashAfter string
	dbfx.QueryRow(t, `SELECT sha256 FROM attachment WHERE id = $1`, original.ID).Scan(&hashAfter)
	if hashAfter != originalHash {
		t.Errorf("original revision hash after refusal = %q, want unchanged %q", hashAfter, originalHash)
	}
	store.mu.Lock()
	storedObjects := len(store.files)
	store.mu.Unlock()
	if storedObjects != 1 {
		t.Errorf("stored objects after refused replacement = %d, want original only", storedObjects)
	}
}

func TestSecretGuardUploadCredentialRefusedBeforeQuotaContract(t *testing.T) {
	workspaceID, _ := storageLimitWorkspace(t, 0)
	quota := useStorageLimit(t, workspaceID, entitlement.ActionEnforce, 0)
	store := useMockStorage(t)
	credential := "ghp_" + strings.Repeat("q", 36)
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", "notes.md")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte("credential: " + credential)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/api/upload-file", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	request.Header.Set("X-User-ID", testUserID)
	request.Header.Set("X-Workspace-ID", workspaceID)
	beforeRows := attachmentCount(t, workspaceID)
	response := testutil.Call(t, testHandler.UploadFile, request)
	if response.Code != http.StatusUnprocessableEntity || strings.Contains(response.Body.String(), credential) {
		t.Errorf("credential upload under zero-byte quota = %d %s, want safe 422", response.Code, safeSecretGuardResponse(response.Body.String(), credential))
	}
	if got := attachmentCount(t, workspaceID); got != beforeRows {
		t.Errorf("attachments after credential refusal = %d, want unchanged %d", got, beforeRows)
	}
	store.mu.Lock()
	storedObjects := len(store.files)
	store.mu.Unlock()
	if storedObjects != 0 {
		t.Errorf("stored objects after credential refusal = %d, want 0", storedObjects)
	}
	if got := storageOverageOf(t, workspaceID); got.enforced != 0 {
		t.Errorf("quota overage after credential refusal = %+v, want no quota admission", got)
	}
	if got := quota.Calls(); len(got) != 0 {
		t.Errorf("quota service called before credential refusal: %+v", got)
	}
}

func TestSecretGuardUpdateWorkspaceCredentialContract(t *testing.T) {
	var originalDescription *string
	dbfx.QueryRow(t, `SELECT description FROM workspace WHERE id = $1`, testWorkspaceID).Scan(&originalDescription)
	t.Cleanup(func() {
		testPool.Exec(t.Context(), `UPDATE workspace SET description = $2 WHERE id = $1`, testWorkspaceID, originalDescription)
	})

	credential := "ghp_" + strings.Repeat("w", 36)
	response := testutil.Call(t, testHandler.UpdateWorkspace, withURLParam(newRequest(http.MethodPatch,
		"/api/workspaces/"+testWorkspaceID, map[string]any{"description": "copied credential: " + credential}), "id", testWorkspaceID))
	if response.Code != http.StatusUnprocessableEntity {
		t.Errorf("credential workspace update = %d, want safe 422 refusal", response.Code)
	}
	if strings.Contains(response.Body.String(), credential) {
		t.Error("workspace-update refusal echoed the credential")
	}
	var description *string
	dbfx.QueryRow(t, `SELECT description FROM workspace WHERE id = $1`, testWorkspaceID).Scan(&description)
	if description != nil && strings.Contains(*description, credential) {
		t.Error("workspace description persisted the credential after refusal")
	}
}
