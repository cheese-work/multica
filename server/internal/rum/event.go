// Package rum contains the bounded, privacy-preserving browser RUM contract.
// It deliberately has no database imports or handles.
package rum

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"strings"
)

const (
	MaxBatchBytes = 16_384
	MaxEvents     = 32
)

var ErrInvalidBatch = errors.New("invalid rum batch")

type Batch struct {
	Events []Event `json:"events"`
}

// Event contains only low-cardinality fields. User supplied text, URLs and
// identifiers have no representation in this type and are rejected on decode.
type Event struct {
	Event        string  `json:"event"`
	Route        string  `json:"route"`
	Region       string  `json:"region,omitempty"`
	ClientEnv    string  `json:"client_env"`
	DurationMS   float64 `json:"duration_ms,omitempty"`
	FirstMS      float64 `json:"first_ms,omitempty"`
	AllMS        float64 `json:"all_ms,omitempty"`
	FrameGapMS   float64 `json:"frame_gap_ms,omitempty"`
	ChipCount    int     `json:"chip_count,omitempty"`
	UniqueCount  int     `json:"unique_count,omitempty"`
	MissCount    int     `json:"miss_count,omitempty"`
	Incomplete   bool    `json:"incomplete,omitempty"`
	ClientCommit string  `json:"client_commit,omitempty"`
}

var events = set("page_ready", "region_ready", "chip_resolve", "scroll_jank", "safari_back_anomaly")
var routes = set("issue", "dm", "board", "project", "other")
var regions = set("issue_body", "issue_comments", "issue_sidebar", "issue_runs", "dm_list", "dm_messages", "board_columns", "board_cards")
var clients = set("web", "desktop", "mobile_safari", "other")

func set(values ...string) map[string]bool {
	out := make(map[string]bool, len(values))
	for _, value := range values {
		out[value] = true
	}
	return out
}

func DecodeBatch(r io.Reader) (Batch, error) {
	body, err := io.ReadAll(io.LimitReader(r, MaxBatchBytes+1))
	if err != nil || len(body) > MaxBatchBytes {
		return Batch{}, ErrInvalidBatch
	}
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	var batch Batch
	if dec.Decode(&batch) != nil || dec.Decode(new(any)) != io.EOF || len(batch.Events) == 0 || len(batch.Events) > MaxEvents {
		return Batch{}, ErrInvalidBatch
	}
	for _, event := range batch.Events {
		if !events[event.Event] || !routes[event.Route] || !clients[event.ClientEnv] {
			return Batch{}, ErrInvalidBatch
		}
		if event.Region != "" && !regions[event.Region] {
			return Batch{}, ErrInvalidBatch
		}
		if (event.Event == "region_ready") != (event.Region != "") {
			return Batch{}, ErrInvalidBatch
		}
		for _, n := range []float64{event.DurationMS, event.FirstMS, event.AllMS, event.FrameGapMS} {
			if math.IsNaN(n) || math.IsInf(n, 0) || n < 0 || n > 600_000 {
				return Batch{}, ErrInvalidBatch
			}
		}
		if event.ChipCount < 0 || event.ChipCount > 1000 || event.UniqueCount < 0 || event.UniqueCount > event.ChipCount || event.MissCount < 0 || event.MissCount > event.ChipCount {
			return Batch{}, ErrInvalidBatch
		}
		if event.ClientCommit != "" && !validCommit(event.ClientCommit) {
			return Batch{}, ErrInvalidBatch
		}
	}
	return batch, nil
}

func validCommit(value string) bool {
	// /api/config intentionally publishes the 7-character server revision.
	if len(value) != 7 && len(value) != 40 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}
