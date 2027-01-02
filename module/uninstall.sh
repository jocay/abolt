#!/system/bin/sh
umask 077
PATH=/system/bin:/system/xbin
export PATH

BB=/data/adb/ksu/bin/busybox
if [ -x "$BB" ] && "$BB" --list | grep -qx timeout; then
  "$BB" timeout 4 /system/bin/cmd display power-reset 0 </dev/null >/dev/null 2>&1 || :
else
  /system/bin/cmd display power-reset 0 </dev/null >/dev/null 2>&1 || :
fi

if [ ! -L /data/adb/abolt ] && [ -d /data/adb/abolt ]; then
  rm -rf /data/adb/abolt
fi
