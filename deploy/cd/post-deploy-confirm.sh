#!/usr/bin/env bash
# Post-deploy confirm (CHE-5175). Runs on the C00 runner about 15 minutes after
# the readback, so the runner is held for seconds, not for the window. It does not
# watch the window: the native C00 health observer (health-window.mjs, run by a
# systemd timer, armed by the readback) sampled it every 10 s into a durable
# journal, and this job verifies that journal. Fails, and so suspends automatic
# deploys and starts the rollback, unless:
#   - the 15-minute window has elapsed since T0 (CONFIRM_WINDOW_SECONDS, default
#     900), so an early or mis-timed run cannot pass an unobserved window;
#   - committed generation and observation ownership match this deployment;
#     a validated superseded owner exits without judging the newer window;
#   - the live image digests equal the admitted manifest's;
#   - the journal of OBSERVATION_ID is complete and healthy: one passing sample per
#     10 s slot from T0 to T0+900 including the last, taken by the timer, with no
#     failed, missed, truncated or replaced-container sample (a failed sample stays
#     failed after recovery, so a no-traffic outage or a /health 500 cannot hide);
#   - the public route and the router-selected upstream answer now
#     (ab-health-check.sh, one read-only sample);
#   - `docker events` since T0 shows no health_status: unhealthy, die, oom or
#     restart for the active colour's backend and frontend; and
#   - the restart count did not grow since the readback recorded it.
# usage: post-deploy-confirm.sh check SOURCE_SHA T0_EPOCH RESTART_BASELINE OBSERVATION_ID MANIFEST_JSON
# Needs C00_COMPOSE_DIR, C00_STATE_DIR, C00_CUTOVER_STATE_DIR, C00_ROUTER_STATE_DIR.
set -euo pipefail

# A missing output, process error or incomplete proof must never look confirmed.
if [ -n "${GITHUB_OUTPUT:-}" ]; then
  printf 'confirmed=false\nsuperseded=false\n' >> "$GITHUB_OUTPUT"
fi
mode=${1:-}
[ "$mode" = check ] || { echo "usage: post-deploy-confirm.sh check SOURCE_SHA T0_EPOCH RESTART_BASELINE OBSERVATION_ID [MANIFEST_JSON]" >&2; exit 2; }
sha=${2:?source sha is required}
t0=${3:?T0 (epoch seconds) is required}
baseline=${4:?restart baseline is required}
observation=${5:?observation id is required}
manifest=${6:-}
[[ "$sha" =~ ^[0-9a-f]{40}$ ]] || { echo "::error::source sha must be a full 40-hex commit SHA" >&2; exit 2; }
[[ "$t0" =~ ^[0-9]+$ ]] || { echo "::error::T0 must be whole epoch seconds" >&2; exit 2; }
[[ "$observation" =~ ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$ ]] || { echo "::error::observation id must be 1-64 letters, digits, dot, dash or underscore" >&2; exit 2; }
[[ "$baseline" =~ ^[0-9]+$ ]] || { echo "::error::restart baseline must be a whole number" >&2; exit 2; }
: "${C00_CUTOVER_STATE_DIR:?C00_CUTOVER_STATE_DIR is required}"
: "${C00_ROUTER_STATE_DIR:?C00_ROUTER_STATE_DIR is required}"
: "${C00_STATE_DIR:?C00_STATE_DIR is required}"
: "${C00_COMPOSE_DIR:?C00_COMPOSE_DIR is required}"
: "${DEPLOY_GENERATION:?DEPLOY_GENERATION is required}"

# A stale owner must not capture or judge the current owner's observation.
# Accept only an explicit validated result; a validator crash is not stale.
owner="$(node deploy/cd/health-window.mjs check-owner --id "$observation" --sha "$sha" \
  --generation "$DEPLOY_GENERATION" --cutover-state-dir "$C00_CUTOVER_STATE_DIR")" || exit 1
case "$owner" in
  stale)
    [ -z "${GITHUB_OUTPUT:-}" ] || echo 'superseded=true' >> "$GITHUB_OUTPUT"
    echo "Observation owner superseded; confirmation is non-actionable."
    exit 0 ;;
  current) : ;;
  *) echo '::error::invalid observation owner result' >&2; exit 1 ;;
esac
[ -n "$manifest" ] || { echo "::error::admitted manifest is required" >&2; exit 2; }
window="${CONFIRM_WINDOW_SECONDS:-900}"
[[ "$window" =~ ^[0-9]+$ ]] || { echo "::error::CONFIRM_WINDOW_SECONDS must be whole seconds" >&2; exit 2; }
[ "$window" = 900 ] || { echo "::error::confirmation requires the full 900 second window" >&2; exit 2; }

# A check can fail while a newer generation takes over. Only a validated stale
# owner can turn that failure into a non-actionable result; unknown authority
# and cancellation stay failures. The controller still fences any rollback.
live=""
finish() {
  local status=$? owner_after
  trap - EXIT
  [ -z "$live" ] || rm -f "$live"
  if [ "$status" -ne 0 ] && owner_after="$(node deploy/cd/health-window.mjs check-owner --id "$observation" --sha "$sha" \
    --generation "$DEPLOY_GENERATION" --cutover-state-dir "$C00_CUTOVER_STATE_DIR")" && [ "$owner_after" = stale ]; then
    if [ -z "${GITHUB_OUTPUT:-}" ] || echo 'superseded=true' >> "$GITHUB_OUTPUT"; then
      echo "Observation owner superseded during confirmation; failure is non-actionable."
      status=0
    fi
  fi
  exit "$status"
}
trap finish EXIT
trap 'trap - EXIT; [ -z "$live" ] || rm -f "$live"; exit 143' TERM
trap 'trap - EXIT; [ -z "$live" ] || rm -f "$live"; exit 130' INT
elapsed=$(($(date +%s) - t0))
if [ "$elapsed" -lt "$window" ]; then
  echo "::error title=C00 confirm::the ${window}s window after T0 ${t0} has not elapsed (${elapsed}s)" >&2
  exit 1
fi

field() {
  node -e 'const v=process.argv[2].split(".").reduce((a,k)=>a?.[k],JSON.parse(require("node:fs").readFileSync(process.argv[1],"utf8")));process.stdout.write(v==null?"":String(v))' "$1" "$2"
}
live="$(mktemp)"
bash deploy/cd/capture-remote-baseline.sh "$live"
running="$(field "$live" application_sha)"
if [ "$running" != "$sha" ]; then
  echo "::error title=C00 confirm::C00 runs ${running:-<unknown>}, not ${sha}" >&2
  exit 1
fi
if [ -n "$manifest" ]; then
  for image in backend web; do
    want="$(field "$manifest" "image_digests.${image}")"
    have="$(field "$live" "images.${image}.digest")"
    if [ "$have" != "$want" ]; then
      echo "::error title=C00 confirm::${image} digest ${have:-<none>} differs from the admitted ${want}" >&2
      exit 1
    fi
  done
fi

# Final HTTP sample: the route answers now. Containers define no
# healthcheck, so events alone cannot show a hung application or a failed router.
bash deploy/cd/ab-health-check.sh --router-state-dir "${C00_ROUTER_STATE_DIR%/}" \
  --cutover-state-dir "$C00_CUTOVER_STATE_DIR" --window 0 || {
  echo "::error title=C00 confirm::route health check failed at confirmation" >&2
  exit 1
}

colour="$(field "${C00_CUTOVER_STATE_DIR%/}/cutover-state.json" active_colour)"
[[ "$colour" =~ ^(blue|green)$ ]] || { echo "::error title=C00 confirm::no active colour in the cutover state" >&2; exit 1; }
until_epoch="$(date +%s)"
# Only the active colour: the other one drains after a cutover and may die by design.
bad="$(docker events --since "$t0" --until "$until_epoch" --filter type=container --format '{{json .}}' |
  node -e '
    const colour = process.argv[1];
    const watched = new Set([`backend-${colour}`, `frontend-${colour}`]);
    const bad = ["health_status: unhealthy", "die", "oom", "restart"];
    const hits = require("node:fs").readFileSync(0, "utf8").split("\n").filter(Boolean).flatMap((line) => {
      const e = JSON.parse(line);
      const service = e.Actor?.Attributes?.["com.docker.compose.service"];
      return watched.has(service) && bad.includes(e.Action) ? [`${service}: ${e.Action}`] : [];
    });
    process.stdout.write([...new Set(hits)].join("\n"));
  ' "$colour")"
if [ -n "$bad" ]; then
  echo "::error title=C00 confirm::container events between T0 ${t0} and ${until_epoch}:" >&2
  echo "$bad" >&2
  exit 1
fi
now_restarts="$(bash deploy/cd/restart-count.sh)"
if [ "$now_restarts" -gt "$baseline" ]; then
  echo "::error title=C00 confirm::restart count grew from ${baseline} to ${now_restarts}" >&2
  exit 1
fi
proof="$(node deploy/cd/health-window.mjs verify-owned --dir "${C00_STATE_DIR%/}/health-observer" \
  --id "$observation" --sha "$sha" --generation "$DEPLOY_GENERATION" --t0 "$t0" --manifest "$manifest" \
  --compose-dir "$C00_COMPOSE_DIR" --cutover-state-dir "$C00_CUTOVER_STATE_DIR")" || exit 1
case "$proof" in
  superseded)
    [ -z "${GITHUB_OUTPUT:-}" ] || echo 'superseded=true' >> "$GITHUB_OUTPUT"
    exit 0 ;;
  confirmed) : ;;
  *) echo '::error::invalid final ownership proof' >&2; exit 1 ;;
esac
echo "C00 confirm ok: ${running} journal ${observation} healthy and events quiet from ${t0} to ${until_epoch}, restarts ${now_restarts}, image digests match the admitted manifest."
[ -z "${GITHUB_OUTPUT:-}" ] || echo 'confirmed=true' >> "$GITHUB_OUTPUT"
