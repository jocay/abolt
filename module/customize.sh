ui_print "- abolt 0.4.2-p4.2: WebView touch input, filtered controls, compact screenshots and HTTP(S) URL launching"
[ "$(getprop ro.build.version.sdk)" = 36 ] || abort "! Android SDK 36 is required"
[ "$(getprop ro.product.cpu.abi)" = arm64-v8a ] || abort "! arm64-v8a is required"
[ -s "$MODPATH/bin/core-bridge.jar" ] || abort "! core-bridge.jar is missing"
[ -s "$MODPATH/bin/abolt-agent" ] || abort "! abolt-agent is missing"
set_perm "$MODPATH/service.sh" 0 0 0700
set_perm "$MODPATH/action.sh" 0 0 0700
set_perm "$MODPATH/uninstall.sh" 0 0 0700
set_perm "$MODPATH/bin" 0 0 0700
for file in abolt panel-lease.sh abolt-agent; do
  set_perm "$MODPATH/bin/$file" 0 0 0700
done
set_perm "$MODPATH/bin/core-bridge.jar" 0 0 0400
if [ -d "$MODPATH/webroot" ]; then
  set_perm_recursive "$MODPATH/webroot" 0 0 0755 0644
fi

# Kept outside the replaceable module directory; upgrading preserves address and TLS identity.
ABOLT_CONFIG=/data/adb/abolt
[ ! -L "$ABOLT_CONFIG" ] || abort "! Configuration directory must not be a symlink"
mkdir -p "$ABOLT_CONFIG" || abort "! Cannot create configuration directory"
set_perm "$ABOLT_CONFIG" 0 0 0700
old_prop=/data/adb/modules/abolt/module.prop
if [ ! -L "$old_prop" ] && [ -f "$old_prop" ]; then
  old_version=$(sed -n 's/^version=//p' "$old_prop")
  case "$old_version" in ''|*[!a-zA-Z0-9._+-]*) old_version=unknown ;; esac
  ui_print "- Upgrading from $old_version to 0.4.2-p4.2"
fi

for tmp in "$ABOLT_CONFIG"/.write.* "$ABOLT_CONFIG"/.abolt-*; do
  if [ ! -L "$tmp" ] && [ -f "$tmp" ]; then
    rm -f "$tmp" || abort "! Cannot clean up temporary configuration"
  fi
done
for name in listen public-origin web-tls.pem bridge.key mcp.sha256 web-token.bin ai.hold human.managed \
    startup-black unattended lock-policy web-enabled web-revision config.version; do
  path="$ABOLT_CONFIG/$name"
  [ ! -L "$path" ] || abort "! Configuration must not be a symlink: $name"
  if [ -e "$path" ]; then
    [ -f "$path" ] || abort "! Expected a regular file: $name"
    set_perm "$path" 0 0 0600
  fi
done
tmp=$(mktemp "$ABOLT_CONFIG/.write.XXXXXX") || abort "! Cannot stage config.version"
printf '4\n' >"$tmp" || abort "! Cannot write config.version"
set_perm "$tmp" 0 0 0600
mv -f "$tmp" "$ABOLT_CONFIG/config.version" || abort "! Cannot install config.version"

# Empty credential stores are created even when the corresponding feature is off.
listen=$(cat "$ABOLT_CONFIG/listen" 2>/dev/null)
case "$listen" in ''|*[!0-9.]*) listen=127.0.0.1 ;; esac
tls=no
mcp=no
password=no
unattended=off
startup=off
[ ! -s "$ABOLT_CONFIG/web-tls.pem" ] || tls=yes
[ ! -s "$ABOLT_CONFIG/mcp.sha256" ] || mcp=yes
[ ! -s "$ABOLT_CONFIG/web-token.bin" ] || password=yes
case "$(cat "$ABOLT_CONFIG/unattended" 2>/dev/null)" in 1|1\ *) unattended=on ;; esac
[ "$(cat "$ABOLT_CONFIG/startup-black" 2>/dev/null)" != 1 ] || startup=on
ui_print "- Configuration: listen=$listen TLS=$tls MCP=$mcp web-password=$password"
ui_print "- Unattended=$unattended startup-black=$startup"
ui_print "- After reboot: abolt listen PHONE_LAN_IP, then abolt pair"
ui_print "- Check readiness in one command: abolt doctor"
ui_print "- Optional fixed web password: abolt web-token set"
ui_print "- Optional MCP access: abolt mcp-status / mcp-token / mcp-revoke"
ui_print "- Startup panel off is opt-in: abolt startup-black on|off|status"
ui_print "- Unattended wake mode is opt-in: abolt unattended on|off|status"
ui_print "- Hold both volume keys for 0.5 s to restore the panel"
