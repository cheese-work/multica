package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/multica-ai/multica/server/internal/cli"
	"github.com/multica-ai/multica/server/internal/decisionaction"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/pkg/skillbundle"
)

// configProposeCmd builds the action file for a workspace config change. It
// reads the live value, hashes before and after with the recipes the server
// recomputes, and writes the file `multica decision request --action-file`
// takes. It never sends anything and never writes a secret.
var configProposeCmd = &cobra.Command{
	Use:   "propose <field> [target-id]",
	Short: "Write the decision action file for a config change (instructions, context, workflow steps, settings)",
	Long: `Read the live value, compute before_sha256 and after_sha256, and write the
action file for "multica decision request --action-file".

Fields:
  agent.instructions            <agent-id>     --file <text>
  squad.instructions            <squad-id>     --file <text>
  workspace.context                            --file <text>
  workflow.steps                <workflow-id>  --file <steps JSON array, as the workflow GET returns it>
  workflow.step.instructions    <workflow-id>  --status-key <key> --file <text>
  workflow.budget               <workflow-id>  --max-runs N (0 clears) and/or --include-child-prs=true|false
  workspace.settings                           --set key=value | key:=<json> (repeatable)
  agent.skills_trim_batch                      --file <skill-trim manifest JSON array>
  config.batch_delete                          --file <deletion manifest JSON array>
  config.batch_write (alias batch-write)       --file <manifest JSON array of the writes above>

config.batch_write puts up to 25 of the writes above (agent.instructions,
squad.instructions, workspace.context, workflow.steps, workflow.step.instructions,
workspace.settings) on one decision card with one approval, all or none. Each
manifest item names a field, a target_id, and the new value as after, file or
(workflow.steps) steps; workflow.step.instructions adds status_key, and
workspace.settings takes a settings object. Any invalid item stops the whole
manifest before anything is written.

Any other field, and any settings key off the allow table, is refused before
anything is read. Use --dry-run to print both digests and the action.`,
	Args: cobra.RangeArgs(1, 2),
	RunE: runConfigPropose,
}

func init() {
	configProposeCmd.Flags().String("file", "", "UTF-8 file holding the new text (or the steps JSON array)")
	configProposeCmd.Flags().String("out", "", "Where to write the action file")
	configProposeCmd.Flags().Bool("dry-run", false, "Print both digests and the action; write nothing")
	configProposeCmd.Flags().String("status-key", "", "Step status key (workflow.step.instructions)")
	configProposeCmd.Flags().StringArray("set", nil, "Settings key=value (string) or key:=<json>; repeatable (workspace.settings)")
	configProposeCmd.Flags().Int("max-runs", 0, "Run limit per issue, 0 clears it (workflow.budget)")
	configProposeCmd.Flags().Bool("include-child-prs", false, "Count child PRs in the run budget (workflow.budget)")
	configProposeCmd.Flags().Int("expires-in", 0, "Seconds the request stays open (0 = server default)")
	configCmd.AddCommand(configProposeCmd)
}

var uuidShape = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// objectMergeKeys mirrors the server: these settings are merged field by field.
var objectMergeKeys = []string{"auto_compact", "idle_started_guard", "step_watchdog"}

// proposal is the action file plus the digests shown to the person.
type proposal struct {
	Type, BaseSHA256, AfterSHA256 string
	Params                        map[string]any
	// Summary lists the writes of a batch, one line each.
	Summary []string
}

func runConfigPropose(cmd *cobra.Command, args []string) error {
	field := args[0]
	if field == batchWriteAliasField {
		field = decisionaction.ConfigBatchWriteField
	}
	file, _ := cmd.Flags().GetString("file")
	out, _ := cmd.Flags().GetString("out")
	dryRun, _ := cmd.Flags().GetBool("dry-run")
	statusKey, _ := cmd.Flags().GetString("status-key")
	sets, _ := cmd.Flags().GetStringArray("set")
	expires, _ := cmd.Flags().GetInt("expires-in")

	settings, err := parseSettingsSets(sets)
	if err != nil {
		return err
	}
	if err := checkProposeField(field, settings); err != nil {
		return err
	}
	if !dryRun && out == "" {
		return errors.New("--out is required (or use --dry-run)")
	}
	budget := cmd.Flags().Changed("max-runs") || cmd.Flags().Changed("include-child-prs")
	if budget && field != workflowBudgetField {
		return errors.New("--max-runs and --include-child-prs apply to workflow.budget only")
	}
	switch {
	case field == workflowBudgetField:
		if file != "" {
			return errors.New("workflow.budget takes --max-runs and --include-child-prs, not --file")
		}
		if !budget {
			return errors.New("workflow.budget needs --max-runs or --include-child-prs")
		}
	case field == decisionaction.SettingsField:
		if file != "" {
			return errors.New("workspace.settings takes --set, not --file")
		}
	case file == "":
		return errors.New("--file is required")
	}
	if field != "workflow.step.instructions" && statusKey != "" {
		return errors.New("--status-key applies to workflow.step.instructions only")
	}

	target := ""
	if len(args) == 2 {
		target = args[1]
	}
	wantsTarget := field != "workspace.context" && field != decisionaction.SettingsField && field != decisionaction.ConfigBatchDeleteField && field != decisionaction.AgentSkillsTrimBatchField && field != decisionaction.ConfigBatchWriteField
	if wantsTarget != (target != "") {
		return fmt.Errorf("%s: target id %s", field, map[bool]string{true: "is required", false: "is not accepted"}[wantsTarget])
	}
	if target != "" && !uuidShape.MatchString(target) {
		return fmt.Errorf("target id %q is not a UUID", target)
	}
	text := ""
	if file != "" {
		if text, err = readDecisionText(file, "input"); err != nil {
			return err
		}
		if strings.ContainsRune(text, 0) {
			return errors.New("input must not contain a NUL byte")
		}
	}
	var batchEntries []batchManifestEntry
	if field == decisionaction.ConfigBatchDeleteField {
		if batchEntries, err = parseBatchDeleteManifest(file, text); err != nil {
			return err
		}
	}
	var batchWriteEntries []batchWriteManifestEntry
	if field == decisionaction.ConfigBatchWriteField {
		if batchWriteEntries, err = parseBatchWriteManifest(file, text); err != nil {
			return err
		}
	}
	var skillTrimEntries []skillTrimManifestEntry
	if field == decisionaction.AgentSkillsTrimBatchField {
		if skillTrimEntries, err = parseSkillTrimBatchManifest(text); err != nil {
			return err
		}
	}

	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()
	var p *proposal
	switch field {
	case workflowBudgetField:
		var maxRuns *int
		var includeChildPRs *bool
		if cmd.Flags().Changed("max-runs") {
			n, _ := cmd.Flags().GetInt("max-runs")
			maxRuns = &n
		}
		if cmd.Flags().Changed("include-child-prs") {
			b, _ := cmd.Flags().GetBool("include-child-prs")
			includeChildPRs = &b
		}
		p, err = workflowBudgetProposal(ctx, client, target, maxRuns, includeChildPRs)
	case decisionaction.ConfigBatchDeleteField:
		p, err = batchDeleteProposal(ctx, client, batchEntries)
	case decisionaction.ConfigBatchWriteField:
		p, err = batchWriteProposal(ctx, client, batchWriteEntries)
	case decisionaction.AgentSkillsTrimBatchField:
		p, err = skillTrimBatchProposal(ctx, client, skillTrimEntries)
	default:
		p, err = buildProposal(ctx, client, field, target, text, statusKey, settings)
	}
	if err != nil {
		return err
	}
	return emitProposal(p, expires, out, dryRun)
}

// emitProposal prints both digests and writes the action file `multica decision
// request --action-file` takes (or prints the action on --dry-run).
func emitProposal(p *proposal, expires int, out string, dryRun bool) error {
	action := map[string]any{"type": p.Type, "version": 1, "params": p.Params}
	if expires > 0 {
		action["expires_in_seconds"] = expires
	}
	encoded, err := marshalIndent(action)
	if err != nil {
		return err
	}
	fmt.Printf("before_sha256: %s\nafter_sha256:  %s\n", p.BaseSHA256, p.AfterSHA256)
	for _, line := range p.Summary {
		fmt.Println(line)
	}
	if dryRun {
		fmt.Printf("%s\n", encoded)
		return nil
	}
	if err := os.WriteFile(out, append(encoded, '\n'), 0o600); err != nil {
		return fmt.Errorf("write action file: %w", err)
	}
	fmt.Printf("wrote %s\nnext: multica decision request <issue> --action-file %s\n", out, out)
	return nil
}

// checkProposeField refuses before any read. Only the fields below are
// proposed here; the server gate stays the authority and runs again at approval.
func checkProposeField(field string, settings map[string]json.RawMessage) error {
	gateField := field
	switch field {
	case "agent.instructions", "squad.instructions", "workspace.context", "workflow.steps", workflowBudgetField, decisionaction.SettingsField, decisionaction.ConfigBatchDeleteField, decisionaction.AgentSkillsTrimBatchField, decisionaction.ConfigBatchWriteField:
	case "workflow.step.instructions":
		gateField = "workflow.instructions"
	default:
		return fmt.Errorf("%s: %s", decisionaction.CodeDenylisted, "this field cannot be proposed through config propose")
	}
	keys := make([]string, 0, len(settings))
	for key := range settings {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	if err := decisionaction.CheckConfigChange(gateField, keys); err != nil {
		return fmt.Errorf("%s: %w", decisionaction.CodeDenylisted, err)
	}
	// A null removes the key; any other value must pass the server's request check.
	for _, key := range keys {
		if slices.Contains(decisionaction.ModeSettingKeys, key) && !isJSONNull(settings[key]) {
			if err := decisionaction.ValidateModeSetting(key, settings[key]); err != nil {
				return fmt.Errorf("%s: %w", decisionaction.CodeInvalidParams, err)
			}
		}
	}
	return nil
}

func parseSettingsSets(sets []string) (map[string]json.RawMessage, error) {
	settings := map[string]json.RawMessage{}
	for _, pair := range sets {
		key, value, isJSON, ok := splitParam(pair)
		if !ok {
			return nil, fmt.Errorf("--set %q must look like key=value or key:=<json>", pair)
		}
		if _, dup := settings[key]; dup {
			return nil, fmt.Errorf("--set names %s twice", key)
		}
		if !isJSON {
			encoded, _ := json.Marshal(value)
			settings[key] = encoded
			continue
		}
		if !json.Valid([]byte(value)) {
			return nil, fmt.Errorf("--set %s is not valid JSON", key)
		}
		settings[key] = json.RawMessage(value)
	}
	return settings, nil
}

func buildProposal(ctx context.Context, client *cli.APIClient, field, target, text, statusKey string, settings map[string]json.RawMessage) (*proposal, error) {
	switch field {
	case "agent.instructions":
		return textProposal(ctx, client, "/api/agents/"+url.PathEscape(target), "instructions", "agent.instructions.set", "agent_id", target, text)
	case "squad.instructions":
		return textProposal(ctx, client, "/api/squads/"+url.PathEscape(target), "instructions", "squad.instructions.set", "squad_id", target, text)
	case "workspace.context":
		return textProposal(ctx, client, "/api/workspaces/"+url.PathEscape(client.WorkspaceID), "context", "workspace.context.set", "workspace_id", client.WorkspaceID, text)
	case "workflow.steps":
		return workflowStepsProposal(ctx, client, target, text)
	case "workflow.step.instructions":
		return workflowStepInstructionsProposal(ctx, client, target, statusKey, text)
	default:
		return settingsProposal(ctx, client, settings)
	}
}

const workflowBudgetField = "workflow.budget"

// workflowBudgetProposal reads the workflow's live budget and sends only the
// fields the caller named. The after digest mirrors the server: a cap of 0
// clears the stored cap, and a field left out keeps its live value.
func workflowBudgetProposal(ctx context.Context, client *cli.APIClient, workflowID string, maxRuns *int, includeChildPRs *bool) (*proposal, error) {
	if maxRuns != nil && (*maxRuns < 0 || *maxRuns > issueworkflow.MaxRunsPerIssueLimit) {
		return nil, fmt.Errorf("--max-runs must be between 0 and %d", issueworkflow.MaxRunsPerIssueLimit)
	}
	live, err := getLive(ctx, client, "/api/issue-workflows/"+url.PathEscape(workflowID))
	if err != nil {
		return nil, err
	}
	var liveCap *int
	liveChildren := true
	if raw, ok := live["max_runs_per_issue"]; ok {
		if err := json.Unmarshal(raw, &liveCap); err != nil {
			return nil, errors.New("live max_runs_per_issue is not a number")
		}
	}
	if raw, ok := live["include_child_prs"]; ok {
		if err := json.Unmarshal(raw, &liveChildren); err != nil {
			return nil, errors.New("live include_child_prs is not a boolean")
		}
	}
	afterCap, afterChildren := liveCap, liveChildren
	params := map[string]any{"workflow_id": workflowID}
	if maxRuns != nil {
		params["max_runs_per_issue"] = *maxRuns
		afterCap = maxRuns
		if *maxRuns == 0 {
			afterCap = nil
		}
	}
	if includeChildPRs != nil {
		params["include_child_prs"] = *includeChildPRs
		afterChildren = *includeChildPRs
	}
	p := &proposal{Type: decisionaction.WorkflowBudgetSet, Params: params}
	p.BaseSHA256 = decisionaction.WorkflowBudgetDigest(workflowID, liveCap, liveChildren)
	p.AfterSHA256 = decisionaction.WorkflowBudgetDigest(workflowID, afterCap, afterChildren)
	params["base_sha256"] = p.BaseSHA256
	return p, nil
}

func getLive(ctx context.Context, client *cli.APIClient, path string) (map[string]json.RawMessage, error) {
	var live map[string]json.RawMessage
	if err := client.GetJSON(ctx, path, &live); err != nil {
		return nil, fmt.Errorf("read live value: %w", err)
	}
	return live, nil
}

// liveText reads a text column; NULL reads as "" like the server's digest.
func liveText(live map[string]json.RawMessage, key string) (string, error) {
	var value *string
	if raw, ok := live[key]; ok {
		if err := json.Unmarshal(raw, &value); err != nil {
			return "", fmt.Errorf("live %s is not text", key)
		}
	}
	if value == nil {
		return "", nil
	}
	return *value, nil
}

type batchManifestEntry struct {
	Field      string  `json:"field"`
	TargetID   string  `json:"target_id"`
	After      *string `json:"after"`
	File       string  `json:"file"`
	BaseSHA256 string  `json:"base_sha256"`
	afterText  string
}

func parseBatchDeleteManifest(manifestPath, raw string) ([]batchManifestEntry, error) {
	var entries []batchManifestEntry
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&entries); err != nil {
		return nil, errors.New("config.batch_delete manifest must be a JSON array of targets")
	}
	if dec.More() {
		return nil, errors.New("config.batch_delete manifest has trailing content")
	}
	if len(entries) == 0 || len(entries) > decisionaction.MaxBatchDeleteItems {
		return nil, fmt.Errorf("config.batch_delete manifest must contain 1 to %d targets", decisionaction.MaxBatchDeleteItems)
	}
	baseDir := filepath.Dir(manifestPath)
	seen := make(map[string]bool, len(entries))
	for i := range entries {
		e := &entries[i]
		if !slices.Contains(decisionaction.BatchDeleteAllowedFields, e.Field) {
			return nil, fmt.Errorf("%s: unsupported batch delete field %q", decisionaction.CodeDenylisted, e.Field)
		}
		if e.Field == "workspace.context" {
			if e.TargetID != "" && !uuidShape.MatchString(e.TargetID) {
				return nil, fmt.Errorf("target id %q is not a UUID", e.TargetID)
			}
			e.TargetID = strings.ToLower(e.TargetID)
			if seen["workspace.context"] {
				return nil, errors.New("duplicate target in batch: workspace.context")
			}
			seen["workspace.context"] = true
		} else {
			if !uuidShape.MatchString(e.TargetID) {
				return nil, fmt.Errorf("%s target id %q is not a UUID", e.Field, e.TargetID)
			}
			e.TargetID = strings.ToLower(e.TargetID)
			key := e.Field + ":" + e.TargetID
			if seen[key] {
				return nil, fmt.Errorf("duplicate target in batch: %s", key)
			}
			seen[key] = true
		}
		if (e.After == nil) == (e.File == "") {
			return nil, fmt.Errorf("item %s must set exactly one of after or file", e.Field)
		}
		if e.After != nil {
			e.afterText = *e.After
		} else {
			p := e.File
			if !filepath.IsAbs(p) {
				p = filepath.Join(baseDir, p)
			}
			loaded, err := readDecisionText(p, "item file")
			if err != nil {
				return nil, err
			}
			e.afterText = loaded
		}
		if strings.ContainsRune(e.afterText, 0) {
			return nil, errors.New("item text must not contain a NUL byte")
		}
	}
	return entries, nil
}

func batchDeleteProposal(ctx context.Context, client *cli.APIClient, entries []batchManifestEntry) (*proposal, error) {
	items := make([]decisionaction.ConfigBatchDeleteItem, 0, len(entries))
	for _, e := range entries {
		targetID := e.TargetID
		var path, key string
		switch e.Field {
		case "agent.instructions":
			path, key = "/api/agents/"+url.PathEscape(targetID), "instructions"
		case "squad.instructions":
			path, key = "/api/squads/"+url.PathEscape(targetID), "instructions"
		case "workspace.context":
			if targetID == "" {
				targetID = strings.ToLower(client.WorkspaceID)
			} else if targetID != strings.ToLower(client.WorkspaceID) {
				return nil, fmt.Errorf("workspace.context target_id %q must match workspace %q", targetID, client.WorkspaceID)
			}
			path, key = "/api/workspaces/"+url.PathEscape(client.WorkspaceID), "context"
		}
		live, err := getLive(ctx, client, path)
		if err != nil {
			return nil, err
		}
		before, err := liveText(live, key)
		if err != nil {
			return nil, err
		}
		beforeDigest := decisionaction.TextDigest(before)
		if e.BaseSHA256 != "" && e.BaseSHA256 != beforeDigest {
			return nil, fmt.Errorf("precondition_drift: %s:%s live digest %s != manifest base_sha256 %s", e.Field, targetID, beforeDigest, e.BaseSHA256)
		}
		if !decisionaction.IsStrictDeletionOnly(before, e.afterText) {
			return nil, fmt.Errorf("not_deletion_only: %s:%s must strictly delete text with zero added bytes", e.Field, targetID)
		}
		items = append(items, decisionaction.ConfigBatchDeleteItem{
			Field:       e.Field,
			TargetID:    targetID,
			After:       e.afterText,
			BaseSHA256:  beforeDigest,
			AfterSHA256: decisionaction.TextDigest(e.afterText),
		})
	}
	slices.SortFunc(items, func(a, b decisionaction.ConfigBatchDeleteItem) int {
		if c := strings.Compare(a.Field, b.Field); c != 0 {
			return c
		}
		return strings.Compare(a.TargetID, b.TargetID)
	})
	baseDigest := decisionaction.BatchDeleteDigest(strings.ToLower(client.WorkspaceID), items, false)
	afterDigest := decisionaction.BatchDeleteDigest(strings.ToLower(client.WorkspaceID), items, true)
	return &proposal{
		Type:        decisionaction.ConfigBatchDelete,
		BaseSHA256:  baseDigest,
		AfterSHA256: afterDigest,
		Params: map[string]any{
			"workspace_id": strings.ToLower(client.WorkspaceID),
			"items":        items,
			"base_sha256":  baseDigest,
			"after_sha256": afterDigest,
		},
	}, nil
}

type skillTrimManifestEntry struct {
	AgentID    string   `json:"agent_id"`
	SkillIDs   []string `json:"skill_ids"`
	BaseSHA256 string   `json:"base_sha256"`
}

var digestHexPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

func parseSkillTrimBatchManifest(raw string) ([]skillTrimManifestEntry, error) {
	var entries []skillTrimManifestEntry
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&entries); err != nil {
		return nil, errors.New("agent.skills_trim_batch manifest must be a JSON array of targets")
	}
	if dec.More() {
		return nil, errors.New("agent.skills_trim_batch manifest has trailing content")
	}
	if len(entries) == 0 || len(entries) > decisionaction.MaxAgentSkillsTrimTargets {
		return nil, fmt.Errorf("agent.skills_trim_batch manifest must contain 1 to %d targets", decisionaction.MaxAgentSkillsTrimTargets)
	}
	seen := make(map[string]bool, len(entries))
	for i := range entries {
		e := &entries[i]
		if !uuidShape.MatchString(e.AgentID) {
			return nil, fmt.Errorf("agent_id %q is not a UUID", e.AgentID)
		}
		e.AgentID = strings.ToLower(e.AgentID)
		if seen[e.AgentID] {
			return nil, fmt.Errorf("duplicate target in batch: %s", e.AgentID)
		}
		seen[e.AgentID] = true
		if e.SkillIDs == nil {
			return nil, fmt.Errorf("target %s skill_ids is required; use [] to trim all skills", e.AgentID)
		}
		cleanIDs := make([]string, 0, len(e.SkillIDs))
		for _, id := range e.SkillIDs {
			if !uuidShape.MatchString(id) {
				return nil, fmt.Errorf("target %s skill_id %q is not a UUID", e.AgentID, id)
			}
			cleanIDs = append(cleanIDs, strings.ToLower(id))
		}
		slices.Sort(cleanIDs)
		cleanIDs = slices.Compact(cleanIDs)
		if len(cleanIDs) > 50 {
			return nil, fmt.Errorf("target %s skill_ids holds at most 50 distinct skills", e.AgentID)
		}
		e.SkillIDs = cleanIDs
		if e.BaseSHA256 != "" && !digestHexPattern.MatchString(e.BaseSHA256) {
			return nil, fmt.Errorf("target %s base_sha256 must be a lowercase hex sha256 digest", e.AgentID)
		}
	}
	return entries, nil
}

type liveAgentSkillSummary struct {
	ID      string `json:"id"`
	Enabled *bool  `json:"enabled"`
}

type liveSkillBundle struct {
	ID          string             `json:"id"`
	Name        string             `json:"name"`
	Description string             `json:"description"`
	Content     string             `json:"content"`
	Files       []skillbundle.File `json:"files"`
}

func skillTrimBatchProposal(ctx context.Context, client *cli.APIClient, entries []skillTrimManifestEntry) (*proposal, error) {
	manifests := map[string]string{}
	loadManifest := func(skillID string) (string, error) {
		if hash, ok := manifests[skillID]; ok {
			return hash, nil
		}
		var detail liveSkillBundle
		if err := client.GetJSON(ctx, "/api/skills/"+url.PathEscape(skillID)+"?include=content", &detail); err != nil {
			return "", fmt.Errorf("read live skill %s: %w", skillID, err)
		}
		id := detail.ID
		if id == "" {
			id = skillID
		}
		hash := skillbundle.BuildManifest(skillbundle.Skill{
			ID:          strings.ToLower(id),
			Source:      skillbundle.SourceWorkspace,
			Name:        detail.Name,
			Description: detail.Description,
			Content:     detail.Content,
			Files:       detail.Files,
		}).Hash
		manifests[skillID] = hash
		return hash, nil
	}

	targets := make([]decisionaction.AgentSkillsTrimBatchTarget, 0, len(entries))
	for _, e := range entries {
		var live []liveAgentSkillSummary
		if err := client.GetJSON(ctx, "/api/agents/"+url.PathEscape(e.AgentID)+"/skills", &live); err != nil {
			return nil, fmt.Errorf("read live agent skills for %s: %w", e.AgentID, err)
		}
		liveEnabled := make(map[string]bool, len(live))
		enabledCount := 0
		for _, item := range live {
			if item.Enabled == nil {
				return nil, fmt.Errorf("live skill %s on agent %s is missing enabled state", item.ID, e.AgentID)
			}
			id := strings.ToLower(item.ID)
			liveEnabled[id] = *item.Enabled
			if *item.Enabled {
				enabledCount++
			}
		}
		if len(e.SkillIDs) >= enabledCount {
			return nil, fmt.Errorf("not_subset_only: agent %s skill_ids must be a strict subset of currently enabled skills", e.AgentID)
		}
		afterEnabled := make(map[string]bool, len(e.SkillIDs))
		for _, id := range e.SkillIDs {
			if !liveEnabled[id] {
				return nil, fmt.Errorf("not_subset_only: agent %s skill_ids must be a strict subset of currently enabled skills", e.AgentID)
			}
			afterEnabled[id] = true
		}
		for id := range liveEnabled {
			if _, err := loadManifest(id); err != nil {
				return nil, err
			}
		}
		baseDigest := computeSkillSetDigest(liveEnabled, manifests)
		if e.BaseSHA256 != "" && e.BaseSHA256 != baseDigest {
			return nil, fmt.Errorf("precondition_drift: agent %s live skill digest %s != manifest base_sha256 %s", e.AgentID, baseDigest, e.BaseSHA256)
		}
		afterDigest := computeSkillSetDigest(afterEnabled, manifests)
		targets = append(targets, decisionaction.AgentSkillsTrimBatchTarget{
			AgentID:     e.AgentID,
			SkillIDs:    e.SkillIDs,
			BaseSHA256:  baseDigest,
			AfterSHA256: afterDigest,
		})
	}
	slices.SortFunc(targets, func(a, b decisionaction.AgentSkillsTrimBatchTarget) int {
		return strings.Compare(a.AgentID, b.AgentID)
	})
	wsID := strings.ToLower(client.WorkspaceID)
	baseAggregate := decisionaction.AgentSkillsTrimBatchDigest(wsID, targets, false)
	afterAggregate := decisionaction.AgentSkillsTrimBatchDigest(wsID, targets, true)
	return &proposal{
		Type:        decisionaction.AgentSkillsTrimBatch,
		BaseSHA256:  baseAggregate,
		AfterSHA256: afterAggregate,
		Params: map[string]any{
			"workspace_id": wsID,
			"targets":      targets,
			"base_sha256":  baseAggregate,
			"after_sha256": afterAggregate,
		},
	}, nil
}

func computeSkillSetDigest(enabled map[string]bool, manifests map[string]string) string {
	ids := make([]string, 0, len(enabled))
	for id := range enabled {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	h := sha256.New()
	fmt.Fprint(h, "skill-set/v1\n")
	for _, id := range ids {
		fmt.Fprintf(h, "%s:%t:%s\n", id, enabled[id], manifests[id])
	}
	return hex.EncodeToString(h.Sum(nil))
}

func textProposal(ctx context.Context, client *cli.APIClient, path, key, actionType, idKey, id, text string) (*proposal, error) {
	live, err := getLive(ctx, client, path)
	if err != nil {
		return nil, err
	}
	before, err := liveText(live, key)
	if err != nil {
		return nil, err
	}
	p := &proposal{Type: actionType, BaseSHA256: decisionaction.TextDigest(before), AfterSHA256: decisionaction.TextDigest(text)}
	p.Params = map[string]any{idKey: id, key: text, "base_sha256": p.BaseSHA256, "after_sha256": p.AfterSHA256}
	return p, nil
}

func liveSteps(ctx context.Context, client *cli.APIClient, workflowID string) (json.RawMessage, error) {
	live, err := getLive(ctx, client, "/api/issue-workflows/"+url.PathEscape(workflowID))
	if err != nil {
		return nil, err
	}
	if len(live["steps"]) == 0 {
		return nil, errors.New("workflow has no steps in the response")
	}
	return live["steps"], nil
}

func workflowStepsProposal(ctx context.Context, client *cli.APIClient, workflowID, text string) (*proposal, error) {
	var steps []map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &steps); err != nil {
		return nil, errors.New("steps file must be one JSON array (edit the steps the workflow GET returns)")
	}
	for _, step := range steps {
		if err := normalizeStep(step); err != nil {
			return nil, err
		}
	}
	normalized, err := json.Marshal(steps)
	if err != nil {
		return nil, err
	}
	current, err := liveSteps(ctx, client, workflowID)
	if err != nil {
		return nil, err
	}
	p := &proposal{Type: "workflow.steps.set"}
	if p.BaseSHA256, err = decisionaction.WorkflowDigest(workflowID, current); err != nil {
		return nil, err
	}
	// The server hashes the steps it would store, so hash the normalized ones.
	if p.AfterSHA256, err = decisionaction.WorkflowDigest(workflowID, normalized); err != nil {
		return nil, err
	}
	p.Params = map[string]any{"workflow_id": workflowID, "steps": json.RawMessage(normalized), "base_sha256": p.BaseSHA256, "after_sha256": p.AfterSHA256}
	return p, nil
}

func workflowStepInstructionsProposal(ctx context.Context, client *cli.APIClient, workflowID, statusKey, text string) (*proposal, error) {
	if statusKey == "" {
		return nil, errors.New("--status-key is required")
	}
	current, err := liveSteps(ctx, client, workflowID)
	if err != nil {
		return nil, err
	}
	var steps []map[string]json.RawMessage
	if err := json.Unmarshal(current, &steps); err != nil {
		return nil, errors.New("live steps are not a JSON array")
	}
	found := false
	for _, step := range steps {
		var key string
		if json.Unmarshal(step["status_key"], &key) == nil && key == statusKey {
			step["instructions"], _ = json.Marshal(text)
			if err := normalizeStep(step); err != nil {
				return nil, err
			}
			var stored string
			if err := json.Unmarshal(step["instructions"], &stored); err != nil {
				return nil, err
			}
			if stored == "" && strings.TrimSpace(text) != "" {
				return nil, fmt.Errorf("step %q has no handler, so the server drops its instructions", statusKey)
			}
			text = stored // the text the server stores
			found = true
		}
	}
	if !found {
		return nil, fmt.Errorf("workflow has no step with status key %q", statusKey)
	}
	after, err := json.Marshal(steps)
	if err != nil {
		return nil, err
	}
	p := &proposal{Type: "workflow.step.instructions.set"}
	if p.BaseSHA256, err = decisionaction.WorkflowDigest(workflowID, current); err != nil {
		return nil, err
	}
	// The server computes this action's after digest; the CLI shows it for the person to compare.
	if p.AfterSHA256, err = decisionaction.WorkflowDigest(workflowID, after); err != nil {
		return nil, err
	}
	p.Params = map[string]any{"workflow_id": workflowID, "status_key": statusKey, "instructions": text, "base_sha256": p.BaseSHA256}
	return p, nil
}

func settingsProposal(ctx context.Context, client *cli.APIClient, patch map[string]json.RawMessage) (*proposal, error) {
	live, err := getLive(ctx, client, "/api/workspaces/"+url.PathEscape(client.WorkspaceID))
	if err != nil {
		return nil, err
	}
	var stored map[string]json.RawMessage
	if len(live["settings"]) > 0 {
		_ = json.Unmarshal(live["settings"], &stored)
	}
	before := make(map[string]json.RawMessage, len(patch))
	after := make(map[string]json.RawMessage, len(patch))
	for key, value := range patch {
		if isJSONNull(stored[key]) {
			before[key] = nil
		} else {
			before[key] = stored[key]
		}
		if after[key], err = settingAfter(key, value, stored[key]); err != nil {
			return nil, err
		}
	}
	for _, w := range runawayBlockWarnings(stored, after) {
		fmt.Fprintln(os.Stderr, "warning: "+w)
	}
	p := &proposal{Type: "workspace.settings.patch"}
	if p.BaseSHA256, err = decisionaction.SettingsDigest(client.WorkspaceID, before); err != nil {
		return nil, err
	}
	if p.AfterSHA256, err = decisionaction.SettingsDigest(client.WorkspaceID, after); err != nil {
		return nil, err
	}
	p.Params = map[string]any{"workspace_id": client.WorkspaceID, "settings": patch, "base_sha256": p.BaseSHA256, "after_sha256": p.AfterSHA256}
	return p, nil
}

// runawayBlockWarnings (CHE-12636) names what `run_guards.runaway=block` will
// not do, or will do by default, once the patch is applied. The umbrella only
// lowers a sub-guard: an explicit off stays off, so the operator may expect a
// protection that stays disabled; an unset sub-guard keeps its default (a
// weekly run limit, a run budget) and starts to count once the settings change.
// `after` holds the patched keys; every other key comes from `stored`.
func runawayBlockWarnings(stored, after map[string]json.RawMessage) []string {
	merged := make(map[string]json.RawMessage, len(stored)+len(after))
	for k, v := range stored {
		merged[k] = v
	}
	for k, v := range after {
		if isJSONNull(v) {
			delete(merged, k)
			continue
		}
		merged[k] = v
	}
	var umbrella struct {
		Runaway string `json:"runaway"`
	}
	if json.Unmarshal(merged["run_guards"], &umbrella) != nil || umbrella.Runaway != "block" {
		return nil
	}
	modeOf := func(raw json.RawMessage, path ...string) string {
		for _, key := range path {
			var obj map[string]json.RawMessage
			if json.Unmarshal(raw, &obj) != nil {
				return ""
			}
			raw = obj[key]
		}
		var mode string
		_ = json.Unmarshal(raw, &mode)
		return mode
	}
	guards := []struct {
		name string
		mode string
	}{
		{"run_budget.mode", modeOf(merged["run_budget"], "mode")},
		{"run_guard.mode (weekly run limit)", modeOf(merged["run_guard"], "mode")},
		{"run_guard.stop_loss.mode", modeOf(merged["run_guard"], "stop_loss", "mode")},
	}
	var out []string
	for _, g := range guards {
		switch g.mode {
		case "off":
			out = append(out, fmt.Sprintf("run_guards.runaway=block does not enable %s: it is explicitly off and stays off.", g.name))
		case "":
			out = append(out, fmt.Sprintf("%s is unset: its default applies (see `multica workspace get` effective_run_guards for the limits). Set it explicitly if you want a different mode.", g.name))
		}
	}
	return out
}

func isJSONNull(raw json.RawMessage) bool {
	return len(bytes.TrimSpace(raw)) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// settingAfter is the stored value after the patch: null removes the key, an
// unpaused switch reads as unset, object keys merge, the rest are replaced.
func settingAfter(key string, value, stored json.RawMessage) (json.RawMessage, error) {
	switch {
	case key == "background_agents":
		// Only routing.statuses, laid over the stored object, as the server does it (a null is refused there).
		statuses, err := decisionaction.ParseRoutingStatusesPatch(value)
		if err != nil {
			return nil, err
		}
		return decisionaction.MergeRoutingStatuses(stored, statuses)
	case isJSONNull(value):
		return nil, nil
	case key == "wakeups_paused":
		if bytes.Equal(bytes.TrimSpace(value), []byte("true")) {
			return value, nil
		}
		return nil, nil
	case !slices.Contains(objectMergeKeys, key):
		return value, nil
	}
	merged := map[string]json.RawMessage{}
	_ = json.Unmarshal(stored, &merged)
	var named map[string]json.RawMessage
	_ = json.Unmarshal(value, &named)
	for name, fieldValue := range named {
		merged[name] = fieldValue
	}
	out, _ := json.Marshal(merged)
	return out, nil
}

func marshalIndent(v any) ([]byte, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// normalizeStep applies the server's issueworkflow.NormalizeHandoff to one
// step in the GET shape, so the digest is of the step the server would store:
// trimmed fields, no instructions on a handler-less step, no stale handler id.
func normalizeStep(step map[string]json.RawMessage) error {
	var s issueworkflow.Step
	raw, err := json.Marshal(step)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		return errors.New("a step is not a workflow step")
	}
	s = issueworkflow.NormalizeHandoff(s)
	set := func(key string, value any, omit bool) {
		if omit {
			delete(step, key)
			return
		}
		step[key], _ = json.Marshal(value)
	}
	set("status_key", s.StatusKey, false)
	set("handler", s.Handler, false)
	set("instructions", s.Instructions, false)
	set("next_status_key", s.NextStatusKey, s.NextStatusKey == "")
	set("back_status_key", s.BackStatusKey, s.BackStatusKey == "")
	if _, ok := step["edges"]; ok {
		set("edges", s.Edges, len(s.Edges) == 0)
	}
	if _, ok := step["entry"]; ok {
		set("entry", s.Entry, len(s.Entry) == 0)
	}
	if _, ok := step["sub_workflow"]; ok {
		set("sub_workflow", s.SubWorkflow, s.SubWorkflow == nil)
	}
	return nil
}
