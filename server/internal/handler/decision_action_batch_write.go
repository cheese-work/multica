package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/decisionaction"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// config.batch_write applies several governed config writes in one approval.
// Each item is one of the existing single-target config actions
// (decisionaction.BatchWriteItemTypes), and every step of the config-change
// core runs through that action's own hooks: its Lock, Read, Authorize, Apply
// and Publish. So the field allow table, size limits, governed:human rule and
// proposer policy of a single write apply to its item unchanged, and the
// approval transaction commits all items or none.

// batchWriteApplyHook lets tests inject an error before any item is applied, to
// prove the approval savepoint undoes the items already written.
var batchWriteApplyHook atomic.Pointer[func(item decisionaction.ConfigBatchWriteItem) error]

func init() {
	registerConfigChange(decisionaction.ConfigBatchWrite, configChange{
		Fields: []string{decisionaction.ConfigBatchWriteField},
		// The server computes the whole change from the live rows; the items
		// carry their own digests, which Read checks one by one.
		ServerAfter: true,
		// An item may be a workflow write, which takes the catalog lock first.
		CatalogLock: true,
		Authorize:   authorizeBatchWrite,
		Lock:        lockBatchWrite,
		Read:        readBatchWrite,
		Apply:       applyBatchWrite,
		Publish:     publishBatchWrite,
	})
}

// batchWriteEntry is one item with the config-change hooks of its action type.
type batchWriteEntry struct {
	item   decisionaction.ConfigBatchWriteItem
	change configChange
	claim  configChangeClaim
}

// batchWriteItemRead is what Read learned about one item.
type batchWriteItemRead struct {
	entry batchWriteEntry
	read  configChangeRead
}

func parseBatchWriteParams(workspaceID pgtype.UUID, raw json.RawMessage, status int) (decisionaction.ConfigBatchWriteParams, []batchWriteEntry, error) {
	var params decisionaction.ConfigBatchWriteParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return params, nil, decisionIntentRefusal{http.StatusBadRequest, decisionaction.CodeInvalidParams + ": invalid config.batch_write params"}
	}
	if wsID, err := parseUUIDStrict(params.WorkspaceID); err != nil || wsID != workspaceID {
		return params, nil, targetMismatch("workspace", "the workspace of this request", status)
	}
	if len(params.Items) == 0 || len(params.Items) > decisionaction.MaxBatchWriteItems {
		return params, nil, decisionIntentRefusal{http.StatusBadRequest, decisionaction.CodeInvalidParams + ": empty or oversized batch"}
	}
	entries := make([]batchWriteEntry, len(params.Items))
	for i, item := range params.Items {
		change, ok := configChanges[item.Type]
		if !ok || !slices.Contains(decisionaction.BatchWriteItemTypes, item.Type) {
			return params, nil, decisionIntentRefusal{http.StatusForbidden, decisionaction.CodeDenylisted + ": this action type cannot be part of a batch write: " + item.Type}
		}
		entries[i] = batchWriteEntry{item: item, change: change}
		if err := json.Unmarshal(item.Params, &entries[i].claim); err != nil {
			return params, nil, decisionIntentRefusal{http.StatusBadRequest, decisionaction.CodeInvalidParams + ": invalid item params"}
		}
	}
	return params, entries, nil
}

// batchItemLabel names an item in a refusal: its position and action type.
func batchItemLabel(index int, itemType string) string {
	return fmt.Sprintf("[item %d %s]", index, itemType)
}

// annotateBatchItem names the item behind a refusal. A drift names the item
// that moved, so the proposer re-reads that one.
func annotateBatchItem(err error, index int, itemType string) error {
	var refusal decisionIntentRefusal
	if !errors.As(err, &refusal) {
		return err
	}
	if refusal == errPreconditionDrift {
		return decisionIntentRefusal{refusal.status, "precondition_drift: a target changed since the request " + batchItemLabel(index, itemType) + "; nothing was written, ask again"}
	}
	return decisionIntentRefusal{refusal.status, refusal.message + " " + batchItemLabel(index, itemType)}
}

func lockBatchWrite(ctx context.Context, queries *db.Queries, workspaceID pgtype.UUID, raw json.RawMessage) error {
	_, entries, err := parseBatchWriteParams(workspaceID, raw, http.StatusConflict)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := entry.change.Lock(ctx, queries, workspaceID, entry.item.Params); err != nil {
			return err
		}
	}
	return nil
}

func authorizeBatchWrite(ctx context.Context, queries *db.Queries, workspaceID, proposer pgtype.UUID, raw json.RawMessage, read configChangeRead) error {
	for i, itemRead := range read.batchItems {
		entry := itemRead.entry
		if entry.change.DelegatedField != "" && !configChangeAtApproval(ctx) {
			if _, allowed := (&Handler{Queries: queries}).delegatedWriteAllowed(ctx, workspaceID, uuidToString(proposer), entry.change.DelegatedField); !allowed {
				return decisionIntentRefusal{http.StatusForbidden, "not_permitted: this agent may not propose " + entry.change.DelegatedField + " writes " + batchItemLabel(i, entry.item.Type)}
			}
		}
		if err := authorizeConfigChange(ctx, entry.change, queries, workspaceID, proposer, entry.item.Params, itemRead.read); err != nil {
			return annotateBatchItem(err, i, entry.item.Type)
		}
	}
	return nil
}

// checkBatchWriteItem applies the rules the config-change core applies to a
// single write, to one item: denylist, the action's bound fields, the item's
// base digest, governed blocks and the item's after digest. An item that
// already holds its approved value is the readback after Apply, not drift; a
// target moved to that value some other way still moves the batch digest.
func checkBatchWriteItem(entry batchWriteEntry, read configChangeRead, status int) error {
	if err := decisionaction.CheckConfigChange(read.Field, read.Keys); err != nil {
		return decisionIntentRefusal{http.StatusForbidden, decisionaction.CodeDenylisted + ": " + err.Error()}
	}
	if !slices.Contains(entry.change.Fields, read.Field) {
		return decisionIntentRefusal{http.StatusForbidden, decisionaction.CodeDenylisted + ": this action may not write " + read.Field}
	}
	applied := read.LiveSHA256 == read.AfterSHA256
	if read.LiveSHA256 != entry.claim.BaseSHA256 && !applied {
		return errPreconditionDrift
	}
	if !read.HumanBlocksIntact {
		return decisionIntentRefusal{status, "governed_blocks_changed: a governed:human block may not change"}
	}
	afterClaim := entry.claim.AfterSHA256
	if entry.change.ServerAfter {
		afterClaim = read.AfterSHA256
	}
	if read.AfterSHA256 != afterClaim {
		return decisionIntentRefusal{status, afterDigestMismatchCode + ": after_sha256 is not the digest of the change the server computes"}
	}
	return nil
}

func readBatchWrite(ctx context.Context, queries *db.Queries, workspaceID pgtype.UUID, raw json.RawMessage) (configChangeRead, error) {
	params, entries, err := parseBatchWriteParams(workspaceID, raw, http.StatusBadRequest)
	if err != nil {
		return configChangeRead{}, err
	}
	status := http.StatusBadRequest
	if configChangeAtApproval(ctx) {
		status = http.StatusConflict
	}
	items := make([]batchWriteItemRead, len(entries))
	liveEntries := make([]decisionaction.BatchWriteDigestEntry, len(entries))
	afterEntries := make([]decisionaction.BatchWriteDigestEntry, len(entries))
	summaries := make([]map[string]any, len(entries))
	receipt := make([]map[string]any, len(entries))
	beforeSections := make([]string, len(entries))
	afterSections := make([]string, len(entries))
	humanIntact := true
	for i, entry := range entries {
		read, err := entry.change.Read(ctx, queries, workspaceID, entry.item.Params)
		if err != nil {
			return configChangeRead{}, annotateBatchItem(err, i, entry.item.Type)
		}
		if err := checkBatchWriteItem(entry, read, status); err != nil {
			return configChangeRead{}, annotateBatchItem(err, i, entry.item.Type)
		}
		kind, hunks, err := configChangeDiff(read)
		if err != nil {
			return configChangeRead{}, annotateBatchItem(err, i, entry.item.Type)
		}
		name, err := batchWriteTargetName(ctx, queries, workspaceID, entry.item)
		if err != nil {
			return configChangeRead{}, annotateBatchItem(err, i, entry.item.Type)
		}
		items[i] = batchWriteItemRead{entry: entry, read: read}
		humanIntact = humanIntact && read.HumanBlocksIntact
		liveEntries[i] = decisionaction.BatchWriteDigestEntry{Type: entry.item.Type, TargetID: read.TargetID, SHA256: read.LiveSHA256}
		afterEntries[i] = decisionaction.BatchWriteDigestEntry{Type: entry.item.Type, TargetID: read.TargetID, SHA256: read.AfterSHA256}
		summary := map[string]any{
			"index": i, "type": entry.item.Type, "field": read.Field, "target_id": read.TargetID, "target_name": name,
			"before_sha256": read.LiveSHA256, "after_sha256": read.AfterSHA256,
			"diff_kind": kind, "diff": hunks, "keys": nonNilKeys(read.Keys),
		}
		if meta := previewMeta(read, kind, hunks); meta != nil {
			summary["meta"] = meta
		}
		if section := previewSection(read, kind, hunks); section != nil {
			summary["section"] = section
		}
		summaries[i] = summary
		receipt[i] = map[string]any{
			"type": entry.item.Type, "field": read.Field, "target_id": read.TargetID, "keys": nonNilKeys(read.Keys),
			"before_sha256": read.LiveSHA256, "after_sha256": read.AfterSHA256,
		}
		header := fmt.Sprintf("=== %s %s (%s) ===", read.Field, name, read.TargetID)
		beforeSections[i] = header + "\n" + configReadText(read, true)
		afterSections[i] = header + "\n" + configReadText(read, false)
	}
	beforeText := strings.Join(beforeSections, "\n\n")
	afterText := strings.Join(afterSections, "\n\n")
	return configChangeRead{
		Field:             decisionaction.ConfigBatchWriteField,
		TargetID:          params.WorkspaceID,
		Before:            beforeText,
		After:             afterText,
		BeforeText:        &beforeText,
		AfterText:         &afterText,
		LiveSHA256:        decisionaction.BatchWriteDigest(params.WorkspaceID, liveEntries),
		AfterSHA256:       decisionaction.BatchWriteDigest(params.WorkspaceID, afterEntries),
		HumanBlocksIntact: humanIntact,
		Meta:              map[string]any{"target_count": len(entries), "items": summaries},
		ReceiptItems:      receipt,
		batchItems:        items,
	}, nil
}

// configReadText is the text an item's before or after side shows: the raw text
// of a text field, otherwise the indented JSON of the value.
func configReadText(read configChangeRead, before bool) string {
	switch {
	case read.BeforeText != nil && read.AfterText != nil && before:
		return *read.BeforeText
	case read.BeforeText != nil && read.AfterText != nil:
		return *read.AfterText
	case read.BeforeLines != nil || read.AfterLines != nil:
		if before {
			return strings.Join(read.BeforeLines, "\n")
		}
		return strings.Join(read.AfterLines, "\n")
	}
	value := read.After
	if before {
		value = read.Before
	}
	encoded, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return ""
	}
	return string(encoded)
}

// batchWriteTargetName resolves the entity an item writes in this workspace, so
// the card names it from the live row and not from the proposal.
func batchWriteTargetName(ctx context.Context, queries *db.Queries, workspaceID pgtype.UUID, item decisionaction.ConfigBatchWriteItem) (string, error) {
	switch item.Type {
	case "agent.instructions.set":
		agent, err := loadAgentInstructionsTarget(ctx, queries, workspaceID, item.Params)
		return agent.Name, err
	case "squad.instructions.set":
		squad, err := loadSquadTarget(ctx, queries, workspaceID, item.Params, http.StatusBadRequest, false)
		return squad.Name, err
	case decisionaction.WorkflowStepsSet, decisionaction.WorkflowStepInstructionsSet:
		workflow, err := loadWorkflowTarget(ctx, queries, workspaceID, item.Params, http.StatusBadRequest, false)
		return workflow.Name, err
	default:
		workspace, err := loadWorkspaceTarget(ctx, queries, workspaceID, item.Params, http.StatusBadRequest, false)
		return workspace.Name, err
	}
}

// itemExecution is the execution of one item: the approval's own, with the
// item's params standing in for the batch's.
func itemExecution(execution decisionActionExecution, item decisionaction.ConfigBatchWriteItem) decisionActionExecution {
	execution.Action.Params = item.Params
	return execution
}

func applyBatchWrite(ctx context.Context, execution decisionActionExecution, read configChangeRead) error {
	hook := batchWriteApplyHook.Load()
	for _, itemRead := range read.batchItems {
		if hook != nil {
			if err := (*hook)(itemRead.entry.item); err != nil {
				return err
			}
		}
		if err := itemRead.entry.change.Apply(ctx, itemExecution(execution, itemRead.entry.item), itemRead.read); err != nil {
			return err
		}
	}
	return nil
}

func publishBatchWrite(ctx context.Context, handler *Handler, action db.DecisionAction) error {
	_, entries, err := parseBatchWriteParams(action.WorkspaceID, action.Params, http.StatusInternalServerError)
	if err != nil {
		return err
	}
	var failures []error
	for _, entry := range entries {
		if entry.change.Publish == nil {
			continue
		}
		itemAction := action
		itemAction.Params = entry.item.Params
		if err := entry.change.Publish(ctx, handler, itemAction); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// batchWriteAgentsVisible refuses a batch that names an agent the viewer could
// not view: the card quotes agent instructions, so it is withheld in that case.
func (handler *Handler) batchWriteAgentsVisible(ctx context.Context, workspaceID pgtype.UUID, raw json.RawMessage, viewer pgtype.UUID) error {
	var params decisionaction.ConfigBatchWriteParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return err
	}
	for _, item := range params.Items {
		if item.Type != "agent.instructions.set" {
			continue
		}
		target, err := decisionaction.BatchWriteTarget(item.Type, item.Params)
		if err != nil {
			return err
		}
		if _, err := handler.agentForAction(ctx, workspaceID, target, viewer); err != nil {
			return err
		}
	}
	return nil
}
