import { expect, test, type Page } from "@playwright/test";
import {
  ISSUE_CHIP_BOX_CLASS,
  ISSUE_MENTION_LINK_CLASS,
  ISSUE_MENTION_TRIGGER_CLASS,
  ISSUE_MENTION_WRAPPER_CLASS,
} from "../packages/views/issues/components/issue-chip-shell";

/**
 * Self-contained layout test (CHE-13327): no app server, `page.setContent`.
 * jsdom has no layout engine, so only a real browser can see the painted gap:
 * a flex or `w-fit` wrapper around the chip drops its `max-w-[min(18rem,100%)]`
 * cap while sizing itself, so the link grows to the full title and leaves a
 * clickable blank tail after the truncated chip.
 *
 * The fixture takes its class strings from the production constants (the
 * rich-content wrapper, the AppLink, the hover-card trigger and the chip box)
 * and translates each utility to CSS below, so reverting a production wrapper
 * to `inline-flex w-fit` changes what this test measures. An unknown utility
 * throws: extend `UTILITY_CSS` when production adds one.
 */
const UTILITY_CSS: Record<string, string> = {
  inline: "display:inline",
  "inline-flex": "display:inline-flex",
  flex: "display:flex",
  "w-fit": "width:fit-content",
  "w-full": "width:100%",
  "max-w-full": "max-width:100%",
  "align-middle": "vertical-align:middle",
  "self-start": "align-self:flex-start",
  "min-w-0": "min-width:0",
  "max-w-[min(18rem,100%)]": "max-width:min(18rem,100%)",
  "max-w-[calc(min(18rem,100%)+0.25rem)]": "max-width:calc(min(18rem,100%) + 0.25rem)",
  "items-center": "align-items:center",
  "gap-1.5": "gap:6px",
  "rounded-md": "border-radius:6px",
  border: "border:1px solid #888",
  "mx-0.5": "margin-left:2px;margin-right:2px",
  "px-2": "padding-left:8px;padding-right:8px",
  "py-0.5": "padding-top:2px;padding-bottom:2px",
  "text-caption": "font-size:12px",
  "issue-mention": "",
};

function css(classes: string): string {
  return classes
    .split(/\s+/)
    .filter(Boolean)
    .map((c) => {
      const rule = UTILITY_CSS[c];
      if (rule === undefined) throw new Error(`UTILITY_CSS has no rule for "${c}"`);
      return rule;
    })
    .join(";");
}

const LONG_TITLE =
  "task(doop): audited C00 deploy lift with a very long title that cannot fit inside the chip";
const SHORT_TITLE = "Short";

type Classes = { wrapper: string; trigger: string; link: string };
const PRODUCTION: Classes = {
  wrapper: ISSUE_MENTION_WRAPPER_CLASS,
  trigger: ISSUE_MENTION_TRIGGER_CLASS,
  link: ISSUE_MENTION_LINK_CLASS,
};
// The CHE-13224 wrappers, kept as the negative control.
const REGRESSED: Classes = {
  wrapper: "inline-flex w-fit max-w-full align-middle",
  trigger: "",
  link: "issue-mention inline-flex w-fit max-w-full align-middle",
};

/**
 * `withWrapper` mirrors RichContent (wrapper span > trigger span > link > chip);
 * without it the trigger is the direct child, as for IssueMentionCard used on its own.
 * No whitespace between tags: React emits none, and a stray space inside the link is a gap.
 */
function mention(title: string, c: Classes, withWrapper: boolean): string {
  const core = [
    `<span class="trigger" style="${css(c.trigger)}">`,
    `<a class="link" href="#issue" style="${css(c.link)};color:inherit;text-decoration:none">`,
    `<span class="chip" style="${css(ISSUE_CHIP_BOX_CLASS)}">`,
    `<span style="flex:none">CHE-13318</span><span style="min-width:0;overflow:hidden;text-overflow:ellipsis;white-space:nowrap">${title}</span>`,
    `</span></a></span>`,
  ].join("");
  return withWrapper ? `<span class="wrapper" style="${css(c.wrapper)}">${core}</span>` : core;
}

type Container = "prose" | "flex-col" | "narrow";

function html(container: Container, inner: string): string {
  const style = {
    prose: "width:640px",
    "flex-col": "width:640px;display:flex;flex-direction:column",
    narrow: "width:180px",
  }[container];
  return `<!doctype html><html><style>*{box-sizing:border-box}body{margin:0;font:14px/1.5 sans-serif}</style><body>
<div id="box" style="${style}">${inner}</div></body></html>`;
}

async function measure(pg: Page, container: Container, inner: string) {
  await pg.setContent(html(container, inner));
  return pg.evaluate(() => {
    const rect = (sel: string) => document.querySelector(sel)!.getBoundingClientRect();
    const chip = rect(".chip");
    const link = rect(".link");
    const trigger = rect(".trigger");
    const hit = document.elementFromPoint(chip.right + 12, chip.top + chip.height / 2);
    return {
      chipWidth: chip.width,
      boxWidth: rect("#box").width,
      linkWidth: link.width,
      triggerWidth: trigger.width,
      linkGap: link.right - chip.right,
      triggerGap: trigger.right - chip.right,
      hitIsLink: !!hit?.closest("a.link"),
    };
  });
}

test("fixture models the 18rem chip cap", () => {
  expect(ISSUE_CHIP_BOX_CLASS).toContain("max-w-[min(18rem,100%)]");
});

for (const container of ["prose", "flex-col", "narrow"] as const) {
  for (const withWrapper of [true, false]) {
    test(`${container}${withWrapper ? "" : " (direct child)"}: long title ends the link at the chip edge`, async ({ page }) => {
      const text = `Waiting for ${mention(LONG_TITLE, PRODUCTION, withWrapper)} to appear in chat once it is ready, then continue.`;
      const m = await measure(page, container, container === "flex-col" ? mention(LONG_TITLE, PRODUCTION, withWrapper) : text);
      expect(m.chipWidth).toBeLessThanOrEqual(288);
      expect(m.chipWidth).toBeLessThanOrEqual(m.boxWidth);
      expect(m.linkGap).toBeLessThanOrEqual(4);
      expect(m.triggerGap).toBeLessThanOrEqual(4);
      expect(m.hitIsLink).toBe(false);
    });
  }
}

test("flex-col direct child: a short title does not stretch the trigger or link", async ({ page }) => {
  const m = await measure(page, "flex-col", mention(SHORT_TITLE, PRODUCTION, false));
  expect(m.triggerWidth).toBeLessThan(200);
  expect(m.linkWidth).toBeLessThan(200);
  expect(m.hitIsLink).toBe(false);
});

// Negative controls: each production regression must trip the assertions above.
test("control: the CHE-13224 wrappers leave a clickable gap in prose", async ({ page }) => {
  const inner = `Waiting for ${mention(LONG_TITLE, REGRESSED, true)} to appear in chat once it is ready, then continue.`;
  const m = await measure(page, "prose", inner);
  expect(m.linkGap).toBeGreaterThan(4);
});

test("control: a trigger without the trigger class stretches in a flex column", async ({ page }) => {
  const short = await measure(page, "flex-col", mention(SHORT_TITLE, { ...PRODUCTION, trigger: "" }, false));
  expect(short.triggerWidth).toBeGreaterThan(200);
  const long = await measure(page, "flex-col", mention(LONG_TITLE, { ...PRODUCTION, trigger: "self-start" }, false));
  expect(long.triggerGap).toBeGreaterThan(4);
});
