#!/system/bin/sh
MODDIR=${0%/*}
umask 077
PATH=/system/bin:/system/xbin
export PATH

[ -d "$MODDIR" ] && [ ! -L "$MODDIR" ] || exit 1
RUNDIR="$MODDIR/runtime"
CONFIG=/data/adb/abolt
BB=/data/adb/ksu/bin/busybox
MAX_LOG_BYTES=1048576

enabled() {
  [ ! -e "$MODDIR/disable" ] && [ ! -e "$MODDIR/remove" ]
}

safe_file() {
  [ ! -L "$1" ] && { [ ! -e "$1" ] || [ -f "$1" ]; }
}

# The subshell owns the lock until rename. Pass the fd explicitly through mksh.
set_state() (
  safe_file "$RUNDIR/state.lock" || exit 1
  exec 7>"$RUNDIR/state.lock" || exit 1
  "$BB" flock 7 7>&7 || exit 1
  state="$RUNDIR/supervisor.state"
  safe_file "$state" || exit 1
  source_file=$state
  if [ "$1" = boot_started_at ] || [ ! -f "$state" ]; then source_file=/dev/null; fi
  tmp=$("$BB" mktemp "$RUNDIR/.state.XXXXXX") || exit 1
  # Only known numeric fields may survive a read/modify/write cycle.
  "$BB" awk -F= -v key="$1" -v value="$2" -v rc="${3:-}" -v at="${4:-}" '
    BEGIN {
      n = split("boot_started_at bridge_restarts bridge_last_exit bridge_last_exit_at web_restarts web_last_exit web_last_exit_at panel_recoveries last_log_rotate_at", keys, " ")
    }
    NF == 2 && $2 ~ /^[0-9]+$/ { state[$1] = $2 }
    END {
      if (value == "increment") state[key]++
      else state[key] = value
      if (rc != "") {
        sub(/_restarts$/, "", key)
        state[key "_last_exit"] = rc
        state[key "_last_exit_at"] = at
      }
      for (i = 1; i <= n; i++) printf "%s=%.0f\n", keys[i], state[keys[i]] + 0
    }' "$source_file" >"$tmp" &&
    chmod 600 "$tmp" && mv -f "$tmp" "$state" || { rm -f "$tmp"; exit 1; }
)

# A restart and its exit details are published in the same snapshot.
inc_state() {
  set_state "$1" increment "${2:-}" "${3:-}"
}

rotate_log() {
  file=$1
  safe_file "$file" || return 1
  [ -s "$file" ] || return 0
  if [ "$2" != force ]; then
    size=$("$BB" stat -c %s "$file") || return 1
    [ "$size" -ge "$MAX_LOG_BYTES" ] || return 0
  fi
  for archive in "$file.1" "$file.2" "$file.3"; do
    safe_file "$archive" || return 1
  done
  if [ -f "$file.2" ]; then mv -f "$file.2" "$file.3" || return 1; fi
  if [ -f "$file.1" ]; then mv -f "$file.1" "$file.2" || return 1; fi
  # Preserve the inode held by all O_APPEND writers.
  cp "$file" "$file.1" && chmod 600 "$file.1" && : >"$file" || return 1
  rotated=$((rotated + 1))
}

rotate_all_logs() (
  safe_file "$RUNDIR/logrotate.lock" || exit 1
  exec 8>"$RUNDIR/logrotate.lock" || exit 1
  # Some BusyBox builds only implement blocking and nonblocking flock.
  if "$BB" flock --help 2>&1 | grep -q -- '-w'; then
    "$BB" flock -w 5 8 8>&8 || exit 1
  else
    remaining=5
    until "$BB" flock -n 8 8>&8; do
      [ "$remaining" -gt 0 ] || exit 1
      sleep 1
      remaining=$((remaining - 1))
    done
  fi
  rotated=0
  failed=0
  for log in bridge agent panel; do
    if ! rotate_log "$RUNDIR/$log.log" "$1"; then
      printf 'Cannot rotate %s.log\n' "$log" >&2
      failed=$((failed + 1))
    fi
  done
  if [ "$rotated" -gt 0 ]; then
    set_state last_log_rotate_at "$(date +%s)" || exit 1
  fi
  if [ "$1" = force ]; then
    printf 'Logs: rotated=%s skipped=%s failed=%s\n' "$rotated" "$((3 - rotated - failed))" "$failed"
  fi
  [ "$failed" -eq 0 ]
)

# Private entry point for "abolt logs rotate". Never start a second supervisor.
if [ "${1:-}" = --rotate-logs ]; then
  [ ! -L "$RUNDIR" ] && mkdir -p "$RUNDIR" && chmod 700 "$RUNDIR" || exit 1
  rotate_all_logs force || { echo "Log rotation failed" >&2; exit 1; }
  exit 0
fi

enabled || exit 0
[ -r "$MODDIR/bin/core-bridge.jar" ] || exit 1
[ -x "$MODDIR/bin/abolt-agent" ] || exit 1
[ ! -L "$RUNDIR" ] && [ ! -L "$CONFIG" ] || exit 1
mkdir -p "$RUNDIR" || exit 1
mkdir -p "$CONFIG" || exit 1
chmod 700 "$RUNDIR" "$CONFIG" || exit 1
safe_file "$RUNDIR/bridge.log" && safe_file "$RUNDIR/agent.log" &&
  safe_file "$RUNDIR/panel.log" && safe_file "$RUNDIR/service.lock" || exit 1
exec >>"$RUNDIR/bridge.log" 2>&1

# Only one supervisor may own the bridge and its capability at a time.
exec 9>"$RUNDIR/service.lock" || exit 1
"$BB" flock -n 9 9>&9 || exit 1
set_state boot_started_at "$(date +%s)" || exit 1
rotate_all_logs auto
safe_file "$CONFIG/bridge.key" || exit 1
if [ ! -e "$CONFIG/bridge.key" ]; then
  "$MODDIR/bin/abolt-agent" bridge-key "$CONFIG/bridge.key" || exit 1
fi
[ ! -L "$CONFIG/bridge.key" ] && [ -f "$CONFIG/bridge.key" ] || exit 1
[ "$(wc -c <"$CONFIG/bridge.key")" -eq 64 ] || exit 1
chmod 600 "$CONFIG/bridge.key" || exit 1

reset_panel() {
  if "$BB" --list | grep -qx timeout; then
    "$BB" timeout 4 /system/bin/cmd display power-reset 0 </dev/null >/dev/null 2>&1
  else
    /system/bin/cmd display power-reset 0 </dev/null >/dev/null 2>&1
  fi
}

bridge_supervisor=
web_supervisor=
stop_services() {
  trap '' TERM INT HUP
  [ -z "$web_supervisor" ] || kill "$web_supervisor" 2>/dev/null
  [ -z "$bridge_supervisor" ] || kill "$bridge_supervisor" 2>/dev/null
  [ -z "$web_supervisor" ] || wait "$web_supervisor" 2>/dev/null
  [ -z "$bridge_supervisor" ] || wait "$bridge_supervisor" 2>/dev/null
  if ! enabled; then reset_panel; fi
  exit 0
}
trap stop_services TERM INT HUP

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

config_value() {
  [ ! -L "$CONFIG/$1" ] && [ -f "$CONFIG/$1" ] && cat "$CONFIG/$1" 2>/dev/null
}

web_current() {
  [ "$(config_value web-enabled)" != 0 ] && [ "$(config_value web-revision)" = "$revision" ]
}

address_ready() {
  ip -o -4 addr show 2>/dev/null | "$BB" awk -v wanted="$1" '
    { split($4, address, "/"); if (address[1] == wanted) found = 1 }
    END { exit !found }'
}

wait_for_address() {
  safe_file "$CONFIG/listen" || return 1
  listen=127.0.0.1
  if [ -f "$CONFIG/listen" ]; then
    listen=$(sed 's/^[[:space:]]*//;s/[[:space:]]*$//' "$CONFIG/listen") || return 1
    # The agent defaults a missing file to loopback but rejects an empty one.
    if [ -z "$listen" ]; then
      listen=127.0.0.1
      tmp=$("$BB" mktemp "$CONFIG/.write.XXXXXX") || return 1
      printf '%s\n' "$listen" >"$tmp" && chmod 600 "$tmp" &&
        web_current && safe_file "$CONFIG/listen" &&
        ! grep -q '[^[:space:]]' "$CONFIG/listen" &&
        mv -f "$tmp" "$CONFIG/listen" || { rm -f "$tmp"; return 1; }
    fi
  fi
  [ "$listen" != 127.0.0.1 ] || return 0
  address_ready "$listen" && return 0
  printf '%s web waiting for configured IPv4 address\n' "$(date '+%F %T')"
  while enabled && web_current; do
    sleep 2
    address_ready "$listen" && return 0
  done
  return 1
}

# Each supervisor only signals its own unreaped child; no persistent PID file is trusted.
supervise() {
  kind=$1
  child=
  stop_child() {
    if [ -n "$child" ]; then
      kill "$child" 2>/dev/null
      grace=5
      while [ "$grace" -gt 0 ] && kill -0 "$child" 2>/dev/null; do
        sleep 1
        grace=$((grace - 1))
      done
      if kill -0 "$child" 2>/dev/null; then kill -9 "$child" 2>/dev/null; fi
      wait "$child" 2>/dev/null
      child=
    fi
  }
  trap 'trap "" TERM INT HUP; stop_child; exit 0' TERM INT HUP
  delay=2
  while enabled; do
    if [ "$kind" = web ]; then
      if [ "$(config_value web-enabled)" = 0 ]; then sleep 2; continue; fi
      revision=$(config_value web-revision)
      if ! wait_for_address; then
        delay=2
        if enabled && web_current; then sleep 2; fi
        continue
      fi
    fi
    rotate_all_logs auto
    enabled || break
    if [ "$kind" = web ] && ! web_current; then delay=2; continue; fi
    started=$(date +%s)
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
      safe_file "$RUNDIR/agent.log" || exit 1
      tz=$(getprop persist.sys.timezone 2>/dev/null || true)
      TZ="$tz" "$MODDIR/bin/abolt-agent" serve "$CONFIG" "$CONFIG/bridge.key" \
        >>"$RUNDIR/agent.log" 2>&1 &
    fi
    child=$!
    changed=0
    while enabled && kill -0 "$child" 2>/dev/null; do
      if [ "$kind" = web ] && ! web_current; then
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
    enabled || exit 0
    if [ "$kind" = web ] && ! web_current; then delay=2; continue; fi
    now=$(date +%s)
    if [ "$kind" = bridge ]; then
      reset_panel
      inc_state panel_recoveries
    fi
    inc_state "${kind}_restarts" "$rc" "$now"
    if [ "$((now - started))" -ge 60 ]; then delay=2; fi
    printf '%s %s exited (%s), retry in %ss\n' "$(date '+%F %T')" "$kind" "$rc" "$delay"
    remain=$delay
    while enabled && [ "$remain" -gt 0 ]; do
      if [ "$kind" = web ] && ! web_current; then delay=2; continue 2; fi
      sleep 1
      remain=$((remain - 1))
    done
    delay=$((delay * 2))
    [ "$delay" -le 60 ] || delay=60
  done
}

enabled || stop_services
supervise bridge &
bridge_supervisor=$!
supervise web &
web_supervisor=$!
ticks=0
while enabled && kill -0 "$bridge_supervisor" 2>/dev/null && kill -0 "$web_supervisor" 2>/dev/null; do
  sleep 2
  ticks=$((ticks + 1))
  if [ "$ticks" -ge 30 ]; then
    ticks=0
    rotate_all_logs auto
  fi
done
stop_services
