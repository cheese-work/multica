package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/multica-ai/multica/server/internal/cli"
	"github.com/multica-ai/multica/server/internal/decisionaction"
)

// batchWriteAliasField is the short form of decisionaction.ConfigBatchWriteField.
const batchWriteAliasField = "batch-write"

// batchWriteManifestEntry is one write of a config.batch_write manifest. It names the
// same field, target and new value `multica config propose <field>` takes.
//
//	[{"field": "agent.instructions", "target_id": "<agent id>", "file": "agent.md"},
//	 {"field": "workflow.step.instructions", "target_id": "<workflow id>", "status_key": "todo", "after": "text"},
//	 {"field": "workspace.settings", "settings": {"mermaid_orientation": "author"}}]
type batchWriteManifestEntry struct {
	Field     string                     `json:"field"`
	TargetID  string                     `json:"target_id"`
	After     *string                    `json:"after"`
	File      string                     `json:"file"`
	Steps     json.RawMessage            `json:"steps"`
	StatusKey string                     `json:"status_key"`
	Settings  map[string]json.RawMessage `json:"settings"`
	text      string
}

// batchWriteFields are the manifest fields, each reusing a single-write proposal.
var batchWriteFields = []string{
	"agent.instructions", "squad.instructions", "workspace.context",
	"workflow.steps", "workflow.step.instructions", decisionaction.SettingsField,
}

func parseBatchWriteManifest(manifestPath, raw string) ([]batchWriteManifestEntry, error) {
	var entries []batchWriteManifestEntry
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&entries); err != nil {
		return nil, fmt.Errorf("config.batch_write manifest must be a JSON array of writes: %w", err)
	}
	if dec.More() {
		return nil, errors.New("config.batch_write manifest has trailing content")
	}
	if len(entries) == 0 || len(entries) > decisionaction.MaxBatchWriteItems {
		return nil, fmt.Errorf("config.batch_write manifest must contain 1 to %d writes", decisionaction.MaxBatchWriteItems)
	}
	baseDir := filepath.Dir(manifestPath)
	seen := map[string]bool{}
	for i := range entries {
		e := &entries[i]
		fail := func(format string, args ...any) error {
			return fmt.Errorf("item %d (%s): %s", i, e.Field, fmt.Sprintf(format, args...))
		}
		if !slices.Contains(batchWriteFields, e.Field) {
			return nil, fail("%s: this field cannot be part of a batch write", decisionaction.CodeDenylisted)
		}
		e.TargetID = strings.ToLower(e.TargetID)
		switch e.Field {
		case "workspace.context", decisionaction.SettingsField:
			if e.TargetID != "" {
				return nil, fail("target_id is not accepted (the write targets this workspace)")
			}
		default:
			if !uuidShape.MatchString(e.TargetID) {
				return nil, fail("target_id %q is not a UUID", e.TargetID)
			}
		}
		if e.Field != "workflow.step.instructions" && e.StatusKey != "" {
			return nil, fail("status_key applies to workflow.step.instructions only")
		}
		if e.Field != "workflow.steps" && len(e.Steps) > 0 {
			return nil, fail("steps applies to workflow.steps only")
		}
		if e.Field != decisionaction.SettingsField && len(e.Settings) > 0 {
			return nil, fail("settings applies to workspace.settings only")
		}
		key := e.Field + ":" + e.TargetID
		if strings.HasPrefix(e.Field, "workflow.") {
			key = "workflow:" + e.TargetID
		}
		if seen[key] {
			return nil, fail("repeats a target of the batch")
		}
		seen[key] = true
		if e.Field == decisionaction.SettingsField {
			if len(e.Settings) == 0 || e.After != nil || e.File != "" {
				return nil, fail("takes settings and no after or file")
			}
			continue
		}
		sources := 0
		if e.After != nil {
			sources++
		}
		if e.File != "" {
			sources++
		}
		if len(e.Steps) > 0 {
			sources++
		}
		if sources != 1 {
			return nil, fail("must set exactly one of after, file or steps")
		}
		switch {
		case e.After != nil:
			e.text = *e.After
		case len(e.Steps) > 0:
			e.text = string(e.Steps)
		default:
			path := e.File
			if !filepath.IsAbs(path) {
				path = filepath.Join(baseDir, path)
			}
			loaded, err := readDecisionText(path, "item file")
			if err != nil {
				return nil, fail("%v", err)
			}
			e.text = loaded
		}
		if strings.ContainsRune(e.text, 0) {
			return nil, fail("text must not contain a NUL byte")
		}
	}
	return entries, nil
}

// batchWriteProposal builds each write with the proposal of its single field and
// wraps them in one config.batch_write action. Any invalid item stops the whole
// manifest before anything is written.
func batchWriteProposal(ctx context.Context, client *cli.APIClient, entries []batchWriteManifestEntry) (*proposal, error) {
	workspaceID := strings.ToLower(client.WorkspaceID)
	items := make([]map[string]any, 0, len(entries))
	liveEntries := make([]decisionaction.BatchWriteDigestEntry, 0, len(entries))
	afterEntries := make([]decisionaction.BatchWriteDigestEntry, 0, len(entries))
	summary := make([]string, 0, len(entries))
	for i, e := range entries {
		if err := checkProposeField(e.Field, e.Settings); err != nil {
			return nil, fmt.Errorf("item %d (%s): %w", i, e.Field, err)
		}
		p, err := buildProposal(ctx, client, e.Field, e.TargetID, e.text, e.StatusKey, e.Settings)
		if err != nil {
			return nil, fmt.Errorf("item %d (%s): %w", i, e.Field, err)
		}
		raw, err := json.Marshal(p.Params)
		if err != nil {
			return nil, err
		}
		target, err := decisionaction.BatchWriteTarget(p.Type, raw)
		if err != nil {
			return nil, fmt.Errorf("item %d (%s): %w", i, e.Field, err)
		}
		target = strings.ToLower(target)
		if p.BaseSHA256 == p.AfterSHA256 {
			return nil, fmt.Errorf("item %d (%s): makes no change to %s", i, e.Field, target)
		}
		items = append(items, map[string]any{"type": p.Type, "params": p.Params})
		liveEntries = append(liveEntries, decisionaction.BatchWriteDigestEntry{Type: p.Type, TargetID: target, SHA256: p.BaseSHA256})
		afterEntries = append(afterEntries, decisionaction.BatchWriteDigestEntry{Type: p.Type, TargetID: target, SHA256: p.AfterSHA256})
		summary = append(summary, fmt.Sprintf("  %2d. %-28s %s  %s -> %s", i, e.Field, target, short(p.BaseSHA256), short(p.AfterSHA256)))
	}
	base := decisionaction.BatchWriteDigest(workspaceID, liveEntries)
	return &proposal{
		Type:       decisionaction.ConfigBatchWrite,
		BaseSHA256: base, AfterSHA256: decisionaction.BatchWriteDigest(workspaceID, afterEntries),
		Params:  map[string]any{"workspace_id": workspaceID, "items": items, "base_sha256": base},
		Summary: summary,
	}, nil
}

func short(digest string) string {
	if len(digest) > 12 {
		return digest[:12]
	}
	return digest
}
