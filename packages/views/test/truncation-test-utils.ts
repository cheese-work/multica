import { act, fireEvent } from "@testing-library/react";
import { vi } from "vitest";

/** Hover `el` past the tooltip open delay (fake timers, restored after). */
export async function hover(el: HTMLElement) {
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

/** jsdom has no layout: make every `.truncate` inside `root` clip (or fit). */
export function setTruncated(root: Element, truncated: boolean) {
  for (const el of root.querySelectorAll<HTMLElement>(".truncate")) {
    el.style.overflowX = "hidden";
    Object.defineProperties(el, {
      scrollWidth: { configurable: true, value: truncated ? 240 : 80 },
      clientWidth: { configurable: true, value: 100 },
      scrollHeight: { configurable: true, value: 20 },
      clientHeight: { configurable: true, value: 20 },
    });
  }
}

export const tooltipPopup = () => document.querySelector("[data-slot='tooltip-content']");
