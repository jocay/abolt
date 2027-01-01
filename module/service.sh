#!/system/bin/sh
MODDIR=${0%/*}
umask 077
PATH=/system/bin:/system/xbin
export PATH

[ -d "$MODDIR" ] && [ ! -L "$MODDIR" ] || exit 1
[ ! -e "$MODDIR/disable" ] && [ ! -e "$MODDIR/remove" ] || exit 0
[ -r "$MODDIR/bin/core-bridge.jar" ] || exit 1
[ -x "$MODDIR/bin/abolt-agent" ] || exit 1

RUNDIR="$MODDIR/runtime"
CONFIG=/data/adb/abolt
BB=/data/adb/ksu/bin/busybox
[ ! -L "$RUNDIR" ] && [ ! -L "$CONFIG" ] || exit 1
mkdir -p "$RUNDIR" || exit 1
mkdir -p "$CONFIG" || exit 1
chmod 700 "$RUNDIR" "$CONFIG" || exit 1
exec >>"$RUNDIR/bridge.log" 2>&1

# Only one supervisor may own the bridge and its capability at a time.
exec 9>"$RUNDIR/service.lock" || exit 1
"$BB" flock -n 9 9>&9 || exit 1
if [ ! -e "$CONFIG/bridge.key" ]; then
  "$MODDIR/bin/abolt-agent" bridge-key "$CONFIG/bridge.key" || exit 1
fi
[ ! -L "$CONFIG/bridge.key" ] && [ -f "$CONFIG/bridge.key" ] || exit 1
[ "$(wc -c <"$CONFIG/bridge.key")" -eq 64 ] || exit 1
chmod 600 "$CONFIG/bridge.key" || exit 1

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
# Only arm the first bridge. An automatic crash restart must leave the phone usable.
black=
if [ "${1:-}" = --black-screen ]; then
  black=--black-screen
elif [ ! -L "$CONFIG/startup-black" ] && [ -f "$CONFIG/startup-black" ] &&
     [ "$(cat "$CONFIG/startup-black" 2>/dev/null)" = 1 ]; then
  black=--configured-black-screen
fi
bridge_supervisor=
web_supervisor=
stop_services() {
  trap '' TERM INT HUP
  [ -z "$web_supervisor" ] || kill "$web_supervisor" 2>/dev/null
  [ -z "$bridge_supervisor" ] || kill "$bridge_supervisor" 2>/dev/null
  [ -z "$web_supervisor" ] || wait "$web_supervisor" 2>/dev/null
  [ -z "$bridge_supervisor" ] || wait "$bridge_supervisor" 2>/dev/null
  exit 0
}
trap stop_services TERM INT HUP

# Each supervisor only signals its own unreaped child; no persistent PID file is trusted.
supervise() {
  kind=$1
  child=
  stop_child() {
    if [ -n "$child" ]; then
      kill "$child" 2>/dev/null
      wait "$child" 2>/dev/null
      child=
    fi
  }
  trap 'stop_child; exit 0' TERM INT HUP
  delay=2
  while enabled; do
    if [ "$kind" = web ] && [ "$(cat "$CONFIG/web-enabled" 2>/dev/null)" = 0 ]; then
      sleep 2
      continue
    fi
    started=$(date +%s)
    revision=$(cat "$CONFIG/web-revision" 2>/dev/null)
    if [ "$kind" = bridge ]; then
      set -- serve "$CONFIG/bridge.key"
      if [ -n "$black" ]; then
        set -- "$@" "$black" "$MODDIR/bin/panel-lease.sh"
        black=
      fi
      /system/bin/app_process /system/bin --nice-name=abolt-bridge \
        dev.abolt.bridge.Main "$@" &
    else
      # The agent reads root-only configuration, then drops to UID 9999 + AID_INET itself.
      "$MODDIR/bin/abolt-agent" serve "$CONFIG" "$CONFIG/bridge.key" \
        >>"$RUNDIR/agent.log" 2>&1 &
    fi
    child=$!
    changed=0
    while enabled && kill -0 "$child" 2>/dev/null; do
      if [ "$kind" = web ] && { [ "$(cat "$CONFIG/web-enabled" 2>/dev/null)" = 0 ] ||
          [ "$(cat "$CONFIG/web-revision" 2>/dev/null)" != "$revision" ]; }; then
        changed=1
        stop_child
        break
      fi
      sleep 2
    done
    if ! enabled; then stop_child; exit 0; fi
    if [ "$changed" = 1 ]; then delay=2; continue; fi
    wait "$child"
    rc=$?
    child=
    now=$(date +%s)
    if [ "$((now - started))" -ge 60 ]; then delay=2; fi
    printf '%s %s exited (%s), retry in %ss\n' "$(date '+%F %T')" "$kind" "$rc" "$delay"
    remain=$delay
    while enabled && [ "$remain" -gt 0 ]; do
      if [ "$kind" = web ] && [ "$(cat "$CONFIG/web-revision" 2>/dev/null)" != "$revision" ]; then break; fi
      sleep 1
      remain=$((remain - 1))
    done
    delay=$((delay * 2))
    [ "$delay" -le 60 ] || delay=60
  done
}

enabled || exit 0
supervise bridge &
bridge_supervisor=$!
supervise web &
web_supervisor=$!
while enabled && kill -0 "$bridge_supervisor" 2>/dev/null && kill -0 "$web_supervisor" 2>/dev/null; do
  sleep 2
done
stop_services
