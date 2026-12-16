import { expect, test, type Page } from "@playwright/test";
import { ISSUE_CHIP_BOX_CLASS } from "../packages/views/issues/components/issue-chip-shell";

/**
 * Self-contained layout test (CHE-13327): no app server, `page.setContent` with
 * the issue mention's wrapper chain and Tailwind classes written as plain CSS.
 * jsdom has no layout engine, so only a real browser can see the painted gap:
 * a flex wrapper around the chip drops its `max-w-[min(18rem,100%)]` cap while
 * sizing itself, so the link grows to the full title and leaves a clickable
 * blank tail after the truncated chip.
 *
 * Chain, outermost first (as production renders it): IssueMentionLink span,
 * hover-card trigger span, AppLink anchor, chip box.
 */

// The chip cap this test models; fail loudly if production changes it.
test("chip box keeps the 18rem percentage cap this test models", () => {
  expect(ISSUE_CHIP_BOX_CLASS).toContain("max-w-[min(18rem,100%)]");
});

const LONG_TITLE =
  "task(doop): audited C00 deploy lift with a very long title that cannot fit inside the chip";
const SHORT_TITLE = "Short";

type Wrapper = "inline" | "inline-flex";

function chip(title: string, wrapper: Wrapper): string {
  const outer = wrapper === "inline-flex" ? "display:inline-flex;width:fit-content;max-width:100%" : "display:inline";
  // No whitespace between tags: React emits none, and a stray space inside the inline link is itself a gap.
  return [
    `<span class="outer" style="${outer};vertical-align:middle">`,
    `<span class="trigger" style="align-self:flex-start">`,
    `<a class="issue-mention" href="#issue" style="${outer};vertical-align:middle;color:inherit;text-decoration:none">`,
    `<span class="chip" style="display:inline-flex;min-width:0;max-width:min(18rem,100%);align-items:center;gap:6px;border:1px solid #888;border-radius:6px;margin:0 2px;padding:2px 8px;font-size:12px">`,
    `<span style="flex:none">CHE-13318</span><span style="min-width:0;overflow:hidden;text-overflow:ellipsis;white-space:nowrap">${title}</span>`,
    `</span></a></span></span>`,
  ].join("");
}

function html(container: "prose" | "flex-col" | "narrow", title: string, wrapper: Wrapper): string {
  const css: Record<typeof container, string> = {
    prose: "width:640px",
    "flex-col": "width:640px;display:flex;flex-direction:column",
    narrow: "width:180px",
  };
  return `<!doctype html><html><style>*{box-sizing:border-box}body{margin:0;font:14px/1.5 sans-serif}</style><body>
<div id="box" style="${css[container]}">Waiting for ${chip(title, wrapper)} to appear in chat once it is ready, then continue with the next step please.</div></body></html>`;
}

async function measure(pg: Page, container: "prose" | "flex-col" | "narrow", title: string, wrapper: Wrapper) {
  await pg.setContent(html(container, title, wrapper));
  return pg.evaluate(() => {
    const chipEl = document.querySelector(".chip")!;
    const a = document.querySelector("a.issue-mention")!;
    const c = chipEl.getBoundingClientRect();
    const r = a.getBoundingClientRect();
    const hit = document.elementFromPoint(c.right + 12, c.top + c.height / 2);
    return {
      chipWidth: c.width,
      boxWidth: document.getElementById("box")!.getBoundingClientRect().width,
      anchorWidth: r.width,
      trailingGap: r.right - c.right,
      hitIsLink: !!hit?.closest("a.issue-mention"),
    };
  });
}

for (const container of ["prose", "flex-col", "narrow"] as const) {
  test(`${container}: long title truncates at 18rem with no clickable trailing gap`, async ({ page }) => {
    const m = await measure(page, container, LONG_TITLE, "inline");
    expect(m.chipWidth).toBeLessThanOrEqual(288);
    expect(m.chipWidth).toBeLessThanOrEqual(m.boxWidth);
    expect(m.trailingGap).toBeLessThanOrEqual(4);
    expect(m.hitIsLink).toBe(false);
  });
}

test("flex-col: short title keeps the link as wide as the chip", async ({ page }) => {
  const m = await measure(page, "flex-col", SHORT_TITLE, "inline");
  expect(m.anchorWidth).toBeLessThan(200);
  expect(m.trailingGap).toBeLessThanOrEqual(4);
  expect(m.hitIsLink).toBe(false);
});

// Negative control: the CHE-13224 wrapper (inline-flex w-fit) must trip this test.
test("control: an inline-flex wrapper leaves the clickable gap", async ({ page }) => {
  const m = await measure(page, "prose", LONG_TITLE, "inline-flex");
  expect(m.trailingGap).toBeGreaterThan(4);
});
