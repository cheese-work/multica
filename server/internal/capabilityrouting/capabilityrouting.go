// Package capabilityrouting reads and validates the workspace setting
// capability_routing (CHE-7666): per issue type, the author agent and the
// ordered reviewer agents. Agents are capability profiles; the workflow step
// names the role and this table names who fills it.
package capabilityrouting

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"
)

// SettingsKey is the workspace settings key. The setting is unset by default,
// and an unset table routes nothing.
const SettingsKey = "capability_routing"

// Entry is the routing of one issue type.
type Entry struct {
	Author    string   `json:"author"`
	Reviewers []string `json:"reviewers"`
	// CapabilityAuthors maps a host-capability label (CHE-12747), such as
	// "needs:postgres" or "host:gpubox", to the author agent whose runtime has that
	// capability. Absent, an issue's labels never change its author.
	CapabilityAuthors map[string]string `json:"capability_authors,omitempty"`
}

// capabilityPrefixes are the label prefixes that name a host capability.
var capabilityPrefixes = []string{"needs:", "host:"}

func capabilityKey(label string) (string, bool) {
	label = strings.ToLower(strings.TrimSpace(label))
	for _, p := range capabilityPrefixes {
		if strings.HasPrefix(label, p) && len(label) > len(p) && !strings.ContainsAny(label, " \t\r\n") {
			return label, true
		}
	}
	return "", false
}

// NeedsFromLabels lists the distinct, sorted capability keys among an issue's
// label names; other labels are ignored.
func NeedsFromLabels(names []string) []string {
	var out []string
	for _, n := range names {
		if key, ok := capabilityKey(n); ok && !slices.Contains(out, key) {
			out = append(out, key)
		}
	}
	slices.Sort(out)
	return out
}

// AuthorFor is the author for an issue that needs the given capabilities. With
// none it is the entry's own Author, so the default is unchanged. Otherwise
// every capability must map to one agent; else it fails closed.
func (e Entry) AuthorFor(needs []string) (string, error) {
	if len(needs) == 0 {
		return e.Author, nil
	}
	var chosen string
	for _, need := range needs {
		id, ok := e.CapabilityAuthors[need]
		if !ok {
			return "", fmt.Errorf("no eligible runtime for capability %s: the routing entry maps it to no author agent", need)
		}
		if chosen != "" && chosen != id {
			return "", fmt.Errorf("no eligible runtime for capabilities %s: they map to different agents", strings.Join(needs, ", "))
		}
		chosen = id
	}
	return chosen, nil
}

// DefaultKey names the entry that routes an issue whose title has no type or
// whose type the table does not list (CHE-9318).
const DefaultKey = "default"

// Config maps a lowercase issue type (as in workflow_by_type) to its routing.
type Config map[string]Entry

// For is the entry of an issue type, else the DefaultKey entry. An empty type
// (an untyped title) takes the default.
func (c Config) For(typ string) (Entry, bool) {
	if entry, ok := c[typ]; ok && typ != "" {
		return entry, true
	}
	entry, ok := c[DefaultKey]
	return entry, ok
}

// Validate checks a stored value's shape. That every id is a workspace agent
// needs the database and is checked by the caller with AgentIDs.
func Validate(raw []byte) error {
	_, err := Parse(raw)
	return err
}

// Parse validates raw and returns the table with every id in canonical
// lowercase form.
func Parse(raw []byte) (Config, error) {
	var table map[string]json.RawMessage
	if err := json.Unmarshal(raw, &table); err != nil || table == nil {
		return nil, fmt.Errorf("%s must be an object of issue type to {author, reviewers}", SettingsKey)
	}
	if len(table) == 0 {
		return nil, fmt.Errorf("%s must name at least one issue type; use null to remove it", SettingsKey)
	}
	cfg := make(Config, len(table))
	for key, body := range table {
		if key == "" || key != strings.ToLower(key) || strings.ContainsAny(key, " \t\r\n") {
			return nil, fmt.Errorf("%s key %q must be a lowercase issue type without spaces", SettingsKey, key)
		}
		entry, err := parseEntry(key, body)
		if err != nil {
			return nil, err
		}
		cfg[key] = entry
	}
	return cfg, nil
}

func parseEntry(key string, body json.RawMessage) (Entry, error) {
	var in struct {
		Author            *string           `json:"author"`
		Reviewers         []string          `json:"reviewers"`
		CapabilityAuthors map[string]string `json:"capability_authors"`
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&in); err != nil {
		return Entry{}, fmt.Errorf("%s.%s must be {author, reviewers}: %w", SettingsKey, key, err)
	}
	author, ok := agentID(in.Author)
	if !ok {
		return Entry{}, fmt.Errorf("%s.%s.author must be an agent id (UUID)", SettingsKey, key)
	}
	if len(in.Reviewers) == 0 {
		return Entry{}, fmt.Errorf("%s.%s.reviewers must name at least one agent", SettingsKey, key)
	}
	entry := Entry{Author: author, Reviewers: make([]string, 0, len(in.Reviewers))}
	for _, raw := range in.Reviewers {
		id, ok := agentID(&raw)
		if !ok {
			return Entry{}, fmt.Errorf("%s.%s.reviewers holds %q, which is not an agent id (UUID)", SettingsKey, key, raw)
		}
		if id == author {
			return Entry{}, fmt.Errorf("%s.%s: the author %s cannot also be a reviewer", SettingsKey, key, id)
		}
		if slices.Contains(entry.Reviewers, id) {
			return Entry{}, fmt.Errorf("%s.%s.reviewers names %s twice", SettingsKey, key, id)
		}
		entry.Reviewers = append(entry.Reviewers, id)
	}
	for capKey, raw := range in.CapabilityAuthors {
		if capKey != strings.ToLower(capKey) {
			return Entry{}, fmt.Errorf("%s.%s.capability_authors key %q must be lowercase", SettingsKey, key, capKey)
		}
		if _, ok := capabilityKey(capKey); !ok {
			return Entry{}, fmt.Errorf("%s.%s.capability_authors key %q must be needs:<capability> or host:<name>", SettingsKey, key, capKey)
		}
		id, ok := agentID(&raw)
		if !ok {
			return Entry{}, fmt.Errorf("%s.%s.capability_authors.%s must be an agent id (UUID)", SettingsKey, key, capKey)
		}
		if slices.Contains(entry.Reviewers, id) {
			return Entry{}, fmt.Errorf("%s.%s.capability_authors.%s: agent %s is also a reviewer", SettingsKey, key, capKey, id)
		}
		if entry.CapabilityAuthors == nil {
			entry.CapabilityAuthors = map[string]string{}
		}
		entry.CapabilityAuthors[capKey] = id
	}
	return entry, nil
}

func agentID(raw *string) (string, bool) {
	if raw == nil {
		return "", false
	}
	var id pgtype.UUID
	if id.Scan(*raw) != nil || !id.Valid {
		return "", false
	}
	return id.String(), true
}

// AgentIDs lists every distinct agent the table names, sorted.
func (c Config) AgentIDs() []string {
	var ids []string
	for _, entry := range c {
		all := append([]string{entry.Author}, entry.Reviewers...)
		for _, id := range entry.CapabilityAuthors {
			all = append(all, id)
		}
		for _, id := range all {
			if !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	slices.Sort(ids)
	return ids
}

// FromSettings reads the table from a decoded workspace settings object. It is
// the lenient reader: an absent or malformed setting, or a malformed entry, is
// skipped so a bad value routes nothing instead of failing the caller.
func FromSettings(settings map[string]any) Config {
	value, ok := settings[SettingsKey].(map[string]any)
	if !ok {
		return Config{}
	}
	cfg := Config{}
	for key, body := range value {
		raw, err := json.Marshal(body)
		if err != nil {
			continue
		}
		entry, err := parseEntry(key, raw)
		if err != nil {
			continue
		}
		cfg[key] = entry
	}
	return cfg
}
