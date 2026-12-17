import { screen } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { renderWithI18n } from "../test/i18n";
import { RichContent } from "./rich-content";

vi.mock("../issues/components/issue-mention-card", () => ({
  IssueMentionCard: ({ fallbackLabel }: { fallbackLabel?: string }) => <a className="issue-mention align-middle" href="#issue">{fallbackLabel}</a>,
}));

// CHE-13327: the wrapper stays a plain inline box. An inline-flex/w-fit wrapper outgrows the chip's
// percentage cap and leaves a clickable blank gap; the painted width is pinned in
// e2e/issue-mention-chip-gap.spec.ts (jsdom has no layout).
describe("RichContent issue mention width", () => {
  it("wraps an inline issue mention in a plain inline box", () => {
    renderWithI18n(<RichContent content="Change on [CHE-12841](mention://issue/6f1d8b0e-1111-4222-8333-444455556666) now." phase="settled" density="compact" />);
    const wrapper = screen.getByText("CHE-12841").parentElement!;
    expect(wrapper).toHaveClass("inline", "align-middle");
    expect(wrapper).not.toHaveClass("inline-flex", "w-fit", "w-full", "flex");
  });
});
