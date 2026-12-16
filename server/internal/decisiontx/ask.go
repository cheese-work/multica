package decisiontx

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/multica-ai/multica/server/internal/util"
)

type AskOption struct {
	Label       string   `json:"label"`
	WhatHappens string   `json:"what_happens"`
	Pros        []string `json:"pros"`
	Cons        []string `json:"cons"`
	CostOrTime  string   `json:"cost_or_time"`
	// OptionKey is the machine key of a waiver-topic option (CHE-4383 B2a). Empty on every other ask.
	OptionKey string `json:"option_key,omitempty"`
	// AfterChoice says who acts once this option is picked: agent_run, human_steps or record_only (CHE-5902).
	AfterChoice string `json:"after_choice,omitempty"`
	// AgentCommands are the commands an agent_run option runs after the answer, each an argv array.
	AgentCommands [][]string `json:"agent_commands,omitempty"`
	// AgentSurface names a console-only surface (a key of the agent_cannot_do catalog) the option promises to use.
	AgentSurface string `json:"agent_surface,omitempty"`
	// Action is the typed action of a server_action option; AfterWait is the event a human_steps option waits on (CHE-7358).
	Action    *OptionAction `json:"action,omitempty"`
	AfterWait *AfterWait    `json:"after_wait,omitempty"`
	// Design cites the doop frame this option picks (CHE-7064 D1.2).
	Design *OptionDesign `json:"design,omitempty"`
}

// OptionDesign is the doop frame an option cites. FrameUpdatedAt is server-owned:
// a caller value that is not zero is refused, and the server stamps it after the
// design guard passes.
type OptionDesign struct {
	FrameURL       string `json:"frame_url"`
	AttestationID  string `json:"attestation_id"`
	FrameUpdatedAt int64  `json:"frame_updated_at,omitempty"`
}

type Ask struct {
	ContextELI10   string      `json:"context_eli10"`
	AgentDid       string      `json:"agent_did"`
	Decision       string      `json:"decision"`
	StakesIfWrong  string      `json:"stakes_if_wrong"`
	Options        []AskOption `json:"options"`
	Recommendation string      `json:"recommendation"`
	// RecommendedOption is the exact label of the recommended option (CHE-3628). Required with two or more options; the server moves it first. The recommendation prose is never read for order.
	RecommendedOption string `json:"recommended_option,omitempty"`
	// Confidence is the asking agent's own 0..1 confidence that its recommendation is right (optional, CHE-3628).
	Confidence       *float64 `json:"confidence,omitempty"`
	DefaultIfNoReply string   `json:"default_if_no_reply"`
	SourceIssueID    string   `json:"source_issue_id"`
	// CoversIssueIDs names the other issues whose wait this open card covers (CHE-4029). The decision wait guard reads it from the stored ask.
	CoversIssueIDs  []string    `json:"covers_issue_ids,omitempty"`
	SourceCommentID string      `json:"source_comment_id"`
	HumanSteps      []HumanStep `json:"human_steps"`
	Probes          []string    `json:"probes"`
	// StateClaims are required on every agent-sent ask (CHE-5950).
	StateClaims []StateClaim `json:"state_claims,omitempty"`
	AfterDone   string       `json:"after_done"`
	Subject     string       `json:"subject,omitempty"`
	Artifacts   []Artifact   `json:"artifacts,omitempty"`
	// WhyHuman, Steps and DoneWhen are the action-kind fields (CHE-2394).
	WhyHuman string   `json:"why_human,omitempty"`
	Steps    []string `json:"steps,omitempty"`
	DoneWhen string   `json:"done_when,omitempty"`
	// Observed, Files and DryRun are the human-ask guard evidence of an action card (CHE-5753).
	Observed string      `json:"observed,omitempty"`
	Files    []StepFile  `json:"files,omitempty"`
	DryRun   *StepDryRun `json:"dry_run,omitempty"`
	// Topic and Waiver are the closed waiver-ask contract (CHE-4383 B2a); both are empty on every other ask.
	Topic  string  `json:"topic,omitempty"`
	Waiver *Waiver `json:"waiver,omitempty"`
	// SettingsNeeded names the workspace.settings keys whose value this ask wants a person to supply (CHE-5951).
	SettingsNeeded []string `json:"settings_needed,omitempty"`
	// Kind is set by DecodeAskKind; the stored kind is its own column, so it is not fingerprinted.
	Kind string `json:"-"`
	// AskedBy is the asking agent's name, set by the server for a new request;
	// it is not caller input, so it is never decoded or fingerprinted.
	AskedBy string `json:"-"`
}

// Artifact is a file the human approves. The server checks that it is an
// attachment of the source issue and that its stored bytes hash to SHA256.
type Artifact struct {
	AttachmentID           string             `json:"attachment_id"`
	Label                  string             `json:"label"`
	SHA256                 string             `json:"sha256"`
	SupersedesAttachmentID string             `json:"supersedes_attachment_id,omitempty"`
	SignedBy               *ArtifactSignature `json:"signed_by,omitempty"`
	// SupersedesSignedBy is the signature of the superseded revision, so a diff
	// can say who signed the file it is measured against.
	SupersedesSignedBy *ArtifactSignature `json:"supersedes_signed_by,omitempty"`
}

// ArtifactSignature names the reviewer agent and the signed review comment.
type ArtifactSignature struct {
	Reviewer  string `json:"reviewer"`
	CommentID string `json:"comment_id"`
}

// AskError carries a fixed, field-named message. It never echoes decoder text,
// Go type names or input values, so it is safe to return to a caller.
type AskError struct{ Field, Problem string }

func (err *AskError) Error() string { return err.Field + " " + err.Problem }

// DesignVersionServerOwnedCode is the refusal code of a caller-set design.frame_updated_at.
const DesignVersionServerOwnedCode = "design_version_server_owned"

// CodedAskError is an AskError that also carries a stable refusal code.
type CodedAskError struct {
	AskError
	Code string
}

func (err *CodedAskError) Error() string { return err.Code + ": " + err.AskError.Error() }

// Unwrap lets errors.As find the AskError.
func (err *CodedAskError) Unwrap() error { return &err.AskError }

const askOptionShape = "must be an object with label, what_happens, pros, cons, cost_or_time"

var (
	askFields    = []string{"context_eli10", "agent_did", "decision", "stakes_if_wrong", "options", "recommendation", "recommended_option", "confidence", "default_if_no_reply", "source_issue_id", "covers_issue_ids", "source_comment_id", "human_steps", "probes", "state_claims", "after_done", "subject", "artifacts", "topic", "waiver", "settings_needed"}
	optionFields = []string{"label", "what_happens", "pros", "cons", "cost_or_time", "option_key", "after_choice", "agent_surface", "agent_commands", "action", "after_wait", "design"}
	// actionFields is the whole action ask: no options, recommendation, decision or stakes.
	actionFields = []string{"context_eli10", "agent_did", "why_human", "steps", "done_when", "default_if_no_reply", "source_issue_id", "source_comment_id", "observed", "files", "dry_run", "state_claims", "settings_needed"}
	safeKey      = regexp.MustCompile(`^[a-z0-9_]{1,40}$`)
)

func errAskObject() error { return &AskError{"ask", "must be one JSON object"} }

// Request kinds. A decision asks the person to choose; an action asks them to do
// something an agent cannot (CHE-2394).
const (
	KindDecision = "decision"
	KindAction   = "action"
)

// DecodeAskKind decodes an ask with the strict decoder of its kind.
func DecodeAskKind(raw []byte, kind string) (Ask, error) {
	return DecodeAskKindWithInlineSource(raw, kind, false)
}

// DecodeAskKindWithInlineSource decodes an ask like DecodeAskKind. When
// hasInlineSource is true, the caller supplies an inline source comment to be
// created atomically with the request, so ask.source_comment_id must be omitted.
func DecodeAskKindWithInlineSource(raw []byte, kind string, hasInlineSource bool) (Ask, error) {
	switch kind {
	case KindDecision:
		return decodeAsk(raw, hasInlineSource)
	case KindAction:
		return decodeActionAsk(raw, hasInlineSource)
	}
	return Ask{}, &AskError{"kind", "must be decision or action"}
}

func decodeActionAsk(raw []byte, hasInlineSource bool) (Ask, error) {
	ask := Ask{Kind: KindAction}
	fields, err := decodeObject(raw)
	if err != nil {
		return ask, errAskObject()
	}
	if err := rejectUnknown("ask", fields, actionFields); err != nil {
		return ask, err
	}
	for _, field := range []struct {
		name string
		into *string
	}{
		{"context_eli10", &ask.ContextELI10}, {"agent_did", &ask.AgentDid}, {"why_human", &ask.WhyHuman}, {"done_when", &ask.DoneWhen},
		{"default_if_no_reply", &ask.DefaultIfNoReply}, {"source_issue_id", &ask.SourceIssueID}, {"source_comment_id", &ask.SourceCommentID},
		{"observed", &ask.Observed},
	} {
		if err := decodeString("ask."+field.name, fields[field.name], field.into); err != nil {
			return ask, err
		}
	}
	if err := decodeStrings("ask.steps", fields["steps"], &ask.Steps); err != nil {
		return ask, err
	}
	if err := decodeStepFiles("ask.files", fields["files"], &ask.Files); err != nil {
		return ask, err
	}
	if err := decodeDryRun("ask.dry_run", fields["dry_run"], &ask.DryRun); err != nil {
		return ask, err
	}
	if err := decodeSettingsNeeded(fields["settings_needed"], &ask.SettingsNeeded); err != nil {
		return ask, err
	}
	if err := decodeStateClaims(fields["state_claims"], &ask.StateClaims); err != nil {
		return ask, err
	}
	if err := ask.validateAction(hasInlineSource); err != nil {
		return ask, err
	}
	return ask, ask.validateStateClaims()
}

func (ask Ask) validateAction(hasInlineSource bool) error {
	for _, field := range []struct{ name, value string }{
		{"context_eli10", ask.ContextELI10}, {"agent_did", ask.AgentDid}, {"why_human", ask.WhyHuman},
		{"done_when", ask.DoneWhen}, {"default_if_no_reply", ask.DefaultIfNoReply},
	} {
		if strings.TrimSpace(field.value) == "" {
			return &AskError{"ask." + field.name, "is required"}
		}
	}
	if !slices.ContainsFunc(ask.Steps, func(step string) bool { return strings.TrimSpace(step) != "" }) {
		return &AskError{"ask.steps", "requires at least one nonblank item"}
	}
	for index, step := range ask.Steps {
		if agentOwned(step) {
			return &AskError{fmt.Sprintf("ask.steps[%d]", index), agentOwnedProblem(step)}
		}
	}
	if err := ask.validateSourceIDs(hasInlineSource); err != nil {
		return err
	}
	if err := ask.validateActionEvidence(); err != nil {
		return err
	}
	return ask.validateReadable()
}

func (ask Ask) validateSourceIDs(hasInlineSource bool) error {
	if _, err := util.ParseUUID(ask.SourceIssueID); err != nil {
		return &AskError{"ask.source_issue_id", "must be a UUID"}
	}
	if hasInlineSource {
		if strings.TrimSpace(ask.SourceCommentID) != "" {
			return &AskError{"ask.source_comment_id", "cannot combine with an inline source comment"}
		}
		return nil
	}
	if _, err := util.ParseUUID(ask.SourceCommentID); err != nil {
		return &AskError{"ask.source_comment_id", "must be a UUID"}
	}
	return nil
}

func (ask Ask) isAction() bool { return ask.Kind == KindAction || len(ask.Steps) > 0 }

// DecodeAsk is the one decoder for the CLI and the server. It then validates.
func DecodeAsk(raw []byte) (Ask, error) {
	return decodeAsk(raw, false)
}

func decodeAsk(raw []byte, hasInlineSource bool) (Ask, error) {
	var ask Ask
	fields, err := decodeObject(raw)
	if err != nil {
		return ask, errAskObject()
	}
	if err := rejectUnknown("ask", fields, askFields); err != nil {
		return ask, err
	}
	for _, field := range []struct {
		name string
		into *string
	}{
		{"context_eli10", &ask.ContextELI10}, {"agent_did", &ask.AgentDid}, {"decision", &ask.Decision},
		{"stakes_if_wrong", &ask.StakesIfWrong}, {"recommendation", &ask.Recommendation}, {"recommended_option", &ask.RecommendedOption},
		{"default_if_no_reply", &ask.DefaultIfNoReply}, {"source_issue_id", &ask.SourceIssueID}, {"source_comment_id", &ask.SourceCommentID},
		{"after_done", &ask.AfterDone}, {"subject", &ask.Subject}, {"topic", &ask.Topic},
	} {
		if err := decodeString("ask."+field.name, fields[field.name], field.into); err != nil {
			return ask, err
		}
	}
	if err := decodeConfidence(fields["confidence"], &ask.Confidence); err != nil {
		return ask, err
	}
	if err := decodeOptions(fields["options"], &ask.Options); err != nil {
		return ask, err
	}
	if err := decodeWaiver(fields["waiver"], &ask.Waiver); err != nil {
		return ask, err
	}
	if err := decodeSteps(fields["human_steps"], &ask.HumanSteps); err != nil {
		return ask, err
	}
	if err := decodeStrings("ask.probes", fields["probes"], &ask.Probes); err != nil {
		return ask, err
	}
	if err := decodeSettingsNeeded(fields["settings_needed"], &ask.SettingsNeeded); err != nil {
		return ask, err
	}
	if err := decodeCoversIssueIDs(fields["covers_issue_ids"], &ask.CoversIssueIDs); err != nil {
		return ask, err
	}
	if err := decodeArtifacts(fields["artifacts"], &ask.Artifacts); err != nil {
		return ask, err
	}
	if err := decodeStateClaims(fields["state_claims"], &ask.StateClaims); err != nil {
		return ask, err
	}
	if err := ask.validate(hasInlineSource); err != nil {
		return ask, err
	}
	return ask, ask.validateStateClaims()
}

func decodeConfidence(raw json.RawMessage, into **float64) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var value float64
	if err := json.Unmarshal(raw, &value); err != nil || value < 0 || value > 1 {
		return &AskError{"ask.confidence", "must be a number from 0 to 1"}
	}
	*into = &value
	return nil
}

func decodeObject(raw []byte) (map[string]json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	var fields map[string]json.RawMessage
	if err := decoder.Decode(&fields); err != nil || fields == nil {
		return nil, errAskObject()
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, errAskObject()
	}
	return fields, nil
}

func rejectUnknown(prefix string, fields map[string]json.RawMessage, known []string) error {
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		if slices.Contains(known, key) {
			continue
		}
		if safeKey.MatchString(key) {
			return &AskError{prefix + "." + key, "is not a known field"}
		}
		return &AskError{prefix, "has an unknown field"}
	}
	return nil
}

func decodeString(field string, raw json.RawMessage, into *string) error {
	if len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, into); err != nil {
		return &AskError{field, "must be a string"}
	}
	return nil
}

func decodeStrings(field string, raw json.RawMessage, into *[]string) error {
	if len(raw) == 0 {
		return nil
	}
	var items []*string
	if err := json.Unmarshal(raw, &items); err != nil {
		return &AskError{field, "must be a list of strings"}
	}
	list := make([]string, len(items))
	for index, item := range items {
		if item == nil {
			return &AskError{field, "must be a list of strings"}
		}
		list[index] = *item
	}
	*into = list
	return nil
}

func decodeOptions(raw json.RawMessage, into *[]AskOption) error {
	if len(raw) == 0 {
		return nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return &AskError{"ask.options", "must be a list"}
	}
	for index, item := range items {
		prefix := fmt.Sprintf("ask.options[%d]", index)
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(item, &fields); err != nil || fields == nil {
			return &AskError{prefix, askOptionShape}
		}
		if err := rejectUnknown(prefix, fields, optionFields); err != nil {
			return err
		}
		var option AskOption
		for _, field := range []struct {
			name string
			into *string
		}{{"label", &option.Label}, {"what_happens", &option.WhatHappens}, {"cost_or_time", &option.CostOrTime}, {"option_key", &option.OptionKey}, {"after_choice", &option.AfterChoice}, {"agent_surface", &option.AgentSurface}} {
			if err := decodeString(prefix+"."+field.name, fields[field.name], field.into); err != nil {
				return err
			}
		}
		if err := decodeStrings(prefix+".pros", fields["pros"], &option.Pros); err != nil {
			return err
		}
		if err := decodeStrings(prefix+".cons", fields["cons"], &option.Cons); err != nil {
			return err
		}
		if err := decodeArgvList(prefix+".agent_commands", fields["agent_commands"], &option.AgentCommands); err != nil {
			return err
		}
		if err := decodeAction(prefix, fields["action"], &option.Action); err != nil {
			return err
		}
		if err := decodeAfterWait(prefix, fields["after_wait"], &option.AfterWait); err != nil {
			return err
		}
		if err := decodeDesign(prefix, fields["design"], &option.Design); err != nil {
			return err
		}
		*into = append(*into, option)
	}
	return nil
}

func (ask Ask) Validate() error {
	return ask.validate(false)
}

func (ask Ask) validate(hasInlineSource bool) error {
	for _, field := range []struct{ name, value string }{
		{"context_eli10", ask.ContextELI10}, {"agent_did", ask.AgentDid}, {"decision", ask.Decision},
		{"stakes_if_wrong", ask.StakesIfWrong},
		{"recommendation", ask.Recommendation}, {"default_if_no_reply", ask.DefaultIfNoReply},
	} {
		if strings.TrimSpace(field.value) == "" {
			return &AskError{"ask." + field.name, "is required"}
		}
	}
	if len(ask.Options) < 2 {
		return &AskError{"ask.options", "requires at least two structured options"}
	}
	labels := make(map[string]bool)
	for index, option := range ask.Options {
		prefix := fmt.Sprintf("ask.options[%d]", index)
		for _, field := range []struct{ name, value string }{
			{"label", option.Label}, {"what_happens", option.WhatHappens}, {"cost_or_time", option.CostOrTime},
		} {
			if strings.TrimSpace(field.value) == "" {
				return &AskError{prefix + "." + field.name, "is required"}
			}
		}
		for _, list := range []struct {
			name  string
			items []string
		}{{"pros", option.Pros}, {"cons", option.Cons}} {
			if !slices.ContainsFunc(list.items, func(item string) bool { return strings.TrimSpace(item) != "" }) {
				return &AskError{prefix + "." + list.name, "requires at least one nonblank item"}
			}
		}
		if err := option.validateAfterChoice(prefix); err != nil {
			return err
		}
		label := strings.ToLower(strings.TrimSpace(option.Label))
		if labels[label] {
			return &AskError{prefix + ".label", "must differ from the other labels"}
		}
		labels[label] = true
	}
	if err := ask.validateSourceIDs(hasInlineSource); err != nil {
		return err
	}
	if err := ask.validateReadable(); err != nil {
		return err
	}
	if err := ask.validateHumanSteps(); err != nil {
		return err
	}
	if err := ask.validateAgentOwnedQuestion(); err != nil {
		return err
	}
	if err := ask.validateArtifacts(); err != nil {
		return err
	}
	return ask.validateWaiverContract()
}

func (ask Ask) Content(workspaceSlug string) string {
	if ask.isAction() {
		return ask.actionContent(workspaceSlug)
	}
	var options strings.Builder
	for _, option := range ask.Options {
		fmt.Fprintf(&options, "- **%s**: %s\n", option.Label, option.WhatHappens)
		if option.Design != nil && option.Design.FrameUpdatedAt != 0 {
			fmt.Fprintf(&options, "  - Frame: %s · version %s\n", option.Design.FrameURL, designVersionTime(option.Design.FrameUpdatedAt))
		}
		for _, pro := range option.Pros {
			fmt.Fprintf(&options, "  - Pro: %s\n", pro)
		}
		for _, con := range option.Cons {
			fmt.Fprintf(&options, "  - Con: %s\n", con)
		}
		fmt.Fprintf(&options, "  - Cost or time: %s\n", option.CostOrTime)
	}
	return fmt.Sprintf("**Context**\n%s\n\n**Decision**\n%s\n\n**What is at stake**\n%s\n\n**Options**\n%s\n**Recommendation**\n%s\n\n**Default if no reply**\n%s%s\n\n%s<details>\n<summary>Details</summary>\n\n%s**Agent did**\n%s\n\n%s</details>\n\nInvestigate in issue: [Issue](mention://issue/%s) · [Comment](%s#comment-%s)",
		ask.ContextELI10, ask.Decision, ask.StakesIfWrong, options.String(), ask.Recommendation, ask.DefaultIfNoReply, ask.artifactsContent(), ask.humanStepSections(), ask.askedByLine(), ask.AgentDid, ask.stateClaimsContent(), ask.SourceIssueID, util.WorkspaceIssuePath(workspaceSlug, ask.SourceIssueID), ask.SourceCommentID)
}

// ictZone is the time zone people read card times in.
var ictZone = time.FixedZone("ICT", 7*60*60)

// designVersionTime renders a doop frame version (Unix milliseconds) in ICT.
func designVersionTime(millis int64) string {
	return time.UnixMilli(millis).In(ictZone).Format("2006-01-02 15:04") + " ICT"
}

func (ask Ask) askedByLine() string {
	if ask.AskedBy == "" {
		return ""
	}
	return "**Asked by** " + ask.AskedBy + "\n\n"
}

// askSourceTail is the per-run provenance link that ends Content().
var askSourceTail = regexp.MustCompile(`\n\nInvestigate in issue: [^\n]*$`)

// WithoutSourceTail drops the provenance link, so two renders of the same
// decision from different source comments compare equal.
func WithoutSourceTail(content string) string {
	return askSourceTail.ReplaceAllString(content, "")
}

// artifactsContent lists each artifact before the source link, so the re-ask
// check, which compares the text without that link, tells two files apart.
func (ask Ask) artifactsContent() string {
	if len(ask.Artifacts) == 0 {
		return ""
	}
	lines := make([]string, len(ask.Artifacts))
	for index, artifact := range ask.Artifacts {
		lines[index] = fmt.Sprintf("- %s · `%s` · sha256 `%s`", artifact.Label, artifact.AttachmentID, artifact.SHA256)
	}
	return "\n\n**Artifacts**\n" + strings.Join(lines, "\n")
}

func (ask Ask) actionContent(workspaceSlug string) string {
	var steps strings.Builder
	for index, step := range ask.Steps {
		fmt.Fprintf(&steps, "%d. %s\n", index+1, step)
	}
	return fmt.Sprintf("**Context**\n%s\n\n**Why you**\n%s\n\n**Steps**\n%s%s\n**Done when**\n%s\n\n**Default if no reply**\n%s\n\n%s<details>\n<summary>Details</summary>\n\n%s**Agent did**\n%s\n\n</details>\n\nInvestigate in issue: [Issue](mention://issue/%s) · [Comment](%s#comment-%s)",
		ask.ContextELI10, ask.WhyHuman, steps.String(), askEvidence{ask.Observed, ask.Files, ask.DryRun}.lines(), ask.DoneWhen, ask.DefaultIfNoReply, ask.askedByLine(), ask.stateClaimsContent(), ask.AgentDid, ask.SourceIssueID, util.WorkspaceIssuePath(workspaceSlug, ask.SourceIssueID), ask.SourceCommentID)
}

const maxCoversIssueIDs = 25

func decodeCoversIssueIDs(raw json.RawMessage, into *[]string) error {
	if err := decodeStrings("ask.covers_issue_ids", raw, into); err != nil {
		return err
	}
	if len(*into) > maxCoversIssueIDs {
		return &AskError{"ask.covers_issue_ids", fmt.Sprintf("takes at most %d issues", maxCoversIssueIDs)}
	}
	seen := map[string]bool{}
	for i, id := range *into {
		field := fmt.Sprintf("ask.covers_issue_ids[%d]", i)
		parsed, err := util.ParseUUID(id)
		if err != nil {
			return &AskError{field, "must be an issue UUID"}
		}
		key := util.UUIDToString(parsed)
		if seen[key] {
			return &AskError{field, "repeats an earlier issue"}
		}
		seen[key] = true
		(*into)[i] = key
	}
	return nil
}
