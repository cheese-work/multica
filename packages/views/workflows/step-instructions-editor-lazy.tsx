"use client";

import { lazy, Suspense, type ComponentProps } from "react";
import type { StepInstructionsEditor as StepInstructionsEditorImpl } from "./step-instructions-editor";

export type { StepRefOption } from "./step-instructions-editor";

// The editor carries the Tiptap engine. List pages reach the handoff form
// through the status pickers, so the engine loads only when the instructions
// field renders and the dynamic import stays effective (CHE-3018).
const Editor = lazy(() =>
  import("./step-instructions-editor").then((m) => ({ default: m.StepInstructionsEditor })),
);

export function StepInstructionsEditor(props: ComponentProps<typeof StepInstructionsEditorImpl>) {
  return (
    <Suspense fallback={<div className="min-h-20 rounded-md border border-surface-border" aria-hidden />}>
      <Editor {...props} />
    </Suspense>
  );
}
