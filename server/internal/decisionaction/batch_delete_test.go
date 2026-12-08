package decisionaction

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestIsStrictDeletionOnly(t *testing.T) {
	cases := map[string]struct {
		before string
		after  string
		want   bool
	}{
		"whole line deleted": {
			before: "keep one\ndrop me\nkeep two",
			after:  "keep one\nkeep two",
			want:   true,
		},
		"within-line sentence cut (sunset_cut)": {
			before: "First sentence. Obsolete rule here. Third sentence.",
			after:  "First sentence. Third sentence.",
			want:   true,
		},
		"empty after shrinks non-empty before": {
			before: "rule",
			after:  "",
			want:   true,
		},
		"utf8 multibyte deletion": {
			before: "规则一\n规则二\n规则三",
			after:  "规则一\n规则三",
			want:   true,
		},
		"no-op equal text refused": {
			before: "same",
			after:  "same",
			want:   false,
		},
		"added single byte refused": {
			before: "line one\nline two",
			after:  "line one!",
			want:   false,
		},
		"same length swap refused": {
			before: "abc",
			after:  "acb",
			want:   false,
		},
		"reordered lines refused": {
			before: "first rule\nsecond rule\nthird rule",
			after:  "second rule\nfirst rule",
			want:   false,
		},
		"joined lines refused": {
			before: "ab\ncd\nef",
			after:  "abcd",
			want:   false,
		},
		"added line even if shorter overall refused": {
			before: "a very long line that gets deleted\nsecond line",
			after:  "new\nsecond line",
			want:   false,
		},
		"invalid utf8 refused": {
			before: "valid line",
			after:  "\xff",
			want:   false,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := IsStrictDeletionOnly(tc.before, tc.after); got != tc.want {
				t.Fatalf("IsStrictDeletionOnly(%q, %q) = %v, want %v", tc.before, tc.after, got, tc.want)
			}
		})
	}
}

func batchDeleteTestPayload(t *testing.T, ws string, items []ConfigBatchDeleteItem) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(ConfigBatchDeleteParams{
		WorkspaceID: ws,
		Items:       items,
		BaseSHA256:  BatchDeleteDigest(ws, items, false),
		AfterSHA256: BatchDeleteDigest(ws, items, true),
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestNormalizeConfigBatchDelete(t *testing.T) {
	ws := "00000000-0000-0000-0000-000000000001"
	agentA := "00000000-0000-0000-0000-000000000003"
	agentB := "00000000-0000-0000-0000-000000000002"
	squadA := "00000000-0000-0000-0000-000000000004"

	items := []ConfigBatchDeleteItem{
		{Field: "squad.instructions", TargetID: squadA, After: "s", BaseSHA256: TextDigest("s old"), AfterSHA256: TextDigest("s")},
		{Field: "agent.instructions", TargetID: agentA, After: "a", BaseSHA256: TextDigest("a old"), AfterSHA256: TextDigest("a")},
		{Field: "workspace.context", TargetID: ws, After: "w", BaseSHA256: TextDigest("w old"), AfterSHA256: TextDigest("w")},
		{Field: "agent.instructions", TargetID: agentB, After: "b", BaseSHA256: TextDigest("b old"), AfterSHA256: TextDigest("b")},
	}
	raw := batchDeleteTestPayload(t, ws, items)
	norm, err := Normalize(Request{Type: ConfigBatchDelete, Version: 1, Params: raw})
	if err != nil {
		t.Fatalf("Normalize valid batch: %v", err)
	}
	if len(norm.SecretSlots) != 0 {
		t.Fatalf("unexpected secret slots: %v", norm.SecretSlots)
	}
	var got ConfigBatchDeleteParams
	if err := json.Unmarshal(norm.Params, &got); err != nil {
		t.Fatal(err)
	}
	// Canonical order: (field, target_id).
	if got.Items[0].TargetID != agentB || got.Items[1].TargetID != agentA || got.Items[2].Field != "squad.instructions" || got.Items[3].Field != "workspace.context" {
		t.Fatalf("unexpected item ordering: %+v", got.Items)
	}

	t.Run("rejects empty items", func(t *testing.T) {
		p := ConfigBatchDeleteParams{WorkspaceID: ws, Items: nil, BaseSHA256: strings.Repeat("a", 64), AfterSHA256: strings.Repeat("b", 64)}
		raw, _ := json.Marshal(p)
		if _, err := Normalize(Request{Type: ConfigBatchDelete, Version: 1, Params: raw}); err == nil {
			t.Fatal("accepted empty batch")
		}
	})

	t.Run("rejects unsupported field as denylisted", func(t *testing.T) {
		bad := []ConfigBatchDeleteItem{{Field: "member.role", TargetID: agentA, After: "x", BaseSHA256: TextDigest("xy"), AfterSHA256: TextDigest("x")}}
		_, err := Normalize(Request{Type: ConfigBatchDelete, Version: 1, Params: batchDeleteTestPayload(t, ws, bad)})
		var actionErr *Error
		if !errors.As(err, &actionErr) || actionErr.Code != CodeDenylisted {
			t.Fatalf("err = %v, want code %s", err, CodeDenylisted)
		}
	})

	t.Run("rejects duplicate target", func(t *testing.T) {
		dup := []ConfigBatchDeleteItem{
			{Field: "agent.instructions", TargetID: agentA, After: "a", BaseSHA256: TextDigest("a1"), AfterSHA256: TextDigest("a")},
			{Field: "agent.instructions", TargetID: agentA, After: "b", BaseSHA256: TextDigest("b1"), AfterSHA256: TextDigest("b")},
		}
		if _, err := Normalize(Request{Type: ConfigBatchDelete, Version: 1, Params: batchDeleteTestPayload(t, ws, dup)}); err == nil {
			t.Fatal("accepted duplicate target")
		}
	})

	t.Run("rejects workspace.context mismatched target_id", func(t *testing.T) {
		bad := []ConfigBatchDeleteItem{{Field: "workspace.context", TargetID: agentA, After: "x", BaseSHA256: TextDigest("xy"), AfterSHA256: TextDigest("x")}}
		if _, err := Normalize(Request{Type: ConfigBatchDelete, Version: 1, Params: batchDeleteTestPayload(t, ws, bad)}); err == nil {
			t.Fatal("accepted foreign workspace target_id")
		}
	})

	t.Run("rejects no-op item", func(t *testing.T) {
		same := []ConfigBatchDeleteItem{{Field: "agent.instructions", TargetID: agentA, After: "x", BaseSHA256: TextDigest("x"), AfterSHA256: TextDigest("x")}}
		if _, err := Normalize(Request{Type: ConfigBatchDelete, Version: 1, Params: batchDeleteTestPayload(t, ws, same)}); err == nil {
			t.Fatal("accepted no-op item")
		}
	})

	t.Run("rejects bad base manifest digest", func(t *testing.T) {
		p := ConfigBatchDeleteParams{
			WorkspaceID: ws,
			Items:       []ConfigBatchDeleteItem{{Field: "agent.instructions", TargetID: agentA, After: "a", BaseSHA256: TextDigest("ab"), AfterSHA256: TextDigest("a")}},
			BaseSHA256:  strings.Repeat("0", 64),
			AfterSHA256: BatchDeleteDigest(ws, []ConfigBatchDeleteItem{{Field: "agent.instructions", TargetID: agentA, After: "a", BaseSHA256: TextDigest("ab"), AfterSHA256: TextDigest("a")}}, true),
		}
		raw, _ := json.Marshal(p)
		if _, err := Normalize(Request{Type: ConfigBatchDelete, Version: 1, Params: raw}); err == nil {
			t.Fatal("accepted mismatched base manifest digest")
		}
	})

	t.Run("rejects bad after manifest digest", func(t *testing.T) {
		p := ConfigBatchDeleteParams{
			WorkspaceID: ws,
			Items:       []ConfigBatchDeleteItem{{Field: "agent.instructions", TargetID: agentA, After: "a", BaseSHA256: TextDigest("ab"), AfterSHA256: TextDigest("a")}},
			BaseSHA256:  BatchDeleteDigest(ws, []ConfigBatchDeleteItem{{Field: "agent.instructions", TargetID: agentA, After: "a", BaseSHA256: TextDigest("ab"), AfterSHA256: TextDigest("a")}}, false),
			AfterSHA256: strings.Repeat("0", 64),
		}
		raw, _ := json.Marshal(p)
		if _, err := Normalize(Request{Type: ConfigBatchDelete, Version: 1, Params: raw}); err == nil {
			t.Fatal("accepted mismatched after manifest digest")
		}
	})

	t.Run("rejects over max items", func(t *testing.T) {
		many := make([]ConfigBatchDeleteItem, MaxBatchDeleteItems+1)
		for i := range many {
			many[i] = ConfigBatchDeleteItem{
				Field:       "agent.instructions",
				TargetID:    "00000000-0000-0000-0000-0000000000" + string([]byte{byte('1' + i/10), byte('0' + i%10)}),
				After:       "a",
				BaseSHA256:  TextDigest("ab"),
				AfterSHA256: TextDigest("a"),
			}
		}
		if _, err := Normalize(Request{Type: ConfigBatchDelete, Version: 1, Params: batchDeleteTestPayload(t, ws, many)}); err == nil {
			t.Fatal("accepted batch larger than MaxBatchDeleteItems")
		}
	})
}
