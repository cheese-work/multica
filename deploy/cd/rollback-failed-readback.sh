#!/usr/bin/env bash
# Roll C00 back to the retained predecessor after a failed readback (CHE-4582,
# CHE-2365: "on failure roll back and suspend"). The suspension is separate: the
# failed readback job already suspends automatic deploys.
#
# Runs cutover.sh `rollback` from this checkout (the workflow revision, CHE-5144:
# a candidate older than this script does not carry it): drain the failing colour, quiescence gate, check
# the ledger against minimum_rollback_version, start the predecessor without
# migrations, restore its router generation. Never a down migration or restore.
# Skips, with exit 0, when C00 no longer runs SOURCE_SHA: a newer deploy owns it.
# Fails, without rolling back, when the live commit cannot be identified.
# Exit 3 from the controller means it refused the rollback before it drained or
# started anything (a contract migration is applied and the predecessor is not
# proven): the job fails with an `::error title=C00 rollback refused::` annotation.
# Pins the retained predecessor's own image (repo and tag, read from its
# containers) after .env is sourced, so Compose never recreates it from a stale
# .env tag (CHE-4665). Fails, without rolling back, when that image is unknown.
# usage: rollback-failed-readback.sh SOURCE_SHA   (runs inside the cd-deploy-c00 lock)
# Needs C00_COMPOSE_DIR, C00_CUTOVER_STATE_DIR, C00_ROUTER_STATE_DIR, GHCR_PULL_TOKEN.
set -euo pipefail

sha=${1:?source sha is required}
[[ "$sha" =~ ^[0-9a-f]{40}$ ]] || { echo "::error::source sha must be a full 40-hex commit SHA" >&2; exit 2; }
: "${OBSERVATION_ID:?OBSERVATION_ID is required}"
: "${DEPLOY_GENERATION:?DEPLOY_GENERATION is required}"
[[ "$OBSERVATION_ID" =~ ^[1-9][0-9]*-[1-9][0-9]*$ && "$DEPLOY_GENERATION" = "$OBSERVATION_ID-$sha" ]] || {
  echo "::error::invalid deployment owner" >&2; exit 2;
}
: "${C00_COMPOSE_DIR:?C00_COMPOSE_DIR is required}"
: "${C00_CUTOVER_STATE_DIR:?C00_CUTOVER_STATE_DIR is required}"
: "${C00_ROUTER_STATE_DIR:?C00_ROUTER_STATE_DIR is required}"
case "$C00_ROUTER_STATE_DIR" in
  /*) : ;;
  *) echo "::error::C00_ROUTER_STATE_DIR must be an absolute path" >&2; exit 1 ;;
esac
router_state_dir="${C00_ROUTER_STATE_DIR%/}"

# Identity only: the failed colour may be stopped, and the full baseline capture
# needs running services. A commit that cannot be identified is not rolled back.
running="$(bash deploy/cd/live-application-sha.sh)"
if [ -z "$running" ]; then
  echo "::error::cannot identify the commit C00's active colour runs; not rolling back a colour that is not proven to be ${sha}" >&2
  exit 1
fi
if [ "$running" != "$sha" ]; then
  echo "C00 runs ${running}, no longer the deployed ${sha}; its colour is not rolled back here."
  exit 0
fi

# The retained predecessor is the colour that is not active. Read the image each
# of its containers was created from; both must share one repo-and-tag form.
active="$(node -e 'const c=JSON.parse(require("node:fs").readFileSync(process.argv[1],"utf8")).active_colour;if(!/^(blue|green)$/.test(c))process.exit(1);process.stdout.write(c)' "${C00_CUTOVER_STATE_DIR%/}/cutover-state.json")"
predecessor=blue; [ "$active" = blue ] && predecessor=green
compose=(docker compose -f docker-compose.selfhost.yml -f deploy/cd/docker-compose.ab.yml)
predecessor_image() {
  local container
  container="$(cd "$C00_COMPOSE_DIR" && "${compose[@]}" ps -aq "$1-${predecessor}" | head -n 1)"
  [ -n "$container" ] && docker inspect --format '{{.Config.Image}}' "$container" 2>/dev/null | tr -d '[:space:]' || true
}
backend_ref="$(predecessor_image backend)"
web_ref="$(predecessor_image frontend)"
ref_re='^[a-z0-9./_-]+:[A-Za-z0-9._-]+$'
if ! [[ "$backend_ref" =~ $ref_re && "$web_ref" =~ $ref_re && "${backend_ref##*:}" = "${web_ref##*:}" ]]; then
  echo "::error::cannot identify one image tag shared by retained predecessor colour ${predecessor} (backend '${backend_ref}', frontend '${web_ref}'); not rolling back" >&2
  exit 1
fi
pins="export MULTICA_BACKEND_IMAGE='${backend_ref%:*}' MULTICA_WEB_IMAGE='${web_ref%:*}' MULTICA_IMAGE_TAG='${backend_ref##*:}'"

echo "::warning title=C00 rollback::readback of ${sha} failed; rolling back to the retained predecessor."
controller="$(cd deploy/cd && pwd)/cutover.sh"
# The controller's stderr is kept so exit 3 (CHE-7486 N5b-2: the controller
# refused before it drained or started anything) can be annotated with its reason.
errlog="$(mktemp)"
live="$(mktemp)"
controller_output="$(mktemp)"
trap 'rm -f "$live" "$errlog" "$controller_output"' EXIT
rc=0
bash deploy/cd/render-cutover-remote-script.sh \
  --router-state-dir "$router_state_dir" \
  -- bash -c "cd '$C00_COMPOSE_DIR' && . ./.env && $pins && export CUTOVER_DATABASE_URL=\"postgres://\${POSTGRES_USER:-multica}:\${POSTGRES_PASSWORD:-multica}@postgres:5432/\${POSTGRES_DB:-multica}?sslmode=disable\" && bash '$controller' rollback --compose-dir '$C00_COMPOSE_DIR' --state-dir '$C00_CUTOVER_STATE_DIR' --generation '$DEPLOY_GENERATION' --observation '$OBSERVATION_ID'" \
  | env -i HOME="$HOME" PATH="$PATH" bash -s >"$controller_output" 2>"$errlog" || rc=$?
cat "$controller_output"
cat "$errlog" >&2
if [ "$rc" -eq 3 ]; then
  reason="$(sed -n 's/^rollback refused: //p' "$errlog" | head -n 1)"
  echo "::error title=C00 rollback refused::${reason:-the controller refused the rollback; see the log above}" >&2
  exit 3
fi
[ "$rc" -eq 0 ] || exit "$rc"
if grep -Fxq 'stale observation owner; rollback is non-actionable' "$controller_output"; then
  exit 0
fi

bash deploy/cd/ab-health-check.sh --router-state-dir "$router_state_dir" --cutover-state-dir "$C00_CUTOVER_STATE_DIR" --window 60
bash deploy/cd/capture-remote-baseline.sh "$live"
echo "C00 rolled back from ${sha}; now running $(node -e 'process.stdout.write(String(JSON.parse(require("node:fs").readFileSync(process.argv[1],"utf8")).application_sha))' "$live")."
