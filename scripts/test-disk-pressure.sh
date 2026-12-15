#!/usr/bin/env bash
# Real-path proof for the daemon disk-pressure breaker (CHE-12901 PR 2).
# Mounts two small tmpfs volumes in a private user+mount namespace (no root, no
# host mounts touched), really fills them, and runs the daemon scenarios that
# read genuine statfs numbers from them.
set -euo pipefail

if [ "${PRESSURE_INNER:-}" != 1 ]; then
  exec env PRESSURE_INNER=1 unshare -rm bash "${BASH_SOURCE[0]}"
fi

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
work="$(mktemp -d "${TMPDIR:-/tmp}/multica-pressure.XXXXXX")"
cleanup() {
  cd /
  umount "$work/bytes" "$work/inodes" 2>/dev/null || true
  rm -rf "$work"
}
trap cleanup EXIT
mkdir -p "$work/bytes" "$work/inodes"

mount -t tmpfs -o size=5g tmpfs "$work/bytes"
mount -t tmpfs -o size=30g,nr_inodes=1000 tmpfs "$work/inodes"
cd "$root/server"
MULTICA_PRESSURE_BYTES_VOLUME="$work/bytes" \
MULTICA_PRESSURE_INODE_VOLUME="$work/inodes" \
  go test ./internal/daemon/ -run 'TestDiskPressureRealVolume' -count=1 -v
