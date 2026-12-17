// @vitest-environment jsdom
import { describe, expect, it, vi } from "vitest";
import { fireEvent, screen } from "@testing-library/react";
import { renderWithI18n } from "../../test/i18n";
import { BlockedReasonBadge, BlockedReasonDialog } from "./blocked-reason";

describe("BlockedReasonBadge", () => {
  it("names the recorded code while the issue is blocked", () => {
    renderWithI18n(<BlockedReasonBadge status="blocked" metadata={{ blocked_reason_code: "review_gate" }} />);
    expect(screen.getByText("Blocked: Review gate")).toBeTruthy();
    expect(screen.getByLabelText("Blocked reason: Review gate")).toBeTruthy();
  });

  it("renders nothing for a stale code on an issue that is no longer blocked", () => {
    const { container } = renderWithI18n(
      <BlockedReasonBadge status="in_progress" metadata={{ blocked_reason_code: "human" }} />,
    );
    expect(container.textContent).toBe("");
  });

  it("renders nothing for an uncoded or unknown code", () => {
    const a = renderWithI18n(<BlockedReasonBadge status="blocked" metadata={{}} />);
    expect(a.container.textContent).toBe("");
    const b = renderWithI18n(<BlockedReasonBadge status="blocked" metadata={{ blocked_reason_code: "newer" }} />);
    expect(b.container.textContent).toBe("");
  });
});

function renderDialog(onConfirm = vi.fn(), onCancel = vi.fn()) {
  renderWithI18n(<BlockedReasonDialog open onConfirm={onConfirm} onCancel={onCancel} />);
  return { onConfirm, onCancel };
}

describe("BlockedReasonDialog", () => {
  it("lists every reason code and confirms without one as an uncoded block", () => {
    const { onConfirm } = renderDialog();
    for (const label of [
      "Needs a person",
      "Waiting on a dependency",
      "Needs another host",
      "Needs access",
      "Review gate",
      "Obsolete",
      "Other",
    ]) {
      expect(screen.getByRole("radio", { name: new RegExp(label) })).toBeTruthy();
    }
    fireEvent.click(screen.getByRole("button", { name: "Move to Blocked" }));
    expect(onConfirm).toHaveBeenCalledWith({});
  });

  it("sends only reason_code for a code that needs no ref", () => {
    const { onConfirm } = renderDialog();
    fireEvent.click(screen.getByRole("radio", { name: /Needs another host/ }));
    expect(screen.queryByLabelText("Waiting for")).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Move to Blocked" }));
    expect(onConfirm).toHaveBeenCalledWith({ reason_code: "host" });
  });

  it("requires a valid blocked_on ref for dependency", () => {
    const { onConfirm } = renderDialog();
    fireEvent.click(screen.getByRole("radio", { name: /Waiting on a dependency/ }));
    const input = screen.getByLabelText("Waiting for");

    fireEvent.click(screen.getByRole("button", { name: "Move to Blocked" }));
    expect(screen.getByText("Name what the issue waits for.")).toBeTruthy();
    expect(onConfirm).not.toHaveBeenCalled();

    fireEvent.change(input, { target: { value: "CHE-1" } });
    fireEvent.click(screen.getByRole("button", { name: "Move to Blocked" }));
    expect(screen.getByText(/Use a ref such as/)).toBeTruthy();
    expect(onConfirm).not.toHaveBeenCalled();

    fireEvent.change(input, { target: { value: "pr:merged" } });
    fireEvent.click(screen.getByRole("button", { name: "Move to Blocked" }));
    expect(onConfirm).toHaveBeenCalledWith({ reason_code: "dependency", blocked_on: "pr:merged" });
  });

  it("drops the ref when the code changes away from dependency", () => {
    const { onConfirm } = renderDialog();
    fireEvent.click(screen.getByRole("radio", { name: /Waiting on a dependency/ }));
    fireEvent.change(screen.getByLabelText("Waiting for"), { target: { value: "pr:merged" } });
    fireEvent.click(screen.getByRole("radio", { name: /Other/ }));
    fireEvent.click(screen.getByRole("button", { name: "Move to Blocked" }));
    expect(onConfirm).toHaveBeenCalledWith({ reason_code: "other" });
  });

  it("cancels without a write", () => {
    const { onConfirm, onCancel } = renderDialog();
    fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
    expect(onCancel).toHaveBeenCalled();
    expect(onConfirm).not.toHaveBeenCalled();
  });
});
