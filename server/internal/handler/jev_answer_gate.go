package handler

import (
	"errors"
	"slices"
)

// CHE-12222: the Jev answer path lets the registered Jev agent settle a card,
// but only a reversible, open, asked decision in live mode. Every refusal here
// is permanent: the CLI maps it to exit 3 and the dotfiles script stops retrying.
var errJevAnswerPermanent = errors.New("jev_answer_refused")

// jevAnswerFacts is everything the gate reads, gathered before any write.
type jevAnswerFacts struct {
	CallerAgentID     string
	RegisteredAgentID string
	Mode              string
	DecisionsEnabled  bool
	Origin            string
	Kind              string
	EscalationClass   string
	Status            string
	Options           []string
	Option            string
	Confidence        float64
}

// jevAnswerRefusal returns nil only when every gate holds. Otherwise it returns
// errJevAnswerPermanent wrapped with the first gate that failed.
func jevAnswerRefusal(facts jevAnswerFacts) error {
	switch {
	case facts.RegisteredAgentID == "" || facts.CallerAgentID != facts.RegisteredAgentID:
		return permanentJevRefusal("caller is not the registered decider agent")
	case facts.Mode != agentDecisionJevLive:
		return permanentJevRefusal("decider is not in live mode")
	case !facts.DecisionsEnabled:
		return permanentJevRefusal("agent decisions are disabled")
	case facts.Status != "open":
		return permanentJevRefusal("request is not open")
	case facts.Origin != "asked" || facts.Kind != "decision":
		return permanentJevRefusal("request is not an asked decision")
	case facts.EscalationClass != "reversible":
		return permanentJevRefusal("escalation class is not reversible")
	case !slices.Contains(facts.Options, facts.Option):
		return permanentJevRefusal("option is not on the card")
	case !(facts.Confidence > 0 && facts.Confidence <= 1):
		return permanentJevRefusal("confidence must be in (0, 1]")
	}
	return nil
}

func permanentJevRefusal(reason string) error {
	return errors.Join(errJevAnswerPermanent, errors.New(reason))
}
