package dev.abolt.bridge;

import android.content.Context;
import android.hardware.input.InputManager;
import android.os.SystemClock;
import android.view.InputDevice;

import org.json.JSONArray;
import org.json.JSONObject;

import java.lang.reflect.Method;
import java.util.LinkedHashSet;
import java.util.Set;

/**
 * Explicitly disables non-virtual physical touchscreen input devices while the primary panel is
 * powered off, preventing stray touches or touch-controller wake gestures on ROMs that keep
 * touch active during panel power-off. Virtual displays and hardware keys stay untouched.
 */
final class TouchGuard {
    private final InputManager inputManager;
    private final Method disableMethod;
    private final Method enableMethod;
    private final Object lock = new Object();
    private final Set<Integer> guardedDeviceIds = new LinkedHashSet<>();
    private boolean active;

    TouchGuard(Context context) throws Exception {
        this.inputManager = context.getSystemService(InputManager.class);
        if (this.inputManager == null) {
            throw new IllegalStateException("InputManager service is unavailable");
        }
        this.disableMethod = InputManager.class.getMethod("disableInputDevice", int.class);
        this.enableMethod = InputManager.class.getMethod("enableInputDevice", int.class);
    }

    private static boolean isPhysicalTouchscreen(InputDevice device) {
        if (device == null || device.isVirtual()) return false;
        return (device.getSources() & InputDevice.SOURCE_TOUCHSCREEN) == InputDevice.SOURCE_TOUCHSCREEN;
    }

    /**
     * Re-enable any physical touchscreen left disabled (e.g., after an abrupt process crash).
     */
    void restoreAllPhysicalTouchscreens() {
        if (!disableGuard()) System.err.println("abolt could not confirm physical touchscreen recovery");
    }

    JSONObject enableGuard() throws Exception {
        synchronized (lock) {
            try {
                int[] ids = inputManager.getInputDeviceIds();
                if (ids == null) throw new IllegalStateException("No input devices available");
                for (int id : ids) {
                    InputDevice dev = inputManager.getInputDevice(id);
                    if (!isPhysicalTouchscreen(dev)) continue;
                    guardedDeviceIds.add(id);
                    disableMethod.invoke(inputManager, id);
                }
                active = true;
                awaitTouchState(guardedDeviceIds, false, 200);
                if (!protectedPanel()) throw new IllegalStateException("Physical touch guard not confirmed");
                return status();
            } catch (Exception e) {
                disableGuard();
                throw e;
            }
        }
    }

    // Keep unconfirmed device IDs for a retry. A successful Binder call alone
    // does not mean Android has finished enabling the touchscreen.
    boolean disableGuard() {
        synchronized (lock) {
            try {
                int[] ids = inputManager.getInputDeviceIds();
                if (ids != null) {
                    for (int id : ids) {
                        InputDevice dev = inputManager.getInputDevice(id);
                        if (isPhysicalTouchscreen(dev) && !dev.isEnabled()) guardedDeviceIds.add(id);
                    }
                }
                for (int id : guardedDeviceIds) {
                    if (!isPhysicalTouchscreen(inputManager.getInputDevice(id))) continue;
                    try {
                        enableMethod.invoke(inputManager, id);
                    } catch (Exception e) {
                        System.err.printf("abolt touch-guard failed to enable device %d: %s%n", id, e.getMessage());
                    }
                }
                awaitTouchState(guardedDeviceIds, true, 200);
                guardedDeviceIds.removeIf(id -> {
                    InputDevice dev = inputManager.getInputDevice(id);
                    return !isPhysicalTouchscreen(dev) || dev.isEnabled();
                });
                return ids != null && guardedDeviceIds.isEmpty();
            } catch (RuntimeException e) {
                System.err.println("abolt touch-guard could not verify recovery: " + e.getMessage());
                return false;
            } finally {
                active = !guardedDeviceIds.isEmpty();
            }
        }
    }

    private void awaitTouchState(Set<Integer> ids, boolean expectedEnabled, long timeoutMs) {
        if (ids.isEmpty()) return;
        long deadline = SystemClock.elapsedRealtime() + timeoutMs;
        while (SystemClock.elapsedRealtime() < deadline) {
            boolean allMatched = true;
            for (int id : ids) {
                InputDevice dev = inputManager.getInputDevice(id);
                if (dev != null && dev.isEnabled() != expectedEnabled) {
                    allMatched = false;
                    break;
                }
            }
            if (allMatched) return;
            SystemClock.sleep(15);
        }
    }

    boolean protectedPanel() {
        synchronized (lock) {
            if (!active || guardedDeviceIds.isEmpty()) return false;
            int[] ids = inputManager.getInputDeviceIds();
            if (ids == null) return false;
            boolean found = false;
            for (int id : ids) {
                InputDevice dev = inputManager.getInputDevice(id);
                if (!isPhysicalTouchscreen(dev)) continue;
                if (!guardedDeviceIds.contains(id) || dev.isEnabled()) return false;
                found = true;
            }
            return found;
        }
    }

    JSONObject status() throws Exception {
        synchronized (lock) {
            JSONArray devices = new JSONArray();
            int[] ids = inputManager.getInputDeviceIds();
            if (ids != null) {
                for (int id : ids) {
                    InputDevice dev = inputManager.getInputDevice(id);
                    if (!isPhysicalTouchscreen(dev)) continue;
                    devices.put(new JSONObject()
                            .put("id", id)
                            .put("name", dev.getName())
                            .put("enabled", dev.isEnabled())
                            .put("guarded", guardedDeviceIds.contains(id)));
                }
            }
            return new JSONObject()
                    .put("active", active)
                    .put("guarded_count", guardedDeviceIds.size())
                    .put("physical_touchscreens", devices);
        }
    }
}
