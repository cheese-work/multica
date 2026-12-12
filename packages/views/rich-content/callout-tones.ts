import type { ComponentType } from "react";
import {
  AlertCircle,
  AlertTriangle,
  Info,
  Lightbulb,
  Megaphone,
} from "@multica/ui/icons";

export const CALLOUT_TONES = [
  "note",
  "important",
  "tip",
  "warning",
  "caution",
] as const;

export type CalloutTone = (typeof CALLOUT_TONES)[number];

export function isCalloutTone(value: unknown): value is CalloutTone {
  return typeof value === "string" && (CALLOUT_TONES as readonly string[]).includes(value);
}

export const CALLOUT_TONE_ICONS: Record<
  CalloutTone,
  ComponentType<{ className?: string }>
> = {
  note: Info,
  important: Megaphone,
  tip: Lightbulb,
  warning: AlertTriangle,
  caution: AlertCircle,
};
