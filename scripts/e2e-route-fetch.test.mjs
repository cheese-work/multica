import assert from "node:assert/strict";
import { createServer } from "node:http";
import { spawn } from "node:child_process";
import test from "node:test";

// CHE-12991: serveOverHttps proxies every page request with Playwright's route.fetch, which does not
// retry. Next.js closes an idle keep-alive socket mid-burst and the call rejects with `socket hang
// up`. This test serves an upstream that destroys the first sockets, and requires fetchUpstream to
// get the response anyway, to pass real HTTP errors through, and not to retry a POST.
//
// The module is TypeScript: run the scenario in a child Node with type stripping, as
// e2e-warmup-timeout.test.mjs does. The parent event loop stays free to serve the upstream.
const MODULE = new URL("../e2e/route-fetch.ts", import.meta.url).href;

function runScenario(code) {
  return new Promise((resolve) => {
    const p = spawn(process.execPath, ["--experimental-strip-types", "--no-warnings", "--input-type=module", "-e", code], { stdio: ["ignore", "pipe", "pipe"] });
    let out = "";
    let err = "";
    p.stdout.on("data", (d) => (out += d));
    p.stderr.on("data", (d) => (err += d));
    const killer = setTimeout(() => p.kill("SIGKILL"), 15000);
    p.on("close", (status, signal) => { clearTimeout(killer); resolve({ status, signal, out: out.trim(), err }); });
  });
}

async function upstream(handler) {
  const hits = { count: 0 };
  const server = createServer((req, res) => handler(++hits.count, req, res));
  await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
  return { hits, port: server.address().port, close: () => server.closeAllConnections() || server.close() };
}

// A stand-in for Playwright's Route whose fetch() is a real HTTP request to the upstream.
const FAKE_ROUTE = `
  import http from "node:http";
  import { fetchUpstream } from ${JSON.stringify(MODULE)};
  const makeRoute = (method, port) => ({
    request: () => ({ method: () => method }),
    fetch: () => new Promise((resolve, reject) => {
      const req = http.request({ host: "127.0.0.1", port, method, path: "/chunk.js", agent: false }, (res) => {
        let body = "";
        res.on("data", (d) => (body += d));
        res.on("end", () => resolve({ status: res.statusCode, body }));
      });
      req.on("error", reject);
      req.end();
    }),
  });
`;

test("a GET survives upstream sockets that hang up", async () => {
  const up = await upstream((n, req, res) => (n <= 2 ? req.socket.destroy() : res.end("ok")));
  const r = await runScenario(`${FAKE_ROUTE}
    const res = await fetchUpstream(makeRoute("GET", ${up.port}), undefined, 5);
    console.log(JSON.stringify(res));`);
  up.close();
  assert.equal(r.status, 0, r.err);
  assert.deepEqual(JSON.parse(r.out), { status: 200, body: "ok" });
  assert.equal(up.hits.count, 3);
});

test("a real HTTP 500 is returned, not retried", async () => {
  const up = await upstream((n, req, res) => { res.statusCode = 500; res.end("boom"); });
  const r = await runScenario(`${FAKE_ROUTE}
    const res = await fetchUpstream(makeRoute("GET", ${up.port}), undefined, 5);
    console.log(JSON.stringify(res));`);
  up.close();
  assert.equal(r.status, 0, r.err);
  assert.deepEqual(JSON.parse(r.out), { status: 500, body: "boom" });
  assert.equal(up.hits.count, 1);
});

test("a POST is sent once even when the socket hangs up", async () => {
  const up = await upstream((n, req) => req.socket.destroy());
  const r = await runScenario(`${FAKE_ROUTE}
    try { await fetchUpstream(makeRoute("POST", ${up.port}), undefined, 5); console.log("resolved"); }
    catch (e) { console.log("rejected: " + e.message); }`);
  up.close();
  assert.equal(r.status, 0, r.err);
  assert.match(r.out, /^rejected: socket hang up/);
  assert.equal(up.hits.count, 1);
});

test("a GET that never recovers gives up after the attempt limit", async () => {
  const up = await upstream((n, req) => req.socket.destroy());
  const r = await runScenario(`${FAKE_ROUTE}
    try { await fetchUpstream(makeRoute("GET", ${up.port}), undefined, 5); console.log("resolved"); }
    catch (e) { console.log("rejected: " + e.message); }`);
  up.close();
  assert.equal(r.status, 0, r.err);
  assert.match(r.out, /^rejected: socket hang up/);
  assert.equal(up.hits.count, 4);
});

test("ignoreClosedTarget drops a closed page and rethrows every other error, closed-connection errors included", async () => {
  const r = await runScenario(`
    import { ignoreClosedTarget } from ${JSON.stringify(MODULE)};
    await ignoreClosedTarget(async () => { throw new Error("route.fetch: Target page, context or browser has been closed"); });
    for (const text of ["assertion failed", "route.fetch: upstream connection has been closed unexpectedly"]) {
      try { await ignoreClosedTarget(async () => { throw new Error(text); }); console.log("swallowed: " + text); }
      catch (e) { console.log("rethrown: " + e.message); }
    }`);
  assert.equal(r.status, 0, r.err);
  assert.deepEqual(r.out.split("\n"), ["rethrown: assertion failed", "rethrown: route.fetch: upstream connection has been closed unexpectedly"]);
});
