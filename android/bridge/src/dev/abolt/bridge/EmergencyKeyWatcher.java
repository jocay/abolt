package dev.abolt.bridge;

import android.os.SystemClock;

import org.json.JSONArray;
import org.json.JSONObject;

import java.io.File;
import java.io.FileInputStream;
import java.io.IOException;
import java.nio.ByteBuffer;
import java.nio.ByteOrder;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.util.ArrayList;
import java.util.List;

/**
 * Read-only Linux evdev watcher for the hardware emergency-restore combo (Volume Up + Volume Down
 * held together for >= 500 ms). Never grabs input devices, so normal volume keys work untouched.
 * Handles devices where Volume Up and Volume Down live on separate /dev/input/event* nodes
 * (such as Qualcomm qpnp_pon + gpio-keys on Xiaomi 11 and LG G8).
 */
final class EmergencyKeyWatcher implements AutoCloseable {
    private static final int EV_KEY = 1;
    private static final int KEY_VOLUMEDOWN = 114;
    private static final int KEY_VOLUMEUP = 115;
    private static final long HOLD_MS = 500;
    private static final long COOLDOWN_MS = 2000;

    private final Runnable onEmergencyRestore;
    private final int eventSize;
    private final Object stateLock = new Object();
    private final List<String> watchedDevices = new ArrayList<>();
    private final List<Thread> threads = new ArrayList<>();
    private final List<FileInputStream> openStreams = new ArrayList<>();
    private int upReaders;
    private int downReaders;

    private volatile boolean closed;
    private boolean volUpPressed;
    private boolean volDownPressed;
    private long comboStartedElapsed = -1;
    private long lastTriggerElapsed = -1;
    private long triggerCount;
    private long comboGeneration;

    EmergencyKeyWatcher(Runnable onEmergencyRestore) {
        this.onEmergencyRestore = onEmergencyRestore;
        // 64-bit Linux struct input_event is 24 bytes (8+8+2+2+4); 32-bit is 16 bytes (4+4+2+2+4).
        String arch = System.getProperty("os.arch", "");
        this.eventSize = arch.contains("64") ? 24 : 16;
    }

    void start() {
        File inputClass = new File("/sys/class/input");
        File[] entries = inputClass.listFiles();
        if (entries == null) return;
        for (File entry : entries) {
            String name = entry.getName();
            if (!name.startsWith("event")) continue;
            File deviceDir = new File(entry, "device");
            String absCaps = readTrimmed(new File(deviceDir, "capabilities/abs"));
            // Skip touchscreens (which have non-zero ABS capabilities).
            if (hasNonZeroHex(absCaps)) continue;
            String keyCaps = readTrimmed(new File(deviceDir, "capabilities/key"));
            if (!hasKeyBit(keyCaps, KEY_VOLUMEUP) && !hasKeyBit(keyCaps, KEY_VOLUMEDOWN)) continue;
            File devNode = new File("/dev/input", name);
            if (!devNode.canRead()) continue;
            String label = readTrimmed(new File(deviceDir, "name"));
            synchronized (stateLock) {
                watchedDevices.add(name + (label.isEmpty() ? "" : "(" + label + ")"));
            }
            Thread worker = new Thread(() -> watchNode(devNode, hasKeyBit(keyCaps, KEY_VOLUMEUP),
                    hasKeyBit(keyCaps, KEY_VOLUMEDOWN)), "abolt-key-" + name);
            worker.setDaemon(true);
            synchronized (stateLock) {
                threads.add(worker);
            }
            worker.start();
        }
    }

    boolean comboAvailable() {
        synchronized (stateLock) {
            return !closed && upReaders > 0 && downReaders > 0;
        }
    }

    private void watchNode(File devNode, boolean up, boolean down) {
        byte[] raw = new byte[eventSize];
        ByteBuffer buf = ByteBuffer.wrap(raw).order(ByteOrder.LITTLE_ENDIAN);
        int typeOffset = eventSize == 24 ? 16 : 8;
        boolean opened = false;
        try (FileInputStream in = new FileInputStream(devNode)) {
            synchronized (stateLock) {
                if (closed) return;
                openStreams.add(in);
                if (up) upReaders++;
                if (down) downReaders++;
                opened = true;
            }
            while (!closed) {
                int read = 0;
                while (read < eventSize) {
                    int n = in.read(raw, read, eventSize - read);
                    if (n < 0) return;
                    read += n;
                }
                int type = buf.getShort(typeOffset) & 0xffff;
                int code = buf.getShort(typeOffset + 2) & 0xffff;
                int value = buf.getInt(typeOffset + 4);
                if (type == EV_KEY && (code == KEY_VOLUMEUP || code == KEY_VOLUMEDOWN)) {
                    onVolumeKey(code, value != 0);
                }
            }
        } catch (IOException e) {
            if (!closed) {
                System.err.printf("abolt emergency-key watcher stopped on %s: %s%n",
                        devNode.getName(), e.getMessage());
            }
        } finally {
            synchronized (stateLock) {
                if (opened && up) upReaders--;
                if (opened && down) downReaders--;
            }
        }
    }

    private void onVolumeKey(int code, boolean pressed) {
        long generationToWait = -1;
        synchronized (stateLock) {
            if (code == KEY_VOLUMEUP) volUpPressed = pressed;
            if (code == KEY_VOLUMEDOWN) volDownPressed = pressed;
            if (volUpPressed && volDownPressed) {
                if (comboStartedElapsed < 0) {
                    comboStartedElapsed = SystemClock.elapsedRealtime();
                    comboGeneration++;
                    generationToWait = comboGeneration;
                }
            } else {
                comboStartedElapsed = -1;
                comboGeneration++;
            }
        }
        if (generationToWait >= 0) {
            long gen = generationToWait;
            Thread timer = new Thread(() -> checkHold(gen), "abolt-key-hold");
            timer.setDaemon(true);
            timer.start();
        }
    }

    private void checkHold(long expectedGen) {
        SystemClock.sleep(HOLD_MS);
        boolean shouldTrigger = false;
        synchronized (stateLock) {
            long now = SystemClock.elapsedRealtime();
            if (!closed && comboGeneration == expectedGen && volUpPressed && volDownPressed
                    && (lastTriggerElapsed < 0 || now - lastTriggerElapsed >= COOLDOWN_MS)) {
                lastTriggerElapsed = now;
                triggerCount++;
                shouldTrigger = true;
            }
        }
        if (shouldTrigger) {
            System.err.println("abolt emergency-key combo (VolUp+VolDown) triggered restore");
            try {
                onEmergencyRestore.run();
            } catch (Exception e) {
                System.err.println("abolt emergency-key restore error: " + e.getMessage());
            }
        }
    }

    JSONObject status() throws Exception {
        synchronized (stateLock) {
            JSONArray devs = new JSONArray();
            for (String d : watchedDevices) devs.put(d);
            return new JSONObject()
                    .put("active", !closed && !watchedDevices.isEmpty())
                    .put("combo_available", comboAvailable())
                    .put("combo", "VOLUME_UP+VOLUME_DOWN_500MS")
                    .put("watched_devices", devs)
                    .put("trigger_count", triggerCount);
        }
    }

    private static String readTrimmed(File file) {
        try {
            return new String(Files.readAllBytes(file.toPath()), StandardCharsets.UTF_8).trim();
        } catch (IOException e) {
            return "";
        }
    }

    private static boolean hasNonZeroHex(String value) {
        if (value == null || value.isEmpty()) return false;
        for (int i = 0; i < value.length(); i++) {
            char c = value.charAt(i);
            if (c != '0' && c != ' ' && c != '\t' && c != '\n' && c != '\r') return true;
        }
        return false;
    }

    /**
     * Linux sysfs capability bitmasks are space-separated unsigned-long hex words, MSB word first.
     */
    private static boolean hasKeyBit(String hexWords, int keyCode) {
        if (hexWords == null || hexWords.isEmpty()) return false;
        String[] parts = hexWords.trim().split("\\s+");
        int bitsPerWord = System.getProperty("os.arch", "").contains("64") ? 64 : 32;
        int wordFromRight = keyCode / bitsPerWord;
        int bitInWord = keyCode % bitsPerWord;
        int idx = parts.length - 1 - wordFromRight;
        if (idx < 0 || idx >= parts.length) return false;
        try {
            long word = Long.parseUnsignedLong(parts[idx], 16);
            return ((word >>> bitInWord) & 1L) != 0L;
        } catch (NumberFormatException e) {
            return false;
        }
    }

    @Override
    public void close() {
        closed = true;
        synchronized (stateLock) {
            for (FileInputStream in : openStreams) {
                try { in.close(); } catch (IOException ignored) { }
            }
            openStreams.clear();
            for (Thread t : threads) t.interrupt();
            threads.clear();
        }
    }
}
