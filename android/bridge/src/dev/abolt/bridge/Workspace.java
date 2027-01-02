package dev.abolt.bridge;

import android.app.ActivityManager;
import android.app.UiAutomation;
import android.graphics.Bitmap;
import android.graphics.PixelFormat;
import android.graphics.Point;
import android.graphics.Rect;
import android.hardware.display.DisplayManager;
import android.hardware.display.VirtualDisplay;
import android.media.Image;
import android.media.ImageReader;
import android.net.LocalSocket;
import android.os.Bundle;
import android.os.Handler;
import android.os.HandlerThread;
import android.os.SystemClock;
import android.view.Display;
import android.view.InputDevice;
import android.view.InputEvent;
import android.view.KeyCharacterMap;
import android.view.KeyEvent;
import android.view.MotionEvent;
import android.view.Surface;
import android.view.accessibility.AccessibilityNodeInfo;
import android.view.accessibility.AccessibilityWindowInfo;

import org.json.JSONArray;
import org.json.JSONObject;

import java.io.ByteArrayOutputStream;
import java.io.DataOutputStream;
import java.io.File;
import java.io.IOException;
import java.lang.reflect.Method;
import java.nio.ByteBuffer;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.List;
import java.util.Locale;
import java.util.Objects;
import java.util.UUID;
import java.util.concurrent.Callable;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicReference;
import java.util.regex.Pattern;

@FunctionalInterface
interface HomeAction { void run() throws Exception; }

/**
 * Owns one persistent VirtualDisplay ("human" or "ai") and manages its mutually-exclusive
 * capture pipeline ("still" lossless ImageReader vs "video" H.264 MediaCodec Surface).
 */
final class Workspace implements AutoCloseable {
    private final String workspaceId;
    private final HandlerThread captureThread;
    private final Handler captureHandler;
    private ImageReader reader;
    private final VirtualDisplay display;
    private final String instanceId = UUID.randomUUID().toString();
    private VideoPipeline.Settings settings = VideoPipeline.Settings.DEFAULT;
    private int naturalWidth = settings.size(), naturalHeight = settings.longEdge();
    private volatile Geometry surfaceGeometry;
    private long generation;
    private static final long SNAPSHOT_TTL = 120_000;
    private static final int CONTROL_LIMIT = 250, VISIT_LIMIT = 2500;
    private static final Pattern INLINE_IMAGE = Pattern.compile("data:image/[A-Za-z0-9+.-]+;base64,[A-Za-z0-9+/=\\s]+");
    private record Control(AccessibilityNodeInfo node, String identity, Rect bounds) { }
    private record Snapshot(String id, String geometry, String top, long expires, List<Control> controls) { }
    private final AtomicReference<Snapshot> snapshot = new AtomicReference<>();
    private final Runnable discardExpired = () -> {
        Snapshot seen = snapshot.get();
        if (seen != null && SystemClock.elapsedRealtime() >= seen.expires) snapshot.compareAndSet(seen, null);
    };

    private final Object frameLock = new Object();
    private Image latest;
    private long frameSequence;
    private long lastFrameElapsed;
    private boolean closed;

    private final Object modeLock = new Object();
    private String captureMode = "still";
    private VideoPipeline video;
    private Object liveOwner;
    private boolean liveReadOnly;
    private long lastModeSwitchMs = -1;
    private long lastFirstFrameAfterSwitchMs = -1;

    // Lock order is modeLock -> inputLock. Input must never hold modeLock
    // while waiting for Android to dispatch a gesture or key.
    private final Object inputLock = new Object();
    private String inputGeometry;
    private static final int TOUCH_TIMEOUT_MS = 4000;
    private final Runnable touchTimeout = this::checkTouchTimeout;
    private long touchDown = -1, lastTouch;
    private LocalSocket touchOwner;
    private int touchX, touchY, touchDisplay;
    private KeyCharacterMap keyboard;
    private Object inputManager;
    private Method setDisplayId, injectInputEvent;

    Workspace(String workspaceId, DisplayManager displays) throws Exception {
        this.workspaceId = workspaceId;
        this.captureThread = new HandlerThread("abolt-capture-" + workspaceId);
        this.reader = ImageReader.newInstance(naturalWidth, naturalHeight, PixelFormat.RGBA_8888, 3);
        this.captureThread.start();
        this.captureHandler = new Handler(captureThread.getLooper());
        try {
            reader.setOnImageAvailableListener(this::onFrame, captureHandler);
            int flags = DisplayManager.VIRTUAL_DISPLAY_FLAG_PUBLIC
                    | DisplayManager.VIRTUAL_DISPLAY_FLAG_OWN_CONTENT_ONLY
                    | displayFlag("TRUSTED") | displayFlag("SUPPORTS_TOUCH")
                    | displayFlag("DESTROY_CONTENT_ON_REMOVAL");
            this.display = displays.createVirtualDisplay("abolt-" + workspaceId, naturalWidth, naturalHeight,
                    settings.dpi(), reader.getSurface(), flags);
            if (display == null || displayId() <= Display.DEFAULT_DISPLAY) {
                if (display != null) display.release();
                throw new IllegalStateException("Android did not create virtual display for " + workspaceId);
            }
            surfaceGeometry = geometry();
        } catch (Exception e) {
            closeFrames();
            throw e;
        }
    }

    private static int displayFlag(String name) throws Exception {
        return DisplayManager.class.getField("VIRTUAL_DISPLAY_FLAG_" + name).getInt(null);
    }

    String id() {
        return workspaceId;
    }

    int displayId() {
        return display.getDisplay().getDisplayId();
    }

    boolean isDisplayValid() {
        Display target = display.getDisplay();
        return target.getDisplayId() > Display.DEFAULT_DISPLAY && target.isValid();
    }

    int displayState() {
        return display.getDisplay().getState();
    }

    boolean isDisplayOn() {
        Display target = display.getDisplay();
        return target.getDisplayId() > Display.DEFAULT_DISPLAY
                && target.isValid() && target.getState() == Display.STATE_ON;
    }

    void invalidateSnapshot() {
        snapshot.set(null);
    }

    void recoverDisplayPower() throws IOException {
        int id = displayId();
        if (id > Display.DEFAULT_DISPLAY) {
            runDisplayCmd("power-reset", Integer.toString(id));
        }
    }

    int liveDisplay() {
        Display target = display.getDisplay();
        if (target.getDisplayId() <= Display.DEFAULT_DISPLAY || !target.isValid()) {
            throw new IllegalStateException("display_unavailable: Virtual display for " + workspaceId + " is unavailable");
        }
        return target.getDisplayId();
    }

    String captureMode() {
        synchronized (modeLock) {
            return captureMode;
        }
    }

    private void onFrame(ImageReader source) {
        synchronized (frameLock) {
            if (closed || source != reader) return;
            Image image = source.acquireLatestImage();
            if (image == null) return;
            if (latest != null) latest.close();
            latest = image;
            frameSequence++;
            lastFrameElapsed = SystemClock.elapsedRealtime();
            frameLock.notifyAll();
        }
    }

    private boolean awaitStillFrameAfter(long seqBefore, long timeoutMs) {
        long deadline = SystemClock.elapsedRealtime() + timeoutMs;
        synchronized (frameLock) {
            while (!closed && frameSequence <= seqBefore) {
                long remain = deadline - SystemClock.elapsedRealtime();
                if (remain <= 0) break;
                try {
                    frameLock.wait(remain);
                } catch (InterruptedException e) {
                    Thread.currentThread().interrupt();
                    break;
                }
            }
            return frameSequence > seqBefore;
        }
    }

    JSONObject setCaptureMode(String targetMode) throws Exception {
        if (!"still".equals(targetMode) && !"video".equals(targetMode)) {
            throw new IllegalArgumentException("Capture mode must be 'still' or 'video'");
        }
        liveDisplay();
        synchronized (modeLock) {
            if (liveOwner != null) throw new IllegalStateException("Workspace has an active browser stream");
            return switchMode(targetMode);
        }
    }

    private JSONObject switchMode(String targetMode) throws Exception {
        synchronized (modeLock) {
            syncGeometry();
            if (captureMode.equals(targetMode)) {
                return new JSONObject()
                        .put("workspace_id", workspaceId)
                        .put("display_id", displayId())
                        .put("capture_mode", captureMode)
                        .put("switched", false)
                        .put("mode_switch_ms", 0)
                        .put("video", video == null ? JSONObject.NULL : video.stats());
            }
            long t0 = SystemClock.elapsedRealtime();
            if ("video".equals(targetMode)) {
                VideoPipeline pipeline = new VideoPipeline(workspaceId, surfaceGeometry.width,
                        surfaceGeometry.height, settings);
                try {
                    display.setSurface(pipeline.inputSurface());
                    synchronized (frameLock) {
                        if (latest != null) {
                            latest.close();
                            latest = null;
                        }
                    }
                    // Android 16 SurfaceFlinger resets a virtual display's powerMode to OFF on
                    // setSurface() while DisplayManagerService still thinks state==ON. Bouncing
                    // power on this virtual displayId re-enables SF composition and pushes frame #1
                    // even on completely static screens.
                    bounceDisplayPower(displayId());
                    pipeline.requestSyncFrame();
                    boolean gotFirst = pipeline.awaitFirstFrame(1000);
                    video = pipeline;
                    captureMode = "video";
                    long elapsed = SystemClock.elapsedRealtime() - t0;
                    lastModeSwitchMs = elapsed;
                    lastFirstFrameAfterSwitchMs = gotFirst ? elapsed : -1;
                    return new JSONObject()
                            .put("workspace_id", workspaceId)
                            .put("display_id", displayId())
                            .put("capture_mode", captureMode)
                            .put("switched", true)
                            .put("mode_switch_ms", elapsed)
                            .put("first_frame_ready", gotFirst)
                            .put("video", pipeline.stats());
                } catch (Exception e) {
                    try {
                        display.setSurface(reader.getSurface());
                        bounceDisplayPower(displayId());
                    } catch (Exception ignored) { }
                    pipeline.close();
                    throw e;
                }
            } else {
                long seqBefore;
                synchronized (frameLock) {
                    seqBefore = frameSequence;
                }
                // Re-bind the ImageReader surface before stopping the encoder so the display never loses a Surface.
                display.setSurface(reader.getSurface());
                VideoPipeline old = video;
                video = null;
                captureMode = "still";
                if (old != null) old.close();
                bounceDisplayPower(displayId());
                boolean gotFreshStill = awaitStillFrameAfter(seqBefore, 1000);
                long elapsed = SystemClock.elapsedRealtime() - t0;
                lastModeSwitchMs = elapsed;
                lastFirstFrameAfterSwitchMs = gotFreshStill ? elapsed : -1;
                return new JSONObject()
                        .put("workspace_id", workspaceId)
                        .put("display_id", displayId())
                        .put("capture_mode", captureMode)
                        .put("switched", true)
                        .put("mode_switch_ms", elapsed)
                        .put("first_frame_ready", gotFreshStill)
                        .put("frame_sequence", currentFrameSequence());
            }
        }
    }

    record Geometry(int width, int height, int rotation) {
        int naturalWidth() { return rotation % 2 == 0 ? width : height; }
        int naturalHeight() { return rotation % 2 == 0 ? height : width; }
    }

    @SuppressWarnings("deprecation")
    private Geometry geometry() {
        Display logical = display.getDisplay();
        Point size = new Point();
        logical.getRealSize(size);
        if (size.x <= 0 || size.y <= 0 || size.x > 2560 || size.y > 2560) {
            throw new IllegalStateException("Unsupported virtual display size on " + workspaceId);
        }
        return new Geometry(size.x, size.y, logical.getRotation());
    }

    private String geometryToken() { return instanceId + ":" + generation; }

    private void syncGeometry() throws Exception {
        Geometry actual = geometry();
        if (actual.equals(surfaceGeometry)) return;
        snapshot.set(null);
        endInput();
        ImageReader next = ImageReader.newInstance(actual.width, actual.height, PixelFormat.RGBA_8888, 3);
        try {
            next.setOnImageAvailableListener(this::onFrame, captureHandler);
            synchronized (frameLock) {
                display.setSurface(next.getSurface());
                if (latest != null) latest.close();
                latest = null;
                reader.close();
                reader = next;
            }
        } catch (Exception e) {
            next.close();
            throw e;
        }
        VideoPipeline old = video;
        video = null;
        captureMode = "still";
        surfaceGeometry = actual;
        generation++;
        if (old != null) old.close();
        bounceDisplayPower(displayId());
    }

    private enum ResizeIntent { PORTRAIT, LANDSCAPE, QUALITY, RESTORE }

    void resize(String orientation, String expected, LocalSocket request) throws Exception {
        synchronized (modeLock) {
            liveDisplay();
            if (expected != null) requireLive(expected);
            Main.requireConnected(request);
            if (!"portrait".equals(orientation) && !"landscape".equals(orientation)) {
                throw new IllegalArgumentException("Use portrait or landscape");
            }
            boolean landscape = "landscape".equals(orientation);
            boolean swap = landscape ^ (geometry().rotation % 2 != 0);
            boolean previousSwap = naturalWidth > naturalHeight;
            try {
                resizeDisplay(settings, swap, landscape ? ResizeIntent.LANDSCAPE : ResizeIntent.PORTRAIT);
            } catch (Exception e) {
                restoreDisplay(settings, previousSwap, e);
                throw e;
            }
        }
    }

    // Both manual rotation and quality changes reuse the display under modeLock.
    // Scaling density with resolution keeps the logical size in dp stable.
    private void resizeDisplay(VideoPipeline.Settings next, boolean swap, ResizeIntent intent) throws Exception {
        int width = swap ? next.longEdge() : next.size();
        int height = swap ? next.size() : next.longEdge();
        // A timed-out resize may still be queued in Android. Supersede it even
        // when the old geometry is still visible, without waiting for a change.
        if (intent == ResizeIntent.RESTORE || width != naturalWidth || height != naturalHeight
                || !matchesTarget(geometry(), next, swap, intent)) {
            synchronized (inputLock) { cancelTouch(); }
            display.resize(width, height, next.dpi());
            long until = SystemClock.elapsedRealtime() + 800;
            while (!matchesTarget(geometry(), next, swap, intent)) {
                if (SystemClock.elapsedRealtime() >= until) throw new IOException("Virtual display resize timed out");
                SystemClock.sleep(20);
            }
        }
        syncGeometry();
        // Rebinding a Surface may itself cause an application to rotate.
        if (!matchesTarget(surfaceGeometry, next, swap, intent) ||
                !matchesTarget(geometry(), next, swap, intent)) {
            throw new IOException("Virtual display changed during resize");
        }
        naturalWidth = surfaceGeometry.naturalWidth();
        naturalHeight = surfaceGeometry.naturalHeight();
        settings = next;
    }

    private static boolean matchesTarget(Geometry size, VideoPipeline.Settings next,
                                         boolean swap, ResizeIntent intent) {
        // Manual rotation targets what the browser sees. A quality change or
        // restoration preserves natural dimensions through app-driven rotation.
        return switch (intent) {
            case PORTRAIT -> size.width == next.size() && size.height == next.longEdge();
            case LANDSCAPE -> size.width == next.longEdge() && size.height == next.size();
            case QUALITY, RESTORE -> size.naturalWidth() == (swap ? next.longEdge() : next.size())
                    && size.naturalHeight() == (swap ? next.size() : next.longEdge());
        };
    }

    private void restoreDisplay(VideoPipeline.Settings previous, boolean swap, Exception failure) {
        try {
            resizeDisplay(previous, swap, ResizeIntent.RESTORE);
        } catch (Exception restore) {
            failure.addSuppressed(restore);
            System.err.printf("abolt display[%s] restore failed: %s%n", workspaceId, restore.getMessage());
        }
    }

    final class LiveVideo implements AutoCloseable {
        final String geometryId;
        final Geometry size;
        private final Object owner;
        private final VideoPipeline pipeline;
        private final VideoPipeline.LiveReader packets;

        private LiveVideo(Object owner, VideoPipeline pipeline, VideoPipeline.LiveReader packets) {
            this.owner = owner;
            this.pipeline = pipeline;
            this.packets = packets;
            this.geometryId = geometryToken();
            this.size = surfaceGeometry;
        }

        void wroteFrame(long elapsedNs) { pipeline.wroteFrame(elapsedNs); }

        VideoPipeline.AccessUnit next() throws Exception {
            synchronized (modeLock) {
                syncGeometry();
                if (liveOwner != owner || video != pipeline) throw new IOException("Display geometry changed");
            }
            return packets.next();
        }

        @Override public void close() {
            packets.close();
            synchronized (modeLock) {
                if (liveOwner != owner) return;
                if (!liveReadOnly) endInput();
                try { switchMode("still"); } catch (Exception e) {
                    System.err.printf("abolt video[%s] cleanup failed: %s%n", workspaceId, e.getMessage());
                } finally {
                    liveOwner = null;
                    liveReadOnly = false;
                }
            }
        }
    }

    static final class VideoConfigurationException extends IOException {
        VideoConfigurationException(Exception cause) { super("Video configuration failed", cause); }
    }

    LiveVideo openLiveVideo(VideoPipeline.Settings next) throws Exception {
        return openLiveVideo(next, false);
    }

    LiveVideo openLiveVideo(VideoPipeline.Settings next, boolean readOnly) throws Exception {
        synchronized (modeLock) {
            if (liveOwner != null) throw new IOException("Workspace already has a browser stream");
            if (!readOnly) snapshot.set(null);
            Object owner = new Object();
            VideoPipeline.Settings previous = settings;
            VideoPipeline.Settings effective = next;
            boolean swap = naturalWidth > naturalHeight;
            try {
                if (readOnly) {
                    // A spectator follows the current display without invalidating AI snapshots.
                    syncGeometry();
                    int currentShort = Math.min(surfaceGeometry.width, surfaceGeometry.height);
                    if (currentShort != 540 && currentShort != 720 && currentShort != 1080 && currentShort != 1440) {
                        currentShort = previous.size();
                    }
                    effective = new VideoPipeline.Settings(currentShort, next.fps(), next.bitrate(), next.latency());
                }
                if (video != null && !effective.equals(previous)) switchMode("still");
                if (readOnly) {
                    settings = effective;
                } else {
                    resizeDisplay(next, swap, ResizeIntent.QUALITY);
                }
                switchMode("video");
                // Delayed input from a closed stream must not match a new writable owner.
                if (!readOnly) generation++;
                LiveVideo live = new LiveVideo(owner, video, video.openLiveReader());
                liveOwner = owner;
                liveReadOnly = readOnly;
                if (!readOnly) {
                    synchronized (inputLock) { inputGeometry = live.geometryId; }
                }
                return live;
            } catch (Exception e) {
                try { switchMode("still"); } catch (Exception ignored) { }
                if (!readOnly && next.size() != previous.size()) {
                    restoreDisplay(previous, swap, e);
                } else {
                    settings = previous;
                }
                if (!effective.equals(VideoPipeline.Settings.DEFAULT)) {
                    throw new VideoConfigurationException(e);
                }
                throw e;
            }
        }
    }

    void requireLive(String expected) {
        synchronized (modeLock) {
            if (liveReadOnly) throw new IllegalStateException("Workspace video is read-only");
            requireLiveStream(expected);
        }
    }

    // Called under modeLock for both writable and read-only streams.
    private void requireLiveStream(String expected) {
        if (liveOwner == null || video == null || !geometryToken().equals(expected)
                || !surfaceGeometry.equals(geometry())) {
            throw new IllegalStateException("Video geometry changed; wait for a new frame");
        }
    }

    boolean setVideoBitrate(String expected, int bps) throws IOException {
        synchronized (modeLock) {
            requireLiveStream(expected);
            return video.setTargetBitrate(bps);
        }
    }

    void requestVideoSync() {
        synchronized (modeLock) {
            if (video != null && liveOwner != null) video.requestLiveSync();
        }
    }

    private long currentFrameSequence() {
        synchronized (frameLock) {
            return frameSequence;
        }
    }

    private static void bounceDisplayPower(int targetDisplayId) throws IOException {
        if (targetDisplayId <= Display.DEFAULT_DISPLAY) return;
        String id = Integer.toString(targetDisplayId);
        runDisplayCmd("power-off", id);
        runDisplayCmd("power-reset", id);
    }

    private static void runDisplayCmd(String subcommand, String displayId) throws IOException {
        File devNull = new File("/dev/null");
        Process child = new ProcessBuilder("/system/bin/cmd", "display", subcommand, displayId)
                .redirectInput(devNull)
                .redirectOutput(devNull)
                .redirectError(devNull)
                .start();
        try {
            if (!child.waitFor(4, TimeUnit.SECONDS)) {
                throw new IOException("cmd display " + subcommand + " timed out");
            }
            if (child.exitValue() != 0) {
                throw new IOException("cmd display " + subcommand + " returned " + child.exitValue());
            }
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
            throw new IOException("Interrupted waiting for cmd display " + subcommand, e);
        } finally {
            if (child.isAlive()) child.destroyForcibly();
        }
    }

    byte[] frame() throws Exception {
        liveDisplay();
        synchronized (modeLock) {
            syncGeometry();
            if (!"still".equals(captureMode)) {
                throw new IllegalStateException(
                        "Workspace '" + workspaceId + "' is in video mode; switch to still mode for PNG capture");
            }
        }
        long before;
        synchronized (frameLock) { before = latest == null ? frameSequence : -1; }
        if (before >= 0) awaitStillFrameAfter(before, 1000);
        return encodeImage(frameBitmap(), "png");
    }

    private Bitmap frameBitmap() throws IOException {
        Geometry size = surfaceGeometry;
        int width = size.width, height = size.height;
        int[] pixels;
        synchronized (frameLock) {
            if (latest == null) throw new IOException("No compositor frame available yet on " + workspaceId);
            if (latest.getWidth() != width || latest.getHeight() != height) throw new IOException("Display size changed");
            Image.Plane plane = latest.getPlanes()[0];
            ByteBuffer buffer = plane.getBuffer();
            int start = buffer.position();
            int row = plane.getRowStride(), stride = plane.getPixelStride();
            if (stride < 4 || row < ((width - 1) * stride + 4)
                    || start + (long) (height - 1) * row + (long) (width - 1) * stride + 4 > buffer.limit()) {
                throw new IOException("Unexpected RGBA frame layout");
            }
            pixels = new int[width * height];
            for (int y = 0; y < height; y++) {
                int offset = start + y * row;
                for (int x = 0; x < width; x++, offset += stride) {
                    int r = buffer.get(offset) & 255, g = buffer.get(offset + 1) & 255;
                    int b = buffer.get(offset + 2) & 255;
                    pixels[y * width + x] = 0xff000000 | r << 16 | g << 8 | b;
                }
            }
        }
        return Bitmap.createBitmap(pixels, width, height, Bitmap.Config.ARGB_8888);
    }

    private static byte[] encodeImage(Bitmap bitmap, String imageFormat) throws IOException {
        Bitmap output = bitmap;
        try {
            boolean jpeg = "jpeg".equals(imageFormat);
            int w = bitmap.getWidth(), h = bitmap.getHeight();
            if (jpeg && Math.min(w, h) > 540) {
                float scale = 540f / Math.min(w, h);
                output = Bitmap.createScaledBitmap(bitmap, Math.round(w * scale), Math.round(h * scale), true);
            }
            ByteArrayOutputStream out = new ByteArrayOutputStream();
            Bitmap.CompressFormat format = jpeg ? Bitmap.CompressFormat.JPEG : Bitmap.CompressFormat.PNG;
            if (!output.compress(format, jpeg ? 78 : 100, out)) throw new IOException("image_unavailable");
            return out.toByteArray();
        } catch (RuntimeException e) {
            throw new IOException("image_unavailable", e);
        } finally {
            if (output != bitmap) output.recycle();
            bitmap.recycle();
        }
    }

    byte[] videoSample(int durationMs, int maxBytes) throws IOException {
        liveDisplay();
        VideoPipeline current;
        synchronized (modeLock) {
            if (!"video".equals(captureMode) || video == null) {
                throw new IllegalStateException(
                        "Workspace '" + workspaceId + "' is in still mode; switch to video mode first");
            }
            current = video;
        }
        return current.sample(durationMs, maxBytes);
    }

    JSONObject controls(UiAutomation automation) throws Exception {
        return controls(automation, null, "all", "");
    }

    private JSONObject controls(UiAutomation automation, List<Control> refs, String filter, String query) throws Exception {
        int target = liveDisplay();
        Geometry size = geometry();
        List<AccessibilityWindowInfo> found = automation.getWindowsOnAllDisplays().get(target);
        JSONArray windows = new JSONArray();
        int[] budget = { CONTROL_LIMIT }, visited = { 0 };
        String needle = query.toLowerCase(Locale.ROOT);
        if (found != null) {
            for (AccessibilityWindowInfo window : found) {
                if (budget[0] == 0 || visited[0] >= VISIT_LIMIT) break;
                if (window.getDisplayId() != target) continue;
                Rect bounds = new Rect();
                window.getBoundsInScreen(bounds);
                JSONObject item = new JSONObject().put("window_id", window.getId())
                        .put("type", window.getType()).put("layer", window.getLayer())
                        .put("title", excerpt(window.getTitle())).put("bounds", rect(bounds));
                AccessibilityNodeInfo root = window.getRoot();
                if (root != null) {
                    JSONArray nodes = new JSONArray();
                    flatten(root, nodes, budget, visited, 0, size, refs, filter, needle);
                    item.put("nodes", nodes);
                }
                windows.put(item);
            }
        }
        return new JSONObject()
                .put("workspace_id", workspaceId)
                .put("display_id", target)
                .put("width", size.width).put("height", size.height)
                .put("rotation", size.rotation)
                .put("controls_count", CONTROL_LIMIT - budget[0])
                .put("node_limit_reached", budget[0] == 0 || visited[0] >= VISIT_LIMIT)
                .put("windows", windows);
    }

    // Serial RPC barrier between owners, including interrupted pointer drags.
    // An old LiveVideo.close() cannot tear down a replacement after reset.
    void resetAI() throws Exception {
        synchronized (modeLock) {
            snapshot.set(null);
            endInput();
            liveOwner = null;
            liveReadOnly = false;
            generation++;
            switchMode("still");
        }
    }

    private void requireAIWritable(boolean allowManualLive) throws Exception {
        liveDisplay();
        if (!allowManualLive && liveOwner != null && !liveReadOnly) throw new IOException("display_busy");
        syncGeometry();
    }

    void prepareLaunch() throws Exception {
        prepareLaunch(false);
    }

    void prepareLaunch(boolean allowManualLive) throws Exception {
        synchronized (modeLock) {
            requireAIWritable(allowManualLive);
            snapshot.set(null);
        }
    }

    // A spectator must never detach an encoder or fall back to display 0.
    // Some SDK 36 builds lack the display-specific UiAutomation overload.
    private Bitmap spectatorBitmap(UiAutomation ui, int target, Geometry size) throws IOException {
        try {
            if (target <= 0 || target != liveDisplay()) throw new IOException("image_unavailable");
            Bitmap image;
            try {
                image = (Bitmap) UiAutomation.class.getMethod("takeScreenshot", int.class).invoke(ui, target);
            } catch (NoSuchMethodException unavailable) {
                image = captureByDisplayId(target);
            }
            if (image == null) throw new IOException("image_unavailable");
            if (image.getWidth() != size.width || image.getHeight() != size.height) {
                image.recycle();
                throw new IOException("stale_snapshot");
            }
            return image;
        } catch (ReflectiveOperationException | RuntimeException e) {
            throw new IOException("image_unavailable", e);
        }
    }

    // Earlier Android 16 releases expose this through WindowManager only.
    // Use the logical display ID, with the platform's default capture policy.
    private static Bitmap captureByDisplayId(int displayId) throws ReflectiveOperationException {
        Class<?> manager = Class.forName("android.view.IWindowManager");
        Object service = Class.forName("android.view.WindowManagerGlobal")
                .getMethod("getWindowManagerService").invoke(null);
        for (String name : new String[]{"android.window.ScreenCaptureInternal", "android.window.ScreenCapture"}) {
            try {
                Method capture = manager.getMethod("captureDisplay", int.class,
                        Class.forName(name + "$CaptureArgs"), Class.forName(name + "$ScreenCaptureListener"));
                Object listener = Class.forName(name).getMethod("createSyncCaptureListener").invoke(null);
                capture.invoke(service, displayId, null, listener);
                Object shot = Class.forName(name + "$SynchronousScreenCaptureListener")
                        .getMethod("getBuffer").invoke(listener);
                if (shot == null) return null;
                try (android.hardware.HardwareBuffer buffer = (android.hardware.HardwareBuffer)
                        shot.getClass().getMethod("getHardwareBuffer").invoke(shot)) {
                    if (buffer == null) return null;
                    Bitmap hardware = (Bitmap) shot.getClass().getMethod("asBitmap").invoke(shot);
                    if (hardware == null) return null;
                    try { return hardware.copy(Bitmap.Config.ARGB_8888, false); }
                    finally { hardware.recycle(); }
                }
            } catch (ClassNotFoundException | NoSuchMethodException unsupported) {
                // The framework split the internal capture classes in Android 16.
            }
        }
        return null;
    }

    byte[] observe(UiAutomation ui, String mode, String top, boolean readOnly,
                   String filter, String query, String imageFormat) throws Exception {
        return observe(ui, mode, top, readOnly, filter, query, imageFormat, false);
    }

    byte[] observe(UiAutomation ui, String mode, String top, boolean readOnly,
                   String filter, String query, String imageFormat, boolean allowManualLive) throws Exception {
        String token;
        Geometry size;
        boolean streaming;
        int target = liveDisplay();
        synchronized (modeLock) {
            if (!readOnly) {
                requireAIWritable(allowManualLive);
                snapshot.set(null);
            }
            token = geometryToken();
            size = surfaceGeometry;
            streaming = !"still".equals(captureMode);
        }
        // Never hold modeLock during accessibility traversal or image compression.
        List<Control> refs = readOnly ? null : new ArrayList<>();
        JSONObject data = "image".equals(mode) ? new JSONObject() : controls(ui, refs, filter, query);
        byte[] image = null;
        if (!"controls".equals(mode)) {
            try {
                if (!streaming) {
                    try {
                        image = encodeImage(frameBitmap(), imageFormat);
                    } catch (IOException | IllegalStateException ignored) {
                        // A static screen may have no ImageReader frame after a video session.
                    }
                }
                if (image == null) image = encodeImage(spectatorBitmap(ui, target, size), imageFormat);
                data.put("image_mime", "jpeg".equals(imageFormat) ? "image/jpeg" : "image/png");
            } catch (IOException e) {
                if (!"both".equals(mode)) throw e;
                data.put("image_error", "image_unavailable");
            }
        }
        synchronized (modeLock) {
            if (!size.equals(geometry()) || !token.equals(geometryToken()) || target != liveDisplay()) {
                throw new IOException("stale_snapshot");
            }
            if (!readOnly) {
                requireAIWritable(allowManualLive);
                String id = UUID.randomUUID().toString();
                data.put("snapshot_id", id).put("valid_for_ms", SNAPSHOT_TTL);
                snapshot.set(new Snapshot(id, token, top, SystemClock.elapsedRealtime() + SNAPSHOT_TTL, refs));
                captureHandler.removeCallbacks(discardExpired);
                captureHandler.postDelayed(discardExpired, SNAPSHOT_TTL);
            }
        }
        data.put("workspace_id", workspaceId).put("display_id", target)
                .put("read_only", readOnly).put("geometry_id", token)
                .put("width", size.width).put("height", size.height)
                .put("rotation", size.rotation)
                .put("screen_state", top == null ? "idle_empty" : "app")
                .put("visible_top_activity", top == null ? JSONObject.NULL : top);
        byte[] metadata = data.toString().getBytes(StandardCharsets.UTF_8);
        ByteArrayOutputStream bytes = new ByteArrayOutputStream(4 + metadata.length + (image == null ? 0 : image.length));
        DataOutputStream out = new DataOutputStream(bytes);
        out.writeInt(metadata.length);
        out.write(metadata);
        if (image != null) out.write(image);
        return bytes.toByteArray();
    }

    private void verifySnapshot(Snapshot seen, LocalSocket socket, Callable<String> top) throws Exception {
        if (seen == null || !Objects.equals(seen.top, top.call()) ||
                SystemClock.elapsedRealtime() >= seen.expires || !geometryToken().equals(seen.geometry) ||
                !geometry().equals(surfaceGeometry)) throw new IOException("stale_snapshot");
        Main.requireConnected(socket);
    }

    private static void verifyControl(Control ref) throws IOException {
        AccessibilityNodeInfo node = ref.node;
        if (!node.isEnabled() || node.isPassword() || !ref.identity.equals(identity(node,
                sanitizeExcerpt(node.getText()), sanitizeExcerpt(node.getContentDescription())))) {
            throw new IOException("stale_snapshot");
        }
    }

    private static boolean isWebViewControl(AccessibilityNodeInfo node) {
        for (int depth = 0; node != null && depth <= 6; depth++) {
            String name = Objects.toString(node.getClassName(), "");
            if (name.contains("WebView") || name.contains("webkit")) return true;
            if (depth < 6) node = node.getParent();
        }
        return false;
    }

    private static JSONObject applied(String method) throws org.json.JSONException {
        return new JSONObject().put("applied", true).put("method", method);
    }

    JSONObject act(UiAutomation ui, String id, String action, String arg, String text,
                   LocalSocket socket, Callable<String> top, HomeAction onHome) throws Exception {
        return act(ui, id, action, arg, text, socket, top, onHome, false);
    }

    JSONObject act(UiAutomation ui, String id, String action, String arg, String text,
                   LocalSocket socket, Callable<String> top, HomeAction onHome, boolean allowManualLive) throws Exception {
        synchronized (modeLock) {
            requireAIWritable(allowManualLive);
            Snapshot seen = snapshot.getAndSet(null);
            if (seen == null || !seen.id.equals(id)) throw new IOException("stale_snapshot");
            if (ui != null) {
                int index = Integer.parseInt(arg) - 1;
                if (index < 0 || index >= seen.controls.size()) throw new IOException("stale_snapshot");
                Control ref = seen.controls.get(index);
                AccessibilityNodeInfo node = ref.node;
                int target = liveDisplay();
                List<AccessibilityWindowInfo> windows = ui.getWindowsOnAllDisplays().get(target);
                if (windows == null || windows.stream().noneMatch(w ->
                        w.getDisplayId() == target && w.getId() == node.getWindowId())) {
                    throw new IOException("stale_snapshot");
                }
                if (!node.refresh()) throw new IOException("stale_snapshot");
                boolean click = "click".equals(action) || "click_touch".equals(action) || "click_a11y".equals(action);
                Rect visibleBounds = visibleBounds(node, surfaceGeometry);
                boolean showOnScreen = click && visibleBounds == null;
                if (showOnScreen) {
                    verifyControl(ref);
                    verifySnapshot(seen, socket, top);
                    node.performAction(0x01020036 /* ACTION_SHOW_ON_SCREEN */);
                    SystemClock.sleep(120);
                    if (!node.refresh()) throw new IOException("stale_snapshot");
                    visibleBounds = visibleBounds(node, surfaceGeometry);
                }
                if (click && (visibleBounds == null || !node.isVisibleToUser())) {
                    throw new IOException("off_screen_or_zero_area");
                }
                // Only our own show-on-screen request may legitimately move the control.
                if (!node.isVisibleToUser() || (!showOnScreen && !ref.bounds.equals(visibleBounds))) {
                    throw new IOException("stale_snapshot");
                }
                verifyControl(ref);
                boolean useTouch = "click_touch".equals(action) || ("click".equals(action) && isWebViewControl(node));
                if (useTouch) {
                    int cx = Math.max(0, Math.min(visibleBounds.centerX(), surfaceGeometry.width - 1));
                    int cy = Math.max(0, Math.min(visibleBounds.centerY(), surfaceGeometry.height - 1));
                    verifySnapshot(seen, socket, top);
                    synchronized (inputLock) { inputGeometry = seen.geometry; }
                    try {
                        gesture(seen.geometry, cx, cy, cx, cy, 40, socket);
                    } finally { endInput(); }
                    return applied("touch").put("tapped", new JSONArray().put(cx).put(cy));
                }
                Bundle bundle = new Bundle();
                int op = switch (action) {
                    case "click", "click_touch", "click_a11y" -> AccessibilityNodeInfo.ACTION_CLICK;
                    case "scroll_forward" -> node.isScrollable() ? AccessibilityNodeInfo.ACTION_SCROLL_FORWARD : 0;
                    case "scroll_backward" -> node.isScrollable() ? AccessibilityNodeInfo.ACTION_SCROLL_BACKWARD : 0;
                    case "set_text" -> {
                        if (!node.isEditable() || text.length() > 1000) throw new IOException("unsupported_control");
                        bundle.putCharSequence(AccessibilityNodeInfo.ACTION_ARGUMENT_SET_TEXT_CHARSEQUENCE, text);
                        yield AccessibilityNodeInfo.ACTION_SET_TEXT;
                    }
                    default -> 0;
                };
                verifySnapshot(seen, socket, top);
                if (op == 0 || !node.performAction(op, bundle)) throw new IOException("unsupported_control");
                return applied("accessibility");
            }
            verifySnapshot(seen, socket, top);
            // Grant AI input only for this single RPC.
            synchronized (inputLock) { inputGeometry = seen.geometry; }
            try {
                if ("key".equals(action)) {
                    if (!List.of("back","enter","delete","tab","left","right","up","down","home").contains(arg)) {
                        throw new IOException("Invalid gesture key");
                    }
                    if ("home".equals(arg)) {
                        onHome.run();
                    } else {
                        key(arg, 0, seen.geometry);
                    }
                } else {
                    String[] p = arg.split(",", -1);
                    boolean swipe = "swipe".equals(action);
                    if (p.length != (swipe ? 5 : 2) || (!swipe && !"tap".equals(action))) {
                        throw new IOException("Invalid gesture");
                    }
                    int x = Integer.parseInt(p[0]), y = Integer.parseInt(p[1]);
                    gesture(seen.geometry, x, y, swipe ? Integer.parseInt(p[2]) : x,
                            swipe ? Integer.parseInt(p[3]) : y, swipe ? Integer.parseInt(p[4]) : 0, socket);
                }
            } finally { endInput(); }
            return applied("key".equals(action) ? "key" : "gesture");
        }
    }

    void tap(int x, int y) throws Exception {
        gesture(null, x, y, x, y, 0);
    }

    private Geometry inputSize(String expected) {
        synchronized (inputLock) {
            Geometry size = geometry();
            if (expected != null && (!expected.equals(inputGeometry) || !size.equals(surfaceGeometry))) {
                throw new IllegalStateException("Video geometry changed; wait for a new frame");
            }
            return size;
        }
    }

    private void endInput() {
        synchronized (inputLock) {
            inputGeometry = null;
            cancelTouch();
        }
    }

    // Called under inputLock. Never convert an interrupted drag into a click.
    private void cancelTouch() {
        if (touchDown < 0) return;
        captureHandler.removeCallbacks(touchTimeout);
        try { injectTouch(touchDisplay, touchX, touchY, touchDown, MotionEvent.ACTION_CANCEL); }
        catch (Exception ignored) { }
        touchDown = -1;
        touchOwner = null;
    }

    void cancelPointerFrom(LocalSocket socket) {
        synchronized (inputLock) {
            if (socket == touchOwner) cancelTouch();
        }
    }

    private void checkTouchTimeout() {
        synchronized (inputLock) {
            if (touchDown < 0) return;
            long remaining = lastTouch + TOUCH_TIMEOUT_MS - SystemClock.uptimeMillis();
            if (remaining <= 0) cancelTouch();
            else captureHandler.postDelayed(touchTimeout, remaining);
        }
    }

    private void pointer(String expected, String phase, int x, int y) throws Exception {
        pointer(expected, phase, x, y, null);
    }

    void pointer(String expected, String phase, int x, int y, LocalSocket owner) throws Exception {
        synchronized (inputLock) {
            if (expected != null && !expected.equals(inputGeometry)) {
                throw new IllegalStateException("Video geometry changed; wait for a new frame");
            }
            if ("cancel".equals(phase)) { cancelTouch(); return; }
            try {
                Geometry size = inputSize(expected);
                checkPoint(size, x, y);
                int action = switch (phase) {
                    case "down" -> MotionEvent.ACTION_DOWN;
                    case "move" -> MotionEvent.ACTION_MOVE;
                    case "up" -> MotionEvent.ACTION_UP;
                    default -> throw new IllegalArgumentException("Invalid pointer phase");
                };
                if (action == MotionEvent.ACTION_DOWN) {
                    cancelTouch();
                    touchDisplay = liveDisplay();
                    touchDown = SystemClock.uptimeMillis();
                    touchOwner = owner;
                    captureHandler.postDelayed(touchTimeout, TOUCH_TIMEOUT_MS);
                } else if (touchDown < 0) {
                    throw new IllegalStateException("Pointer is no longer pressed");
                }
                lastTouch = SystemClock.uptimeMillis();
                // A stationary MOVE also renews a long press without generating jitter.
                if (action == MotionEvent.ACTION_MOVE && x == touchX && y == touchY) return;
                touchX = x;
                touchY = y;
                injectTouch(touchDisplay, x, y, touchDown, action);
                if (action == MotionEvent.ACTION_UP) {
                    captureHandler.removeCallbacks(touchTimeout);
                    touchDown = -1;
                    touchOwner = null;
                }
            } catch (Exception e) {
                cancelTouch();
                throw e;
            }
        }
    }

    void scroll(String expected, int x, int y, int horizontal, int vertical) throws Exception {
        synchronized (inputLock) {
            checkPoint(inputSize(expected), x, y);
            if (horizontal < -8000 || horizontal > 8000 || vertical < -8000 || vertical > 8000) {
                throw new IllegalArgumentException("Invalid scroll delta");
            }
            int target = liveDisplay();
            MotionEvent.PointerProperties pointer = new MotionEvent.PointerProperties();
            pointer.id = 0;
            pointer.toolType = MotionEvent.TOOL_TYPE_MOUSE;
            MotionEvent.PointerCoords coords = new MotionEvent.PointerCoords();
            coords.x = x;
            coords.y = y;
            coords.setAxisValue(MotionEvent.AXIS_HSCROLL, horizontal / 1000f);
            coords.setAxisValue(MotionEvent.AXIS_VSCROLL, vertical / 1000f);
            long now = SystemClock.uptimeMillis();
            MotionEvent event = MotionEvent.obtain(now, now, MotionEvent.ACTION_SCROLL,
                    1, new MotionEvent.PointerProperties[]{pointer}, new MotionEvent.PointerCoords[]{coords},
                    0, 0, 1, 1, 0, 0, InputDevice.SOURCE_MOUSE, 0);
            try { inject(event, target); }
            finally { event.recycle(); }
        }
    }

    // Compatibility path for the original CLI and P1 clients. No display or
    // input lock is held between samples.
    void gesture(String expected, int x, int y, int endX, int endY, int duration) throws Exception {
        gesture(expected, x, y, endX, endY, duration, null);
    }

    void gesture(String expected, int x, int y, int endX, int endY, int duration,
                 LocalSocket request) throws Exception {
        Geometry size = inputSize(expected);
        checkPoint(size, x, y);
        checkPoint(size, endX, endY);
        if (duration < 0 || duration > 700) throw new IllegalArgumentException("Invalid gesture duration");
        long down = SystemClock.uptimeMillis();
        if (request != null) Main.requireConnected(request);
        pointer(expected, "down", x, y);
        try {
            for (int elapsed = 16; elapsed < duration; elapsed += 16) {
                SystemClock.sleep(Math.max(0, down + elapsed - SystemClock.uptimeMillis()));
                if (request != null) Main.requireConnected(request);
                pointer(expected, "move", x + (endX - x) * elapsed / duration,
                        y + (endY - y) * elapsed / duration);
            }
            SystemClock.sleep(Math.max(0, down + duration - SystemClock.uptimeMillis()));
            if (request != null) Main.requireConnected(request);
            pointer(expected, "up", endX, endY);
        } catch (Exception e) {
            try { pointer(expected, "cancel", x, y); } catch (Exception ignored) { }
            throw e;
        }
    }

    private static void checkPoint(Geometry size, int x, int y) {
        if (x < 0 || x >= size.width || y < 0 || y >= size.height) {
            throw new IllegalArgumentException("Coordinates outside the frame");
        }
    }

    void back() throws Exception {
        key("back", 0, null);
    }

    void key(String value, int modifiers, String expected) throws Exception {
        if (modifiers < 0 || modifiers > 3) throw new IllegalArgumentException("Invalid modifiers");
        int meta = 0;
        if ((modifiers & 1) != 0) meta |= KeyEvent.META_SHIFT_ON | KeyEvent.META_SHIFT_LEFT_ON;
        if ((modifiers & 2) != 0) meta |= KeyEvent.META_CTRL_ON | KeyEvent.META_CTRL_LEFT_ON;
        int code = switch (value) {
            case "back" -> KeyEvent.KEYCODE_BACK;
            case "enter" -> KeyEvent.KEYCODE_ENTER;
            case "delete" -> KeyEvent.KEYCODE_DEL;
            case "forward-delete" -> KeyEvent.KEYCODE_FORWARD_DEL;
            case "tab" -> KeyEvent.KEYCODE_TAB;
            case "up" -> KeyEvent.KEYCODE_DPAD_UP;
            case "down" -> KeyEvent.KEYCODE_DPAD_DOWN;
            case "left" -> KeyEvent.KEYCODE_DPAD_LEFT;
            case "right" -> KeyEvent.KEYCODE_DPAD_RIGHT;
            case "home" -> KeyEvent.KEYCODE_MOVE_HOME;
            case "end" -> KeyEvent.KEYCODE_MOVE_END;
            case "page-up" -> KeyEvent.KEYCODE_PAGE_UP;
            case "page-down" -> KeyEvent.KEYCODE_PAGE_DOWN;
            default -> KeyEvent.KEYCODE_UNKNOWN;
        };
        if (code == KeyEvent.KEYCODE_UNKNOWN) {
            if (value.length() != 1 || value.charAt(0) < 32 || value.charAt(0) > 126
                    || ((modifiers & 2) != 0 && !"acvxyz".contains(value))) {
                throw new IllegalArgumentException("Unsupported key");
            }
            KeyCharacterMap map;
            synchronized (inputLock) {
                if (keyboard == null) keyboard = KeyCharacterMap.load(KeyCharacterMap.VIRTUAL_KEYBOARD);
                map = keyboard;
            }
            KeyEvent[] events = map.getEvents(value.toCharArray());
            // Fold Shift into the printable key so a dropped connection can
            // never leave a standalone modifier pressed.
            if (events != null) for (KeyEvent event : events) {
                if (event.getAction() == KeyEvent.ACTION_DOWN && !KeyEvent.isModifierKey(event.getKeyCode())) {
                    code = event.getKeyCode();
                    meta |= event.getMetaState();
                    break;
                }
            }
            if (code == KeyEvent.KEYCODE_UNKNOWN) throw new IllegalArgumentException("Unsupported key");
        }
        synchronized (inputLock) {
            if (expected != null) inputSize(expected);
            int target = liveDisplay();
            long now = SystemClock.uptimeMillis();
            inject(new KeyEvent(now, now, KeyEvent.ACTION_DOWN, code,
                    0, meta, KeyCharacterMap.VIRTUAL_KEYBOARD, 0, 0, InputDevice.SOURCE_KEYBOARD), target);
            inject(new KeyEvent(now, SystemClock.uptimeMillis(), KeyEvent.ACTION_UP, code,
                    0, meta, KeyCharacterMap.VIRTUAL_KEYBOARD, 0, 0, InputDevice.SOURCE_KEYBOARD), target);
        }
    }

    interface BeforeEdit { void check() throws Exception; }

    void setFocusedText(UiAutomation automation, String text, boolean insert, String expected,
                        BeforeEdit beforeEdit) throws Exception {
        if (expected != null) inputSize(expected);
        int target = liveDisplay();
        List<AccessibilityWindowInfo> windows = automation.getWindowsOnAllDisplays().get(target);
        if (windows != null) for (AccessibilityWindowInfo window : windows) {
            if (window.getDisplayId() != target || !window.isFocused()) continue;
            AccessibilityNodeInfo root = window.getRoot();
            if (root == null) continue;
            AccessibilityNodeInfo focused = root.findFocus(AccessibilityNodeInfo.FOCUS_INPUT);
            if (focused == null || !focused.isVisibleToUser() || !focused.isEditable() || focused.isPassword()) continue;
            int cursor = -1;
            String replacement = text;
            if (!focused.refresh() || !focused.isFocused() || focused.isPassword()
                    || !focused.isEditable() || !focused.isVisibleToUser()) continue;
            if (insert) {
                CharSequence current = focused.getText();
                String previous = current == null || focused.isShowingHintText() ? "" : current.toString();
                int a = focused.getTextSelectionStart(), b = focused.getTextSelectionEnd();
                if (current == null && (a != 0 || b != 0)) continue;
                if (previous.isEmpty() && a <= 0 && b <= 0) a = b = 0;
                int start = Math.min(a, b), end = Math.max(a, b);
                if (start < 0 || end > previous.length()) continue;
                if (previous.length() - (end - start) + text.length() > 1000) {
                    throw new IOException("Text exceeds 1000 UTF-16 code units");
                }
                replacement = previous.substring(0, start) + text + previous.substring(end);
                cursor = start + text.length();
            }
            Bundle args = new Bundle();
            args.putCharSequence(AccessibilityNodeInfo.ACTION_ARGUMENT_SET_TEXT_CHARSEQUENCE, replacement);
            if (expected != null) inputSize(expected);
            beforeEdit.check();
            if (!focused.performAction(AccessibilityNodeInfo.ACTION_SET_TEXT, args)) continue;
            if (cursor >= 0) {
                Bundle selection = new Bundle();
                selection.putInt(AccessibilityNodeInfo.ACTION_ARGUMENT_SELECTION_START_INT, cursor);
                selection.putInt(AccessibilityNodeInfo.ACTION_ARGUMENT_SELECTION_END_INT, cursor);
                focused.performAction(AccessibilityNodeInfo.ACTION_SET_SELECTION, selection);
            }
            return;
        }
        throw new IOException("No supported focused text field on this workspace");
    }

    String topActivity(List<?> runningTasks) throws Exception {
        int target = displayId();
        for (Object candidate : runningTasks) {
            if (Main.taskDisplay(candidate) != target) continue;
            ActivityManager.RunningTaskInfo task = (ActivityManager.RunningTaskInfo) candidate;
            if (task.topActivity != null && (boolean) task.getClass().getField("isVisible").get(task)) {
                return task.topActivity.flattenToShortString();
            }
        }
        return null;
    }

    JSONObject status(List<?> runningTasks, boolean unlocked, boolean actionable, String unavailableReason) throws Exception {
        Display logical = display.getDisplay();
        int state = logical.getState();
        boolean valid = logical.getDisplayId() > Display.DEFAULT_DISPLAY && logical.isValid();
        JSONObject result = new JSONObject()
                .put("workspace_id", workspaceId)
                .put("display_id", logical.getDisplayId())
                .put("display_valid", valid)
                .put("virtual_display_state", state)
                .put("display_active", valid && state == Display.STATE_ON)
                .put("actionable", actionable)
                .put("unavailable_reason",
                        unavailableReason == null || unavailableReason.isEmpty() ? JSONObject.NULL : unavailableReason);
        synchronized (modeLock) {
            Geometry size = geometry();
            result.put("width", size.width).put("height", size.height).put("dpi", settings.dpi())
                    .put("rotation", size.rotation)
                    .put("capture_mode", captureMode)
                    .put("live_read_only", liveOwner != null && liveReadOnly)
                    .put("geometry_id", size.equals(surfaceGeometry) ? geometryToken() : JSONObject.NULL)
                    .put("last_mode_switch_ms", lastModeSwitchMs < 0 ? JSONObject.NULL : lastModeSwitchMs)
                    .put("last_first_frame_ms",
                            lastFirstFrameAfterSwitchMs < 0 ? JSONObject.NULL : lastFirstFrameAfterSwitchMs)
                    .put("video", video == null ? JSONObject.NULL : video.stats());
        }
        String screenState = actionable ? "app" : switch (Objects.toString(unavailableReason, "")) {
            case "device_asleep" -> "asleep";
            case "bfu_locked", "device_locked", "keyguard_locked", "wrong_user" -> "locked";
            default -> "unavailable";
        };
        if (unlocked && runningTasks != null) {
            String top = topActivity(runningTasks);
            result.put("visible_top_activity", top == null ? JSONObject.NULL : top);
            if (actionable && top == null) screenState = "idle_empty";
        }
        result.put("screen_state", screenState);
        synchronized (frameLock) {
            result.put("frame_sequence", frameSequence)
                    .put("frame_age_ms", frameSequence == 0 ? JSONObject.NULL
                            : SystemClock.elapsedRealtime() - lastFrameElapsed);
        }
        return result;
    }

    private void injectTouch(int target, int x, int y, long down, int action) throws Exception {
        MotionEvent.PointerProperties pointer = new MotionEvent.PointerProperties();
        pointer.id = 0;
        pointer.toolType = MotionEvent.TOOL_TYPE_FINGER;
        MotionEvent.PointerCoords coords = new MotionEvent.PointerCoords();
        coords.x = x;
        coords.y = y;
        coords.pressure = action == MotionEvent.ACTION_DOWN || action == MotionEvent.ACTION_MOVE ? 1 : 0;
        coords.size = 1;
        MotionEvent event = MotionEvent.obtain(down, SystemClock.uptimeMillis(), action,
                1, new MotionEvent.PointerProperties[]{pointer}, new MotionEvent.PointerCoords[]{coords},
                0, 0, 1, 1, 0, 0, InputDevice.SOURCE_TOUCHSCREEN, 0);
        try {
            inject(event, target);
        } finally {
            event.recycle();
        }
    }

    private void inject(InputEvent event, int target) throws Exception {
        if (liveDisplay() != target) throw new IllegalStateException("Target display changed");
        // All callers hold inputLock. Resolve the hidden SDK methods once per
        // workspace instead of looking them up at pointer sampling frequency.
        if (inputManager == null) {
            Class<?> input = Class.forName("android.hardware.input.InputManagerGlobal");
            setDisplayId = InputEvent.class.getMethod("setDisplayId", int.class);
            injectInputEvent = input.getMethod("injectInputEvent", InputEvent.class, int.class);
            inputManager = input.getMethod("getInstance").invoke(null);
        }
        setDisplayId.invoke(event, target);
        // Android InputEventInjectionSync.WAIT_FOR_RESULT.
        if (!(boolean) injectInputEvent.invoke(inputManager, event, 1)) {
            throw new IOException("Android rejected input for display " + target);
        }
    }

    private static Rect visibleBounds(AccessibilityNodeInfo node, Geometry size) {
        Rect rawBounds = new Rect();
        node.getBoundsInScreen(rawBounds);
        Rect visibleBounds = new Rect(rawBounds);
        boolean inViewport = visibleBounds.intersect(0, 0, size.width, size.height)
                && visibleBounds.width() >= 2 && visibleBounds.height() >= 2;
        return inViewport ? visibleBounds : null;
    }

    private static String identity(AccessibilityNodeInfo node, String text, String desc) {
        return new JSONArray().put(node.getWindowId())
                .put(excerpt(node.getClassName())).put(excerpt(node.getViewIdResourceName()))
                .put(excerpt(node.getPackageName())).put(text).put(desc).toString();
    }

    private static void flatten(AccessibilityNodeInfo node, JSONArray out, int[] budget, int[] visited, int depth,
                                Geometry size, List<Control> refs, String filter, String query) throws Exception {
        visited[0]++;
        Rect bounds = visibleBounds(node, size);
        if (bounds != null && node.isVisibleToUser()
                && appendControl(node, bounds, depth, out, refs, filter, query)) {
            budget[0]--;
        }
        for (int i = 0; i < node.getChildCount() && budget[0] > 0 && visited[0] < VISIT_LIMIT; i++) {
            AccessibilityNodeInfo child = node.getChild(i);
            if (child != null) flatten(child, out, budget, visited, depth + 1, size, refs, filter, query);
        }
    }

    private static boolean appendControl(AccessibilityNodeInfo node, Rect bounds, int depth, JSONArray out,
                                         List<Control> refs, String filter, String query) throws Exception {
        boolean clickable = node.isClickable(), editable = node.isEditable(), scrollable = node.isScrollable();
        boolean password = node.isPassword();
        String text = password ? "" : sanitizeExcerpt(node.getText());
        String desc = password ? "" : sanitizeExcerpt(node.getContentDescription());
        boolean interactive = clickable || editable || scrollable;
        boolean hasText = !text.isEmpty() || !desc.isEmpty();
        boolean meaningful = interactive || hasText;
        if (!meaningful || ("interactive".equals(filter) && !interactive) || ("text".equals(filter) && !hasText)) {
            return false;
        }
        String resourceId = excerpt(node.getViewIdResourceName());
        if (!query.isEmpty() && !text.toLowerCase(Locale.ROOT).contains(query)
                && !desc.toLowerCase(Locale.ROOT).contains(query)
                && !resourceId.toLowerCase(Locale.ROOT).contains(query)) return false;

        JSONObject entry = new JSONObject().put("bounds", rect(bounds)).put("depth", depth)
                .put("in_viewport", true).put("center", new JSONArray().put(bounds.centerX()).put(bounds.centerY()))
                .put("class", excerpt(node.getClassName())).put("package", excerpt(node.getPackageName()))
                .put("resource_id", resourceId).put("password", password).put("clickable", clickable)
                .put("editable", editable).put("scrollable", scrollable);
        if (!password) {
            entry.put("text", text).put("description", desc);
            if (refs != null && node.isEnabled() && interactive) {
                refs.add(new Control(node, identity(node, text, desc), bounds));
                entry.put("control_id", refs.size());
            }
        }
        out.put(entry);
        return true;
    }

    private static String sanitizeExcerpt(CharSequence raw) {
        return raw == null ? "" : excerpt(INLINE_IMAGE.matcher(raw).replaceAll("[inline-image]").strip());
    }

    private static String excerpt(CharSequence text) {
        return text == null ? "" : text.subSequence(0, Math.min(text.length(), 256)).toString();
    }

    private static JSONArray rect(Rect rect) {
        return new JSONArray().put(rect.left).put(rect.top).put(rect.right).put(rect.bottom);
    }

    private void closeFrames() {
        synchronized (frameLock) {
            closed = true;
            reader.setOnImageAvailableListener(null, null);
            if (latest != null) {
                latest.close();
                latest = null;
            }
            reader.close();
            frameLock.notifyAll();
        }
        captureThread.quitSafely();
    }

    @Override
    public void close() {
        synchronized (modeLock) {
            endInput();
            if (video != null) {
                try { display.setSurface(null); } catch (Exception ignored) { }
                video.close();
                video = null;
            }
        }
        try { display.release(); } catch (Exception ignored) { }
        closeFrames();
    }
}
