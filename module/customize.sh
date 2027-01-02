ui_print "- abolt P2.5: read-only live AI watch / MCP handback / unattended mode"
[ "$(getprop ro.build.version.sdk)" = 36 ] || abort "! Android SDK 36 is required"
[ "$(getprop ro.product.cpu.abi)" = arm64-v8a ] || abort "! arm64-v8a is required"
[ -s "$MODPATH/bin/core-bridge.jar" ] || abort "! core-bridge.jar is missing"
[ -s "$MODPATH/bin/abolt-agent" ] || abort "! abolt-agent is missing"
set_perm "$MODPATH/service.sh" 0 0 0700
set_perm "$MODPATH/action.sh" 0 0 0700
set_perm "$MODPATH/bin" 0 0 0700
for file in abolt panel-lease.sh abolt-agent; do
  set_perm "$MODPATH/bin/$file" 0 0 0700
done
set_perm "$MODPATH/bin/core-bridge.jar" 0 0 0400

# Kept outside the replaceable module directory; upgrading preserves address and TLS identity.
[ ! -L /data/adb/abolt ] || abort "! Configuration directory must not be a symlink"
mkdir -p /data/adb/abolt || abort "! Cannot create configuration directory"
set_perm /data/adb/abolt 0 0 0700
ui_print "- Default address: https://127.0.0.1:8443 (local only)"
ui_print "- After reboot: abolt listen PHONE_LAN_IP, then abolt pair"
ui_print "- Check readiness in one command: abolt doctor"
ui_print "- Optional fixed web password: abolt web-token set"
ui_print "- Optional MCP access: abolt mcp-status / mcp-token / mcp-revoke"
ui_print "- Startup panel off is opt-in: abolt startup-black on|off|status"
ui_print "- Unattended wake mode is opt-in: abolt unattended on|off|status"
ui_print "- Hold both volume keys for 0.5 s to restore the panel"
