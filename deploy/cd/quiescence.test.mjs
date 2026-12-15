// Unit tests for the passive preflight's handling of advisory locks (CHE-7008).
import test from "node:test";
import assert from "node:assert/strict";
import {
  evaluatePassivePreflight,
  advisoryLockHolderKeys,
  runPassivePreflight,
  evaluateFinalGate,
  runLaunchGate,
} from "./quiescence.mjs";

const NOW = Date.parse("2026-11-17T15:50:35Z");

function activity(pid, overrides = {}) {
  return {
    pid, backendStart: "2026-11-17 15:00:00+00", datname: "multica", usename: "multica",
    backendType: "client backend", xactStart: new Date(NOW - 50).toISOString(),
    state: "active", backendXid: null, backendXmin: null, waitEventType: null, waitEvent: null,
    query: "SELECT pg_advisory_xact_lock(1)", applicationName: "server", ...overrides,
  };
}
const lock = (pid) => ({ pid, datname: "multica", mode: "ExclusiveLock", detail: "advisory::true" });
function state(pids, activityOverrides = {}) {
  return {
    ok: true, observedAtMs: NOW, observationEndMs: NOW,
    activity: pids.map((p) => activity(p, activityOverrides)),
    locks: pids.map(lock), prepared: [], createIndex: [],
  };
}

test("a holder that persists across the whole window denies with diagnostic evidence", () => {
  const s = state(["10"]);
  const r = evaluatePassivePreflight(s, { persistentHolderKeys: advisoryLockHolderKeys(s) });
  assert.equal(r.admit, false);
  assert.equal(r.reason, "a foreign advisory-lock holder is present");
  const h = r.evidence.advisoryLockHolders[0];
  assert.equal(h.pid, "10");
  assert.equal(h.state, "active");
  assert.ok(h.xactStart && h.backendStart && h.applicationName && h.backendType);
  assert.equal(h.query, "SELECT pg_advisory_xact_lock(1)");
});

test("evidence truncates the query to 120 characters", () => {
  const s = state(["10"], { query: "x".repeat(500) });
  const r = evaluatePassivePreflight(s, { persistentHolderKeys: advisoryLockHolderKeys(s) });
  assert.equal(r.evidence.advisoryLockHolders[0].query.length, 120);
});

test("a holder missing from the persistent set is transient and admits", () => {
  const s = state(["10"]);
  const r = evaluatePassivePreflight(s, { persistentHolderKeys: new Set() });
  assert.equal(r.admit, true);
});

test("runPassivePreflight admits when a short xact-lock holder is gone on re-sample", () => {
  const samples = [state(["10"]), state([])];
  let t = NOW;
  const r = runPassivePreflight({
    observe: () => samples.shift(), now: () => t, sleep: (ms) => { t += ms; },
  });
  assert.equal(r.admit, true);
});

test("runPassivePreflight admits when each sample sees a different transient holder", () => {
  const samples = [state(["10"]), state(["11"]), state([])];
  let t = NOW;
  const r = runPassivePreflight({ observe: () => samples.shift(), now: () => t, sleep: (ms) => { t += ms; } });
  assert.equal(r.admit, true);
});

test("runPassivePreflight denies a holder still present after the 15s threshold", () => {
  let t = NOW;
  const r = runPassivePreflight({
    observe: () => ({ ...state(["10"], { xactStart: null, state: "idle" }), observedAtMs: t }),
    now: () => t, sleep: (ms) => { t += ms; },
  });
  assert.equal(r.admit, false);
  assert.equal(r.reason, "a foreign advisory-lock holder is present");
  assert.ok(t - NOW >= 15000);
});

test("a same-pid holder with a different backend_start is a different holder", () => {
  const a = state(["10"]);
  const b = state(["10"], { backendStart: "2026-11-17 15:50:36+00" });
  const r = evaluatePassivePreflight(b, { persistentHolderKeys: advisoryLockHolderKeys(a) });
  assert.equal(r.admit, true);
});

test("runPassivePreflight denies persistent holder B that replaces transient holder A", () => {
  let t = NOW;
  const r = runPassivePreflight({
    observe: () => {
      // A (pid 10) is gone after the first sample; idle session holder B (pid 11) stays.
      const pid = t === NOW ? "10" : "11";
      return { ...state([pid], { xactStart: null, state: "idle" }), observedAtMs: t };
    },
    now: () => t, sleep: (ms) => { t += ms; },
  });
  assert.equal(r.admit, false);
  assert.equal(r.reason, "a foreign advisory-lock holder is present");
  assert.equal(r.evidence.advisoryLockHolders[0].pid, "11");
});

test("runPassivePreflight denies when new transient holders keep appearing past the window", () => {
  let t = NOW;
  let n = 0;
  const r = runPassivePreflight({
    observe: () => ({ ...state([String(100 + n++)], { xactStart: null, state: "idle" }), observedAtMs: t }),
    now: () => t, sleep: (ms) => { t += ms; },
  });
  assert.equal(r.admit, false);
  assert.equal(r.reason, "a foreign advisory-lock holder is present");
});

// CHE-7425: Postgres parallel workers belong to a normal query that went
// parallel on the still-serving slot. They are short-lived and take the same
// transient-holder rule as advisory locks.
function stateWithWorkers(pids, overrides = {}) {
  return {
    ok: true, observedAtMs: NOW, observationEndMs: NOW,
    activity: pids.map((p) => activity(p, {
      backendType: "parallel worker", state: "", query: "", applicationName: "", ...overrides,
    })),
    locks: [], prepared: [], createIndex: [],
  };
}

test("a parallel worker missing from the persistent set is transient and admits", () => {
  const r = evaluatePassivePreflight(stateWithWorkers(["20", "21"]), { persistentHolderKeys: new Set() });
  assert.equal(r.admit, true);
});

test("without a persistent set a parallel worker still denies (fail closed)", () => {
  const r = evaluatePassivePreflight(stateWithWorkers(["20"]));
  assert.equal(r.admit, false);
  assert.equal(r.reason, "unknown/unfenceable consumer backend type present");
});

test("runPassivePreflight admits when parallel workers are gone on re-sample", () => {
  const samples = [stateWithWorkers(["20", "21"]), state([])];
  let t = NOW;
  const r = runPassivePreflight({ observe: () => samples.shift(), now: () => t, sleep: (ms) => { t += ms; } });
  assert.equal(r.admit, true);
});

test("runPassivePreflight denies a parallel worker still present after the 15s threshold", () => {
  let t = NOW;
  const r = runPassivePreflight({
    observe: () => ({ ...stateWithWorkers(["20"], { xactStart: null }), observedAtMs: t }),
    now: () => t, sleep: (ms) => { t += ms; },
  });
  assert.equal(r.admit, false);
  assert.equal(r.reason, "unknown/unfenceable consumer backend type present");
  assert.ok(t - NOW >= 15000);
});

test("runPassivePreflight denies a persistent unknown backend type that replaces a transient worker", () => {
  let t = NOW;
  const r = runPassivePreflight({
    observe: () => {
      const s = t === NOW ? stateWithWorkers(["20"]) : stateWithWorkers(["30"], { backendType: "logical replication launcher", xactStart: null });
      return { ...s, observedAtMs: t };
    },
    now: () => t, sleep: (ms) => { t += ms; },
  });
  assert.equal(r.admit, false);
  assert.equal(r.evidence.unknownBackendTypes[0].pid, "30");
});

test("unknown backend evidence keeps the CHE-7008 diagnostic fields and truncates the query", () => {
  const s = stateWithWorkers(["20"], { query: "x".repeat(500) });
  const r = evaluatePassivePreflight(s, { persistentHolderKeys: new Set(["20|2026-11-17 15:00:00+00"]) });
  const h = r.evidence.unknownBackendTypes[0];
  assert.equal(h.backendType, "parallel worker");
  assert.ok(h.backendStart && h.xactStart);
  assert.equal(h.state, "");
  assert.equal(h.query.length, 120);
});

test("a same-pid parallel worker with a different backend_start is a different holder", () => {
  const a = stateWithWorkers(["20"]);
  const b = stateWithWorkers(["20"], { backendStart: "2026-11-17 15:50:36+00" });
  const r = evaluatePassivePreflight(b, { persistentHolderKeys: new Set(["20|" + a.activity[0].backendStart]) });
  assert.equal(r.admit, true);
});

test("the final gate still denies a parallel worker", () => {
  const r = evaluateFinalGate(stateWithWorkers(["20"]));
  assert.equal(r.admit, false);
});

// CHE-9367 (CHE-9223 S1): a failed observation is not contention. The deploy
// workflow turns `deferred_contention` into exit 75 and a marker step, so an
// unreadable database must not carry that label.
test("a failed observation returns observation_failed, never deferred_contention", () => {
  const r = evaluatePassivePreflight({ ok: false, reason: "psql timed out" });
  assert.equal(r.admit, false);
  assert.equal(r.decision, "observation_failed");
  assert.match(r.reason, /observation failed: psql timed out/);
});

test("every contention denial keeps the deferred_contention decision", () => {
  const old = evaluatePassivePreflight(state([1], { xactStart: new Date(NOW - 20000).toISOString() }));
  assert.equal(old.decision, "deferred_contention");
  assert.match(old.reason, /age threshold/);

  const prepared = evaluatePassivePreflight({ ...state([]), prepared: [{ gid: "x" }] });
  assert.equal(prepared.decision, "deferred_contention");
  assert.match(prepared.reason, /prepared transaction/);

  const advisory = evaluatePassivePreflight(state([1]));
  assert.equal(advisory.decision, "deferred_contention");
  assert.match(advisory.reason, /advisory-lock holder/);

  const unknown = evaluatePassivePreflight(stateWithWorkers(["20"]));
  assert.equal(unknown.decision, "deferred_contention");
  assert.match(unknown.reason, /unknown\/unfenceable consumer backend type/);

  const index = evaluatePassivePreflight({ ...state([]), createIndex: [{ pid: 9 }] });
  assert.equal(index.decision, "deferred_contention");
  assert.match(index.reason, /concurrent index build/);

  const admitted = evaluatePassivePreflight(state([]));
  assert.equal(admitted.admit, true);
  assert.equal(admitted.decision, "preflight_admitted");
});

// CHE-13038: PostgreSQL's own autovacuum workers cannot be drained with the
// application colour. A routine worker (and its ShareUpdateExclusiveLock) must
// not deny the final gate; a wraparound worker must deny both gates; a client
// backend can never borrow the exemption by name.
const AV_ANALYZE_QUERY = "autovacuum: ANALYZE public.github_pull_request_check_run";
const avWorker = (pid, overrides = {}) => activity(pid, {
  backendType: "autovacuum worker", usename: "", applicationName: "", state: "active",
  backendXmin: "270888078", query: AV_ANALYZE_QUERY, ...overrides,
});
const avLock = (pid) => ({ pid, datname: "multica", mode: "ShareUpdateExclusiveLock", detail: "relation:16543:true" });
const avState = (rows, locks = []) => ({
  ok: true, observedAtMs: NOW, observationEndMs: NOW, activity: rows, locks, prepared: [], createIndex: [],
});

test("CHE-13038 the final gate admits a routine autovacuum ANALYZE with its ShareUpdateExclusiveLock", () => {
  const r = evaluateFinalGate(avState([avWorker("1514164")], [avLock("1514164")]));
  assert.equal(r.admit, true);
  assert.equal(r.decision, "final_gate_admitted");
});

test("CHE-13038 the final gate admits a routine autovacuum VACUUM", () => {
  const r = evaluateFinalGate(avState([avWorker("7", { query: "autovacuum: VACUUM public.issues" })], [avLock("7")]));
  assert.equal(r.admit, true);
});

test("CHE-13038 the final gate still denies a wraparound autovacuum", () => {
  const r = evaluateFinalGate(avState(
    [avWorker("7", { query: "autovacuum: VACUUM public.issues (to prevent wraparound)" })], [avLock("7")],
  ));
  assert.equal(r.admit, false);
  assert.equal(r.decision, "final_gate_denied");
});

test("CHE-13038 a wraparound autovacuum with no xact, xmin or lock still denies as an unfenced session", () => {
  const r = evaluateFinalGate(avState([avWorker("7", {
    xactStart: null, backendXmin: null, query: "autovacuum: VACUUM public.issues (to prevent wraparound)",
  })]));
  assert.equal(r.admit, false);
  assert.match(r.reason, /unfenced foreign session/);
});

test("CHE-13038 a client backend never borrows the autovacuum exemption by name or query", () => {
  for (const overrides of [
    { applicationName: "autovacuum" },
    { query: AV_ANALYZE_QUERY },
    { applicationName: "autovacuum worker", query: AV_ANALYZE_QUERY, usename: "" },
  ]) {
    const r = evaluateFinalGate(avState([activity("9", { backendXmin: "1", ...overrides })], [avLock("9")]));
    assert.equal(r.admit, false, JSON.stringify(overrides));
    assert.equal(r.decision, "final_gate_denied");
  }
});

test("CHE-13038 a lock held by a pid that is not a routine autovacuum worker still denies", () => {
  const r = evaluateFinalGate(avState([avWorker("1514164")], [avLock("1514164"), avLock("4242")]));
  assert.equal(r.admit, false);
  assert.equal(r.reason, "unaccounted conflicting session-level lock present");
  assert.deepEqual(r.evidence.unaccountedLocks.map((l) => l.pid), ["4242"]);
});

test("CHE-13038 a routine autovacuum does not hide a foreign client transaction", () => {
  const r = evaluateFinalGate(avState([avWorker("1514164"), activity("9")], [avLock("1514164")]));
  assert.equal(r.admit, false);
  assert.deepEqual(r.evidence.openTransactionsOrSnapshots.map((row) => row.pid), ["9"]);
});

test("CHE-13038 an autovacuum worker still holding an advisory lock denies the final gate", () => {
  const r = evaluateFinalGate(avState([avWorker("7")], [lock("7")]));
  assert.equal(r.admit, false);
  assert.equal(r.reason, "a foreign advisory-lock holder is present");
});

test("CHE-13038 preflight admits a routine autovacuum worker", () => {
  const r = evaluatePassivePreflight(avState([avWorker("1514164")], [avLock("1514164")]));
  assert.equal(r.admit, true);
  assert.equal(r.decision, "preflight_admitted");
});

test("CHE-13038 preflight denies a wraparound autovacuum as deferred_contention, even after the re-sample window", () => {
  const wrap = (t) => ({
    ...avState([avWorker("7", { xactStart: null, query: "autovacuum: VACUUM public.issues (to prevent wraparound)" })]), observedAtMs: t,
  });
  const direct = evaluatePassivePreflight(wrap(NOW));
  assert.equal(direct.admit, false);
  assert.equal(direct.decision, "deferred_contention");
  assert.match(direct.reason, /wraparound autovacuum/);

  let t = NOW;
  const r = runPassivePreflight({ observe: () => wrap(t), now: () => t, sleep: (ms) => { t += ms; } });
  assert.equal(r.admit, false);
  assert.equal(r.decision, "deferred_contention");
});

test("CHE-13038 captured CD run 49476174567 state: preflight admits and final gate now admits", () => {
  const s = avState([avWorker("1514164", {
    backendStart: "2026-12-15 06:07:39.357103+00", xactStart: "2026-12-15 06:07:41.28988+00",
  })], [avLock("1514164")]);
  assert.equal(evaluatePassivePreflight(s).admit, true);
  assert.equal(evaluateFinalGate(s).admit, true);
});

// CHE-13038 review round 1: the migrator launch gate runs with the exemption
// off, because a routine worker's snapshot and ShareUpdateExclusiveLock can
// stall a CREATE INDEX CONCURRENTLY past the supervisor's 1s limits.
test("CHE-13038 strictAutovacuum denies a routine autovacuum ANALYZE with its lock", () => {
  const s = avState([avWorker("1514164")], [avLock("1514164")]);
  assert.equal(evaluateFinalGate(s).admit, true);
  const r = evaluateFinalGate(s, { strictAutovacuum: true });
  assert.equal(r.admit, false);
  assert.equal(r.decision, "final_gate_denied");
});

test("CHE-13038 strictAutovacuum denies an idle routine worker as an unfenced session", () => {
  const s = avState([avWorker("7", { xactStart: null, backendXmin: null })]);
  assert.equal(evaluateFinalGate(s).admit, true);
  const r = evaluateFinalGate(s, { strictAutovacuum: true });
  assert.equal(r.admit, false);
  assert.match(r.reason, /unfenced foreign session/);
});

test("CHE-13038 strictAutovacuum admits once the worker is gone", () => {
  assert.equal(evaluateFinalGate(avState([]), { strictAutovacuum: true }).admit, true);
});

test("CHE-13038 a fenced migrator session alongside a routine worker admits normally and denies strictly", () => {
  const s = avState([activity("50", { xactStart: new Date(NOW - 50).toISOString() }), avWorker("7")], [avLock("7"), avLock("50")]);
  assert.equal(evaluateFinalGate(s, { fencedPids: ["50"] }).admit, true);
  assert.equal(evaluateFinalGate(s, { fencedPids: ["50"], strictAutovacuum: true }).admit, false);
});

// CHE-13038 review round 2: runLaunchGate owns the bounded launch wait.
function launchHarness(samples, { stepMs = 0 } = {}) {
  let t = NOW;
  const seen = [];
  const r = (waitMs) => runLaunchGate({
    waitMs,
    observe: (remainingMs) => {
      seen.push(remainingMs);
      t += stepMs;
      return samples.length > 1 ? samples.shift() : samples[0];
    },
    now: () => t, sleep: (ms) => { t += ms; },
  });
  return { run: r, seen, elapsed: () => t - NOW };
}
const avBusy = () => avState([avWorker("7")], [avLock("7")]);

test("CHE-13038 launch gate admits when a routine worker finishes within the wait", () => {
  const h = launchHarness([avBusy(), avBusy(), avState([])]);
  const r = h.run(4000);
  assert.equal(r.admit, true);
  assert.equal(h.elapsed(), 500);
});

test("CHE-13038 launch gate denies without launching when a routine worker persists, within the wait", () => {
  const h = launchHarness([avBusy()]);
  const r = h.run(4000);
  assert.equal(r.admit, false);
  assert.equal(r.decision, "final_gate_denied");
  assert.match(r.reason, /routine autovacuum worker still present within the 4000ms launch wait/);
  assert.ok(h.elapsed() <= 4000, `waited ${h.elapsed()}ms`);
  assert.ok(h.seen.every((ms) => ms <= 4000), "every probe is bounded by the wait deadline");
});

test("CHE-13038 launch gate bounds each probe by what remains of the deadline", () => {
  const h = launchHarness([avBusy()], { stepMs: 100 });
  h.run(1000);
  for (let i = 1; i < h.seen.length; i++) assert.ok(h.seen[i] < h.seen[i - 1]);
});

test("CHE-13038 launch gate rejects a clean sample that finished after the deadline", () => {
  const h = launchHarness([avBusy(), avState([])], { stepMs: 3000 });
  const r = h.run(4000);
  assert.equal(r.admit, false);
  assert.match(r.reason, /finished after its 4000ms wait deadline/);
});

test("CHE-13038 launch gate never retries a failed observation into an admission", () => {
  const h = launchHarness([{ ok: false, reason: "psql timed out" }, avState([])]);
  const r = h.run(4000);
  assert.equal(r.admit, false);
  assert.match(r.reason, /observation failed/);
  assert.equal(h.elapsed(), 0);
});

test("CHE-13038 launch gate denies at once on non-autovacuum contention", () => {
  const h = launchHarness([avState([avWorker("7"), activity("9")], [avLock("7")]), avState([])]);
  const r = h.run(4000);
  assert.equal(r.admit, false);
  assert.deepEqual(r.evidence.openTransactionsOrSnapshots.map((row) => row.pid), ["9"]);
  assert.equal(h.elapsed(), 0);
});

test("CHE-13038 launch gate denies a wraparound worker at once", () => {
  const wrap = avState([avWorker("7", { query: "autovacuum: VACUUM public.issues (to prevent wraparound)" })], [avLock("7")]);
  const h = launchHarness([wrap, avState([])]);
  assert.equal(h.run(4000).admit, false);
  assert.equal(h.elapsed(), 0);
});

test("CHE-13038 launch gate with a zero wait probes once, strictly", () => {
  const h = launchHarness([avBusy()]);
  assert.equal(h.run(0).admit, false);
  assert.equal(h.seen.length, 1);
});

test("CHE-13038 launch gate with a zero wait admits a clean first sample", () => {
  const h = launchHarness([avState([])], { stepMs: 50 });
  assert.equal(h.run(0).admit, true);
});
