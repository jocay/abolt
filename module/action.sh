#!/system/bin/sh
# KernelSU Next manager's Action button is a local panel reset only.
/system/bin/cmd display power-reset 0 </dev/null >/dev/null 2>/dev/null
rc=$?
if [ "$rc" -eq 0 ]; then
  echo "Panel power reset requested"
else
  echo "Panel power reset failed (rc=$rc)" >&2
fi
exit "$rc"
