import { afterEach } from "vitest";
import { act, cleanup } from "@testing-library/react";
import type { Editor } from "@tiptap/core";

const trackedEditors = new Set<Editor>();

export function trackTiptapEditor(editor: Editor) {
  trackedEditors.add(editor);
}

export function disposeTrackedTiptapEditors() {
  cleanup();
  act(() => {
    for (const editor of trackedEditors) {
      if (!editor.isDestroyed) editor.destroy();
    }
  });
  trackedEditors.clear();
}

afterEach(disposeTrackedTiptapEditors);
