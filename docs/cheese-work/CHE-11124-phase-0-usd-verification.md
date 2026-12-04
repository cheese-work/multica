First revision: records the completed read-only Phase 0 collection and its NO-GO findings.

# CHE-11124 Phase 0 USD verification

## Result

**Overall: NO-GO for CHE-11125, CHE-11126 and CHE-11127.** Phase 0 did not meet its PASS gates. No production data was changed.

The inspected repository revision is `8d56c9240c0b03af54db7dd49d3d96da9b67e757`. The read-only collector ran as `python3 phase0-calc.py` and exited 0. The issue's source report is CHE-11116's sanitized c003/tevo4 aggregate; do not add the two ledgers because relayed requests can appear in both.

## Experiment A — price parity

`ModelPrice.EstimateUSD` and cache-write split handling exist in `server/internal/metrics/pricing.go`. The current Go Carbon rate is `2/10/0.1/2`; it is 50% below the c003 aggregates. A candidate `4/20/0.2/4` rate matches both Carbon aggregates. The c003 aggregate does not expose Claude's 1-hour cache-write split or request context sizes.

The table compares current Go rates with c003's same model/day bucket. Values are USD per million tokens. Claude estimates are lower bounds because c003 has no 1-hour cache-write split. Gemini Neon is priced at the current <=200K tier; request context tier cannot be checked.

| Model | Day | Go estimate $/M | c003 observed $/M | Gap | Result |
|---|---|---:|---:|---:|---|
| Claude Opus 5.5 | Dec 3 | 0.5700 | 0.6420 | -11.2% | INCOMPLETE; lower bound |
| Claude Opus 5.5 | Dec 4 | 0.5806 | 0.6514 | -10.9% | INCOMPLETE; lower bound |
| Claude Sonnet 5.5 | Dec 3 | 0.3478 | 0.3539 | -1.7% | INCOMPLETE; lower bound |
| Claude Sonnet 5.5 | Dec 4 | 0.2968 | 0.3239 | -8.4% | INCOMPLETE; lower bound |
| Claude Haiku 5.5 | Dec 4 | 0.0252 | 0.0269 | -6.3% | INCOMPLETE; lower bound |
| Claude Fable 5.2 | Dec 3 | 2.1333 | 2.1333 | 0.0% | INCOMPLETE; lower bound |
| Claude Fable 5.2 | Dec 4 | 1.5450 | 1.5450 | 0.0% | INCOMPLETE; lower bound |
| GPT-6 Luna | Dec 3 | 0.0253 | 0.0253 | 0.0% | PASS |
| GPT-6 Luna | Dec 4 | 0.0214 | 0.0215 | -0.1% | PASS |
| GPT-6.1 Sol | Dec 3 | 0.2009 | 0.2028 | -0.9% | PASS |
| GPT-6.1 Sol | Dec 4 | 0.2249 | 0.2249 | 0.0% | PASS |
| GPT-6.1 Terra | Dec 3 | 0.0774 | 0.0796 | -2.9% | PASS |
| GPT-6.1 Terra | Dec 4 | 0.0850 | 0.0850 | 0.0% | PASS |
| Gemini 4 Carbon | Dec 3 | 0.5591 | 1.1181 | -50.0% | FAIL; candidate rate matches |
| Gemini 4 Carbon | Dec 4 | 0.4433 | 0.8867 | -50.0% | FAIL; candidate rate matches |
| Gemini 4 Neon | Dec 3 | 0.6121 | 0.2581 | +137.1% | FAIL; context tier unknown |
| Gemini 4 Neon | Dec 4 | 0.5974 | 0.5974 | 0.0% | INCOMPLETE; context tier unknown |
| Gemini 4 Hydrogen | Dec 4 | 0.3671 | 0.3671 | 0.0% | PASS; outside named gate |

GPT Luna, GPT 6.1 Sol and GPT 6.1 Terra are within 5% on both days. The Claude rows cannot establish parity without the missing cache-write split; the Opus lower-bound gaps exceed 10%. The Carbon candidate rate matches the reported buckets, but is not in the current Go table. Neon has a +137.1% point gap on Dec 3 and a 0% gap on Dec 4; aggregate context data cannot verify the >200K tier.

X99 runtime usage had 19 rows and `cost_usd_ticks=0`. X99 rate estimates were $1,001.52 on Dec 3 and $580.05 on Dec 4; c003 reported $1,435.89 and $989.47. These totals have different model/source coverage and are unpaired diagnostics, not parity results. Do not add tevo4 totals.

## Experiment B — attempt join and trigger ranking

The 24-hour UTC task window was `2026-12-03T14:49:12Z` to `2026-12-04T14:49:12Z`. The collector read 1,768 task rows across 21 X99 agents, with zero duplicate task IDs, 11 retry-linked rows, 1,677 completed, 40 failed and 39 cancelled. All 1,768 rows had trigger evidence kind; none exposed `trigger_kind` or a billing-route field.

The 10-attempt sample contained 8 completed, 1 failed and 1 cancelled attempt; 1 was retry-linked and only 5 had usage. **Receipt join: UNMATCHED.** The exports have no shared request ID or route field. No deterministic match to c003 or tevo4 receipts is possible. Zero duplicate task IDs in this fetch does not prove billing replay idempotence. Coverage of both billing routes and duplicate-receipt behavior is INCOMPLETE.

| Trigger bucket | Rows | Priced | Missing usage | Incomplete | Known USD lower bound | Share of known USD |
|---|---:|---:|---:|---:|---:|---:|
| issue_wakeup | 545 | 531 | 14 | 182 | 281.15 | 32.2% |
| idle_watchdog_failed | 13 | 0 | 13 | 13 | UNAVAILABLE | INCOMPLETE |
| normal_issue_work | 893 | 862 | 31 | 267 | 417.58 | 47.9% |
| chat | 172 | 166 | 6 | 20 | 171.14 | 19.6% |
| unknown | 145 | 3 | 142 | 144 | 2.21 | 0.3% |

The $872.08 denominator is known priced USD only. Missing usage and cache-write splits are not zero. The 32.2% issue-wakeup share is not a complete daily share; all 13 failed idle-watchdog rows lack usage. The hypothesis that issue wakeups plus idle-watchdog failures account for at least 25% of total daily USD is therefore INCOMPLETE, not confirmed.

## Recommendation

**NO-GO for all three Phase 1 issues.** CHE-11125 needs a cost factor investigation and verified Claude/Neon pricing before USD persistence uses these rates. CHE-11126's wakeup priority is not established by a complete USD ranking. CHE-11127's idle-watchdog cost is unmeasured because its failed rows lack usage. Preserve missing proof as INCOMPLETE/UNMATCHED, never `$0`.

No production DB writes, service changes, code implementation or tests were run. The report contains aggregate counts and no personal contact details or secrets.
