// @vitest-environment node
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { describe, it, expect } from "vitest";
import { decideVersionAction, type VersionCheckHealth } from "./version-decision";

// The /health payload of a supervised Linux daemon after a worker asked for a
// reload: the supervisor process is unchanged, a new worker is active and the
// old one drains its task. This file mirrors
// server/internal/daemon/supervisor/testdata/supervisor-health-after-reload.json,
// which the Go test TestShutdownAfterWorkerReloadDrainsBothGenerations checks
// against a live payload (a test may only read files its own CI group selects).
// Change both together.
const afterReload = JSON.parse(
  readFileSync(join(__dirname, "__fixtures__", "supervisor-health-after-reload.json"), "utf8"),
) as VersionCheckHealth & { generations: { role: string }[]; pid: number; supervisor_mode: boolean };

describe("supervised daemon /health after a worker reload", () => {
  it("still reads as one running daemon with additive generation fields", () => {
    expect(afterReload.status).toBe("running");
    expect(afterReload.supervisor_mode).toBe(true);
    expect(afterReload.generations.map((g) => g.role).sort()).toEqual(["active", "drainer"]);
  });

  it("keeps the version decision it made before the reload", () => {
    // cli_version stays the supervisor's own. The reload moves workers, not the
    // supervisor, so the existing cold-restart path stays the way Desktop
    // brings a daemon to its bundled CLI.
    expect(decideVersionAction("0.3.7", afterReload)).toBe("ok");
    // Both generations' tasks count: Desktop defers a restart while either runs.
    expect(afterReload.active_task_count).toBe(2);
    expect(decideVersionAction("0.3.8", afterReload)).toBe("defer");
    expect(decideVersionAction("0.3.8", { ...afterReload, active_task_count: 0 })).toBe("restart");
  });
});
