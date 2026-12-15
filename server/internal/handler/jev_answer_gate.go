package handler

import (
	"errors"
	"net/http"
	"slices"
)

// jevAnswerRefusedCode is the stable error code returned on every permanent Jev
// answer refusal so the CLI maps it to exit 3 and stops retrying.
const jevAnswerRefusedCode = "jev_answer_refused"

var errJevAnswerPermanent = errors.New(jevAnswerRefusedCode)

// jevAnswerFacts is everything the gate reads before any write.
type jevAnswerFacts struct {
	CallerAgentID        string
	RegisteredAgentID    string
	Mode                 string
	DecisionsEnabled     bool
	DecisionsStopped     bool
	AlreadyAnsweredByJev bool
	Status               string
	Origin               string
	Kind                 string
	EscalationClass      string
	IssueClosed          bool
	Expired              bool
	Options              []string
	Option               string
	Confidence           float64
}

// jevAnswerRefusal returns nil only when every gate holds. Otherwise it returns
// errJevAnswerPermanent wrapped with a coded refusal and the first failing gate.
func jevAnswerRefusal(facts jevAnswerFacts) error {
	switch {
	case facts.RegisteredAgentID == "" || facts.CallerAgentID != facts.RegisteredAgentID:
		return permanentJevRefusal(http.StatusForbidden, "caller is not the registered decider agent")
	case facts.Mode != agentDecisionJevLive:
		return permanentJevRefusal(http.StatusForbidden, "decider is not in live mode")
	case facts.DecisionsStopped:
		return permanentJevRefusal(http.StatusForbidden, "agent decisions are stopped")
	case !facts.DecisionsEnabled:
		return permanentJevRefusal(http.StatusForbidden, "agent decisions are disabled")
	case facts.AlreadyAnsweredByJev:
		return permanentJevRefusal(http.StatusConflict, "decision request already has a delegate answer")
	case facts.Status != "open":
		return permanentJevRefusal(http.StatusConflict, "request is not open")
	case facts.Expired:
		return permanentJevRefusal(http.StatusConflict, "request has expired")
	case facts.IssueClosed:
		return permanentJevRefusal(http.StatusConflict, "the issue is closed")
	case facts.Origin != "asked" || facts.Kind != "decision":
		return permanentJevRefusal(http.StatusForbidden, "request is not an asked decision")
	case facts.EscalationClass != "reversible":
		return permanentJevRefusal(http.StatusForbidden, "escalation class is not reversible")
	case !slices.Contains(facts.Options, facts.Option):
		return permanentJevRefusal(http.StatusBadRequest, "option is not on the card")
	case !(facts.Confidence > 0 && facts.Confidence <= 1):
		return permanentJevRefusal(http.StatusBadRequest, "confidence must be in (0, 1]")
	}
	return nil
}

func permanentJevRefusal(status int, reason string) error {
	return errors.Join(errJevAnswerPermanent, decisionCodedRefusal{
		status:  status,
		code:    jevAnswerRefusedCode,
		message: jevAnswerRefusedCode + ": " + reason,
	})
}
