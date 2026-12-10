# Router log rotation maintenance packet

This packet covers one operation: recreate `multica-ab-router` with the reviewed
service-local Docker log policy. It does not authorize deployment, container
recreation, Docker restart, log retirement, or journald maintenance. Run it on
C00 only after the exact candidate has passed independent review and the
required approver has approved the maintenance window and existing-log
disposition.

The router Compose change does not affect the running container. Its existing
log stays unbounded until the router is recreated. Recreating the router removes
the old Docker-managed log; configuration rollback cannot restore that history.
Never truncate or edit Docker-managed log files.

## Required packet fields

The C00 operator fills and attaches these values immediately before requesting
the maintenance window. Values come from fresh C00 reads; none are supplied by
the implementation author.

- Candidate release commit, router Compose path, working directory, and SHA-256
  of the reviewed effective Compose render.
- Prior release commit and Compose file SHA-256 for rollback.
- Router container ID, configured image reference, image ID, matching immutable
  repository digest, and the digest-resolved image ID.
- Router Compose render SHA-256 before the change, active `active.json` SHA-256
  and contents, and `active.conf` symlink target.
- Router state mount source, Compose config and generation paths, current log
  path, allocated bytes, and Docker logging driver/options.
- Running container inventory (`ID`, name, state) before the operation.
- Existing-log disposition: either a completed copy to an approved bounded
  off-host destination, with the source and destination SHA-256, copied byte
  count, destination capacity, and retention owner; or the required approver's
  explicit authorization to permanently retire the named log and its history.
  Record the exact approved copy method. Do not copy or retire logs without this
  approval.
- Required approval reference, approved window, operator, and rollback owner.

If any value is missing, any read is uncertain, the image digest does not
resolve to the captured image ID, or the approved log disposition is absent,
stop before changing the deployed Compose bundle or recreating a container.

## Read-only capture and compare-and-swap checks

Run from the recorded Compose working directory with the same project and
environment arguments used to create the current router. Do not print the
rendered Compose JSON; it can contain environment values. The hash is safe to
record. `ROUTER_COMPOSE_ARGS` below must contain the reviewed router `-f` and
project-directory arguments, plus any required env-file argument.
`AB_COMPOSE_ARGS` must use the same project and environment arguments with the
exact base and A/B overlay files. The C00 operator records the paths and
arguments from the current deployment.

```bash
set -euo pipefail

ROUTER_NAME=multica-ab-router
ROUTER_COMPOSE_ARGS=(--project-directory "$COMPOSE_PROJECT_DIR" -f "$ROUTER_COMPOSE_FILE")
AB_COMPOSE_ARGS=(--project-directory "$COMPOSE_PROJECT_DIR" -f "$BASE_COMPOSE_FILE" -f "$AB_COMPOSE_FILE")
render_sha() {
  docker compose "${ROUTER_COMPOSE_ARGS[@]}" config --format json | sha256sum | cut -d' ' -f1
}

docker inspect --format='id={{.Id}} image_id={{.Image}} configured_image={{.Config.Image}} log={{json .HostConfig.LogConfig}} log_path={{.LogPath}} {{range .Mounts}}mount={{.Source}} -> {{.Destination}}; {{end}}' "$ROUTER_NAME"
docker image inspect --format='id={{.Id}} digests={{json .RepoDigests}}' "$CAPTURED_IMAGE_ID"
sha256sum "$ROUTER_STATE_DIR/active.json"
cat "$ROUTER_STATE_DIR/active.json"
readlink "$ROUTER_STATE_DIR/active.conf"
stat -c 'log_bytes=%s allocated_blocks=%b path=%n' "$CAPTURED_LOG_PATH"
docker ps --no-trunc --format '{{.ID}}\t{{.Names}}\t{{.Status}}' | sort
printf 'current_render_sha256=%s\n' "$(render_sha)"

selected_colour="$(node -e 'process.stdout.write(JSON.parse(require("node:fs").readFileSync(process.argv[1], "utf8")).colour)' "$ROUTER_STATE_DIR/active.json")"
mapfile -t running_backends < <(docker compose "${AB_COMPOSE_ARGS[@]}" ps --status running --services | grep -E '^backend-(blue|green)$' || true)
test "${#running_backends[@]}" -eq 1
test "${running_backends[0]}" = "backend-$selected_colour"
printf 'running_backend=%s\n' "${running_backends[0]}"
```

Before proceeding, compare every read with the required packet fields. Confirm
that only one A/B backend colour is running and that `active.json`,
`active.conf`, and the running containers agree. Hash `active.json` again just
before recreation. Any changed container ID, image ID, effective config hash,
active generation hash, symlink target, or non-router container inventory is a
compare-and-swap failure: stop and refresh the packet and review.

## Router-only application

Use the immutable digest captured above as `ROUTER_NGINX_IMAGE`; first confirm
that resolving this digest still returns the captured image ID. Use the exact
reviewed candidate Compose file and argument list. Do not add backend, frontend,
database, or lifeline service names to this command.

```bash
test "$(docker image inspect --format '{{.Id}}' "$ROUTER_NGINX_IMAGE")" = "$CAPTURED_IMAGE_ID"
test "$(render_sha)" = "$REVIEWED_RENDER_SHA256"
test "$(sha256sum "$ROUTER_STATE_DIR/active.json" | cut -d' ' -f1)" = "$EXPECTED_ACTIVE_JSON_SHA256"
docker compose "${ROUTER_COMPOSE_ARGS[@]}" up --detach --no-deps --force-recreate router
```

Do not use `--remove-orphans`, `down`, `restart`, `docker system prune`, or a
Docker daemon restart. A failed compare-and-swap check stops the operation.

## Read-back and rollback

Read back the new router container ID, image ID, log path, and
`HostConfig.LogConfig`. Require `json-file`, `max-size=10m`, and `max-file=3`.
Run `docker exec multica-ab-router nginx -t`, then
`bash deploy/cd/ab-health-check.sh --router-state-dir "$ROUTER_STATE_DIR"
--cutover-state-dir "$CUTOVER_STATE_DIR" --window 120`. Confirm the active
generation hash and symlink target are unchanged. Compare the before/after
container inventory: only the router ID may differ; every other container must
remain running with its original ID. Record the router log allocation and the
`df -B1` result after the window.

If any check fails, stop and use the recorded prior release directory and
immutable image digest. Restore only the prior router Compose file after its
SHA-256 matches the packet, verify the prior effective render hash and the
captured active-generation hash, then recreate only `router` with the same
`--no-deps --force-recreate` scope. Re-run nginx, listener, `/readyz`, API and
frontend checks, and compare the non-router inventory again. Record whether
rollback succeeded and name the recovery owner if it did not. Rollback restores
configuration and image only; it cannot restore retired log history.

No `journalctl --vacuum-*` or journald configuration change is included. A
journald retention alternative requires a separate reviewed proposal and its
own explicit authorization before any vacuum or configuration edit.
