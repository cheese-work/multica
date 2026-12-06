import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { QueryClientProvider } from "@tanstack/react-query";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { useCommandBarContextStore, useSearchStore } from "@multica/core/command-bar";
import { I18nProvider } from "@multica/core/i18n/react";
import { createQueryClient } from "@multica/core/query-client";
import type { Issue } from "@multica/core/types";
import { RESOURCES } from "../locales";
import { registerComposerFocus } from "../issues/components/composer-focus";
import { SearchCommand } from "./lazy-search-command";

vi.mock("@multica/core/auth", () => ({
  useAuthStore: (sel: (s: { user: { id: string } | null }) => unknown) => sel({ user: { id: "user-1" } }),
}));

vi.mock("@multica/core/paths", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@multica/core/paths")>()),
  useCurrentWorkspace: () => null,
}));

vi.mock("./search-command", () => ({
  SearchCommand: () => <div role="dialog" aria-label="Search command" />,
}));

describe("lazy SearchCommand", () => {
  const registered: string[] = [];

  beforeEach(() => {
    useSearchStore.setState({ open: false, launchPage: null });
  });

  afterEach(() => {
    cleanup();
    for (const token of registered.splice(0)) {
      useCommandBarContextStore.getState().unregister(token);
    }
  });

  it("mounts issue shortcuts before the palette has ever opened", () => {
    const qc = createQueryClient();
    const focusComposer = vi.fn();
    const issue = {
      id: "issue-lazy-1",
      identifier: "CHE-1",
      title: "Lazy shortcut issue",
      status: "todo",
      priority: "none",
    } as unknown as Issue;

    const token = "test-lazy-issue";
    registered.push(token);
    act(() => {
      useCommandBarContextStore.getState().register(token, { kind: "issue", issue });
    });
    const releaseComposer = registerComposerFocus(issue.id, focusComposer);

    render(
      <QueryClientProvider client={qc}>
        <I18nProvider locale="en" resources={RESOURCES}>
          <SearchCommand />
        </I18nProvider>
      </QueryClientProvider>,
    );

    expect(screen.queryByRole("dialog")).toBeNull();

    const event = new KeyboardEvent("keydown", { key: "r", bubbles: true, cancelable: true });
    act(() => {
      window.dispatchEvent(event);
    });

    expect(event.defaultPrevented).toBe(true);
    expect(focusComposer).toHaveBeenCalledTimes(1);
    expect(useSearchStore.getState().open).toBe(false);

    releaseComposer();
    fireEvent.keyDown(document.body, { key: "Escape" });
    qc.clear();
  });
});
