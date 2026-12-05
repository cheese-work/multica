import { fireEvent, render, screen } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { compile, createSpikeHost, validate } from "./wire";
import { SpikeSurface } from "./surface";

const decision = '<a2ui>\nroot = DecisionCard("Proceed?")\n</a2ui>';
const chart = '<a2ui>\nroot = Chart("Runs", [1, 2, 3])\n</a2ui>';

describe("isolated A2UI boundary", () => {
  it.each([
    '<a2ui>\nroot = Unknown("x")\n</a2ui>',
    '<a2ui>\nroot = DecisionCard("<script>alert(1)</script>")\n</a2ui>',
    '<a2ui>\nroot = DecisionCard("<b>raw</b>")\n</a2ui>',
    '<a2ui>\nroot = DecisionCard($/title)\n</a2ui>',
    '<a2ui>\nroot = DecisionCard(approve())\n</a2ui>',
    '<a2ui>\nroot = Chart("Runs", [1, -1])\n</a2ui>',
  ])("rejects unsafe or unsupported Express", (input) => expect(() => compile(input)).toThrow());

  it("rejects a theme override and unknown fields in wire JSON", () => {
    const message = compile(decision);
    expect(() => validate({ ...message, createSurface: { ...message.createSurface, theme: {} } })).toThrow();
    expect(() => validate({ ...message, createSurface: { ...message.createSurface, catalogId: "multica-chart-v1" } })).toThrow();
    expect(() => validate({ ...message, createSurface: { ...message.createSurface, components: [{ id: "root", component: "DecisionCard", text: { "@call": "approve" } }] } })).toThrow();
  });

  it("rejects agent approval calls without invoking the handler", () => {
    const approve = vi.fn();
    const host = createSpikeHost(approve);
    expect(host.receiveAgentCall({ functionCallId: "1", callFunction: { "@call": "approve" } })).toEqual({
      version: "1.0", rendererFunctionResponse: { functionCallId: "1", error: { code: "INVALID_FUNCTION_CALL", message: "Agent calls are not permitted." } },
    });
    expect(approve).not.toHaveBeenCalled();
  });

  it("compiles and renders the decision and chart without trusting synthetic clicks", () => {
    const approve = vi.fn();
    const { unmount } = render(<SpikeSurface labels={{ suggestion: "Agent suggestion", approve: "Approve" }} message={compile(decision)} onApprove={approve} />);
    expect(screen.getByText("Proceed?")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Approve" }));
    expect(approve).not.toHaveBeenCalled();
    unmount();
    const chartView = render(<SpikeSurface labels={{ suggestion: "Agent suggestion", approve: "Approve" }} message={compile(chart)} onApprove={approve} />);
    expect(screen.getByText("Runs")).toBeTruthy();
    expect(chartView.container.querySelector("svg")).toBeTruthy();
  });
});
