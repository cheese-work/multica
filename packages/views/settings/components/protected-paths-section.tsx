"use client";

import { useEffect, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { toast } from "sonner";
import { usePersistedDraft } from "@multica/core/drafts";
import { useWorkspaceId } from "@multica/core/hooks";
import { useCurrentMember } from "@multica/core/permissions";
import { protectedPathExceptionsOptions, protectedPathPoliciesOptions } from "@multica/core/guard/queries";
import { useResetProtectedPathPolicy, useRevokeProtectedPathException, useSetProtectedPathPolicy } from "@multica/core/guard/mutations";
import { ProtectedPathPolicyConflict, ProtectedPathWriteCancelled } from "@multica/core/guard/protected-path-save";
import { useProtectedPathDraftStore, type SettingsFieldsDraft } from "@multica/core/settings/draft-stores";
import type { ProtectedPathException, ProtectedPathPolicy } from "@multica/core/types";
import { Button } from "@multica/ui/components/ui/button";
import { Input } from "@multica/ui/components/ui/input";
import { useT } from "../../i18n";

/** The push broker enforces the policy with this name; any other name is stored and ignored. */
export const ENFORCED_POLICY = "default";
const MAX_PATTERNS = 64;
const LIST_COMMAND = "multica guard protected-paths list";
const PATTERN_EXAMPLE = "docs/**";
const EMPTY_DRAFT: SettingsFieldsDraft = {};

/** The same rule the server applies: a relative path without `..`. */
export function validPattern(p: string): boolean {
  return p !== "" && p.length <= 256 && !p.includes("\0") && !p.startsWith("/") && !p.split("/").includes("..");
}

/**
 * Protected Paths (Settings → Guards): the globs the push broker refuses to change.
 * Same rows as `multica guard protected-paths`. Owner and admin read it; the routes
 * answer 403 to everyone else, so the section is not shown to them. Every write is
 * signed with the owner's passkey, so an admin sees the policies read-only.
 */
export function ProtectedPathsSection() {
  const wsId = useWorkspaceId();
  const { role } = useCurrentMember(wsId);
  if (role !== "owner" && role !== "admin") return null;
  return <ProtectedPathsPanel wsId={wsId} canWrite={role === "owner"} />;
}

function ProtectedPathsPanel({ wsId, canWrite }: { wsId: string; canWrite: boolean }) {
  const { t } = useT("settings");
  const { data, isError, refetch } = useQuery(protectedPathPoliciesOptions(wsId));
  return (
    <section aria-labelledby="protected-paths-heading" className="space-y-3">
      <div className="space-y-1">
        <h3 id="protected-paths-heading" className="text-body font-medium">{t(($) => $.guard.protected_paths.title)}</h3>
        <p className="text-caption text-muted-foreground">{t(($) => $.guard.protected_paths.description)}</p>
      </div>
      {isError ? (
        <div role="alert" className="flex items-center justify-between gap-3 text-caption text-destructive">
          <span>{t(($) => $.guard.protected_paths.load_error)}</span>
          <Button type="button" size="sm" variant="outline" className="min-h-11 md:min-h-0" onClick={() => void refetch()}>
            {t(($) => $.guard.retry)}
          </Button>
        </div>
      ) : !data ? (
        <p role="status" className="text-caption text-muted-foreground">{t(($) => $.guard.protected_paths.loading)}</p>
      ) : (
        <>
          {!canWrite && <p className="text-caption text-muted-foreground">{t(($) => $.guard.protected_paths.owner_only)}</p>}
          {data.map((policy) => <PolicyCard key={policy.name} wsId={wsId} policy={policy} canWrite={canWrite} />)}
        </>
      )}
      <ExceptionsPanel wsId={wsId} />
      <p className="text-caption text-muted-foreground">
        {t(($) => $.guard.protected_paths.cli_footer)} <code className="rounded-sm bg-muted px-1.5 py-px font-mono text-caption">{LIST_COMMAND}</code>
      </p>
    </section>
  );
}

function PolicyCard({ wsId, policy, canWrite }: { wsId: string; policy: ProtectedPathPolicy; canWrite: boolean }) {
  const { t } = useT("settings");
  const set = useSetProtectedPathPolicy(wsId);
  const reset = useResetProtectedPathPolicy(wsId);
  const [draft, patchDraft] = usePersistedDraft(useProtectedPathDraftStore, `${wsId}:${policy.name}`, EMPTY_DRAFT);
  const [confirmReset, setConfirmReset] = useState(false);
  const pattern = draft.pattern ?? "";
  const trimmed = pattern.trim();
  const busy = set.isPending || reset.isPending;
  const duplicate = policy.patterns.includes(trimmed);
  const error = trimmed === "" ? null
    : !validPattern(trimmed) ? t(($) => $.guard.protected_paths.invalid)
    : duplicate ? t(($) => $.guard.protected_paths.duplicate)
    : policy.patterns.length >= MAX_PATTERNS ? t(($) => $.guard.protected_paths.limit_reached, { max: MAX_PATTERNS })
    : null;
  // A write that lost to a newer version leaves the page on the refetched policy; the unsent text stays in the draft.
  const [conflict, setConflict] = useState(false);
  const fail = (e: unknown) => {
    if (e instanceof ProtectedPathPolicyConflict) setConflict(true);
    else if (e instanceof ProtectedPathWriteCancelled) toast.error(t(($) => $.guard.protected_paths.passkey_cancelled));
    else toast.error(e instanceof Error ? e.message : t(($) => $.guard.protected_paths.save_error));
  };

  // An open edit lives in the draft store under `edit:<pattern>`, so opening another row, a refetch or a
  // remount never drops what was typed; it ends on Save (success) or Cancel.
  const editKey = (p: string) => `edit:${p}`;
  const editOf = (p: string): string | undefined => draft[editKey(p)];
  const closeEdit = (p: string) => patchDraft({ [editKey(p)]: undefined });
  const editErrorOf = (p: string): string | null => {
    const v = editOf(p)?.trim() ?? "";
    return v === "" || v === p ? null
      : !validPattern(v) ? t(($) => $.guard.protected_paths.invalid)
      : policy.patterns.includes(v) ? t(($) => $.guard.protected_paths.duplicate)
      : null;
  };
  const canSaveEdit = (p: string) => {
    const v = editOf(p)?.trim() ?? "";
    return v !== "" && v !== p && !editErrorOf(p);
  };

  const save = (patterns: string[], after?: () => void) => {
    setConflict(false);
    set.mutate({ name: policy.name, patterns, base_sha256: policy.sha256 }, { onSuccess: after, onError: fail });
  };

  return (
    <div className="space-y-2 rounded-lg border border-surface-border bg-card p-3">
      <div className="flex flex-wrap items-center gap-2">
        <span className="font-mono text-label font-medium">{policy.name}</span>
        <span className="inline-flex h-5 items-center rounded-sm bg-muted px-2 text-caption font-semibold text-muted-foreground">
          {policy.source === "workspace" ? t(($) => $.guard.protected_paths.source_workspace) : t(($) => $.guard.protected_paths.source_initial)}
        </span>
        {policy.name !== ENFORCED_POLICY && (
          <span className="text-caption text-muted-foreground">{t(($) => $.guard.protected_paths.not_enforced)}</span>
        )}
      </div>
      <ul aria-label={t(($) => $.guard.protected_paths.patterns_label, { name: policy.name })} className="space-y-1">
        {policy.patterns.map((p) => canWrite && editOf(p) !== undefined ? (
          <li key={p} className="space-y-1">
            <form
              className="flex flex-wrap items-start gap-2"
              onSubmit={(e) => {
                e.preventDefault();
                if (!canSaveEdit(p)) return;
                save(policy.patterns.map((x) => (x === p ? (editOf(p) ?? p).trim() : x)), () => closeEdit(p));
              }}
            >
              <div className="min-w-0 flex-1 space-y-1">
                <Input
                  autoFocus
                  value={editOf(p) ?? ""}
                  onChange={(e) => patchDraft({ [editKey(p)]: e.target.value })}
                  aria-label={t(($) => $.guard.protected_paths.edit_label, { pattern: p })}
                  aria-invalid={editErrorOf(p) ? true : undefined}
                  disabled={busy}
                />
                {editErrorOf(p) && <p role="alert" className="text-caption text-destructive">{editErrorOf(p)}</p>}
              </div>
              <Button type="submit" size="sm" className="min-h-11 md:min-h-0" disabled={busy || !canSaveEdit(p)}>
                {t(($) => $.guard.protected_paths.edit_save)}
              </Button>
              <Button type="button" size="sm" variant="outline" className="min-h-11 md:min-h-0" disabled={busy} onClick={() => closeEdit(p)}>
                {t(($) => $.guard.protected_paths.reset_cancel)}
              </Button>
            </form>
          </li>
        ) : (
          <li key={p} className="flex items-center justify-between gap-2">
            <code className="min-w-0 break-all font-mono text-caption">{p}</code>
            {canWrite && <span className="flex shrink-0 items-center gap-1">
              <Button
                type="button"
                size="sm"
                variant="ghost"
                className="min-h-11 md:min-h-0"
                disabled={busy}
                aria-label={t(($) => $.guard.protected_paths.edit_pattern, { pattern: p })}
                onClick={() => patchDraft({ [editKey(p)]: p })}
              >
                {t(($) => $.guard.protected_paths.edit)}
              </Button>
              <Button
                type="button"
                size="sm"
                variant="ghost"
                className="min-h-11 md:min-h-0"
                disabled={busy || policy.patterns.length <= 1}
                title={policy.patterns.length <= 1 ? t(($) => $.guard.protected_paths.last_pattern) : undefined}
                aria-label={t(($) => $.guard.protected_paths.remove_pattern, { pattern: p })}
                onClick={() => save(policy.patterns.filter((x) => x !== p))}
              >
                {t(($) => $.guard.protected_paths.remove)}
              </Button>
            </span>}
          </li>
        ))}
      </ul>
      {canWrite && <form
        className="flex flex-wrap items-start gap-2"
        onSubmit={(e) => {
          e.preventDefault();
          if (trimmed === "" || error) return;
          save([...policy.patterns, trimmed], () => patchDraft({ pattern: undefined }));
        }}
      >
        <div className="min-w-0 flex-1 space-y-1">
          <Input
            value={pattern}
            onChange={(e) => patchDraft({ pattern: e.target.value })}
            placeholder={PATTERN_EXAMPLE}
            aria-label={t(($) => $.guard.protected_paths.add_label, { name: policy.name })}
            aria-invalid={error ? true : undefined}
            disabled={busy}
          />
          {error && <p role="alert" className="text-caption text-destructive">{error}</p>}
        </div>
        <Button type="submit" size="sm" className="min-h-11 md:min-h-0" disabled={busy || trimmed === "" || !!error}>
          {t(($) => $.guard.protected_paths.add)}
        </Button>
      </form>}
      {busy && <p role="status" className="text-caption text-muted-foreground">{t(($) => $.guard.protected_paths.signing)}</p>}
      {conflict && (
        <div role="alert" className="flex flex-wrap items-center justify-between gap-2 text-caption text-destructive">
          <span>{t(($) => $.guard.protected_paths.conflict)}</span>
          <Button type="button" size="sm" variant="outline" className="min-h-11 md:min-h-0" onClick={() => setConflict(false)}>
            {t(($) => $.guard.protected_paths.conflict_dismiss)}
          </Button>
        </div>
      )}
      {canWrite && policy.source === "workspace" && (
        <div className="flex flex-wrap items-center gap-2">
          {confirmReset ? (
            <>
              <span className="text-caption text-muted-foreground">{t(($) => $.guard.protected_paths.reset_confirm)}</span>
              <Button
                type="button"
                size="sm"
                variant="destructive"
                className="min-h-11 md:min-h-0"
                disabled={busy}
                onClick={() => {
                  setConflict(false);
                  reset.mutate({ name: policy.name, base_sha256: policy.sha256 }, { onSuccess: () => setConfirmReset(false), onError: (e) => { setConfirmReset(false); fail(e); } });
                }}
              >
                {t(($) => $.guard.protected_paths.reset_yes)}
              </Button>
              <Button type="button" size="sm" variant="outline" className="min-h-11 md:min-h-0" onClick={() => setConfirmReset(false)}>
                {t(($) => $.guard.protected_paths.reset_cancel)}
              </Button>
            </>
          ) : (
            <Button type="button" size="sm" variant="outline" className="min-h-11 md:min-h-0" disabled={busy} onClick={() => setConfirmReset(true)}>
              {t(($) => $.guard.protected_paths.reset)}
            </Button>
          )}
        </div>
      )}
    </div>
  );
}

/** Active one-time exceptions: one exact commit on one branch may change the named paths until it expires. */
function ExceptionsPanel({ wsId }: { wsId: string }) {
  const { t } = useT("settings");
  const { data, isError, refetch } = useQuery(protectedPathExceptionsOptions(wsId));
  const now = useNow(data?.map((x) => x.expires_at) ?? []);
  const active = data?.filter((x) => x.active && !(Date.parse(x.expires_at) <= now));
  return (
    <div className="space-y-2" aria-labelledby="protected-paths-exceptions-heading" role="group">
      <div className="space-y-1">
        <h4 id="protected-paths-exceptions-heading" className="text-label font-medium">{t(($) => $.guard.protected_paths.exceptions_title)}</h4>
        <p className="text-caption text-muted-foreground">{t(($) => $.guard.protected_paths.exceptions_description)}</p>
      </div>
      {isError ? (
        <div role="alert" className="flex items-center justify-between gap-3 text-caption text-destructive">
          <span>{t(($) => $.guard.protected_paths.exceptions_load_error)}</span>
          <Button type="button" size="sm" variant="outline" className="min-h-11 md:min-h-0" onClick={() => void refetch()}>
            {t(($) => $.guard.retry)}
          </Button>
        </div>
      ) : !active ? (
        <p role="status" className="text-caption text-muted-foreground">{t(($) => $.guard.protected_paths.exceptions_loading)}</p>
      ) : active.length === 0 ? (
        <p className="text-caption text-muted-foreground">{t(($) => $.guard.protected_paths.exceptions_empty)}</p>
      ) : (
        <ul aria-label={t(($) => $.guard.protected_paths.exceptions_title)} className="space-y-2">
          {active.map((x) => <ExceptionRow key={x.id} wsId={wsId} exception={x} />)}
        </ul>
      )}
    </div>
  );
}

function ExceptionRow({ wsId, exception }: { wsId: string; exception: ProtectedPathException }) {
  const { t } = useT("settings");
  const revoke = useRevokeProtectedPathException(wsId);
  const sha = exception.head_sha.slice(0, 10);
  const expires = new Date(exception.expires_at);
  return (
    <li className="space-y-1 rounded-lg border border-surface-border bg-card p-3">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="min-w-0 space-y-0.5">
          <p className="break-all font-mono text-caption">
            {exception.branch} <span className="text-muted-foreground">@</span> {sha}
          </p>
          <p className="text-caption text-muted-foreground">
            {Number.isNaN(expires.getTime()) ? null : t(($) => $.guard.protected_paths.exception_expires, { time: expires.toLocaleString() })}
          </p>
        </div>
        <Button
          type="button"
          size="sm"
          variant="outline"
          className="min-h-11 md:min-h-0"
          disabled={revoke.isPending}
          aria-label={t(($) => $.guard.protected_paths.exception_revoke_label, { branch: exception.branch, sha })}
          onClick={() =>
            revoke.mutate(
              { issueId: exception.issue_id, grantId: exception.id },
              { onError: (e) => toast.error(e instanceof Error ? e.message : t(($) => $.guard.protected_paths.exception_revoke_error)) },
            )
          }
        >
          {t(($) => $.guard.protected_paths.exception_revoke)}
        </Button>
      </div>
      <ul aria-label={t(($) => $.guard.protected_paths.exception_paths_label)} className="space-y-0.5">
        {exception.paths.map((p) => <li key={p}><code className="break-all font-mono text-caption">{p}</code></li>)}
      </ul>
      {exception.reason && <p className="text-caption text-muted-foreground">{exception.reason}</p>}
    </li>
  );
}

const MAX_TIMER_MS = 2_147_483_647;

/** The current time, re-read when the next listed expiry passes, so an exception that lapses leaves the open panel. */
function useNow(expiries: string[]): number {
  const [now, setNow] = useState(() => Date.now());
  const [tick, setTick] = useState(0);
  const key = expiries.join("|");
  useEffect(() => {
    const t0 = Date.now();
    setNow(t0);
    const next = key.split("|").map((x) => Date.parse(x)).filter((ms) => Number.isFinite(ms) && ms > t0);
    if (next.length === 0) return;
    const timer = setTimeout(() => setTick((n) => n + 1), Math.min(Math.min(...next) - t0 + 50, MAX_TIMER_MS));
    return () => clearTimeout(timer);
  }, [key, tick]);
  return now;
}
