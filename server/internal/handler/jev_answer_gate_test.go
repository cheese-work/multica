package handler

import (
	"errors"
	"math"
	"testing"
)

func jevAnswerReady() jevAnswerFacts {
	return jevAnswerFacts{
		CallerAgentID:     "jev-agent",
		RegisteredAgentID: "jev-agent",
		Mode:              agentDecisionJevLive,
		DecisionsEnabled:  true,
		Origin:            "asked",
		Kind:              "decision",
		EscalationClass:   "reversible",
		Status:            "open",
		Options:           []string{"Option A", "Option B"},
		Option:            "Option A",
		Confidence:        0.8,
	}
}

func TestJevAnswerGateAllowsReversibleLiveAnswer(test *testing.T) {
	if err := jevAnswerRefusal(jevAnswerReady()); err != nil {
		test.Fatalf("ready answer refused: %v", err)
	}
}

func TestJevAnswerGateRefusesEveryGate(test *testing.T) {
	for name, mutate := range map[string]func(*jevAnswerFacts){
		"wrong agent":             func(f *jevAnswerFacts) { f.CallerAgentID = "other-agent" },
		"no registered jev":       func(f *jevAnswerFacts) { f.RegisteredAgentID = "" },
		"shadow mode":             func(f *jevAnswerFacts) { f.Mode = agentDecisionJevShadow },
		"decisions stopped":       func(f *jevAnswerFacts) { f.DecisionsStopped = true },
		"decisions disabled":      func(f *jevAnswerFacts) { f.DecisionsEnabled = false },
		"already answered by jev": func(f *jevAnswerFacts) { f.AlreadyAnsweredByJev = true },
		"request not open":        func(f *jevAnswerFacts) { f.Status = "answered" },
		"request expired":         func(f *jevAnswerFacts) { f.Expired = true },
		"issue closed":            func(f *jevAnswerFacts) { f.IssueClosed = true },
		"not asked":               func(f *jevAnswerFacts) { f.Origin = "unprompted" },
		"not a decision":          func(f *jevAnswerFacts) { f.Kind = "action" },
		"spend class":             func(f *jevAnswerFacts) { f.EscalationClass = "spend" },
		"deploy class":            func(f *jevAnswerFacts) { f.EscalationClass = "deploy" },
		"publish class":           func(f *jevAnswerFacts) { f.EscalationClass = "publish" },
		"irreversible class":      func(f *jevAnswerFacts) { f.EscalationClass = "irreversible" },
		"product direction":       func(f *jevAnswerFacts) { f.EscalationClass = "product_direction" },
		"missing class":           func(f *jevAnswerFacts) { f.EscalationClass = "" },
		"option not on card":      func(f *jevAnswerFacts) { f.Option = "Option Z" },
		"confidence zero":         func(f *jevAnswerFacts) { f.Confidence = 0 },
		"confidence above one":    func(f *jevAnswerFacts) { f.Confidence = 1.01 },
		"confidence negative":     func(f *jevAnswerFacts) { f.Confidence = -0.1 },
		"confidence nan":          func(f *jevAnswerFacts) { f.Confidence = math.NaN() },
	} {
		test.Run(name, func(test *testing.T) {
			facts := jevAnswerReady()
			mutate(&facts)
			err := jevAnswerRefusal(facts)
			if err == nil {
				test.Fatal("refused case was recorded")
			}
			if !errors.Is(err, errJevAnswerPermanent) {
				test.Fatalf("refusal %v is not permanent (exit 3)", err)
			}
			var coded decisionCodedRefusal
			if !errors.As(err, &coded) || coded.code != jevAnswerRefusedCode {
				test.Fatalf("refusal %v lacks coded refusal %s", err, jevAnswerRefusedCode)
			}
		})
	}
}
