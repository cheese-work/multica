package supervisor

import "time"

// Target names the worker build a handover moves the profile to. The supervisor
// verifies WorkerBinary against ExpectedHash before it starts anything.
type Target struct {
	WorkerBinary string `json:"worker_binary"`
	ExpectedHash string `json:"expected_hash,omitempty"`
	// WorkerEnv is appended to Config.WorkerEnv for this target only.
	WorkerEnv []string `json:"-"`
}

// HandoverOutcome is the settled result of one handover attempt.
type HandoverOutcome string

const (
	// HandoverCompleted: the candidate is active and the incumbent is a drainer.
	HandoverCompleted HandoverOutcome = "completed"
	// HandoverAbortedPrepare: the candidate never became usable. Only the unused
	// candidate was stopped; the incumbent kept claiming throughout.
	HandoverAbortedPrepare HandoverOutcome = "aborted_prepare"
	// HandoverRolledBack: quiescence or activation missed its deadline and the
	// incumbent was resumed under a fresh epoch.
	HandoverRolledBack HandoverOutcome = "rolled_back"
	// HandoverDegraded: neither worker could be proven safe to claim.
	HandoverDegraded HandoverOutcome = "degraded"
	// HandoverSuperseded: a newer target replaced this one before it started.
	HandoverSuperseded HandoverOutcome = "superseded"
)

// HandoverReceipt records one attempt so a failed or slow cutover cannot hide.
type HandoverReceipt struct {
	Attempt             uint64          `json:"attempt"`
	Target              Target          `json:"target"`
	Outcome             HandoverOutcome `json:"outcome"`
	Reason              string          `json:"reason,omitempty"`
	CandidateGeneration string          `json:"candidate_generation,omitempty"`
	// QuiescedAfter is the time from the Quiesce request to the Quiesced ACK.
	QuiescedAfter time.Duration `json:"quiesced_after,omitempty"`
	// ActiveAfter is the time from the Quiesce request to the Active ACK.
	ActiveAfter time.Duration `json:"active_after,omitempty"`
}
