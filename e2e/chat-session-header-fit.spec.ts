import { createRequire } from "node:module";
import { mkdtempSync, readFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { expect, test, type Page } from "@playwright/test";
import { build, type Plugin } from "esbuild";
import postcss from "postcss";

/**
 * Real-browser layout test for the DM session header (CHE-12727). jsdom has no
 * layout, so this compiles the real Tailwind, bundles the real
 * ChatSessionHeader (data layer stubbed) and mounts it in a `@container`
 * column of a given width with `page.setContent` (no app server). With every
 * control populated at once, the header must never overflow its column, never
 * overlap its own controls, keep the DM title readable and keep the ⋯ menu on
 * screen.
 * Run: `pnpm exec playwright test -c playwright.dm-header-fit.config.ts`.
 */

const root = path.resolve(import.meta.dirname, "..");
const read = (p: string) => JSON.parse(readFileSync(path.join(root, p), "utf8"));
const chat = read("packages/views/locales/en/chat.json");
const common = read("packages/views/locales/en/common.json");
const webRequire = createRequire(path.join(root, "apps/web/package.json"));

// iPhone SE / mini / 14 / Pro Max, a narrow split pane, and the desktop column range.
const COMPACT = [320, 375, 390, 430];
const MID = [512, 600];
const WIDE = [768, 896, 1000, 1024, 1100];

async function compileCss(): Promise<string> {
  const entry = `@import "tailwindcss";
@source "${root}/packages/views/chat/components";
@source "${root}/packages/views/layout";
@source "${root}/packages/ui/components";
${readFileSync(path.join(root, "packages/ui/styles/tokens.css"), "utf8")}`;
  const out = await postcss([webRequire("@tailwindcss/postcss")()]).process(entry, {
    from: path.join(root, "apps/web/app/globals.css"),
  });
  return out.css;
}

const STUBS: Record<string, string> = {
  "@multica/core/paths": `export * from ${JSON.stringify(path.join(root, "packages/core/paths/index.ts"))};
    export const useWorkspaceSlug = () => "ws";
    export const useWorkspacePaths = () => ({ agentDetail: (id) => "/agents/" + id });`,
  "@multica/core/hooks": `export const useWorkspaceId = () => "ws-1";`,
  "@multica/core/permissions": `export const useCurrentMember = () => ({ role: "owner" });`,
  "@multica/core/chat/mutations": `const m = () => ({ mutate() {}, error: null });
    export const useUpdateChatSession = m, useDeleteChatSession = m, useSetChatSessionArchived = m, useSetChatSessionRuntime = m,
    useRescheduleChatWakeup = m, useCancelChatWakeup = m, useRetryChatWakeup = m;`,
  "@multica/core/chat": `export const useChatStore = (sel) => sel({ setActiveSession() {} });`,
  "@multica/core/api": `const data = window.__data;
    export const api = new Proxy({}, { get: (_, name) => async () => data[name] ?? [] });`,
};
const NAVIGATION = `import { createElement } from "react";
  export const AppLink = ({ children, href, className }) => createElement("a", { href, className }, children);
  export const useNavigation = () => ({ push() {} });`;
const AVATAR = `import { createElement } from "react";
  export const ActorAvatar = () => createElement("span", { className: "inline-block size-5 shrink-0 rounded-full bg-brand" });`;

const stubPlugin: Plugin = {
  name: "dm-header-stubs",
  setup(b) {
    b.onResolve({ filter: /^@multica\/core\/(paths|hooks|permissions|api|chat|chat\/mutations)$/ }, (a) => ({
      path: a.path,
      namespace: "stub",
    }));
    // Core modules import the api singleton relatively.
    b.onResolve({ filter: /^(\.\.?\/)+api$/ }, (a) =>
      a.importer.includes("packages/core") ? { path: "@multica/core/api", namespace: "stub" } : undefined,
    );
    b.onResolve({ filter: /^(\.\.\/)+navigation$/ }, (a) => ({ path: "navigation", namespace: "stub", pluginData: a }));
    b.onResolve({ filter: /common\/actor-avatar$/ }, (a) =>
      a.importer.includes("packages/views") ? { path: "avatar", namespace: "stub" } : undefined,
    );
    b.onLoad({ filter: /.*/, namespace: "stub" }, (a) => ({
      contents: a.path === "navigation" ? NAVIGATION : a.path === "avatar" ? AVATAR : STUBS[a.path]!,
      resolveDir: path.join(root, "packages/views"),
      loader: "js",
    }));
  },
};

async function bundle(): Promise<string> {
  const outfile = path.join(mkdtempSync(path.join(tmpdir(), "dm-header-")), "mount.js");
  await build({
    stdin: {
      contents: `
        import { createElement } from "react";
        import { createRoot } from "react-dom/client";
        import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
        import { I18nProvider } from "@multica/core/i18n/react";
        import { ArrowLeft } from "@multica/ui/icons";
        import { ChatSessionHeader } from "./chat/components/chat-session-header";
        window.mount = (width, props) => {
          const host = document.getElementById("root");
          host.style.width = width + "px";
          const qc = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
          createRoot(host).render(
            createElement(QueryClientProvider, { client: qc },
              createElement(I18nProvider, { locale: "en", resources: { en: { chat: window.__chat, common: window.__common } } },
                createElement(ChatSessionHeader, {
                  ...window.__props,
                  leading: createElement("button", { type: "button", "aria-label": "Back", className: "inline-flex size-7 shrink-0 items-center justify-center" },
                    createElement(ArrowLeft, { className: "size-4" })),
                  onSetPreset() {},
                  onTogglePin() {},
                  onOpenStatistics() {},
                }))));
        };`,
      resolveDir: path.join(root, "packages/views"),
      loader: "tsx",
    },
    plugins: [stubPlugin],
    bundle: true,
    platform: "browser",
    format: "iife",
    jsx: "automatic",
    outfile,
    loader: { ".css": "empty" },
    absWorkingDir: root,
    logLevel: "error",
  });
  return readFileSync(outfile, "utf8");
}

const DECISIONS = Array.from({ length: 64 }, (_, i) => ({
  id: `d${i}`, issue_id: `i${i}`, issue_identifier: `CHE-${i}`, asking_agent_id: "a1", asking_agent_name: "Alpha",
  ask: `Decision ${i}?`, escalation_class: "reversible", created_at: "2026-12-13T05:00:00Z",
  chat_session_id: "s1", message_id: null, source_comment_id: "c1",
}));
const WAKEUP = {
  id: "w1", chat_session_id: "s1", agent_id: "a1", title: "Check CI", instruction: "x", kind: "time",
  interval_seconds: null, fire_at: "2026-12-14T00:00:00Z", next_eval_at: "2026-12-14T00:00:00Z",
  expires_at: "2026-12-15T00:00:00Z", status: "active", end_reason: null, ended_at: null, check_count: 0,
  last_check_note: null, last_checked_at: null, last_task_id: null, last_fired_at: null, last_error: null,
  source_message_id: null,
};
const DATA = {
  listOpenDecisionRequests: DECISIONS,
  getOpenDecisionCounts: { active: 64, paused_parked: 0, total: 64, delegated: 0 },
  listDelegatedDecisions: [],
  listRuntimes: [
    { id: "r1", name: "1.5.30 · Antigravity", provider: "antigravity", status: "online", custom_name: null },
  ],
  getAgentPresetCompletions: ["base", "reset", "fast"],
  listChatSessionWakeups: [WAKEUP],
};
const TITLE = "Review the quarterly decision backlog and reschedule the wakeups";
const PROPS = {
  agent: { id: "a1", name: "Lambda" },
  autoCompactThresholdTokens: 110_000,
  session: {
    id: "s1", workspace_id: "ws-1", agent_id: "a1", creator_id: "u1", title: TITLE, status: "active",
    has_unread: false, unread_count: 0, last_message: null, pinned: false, created_at: "", updated_at: "",
    preset_name: "fast", context_tokens: 104_000, context_window: 200_000,
    effective_runtime: { id: "r1", name: "1.5.30 · Antigravity", host: "build-host", status: "online", provider: "antigravity", overridden: true },
  },
};

async function load(page: Page, width: number) {
  page.on("pageerror", (e) => console.log("PAGEERROR", e.message));
  const [css, js] = await Promise.all([compileCss(), bundle()]);
  await page.setViewportSize({ width: Math.max(width, 320), height: 700 });
  // A real origin (not about:blank) so the app's localStorage reads work.
  const html = `<!doctype html><html><head><meta name="viewport" content="width=device-width"><style>${css}</style></head><body style="margin:0"><div id="root" class="@container"></div></body></html>`;
  await page.route("http://dm-header.test/", (route) => route.fulfill({ contentType: "text/html", body: html }));
  await page.goto("http://dm-header.test/");
  await page.evaluate(
    ([c, m, d, p]) => Object.assign(window, { __chat: c, __common: m, __data: d, __props: p }),
    [chat, common, DATA, PROPS] as const,
  );
  await page.addScriptTag({ content: js });
  await page.evaluate((w) => (window as unknown as { mount: (w: number) => void }).mount(w), width);
  await page.getByRole("banner").waitFor();
  await page.waitForTimeout(500);
  await page.getByTestId("open-decisions-badge").waitFor();
  await page.getByRole("button", { name: "Runtime" }).waitFor();
  await page.getByRole("button", { name: "Scheduled wakeups" }).or(page.locator("header [aria-label]").first()).first().waitFor();
}

const geometry = (page: Page, title: string) =>
  page.evaluate((t) => {
    const header = document.querySelector<HTMLElement>("header")!;
    const rect = (el: Element) => {
      const r = el.getBoundingClientRect();
      return { left: r.left, right: r.right, top: r.top, bottom: r.bottom, width: r.width, height: r.height };
    };
    const visible = (el: Element) => {
      const r = el.getBoundingClientRect();
      return r.width > 0 && r.height > 0;
    };
    const titleBtn = [...header.querySelectorAll("button")].find((b) => b.textContent?.trim() === t)!;
    const controls = [...header.querySelectorAll<HTMLElement>("a, button")].filter(visible).map((el) => ({
      name: el.getAttribute("aria-label") ?? el.textContent?.trim().slice(0, 30) ?? "",
      ...rect(el),
    }));
    const more = header.querySelector<HTMLElement>('[aria-label="More actions"]');
    const text = (s: string) => [...header.querySelectorAll("span")].some((e) => e.textContent?.trim() === s && visible(e));
    return {
      host: rect(document.getElementById("root")!),
      header: { ...rect(header), scrollWidth: header.scrollWidth, clientWidth: header.clientWidth },
      title: rect(titleBtn),
      more: more ? rect(more) : null,
      controls,
      fullDecisions: text("64 decisions need you"),
      fullRuntime: text("build-host · 1.5.30 · Antigravity"),
      fullMeter: text("52% of 200k"),
      agentName: text("Lambda"),
    };
  }, title);

type Geo = Awaited<ReturnType<typeof geometry>>;
const overlaps = (g: Geo) => {
  const hits: string[] = [];
  const cs = g.controls;
  for (let i = 0; i < cs.length; i++)
    for (let j = i + 1; j < cs.length; j++) {
      const a = cs[i]!, b = cs[j]!;
      const x = Math.min(a.right, b.right) - Math.max(a.left, b.left);
      const y = Math.min(a.bottom, b.bottom) - Math.max(a.top, b.top);
      if (x > 0.5 && y > 0.5) hits.push(`${a.name} × ${b.name}`);
    }
  return hits;
};

for (const width of [...COMPACT, ...MID, ...WIDE]) {
  test(`${width}px column: nothing overflows, overlaps or leaves the header`, async ({ page }) => {
    await load(page, width);
    const g = await geometry(page, TITLE);
    console.log(`${width}px`, JSON.stringify({ headerH: g.header.height, title: g.title.width, moreRight: g.more?.right, scroll: [g.header.scrollWidth, g.header.clientWidth] }));
    expect(g.header.scrollWidth).toBeLessThanOrEqual(g.header.clientWidth);
    expect(g.more, "⋯ menu is rendered").not.toBeNull();
    expect(g.more!.right).toBeLessThanOrEqual(width);
    for (const c of g.controls) {
      expect(c.left, `${c.name} left edge`).toBeGreaterThanOrEqual(-0.5);
      expect(c.right, `${c.name} right edge`).toBeLessThanOrEqual(width + 0.5);
    }
    expect(overlaps(g)).toEqual([]);
    expect(g.title.width).toBeGreaterThanOrEqual(width < 600 ? 110 : 140);
  });
}

for (const width of COMPACT) {
  test(`${width}px column: decisions, runtime and context stay reachable as compact controls`, async ({ page }) => {
    await load(page, width);
    const g = await geometry(page, TITLE);
    expect(g.fullDecisions).toBe(false);
    expect(g.fullRuntime).toBe(false);
    expect(g.fullMeter).toBe(false);
    // Accessible names keep the full text.
    await expect(page.getByRole("button", { name: "64 decisions need you" })).toBeVisible();
    await expect(page.getByRole("button", { name: "Runtime" })).toBeVisible();
    await expect(page.getByRole("link", { name: "Lambda" })).toBeVisible();
    await expect(page.getByRole("button", { name: "More actions" })).toBeVisible();
    // The decisions popover opens inside the viewport.
    await page.getByTestId("open-decisions-badge").click();
    const pop = page.locator('[data-slot="popover-content"]');
    await expect(pop).toBeVisible();
    const box = (await pop.boundingBox())!;
    expect(box.x).toBeGreaterThanOrEqual(0);
    expect(box.x + box.width).toBeLessThanOrEqual(width + 0.5);
  });
}

for (const width of WIDE) {
  test(`${width}px column: the desktop header stays on one 48px row with its labels`, async ({ page }) => {
    await load(page, width);
    const g = await geometry(page, TITLE);
    expect(g.header.height).toBeLessThanOrEqual(48);
    expect(g.agentName).toBe(true);
    // Labels return in steps as the column widens (meter, then runtime, then the decisions sentence).
    expect(g.fullMeter, "meter").toBe(width >= 768);
    expect(g.fullRuntime, "runtime").toBe(width >= 896);
    expect(g.fullDecisions, "decisions").toBe(width >= 1024);
  });
}
