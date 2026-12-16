/**
 * `closed` admits work; `open` refuses it; `half_open` is being verified by a
 * recovery probe or one canary task; `draining` releases held work staggered
 * before it closes.
 */
export type ProviderBreakerState = "closed" | "open" | "half_open" | "draining";

/** How the last recovery check ran: the bounded health probe or a canary task. */
export type ProviderBreakerProbeMode = "probe" | "canary";

export interface ProviderBreaker {
  /**
   * The breaker key and what reset takes: the vendor, or `<vendor>@<route>` for
   * a route-scoped breaker (CHE-12422).
   */
  provider: string;
  /** The vendor part of `provider`. */
  base_provider: string;
  /** The route this breaker is scoped to; empty for the unscoped breaker. */
  route: string;
  /** An unknown server value parses to `open`: refusing is the safe reading. */
  state: ProviderBreakerState;
  open_reason: string;
  failure_count: number;
  opened_at: string | null;
  next_probe_at: string | null;
  last_success_at: string | null;
  last_probe_at: string | null;
  /** Empty when the breaker has not been probed yet. */
  probe_mode: ProviderBreakerProbeMode | "";
  trip_evidence: string[];
}
