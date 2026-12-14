import { describe, expect, it } from "vitest";
import { render, screen } from "@testing-library/react";
import { I18nProvider } from "@multica/core/i18n/react";
import enChat from "../../locales/en/chat.json";
import { ChatContextMeter } from "./chat-context-meter";

function renderMeter(props: Partial<React.ComponentProps<typeof ChatContextMeter>> = {}) {
  return render(
    <I18nProvider locale="en" resources={{ en: { chat: enChat } }}>
      <ChatContextMeter tokens={104_000} window={200_000} thresholdTokens={null} {...props} />
    </I18nProvider>,
  );
}

describe("ChatContextMeter", () => {
  it("renders nothing when the run reported no size", () => {
    const { container } = renderMeter({ tokens: null });
    expect(container).toBeEmptyDOMElement();
  });

  it("shows a bare percentage on narrow containers and the full text on wide ones", () => {
    renderMeter();
    expect(screen.getByTestId("chat-context-meter-compact")).toHaveTextContent("52%");
    expect(screen.getByText("52% of 200k")).toHaveClass("hidden", "@3xl:inline");
  });

  it("carries the whole reading in the tooltip", () => {
    const { container } = renderMeter({ thresholdTokens: 110_000 });
    expect(container.firstElementChild).toHaveAttribute(
      "title",
      "52% of 200k — Compacts at 110k (now 104k)",
    );
  });

  it("turns the compact percentage warning-coloured near the compaction threshold", () => {
    renderMeter({ thresholdTokens: 110_000 });
    expect(screen.getByTestId("chat-context-meter-compact")).toHaveClass("text-warning");
  });

  it("keeps the compact percentage muted while no limit is near", () => {
    renderMeter({ thresholdTokens: 500_000 });
    expect(screen.getByTestId("chat-context-meter-compact")).toHaveClass("text-muted-foreground");
  });
});
