/** The credential broker readiness a daemon reports in `metadata.daemon_sandbox.broker`. */
export function getBrokerState(
  metadata: Record<string, unknown> | undefined,
): { ready: boolean; state: string } | null {
  const sandbox = metadata?.daemon_sandbox;
  if (!sandbox || typeof sandbox !== "object") return null;
  const broker = (sandbox as { broker?: unknown }).broker;
  if (typeof broker !== "string" || !broker) return null;
  return { ready: broker === "ready", state: broker };
}
