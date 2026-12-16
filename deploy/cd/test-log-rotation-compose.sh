#!/usr/bin/env bash
set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

fail() { echo "test-log-rotation-compose: $*" >&2; exit 1; }

render_router() {
  env -i HOME="$HOME" PATH="$PATH" ROUTER_NGINX_IMAGE=synthetic-registry/nginx:1.27-alpine \
    docker compose --env-file /dev/null -f deploy/cd/router/docker-compose.router.yml config --format json
}

render_ab() {
  env -i HOME="$HOME" PATH="$PATH" JWT_SECRET=synthetic-jwt-secret \
    MULTICA_BACKEND_IMAGE=synthetic-registry/backend MULTICA_WEB_IMAGE=synthetic-registry/frontend \
    MULTICA_IMAGE_TAG=che10955-test \
    docker compose --env-file /dev/null -f docker-compose.selfhost.yml \
      -f deploy/cd/docker-compose.ab.yml config --format json
}

check_router() {
  render_router | node -e '
    const assert = require("node:assert/strict");
    const model = JSON.parse(require("node:fs").readFileSync(0, "utf8"));
    assert.deepEqual(Object.keys(model.services), ["router"]);
    const router = model.services.router;
    assert.equal(router.image, "synthetic-registry/nginx:1.27-alpine");
    assert.equal(router.container_name, "multica-ab-router");
    assert.equal(router.network_mode, "host");
    assert.equal(router.logging?.driver, "json-file", "router must use bounded json-file logging");
    assert.deepEqual(router.logging.options, { "max-size": "10m", "max-file": "3" });
    assert.equal(router.ports, undefined, "router must keep host networking without published ports");
    assert.deepEqual(router.volumes.map(({ target, read_only }) => [target, read_only]), [
      ["/etc/nginx/nginx.conf", true],
      ["/etc/nginx/router-state", true],
    ]);
    assert.deepEqual(router.healthcheck.test, ["CMD", "nginx", "-t"]);
  ' || fail "router render changed logging or router topology"
}

check_ab() {
  render_ab | node -e '
    const assert = require("node:assert/strict");
    const model = JSON.parse(require("node:fs").readFileSync(0, "utf8"));
    const services = model.services;
    const logPolicy = { "max-size": "10m", "max-file": "3" };
    const expectLogPolicy = (name) => {
      assert.equal(services[name]?.logging?.driver, "json-file", `${name} must use bounded json-file logging`);
      assert.deepEqual(services[name].logging.options, logPolicy, `${name} rotation options`);
    };
    for (const name of ["backend", "frontend", "backend-blue", "frontend-blue", "backend-green", "frontend-green"]) {
      expectLogPolicy(name);
    }

    assert.equal(services.backend.image, "synthetic-registry/backend:che10955-test");
    assert.equal(services.frontend.image, "synthetic-registry/frontend:che10955-test");
    for (const name of ["backend-blue", "backend-green"]) {
      assert.equal(services[name].image, services.backend.image);
      const upload = services[name].volumes.find((volume) => volume.target === "/app/data/uploads");
      assert.equal(upload?.type, "volume");
      assert.equal(upload.source, "backend_uploads");
    }
    assert.equal(services.backend.volumes.find((volume) => volume.target === "/app/data/uploads")?.source, "backend_uploads");
    assert.equal(services.postgres.image, "pgvector/pgvector:pg17");
    assert.equal(services.postgres.volumes.find((volume) => volume.target === "/var/lib/postgresql/data")?.source, "pgdata");

    const published = (service, target) => service.ports.map((port) => [port.host_ip, port.published, port.target]);
    assert.deepEqual(published(services.backend, 8080), [["127.0.0.1", "8080", 8080]]);
    assert.deepEqual(published(services.frontend, 3000), [["127.0.0.1", "3000", 3000]]);
    assert.deepEqual(published(services["backend-blue"], 8080), [["127.0.0.1", "18081", 8080]]);
    assert.deepEqual(published(services["backend-green"], 8080), [["127.0.0.1", "18082", 8080]]);
    assert.deepEqual(published(services["frontend-blue"], 3000), [["127.0.0.1", "13001", 3000]]);
    assert.deepEqual(published(services["frontend-green"], 3000), [["127.0.0.1", "13002", 3000]]);
    assert.equal(services["frontend-blue"].environment.REMOTE_API_URL, "http://backend-blue:8080");
    assert.equal(services["frontend-green"].environment.REMOTE_API_URL, "http://backend-green:8080");
    // CHE-12839: `compose start` follows depends_on, so a slot must never depend on the
    // base (pre-A/B) backend/frontend, which would resurrect them on a recovery start.
    for (const colour of ["blue", "green"]) {
      assert.deepEqual(Object.keys(services[`frontend-${colour}`].depends_on ?? {}), [`backend-${colour}`],
        `frontend-${colour} must depend only on backend-${colour}`);
      for (const dep of Object.keys(services[`backend-${colour}`].depends_on ?? {})) {
        assert.ok(!["backend", "frontend"].includes(dep), `backend-${colour} must not depend on base ${dep}`);
      }
    }
    assert.deepEqual(Object.keys(services.frontend.depends_on ?? {}), ["backend"], "base frontend is left unchanged");
    assert.deepEqual(Object.keys(services).filter((name) => /^(backend|frontend)-(blue|green)$/.test(name)).sort(), [
      "backend-blue", "backend-green", "frontend-blue", "frontend-green",
    ]);
  ' || fail "A/B render changed log policy, images, mounts, ports, or slot mapping, or depends_on edges"
}

check_router
check_ab
echo "test-log-rotation-compose: ok"
