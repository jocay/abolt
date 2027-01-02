package dev.abolt.bridge;

import android.os.PowerManager;
import android.os.SystemClock;

import org.json.JSONObject;

import java.io.File;
import java.io.IOException;
import java.lang.reflect.Method;
import java.nio.file.Files;
import java.nio.file.LinkOption;
import java.nio.file.Path;
import java.util.concurrent.TimeUnit;

/**
 * Manages opt-in unattended keep-awake, on-demand wake recovery, and idle release.
 * Completely independent from startup-black and TouchGuard; never bypasses Android
 * credential/keyguard policy or keeps a physical panel powered off.
 */
final class UnattendedController implements AutoCloseable {
    interface UnlockCheck {
        boolean readyForUnattended() throws Exception;
    }

    private static final Path CONFIG_PATH = Path.of("/data/adb/abolt/unattended");
    static final int DEFAULT_IDLE_TIMEOUT_SEC = 180;
    private static final int MIN_IDLE_TIMEOUT_SEC = 30;
    private static final int MAX_IDLE_TIMEOUT_SEC = 1800;
    // Bounded timed WakeLock slice so an abrupt SIGKILL always auto-releases.
    private static final long LEASE_SLICE_MS = 45_000L;
    private static final long RENEW_INTERVAL_MS = 15_000L;
    private static final long WAKE_WAIT_MS = 2_000L;
    private static final long DISPLAY_WAIT_MS = 1_500L;

    private final PowerManager power;
    private final PowerManager.WakeLock wake;
    private final UnlockCheck unlockCheck;
    private final Object lock = new Object();
    private final Thread keeper;

    private boolean enabled;
    private int idleTimeoutSec = DEFAULT_IDLE_TIMEOUT_SEC;
    private boolean active;
    private long idleDeadlineElapsed;
    private long lastRenewElapsed;
    private long wakeups;
    private volatile boolean closed;

    @SuppressWarnings("deprecation")
    UnattendedController(PowerManager power, UnlockCheck unlockCheck) {
        this.power = power;
        this.unlockCheck = unlockCheck;
        this.wake = power.newWakeLock(
                PowerManager.SCREEN_DIM_WAKE_LOCK | PowerManager.ACQUIRE_CAUSES_WAKEUP,
                "abolt:unattended");
        this.wake.setReferenceCounted(false);
        loadConfigLocked();
        this.keeper = new Thread(this::keepLoop, "abolt-unattended");
        this.keeper.setDaemon(true);
        this.keeper.start();
    }

    private record Config(boolean enabled, int idleTimeoutSec) { }

    private static Config readConfig() {
        try {
            if (!Files.isRegularFile(CONFIG_PATH, LinkOption.NOFOLLOW_LINKS)
                    || Files.size(CONFIG_PATH) > 32) {
                return new Config(false, DEFAULT_IDLE_TIMEOUT_SEC);
            }
            String raw = Files.readString(CONFIG_PATH).trim();
            if (raw.isEmpty()) return new Config(false, DEFAULT_IDLE_TIMEOUT_SEC);
            String[] parts = raw.split("\\s+");
            if (!"1".equals(parts[0])) return new Config(false, DEFAULT_IDLE_TIMEOUT_SEC);
            int timeout = DEFAULT_IDLE_TIMEOUT_SEC;
            if (parts.length >= 2) {
                try {
                    int parsed = Integer.parseInt(parts[1]);
                    if (parsed >= MIN_IDLE_TIMEOUT_SEC && parsed <= MAX_IDLE_TIMEOUT_SEC) {
                        timeout = parsed;
                    }
                } catch (NumberFormatException ignored) {
                }
            }
            return new Config(true, timeout);
        } catch (IOException | SecurityException e) {
            return new Config(false, DEFAULT_IDLE_TIMEOUT_SEC);
        }
    }

    private void loadConfigLocked() {
        Config cfg = readConfig();
        enabled = cfg.enabled;
        idleTimeoutSec = cfg.idleTimeoutSec;
        if (!enabled) {
            releaseLocked();
        }
    }

    JSONObject reload() throws Exception {
        synchronized (lock) {
            loadConfigLocked();
            lock.notifyAll();
            return statusLocked();
        }
    }

    boolean isEnabled() {
        synchronized (lock) {
            return enabled;
        }
    }

    boolean isHeld() {
        synchronized (lock) {
            return wake.isHeld();
        }
    }

    boolean releaseLease() {
        synchronized (lock) {
            boolean ok = releaseLocked();
            lock.notifyAll();
            return ok;
        }
    }

    private boolean releaseLocked() {
        active = false;
        idleDeadlineElapsed = 0;
        lastRenewElapsed = 0;
        if (wake.isHeld()) {
            try {
                wake.release();
            } catch (RuntimeException ignored) {
            }
        }
        return !wake.isHeld();
    }

    void touchIfEnabled() {
        synchronized (lock) {
            if (closed || !enabled) return;
            if (!power.isInteractive()) return;
            long now = SystemClock.elapsedRealtime();
            idleDeadlineElapsed = now + idleTimeoutSec * 1000L;
            if (!active || !wake.isHeld() || now - lastRenewElapsed >= RENEW_INTERVAL_MS) {
                try {
                    wake.acquire(LEASE_SLICE_MS);
                    lastRenewElapsed = now;
                    active = wake.isHeld();
                } catch (RuntimeException ignored) {
                }
            }
            lock.notifyAll();
        }
    }

    boolean ensureAwake(Workspace target) throws Exception {
        synchronized (lock) {
            if (closed || !enabled) return false;
        }
        if (!unlockCheck.readyForUnattended()) {
            releaseLease();
            return false;
        }
        boolean wasInteractive = power.isInteractive();
        synchronized (lock) {
            if (closed || !enabled) return false;
            long now = SystemClock.elapsedRealtime();
            idleDeadlineElapsed = now + idleTimeoutSec * 1000L;
            wake.acquire(LEASE_SLICE_MS);
            lastRenewElapsed = now;
            active = wake.isHeld();
            lock.notifyAll();
        }
        if (!wasInteractive) {
            if (!power.isInteractive()) {
                triggerSystemWakeUp();
            }
            long deadline = SystemClock.elapsedRealtime() + WAKE_WAIT_MS;
            while (!closed && !power.isInteractive() && SystemClock.elapsedRealtime() < deadline) {
                SystemClock.sleep(50);
            }
            if (!power.isInteractive()) {
                releaseLease();
                return false;
            }
            // Re-verify lock/credential state after waking. Never hold wake on a locked screen.
            if (!unlockCheck.readyForUnattended()) {
                releaseLease();
                return false;
            }
            synchronized (lock) {
                wakeups++;
            }
        }
        if (target != null && target.isDisplayValid() && !target.isDisplayOn()) {
            waitForVirtualDisplayOn(target);
        }
        if (!power.isInteractive() || !unlockCheck.readyForUnattended()) {
            releaseLease();
            return false;
        }
        boolean ready = target == null || target.isDisplayOn();
        if (ready && !wasInteractive) {
            // Allow WindowManager/ActivityTaskManager to finish resuming visible
            // tasks on the virtual display before immediate observe() reads topActivity.
            SystemClock.sleep(300);
        }
        return ready;
    }

    /**
     * Explicit one-shot wake requested by an authenticated user. Respects lock/BFU
     * policy; uses the unattended lease when enabled, or wakes the system once so
     * normal Android screen timeout handles sleep afterwards.
     */
    boolean wakeOnce(Workspace target) throws Exception {
        if (!unlockCheck.readyForUnattended()) {
            return false;
        }
        if (isEnabled()) {
            return ensureAwake(target);
        }
        boolean wasInteractive = power.isInteractive();
        if (!wasInteractive) {
            triggerSystemWakeUp();
            long deadline = SystemClock.elapsedRealtime() + WAKE_WAIT_MS;
            while (!closed && !power.isInteractive() && SystemClock.elapsedRealtime() < deadline) {
                SystemClock.sleep(50);
            }
            if (!power.isInteractive() || !unlockCheck.readyForUnattended()) {
                return false;
            }
        }
        if (target != null && target.isDisplayValid() && !target.isDisplayOn()) {
            waitForVirtualDisplayOn(target);
        }
        boolean ready = power.isInteractive() && unlockCheck.readyForUnattended()
                && (target == null || target.isDisplayOn());
        if (ready && !wasInteractive) {
            SystemClock.sleep(300);
        }
        return ready;
    }

    private void waitForVirtualDisplayOn(Workspace target) {
        long firstWait = SystemClock.elapsedRealtime() + 500;
        while (!closed && !target.isDisplayOn() && SystemClock.elapsedRealtime() < firstWait) {
            SystemClock.sleep(50);
        }
        if (target.isDisplayOn()) return;
        try {
            target.recoverDisplayPower();
        } catch (IOException ignored) {
        }
        long deadline = SystemClock.elapsedRealtime() + DISPLAY_WAIT_MS;
        while (!closed && !target.isDisplayOn() && SystemClock.elapsedRealtime() < deadline) {
            SystemClock.sleep(50);
        }
    }

    private void triggerSystemWakeUp() {
        long now = SystemClock.uptimeMillis();
        try {
            // Android 10+ hidden API: PowerManager.wakeUp(long time, int reason, String details)
            // WAKE_REASON_APPLICATION = 2.
            Method m = PowerManager.class.getMethod("wakeUp", long.class, int.class, String.class);
            m.invoke(power, now, 2, "abolt:unattended");
            return;
        } catch (Exception ignored) {
        }
        try {
            Method m = PowerManager.class.getMethod("wakeUp", long.class);
            m.invoke(power, now);
            return;
        } catch (Exception ignored) {
        }
        // Fallback to Android input keyevent with stdio redirected to /dev/null.
        try {
            File devNull = new File("/dev/null");
            Process child = new ProcessBuilder("/system/bin/input", "keyevent", "KEYCODE_WAKEUP")
                    .redirectInput(devNull)
                    .redirectOutput(devNull)
                    .redirectError(devNull)
                    .start();
            try {
                child.waitFor(4, TimeUnit.SECONDS);
            } finally {
                if (child.isAlive()) child.destroyForcibly();
            }
        } catch (Exception ignored) {
        }
    }

    private void keepLoop() {
        while (!closed) {
            long sleepMs = 15_000L;
            boolean checkUnlock = false;
            synchronized (lock) {
                if (closed) break;
                if (!enabled || !active) {
                    try {
                        lock.wait(15_000L);
                    } catch (InterruptedException ignored) {
                    }
                    continue;
                }
                long now = SystemClock.elapsedRealtime();
                long remaining = idleDeadlineElapsed - now;
                if (remaining <= 0) {
                    releaseLocked();
                    continue;
                }
                checkUnlock = true;
                sleepMs = Math.min(remaining, RENEW_INTERVAL_MS);
            }
            if (checkUnlock) {
                boolean ok;
                try {
                    ok = unlockCheck.readyForUnattended() && power.isInteractive();
                } catch (Exception e) {
                    ok = false;
                }
                synchronized (lock) {
                    if (closed) break;
                    if (!enabled || !active) continue;
                    long now = SystemClock.elapsedRealtime();
                    if (!ok || now >= idleDeadlineElapsed) {
                        releaseLocked();
                        continue;
                    }
                    if (!wake.isHeld() || now - lastRenewElapsed >= RENEW_INTERVAL_MS) {
                        try {
                            wake.acquire(LEASE_SLICE_MS);
                            lastRenewElapsed = now;
                        } catch (RuntimeException ignored) {
                            releaseLocked();
                            continue;
                        }
                    }
                    long waitFor = Math.min(Math.max(1000L, idleDeadlineElapsed - now), RENEW_INTERVAL_MS);
                    try {
                        lock.wait(waitFor);
                    } catch (InterruptedException ignored) {
                    }
                }
            }
        }
    }

    JSONObject status() throws Exception {
        synchronized (lock) {
            return statusLocked();
        }
    }

    private JSONObject statusLocked() throws Exception {
        long now = SystemClock.elapsedRealtime();
        boolean isActive = enabled && active && wake.isHeld() && idleDeadlineElapsed > now;
        if (active && !isActive) {
            releaseLocked();
        }
        long remainingSec = isActive ? Math.max(0L, (idleDeadlineElapsed - now + 999L) / 1000L) : 0L;
        String state = !enabled ? "off" : (isActive ? "active" : "idle");
        return new JSONObject()
                .put("enabled", enabled)
                .put("active", isActive)
                .put("state", state)
                .put("idle_timeout_sec", idleTimeoutSec)
                .put("remaining_sec", remainingSec)
                .put("wake_held", wake.isHeld())
                .put("wakeups", wakeups);
    }

    @Override
    public void close() {
        closed = true;
        synchronized (lock) {
            releaseLocked();
            lock.notifyAll();
        }
    }
}
