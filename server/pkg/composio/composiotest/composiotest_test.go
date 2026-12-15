package composiotest_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/pkg/composio/composiotest"
)

func TestExampleMatchesTheSpecForEveryOperation(t *testing.T) {
	ops := composiotest.Operations()
	if len(ops) < 12 {
		t.Fatalf("snapshot lists %d operations: %v", len(ops), ops)
	}
	for _, op := range ops {
		body := composiotest.Example(t, op, nil)
		if len(body) == 0 {
			t.Errorf("%s: empty example", op)
		}
	}
}

func TestExampleReturnsACopy(t *testing.T) {
	for op, edit := range map[string]func(map[string]any){
		"POST /connected_accounts/{nanoid}/revoke": func(body map[string]any) {
			body["connected_account"].(map[string]any)["id"] = "edited"
		},
		"GET /toolkits": func(body map[string]any) {
			meta := body["items"].([]any)[0].(map[string]any)["meta"].(map[string]any)
			meta["categories"].([]any)[0].(map[string]any)["name"] = "edited"
		},
	} {
		body := composiotest.Example(t, op, nil)
		before, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		edit(body)
		after, err := json.Marshal(composiotest.Example(t, op, nil))
		if err != nil {
			t.Fatal(err)
		}
		if string(after) != string(before) {
			t.Errorf("%s: editing one example changed the next:\n before %s\n after  %s", op, before, after)
		}
	}
}

func wantProblem(t *testing.T, err error, problem string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), problem) {
		t.Errorf("error = %v, want it to report %q", err, problem)
	}
}

// The two shapes that hid MUL-9920's bugs.
func TestCheckRejectsFieldsComposioDoesNotReturn(t *testing.T) {
	listed := composiotest.Example(t, "GET /toolkits", nil)
	listed["items"].([]any)[0].(map[string]any)["categories"] = []any{"Developer Tools"}
	wantProblem(t, composiotest.Check("GET /toolkits", 200, listed), "$.items[0].categories: is not in the spec")

	details := composiotest.Example(t, "GET /toolkits/{slug}", nil)
	details["auth_schemes"] = []any{"api_key"}
	wantProblem(t, composiotest.Check("GET /toolkits/{slug}", 200, details), "$.auth_schemes: is not in the spec")
}

func TestCheckReportsTypesRequiredFieldsAndEnums(t *testing.T) {
	body := composiotest.Example(t, "GET /connected_accounts", nil)
	account := body["items"].([]any)[0].(map[string]any)
	delete(account, "id")
	account["status"] = "CONNECTED"
	account["is_disabled"] = "no"
	err := composiotest.Check("GET /connected_accounts", 200, body)
	wantProblem(t, err, "$.items[0]: misses required field id")
	wantProblem(t, err, `$.items[0].status: "CONNECTED" is not one of`)
	wantProblem(t, err, "$.items[0].is_disabled: is string, the spec says boolean")
}

// Composio's spec makes a connected account's user_id optional but keeps id
// required, so the check must accept the first and reject the second.
func TestCheckTreatsListItemUserIDAsOptionalAndIDAsRequired(t *testing.T) {
	body := composiotest.Example(t, "GET /connected_accounts", nil)
	account := body["items"].([]any)[0].(map[string]any)
	if _, ok := account["user_id"].(string); !ok {
		t.Fatalf("example has no string user_id: %v", account)
	}
	delete(account, "user_id")
	if err := composiotest.Check("GET /connected_accounts", 200, body); err != nil {
		t.Errorf("an account without user_id is rejected: %v", err)
	}
	account["user_id"] = 7
	wantProblem(t, composiotest.Check("GET /connected_accounts", 200, body), "$.items[0].user_id: is integer, the spec says string")
}

// all_scopes is required on every auth_config_details entry, and may be null.
func TestCheckHoldsAuthConfigDetailsToAllScopes(t *testing.T) {
	const op = "GET /toolkits/{slug}"
	entry := func(body map[string]any) map[string]any {
		return body["auth_config_details"].([]any)[0].(map[string]any)
	}
	for name, tc := range map[string]struct {
		set     func(map[string]any)
		problem string
	}{
		"omitted":    {set: func(e map[string]any) { delete(e, "all_scopes") }, problem: "$.auth_config_details[0]: misses required field all_scopes"},
		"wrong item": {set: func(e map[string]any) { e["all_scopes"] = []any{1} }, problem: "$.auth_config_details[0].all_scopes[0]: is integer, the spec says string"},
		"not array":  {set: func(e map[string]any) { e["all_scopes"] = "Mail.Read" }, problem: "$.auth_config_details[0].all_scopes: is string, the spec says array"},
		"null":       {set: func(e map[string]any) { e["all_scopes"] = nil }},
		"empty":      {set: func(e map[string]any) { e["all_scopes"] = []any{} }},
		"strings":    {set: func(e map[string]any) { e["all_scopes"] = []any{"Mail.Read", "Mail.Read.Shared"} }},
	} {
		t.Run(name, func(t *testing.T) {
			body := composiotest.Example(t, op, nil)
			tc.set(entry(body))
			err := composiotest.Check(op, 200, body)
			if tc.problem == "" {
				if err != nil {
					t.Errorf("rejected: %v", err)
				}
				return
			}
			wantProblem(t, err, tc.problem)
		})
	}
}

// The allowed and not-allowed user lists of a shared account's ACL are
// deprecated and optional; allow_all_users is not.
func TestCheckTreatsACLUserListsAsOptional(t *testing.T) {
	setACL := func(op string, body map[string]any, acl map[string]any) {
		target := body
		if op == "GET /connected_accounts" {
			target = body["items"].([]any)[0].(map[string]any)
		}
		target["experimental"] = map[string]any{"account_type": "SHARED", "acl_config_for_shared": acl}
	}
	for _, op := range []string{"POST /connected_accounts/link", "GET /connected_accounts"} {
		status, err := composiotest.SuccessStatus(op)
		if err != nil {
			t.Fatal(err)
		}
		check := func(acl map[string]any) error {
			body := composiotest.Example(t, op, nil)
			setACL(op, body, acl)
			return composiotest.Check(op, status, body)
		}
		if err := check(map[string]any{"allow_all_users": true}); err != nil {
			t.Errorf("%s: lists are optional: %v", op, err)
		}
		if err := check(map[string]any{"allow_all_users": false, "allowed_user_ids": []any{"u_1"}, "not_allowed_user_ids": []any{}}); err != nil {
			t.Errorf("%s: supplied lists rejected: %v", op, err)
		}
		wantProblem(t, check(map[string]any{"allowed_user_ids": []any{"u_1"}}), "misses required field allow_all_users")
		wantProblem(t, check(map[string]any{"allow_all_users": true, "allowed_user_ids": []any{7}}), "allowed_user_ids[0]: is integer, the spec says string")
		wantProblem(t, check(map[string]any{"allow_all_users": true, "not_allowed_user_ids": "u_1"}), "not_allowed_user_ids: is string, the spec says array")
	}
}

func TestCheckFieldsSkipsUnsetGoFields(t *testing.T) {
	type toolkit struct {
		Slug        string   `json:"slug"`
		Name        string   `json:"name"`
		AuthSchemes []string `json:"auth_schemes"`
		NoAuth      bool     `json:"no_auth"`
	}
	if err := composiotest.CheckFields("GET /toolkits/{slug}", toolkit{Slug: "notion"}); err != nil {
		t.Errorf("unset fields reported: %v", err)
	}
	wantProblem(t, composiotest.CheckFields("GET /toolkits/{slug}", toolkit{Slug: "notion", AuthSchemes: []string{"oauth2"}}),
		"$.auth_schemes: is not in the spec")
}

func TestResponseMergesOverlayOntoTheSpec(t *testing.T) {
	body := composiotest.Example(t, "GET /toolkits/{slug}", map[string]any{
		"slug": "openai",
		"auth_config_details": []any{
			map[string]any{"mode": "API_KEY"},
			map[string]any{"mode": "BASIC", "fields": map[string]any{"auth_config_creation": map[string]any{"required": []any{}}}},
		},
	})
	details := body["auth_config_details"].([]any)
	if body["slug"] != "openai" || len(details) != 2 {
		t.Fatalf("overlay not applied: %v", body)
	}
	basic := details[1].(map[string]any)
	if basic["mode"] != "BASIC" || basic["name"] == nil || basic["is_connection_revoke_supported"] == nil {
		t.Errorf("item not completed from the spec: %v", basic)
	}

	errBody := composiotest.Response(t, "GET /toolkits/{slug}", 404, map[string]any{"error": map[string]any{"message": "nope"}})
	if errBody["error"].(map[string]any)["message"] != "nope" {
		t.Errorf("error body = %v", errBody)
	}
}
