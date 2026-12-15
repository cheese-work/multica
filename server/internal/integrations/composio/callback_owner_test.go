package composio

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/util"
	sdk "github.com/multica-ai/multica/server/pkg/composio"
	"github.com/multica-ai/multica/server/pkg/composio/composiotest"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Composio's spec lets GET /connected_accounts leave an item's user_id out.
// These tests send that response through the concrete SDK into
// Service.CompleteCallback, the way the connect callback runs, and hold the
// callback to its rule: an account whose owner is not the signed state's user
// is refused before any connection is written. Schema validity is not
// authorization; the response bodies are built from the spec and checked by
// composiotest, so they are what Composio may send.

// recordingTeamStore is a fakeStore that also keeps team accounts and counts
// every write to either table.
type recordingTeamStore struct {
	*fakeStore
	teamUpserts atomic.Int32
	teamWrites  atomic.Int32
}

func (s *recordingTeamStore) UpsertWorkspaceComposioConnection(_ context.Context, arg db.UpsertWorkspaceComposioConnectionParams) (db.WorkspaceComposioConnection, error) {
	s.teamUpserts.Add(1)
	s.teamWrites.Add(1)
	return db.WorkspaceComposioConnection{
		ID: mintUUID(77), WorkspaceID: arg.WorkspaceID, ToolkitSlug: arg.ToolkitSlug, AuthConfigID: arg.AuthConfigID,
		ConnectedAccountID: arg.ConnectedAccountID, ComposioUserID: arg.ComposioUserID, ConnectedBy: arg.ConnectedBy, Status: "active",
	}, nil
}

func (s *recordingTeamStore) RevokeOtherWorkspaceComposioConnections(context.Context, db.RevokeOtherWorkspaceComposioConnectionsParams) ([]db.WorkspaceComposioConnection, error) {
	s.teamWrites.Add(1)
	return nil, nil
}

func (s *recordingTeamStore) GetWorkspaceComposioConnection(context.Context, db.GetWorkspaceComposioConnectionParams) (db.WorkspaceComposioConnection, error) {
	return db.WorkspaceComposioConnection{}, errors.New("not used")
}

func (s *recordingTeamStore) SetWorkspaceComposioConnectionStatus(context.Context, db.SetWorkspaceComposioConnectionStatusParams) error {
	s.teamWrites.Add(1)
	return nil
}

// accountListServer answers GET /connected_accounts with a response built from
// the spec. owner == nil leaves user_id out, as the spec allows.
func accountListServer(t *testing.T, calls *atomic.Int32, items []map[string]any, status int) *sdk.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/connected_accounts" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status != http.StatusOK {
			_, _ = w.Write([]byte(`{"error":{"message":"upstream failed"}}`))
			return
		}
		body := composiotest.Example(t, "GET /connected_accounts", map[string]any{"items": toAny(items)})
		for i, item := range items {
			if owner, set := item["user_id"]; set && owner == nil {
				delete(body["items"].([]any)[i].(map[string]any), "user_id")
			}
		}
		if err := composiotest.Check("GET /connected_accounts", http.StatusOK, body); err != nil {
			t.Errorf("the test response is not one Composio may send: %v", err)
		}
		if err := json.NewEncoder(w).Encode(body); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(srv.Close)
	client, err := sdk.NewClient(sdk.Options{APIKey: "test-key", BaseURL: srv.URL, Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func toAny(items []map[string]any) []any {
	out := make([]any, len(items))
	for i, item := range items {
		clean := map[string]any{}
		for k, v := range item {
			if k == "user_id" && v == nil {
				continue
			}
			clean[k] = v
		}
		out[i] = clean
	}
	return out
}

func account(id, owner any, authConfigID string) map[string]any {
	return map[string]any{"id": id, "user_id": owner, "auth_config": map[string]any{"id": authConfigID}}
}

type callbackCase struct {
	name    string
	items   []map[string]any
	status  int
	wantErr error // nil: the callback must succeed
	// wantAny is set when the failure is an upstream error, not a verdict.
	wantAny bool
}

// callbackCases are the same for a personal and a team claim; owner is the
// Composio user the state names.
func callbackCases(owner string) []callbackCase {
	return []callbackCase{
		{name: "matching owner and auth config", items: []map[string]any{account("ca_1", owner, "ac_notion")}, status: 200},
		{name: "owner missing from the response", items: []map[string]any{account("ca_1", nil, "ac_notion")}, status: 200, wantErr: ErrAccountVerification},
		{name: "owner empty", items: []map[string]any{account("ca_1", "", "ac_notion")}, status: 200, wantErr: ErrAccountVerification},
		{name: "another owner", items: []map[string]any{account("ca_1", "someone_else", "ac_notion")}, status: 200, wantErr: ErrAccountVerification},
		{name: "another auth config", items: []map[string]any{account("ca_1", owner, "ac_other")}, status: 200, wantErr: ErrAccountVerification},
		{name: "unknown account", items: nil, status: 200, wantErr: ErrAccountVerification},
		{name: "another account listed", items: []map[string]any{account("ca_2", owner, "ac_notion")}, status: 200, wantErr: ErrAccountVerification},
		{name: "upstream error", status: 500, wantAny: true},
	}
}

func checkCallback(t *testing.T, tc callbackCase, calls *atomic.Int32, err error, writes int) {
	t.Helper()
	if calls.Load() == 0 {
		t.Error("the callback never asked Composio who owns the account")
	}
	switch {
	case tc.wantAny:
		if err == nil || errors.Is(err, ErrAccountVerification) {
			t.Errorf("err = %v, want an upstream error", err)
		}
		if writes != 0 {
			t.Errorf("%d writes after an upstream error", writes)
		}
	case tc.wantErr != nil:
		if !errors.Is(err, tc.wantErr) {
			t.Errorf("err = %v, want %v", err, tc.wantErr)
		}
		if writes != 0 {
			t.Errorf("%d writes after a refused callback", writes)
		}
	default:
		if err != nil {
			t.Errorf("err = %v, want success", err)
		}
		if writes == 0 {
			t.Error("a verified callback wrote nothing")
		}
	}
}

func TestCompleteCallback_PersonalOwnerFromConcreteSDK(t *testing.T) {
	userID := mintUUID(41)
	owner := util.UUIDToString(userID)
	for _, tc := range callbackCases(owner) {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			store := newFakeStore()
			svc := newTestService(t, accountListServer(t, &calls, tc.items, tc.status), store)
			state, err := signState(testSecret, stateClaims{
				UserID: owner, ToolkitSlug: "notion", AuthConfigID: "ac_notion",
				Exp: time.Unix(1_700_000_000, 0).Add(time.Minute).Unix(),
			})
			if err != nil {
				t.Fatal(err)
			}
			_, err = svc.CompleteCallback(context.Background(), state, "success", "ca_1")
			checkCallback(t, tc, &calls, err, len(store.rows))
		})
	}
}

func TestCompleteCallback_TeamOwnerFromConcreteSDK(t *testing.T) {
	workspaceID := mintUUID(42)
	actorID := mintUUID(43)
	owner := TeamComposioUserID(workspaceID)
	for _, tc := range callbackCases(owner) {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			store := &recordingTeamStore{fakeStore: newFakeStore()}
			svc := newTestService(t, accountListServer(t, &calls, tc.items, tc.status), store)
			state, err := signState(testSecret, stateClaims{
				UserID: owner, ToolkitSlug: "notion", AuthConfigID: "ac_notion",
				WorkspaceID: util.UUIDToString(workspaceID), ConnectedBy: util.UUIDToString(actorID),
				Exp: time.Unix(1_700_000_000, 0).Add(time.Minute).Unix(),
			})
			if err != nil {
				t.Fatal(err)
			}
			res, err := svc.CompleteCallback(context.Background(), state, "success", "ca_1")
			if !res.Team() {
				t.Errorf("result = %+v, want a team result", res)
			}
			checkCallback(t, tc, &calls, err, int(store.teamWrites.Load())+len(store.fakeStore.rows))
			if tc.wantErr == nil && !tc.wantAny && store.teamUpserts.Load() != 1 {
				t.Errorf("team upserts = %d, want 1", store.teamUpserts.Load())
			}
		})
	}
}
