package dev.abolt.bridge;

import android.os.PowerManager;
import android.os.SystemClock;

import java.io.File;
import java.io.IOException;
import java.io.InputStream;
import java.io.OutputStream;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.LinkOption;
import java.nio.file.Path;
import java.util.concurrent.TimeUnit;

/** One attempt per explicitly armed module start. Never owns the Android keyguard. */
final class StartupPanel {
    interface LocalSession { boolean ready() throws Exception; }

    private final LocalSession local;
    private final PowerManager.WakeLock wake;
    private final TouchGuard guard;
    private final EmergencyKeyWatcher keys;
    private volatile String state = "off";
    private volatile boolean cancelled;
    private boolean acquired;

    StartupPanel(LocalSession local, PowerManager.WakeLock wake, TouchGuard guard, EmergencyKeyWatcher keys) {
        this.local = local;
        this.wake = wake;
        this.guard = guard;
        this.keys = keys;
    }

    String state() { return state; }

    synchronized void arm(String script, boolean configured) {
        if (cancelled || !"off".equals(state)) return;
        state = "waiting";
        Thread worker = new Thread(() -> run(script, configured), "abolt-startup-panel");
        worker.setDaemon(true);
        worker.start();
    }

    // Serialize power-off with manual recovery, independently of the RPC queue.
    // Returns true if this worker currently owns the active panel lease.
    synchronized boolean cancel() {
        cancelled = true;
        if (acquired) state = "restoring";
        else if ("waiting".equals(state)) state = "restored";
        notifyAll();
        return acquired;
    }

    private void sleepOrCancelled(long ms) throws InterruptedException {
        long deadline = SystemClock.elapsedRealtime() + ms;
        synchronized (this) {
            while (!cancelled) {
                long remain = deadline - SystemClock.elapsedRealtime();
                if (remain <= 0) return;
                wait(remain);
            }
        }
    }

    static boolean power(String command) {
        try {
            File devNull = new File("/dev/null");
            Process child = new ProcessBuilder("/system/bin/cmd", "display", command, "0")
                    .redirectInput(devNull).redirectOutput(devNull).redirectError(devNull).start();
            try {
                return child.waitFor(4, TimeUnit.SECONDS) && child.exitValue() == 0;
            } finally {
                if (child.isAlive()) child.destroyForcibly();
            }
        } catch (Exception e) {
            return false;
        }
    }

    // The setting may have been revoked while waiting for unlock, even if
    // the corresponding recovery RPC could not reach the bridge.
    private boolean enabled(boolean configured) {
        if (cancelled) return false;
        if (!configured) return true;
        Path path = Path.of("/data/adb/abolt/startup-black");
        try {
            if (Files.isRegularFile(path, LinkOption.NOFOLLOW_LINKS) && Files.size(path) <= 16
                    && "1".equals(Files.readString(path).trim())) return true;
        } catch (IOException | SecurityException ignored) { }
        cancel();
        return false;
    }

    private void run(String script, boolean configured) {
        try {
            while (enabled(configured) && !local.ready()) sleepOrCancelled(1500);
            if (cancelled) return;
            // The watcher opens its evdev handles asynchronously.
            for (int i = 0; i < 20 && !keys.comboAvailable() && !cancelled; i++) sleepOrCancelled(100);
            if (cancelled) return;
            if (!keys.comboAvailable()) throw new IOException("Emergency keys unavailable");
            Process watchdog = new ProcessBuilder("/system/bin/sh", script, "startup")
                    .redirectError(ProcessBuilder.Redirect.INHERIT).start();
            try (InputStream ready = watchdog.getInputStream(); OutputStream lease = watchdog.getOutputStream()) {
                // The child owns the same exclusive lock as panel-off and preflights power-reset.
                if (ready.read() != 'R') {
                    if (watchdog.isAlive()) watchdog.destroyForcibly();
                    throw new IOException("Panel watchdog unavailable or busy");
                }
                boolean enteredActive = false;
                try {
                    if (!enabled(configured)) return;
                    if (!local.ready() || !keys.comboAvailable()) {
                        throw new IOException("Startup panel preconditions lost before power-off");
                    }
                    synchronized (this) {
                        if (cancelled) return;
                        wake.acquire(30_000);
                        acquired = true;
                        guard.enableGuard();
                    }
                    synchronized (this) {
                        if (!enabled(configured)) return;
                        if (!guard.protectedPanel() || !local.ready() || !keys.comboAvailable()
                                || !wake.isHeld() || !watchdog.isAlive() || !power("power-off")) {
                            throw new IOException("Startup panel precondition or power-off failed");
                        }
                        state = "active";
                        enteredActive = true;
                    }
                    long renew = SystemClock.elapsedRealtime() + 10_000;
                    while (enabled(configured) && watchdog.isAlive() && keys.comboAvailable() && local.ready()
                            && guard.protectedPanel() && wake.isHeld()) {
                        if (SystemClock.elapsedRealtime() >= renew) {
                            synchronized (this) {
                                if (cancelled) break;
                                wake.acquire(30_000);
                            }
                            renew = SystemClock.elapsedRealtime() + 10_000;
                        }
                        if (!trySignal(lease, "keep")) break;
                        sleepOrCancelled(2000);
                    }
                } finally {
                    boolean needCleanup;
                    synchronized (this) {
                        needCleanup = acquired;
                        if (needCleanup) state = "restoring";
                    }
                    boolean reset = !needCleanup || power("power-reset");
                    if (needCleanup) {
                        // Try every recovery step even if the preceding one failed.
                        if (!guard.disableGuard()) reset = false;
                        if (wake.isHeld()) {
                            try { wake.release(); } catch (RuntimeException e) { reset = false; }
                        }
                        if (wake.isHeld()) reset = false;
                    }
                    synchronized (this) {
                        // close() must still see the lease until power and touch are restored.
                        acquired = false;
                        state = reset && (enteredActive || cancelled) ? "restored" : "failed";
                    }
                    // On failure, EOF lets the independent shell retry recovery.
                    if (reset && watchdog.isAlive()) trySignal(lease, "restored");
                    if (!reset) System.err.println("abolt startup panel recovery unconfirmed, requesting watchdog retry");
                }
            }
        } catch (Exception e) {
            if (!cancelled && !"restored".equals(state)) {
                state = "failed";
                System.err.println("abolt startup panel: " + e.getMessage());
            }
        }
    }

    private static boolean trySignal(OutputStream lease, String message) {
        try {
            lease.write((message + "\n").getBytes(StandardCharsets.US_ASCII));
            lease.flush();
            return true;
        } catch (IOException e) {
            return false;
        }
    }
}
