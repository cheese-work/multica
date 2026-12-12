import { readFileSync } from "node:fs";
import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, describe, expect, it, vi } from "vitest";
import { createLandingDict } from "@/features/landing/i18n/dictionary";
import type { Locale } from "@/features/landing/i18n/types";

const localeState = vi.hoisted(() => ({ locale: "en" as Locale }));
vi.mock("node:fs", async (importOriginal) => {
  const actual = await importOriginal<typeof import("node:fs")>();
  const readFileSync = vi.fn();
  return { ...actual, readFileSync, default: { ...actual, readFileSync } };
});
vi.mock("@/features/landing/site/site-header", () => ({ SiteHeader: () => null }));
vi.mock("@/features/landing/site/site-footer", () => ({ SiteFooter: () => null }));
vi.mock("@/features/landing/i18n", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/features/landing/i18n")>()),
  useLocale: () => ({ locale: localeState.locale, t: createLandingDict(localeState.locale) }),
}));

afterEach(() => { vi.unstubAllEnvs(); vi.resetModules(); localeState.locale = "en"; });

async function renderPage() {
  const { default: ChangelogPage } = await import("./page");
  return renderToStaticMarkup(ChangelogPage());
}

describe("build-time changelog page seam", () => {
  it("keeps upstream and explains an unavailable file", async () => {
    vi.mocked(readFileSync).mockImplementation(() => { throw new Error("ENOENT"); });
    const html = await renderPage();
    expect(html).toContain("Fork entries unavailable for this build");
    expect(html).toContain("v0.6.1");
    expect(html).toContain("dev");
    expect(readFileSync).toHaveBeenCalledWith(expect.stringContaining(".fork-changelog/entries.json"), "utf8");
  });

  it("explains an empty file and rejects corrupt data", async () => {
    vi.mocked(readFileSync).mockReturnValue('{"entries":[]}');
    expect(await renderPage()).toContain("No fork entries yet");
    vi.resetModules();
    vi.mocked(readFileSync).mockReturnValue("invalid JSON");
    expect(await renderPage()).toContain("Fork entries unavailable for this build");
  });

  it("shows English fork categories, duplicate notes and build stamp in a non-English locale", async () => {
    localeState.locale = "ja";
    vi.stubEnv("NEXT_PUBLIC_APP_VERSION", "0.6.3");
    vi.stubEnv("NEXT_PUBLIC_APP_BUILD", "20261014-0200");
    vi.stubEnv("NEXT_PUBLIC_APP_COMMIT", "98fea199475b");
    vi.stubEnv("NEXT_PUBLIC_BUILD_DATE", "2026-10-13T19:00:00Z");
    vi.mocked(readFileSync).mockReturnValue(JSON.stringify({ entries: [1, 2].map((number) => ({
      id: `fork-pr-${number}`, number, date: "2026-10-14", mergedAt: "2026-10-13T19:00:00Z",
      section: "New Features", text: "Duplicate sentence.",
    })) }));
    const html = await renderPage();
    expect(html).toContain("New Features");
    expect(html).toContain("98fea19 · 2026-10-14 02:00 ICT");
    expect(html.match(/Duplicate sentence\./g)).toHaveLength(2);
    expect(html).toContain("release-fork-2026-10-14");
    expect(html).not.toContain("vfork-");
    expect(html).not.toContain("Fork entries unavailable");
    expect(html).toContain(createLandingDict("ja").changelog.entries[0]!.title);
  });

  it("takes a file snapshot at module load, not on each page request", async () => {
    vi.mocked(readFileSync).mockReturnValue('{"entries":[]}');
    expect(await renderPage()).toContain("No fork entries yet");
    vi.mocked(readFileSync).mockImplementation(() => { throw new Error("must not read again"); });
    expect(await renderPage()).toContain("No fork entries yet");
  });

  it("orders multi-version upstream jumps above older fork deploys and keeps release anchors across locales", async () => {
    const payload = JSON.stringify({
      entries: [
        {
          id: "fork-pr-2",
          number: 2,
          date: "2026-12-07",
          mergedAt: "2026-12-07T16:25:00Z",
          section: "Bug Fixes",
          text: "Synced 0.14.1.",
          deploy: "live",
        },
        {
          id: "fork-pr-1",
          number: 1,
          date: "2026-12-07",
          mergedAt: "2026-12-07T08:00:00Z",
          section: "Improvements",
          text: "Earlier 0.13.0 change.",
          deploy: "d0",
        },
      ],
      deploys: [
        { sha: "d1", version: "0.14.1-20261208-0010", deployedAt: "2026-12-07T17:10:00Z", hiddenCount: 0, live: true },
        { sha: "d0", version: "0.13.0-20261207-1500", deployedAt: "2026-12-07T08:00:00Z", hiddenCount: 0 },
      ],
    });

    for (const locale of ["en", "zh-Hans", "ja", "ko", "pt-BR"] as const) {
      vi.resetModules();
      localeState.locale = locale;
      vi.mocked(readFileSync).mockReturnValue(payload);
      const html = await renderPage();
      const idxFork08 = html.indexOf('id="release-fork-2026-12-08"');
      const idx0141 = html.indexOf('id="release-0-14-1"');
      const idx0140 = html.indexOf('id="release-0-14-0"');
      const idxFork07 = html.indexOf('id="release-fork-2026-12-07"');
      expect(idxFork08).toBeGreaterThan(-1);
      expect(idx0141).toBeGreaterThan(idxFork08);
      expect(idx0140).toBeGreaterThan(idx0141);
      expect(idxFork07).toBeGreaterThan(idx0140);
      expect(html).toContain('href="#release-0-14-0"');
    }
  });
});
