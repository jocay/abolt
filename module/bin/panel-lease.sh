#!/system/bin/sh
# Timed test (nohup) or watchdog for the opt-in startup panel worker.
umask 077
PATH=/system/bin:/system/xbin
export PATH
BB=/data/adb/ksu/bin/busybox
BIN=${0%/*}
MODDIR="$BIN/.."
RUNDIR="$MODDIR/runtime"

[ "$(/system/bin/id -u)" = 0 ] && [ "$#" -eq 1 ] || exit 1
seconds=$1
if [ "$seconds" != startup ]; then
  case "$seconds" in ''|*[!0-9]*|0*|????*) exit 2 ;; esac
  [ "$seconds" -ge 5 ] && [ "$seconds" -le 120 ] || exit 2
fi

log() { printf '%s %s\n' "$(date '+%F %T')" "$*" >&2; }
# Android mksh sets FD_CLOEXEC on exec-opened FDs >= 3; 9>&9 passes fd 9 to flock.
exec 9>"$RUNDIR/panel.lock" || exit 1
"$BB" flock -n 9 9>&9 || { log "Another panel test is active or the lock failed"; exit 1; }
[ ! -e "$MODDIR/disable" ] && [ ! -e "$MODDIR/remove" ] || exit 1

# /system/bin/cmd forwards fds 0/1/2 over Binder to system_server, which SELinux
# denies writing to panel.log (system_file). Always bind cmd stdio to /dev/null.
display_cmd() {
  "$BB" timeout 4 /system/bin/cmd display "$@" </dev/null >/dev/null 2>/dev/null
}

restore() {
  trap '' TERM INT HUP
  panel_ok=0
  for attempt in 1 2 3; do
    if display_cmd power-reset 0; then
      log "Panel power reset requested (attempt $attempt)"
      panel_ok=1
      break
    fi
    sleep 1
  done
  if [ "$panel_ok" -ne 1 ]; then
    log "Panel reset command failed. Use the manual recovery path."
  fi
  # The bridge may still be restarting when the watchdog sees EOF.
  touch_ok=0
  wake_ok=0
  for attempt in 1 2 3; do
    if [ "$touch_ok" -eq 0 ] && "$BB" timeout 4 /system/bin/sh "$BIN/abolt" touch-guard off </dev/null >/dev/null 2>&1; then
      touch_ok=1
    fi
    if [ "$wake_ok" -eq 0 ] && "$BB" timeout 4 /system/bin/sh "$BIN/abolt" wake-release </dev/null >/dev/null 2>&1; then
      wake_ok=1
    fi
    if [ "$touch_ok" -eq 1 ] && [ "$wake_ok" -eq 1 ]; then break; fi
    [ "$attempt" = 3 ] || sleep 1
  done
  log "Recovery results: panel=$panel_ok touch=$touch_ok wake=$wake_ok"
  [ "$panel_ok" -eq 1 ] && [ "$touch_ok" -eq 1 ] && [ "$wake_ok" -eq 1 ]
}

# Require that the exact recovery command works before requesting panel power off.
display_cmd power-reset 0
rc=$?
if [ "$rc" -ne 0 ]; then
  log "Preflight reset failed (rc=$rc); panel-off skipped"
  exit 1
fi
if [ "$seconds" = startup ]; then
  # A pipe to the bridge acts as a lease. A dead or stalled bridge cannot
  # leave the display override in force. Only stdout carries the ready byte.
  trap 'restore' EXIT
  trap 'exit 1' TERM INT HUP
  printf R || exit 1
  while [ ! -e "$MODDIR/disable" ] && [ ! -e "$MODDIR/remove" ] &&
        IFS= read -r -t 12 pulse; do
    case "$pulse" in
      keep) continue ;;
      restored) trap - EXIT; exit 0 ;;
      *) break ;;
    esac
  done
  log "Startup panel lease expired; restoring"
  exit 1
fi
"$BB" timeout 8 /system/bin/sh "$BIN/abolt" wake-for "$((seconds + 28))" ||
  { log "Bridge wake lease failed; panel-off skipped"; exit 1; }
[ ! -e "$MODDIR/disable" ] && [ ! -e "$MODDIR/remove" ] || exit 1

# Install the exit handler before touching physical touch-guard or panel power.
trap 'restore' EXIT
trap 'exit 1' TERM INT

if ! "$BB" timeout 4 /system/bin/sh "$BIN/abolt" touch-guard on >/dev/null 2>&1; then
  log "Physical touch-guard enable failed; panel-off skipped"
  exit 1
fi
log "Physical touch-guard enabled"

display_cmd power-off 0
rc=$?
if [ "$rc" -ne 0 ]; then
  log "Panel power-off command failed (rc=$rc); restoring"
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
