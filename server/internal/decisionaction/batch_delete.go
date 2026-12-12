package decisionaction

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	// ConfigBatchDelete is the governed action that applies a deletion-only
	// change across multiple text targets in one passkey card (CHE-11686).
	ConfigBatchDelete = "config.batch.delete"
	// MaxBatchDeleteItems caps one batch deletion manifest.
	MaxBatchDeleteItems = 25
)

// BatchDeleteAllowedFields are the text governed fields a batch deletion
// manifest may target.
var BatchDeleteAllowedFields = []string{
	"agent.instructions",
	"squad.instructions",
	"workspace.context",
}

// ConfigBatchDeleteItem is one target's deletion-only update in a batch manifest.
type ConfigBatchDeleteItem struct {
	Field       string `json:"field"`
	TargetID    string `json:"target_id"`
	After       string `json:"after"`
	BaseSHA256  string `json:"base_sha256"`
	AfterSHA256 string `json:"after_sha256"`
}

// ConfigBatchDeleteParams is the immutable payload for config.batch.delete.
type ConfigBatchDeleteParams struct {
	WorkspaceID string                  `json:"workspace_id"`
	Items       []ConfigBatchDeleteItem `json:"items"`
	BaseSHA256  string                  `json:"base_sha256"`
	AfterSHA256 string                  `json:"after_sha256"`
}

func init() {
	Register(&Definition{
		Type:            ConfigBatchDelete,
		Version:         1,
		Passkey:         PasskeyRequired,
		Template:        Template{Title: "Batch delete governed config rules", Summary: "Deletes content across multiple governed targets (zero added bytes, all-or-nothing)."},
		MinClass:        "spend",
		Target:          TargetWorkspace,
		RequiresPreview: true,
		OwnerOnly:       true,
		Normalize:       normalizeConfigBatchDelete,
	})
}

// BatchDeleteDigest hashes a slice of (field, target_id, digest) entries in
// canonical (field, target_id) order so any change to any target moves the hash.
func BatchDeleteDigest(workspaceID string, items []ConfigBatchDeleteItem, useAfter bool) string {
	sorted := slices.Clone(items)
	sortBatchDeleteItems(sorted)
	var b strings.Builder
	b.WriteString("config-batch-delete/v1\n")
	b.WriteString(workspaceID)
	b.WriteByte('\n')
	for _, item := range sorted {
		d := item.BaseSHA256
		if useAfter {
			d = item.AfterSHA256
		}
		fmt.Fprintf(&b, "%s:%s:%s\n", item.Field, item.TargetID, d)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

func sortBatchDeleteItems(items []ConfigBatchDeleteItem) {
	slices.SortFunc(items, func(a, b ConfigBatchDeleteItem) int {
		if c := strings.Compare(a.Field, b.Field); c != 0 {
			return c
		}
		return strings.Compare(a.TargetID, b.TargetID)
	})
}

func normalizeConfigBatchDelete(raw json.RawMessage, slots []SecretSlot) (json.RawMessage, []SecretSlot, error) {
	if len(slots) > 0 {
		return nil, nil, invalid("%s takes no secret slots", ConfigBatchDelete)
	}
	var params ConfigBatchDeleteParams
	if err := decodeStrict(raw, &params); err != nil {
		return nil, nil, err
	}
	var err error
	if params.WorkspaceID, err = canonicalUUID("workspace_id", params.WorkspaceID); err != nil {
		return nil, nil, err
	}
	if len(params.Items) == 0 || len(params.Items) > MaxBatchDeleteItems {
		return nil, nil, invalid("items must contain 1 to %d targets", MaxBatchDeleteItems)
	}
	if !sha256Pattern.MatchString(params.BaseSHA256) || !sha256Pattern.MatchString(params.AfterSHA256) {
		return nil, nil, invalid("base_sha256 and after_sha256 must be lowercase hex sha256 digests")
	}
	seen := make(map[string]bool, len(params.Items))
	for i := range params.Items {
		item := &params.Items[i]
		if !slices.Contains(BatchDeleteAllowedFields, item.Field) {
			return nil, nil, &Error{Code: CodeDenylisted, Message: "unsupported batch delete field: " + item.Field}
		}
		if item.TargetID, err = canonicalUUID("items.target_id", item.TargetID); err != nil {
			return nil, nil, err
		}
		if item.Field == "workspace.context" && item.TargetID != params.WorkspaceID {
			return nil, nil, invalid("workspace.context item target_id must match workspace_id")
		}
		key := item.Field + ":" + item.TargetID
		if seen[key] {
			return nil, nil, invalid("duplicate target in batch: %s", key)
		}
		seen[key] = true
		if strings.ContainsRune(item.After, 0) {
			return nil, nil, invalid("items.after must not contain a NUL byte")
		}
		if !sha256Pattern.MatchString(item.BaseSHA256) || !sha256Pattern.MatchString(item.AfterSHA256) {
			return nil, nil, invalid("item base_sha256 and after_sha256 must be lowercase hex sha256 digests")
		}
		if item.AfterSHA256 != TextDigest(item.After) {
			return nil, nil, invalid("item after_sha256 does not match item after text")
		}
		if item.BaseSHA256 == item.AfterSHA256 {
			return nil, nil, invalid("item %s makes no change (base_sha256 equals after_sha256)", key)
		}
	}
	sortBatchDeleteItems(params.Items)
	if wantBase := BatchDeleteDigest(params.WorkspaceID, params.Items, false); params.BaseSHA256 != wantBase {
		return nil, nil, invalid("base_sha256 does not match batch manifest digest")
	}
	if wantAfter := BatchDeleteDigest(params.WorkspaceID, params.Items, true); params.AfterSHA256 != wantAfter {
		return nil, nil, invalid("after_sha256 does not match batch manifest digest")
	}
	out, err := json.Marshal(params)
	return out, nil, err
}

// IsStrictDeletionOnly reports whether after strictly shrinks before (in UTF-8
// bytes) with zero added bytes and no line reordering or line joining: every
// line in after maps monotonically in order to a line in before where the
// after line is a rune subsequence of that before line.
func IsStrictDeletionOnly(before, after string) bool {
	if len(after) >= len(before) || !utf8.ValidString(after) {
		return false
	}
	beforeLines := strings.Split(before, "\n")
	afterLines := strings.Split(after, "\n")
	if len(afterLines) > len(beforeLines) {
		return false
	}
	bi := 0
	for _, al := range afterLines {
		matched := false
		for bi < len(beforeLines) {
			bl := beforeLines[bi]
			bi++
			if isRuneSubsequence(al, bl) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func isRuneSubsequence(sub, full string) bool {
	if len(sub) > len(full) {
		return false
	}
	if sub == full || sub == "" {
		return true
	}
	si := 0
	fi := 0
	for si < len(sub) && fi < len(full) {
		sr, sw := utf8.DecodeRuneInString(sub[si:])
		fr, fw := utf8.DecodeRuneInString(full[fi:])
		if sr == fr {
			si += sw
		}
		fi += fw
	}
	return si == len(sub)
}
