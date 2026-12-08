package ciwatch

import (
	"context"
	"encoding/json"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Extra holds the optional features only the caller can read (Multica PR data, run stats).
type Extra struct {
	RunnerLabel           string
	DurationVsMedian      *float64
	RateLimitRemaining    *int
	MinutesSinceHeadMerge *int
	ChangedPaths          []string // paths only
}

// History is what the caller knows from earlier events. Classify reads FlakeCount7d only.
type History struct {
	FlakeCount7d     int // flake counter for this signature, last 7 days
	SameSignature24h int
	SameSignature7d  int
	Last10           []string // last 10 conclusions of this workflow
	PrevAttemptGreen bool
	OwnerIssueOpen   bool // an open issue already owns this signature
	Extra
}

// Prediction is the optional CI predictor's answer. An empty key abstains.
type Prediction struct {
	Key        string
	Confidence float64
	Precedents int
}

// Jev is the optional shadow predictor (key space: P1..P4). Nothing acts on its answer.
type Jev func(ctx context.Context, features map[string]any) (Prediction, error)

// ObservationWriter is the one sqlc query Observer needs. It inserts at most
// one ci_event row per (workspace, subject) and reports how many it wrote.
type ObservationWriter interface {
	CreateSystem1CIObservation(ctx context.Context, arg db.CreateSystem1CIObservationParams) (int64, error)
}

// CIEventWriter is the decoupled ciwatch store. It is optional in direct
// Observer tests; the transactional pipeline supplies it in production.
type CIEventWriter interface {
	CreateCIEvent(ctx context.Context, arg db.CreateCIEventParams) (int64, error)
}

// LabelSetter applies an outcome label to the observation of run.
type LabelSetter interface {
	Set(ctx context.Context, run Run, label string) error
}

// FlakeCounter returns the 7-day flake counter for a signature of run's repo.
type FlakeCounter func(ctx context.Context, run Run, signature string) (int, error)

// HistoryLoader returns what earlier events say about a signature of run's repo.
type HistoryLoader func(ctx context.Context, run Run, signature string) (History, error)

// Observer writes system1_observation rows (kind=ci_event, decision_source=rule).
// The write is idempotent (unique index on the run's subject id), so call it on
// every delivery: a retry after a failed write records the row, a redelivery adds none.
type Observer struct {
	W          ObservationWriter
	Labels     LabelSetter   // nil = a P0 result's Label is not applied
	Flake      FlakeCounter  // nil = History.FlakeCount7d is used as given
	Hist       HistoryLoader // nil = the counts in History are used as given
	Jev        Jev           // nil = off
	JevEnabled bool          // the jev_enabled switch
	Log        *slog.Logger
}

var observationNS = uuid.MustParse("6f0a8a3e-5d0c-4c1e-9a55-3c1e0b6a4f10")

// subjectID is stable per (workspace, repo, run, attempt).
func subjectID(r Run) pgtype.UUID {
	return pgtype.UUID{Bytes: uuid.NewSHA1(observationNS, []byte(fmtKey(r))), Valid: true}
}

func fmtKey(r Run) string {
	b, _ := json.Marshal([]any{r.WorkspaceID, r.RepoOwner, r.RepoName, r.RunID, r.RunAttempt})
	return string(b)
}

// Observe builds and writes the row for res on its own (no surrounding
// transaction); Pipeline uses Build and writes the row with the event.
func (o Observer) Observe(ctx context.Context, run Run, res Result, h History) error {
	p, err := o.Build(ctx, run, res, h)
	if err != nil || p == nil {
		return err
	}
	if _, err = o.W.CreateSystem1CIObservation(ctx, *p); err != nil {
		return err
	}
	return o.applyLabel(ctx, run, res)
}

// applyLabel sets the outcome label a P0 result carries (self_healed). Set is
// idempotent, so a redelivery is safe.
func (o Observer) applyLabel(ctx context.Context, run Run, res Result) error {
	if res.Kind == KindP0 && res.Label != "" && o.Labels != nil {
		return o.Labels.Set(ctx, run, res.Label)
	}
	return nil
}

// Build returns the row for res, or nil for dropped and label-only results.
// Features are metadata, job names and the signature hash; no log text ever
// enters the row. The optional Jev call happens here, before any transaction.
func (o Observer) Build(ctx context.Context, run Run, res Result, h History) (*db.CreateSystem1CIObservationParams, error) {
	feats := map[string]any{
		"workflow_path": run.WorkflowPath, "event": run.Event, "branch": run.HeadBranch, "conclusion": run.Conclusion,
		// join keys for the outcome labeler
		"repo": run.RepoOwner + "/" + run.RepoName, "run_id": run.RunID, "run_attempt": run.RunAttempt, "head_sha": run.HeadSHA,
	}
	var class, choice string
	switch res.Kind {
	case KindP0:
		class, choice = res.Reason, "P0"
	case KindEvidence:
		ev := res.Event
		if o.Hist != nil {
			loaded, err := o.Hist(ctx, run, ev.SignatureHash)
			if err != nil {
				return nil, err
			}
			// Keep the caller's Extra features; the loader owns the counts.
			loaded.Extra = h.Extra
			h = loaded
		}
		if o.Flake != nil {
			n, err := o.Flake(ctx, run, ev.SignatureHash)
			if err != nil {
				return nil, err
			}
			h.FlakeCount7d = n
		}
		d := Classify(ev, h)
		class, choice = string(d.Class), d.Protocol
		names := []string{}
		for _, j := range ev.Jobs {
			names = append(names, j.Name)
		}
		feats["failed_jobs"], feats["failed_job_count"] = names, ev.FailedJobCount
		feats["signature_hash"] = ev.SignatureHash
		feats["evidence"], feats["partial_reason"] = ev.Evidence, ev.PartialReason
		feats["rule"], feats["confidence"], feats["shadow_only"], feats["route"] = d.Rule, d.Confidence, d.ShadowOnly, d.Route
		feats["same_signature_24h"], feats["same_signature_7d"], feats["flake_counter"] = h.SameSignature24h, h.SameSignature7d, h.FlakeCount7d
		feats["last_10_conclusions"], feats["prev_attempt_green"], feats["owner_issue_open"] = h.Last10, h.PrevAttemptGreen, h.OwnerIssueOpen
		feats["runner_label"], feats["duration_vs_median"], feats["rate_limit_remaining"] = h.RunnerLabel, h.DurationVsMedian, h.RateLimitRemaining
		feats["minutes_since_head_merge"], feats["changed_paths"] = h.MinutesSinceHeadMerge, h.ChangedPaths
	default:
		return nil, nil
	}
	inputs, err := json.Marshal(feats)
	if err != nil {
		return nil, err
	}
	var ws pgtype.UUID
	if err := ws.Scan(run.WorkspaceID); err != nil {
		return nil, err
	}
	p := db.CreateSystem1CIObservationParams{
		WorkspaceID: ws, SubjectID: subjectID(run), Class: class, Inputs: inputs, ChoiceKey: choice,
	}
	if o.JevEnabled && o.Jev != nil && res.Kind == KindEvidence {
		if pred, err := o.Jev(ctx, feats); err != nil {
			if o.Log != nil {
				o.Log.Warn("ci jev shadow call failed", "run_id", run.RunID, "error", err)
			}
		} else if pred.Key != "" {
			p.PredictedKey = pgtype.Text{String: pred.Key, Valid: true}
			p.PredictedConfidence = pgtype.Float4{Float32: float32(pred.Confidence), Valid: true}
			p.PredictedPrecedents = pgtype.Int4{Int32: int32(pred.Precedents), Valid: true}
		}
	}
	return &p, nil
}
