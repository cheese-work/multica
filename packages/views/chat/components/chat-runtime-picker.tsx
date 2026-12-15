"use client";

import { useQuery } from "@tanstack/react-query";
import { Check, Server } from "@multica/ui/icons";
import { Badge } from "@multica/ui/components/ui/badge";
import {
  DropdownMenu,
  DropdownMenuTrigger,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
} from "@multica/ui/components/ui/dropdown-menu";
import { useSetChatSessionRuntime } from "@multica/core/chat/mutations";
import { runtimeListOptions } from "@multica/core/runtimes/queries";
import { useWorkspaceId } from "@multica/core/hooks";
import type { ChatSession } from "@multica/core/types";
import { useT } from "../../i18n";

/**
 * Header pill for the chat's runtime (CHE-12133): shows where sends go, flags
 * an override, and lists the other runtimes of the same provider. Nothing is
 * hardcoded — the choices are the workspace's live runtimes. It renders only
 * when the server reports `effective_runtime`, so older servers show nothing.
 */
export function ChatRuntimePicker({ session }: { session: ChatSession }) {
  if (!session.effective_runtime) return null;
  return <RuntimePill session={session} />;
}

function RuntimePill({ session }: { session: ChatSession }) {
  const { t } = useT("chat");
  const wsId = useWorkspaceId();
  const effective = session.effective_runtime!;
  const overridden = effective.overridden;
  const setRuntime = useSetChatSessionRuntime();
  const { data: runtimes = [] } = useQuery(runtimeListOptions(wsId));
  const choices = runtimes.filter((r) => r.provider === effective.provider);
  const label = effective.host ? `${effective.host} · ${effective.name}` : effective.name;

  return (
    <>
    <DropdownMenu>
      <DropdownMenuTrigger
        aria-label={t(($) => $.header.runtime.label)}
        title={label}
        className="relative inline-flex max-w-48 items-center gap-1.5 rounded-md border px-2 py-1 text-caption text-muted-foreground hover:bg-accent"
      >
        <Server className="h-3.5 w-3.5 shrink-0" />
        {/* Narrow containers keep the 1-tap switcher as an icon; the label is its tooltip. */}
        <span className="hidden truncate @4xl:inline">{label}</span>
        {overridden ? (
          <>
            <span
              aria-hidden="true"
              data-testid="runtime-override-dot"
              className="absolute -right-0.5 -top-0.5 size-1.5 rounded-full bg-brand @4xl:hidden"
            />
            <Badge variant="secondary" className="hidden px-1 py-0 text-[10px] @4xl:inline-flex">
              {t(($) => $.header.runtime.override)}
            </Badge>
          </>
        ) : null}
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end">
        {choices.map((r) => (
          <DropdownMenuItem
            key={r.id}
            disabled={r.status !== "online" && r.id !== effective.id}
            onClick={() => setRuntime.mutate({ sessionId: session.id, runtimeId: r.id })}
          >
            <span className="truncate">{r.custom_name || r.name}</span>
            {r.status !== "online" ? (
              <span className="ml-2 text-caption text-muted-foreground">{t(($) => $.header.runtime.offline)}</span>
            ) : null}
            {r.id === effective.id ? <Check className="ml-2 h-3.5 w-3.5" /> : null}
          </DropdownMenuItem>
        ))}
        {overridden ? (
          <>
            <DropdownMenuSeparator />
            <DropdownMenuItem onClick={() => setRuntime.mutate({ sessionId: session.id, runtimeId: null })}>
              {t(($) => $.header.runtime.reset)}
            </DropdownMenuItem>
          </>
        ) : null}
      </DropdownMenuContent>
    </DropdownMenu>
    {setRuntime.error ? (
      <span role="alert" className="max-w-64 truncate text-caption text-destructive" title={setRuntime.error.message}>
        {setRuntime.error.message}
      </span>
    ) : null}
    </>
  );
}
