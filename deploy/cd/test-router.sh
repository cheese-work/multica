#!/usr/bin/env bash
set -euo pipefail

# Behavioral test for router.sh (CHE-397 unit 2): render -> validate ->
# atomic activate -> reload -> revert, plus the negative controls the issue
# requires (invalid router configuration must genuinely fail).
#
# Uses the real nginx:1.27-alpine image for `nginx -t` (via Docker) so
# validation behavior matches production exactly, but never starts a real
# long-running router container — ROUTER_RELOAD_CMD substitutes a no-op or
# a scripted failure for the reload step, which is the only part of
# router.sh that would otherwise need one.

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

if ! grep -q 'log_format search_privacy' deploy/cd/router/nginx.conf.template; then
  echo "router must use a path-only log format without query text or referrer" >&2
  exit 1
fi
if [ "$(grep -c 'access_log .* search_privacy;' deploy/cd/router/nginx.conf.template)" != 2 ]; then
  echo "both router server blocks must use the privacy-safe log format" >&2
  exit 1
fi

# CHE-12509 D1: MCP/OAuth routes stay denied in both server blocks until
# their hardening ships, and the deny must cover workspace-qualified MCP paths
# and OpenID metadata. Four header sites: the catch-all deny in each server
# block plus the Host-pin mismatch deny of the CHE-13307 Tailscale lift in each
# (behavior is covered by test-router-tailscale-mcp.sh).
if [ "$(grep -c 'X-Multica-Containment "mcp-oauth-denied" always;' deploy/cd/router/nginx.conf.template)" != 4 ]; then
  echo "both router server blocks must deny MCP/OAuth routes (CHE-12509 D1)" >&2
  exit 1
fi
if [ "$(grep -cF 'w/[^/]+/mcp|api/w/[^/]+/mcp|oauth(?:/|$)|\.well-known/(?:oauth|openid-configuration)' deploy/cd/router/nginx.conf.template)" != 2 ]; then
  echo "router MCP/OAuth deny must cover workspace MCP paths and OpenID metadata" >&2
  exit 1
fi

if ! command -v docker >/dev/null 2>&1; then
  echo "docker not available; skipping test-router.sh (nginx -t validation requires it)" >&2
  exit 0
fi

work_dir="$(mktemp -d)"
router_container=""
cleanup() {
  if [[ -n "$router_container" ]]; then
    docker rm -f "$router_container" >/dev/null 2>&1 || true
  fi
  rm -rf "$work_dir"
}
trap cleanup EXIT

# router.sh has no port fallback (CHE-773): callers pass the ports Compose
# publishes. These mirror docker-compose.ab.yml's defaults.
export BACKEND_BLUE_PORT=18081 BACKEND_GREEN_PORT=18082 FRONTEND_BLUE_PORT=13001 FRONTEND_GREEN_PORT=13002

privacy_config="$work_dir/router-privacy.conf"
{
  printf 'error_log /tmp/router-error.log info;\n'
  cat deploy/cd/router/nginx.conf.template
} | sed \
  -e "s/ACTIVE_BACKEND_UPSTREAM/127.0.0.1:${BACKEND_BLUE_PORT}/g" \
  -e "s/ACTIVE_FRONTEND_UPSTREAM/127.0.0.1:${FRONTEND_BLUE_PORT}/g" \
  >"$privacy_config"
router_container="che1593-router-privacy-$$"
docker run -d --name "$router_container" \
  -v "$privacy_config:/etc/nginx/nginx.conf:ro" \
  nginx:1.27-alpine >/dev/null

expect_request_body_status() {
  local port=$1 path=$2 length=$3 expected=$4 status_line
  status_line="$(printf 'POST %s HTTP/1.1\r\nHost: localhost\r\nExpect: 100-continue\r\nContent-Length: %s\r\n\r\n' "$path" "$length" |
    docker exec -i "$router_container" sh -c 'timeout 3 nc 127.0.0.1 "$1" | head -n 1' sh "$port")"
  if [[ "$status_line" != "HTTP/1.1 $expected "* ]]; then
    echo "nginx on $port: POST $path with Content-Length $length returned '$status_line', expected $expected" >&2
    exit 1
  fi
}

upload_body_limit=$((101 * 1024 * 1024))
for port in 8081 3000; do
  expect_request_body_status "$port" /api/upload-file "$upload_body_limit" 100
  expect_request_body_status "$port" /api/upload-file "$((upload_body_limit + 1))" 413
  expect_request_body_status "$port" /api/other "$((1024 * 1024 + 1))" 413
done
echo "nginx attachment body limit fixture passed"

nginx_request() {
  local port=$1 path=$2 query=$3 referrer=$4 output
  output="$(docker exec "$router_container" wget -S -O /dev/null \
    --header="Referer: $referrer" \
    "http://127.0.0.1:$port$path?$query" 2>&1 || true)"
  if [[ "$output" != *"502 Bad Gateway"* ]]; then
    echo "nginx privacy fixture did not force an upstream 502 for $path" >&2
    exit 1
  fi
}

search_referrer='https://referrer.invalid/che1593-preview/search?q=NGINX_PALETTE_REFERRER_MARKER_1593'
nginx_request 8081 /api/search/suggestions \
  'q=NGINX_SUGGESTION_QUERY_MARKER_1593' \
  "$search_referrer"
nginx_request 3000 /api/search/suggestions \
  'q=NGINX_WEB_SUGGESTION_QUERY_MARKER_1593' \
  "$search_referrer"
nginx_request 8081 /api/issues/search \
  'q=NGINX_BACKEND_ISSUES_QUERY_MARKER_1593' \
  "$search_referrer"
nginx_request 8081 /api/projects/search \
  'q=NGINX_BACKEND_PROJECTS_QUERY_MARKER_1593' \
  "$search_referrer"
nginx_request 3000 /api/issues/search \
  'q=NGINX_WEB_ISSUES_QUERY_MARKER_1593' \
  "$search_referrer"
nginx_request 3000 /api/projects/search \
  'q=NGINX_WEB_PROJECTS_QUERY_MARKER_1593' \
  "$search_referrer"
nginx_request 3000 /che1593-preview/search \
  'q=NGINX_SEARCH_QUERY_MARKER_1593' \
  "$search_referrer"
nginx_request 8081 /api/health \
  'probe=NGINX_UNRELATED_QUERY_MARKER_1593' \
  'https://referrer.invalid/NGINX_UNRELATED_BACKEND_REFERRER_MARKER_1593'
nginx_request 3000 /health \
  'probe=NGINX_UNRELATED_WEB_QUERY_MARKER_1593' \
  'https://referrer.invalid/NGINX_UNRELATED_WEB_REFERRER_MARKER_1593'

nginx_error_log="$(docker exec "$router_container" cat /tmp/router-error.log)"
if [[ "$nginx_error_log" != *"connect() failed"* || \
      "$nginx_error_log" != *"NGINX_UNRELATED_QUERY_MARKER_1593"* || \
      "$nginx_error_log" != *"NGINX_UNRELATED_BACKEND_REFERRER_MARKER_1593"* || \
      "$nginx_error_log" != *"NGINX_UNRELATED_WEB_QUERY_MARKER_1593"* || \
      "$nginx_error_log" != *"NGINX_UNRELATED_WEB_REFERRER_MARKER_1593"* ]]; then
  echo "nginx error log did not retain unrelated upstream diagnostics" >&2
  exit 1
fi
leaked_markers=()
for marker in \
  NGINX_SUGGESTION_QUERY_MARKER_1593 \
  NGINX_WEB_SUGGESTION_QUERY_MARKER_1593 \
  NGINX_BACKEND_ISSUES_QUERY_MARKER_1593 \
  NGINX_BACKEND_PROJECTS_QUERY_MARKER_1593 \
  NGINX_WEB_ISSUES_QUERY_MARKER_1593 \
  NGINX_WEB_PROJECTS_QUERY_MARKER_1593 \
  NGINX_SEARCH_QUERY_MARKER_1593 \
  NGINX_PALETTE_REFERRER_MARKER_1593; do
  if [[ "$nginx_error_log" == *"$marker"* ]]; then
    leaked_markers+=("$marker")
  fi
done
if ((${#leaked_markers[@]})); then
  echo "nginx error log includes sensitive markers: ${leaked_markers[*]}" >&2
  exit 1
fi
echo "nginx error-log privacy fixture passed"

expect_exit() {
  local want=$1 got=$2 name=$3
  if [ "$got" -ne "$want" ]; then
    echo "scenario $name: exit $got, want $want" >&2
    exit 1
  fi
}

expect_contains() {
  local haystack=$1 needle=$2 name=$3
  if [[ "$haystack" != *"$needle"* ]]; then
    echo "scenario $name: output missing expected text: $needle" >&2
    echo "--- captured output ---" >&2
    echo "$haystack" >&2
    exit 1
  fi
}

# ---------------------------------------------------------------------------
# Scenario 1: select blue -> active.conf/.json point at blue's ports, reload
# invoked, generation retained in history.
# ---------------------------------------------------------------------------
state_dir="$work_dir/scenario1"
export ROUTER_RELOAD_CMD='true'
output="$(bash deploy/cd/router.sh select --colour blue --state-dir "$state_dir" 2>&1)"
status=$?
expect_exit 0 "$status" select-blue
expect_contains "$output" "router generation activated: colour=blue" select-blue
if [ ! -L "$state_dir/active.conf" ]; then
  echo "scenario select-blue: active.conf is not a symlink" >&2
  exit 1
fi
active_colour="$(node -e 'console.log(JSON.parse(require("fs").readFileSync(process.argv[1],"utf8")).colour)' "$state_dir/active.json")"
if [ "$active_colour" != "blue" ]; then
  echo "scenario select-blue: active.json colour is '$active_colour', want blue" >&2
  exit 1
fi
if ! grep -q "127.0.0.1:${BACKEND_BLUE_PORT:-18081}" "$(readlink -f "$state_dir/active.conf")"; then
  echo "scenario select-blue: active generation does not reference blue's backend port" >&2
  exit 1
fi

# ---------------------------------------------------------------------------
# Scenario 2: select green after blue -> revert restores blue. This is the
# "retain the old generation for reversion" requirement from the accepted
# architecture, exercised end to end.
# ---------------------------------------------------------------------------
bash deploy/cd/router.sh select --colour green --state-dir "$state_dir" >/dev/null 2>&1
active_colour="$(node -e 'console.log(JSON.parse(require("fs").readFileSync(process.argv[1],"utf8")).colour)' "$state_dir/active.json")"
expect_exit 0 0 select-green # select itself already asserted exit above via set -e
if [ "$active_colour" != "green" ]; then
  echo "scenario select-green: active.json colour is '$active_colour', want green" >&2
  exit 1
fi

output="$(bash deploy/cd/router.sh revert --state-dir "$state_dir" 2>&1)"
status=$?
expect_exit 0 "$status" revert-to-blue
active_colour="$(node -e 'console.log(JSON.parse(require("fs").readFileSync(process.argv[1],"utf8")).colour)' "$state_dir/active.json")"
if [ "$active_colour" != "blue" ]; then
  echo "scenario revert-to-blue: active.json colour is '$active_colour' after revert, want blue" >&2
  exit 1
fi

# ---------------------------------------------------------------------------
# Scenario 3 (negative control — must genuinely fail): a corrupted template
# fails nginx -t and select must refuse to activate it. The active
# generation (blue, from the revert above) must remain unchanged.
# ---------------------------------------------------------------------------
state_dir3="$work_dir/scenario3"
bash deploy/cd/router.sh select --colour blue --state-dir "$state_dir3" >/dev/null 2>&1
before_target="$(readlink -f "$state_dir3/active.conf")"

# router.sh derives root_dir from its OWN path (dirname/../..), so the
# corrupted copy must live at the same relative depth (<root>/deploy/cd/) as
# the real one for that resolution to find the corrupted template instead of
# the real one.
broken_root="$work_dir/broken-root"
mkdir -p "$broken_root/deploy/cd/router"
cp deploy/cd/router/nginx.conf.template "$broken_root/deploy/cd/router/nginx.conf.template"
printf '\ngarbage {{{ not valid nginx\n' >>"$broken_root/deploy/cd/router/nginx.conf.template"
cp deploy/cd/router.sh "$broken_root/deploy/cd/router.sh"

set +e
output="$(bash "$broken_root/deploy/cd/router.sh" select --colour green --state-dir "$state_dir3" 2>&1)"
status=$?
set -e
expect_exit 1 "$status" invalid-config-rejected
expect_contains "$output" "failed nginx -t" invalid-config-rejected
after_target="$(readlink -f "$state_dir3/active.conf")"
if [ "$before_target" != "$after_target" ]; then
  echo "scenario invalid-config-rejected: active.conf changed despite validation failure (before=$before_target after=$after_target)" >&2
  exit 1
fi

# ---------------------------------------------------------------------------
# Scenario 4 (negative control — must genuinely fail): reload failure is
# reported as an error even though the config was already swapped — the
# caller (cutover.sh) must be able to detect "config selected but router
# process never picked it up".
# ---------------------------------------------------------------------------
state_dir4="$work_dir/scenario4"
export ROUTER_RELOAD_CMD='exit 1'
set +e
output="$(bash deploy/cd/router.sh select --colour blue --state-dir "$state_dir4" 2>&1)"
status=$?
set -e
unset ROUTER_RELOAD_CMD
expect_exit 1 "$status" reload-failure-reported
expect_contains "$output" "router reload failed" reload-failure-reported

# ---------------------------------------------------------------------------
# Scenario 5 (negative control — must genuinely fail): revert with no prior
# generation recorded.
# ---------------------------------------------------------------------------
state_dir5="$work_dir/scenario5"
mkdir -p "$state_dir5"
set +e
output="$(bash deploy/cd/router.sh revert --state-dir "$state_dir5" 2>&1)"
status=$?
set -e
expect_exit 1 "$status" revert-with-no-history
expect_contains "$output" "cannot revert" revert-with-no-history

# ---------------------------------------------------------------------------
# Scenario 6: probe reports the active colour and fails when that colour's
# backend is not actually reachable (no real backend running in this test).
# ---------------------------------------------------------------------------
state_dir6="$work_dir/scenario6"
export ROUTER_RELOAD_CMD='true'
bash deploy/cd/router.sh select --colour green --state-dir "$state_dir6" >/dev/null 2>&1
set +e
output="$(bash deploy/cd/router.sh probe --state-dir "$state_dir6" 2>&1)"
status=$?
set -e
unset ROUTER_RELOAD_CMD
expect_exit 1 "$status" probe-backend-unreachable
expect_contains "$output" "green" probe-backend-unreachable

echo "router.sh control-flow fixtures passed"
