#!/system/bin/sh
# KernelSU Next manager's Action button is a local panel and touch-guard reset only.
MODDIR=${0%/*}
if [ -r "$MODDIR/bin/abolt" ] && /system/bin/sh "$MODDIR/bin/abolt" panel-restore </dev/null; then
  echo "Panel power reset requested, touch restored and wake lease released"
  exit 0
fi
# Keep a path to the panel even with a broken CLI or an unavailable bridge.
/system/bin/cmd display power-reset 0 </dev/null >/dev/null 2>/dev/null
echo "Recovery incomplete. Check panel, touch and wake state." >&2
exit 1
