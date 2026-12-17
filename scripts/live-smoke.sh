#!/bin/sh
# Opt-in live acceptance test. Leaves all cloud objects in place.
set -eu
umask 077
if [ "$#" -ne 2 ] || [ -z "$1" ]; then
  printf '%s\n' '用法  scripts/live-smoke.sh 账号别名 /测试父目录' >&2
  exit 2
fi
case "$2" in /*) ;; *) printf '%s\n' '请使用远端绝对路径' >&2; exit 2;; esac
account=$1
qb=${QBACKUP_BIN:-qbackup}
tmp=$(mktemp -d "${TMPDIR:-/tmp}/qbackup-live.XXXXXXXX")
trap 'rm -rf -- "$tmp"' EXIT
trap 'exit 130' INT TERM HUP
area="${2%/}/$(basename "$tmp")"
work="$tmp/source"
mkdir -p "$work/sub" "$work/empty" "$work/private"
printf '将写入独立的真实测试目录 %s，完成后云端数据会保留。\n' "$area"
run_qbackup() {
  "$qb" --account "$account" "$@"
}
run_qbackup auth check
run_qbackup quota
dd if=/dev/urandom of="$work/sub/random.bin" bs=1048576 count=10 2>/dev/null
printf 'first version\n' >"$work/text.txt"
printf 'excluded\n' >"$work/discard.tmp"
printf 'private sample\n' >"$work/private/excluded"
printf 'retrieve from history\n' >"$work/removed.txt"
: >"$work/empty.bin"
run_qbackup mkdir "$area"
run_qbackup upload "$work/sub/random.bin" "$area/ordinary"
run_qbackup stat "$area/ordinary/random.bin"
run_qbackup ls -R "$area"
run_qbackup download "$area/ordinary/random.bin" "$tmp/ordinary"
cmp "$work/sub/random.bin" "$tmp/ordinary/random.bin"
repo="$area/archive"
run_qbackup backup "$work" "$repo" --dry-run --exclude '*.tmp' --exclude 'private/'
run_qbackup backup "$work" "$repo" --exclude '*.tmp' --exclude 'private/'
run_qbackup snapshots "$repo" >"$tmp/list"
old=$(awk 'NR==1{print $1}' "$tmp/list")
test -n "$old"
run_qbackup backup "$work" "$repo" --exclude '*.tmp' --exclude 'private/'
run_qbackup snapshots "$repo" >"$tmp/list2"
cmp "$tmp/list" "$tmp/list2"
cp "$work/text.txt" "$tmp/before"
mv "$work/removed.txt" "$tmp/removed.txt"
printf 'second version\n' >"$work/text.txt"
run_qbackup backup "$work" "$repo" --exclude '*.tmp' --exclude 'private/'
run_qbackup verify "$repo"
run_qbackup restore "$repo" "$tmp/old" --snapshot "$old"
run_qbackup restore "$repo" "$tmp/new"
cmp "$tmp/before" "$tmp/old/text.txt"
cmp "$work/text.txt" "$tmp/new/text.txt"
cmp "$work/sub/random.bin" "$tmp/new/sub/random.bin"
cmp "$tmp/removed.txt" "$tmp/old/removed.txt"
cmp "$work/empty.bin" "$tmp/new/empty.bin"
test ! -e "$tmp/new/removed.txt"
test ! -e "$tmp/new/private"
test -d "$tmp/new/empty"
test ! -e "$tmp/new/discard.tmp"
printf '已通过本次传输、快照与恢复验收，云端测试目录为 %s\n' "$area"
