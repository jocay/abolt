#!/system/bin/sh
# Invoked by abolt through nohup. Keep every recovery dependency independent of the bridge.
umask 077
PATH=/system/bin:/system/xbin
export PATH
BB=/data/adb/ksu/bin/busybox
BIN=${0%/*}
MODDIR="$BIN/.."
RUNDIR="$MODDIR/runtime"

[ "$(/system/bin/id -u)" = 0 ] && [ "$#" -eq 1 ] || exit 1
seconds=$1
case "$seconds" in ''|*[!0-9]*|0*|????*) exit 2 ;; esac
[ "$seconds" -ge 5 ] && [ "$seconds" -le 120 ] || exit 2

log() { printf '%s %s\n' "$(date '+%F %T')" "$*"; }
exec 9>"$RUNDIR/panel.lock" || exit 1
"$BB" flock -n 9 || { log "Another panel test is active or the lock failed"; exit 1; }
[ ! -e "$MODDIR/disable" ] && [ ! -e "$MODDIR/remove" ] || exit 1

restore() {
  trap '' TERM INT
  for attempt in 1 2 3; do
    if "$BB" timeout 4 /system/bin/cmd display power-reset 0; then
      log "Panel power reset requested (attempt $attempt)"
      return 0
    fi
    sleep 1
  done
  log "Panel reset command failed. Use the manual recovery path."
  return 1
}

# Require that the exact recovery command works before requesting panel power off.
"$BB" timeout 4 /system/bin/cmd display power-reset 0 ||
  { log "Preflight reset failed; panel-off skipped"; exit 1; }
"$BB" timeout 8 /system/bin/sh "$BIN/abolt" wake-for "$((seconds + 28))" ||
  { log "Bridge wake lease failed; panel-off skipped"; exit 1; }
[ ! -e "$MODDIR/disable" ] && [ ! -e "$MODDIR/remove" ] || exit 1

# Install the exit handler before the only panel-off in the module.
trap 'restore' EXIT
trap 'exit 1' TERM INT
if ! "$BB" timeout 4 /system/bin/cmd display power-off 0; then
  log "Panel power-off command failed; restoring"
  exit 1
fi
log "Panel power-off requested; reset is scheduled after $seconds seconds"
while [ "$seconds" -gt 0 ] && [ ! -e "$MODDIR/disable" ] && [ ! -e "$MODDIR/remove" ]; do
  sleep 1
  seconds=$((seconds - 1))
done
restore
result=$?
trap - EXIT
exit "$result"
