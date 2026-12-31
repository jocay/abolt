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
        synchronized (lock) {
            int[] ids = inputManager.getInputDeviceIds();
            if (ids != null) {
                for (int id : ids) {
                    InputDevice dev = inputManager.getInputDevice(id);
                    if (isPhysicalTouchscreen(dev) && !dev.isEnabled()) {
                        try {
                            enableMethod.invoke(inputManager, id);
                            System.err.printf("abolt touch-guard restored leftover disabled device %d (%s)%n",
                                    id, dev.getName());
                        } catch (Exception e) {
                            System.err.printf("abolt touch-guard failed to restore device %d: %s%n",
                                    id, e.getMessage());
                        }
                    }
                }
            }
            guardedDeviceIds.clear();
            active = false;
        }
    }

    JSONObject enableGuard() throws Exception {
        synchronized (lock) {
            int[] ids = inputManager.getInputDeviceIds();
            if (ids != null) {
                for (int id : ids) {
                    InputDevice dev = inputManager.getInputDevice(id);
                    if (!isPhysicalTouchscreen(dev)) continue;
                    disableMethod.invoke(inputManager, id);
                    guardedDeviceIds.add(id);
                }
            }
            active = true;
            awaitTouchState(guardedDeviceIds, false, 200);
            return status();
        }
    }

    JSONObject disableGuard() {
        synchronized (lock) {
            Set<Integer> toEnable = new LinkedHashSet<>(guardedDeviceIds);
            int[] ids = inputManager.getInputDeviceIds();
            if (ids != null) {
                for (int id : ids) {
                    InputDevice dev = inputManager.getInputDevice(id);
                    if (isPhysicalTouchscreen(dev) && !dev.isEnabled()) {
                        toEnable.add(id);
                    }
                }
            }
            for (int id : toEnable) {
                try {
                    enableMethod.invoke(inputManager, id);
                } catch (Exception e) {
                    System.err.printf("abolt touch-guard failed to enable device %d: %s%n",
                            id, e.getMessage());
                }
            }
            guardedDeviceIds.clear();
            active = false;
            awaitTouchState(toEnable, true, 200);
            try {
                return status();
            } catch (Exception e) {
                return new JSONObject();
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
