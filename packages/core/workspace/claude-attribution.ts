/** Workspace setting key: blank Claude Code's commit and PR attribution for agent runs. */
export const CLAUDE_STRIP_ATTRIBUTION_KEY = "claude_strip_attribution";

/**
 * Reads workspace.settings.claude_strip_attribution. Off unless explicitly
 * true, so Claude Code keeps its own default on a fresh workspace.
 */
export function readClaudeStripAttribution(settings: Record<string, unknown> | undefined): boolean {
  return settings?.[CLAUDE_STRIP_ATTRIBUTION_KEY] === true;
}
