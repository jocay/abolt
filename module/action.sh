#!/system/bin/sh
# KernelSU Next manager's Action button is a local panel and touch-guard reset only.
MODDIR=${0%/*}
/system/bin/cmd display power-reset 0 </dev/null >/dev/null 2>/dev/null
rc=$?
if [ -x "$MODDIR/bin/abolt" ]; then
  /system/bin/sh "$MODDIR/bin/abolt" touch-guard off </dev/null >/dev/null 2>/dev/null || true
  /system/bin/sh "$MODDIR/bin/abolt" wake-release </dev/null >/dev/null 2>/dev/null || true
fi
if [ "$rc" -eq 0 ]; then
  echo "Panel power and touch-guard reset requested"
else
  echo "Panel power reset failed (rc=$rc)" >&2
fi
exit "$rc"
