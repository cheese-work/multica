import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { TooltipProvider } from "@multica/ui/components/ui/tooltip";
import { PropertyPicker } from "./property-picker";

afterEach(() => {
  cleanup();
  document.body.innerHTML = "";
});

async function hover(el: HTMLElement) {
  vi.useFakeTimers();
  try {
    fireEvent.pointerEnter(el, { pointerType: "mouse" });
    await act(async () => {
      vi.advanceTimersByTime(550);
    });
  } finally {
    vi.useRealTimers();
  }
}

function setBox(el: Element, scrollWidth: number, clientWidth: number) {
  Object.defineProperties(el, {
    scrollWidth: { configurable: true, value: scrollWidth },
    clientWidth: { configurable: true, value: clientWidth },
    scrollHeight: { configurable: true, value: 20 },
    clientHeight: { configurable: true, value: 20 },
  });
}

const popup = () => document.querySelector("[data-slot='tooltip-content']");

function Picker({ open = false, tooltip }: { open?: boolean; tooltip?: string }) {
  return (
    <TooltipProvider delay={0}>
      <PropertyPicker
        open={open}
        onOpenChange={() => {}}
        tooltip={tooltip}
        truncationTooltip="A very long assignee name"
        trigger={
          <span data-testid="value" style={{ overflowX: "hidden" }}>
            A very long assignee name
          </span>
        }
      >
        <div />
      </PropertyPicker>
    </TooltipProvider>
  );
}

describe("PropertyPicker truncationTooltip", () => {
  it("shows the full value on hover when the trigger text is cut off", async () => {
    render(<Picker />);
    setBox(screen.getByTestId("value"), 240, 100);
    await hover(screen.getByRole("button"));
    expect(popup()).toHaveTextContent("A very long assignee name");
  });

  it("stays closed when the value fits", async () => {
    render(<Picker />);
    setBox(screen.getByTestId("value"), 80, 100);
    await hover(screen.getByRole("button"));
    expect(popup()).toBeNull();
  });

  it("stays closed while the popover is open", async () => {
    render(<Picker open />);
    setBox(screen.getByTestId("value"), 240, 100);
    await hover(screen.getByTestId("value").closest("button")!);
    expect(popup()).toBeNull();
  });
});
