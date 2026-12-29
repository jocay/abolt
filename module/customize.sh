ui_print "- abolt P0b: local root only"
[ "$(getprop ro.build.version.sdk)" = 36 ] || abort "! Android SDK 36 is required"
[ -s "$MODPATH/bin/core-bridge.jar" ] || abort "! core-bridge.jar is missing"
set_perm "$MODPATH/service.sh" 0 0 0700
set_perm "$MODPATH/action.sh" 0 0 0700
set_perm "$MODPATH/bin" 0 0 0700
for file in abolt panel-lease.sh; do
  set_perm "$MODPATH/bin/$file" 0 0 0700
done
set_perm "$MODPATH/bin/core-bridge.jar" 0 0 0400
