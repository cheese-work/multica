package capabilityrouting

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/multica-ai/multica/server/internal/issueworkflow"
)

// RulesKey is the workspace settings key of the ordered routing rules. A rule
// routes an issue by project, label, title type or title pattern; the first
// enabled rule that matches decides the author and reviewers. The key is
// separate from SettingsKey (capability_routing), which stays the fallback
// table and is never written through this key.
const RulesKey = "routing_rules"

// Limits of a stored rule set.
const (
	MaxRules          = 50
	MaxRuleIDLen      = 64
	MaxRuleNameLen    = 100
	MaxTitleRegexLen  = 256
	ruleIDPatternText = `^[a-z0-9](?:[a-z0-9_-]*[a-z0-9])?$`
)

var ruleIDPattern = regexp.MustCompile(ruleIDPatternText)

// RuleMatch holds the conditions of a rule. A condition is present when its
// array is not empty (or its pattern is not ""). Present conditions are ANDed;
// the values inside one array are ORed.
type RuleMatch struct {
	Projects   []string `json:"projects,omitempty"`
	Labels     []string `json:"labels,omitempty"`
	Types      []string `json:"types,omitempty"`
	TitleRegex string   `json:"title_regex,omitempty"`
}

// RuleAction is the routing a matching rule gives: the same shape as an Entry.
type RuleAction struct {
	Author    string   `json:"author"`
	Reviewers []string `json:"reviewers"`
}

// Rule is one routing rule.
type Rule struct {
	ID      string     `json:"id"`
	Name    string     `json:"name"`
	Enabled bool       `json:"enabled"`
	Match   RuleMatch  `json:"match"`
	Action  RuleAction `json:"action"`

	// re is the compiled title_regex, set by the parser. Match compiles on
	// demand for a rule built by hand.
	re *regexp.Regexp
}

// Rules is an ordered rule set. The first enabled rule that matches wins.
type Rules []Rule

// Input is what a rule matches: the title, the project and the labels of the
// issue being routed. IDs are compared case-insensitively.
type Input struct {
	Title     string
	ProjectID string
	LabelIDs  []string
}

// ValidateRules checks a stored value's shape. That every agent, project and
// label belongs to the workspace needs the database and is checked by the
// caller with AgentIDs, ProjectIDs and LabelIDs.
func ValidateRules(raw []byte) error {
	_, err := ParseRules(raw)
	return err
}

// ParseRules is the strict parser: any unknown field, limit breach or
// malformed rule is an error. Every id is returned in canonical lowercase form.
func ParseRules(raw []byte) (Rules, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	var items []json.RawMessage
	if err := decoder.Decode(&items); err != nil || items == nil {
		return nil, fmt.Errorf("%s must be an array of rules", RulesKey)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s has trailing data after the array", RulesKey)
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("%s must hold at least one rule; use null to remove it", RulesKey)
	}
	if len(items) > MaxRules {
		return nil, fmt.Errorf("%s holds %d rules; the limit is %d", RulesKey, len(items), MaxRules)
	}
	rules := make(Rules, 0, len(items))
	seen := map[string]bool{}
	for i, item := range items {
		rule, err := parseRule(i, item)
		if err != nil {
			return nil, err
		}
		if seen[rule.ID] {
			return nil, fmt.Errorf("%s[%d].id %q is used twice", RulesKey, i, rule.ID)
		}
		seen[rule.ID] = true
		rules = append(rules, rule)
	}
	return rules, nil
}

type ruleWire struct {
	ID      *string    `json:"id"`
	Name    *string    `json:"name"`
	Enabled *bool      `json:"enabled"`
	Match   *matchWire `json:"match"`
	Action  *struct {
		Author    *string  `json:"author"`
		Reviewers []string `json:"reviewers"`
	} `json:"action"`
}

// matchWire keeps the raw bytes of every condition so that an omitted
// condition (valid: it is not applied) differs from an explicitly empty or null
// one (refused: an empty array would otherwise read as "any" and widen the rule).
type matchWire struct {
	Projects   json.RawMessage `json:"projects"`
	Labels     json.RawMessage `json:"labels"`
	Types      json.RawMessage `json:"types"`
	TitleRegex json.RawMessage `json:"title_regex"`
}

// conditionList decodes one match array. An omitted condition is nil, nil.
// null, a non-array, an empty array and a null item are errors.
func conditionList(at string, raw json.RawMessage) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var items []*string
	if err := json.Unmarshal(raw, &items); err != nil || items == nil {
		return nil, fmt.Errorf("%s must be an array of strings; omit the condition to leave it out", at)
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("%s must not be empty; omit the condition to leave it out", at)
	}
	out := make([]string, len(items))
	for i, item := range items {
		if item == nil {
			return nil, fmt.Errorf("%s[%d] must be a string", at, i)
		}
		out[i] = *item
	}
	return out, nil
}

func parseRule(i int, body json.RawMessage) (Rule, error) {
	at := fmt.Sprintf("%s[%d]", RulesKey, i)
	var in ruleWire
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&in); err != nil {
		return Rule{}, fmt.Errorf("%s must be {id, name, enabled, match, action}: %w", at, err)
	}
	if in.ID == nil {
		return Rule{}, fmt.Errorf("%s.id is required", at)
	}
	if n := utf8.RuneCountInString(*in.ID); n > MaxRuleIDLen {
		return Rule{}, fmt.Errorf("%s.id is %d characters; the limit is %d", at, n, MaxRuleIDLen)
	}
	if !ruleIDPattern.MatchString(*in.ID) {
		return Rule{}, fmt.Errorf("%s.id %q must be a slug of lowercase letters, digits, - and _", at, *in.ID)
	}
	if in.Name == nil || strings.TrimSpace(*in.Name) == "" {
		return Rule{}, fmt.Errorf("%s.name is required", at)
	}
	if n := utf8.RuneCountInString(*in.Name); n > MaxRuleNameLen {
		return Rule{}, fmt.Errorf("%s.name is %d characters; the limit is %d", at, n, MaxRuleNameLen)
	}
	if in.Enabled == nil {
		return Rule{}, fmt.Errorf("%s.enabled must be true or false", at)
	}
	if in.Match == nil {
		return Rule{}, fmt.Errorf("%s.match is required", at)
	}
	if in.Action == nil {
		return Rule{}, fmt.Errorf("%s.action is required", at)
	}
	rule := Rule{ID: *in.ID, Name: *in.Name, Enabled: *in.Enabled}
	var err error
	if rule.Match, rule.re, err = parseMatch(at+".match", *in.Match); err != nil {
		return Rule{}, err
	}
	if rule.Action, err = parseAction(at+".action", in.Action.Author, in.Action.Reviewers); err != nil {
		return Rule{}, err
	}
	return rule, nil
}

func parseMatch(at string, in matchWire) (RuleMatch, *regexp.Regexp, error) {
	var out RuleMatch
	projects, err := conditionList(at+".projects", in.Projects)
	if err != nil {
		return RuleMatch{}, nil, err
	}
	labels, err := conditionList(at+".labels", in.Labels)
	if err != nil {
		return RuleMatch{}, nil, err
	}
	types, err := conditionList(at+".types", in.Types)
	if err != nil {
		return RuleMatch{}, nil, err
	}
	if out.Projects, err = parseIDList(at+".projects", projects); err != nil {
		return RuleMatch{}, nil, err
	}
	if out.Labels, err = parseIDList(at+".labels", labels); err != nil {
		return RuleMatch{}, nil, err
	}
	for _, typ := range types {
		if typ == "" || typ != strings.ToLower(typ) || strings.ContainsAny(typ, " \t\r\n(!:") {
			return RuleMatch{}, nil, fmt.Errorf("%s.types holds %q, which is not a lowercase issue type without spaces", at, typ)
		}
	}
	out.Types = types
	var re *regexp.Regexp
	if len(in.TitleRegex) > 0 {
		var pattern string
		if err := json.Unmarshal(in.TitleRegex, &pattern); err != nil || pattern == "" {
			return RuleMatch{}, nil, fmt.Errorf("%s.title_regex must be a non-empty string; omit the condition to leave it out", at)
		}
		if n := utf8.RuneCountInString(pattern); n > MaxTitleRegexLen {
			return RuleMatch{}, nil, fmt.Errorf("%s.title_regex is %d characters; the limit is %d", at, n, MaxTitleRegexLen)
		}
		if re, err = regexp.Compile(pattern); err != nil {
			return RuleMatch{}, nil, fmt.Errorf("%s.title_regex is not valid RE2: %w", at, err)
		}
		out.TitleRegex = pattern
	}
	if len(out.Projects) == 0 && len(out.Labels) == 0 && len(out.Types) == 0 && out.TitleRegex == "" {
		return RuleMatch{}, nil, fmt.Errorf("%s must set at least one of projects, labels, types or title_regex", at)
	}
	return out, re, nil
}

func parseIDList(at string, in []string) ([]string, error) {
	var out []string
	for _, raw := range in {
		id, ok := agentID(&raw)
		if !ok {
			return nil, fmt.Errorf("%s holds %q, which is not an id (UUID)", at, raw)
		}
		out = append(out, id)
	}
	return out, nil
}

func parseAction(at string, author *string, reviewers []string) (RuleAction, error) {
	id, ok := agentID(author)
	if !ok {
		return RuleAction{}, fmt.Errorf("%s.author must be an agent id (UUID)", at)
	}
	if len(reviewers) == 0 {
		return RuleAction{}, fmt.Errorf("%s.reviewers must name at least one agent", at)
	}
	action := RuleAction{Author: id, Reviewers: make([]string, 0, len(reviewers))}
	for _, raw := range reviewers {
		reviewer, ok := agentID(&raw)
		if !ok {
			return RuleAction{}, fmt.Errorf("%s.reviewers holds %q, which is not an agent id (UUID)", at, raw)
		}
		if reviewer == id {
			return RuleAction{}, fmt.Errorf("%s: the author %s cannot also be a reviewer", at, id)
		}
		if slices.Contains(action.Reviewers, reviewer) {
			return RuleAction{}, fmt.Errorf("%s.reviewers names %s twice", at, reviewer)
		}
		action.Reviewers = append(action.Reviewers, reviewer)
	}
	return action, nil
}

// RulesFromSettings reads the rules from a decoded workspace settings object.
// It is the lenient reader: an absent or malformed setting, or a malformed
// rule, is skipped so a bad value routes nothing instead of failing the caller.
// A duplicate id keeps its first rule. The result may be empty.
func RulesFromSettings(settings map[string]any) Rules {
	items, ok := settings[RulesKey].([]any)
	if !ok {
		return nil
	}
	var rules Rules
	seen := map[string]bool{}
	for i, item := range items {
		raw, err := json.Marshal(item)
		if err != nil {
			continue
		}
		rule, err := parseRule(i, raw)
		if err != nil || seen[rule.ID] {
			continue
		}
		seen[rule.ID] = true
		rules = append(rules, rule)
	}
	return rules
}

// Match returns the first enabled rule that matches in and its position in
// rules. It is pure: it reads no store and makes no call.
func Match(rules Rules, in Input) (Rule, int, bool) {
	for i := range rules {
		if rules[i].Enabled && rules[i].matches(in) {
			return rules[i], i, true
		}
	}
	return Rule{}, -1, false
}

func (r Rule) matches(in Input) bool {
	m := r.Match
	if len(m.Projects) == 0 && len(m.Labels) == 0 && len(m.Types) == 0 && m.TitleRegex == "" {
		return false // a rule with no condition would match every issue
	}
	if len(m.Projects) > 0 && !containsFold(m.Projects, in.ProjectID) {
		return false
	}
	if len(m.Labels) > 0 && !slices.ContainsFunc(in.LabelIDs, func(id string) bool { return containsFold(m.Labels, id) }) {
		return false
	}
	if len(m.Types) > 0 {
		typ, ok := issueworkflow.TitleType(in.Title)
		if !ok || !slices.Contains(m.Types, typ) {
			return false
		}
	}
	if m.TitleRegex != "" {
		re := r.re
		if re == nil {
			var err error
			if re, err = regexp.Compile(m.TitleRegex); err != nil {
				return false
			}
		}
		if !re.MatchString(in.Title) {
			return false
		}
	}
	return true
}

func containsFold(list []string, id string) bool {
	return id != "" && slices.ContainsFunc(list, func(v string) bool { return strings.EqualFold(v, id) })
}

// AgentIDs lists every distinct agent the rules name, sorted.
func (r Rules) AgentIDs() []string {
	var ids []string
	for _, rule := range r {
		for _, id := range append([]string{rule.Action.Author}, rule.Action.Reviewers...) {
			if !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	slices.Sort(ids)
	return ids
}

// ProjectIDs lists every distinct project the rules name, sorted.
func (r Rules) ProjectIDs() []string {
	return r.distinct(func(m RuleMatch) []string { return m.Projects })
}

// LabelIDs lists every distinct label the rules name, sorted.
func (r Rules) LabelIDs() []string { return r.distinct(func(m RuleMatch) []string { return m.Labels }) }

func (r Rules) distinct(pick func(RuleMatch) []string) []string {
	var ids []string
	for _, rule := range r {
		for _, id := range pick(rule.Match) {
			if !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	slices.Sort(ids)
	return ids
}
