import { screen } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { renderWithI18n } from "../test/i18n";
import { RichContent } from "./rich-content";

vi.mock("../issues/components/issue-mention-card", () => ({
  IssueMentionCard: ({ fallbackLabel }: { fallbackLabel?: string }) => <a className="issue-mention inline-flex w-fit max-w-full align-middle" href="#issue">{fallbackLabel}</a>,
}));

// CHE-12841: an inline issue mention is as wide as its own text, never stretched across the prose line.
describe("RichContent issue mention width", () => {
  it("wraps an inline issue mention in a shrink-to-fit inline box", () => {
    renderWithI18n(<RichContent content="Change on [CHE-12841](mention://issue/6f1d8b0e-1111-4222-8333-444455556666) now." phase="settled" density="compact" />);
    const wrapper = screen.getByText("CHE-12841").parentElement!;
    expect(wrapper).toHaveClass("inline-flex", "w-fit", "max-w-full");
    expect(wrapper).not.toHaveClass("w-full", "flex");
  });
});
