#!/system/bin/sh
MODDIR=${0%/*}
umask 077
PATH=/system/bin:/system/xbin
export PATH

[ -d "$MODDIR" ] && [ ! -L "$MODDIR" ] || exit 1
[ ! -e "$MODDIR/disable" ] && [ ! -e "$MODDIR/remove" ] || exit 0
[ -r "$MODDIR/bin/core-bridge.jar" ] || exit 1

RUNDIR="$MODDIR/runtime"
mkdir -p "$RUNDIR" || exit 1
exec >>"$RUNDIR/bridge.log" 2>&1

enabled() {
  [ ! -e "$MODDIR/disable" ] && [ ! -e "$MODDIR/remove" ]
}

# Start only after the Android display and window services are published.
while enabled; do
  if [ "$(getprop sys.boot_completed)" = 1 ] &&
     service check SurfaceFlinger | grep -q ': found' &&
     service check window | grep -q ': found' &&
     service check display | grep -q ': found'; then
    break
  fi
  sleep 2
done

export CLASSPATH="$MODDIR/bin/core-bridge.jar"
child=
stop_bridge() {
  if [ -n "$child" ]; then
    kill "$child" 2>/dev/null
    wait "$child" 2>/dev/null
  fi
  exit 0
}
trap stop_bridge TERM INT HUP

delay=2
while enabled; do
  started=$(date +%s)
  /system/bin/app_process /system/bin --nice-name=abolt-bridge dev.abolt.bridge.Main serve &
  child=$!
  while enabled && kill -0 "$child" 2>/dev/null; do
    sleep 2
  done
  enabled || stop_bridge
  wait "$child"
  rc=$?
  child=
  now=$(date +%s)
  if [ "$((now - started))" -ge 60 ]; then
    delay=2
  fi
  printf '%s bridge exited (%s), retry in %ss\n' "$(date '+%F %T')" "$rc" "$delay"
  remain=$delay
  while enabled && [ "$remain" -gt 0 ]; do
    sleep 1
    remain=$((remain - 1))
  done
  delay=$((delay * 2))
  [ "$delay" -le 60 ] || delay=60
done
