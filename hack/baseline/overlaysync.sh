#!/usr/bin/env bash
# Does unmounting a container's overlay wait for writes that other files of the same disk still owe? Arm p of decision
# 0004 found containerd stuck for 52 s on the cleanup of a container that had ended right after an image pull.
# Each round writes SIZE_MB to a file next to an overlay's upper directory, unmounts the overlay and times the unmount.
#   dirty   the file's pages are still in RAM only
#   clean   the same file, synced before the unmount
#   other   the file is on another disk, still in RAM only
# The disks are loop files of this machine, mounted in a private mount namespace. Needs root and 2 x SIZE_MB + 1 GB.
# Usage: sudo hack/baseline/overlaysync.sh [rounds=5] [SIZE_MB=800]
set -euo pipefail
[ "${INNER:-}" = 1 ] || exec env INNER=1 unshare --mount --propagation private bash "$0" "$@"
rounds=${1:-5} size=${2:-800}
work=$(mktemp -d /var/tmp/overlaysync.XXXXXX)
on_exit() {
  umount "$work/m" 2>/dev/null || true
  umount "$work/a" "$work/b" 2>/dev/null || true
  rm -f "$work/a.img" "$work/b.img"
  rmdir "$work/m" "$work/a" "$work/b" "$work"
}
trap on_exit EXIT
mkdir "$work/m" "$work/a" "$work/b"
for d in a b; do
  truncate -s $((size + 300))M "$work/$d.img"
  mkfs.ext4 -q "$work/$d.img"
  mount -o loop "$work/$d.img" "$work/$d"
done
mkdir "$work/a/lower" "$work/a/upper" "$work/a/work"
dirty_mb() { awk '/^(Dirty|Writeback):/ {s += $2} END {printf "%d", s / 1024}' /proc/meminfo; }
echo "| round | case | dirty before, MB | unmount, s | dirty after, MB |"
echo "|---|---|---|---|---|"
for r in $(seq 1 "$rounds"); do
  for c in dirty clean other; do
    sync
    mount -t overlay overlay -o "lowerdir=$work/a/lower,upperdir=$work/a/upper,workdir=$work/a/work" "$work/m"
    disk=a; [ "$c" = other ] && disk=b
    dd if=/dev/zero of="$work/$disk/file" bs=1M count="$size" status=none
    [ "$c" = clean ] && sync -f "$work/a/file"
    before=$(dirty_mb) t0=$(date +%s.%N)
    umount "$work/m"
    t1=$(date +%s.%N)
    echo "| $r | $c | $before | $(awk "BEGIN {printf \"%.3f\", $t1 - $t0}") | $(dirty_mb) |"
    rm "$work/$disk/file"
  done
done
