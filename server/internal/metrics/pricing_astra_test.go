package metrics

import "testing"

func TestAstra63Pricing(t *testing.T) {
	for _, model := range []string{"gpt-6.3-astra", "openai/gpt-6.3-astra", "openai:gpt-6.3-astra", "GPT-6.3-ASTRA", "gpt-6.3-astra[1m]"} {
		p, ok := PriceForRuntimeModel("codex", model)
		if !ok {
			t.Errorf("%s unpriced", model)
			continue
		}
		if p.InputPerM != 8 || p.OutputPerM != 40 || p.CacheReadPerM != .4 || p.CacheWritePerM != 10 || p.CacheWrite1hPerM != 0 {
			t.Errorf("unexpected rates: %+v", p)
		}
		if got := p.EstimateUSD(1_000_000, 2_000_000, 3_000_000, 4_000_000, nil); got != 129.2 {
			t.Errorf("cost=%v", got)
		}
	}
	for _, model := range []string{"gpt-6.3-astra-pro", "gpt-6.3-astra-fast", "gpt-6.3-astra/unknown", "gpt-6.2-astra"} {
		if _, ok := PriceForRuntimeModel("codex", model); ok {
			t.Errorf("unknown %s priced", model)
		}
	}
}

func TestAstra63CostBasis(t *testing.T) {
	in := UsageCostInput{Provider: "codex", Model: "gpt-6.3-astra", InputTokens: 1000000, OutputTokens: 2000000, CacheReadTokens: 3000000, CacheWriteTokens: 4000000}
	got := EvaluateUsageCost(in)
	if got.CostBasis != CostBasisEstimated || got.TotalUSDTicks == nil || *got.TotalUSDTicks != USDToTicks(129.2) {
		t.Fatalf("estimate: %+v", got)
	}
	reported := USDToTicks(7)
	in.CostUSDTicks = &reported
	got = EvaluateUsageCost(in)
	if got.TotalUSDTicks == nil || *got.TotalUSDTicks != reported || got.CostBasis != CostBasisReconciled {
		t.Fatalf("reported: %+v", got)
	}
}
