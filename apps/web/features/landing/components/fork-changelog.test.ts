// @vitest-environment node
import { describe, expect, it } from "vitest";
import { forkBuildStamp, mergeChangelogReleases, parseForkChangelog, releaseVersionLabel, unavailableFork } from "./fork-changelog";

const entry = (number: number, mergedAt = "2026-10-13T18:00:00Z") => ({
  id: `fork-pr-${number}`, number, mergedAt, date: "2026-10-14",
  section: "New Features", text: "Changes now show in the changelog.",
});

const deployedEntry = (number: number, deploy: string, mergedAt: string, date: string) => ({
  ...entry(number, mergedAt),
  date,
  deploy,
});

const deployRecord = (sha: string, version: string, deployedAt: string, live = false) => ({
  sha,
  version,
  deployedAt,
  hiddenCount: 0,
  ...(live ? { live: true } : {}),
});

describe("fork changelog page data", () => {
  it("distinguishes unavailable, empty and populated entries", () => {
    expect(parseForkChangelog("broken").status).toBe("unavailable");
    expect(parseForkChangelog('{"entries":[]}').status).toBe("empty");
    expect(parseForkChangelog(JSON.stringify({ entries: [entry(1)] })).status).toBe("populated");
    for (const entries of [[null], [{ ...entry(1), date: "2026-10-13" }], [entry(1), entry(1)], [{ ...entry(1), section: "__proto__" }]]) {
      expect(parseForkChangelog(JSON.stringify({ entries })).status).toBe("unavailable");
    }
  });

  it("groups ICT days, sorts by merge time then PR number, and keeps duplicate text with stable keys", () => {
    const fork = parseForkChangelog(JSON.stringify({ entries: [entry(1), entry(2), entry(3, "2026-10-13T19:00:00Z")] }));
    expect(fork.releases).toHaveLength(1);
    const release = fork.releases[0]!;
    expect(release.version).toBe("fork-2026-10-14");
    expect(releaseVersionLabel(release)).toBe("Fork");
    expect(release.features).toEqual(Array(3).fill(entry(1).text));
    expect(release.changeKeys?.features).toEqual(["fork-pr-3", "fork-pr-2", "fork-pr-1"]);
    const edited = parseForkChangelog(JSON.stringify({ entries: [{ ...entry(1), text: "Edited sentence." }] }));
    expect(edited.releases[0]?.version).toBe(release.version);
    expect(edited.releases[0]?.changeKeys?.features).toEqual(["fork-pr-1"]);
  });

  it("merges upstream and fork releases on the same day without changing upstream", () => {
    const upstream = [
      { version: "0.6.1", date: "2026-10-14", title: "Upstream", changes: ["Existing note."] },
      { version: "0.6.0", date: "2026-10-01", title: "Older upstream", changes: [] },
    ];
    const snapshot = JSON.stringify(upstream);
    const fork = parseForkChangelog(JSON.stringify({ entries: [entry(1)] }));
    expect(mergeChangelogReleases(upstream, fork).map((release) => release.version)).toEqual(["fork-2026-10-14", "0.6.1", "0.6.0"]);
    expect(JSON.stringify(upstream)).toBe(snapshot);
  });

  it("shows a seven-character SHA and commit build date in ICT, or dev locally", () => {
    expect(forkBuildStamp()).toBe("dev");
    expect(forkBuildStamp("dev", "2026-10-13T19:00:00Z")).toBe("dev");
    expect(forkBuildStamp("sha-98fea199475b", "2026-10-13T19:00:00Z")).toBe("98fea19 · 2026-10-14 02:00 ICT");
  });

  it("groups backfilled entries by ISO week, dated on the Monday", () => {
    const old = (number: number, mergedAt: string, date: string) => ({ ...entry(number, mergedAt), date, group: "week" });
    const fork = parseForkChangelog(JSON.stringify({ entries: [
      old(1, "2026-05-31T18:00:00Z", "2026-06-01"), // Mon 1 Jun ICT, ISO week 23
      old(2, "2026-06-04T05:00:00Z", "2026-06-04"), // Thu, same week
      old(3, "2026-05-31T05:00:00Z", "2026-05-31"), // Sun, previous week 22
      entry(4),
    ] }));
    expect(fork.releases.map((r) => [r.version, r.date])).toEqual([
      ["fork-2026-10-14", "2026-10-14"],
      ["fork-2026-W23", "2026-06-01"],
      ["fork-2026-W22", "2026-05-25"],
    ]);
    expect(fork.releases[1]?.changeKeys?.features).toEqual(["fork-pr-2", "fork-pr-1"]);
    expect(releaseVersionLabel(fork.releases[1]!)).toBe("Fork");
  });

  it("re-dates multi-version upstream jumps to the first fork deploy containing them and orders by semver descending", () => {
    const deploys = [
      deployRecord("d3", "0.14.1-20261208-0900", "2026-12-08T02:00:00Z", true),
      deployRecord("d2", "0.14.1-20261207-2325", "2026-12-07T17:10:00Z"),
      deployRecord("d1", "0.13.0-20261207-1500", "2026-12-07T08:00:00Z"),
      deployRecord("d0", "0.13.0-20261205-1200", "2026-12-05T05:00:00Z"),
    ];
    const fork = parseForkChangelog(JSON.stringify({
      entries: [
        deployedEntry(4, "live", "2026-12-08T01:30:00Z", "2026-12-08"),
        deployedEntry(3, "d2", "2026-12-07T16:25:00Z", "2026-12-07"),
        deployedEntry(2, "d1", "2026-12-07T06:00:00Z", "2026-12-07"),
        deployedEntry(1, "d0", "2026-12-05T04:00:00Z", "2026-12-05"),
      ],
      deploys,
    }));
    const upstream = [
      { version: "0.14.0", date: "2026-12-02", title: "Docs & keyboard", changes: [] },
      { version: "0.14.1", date: "2026-12-04", title: "Account deletion", changes: [] },
      { version: "0.13.0", date: "2026-11-28", title: "Earlier release", changes: [] },
      { version: "0.7.2", date: "2026-11-01", title: "Historical release", changes: [] },
    ];
    const snapshot = JSON.stringify(upstream);

    const merged = mergeChangelogReleases(upstream, fork);
    expect(merged.map((release) => [release.version, release.date])).toEqual([
      ["fork-2026-12-08", "2026-12-08"],
      ["0.14.1", "2026-12-08"],
      ["0.14.0", "2026-12-08"],
      ["fork-2026-12-07", "2026-12-07"],
      ["fork-2026-12-05", "2026-12-05"],
      ["0.13.0", "2026-11-28"],
      ["0.7.2", "2026-11-01"],
    ]);
    expect(merged.find((release) => release.version === "0.14.1")?.mergedAt).toBe("2026-12-07T17:10:00Z");
    expect(merged.find((release) => release.version === "0.14.0")?.mergedAt).toBe("2026-12-07T17:10:00Z");
    expect(JSON.stringify(upstream)).toBe(snapshot);

    // Same-day tie when the jump deploy is the only deploy on that ICT day: fork block still leads the day.
    const singleDayDeployFork = parseForkChangelog(JSON.stringify({
      entries: [
        deployedEntry(3, "live", "2026-12-07T16:25:00Z", "2026-12-07"),
        deployedEntry(2, "d1", "2026-12-07T06:00:00Z", "2026-12-07"),
      ],
      deploys: [
        deployRecord("d2", "0.14.1-20261207-2325", "2026-12-07T17:10:00Z", true),
        deployRecord("d1", "0.13.0-20261207-1500", "2026-12-07T08:00:00Z"),
      ],
    }));
    expect(mergeChangelogReleases(upstream, singleDayDeployFork).map((release) => release.version)).toEqual([
      "fork-2026-12-08",
      "0.14.1",
      "0.14.0",
      "fork-2026-12-07",
      "0.13.0",
      "0.7.2",
    ]);
  });

  it("preserves historical pre-baseline upstream dates instead of collapsing onto the oldest recorded deploy", () => {
    const fork = parseForkChangelog(JSON.stringify({
      entries: [
        deployedEntry(2, "live", "2026-11-10T03:00:00Z", "2026-11-10"),
        deployedEntry(1, "d0", "2026-11-04T00:30:00Z", "2026-11-04"),
      ],
      deploys: [
        deployRecord("d1", "0.8.0-20261110-1000", "2026-11-10T03:00:00Z", true),
        deployRecord("d0", "0.7.2-20261104-0800", "2026-11-04T01:00:00Z"),
      ],
    }));
    const upstream = [
      { version: "0.8.0", date: "2026-11-08", title: "Eight", changes: [] },
      { version: "0.7.2", date: "2026-11-01", title: "Baseline same version, earlier date", changes: [] },
      { version: "0.7.1", date: "2026-11-05", title: "Older semver kept as-is", changes: [] },
      { version: "0.1.0", date: "2026-05-01", title: "Initial", changes: [] },
    ];
    expect(mergeChangelogReleases(upstream, fork).map((release) => [release.version, release.date])).toEqual([
      ["fork-2026-11-10", "2026-11-10"],
      ["0.8.0", "2026-11-10"],
      ["0.7.1", "2026-11-05"],
      ["fork-2026-11-04", "2026-11-04"],
      ["0.7.2", "2026-11-01"],
      ["0.1.0", "2026-05-01"],
    ]);

    // When semver(V) === semver(oldestDeploy) and upstream date was after oldestDeploy, align to oldestDeploy.
    const lateBaseline = [{ version: "0.7.2", date: "2026-11-06", title: "Late baseline", changes: [] }];
    expect(mergeChangelogReleases(lateBaseline, fork).map((release) => [release.version, release.date])).toEqual([
      ["fork-2026-11-10", "2026-11-10"],
      ["fork-2026-11-04", "2026-11-04"],
      ["0.7.2", "2026-11-04"],
    ]);
  });

  it("keeps unshipped upstream entries above Live and falls back cleanly when deploys are missing or non-semver", () => {
    const upstream = [
      { version: "0.15.0", date: "2026-12-20", title: "Future upstream", changes: [] },
      { version: "0.14.1", date: "2026-12-04", title: "Current upstream", changes: [] },
      { version: "0.14.0", date: "2026-12-02", title: "Previous upstream", changes: [] },
    ];
    const withDeploys = parseForkChangelog(JSON.stringify({
      entries: [
        deployedEntry(2, "live", "2026-12-07T17:10:00Z", "2026-12-08"),
        deployedEntry(1, "d0", "2026-12-07T08:00:00Z", "2026-12-07"),
      ],
      deploys: [
        deployRecord("d1", "0.14.1-20261208-0010", "2026-12-07T17:10:00Z", true),
        deployRecord("d0", "0.13.0-20261207-1500", "2026-12-07T08:00:00Z"),
      ],
    }));
    expect(mergeChangelogReleases(upstream, withDeploys).map((release) => [release.version, release.date])).toEqual([
      ["0.15.0", "2026-12-20"],
      ["fork-2026-12-08", "2026-12-08"],
      ["0.14.1", "2026-12-08"],
      ["0.14.0", "2026-12-08"],
      ["fork-2026-12-07", "2026-12-07"],
    ]);

    // Missing, unavailable, empty, or SHA-only deploys leave upstream dates untouched.
    for (const fallbackFork of [
      unavailableFork,
      parseForkChangelog('{"entries":[]}'),
      parseForkChangelog(JSON.stringify({ entries: [entry(1, "2026-12-07T08:00:00Z")].map((e) => ({ ...e, date: "2026-12-07" })) })),
      parseForkChangelog(JSON.stringify({
        entries: [deployedEntry(1, "live", "2026-12-07T08:00:00Z", "2026-12-07")],
        deploys: [deployRecord("d0", "98fea19", "2026-12-07T08:00:00Z", true)],
      })),
      {
        status: "populated" as const,
        releases: [{
          version: "fork-2026-12-07",
          date: "2026-12-07",
          title: "Fork",
          changes: [],
          deploys: [{
            sha: "d0",
            version: "0.14.1-20261208-0010",
            deployedAt: "invalid-timestamp",
            hiddenCount: 0,
            rank: 0,
            live: true,
            features: [],
            improvements: [],
            fixes: [],
            changeKeys: { features: [], improvements: [], fixes: [] },
          }],
        }],
      },
    ]) {
      const mergedFallback = mergeChangelogReleases(upstream, fallbackFork);
      expect(mergedFallback.filter((r) => !r.version.startsWith("fork-")).map((r) => [r.version, r.date])).toEqual([
        ["0.15.0", "2026-12-20"],
        ["0.14.1", "2026-12-04"],
        ["0.14.0", "2026-12-02"],
      ]);
    }
  });
});
