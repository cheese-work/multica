#!/usr/bin/env bash
set -euo pipefail

# CHE-13307 (CHE-13012): behavioral test for the Tailscale-only MCP/OAuth lift
# in deploy/cd/router/nginx.conf.template.
#
# Renders the real template with stub upstreams (a second server block in the
# same nginx that answers a fixed marker), runs it in the pinned
# nginx:1.27-alpine image, and asserts per Host header:
#   - tailnet API Host (:19444) reaches /w/*/mcp, /.well-known/oauth-*,
#     /oauth/{authorize,register,token,revoke} on the router's 8081 server;
#   - tailnet web Host (:19443) reaches only /oauth/authorize on 3000;
#   - every other Host / path keeps the CHE-12510 `mcp-oauth-denied` 403.
# Needs docker (or podman via CONTAINER_RUNTIME=podman), or a local nginx
# binary via NGINX_BIN=/path/to/nginx (ports are remapped to 28081/23000).
# Skips when none exists, like test-router.sh. Never run it on the deploy host.

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

runtime="${CONTAINER_RUNTIME:-}"
nginx_bin="${NGINX_BIN:-}"
if [[ -n "$nginx_bin" ]]; then
  runtime=""
elif [[ -z "$runtime" ]]; then
  if command -v docker >/dev/null 2>&1; then runtime=docker
  elif command -v podman >/dev/null 2>&1; then runtime=podman
  else
    echo "no container runtime; skipping test-router-tailscale-mcp.sh" >&2
    exit 0
  fi
fi

# router.sh host_pin: unset fails closed, a plain host[:port] passes, anything
# else is refused (no nginx/sed injection into the generated config).
eval "$(awk '/^host_pin\(\) \{/,/^}/' deploy/cd/router.sh)"
unset PIN_T
[[ "$(host_pin PIN_T)" == "tailnet-lift-disabled.invalid" ]] || { echo "unset pin must disable the lift" >&2; exit 1; }
PIN_T="node.example.ts.net:19444"
[[ "$(host_pin PIN_T)" == "node.example.ts.net:19444" ]] || { echo "plain host:port must pass" >&2; exit 1; }
for bad in 'a b' 'a;b' 'a"b' 'a/b' '-a' 'a.b:' ':19444' 'a&b'; do
  PIN_T="$bad"
  if (host_pin PIN_T >/dev/null 2>&1); then echo "host_pin accepted '$bad'" >&2; exit 1; fi
done
grep -q 's/TAILNET_API_HOST_PIN/' deploy/cd/router.sh && grep -q 's/TAILNET_WEB_HOST_PIN/' deploy/cd/router.sh || {
  echo "router.sh must render both Host pins" >&2; exit 1; }

# cutover.sh export_tailnet_pins: CD sources the compose .env without
# exporting it, so the two pins must be read from the file (exported wins).
pins_dir="$(mktemp -d)"
printf "FOO=1\nROUTER_TAILNET_API_HOST='node.example.ts.net:19444'\nROUTER_TAILNET_WEB_HOST=node.example.ts.net:19443\r\n" >"$pins_dir/.env"
pins_out="$(bash -c "compose_dir='$pins_dir'; $(awk '/^export_tailnet_pins\(\) \{/,/^}/' deploy/cd/cutover.sh); export_tailnet_pins; echo \"\$ROUTER_TAILNET_API_HOST \$ROUTER_TAILNET_WEB_HOST\"; ROUTER_TAILNET_API_HOST=pre; export_tailnet_pins; echo \"\$ROUTER_TAILNET_API_HOST\"")"
rm -rf "$pins_dir"
[[ "$pins_out" == $'node.example.ts.net:19444 node.example.ts.net:19443\npre' ]] || {
  echo "export_tailnet_pins read '$pins_out'" >&2; exit 1; }

image="${ROUTER_NGINX_IMAGE:-nginx:1.27-alpine}"
api_host="tailnet-node.example.ts.net:19444"
web_host="tailnet-node.example.ts.net:19443"

work_dir="$(mktemp -d)"
container=""
nginx_pid_file=""
api_port=8081
web_port=3000
# Container mode keeps the template's in-container /tmp paths; only a local
# nginx binary needs host paths and non-conflicting ports.
pid_path=/tmp/router-nginx.pid
error_log_path=/tmp/router-error.log
if [[ -n "$nginx_bin" ]]; then
  api_port=28081
  web_port=23000
  pid_path="$work_dir/nginx.pid"
  error_log_path="$work_dir/error.log"
fi
cleanup() {
  if [[ -n "$container" ]]; then
    "$runtime" rm -f "$container" >/dev/null 2>&1 || true
  fi
  if [[ -n "$nginx_pid_file" && -f "$nginx_pid_file" ]]; then
    kill "$(cat "$nginx_pid_file")" 2>/dev/null || true
  fi
  rm -rf "$work_dir"
}
trap cleanup EXIT

# router.sh substitutes the two Host pins from the environment; this test
# applies the same substitution with synthetic origins.
# Stub upstreams answer 200 with a marker so "proxied" is distinguishable
# from the router's own 403 containment.
stub_conf="$work_dir/nginx.conf"
{
  printf 'error_log /tmp/router-error.log info;\n'
  cat deploy/cd/router/nginx.conf.template
} | sed \
  -e 's#ACTIVE_BACKEND_UPSTREAM#127.0.0.1:9081#g' \
  -e 's#ACTIVE_FRONTEND_UPSTREAM#127.0.0.1:9000#g' \
  -e "s#TAILNET_API_HOST_PIN#${api_host}#g" \
  -e "s#TAILNET_WEB_HOST_PIN#${web_host}#g" \
  -e 's#access_log /var/log/nginx/access.log search_privacy;#access_log off;#' \
  -e "s#listen 127.0.0.1:8081;#listen 127.0.0.1:${api_port};#" \
  -e "s#listen 127.0.0.1:3000;#listen 127.0.0.1:${web_port};#" \
  -e "s#^pid /tmp/router-nginx.pid;#pid ${pid_path};#" \
  -e "s#^error_log /tmp/router-error.log info;#error_log ${error_log_path} info;#" \
  >"$stub_conf"
# Append the stub servers inside http{}: drop the final closing brace.
python3 -I - "$stub_conf" <<'PY'
import sys
p = sys.argv[1]
s = open(p).read().rstrip()
assert s.endswith("}")
s = s[:-1] + """
  server { listen 127.0.0.1:9081; return 200 "backend-upstream"; }
  server { listen 127.0.0.1:9000; return 200 "frontend-upstream"; }
}
"""
open(p, "w").write(s)
PY

if [[ -n "$nginx_bin" ]]; then
  nginx_pid_file="$work_dir/nginx.pid"
  "$nginx_bin" -t -c "$stub_conf" -e "$work_dir/error.log" >/dev/null 2>"$work_dir/t.log" || {
    cat "$work_dir/t.log" >&2
    echo "rendered template failed nginx -t" >&2
    exit 1
  }
  "$nginx_bin" -c "$stub_conf" -e "$work_dir/error.log"
  sleep 1
else
  container="che13307-router-ts-$$"
  "$runtime" run -d --name "$container" \
    -v "$stub_conf:/etc/nginx/nginx.conf:ro" \
    "$image" >/dev/null
  sleep 1
  "$runtime" exec "$container" nginx -t >/dev/null 2>&1 || {
    "$runtime" exec "$container" nginx -t >&2 || true
    echo "rendered template failed nginx -t" >&2
    exit 1
  }
fi

# raw_request <port> <host> <method> <path>: prints the raw HTTP response.
raw_request() {
  local port=$1 host=$2 method=$3 path=$4
  if [[ -n "$nginx_bin" ]]; then
    python3 -I - "$port" "$host" "$method" "$path" <<'PY'
import socket, sys
port, host, method, path = sys.argv[1:5]
s = socket.create_connection(("127.0.0.1", int(port)), timeout=3)
s.sendall(f"{method} {path} HTTP/1.1\r\nHost: {host}\r\nConnection: close\r\nContent-Length: 0\r\n\r\n".encode())
buf = b""
while chunk := s.recv(65536):
    buf += chunk
sys.stdout.write(buf.decode("latin-1"))
PY
  else
    "$runtime" exec "$container" sh -c '
      printf "%s %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\nContent-Length: 0\r\n\r\n" "$2" "$3" "$4" |
        timeout 3 nc 127.0.0.1 "$1"' sh "$port" "$method" "$path" "$host" 2>&1
  fi
}

failures=0
# expect <port> <host> <method> <path> <expect: proxied-backend|proxied-frontend|denied>
expect() {
  local port=$1 host=$2 method=$3 path=$4 want=$5 out status body header
  out="$(raw_request "$port" "$host" "$method" "$path" || true)"
  status="$(printf '%s' "$out" | head -n1 | tr -d '\r' | awk '{print $2}')"
  case "$want" in
    proxied-backend)  [[ "$status" == 200 && "$out" == *backend-upstream* ]] ;;
    proxied-frontend) [[ "$status" == 200 && "$out" == *frontend-upstream* ]] ;;
    denied)           [[ "$status" == 403 && "$out" == *"X-Multica-Containment: mcp-oauth-denied"* ]] ;;
  esac && return 0
  echo "FAIL port=$port host=$host $method $path: want=$want got status='$status'" >&2
  failures=$((failures + 1))
}

# --- API listener (8081 behind Tailscale Serve :19444) ---
for path in /w/acme/mcp /w/acme/mcp/ /.well-known/oauth-protected-resource \
            /.well-known/oauth-protected-resource/w/acme/mcp \
            /.well-known/oauth-authorization-server; do
  expect "$api_port" "$api_host" GET "$path" proxied-backend
done
expect "$api_port" "$api_host" GET  /oauth/authorize proxied-backend
expect "$api_port" "$api_host" POST /oauth/register  proxied-backend
expect "$api_port" "$api_host" POST /oauth/token     proxied-backend
expect "$api_port" "$api_host" POST /oauth/revoke    proxied-backend

# Wrong Host (public origins, web port, bare tailnet name, other tailnet host).
for host in "$web_host" "tailnet-node.example.ts.net" "multica.example.com" \
            "api.multica.ai" "other.example.ts.net:19444" "localhost:8081"; do
  for path in /w/acme/mcp /.well-known/oauth-protected-resource \
              /oauth/authorize /oauth/register /oauth/token /oauth/revoke; do
    expect "$api_port" "$host" GET "$path" denied
  done
done

# Paths outside the lifted set stay denied even on the allowed Host.
for path in /mcp /api/mcp /api/w/acme/mcp /oauth /oauth/ /oauth/other \
            /oauth/authorize/ /.well-known/openid-configuration; do
  expect "$api_port" "$api_host" GET "$path" denied
done

# --- Web listener (3000 behind Tailscale Serve :19443) ---
expect "$web_port" "$web_host" GET /oauth/authorize proxied-frontend
for path in /w/acme/mcp /.well-known/oauth-protected-resource \
            /oauth/register /oauth/token /oauth/revoke /oauth/authorize/ /mcp /oauth; do
  expect "$web_port" "$web_host" GET "$path" denied
done
for host in "$api_host" "tailnet-node.example.ts.net" "multica.example.com" "localhost:3000"; do
  expect "$web_port" "$host" GET /oauth/authorize denied
done

# Unrelated traffic still proxies on the allowed and public hosts.
expect "$api_port" "multica.example.com" GET /api/health proxied-backend
expect "$web_port" "multica.example.com" GET /health proxied-frontend

if [[ "$failures" != 0 ]]; then
  echo "test-router-tailscale-mcp.sh: $failures assertion(s) failed" >&2
  exit 1
fi
echo "test-router-tailscale-mcp.sh: all assertions passed"
