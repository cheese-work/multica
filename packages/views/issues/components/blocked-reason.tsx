"use client";

import { useState } from "react";
import { cn } from "@multica/ui/lib/utils";
import { Badge } from "@multica/ui/components/ui/badge";
import { Button } from "@multica/ui/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@multica/ui/components/ui/dialog";
import { Input } from "@multica/ui/components/ui/input";
import { Label } from "@multica/ui/components/ui/label";
import {
  BLOCKED_REASON_CODES,
  blockedReasonOf,
  blockedReasonRequest,
} from "@multica/core/issues";
import type { BlockedReasonCode, BlockedReasonSelection, IssueMetadata } from "@multica/core/types";
import { useT } from "../../i18n";

/** The label of a reason code, shared by the badge, the selector and the timeline. */
export function useBlockedReasonLabel() {
  const { t } = useT("issues");
  return (code: BlockedReasonCode) => t(($) => $.blocked_reason.codes[code]);
}

/**
 * Why the issue is blocked, from the code recorded with the move. Shown only
 * while the issue is blocked: the server clears the code on the way out, but a
 * cached row can lag. An uncoded block or a code this client does not know
 * shows nothing.
 */
export function BlockedReasonBadge({
  status,
  metadata,
  className,
}: {
  status: string;
  metadata: IssueMetadata | undefined;
  className?: string;
}) {
  const { t } = useT("issues");
  const reasonLabel = useBlockedReasonLabel();
  const code = status === "blocked" ? blockedReasonOf(metadata) : null;
  if (!code) return null;
  const label = reasonLabel(code);
  return (
    <Badge
      variant="secondary"
      className={className}
      aria-label={t(($) => $.blocked_reason.badge_aria, { reason: label })}
    >
      {t(($) => $.blocked_reason.badge, { reason: label })}
    </Badge>
  );
}

/**
 * Asks why a person is blocking an issue. The reason is optional: confirming
 * without one is the uncoded block. `dependency` also needs what the issue
 * waits for; the server refuses it unless the owner already has a wakeup on
 * that ref, and the refusal reaches the person through the status write.
 */
export function BlockedReasonDialog({
  open,
  onConfirm,
  onCancel,
}: {
  open: boolean;
  onConfirm: (fields: BlockedReasonSelection) => void;
  onCancel: () => void;
}) {
  const { t } = useT("issues");
  const reasonLabel = useBlockedReasonLabel();
  const [code, setCode] = useState<BlockedReasonCode | null>(null);
  const [blockedOn, setBlockedOn] = useState("");
  const [error, setError] = useState<"blocked_on_required" | "blocked_on_invalid" | null>(null);

  const reset = () => {
    setCode(null);
    setBlockedOn("");
    setError(null);
  };

  const confirm = () => {
    const result = blockedReasonRequest(code, blockedOn);
    if (!result.ok) {
      setError(result.error);
      return;
    }
    reset();
    onConfirm(result.fields);
  };

  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        if (next) return;
        reset();
        onCancel();
      }}
    >
      <DialogContent className="max-w-md">
        <DialogHeader>
          <DialogTitle>{t(($) => $.blocked_reason.dialog.title)}</DialogTitle>
        </DialogHeader>
        <div
          role="radiogroup"
          aria-label={t(($) => $.blocked_reason.dialog.reason_group)}
          className="flex flex-col gap-1"
        >
          <ReasonOption
            checked={code === null}
            label={t(($) => $.blocked_reason.dialog.no_reason)}
            onSelect={() => {
              setCode(null);
              setError(null);
            }}
          />
          {BLOCKED_REASON_CODES.map((option) => (
            <ReasonOption
              key={option}
              checked={code === option}
              label={reasonLabel(option)}
              hint={t(($) => $.blocked_reason.hints[option])}
              onSelect={() => {
                setCode(option);
                setError(null);
              }}
            />
          ))}
        </div>
        {code === "dependency" && (
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="blocked-on-ref">{t(($) => $.blocked_reason.dialog.blocked_on_label)}</Label>
            <Input
              id="blocked-on-ref"
              value={blockedOn}
              // eslint-disable-next-line no-restricted-syntax -- a blocked_on ref example, not prose
              placeholder="pr:merged"
              aria-invalid={error !== null}
              onChange={(e) => {
                setBlockedOn(e.target.value);
                setError(null);
              }}
            />
            <p className={cn("text-caption", error ? "text-destructive" : "text-muted-foreground")}>
              {error === "blocked_on_required"
                ? t(($) => $.blocked_reason.dialog.blocked_on_required)
                : error === "blocked_on_invalid"
                  ? t(($) => $.blocked_reason.dialog.blocked_on_invalid)
                  : t(($) => $.blocked_reason.dialog.blocked_on_hint)}
            </p>
          </div>
        )}
        <DialogFooter>
          <Button
            variant="outline"
            onClick={() => {
              reset();
              onCancel();
            }}
          >
            {t(($) => $.blocked_reason.dialog.cancel)}
          </Button>
          <Button onClick={confirm}>{t(($) => $.blocked_reason.dialog.confirm)}</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

function ReasonOption({
  checked,
  label,
  hint,
  onSelect,
}: {
  checked: boolean;
  label: string;
  hint?: string;
  onSelect: () => void;
}) {
  return (
    <Button
      type="button"
      variant="ghost"
      role="radio"
      aria-checked={checked}
      onClick={onSelect}
      className={cn(
        "h-auto w-full flex-col items-start gap-0 rounded-md border px-3 py-1.5 text-left text-body font-normal whitespace-normal",
        checked ? "border-primary bg-accent" : "border-transparent",
      )}
    >
      <span>{label}</span>
      {hint && <span className="text-caption text-muted-foreground">{hint}</span>}
    </Button>
  );
}
