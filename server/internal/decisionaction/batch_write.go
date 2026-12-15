package decisionaction

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

const (
	// ConfigBatchWrite is the governed action that applies several governed
	// config writes in one passkey approval. Every item is one of the existing
	// single-target config actions, so the per-field allow table, limits and
	// proposer checks stay the ones those actions enforce.
	ConfigBatchWrite = "config.batch_write"
	// MaxBatchWriteItems caps one batch write manifest.
	MaxBatchWriteItems = 25
)

// BatchWriteItemTypes are the single-target config actions a batch may carry.
// An action type not listed (including the batch types themselves) is refused.
var BatchWriteItemTypes = []string{
	"agent.instructions.set",
	"squad.instructions.set",
	"workspace.context.set",
	WorkflowStepsSet,
	WorkflowStepInstructionsSet,
	"workspace.settings.patch",
}

// ConfigBatchWriteItem is one governed write: the type and params of a
// single-target config action.
type ConfigBatchWriteItem struct {
	Type   string          `json:"type"`
	Params json.RawMessage `json:"params"`
}

// ConfigBatchWriteParams is the immutable payload of config.batch_write.
// BaseSHA256 digests the live value of every item (BatchWriteDigest); the
// server recomputes it and the per-item digests inside each item's params.
type ConfigBatchWriteParams struct {
	WorkspaceID string                 `json:"workspace_id"`
	Items       []ConfigBatchWriteItem `json:"items"`
	BaseSHA256  string                 `json:"base_sha256"`
}

// BatchWriteDigestEntry is one item's contribution to a batch digest.
type BatchWriteDigestEntry struct {
	Type, TargetID, SHA256 string
}

// BatchWriteDigest hashes the (type, target, digest) of every item in manifest
// order, so a change to any target, or a reordered manifest, moves the hash.
func BatchWriteDigest(workspaceID string, entries []BatchWriteDigestEntry) string {
	var b strings.Builder
	b.WriteString("config-batch-write/v1\n")
	b.WriteString(workspaceID)
	b.WriteByte('\n')
	for _, entry := range entries {
		fmt.Fprintf(&b, "%s:%s:%s\n", entry.Type, entry.TargetID, entry.SHA256)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// BatchWriteTarget names the row an item writes: the id its params carry. Two
// workflow actions share the workflow id, because they write the same row.
func BatchWriteTarget(itemType string, params json.RawMessage) (string, error) {
	key := ""
	switch itemType {
	case "agent.instructions.set":
		key = "agent_id"
	case "squad.instructions.set":
		key = "squad_id"
	case "workspace.context.set", "workspace.settings.patch":
		key = "workspace_id"
	case WorkflowStepsSet, WorkflowStepInstructionsSet:
		key = "workflow_id"
	default:
		return "", &Error{Code: CodeDenylisted, Message: "this action type cannot be part of a batch write: " + itemType}
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(params, &fields); err != nil {
		return "", invalid("item params must be an object")
	}
	var id string
	if err := json.Unmarshal(fields[key], &id); err != nil || id == "" {
		return "", invalid("%s params must name %s", itemType, key)
	}
	return id, nil
}

func init() {
	Register(&Definition{
		Type:            ConfigBatchWrite,
		Version:         1,
		Passkey:         PasskeyRequired,
		Template:        Template{Title: "Apply several governed config changes", Summary: "Applies every listed config change in one approval, all or none."},
		MinClass:        "spend",
		Target:          TargetWorkspace,
		RequiresPreview: true,
		OwnerOnly:       true,
		Normalize:       normalizeConfigBatchWrite,
	})
}

func normalizeConfigBatchWrite(raw json.RawMessage, slots []SecretSlot) (json.RawMessage, []SecretSlot, error) {
	if len(slots) > 0 {
		return nil, nil, invalid("%s takes no secret slots", ConfigBatchWrite)
	}
	var params ConfigBatchWriteParams
	if err := decodeStrict(raw, &params); err != nil {
		return nil, nil, err
	}
	var err error
	if params.WorkspaceID, err = canonicalUUID("workspace_id", params.WorkspaceID); err != nil {
		return nil, nil, err
	}
	if len(params.Items) == 0 || len(params.Items) > MaxBatchWriteItems {
		return nil, nil, invalid("items must contain 1 to %d writes", MaxBatchWriteItems)
	}
	if !sha256Pattern.MatchString(params.BaseSHA256) {
		return nil, nil, invalid("base_sha256 must be a lowercase hex sha256 digest")
	}
	seen := make(map[string]bool, len(params.Items))
	for i := range params.Items {
		item := &params.Items[i]
		if !slices.Contains(BatchWriteItemTypes, item.Type) {
			return nil, nil, &Error{Code: CodeDenylisted, Message: "this action type cannot be part of a batch write: " + item.Type}
		}
		normalized, err := Normalize(Request{Type: item.Type, Version: 1, Params: item.Params})
		if err != nil {
			return nil, nil, wrapItemError(i, err)
		}
		if len(normalized.SecretSlots) > 0 {
			return nil, nil, invalid("item %d must not carry secret slots", i)
		}
		item.Params = normalized.Params
		target, err := BatchWriteTarget(item.Type, item.Params)
		if err != nil {
			return nil, nil, wrapItemError(i, err)
		}
		// One row, one write: a workflow rewrite and a step edit of the same
		// workflow would each be built on the other's base.
		key := item.Type + ":" + target
		if strings.HasPrefix(item.Type, "workflow.") {
			key = "workflow:" + target
		}
		if seen[key] {
			return nil, nil, invalid("item %d repeats a target of the batch: %s", i, key)
		}
		seen[key] = true
		if strings.HasPrefix(item.Type, "workspace.") && target != params.WorkspaceID {
			return nil, nil, invalid("item %d must target this workspace", i)
		}
	}
	out, err := json.Marshal(params)
	return out, nil, err
}

// wrapItemError keeps the code of an item's refusal and names the item.
func wrapItemError(index int, err error) error {
	var coded *Error
	if errors.As(err, &coded) {
		return &Error{Code: coded.Code, Message: fmt.Sprintf("item %d: %s", index, coded.Message)}
	}
	return invalid("item %d: %v", index, err)
}
