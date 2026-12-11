package metrics

import (
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

type tsRateRow struct {
	key          string
	input        float64
	output       float64
	cacheRead    float64
	cacheWrite   float64
	cacheWrite1h float64
	over200k     *tsTierRow
}

type tsTierRow struct {
	input      float64
	output     float64
	cacheRead  float64
	cacheWrite float64
}

var (
	tsBlockStartRe = regexp.MustCompile(`(?s)const MODEL_PRICING:.*?>\s*=\s*\{`)
	tsEntryRe      = regexp.MustCompile(`(?m)^\s*"([^"]+)"\s*:\s*\{(.+)\},?\s*$`)
	tsOver200kRe   = regexp.MustCompile(`over200k\s*:\s*\{([^}]+)\}`)
	tsFieldRe      = regexp.MustCompile(`\b(input|output|cacheRead|cacheWrite|cacheWrite1h)\s*:\s*([0-9]+(?:\.[0-9]+)?)`)
)

func parseTSModelPricing(t *testing.T) []tsRateRow {
	t.Helper()
	tsPath := filepath.Join("..", "..", "..", "packages", "core", "runtimes", "pricing.ts")
	raw, err := os.ReadFile(tsPath)
	if err != nil {
		t.Fatalf("read %s: %v", tsPath, err)
	}
	src := string(raw)
	loc := tsBlockStartRe.FindStringIndex(src)
	if loc == nil {
		t.Fatalf("MODEL_PRICING block not found in %s", tsPath)
	}
	body := src[loc[1]:]
	endIdx := strings.Index(body, "\n};")
	if endIdx < 0 {
		t.Fatalf("end of MODEL_PRICING block not found in %s", tsPath)
	}
	body = body[:endIdx]

	matches := tsEntryRe.FindAllStringSubmatch(body, -1)
	if len(matches) < 80 {
		t.Fatalf("parsed too few MODEL_PRICING entries (%d); check parser", len(matches))
	}

	rows := make([]tsRateRow, 0, len(matches))
	for _, m := range matches {
		key := m[1]
		fieldsSrc := m[2]
		var over *tsTierRow
		if om := tsOver200kRe.FindStringSubmatch(fieldsSrc); om != nil {
			over = &tsTierRow{}
			for _, fm := range tsFieldRe.FindAllStringSubmatch(om[1], -1) {
				v, err := strconv.ParseFloat(fm[2], 64)
				if err != nil {
					t.Fatalf("%s over200k.%s: %v", key, fm[1], err)
				}
				switch fm[1] {
				case "input":
					over.input = v
				case "output":
					over.output = v
				case "cacheRead":
					over.cacheRead = v
				case "cacheWrite":
					over.cacheWrite = v
				}
			}
			fieldsSrc = tsOver200kRe.ReplaceAllString(fieldsSrc, "")
		}
		row := tsRateRow{key: key, over200k: over}
		for _, fm := range tsFieldRe.FindAllStringSubmatch(fieldsSrc, -1) {
			v, err := strconv.ParseFloat(fm[2], 64)
			if err != nil {
				t.Fatalf("%s %s: %v", key, fm[1], err)
			}
			switch fm[1] {
			case "input":
				row.input = v
			case "output":
				row.output = v
			case "cacheRead":
				row.cacheRead = v
			case "cacheWrite":
				row.cacheWrite = v
			case "cacheWrite1h":
				row.cacheWrite1h = v
			}
		}
		rows = append(rows, row)
	}
	return rows
}

func tsEstimateCost(row tsRateRow, input, output, cacheRead, cacheWrite int64, cacheWrite1h *int64, tier ContextTier) float64 {
	inRate, outRate, readRate, writeRate := row.input, row.output, row.cacheRead, row.cacheWrite
	if tier == ContextTierOver200K && row.over200k != nil {
		inRate = row.over200k.input
		outRate = row.over200k.output
		readRate = row.over200k.cacheRead
		writeRate = row.over200k.cacheWrite
	}
	var writeCost float64
	if cacheWrite1h == nil || row.cacheWrite1h <= 0 || (tier == ContextTierOver200K && row.over200k != nil) {
		writeCost = float64(cacheWrite) * writeRate / 1_000_000
	} else {
		h := min(max(*cacheWrite1h, 0), max(cacheWrite, 0))
		writeCost = (float64(h)*row.cacheWrite1h + float64(cacheWrite-h)*writeRate) / 1_000_000
	}
	return (float64(input)*inRate+float64(output)*outRate+float64(cacheRead)*readRate)/1_000_000 + writeCost
}

func TestGoAndTSPricingTableParity(t *testing.T) {
	tsRows := parseTSModelPricing(t)
	byKey := make(map[string]tsRateRow, len(tsRows))
	for _, r := range tsRows {
		byKey[r.key] = r
		provider := ""
		model := r.key
		if strings.HasPrefix(r.key, "cursor/") {
			provider = "cursor"
			model = strings.TrimPrefix(r.key, "cursor/")
		} else if strings.HasPrefix(r.key, "antigravity/") {
			provider = "antigravity"
			model = strings.TrimPrefix(r.key, "antigravity/")
		} else if strings.HasPrefix(r.key, "kimi/") {
			provider = "kimi"
			model = strings.TrimPrefix(r.key, "kimi/")
		}

		got, ok := PriceForRuntimeModel(provider, model)
		if !ok {
			t.Errorf("TS MODEL_PRICING[%q] did not resolve in Go PriceForRuntimeModel(%q, %q)", r.key, provider, model)
			continue
		}
		if math.Abs(got.InputPerM-r.input) > 1e-9 ||
			math.Abs(got.OutputPerM-r.output) > 1e-9 ||
			math.Abs(got.CacheReadPerM-r.cacheRead) > 1e-9 ||
			math.Abs(got.CacheWritePerM-r.cacheWrite) > 1e-9 ||
			math.Abs(got.CacheWrite1hPerM-r.cacheWrite1h) > 1e-9 {
			t.Errorf("rate mismatch for %q: Go=%+v, TS=%+v", r.key, got, r)
		}

		gotOver, hasOver := PriceForRuntimeModelWithTier(provider, model, ContextTierOver200K)
		if !hasOver {
			t.Errorf("PriceForRuntimeModelWithTier(%q, %q, over_200k) did not resolve", provider, model)
			continue
		}
		if r.over200k != nil {
			if math.Abs(gotOver.InputPerM-r.over200k.input) > 1e-9 ||
				math.Abs(gotOver.OutputPerM-r.over200k.output) > 1e-9 ||
				math.Abs(gotOver.CacheReadPerM-r.over200k.cacheRead) > 1e-9 ||
				math.Abs(gotOver.CacheWritePerM-r.over200k.cacheWrite) > 1e-9 {
				t.Errorf(">200K rate mismatch for %q: Go=%+v, TS=%+v", r.key, gotOver, *r.over200k)
			}
		} else if gotOver != got {
			t.Errorf("unexpected >200K tier in Go for %q: %+v (TS has none)", r.key, gotOver)
		}
	}

	// Explicit end-to-end estimate parity across the primary Phase 1A fleet:
	// Opus (with 1h cache writes), Terra, Sol, Luna, Neon, Carbon (<=200K & >200K).
	fleetCases := []struct {
		name     string
		provider string
		model    string
		tsKey    string
		in, out  int64
		read, wr int64
		wr1h     *int64
		tier     ContextTier
		wantUSD  float64
	}{
		{
			name:     "opus-5.5 mixed 5m and 1h cache writes",
			provider: "claude", model: "claude-opus-5-5", tsKey: "claude-opus-5-5",
			in: 100_000, out: 50_000, read: 2_000_000, wr: 500_000, wr1h: i64p(300_000),
			// 0.1*4 + 0.05*20 + 2.0*0.20 + (0.3*8 + 0.2*5) = 0.4 + 1.0 + 0.4 + 3.4 = 5.20
			wantUSD: 5.20,
		},
		{
			name:     "gpt-6.1-terra",
			provider: "codex", model: "gpt-6.1-terra", tsKey: "gpt-6.1-terra",
			in: 200_000, out: 40_000, read: 1_000_000, wr: 80_000,
			// 0.2*1 + 0.04*5 + 1.0*0.05 + 0.08*1.25 = 0.2 + 0.2 + 0.05 + 0.1 = 0.55
			wantUSD: 0.55,
		},
		{
			name:     "gpt-6.1-sol",
			provider: "codex", model: "gpt-6.1-sol", tsKey: "gpt-6.1-sol",
			in: 200_000, out: 40_000, read: 1_000_000, wr: 80_000,
			// 0.2*2 + 0.04*10 + 1.0*0.10 + 0.08*2.50 = 0.4 + 0.4 + 0.1 + 0.2 = 1.10
			wantUSD: 1.10,
		},
		{
			name:     "gpt-6-luna",
			provider: "codex", model: "gpt-6-luna", tsKey: "gpt-6-luna",
			in: 500_000, out: 100_000, read: 5_000_000, wr: 200_000,
			// 0.5*0.10 + 0.1*0.50 + 5.0*0.01 + 0.2*0.125 = 0.05 + 0.05 + 0.05 + 0.025 = 0.175
			wantUSD: 0.175,
		},
		{
			name:     "gemini-4-neon standard <=200K",
			provider: "antigravity", model: "gemini-4-neon-high", tsKey: "gemini-4-neon",
			in: 100_000, out: 20_000, read: 1_000_000, wr: 50_000, tier: ContextTierStandard,
			// 0.1*3 + 0.02*15 + 1.0*0.15 + 0.05*3 = 0.3 + 0.3 + 0.15 + 0.15 = 0.90
			wantUSD: 0.90,
		},
		{
			name:     "gemini-4-neon >200K tier",
			provider: "antigravity", model: "gemini-4-neon-high", tsKey: "gemini-4-neon",
			in: 100_000, out: 20_000, read: 1_000_000, wr: 50_000, tier: ContextTierOver200K,
			// 0.1*6 + 0.02*22.5 + 1.0*0.30 + 0.05*6 = 0.6 + 0.45 + 0.30 + 0.30 = 1.65
			wantUSD: 1.65,
		},
		{
			name:     "gemini-4-carbon updated post-2026-11-30 standard <=200K",
			provider: "antigravity", model: "gemini-4-carbon-high", tsKey: "gemini-4-carbon",
			in: 100_000, out: 20_000, read: 1_000_000, wr: 50_000, tier: ContextTierStandard,
			// 0.1*4 + 0.02*20 + 1.0*0.20 + 0.05*4 = 0.4 + 0.4 + 0.2 + 0.2 = 1.20
			wantUSD: 1.20,
		},
		{
			name:     "gemini-4-carbon >200K tier",
			provider: "antigravity", model: "gemini-4-carbon-high", tsKey: "gemini-4-carbon",
			in: 100_000, out: 20_000, read: 1_000_000, wr: 50_000, tier: ContextTierOver200K,
			// 0.1*8 + 0.02*30 + 1.0*0.40 + 0.05*8 = 0.8 + 0.6 + 0.4 + 0.4 = 2.20
			wantUSD: 2.20,
		},
	}

	for _, tc := range fleetCases {
		t.Run(tc.name, func(t *testing.T) {
			tsRow, ok := byKey[tc.tsKey]
			if !ok {
				t.Fatalf("missing TS row %q", tc.tsKey)
			}
			price, ok := PriceForRuntimeModelWithTier(tc.provider, tc.model, tc.tier)
			if !ok {
				t.Fatalf("PriceForRuntimeModelWithTier(%q, %q, %q) failed", tc.provider, tc.model, tc.tier)
			}
			goUSD := price.EstimateUSD(tc.in, tc.out, tc.read, tc.wr, tc.wr1h)
			tsUSD := tsEstimateCost(tsRow, tc.in, tc.out, tc.read, tc.wr, tc.wr1h, tc.tier)
			if math.Abs(goUSD-tc.wantUSD) > 1e-9 || math.Abs(goUSD-tsUSD) > 1e-9 {
				t.Fatalf("USD mismatch: Go=%.10f TS=%.10f want=%.10f", goUSD, tsUSD, tc.wantUSD)
			}
		})
	}
}

func TestEvaluateUsageCostProvenanceAndNoZeroConflation(t *testing.T) {
	// 1. Authoritative provider ticks preserved; est ticks stays nil; basis = reconciled.
	providerTicks := int64(3_310_000_000)
	reconciled := EvaluateUsageCost(UsageCostInput{
		Provider: "grok", Model: "grok-4.5",
		InputTokens: 100_000, OutputTokens: 10_000,
		CostUSDTicks: &providerTicks,
	})
	if reconciled.CostBasis != CostBasisReconciled || reconciled.CostUSDTicks == nil || *reconciled.CostUSDTicks != providerTicks || reconciled.CostUSDEstTicks != nil {
		t.Fatalf("reconciled = %+v; want reconciled with nil est ticks and preserved provider ticks", reconciled)
	}

	// 2. Verified Codex rate -> estimated, non-nil est ticks, nil provider ticks.
	terra := EvaluateUsageCost(UsageCostInput{
		Provider: "codex", Model: "gpt-6.1-terra",
		InputTokens: 1_000_000, OutputTokens: 200_000,
	})
	if terra.CostBasis != CostBasisEstimated || terra.CostUSDEstTicks == nil || *terra.CostUSDEstTicks != 2*CostUSDTicksPerUSD || terra.CostUSDTicks != nil {
		t.Fatalf("terra = %+v; want estimated $2.00", terra)
	}

	// 3. Claude with explicit 1h cache-write split -> estimated; missing split -> incomplete.
	opusSplit := EvaluateUsageCost(UsageCostInput{
		Provider: "claude", Model: "claude-opus-5-5",
		CacheWriteTokens: 1_000_000, CacheWrite1hTokens: i64p(500_000),
	})
	if opusSplit.CostBasis != CostBasisEstimated || opusSplit.CostUSDEstTicks == nil || *opusSplit.CostUSDEstTicks != int64(6.5*CostUSDTicksPerUSD) {
		t.Fatalf("opus with 1h split = %+v; want estimated $6.50", opusSplit)
	}
	opusMissingSplit := EvaluateUsageCost(UsageCostInput{
		Provider: "claude", Model: "claude-opus-5-5",
		CacheWriteTokens: 1_000_000, CacheWrite1hTokens: nil,
	})
	if opusMissingSplit.CostBasis != CostBasisIncomplete || opusMissingSplit.CostUSDEstTicks == nil || *opusMissingSplit.CostUSDEstTicks != 5*CostUSDTicksPerUSD {
		t.Fatalf("opus missing 1h split = %+v; want incomplete lower-bound $5.00", opusMissingSplit)
	}

	// 4. Gemini Carbon without request-level context tier MUST NOT infer >200K even when
	// cumulative input_tokens > 200,000; it records the <=200K lower bound as incomplete.
	carbonNoTier := EvaluateUsageCost(UsageCostInput{
		Provider: "antigravity", Model: "gemini-4-carbon-high",
		InputTokens: 500_000, OutputTokens: 50_000,
	})
	// 0.5*4 + 0.05*20 = $3.00 (standard <=200K lower bound, never inferred >200K $5.50!)
	if carbonNoTier.CostBasis != CostBasisIncomplete || carbonNoTier.CostUSDEstTicks == nil || *carbonNoTier.CostUSDEstTicks != 3*CostUSDTicksPerUSD {
		t.Fatalf("carbon without tier = %+v; want incomplete $3.00 lower bound (no tier inference)", carbonNoTier)
	}
	carbonExplicitOver := EvaluateUsageCost(UsageCostInput{
		Provider: "antigravity", Model: "gemini-4-carbon-high",
		InputTokens: 500_000, OutputTokens: 50_000,
		ContextTier: ContextTierOver200K,
	})
	// 0.5*8 + 0.05*30 = $5.50
	if carbonExplicitOver.CostBasis != CostBasisEstimated || carbonExplicitOver.CostUSDEstTicks == nil || *carbonExplicitOver.CostUSDEstTicks != int64(5.5*CostUSDTicksPerUSD) {
		t.Fatalf("carbon explicit >200K = %+v; want estimated $5.50", carbonExplicitOver)
	}

	// 5. Gemini Neon has unverified Phase 0 billing factor -> incomplete even when tier is supplied.
	neon := EvaluateUsageCost(UsageCostInput{
		Provider: "antigravity", Model: "gemini-4-neon-high",
		InputTokens: 1_000_000,
		ContextTier: ContextTierStandard,
	})
	if neon.CostBasis != CostBasisIncomplete || neon.CostUSDEstTicks == nil || *neon.CostUSDEstTicks != 3*CostUSDTicksPerUSD {
		t.Fatalf("neon = %+v; want incomplete $3.00", neon)
	}

	// 6. Mid-run snapshot -> incomplete until final usage arrives.
	snap := EvaluateUsageCost(UsageCostInput{
		Provider: "codex", Model: "gpt-6.1-terra",
		InputTokens: 1_000_000, Snapshot: true,
	})
	if snap.CostBasis != CostBasisIncomplete {
		t.Fatalf("snapshot = %+v; want incomplete", snap)
	}

	// 7. Unmapped model -> nil est ticks, nil total ticks, incomplete (NEVER $0!).
	unmapped := EvaluateUsageCost(UsageCostInput{
		Provider: "custom", Model: "unknown-model-xyz",
		InputTokens: 250_000, OutputTokens: 50_000,
	})
	if unmapped.Priced || unmapped.CostBasis != CostBasisIncomplete || unmapped.CostUSDTicks != nil || unmapped.CostUSDEstTicks != nil || unmapped.TotalUSDTicks != nil {
		t.Fatalf("unmapped = %+v; want nil ticks and incomplete basis (never $0)", unmapped)
	}
}

func TestRecordLLMUsageHonorsOneHourCacheWriteSplit(t *testing.T) {
	m := NewBusinessMetrics()
	// 1M cache writes on claude-opus-5-5 with 500k 1h ($8/M) + 500k 5m ($5/M) = $6.50
	m.RecordLLMUsageWithCacheWrite1h("issue", "local", "claude", "claude-opus-5-5", 0, 0, 0, 1_000_000, i64p(500_000), 0)
	fam := GatherForTest(t, m)["multica_llm_cost_usd_total"]
	if fam == nil {
		t.Fatal("multica_llm_cost_usd_total missing")
	}
	var got float64
	for _, sample := range fam.GetMetric() {
		if sample.GetCounter() != nil {
			got += sample.GetCounter().GetValue()
		}
	}
	if math.Abs(got-6.50) > 1e-9 {
		t.Fatalf("multica_llm_cost_usd_total = %v, want 6.50 (1h cache-write split)", got)
	}
}
