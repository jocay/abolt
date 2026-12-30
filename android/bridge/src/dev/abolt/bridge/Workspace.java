package dev.abolt.bridge;

import android.app.ActivityManager;
import android.app.UiAutomation;
import android.content.ComponentName;
import android.graphics.Bitmap;
import android.graphics.PixelFormat;
import android.graphics.Point;
import android.graphics.Rect;
import android.hardware.display.DisplayManager;
import android.hardware.display.VirtualDisplay;
import android.media.Image;
import android.media.ImageReader;
import android.os.Bundle;
import android.os.Handler;
import android.os.HandlerThread;
import android.os.SystemClock;
import android.view.Display;
import android.view.InputDevice;
import android.view.InputEvent;
import android.view.KeyEvent;
import android.view.MotionEvent;
import android.view.Surface;
import android.view.accessibility.AccessibilityNodeInfo;
import android.view.accessibility.AccessibilityWindowInfo;

import org.json.JSONArray;
import org.json.JSONObject;

import java.io.ByteArrayOutputStream;
import java.io.File;
import java.io.IOException;
import java.nio.ByteBuffer;
import java.util.List;
import java.util.UUID;
import java.util.concurrent.TimeUnit;

/**
 * Owns one persistent VirtualDisplay ("human" or "ai") and manages its mutually-exclusive
 * capture pipeline ("still" lossless ImageReader vs "video" H.264 MediaCodec Surface).
 */
final class Workspace implements AutoCloseable {
    static final int WIDTH = 720;
    static final int HEIGHT = 1280;
    static final int DPI = 280;

    private final String workspaceId;
    private final HandlerThread captureThread;
    private ImageReader reader;
    private final VirtualDisplay display;
    private final String instanceId = UUID.randomUUID().toString();
    private int naturalWidth = WIDTH, naturalHeight = HEIGHT;
    private Geometry surfaceGeometry;
    private long generation;

    private final Object frameLock = new Object();
    private Image latest;
    private long frameSequence;
    private long lastFrameElapsed;
    private boolean closed;

    private final Object modeLock = new Object();
    private String captureMode = "still";
    private VideoPipeline video;
    private Object liveOwner;
    private long lastModeSwitchMs = -1;
    private long lastFirstFrameAfterSwitchMs = -1;

    Workspace(String workspaceId, DisplayManager displays) throws Exception {
        this.workspaceId = workspaceId;
        this.captureThread = new HandlerThread("abolt-capture-" + workspaceId);
        this.reader = ImageReader.newInstance(WIDTH, HEIGHT, PixelFormat.RGBA_8888, 3);
        this.captureThread.start();
        try {
            reader.setOnImageAvailableListener(this::onFrame, new Handler(captureThread.getLooper()));
            int flags = DisplayManager.VIRTUAL_DISPLAY_FLAG_PUBLIC
                    | DisplayManager.VIRTUAL_DISPLAY_FLAG_OWN_CONTENT_ONLY
                    | displayFlag("TRUSTED") | displayFlag("SUPPORTS_TOUCH")
                    | displayFlag("DESTROY_CONTENT_ON_REMOVAL");
            this.display = displays.createVirtualDisplay("abolt-" + workspaceId, WIDTH, HEIGHT, DPI,
                    reader.getSurface(), flags);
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

    int liveDisplay() {
        Display target = display.getDisplay();
        if (target.getDisplayId() <= Display.DEFAULT_DISPLAY || !target.isValid()) {
            throw new IllegalStateException("Virtual display for " + workspaceId + " is unavailable");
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
                VideoPipeline pipeline = new VideoPipeline(workspaceId, surfaceGeometry.width, surfaceGeometry.height);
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

    record Geometry(int width, int height, int rotation) { }

    @SuppressWarnings("deprecation")
    private Geometry geometry() {
        Display logical = display.getDisplay();
        Point size = new Point();
        logical.getRealSize(size);
        if (size.x <= 0 || size.y <= 0 || size.x > 1280 || size.y > 1280) {
            throw new IllegalStateException("Unsupported virtual display size on " + workspaceId);
        }
        return new Geometry(size.x, size.y, logical.getRotation());
    }

    private String geometryToken() { return instanceId + ":" + generation; }

    private void syncGeometry() throws Exception {
        Geometry actual = geometry();
        if (actual.equals(surfaceGeometry)) return;
        ImageReader next = ImageReader.newInstance(actual.width, actual.height, PixelFormat.RGBA_8888, 3);
        try {
            next.setOnImageAvailableListener(this::onFrame, new Handler(captureThread.getLooper()));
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

    void resize(String orientation) throws Exception {
        synchronized (modeLock) {
            liveDisplay();
            if (!"portrait".equals(orientation) && !"landscape".equals(orientation)) {
                throw new IllegalArgumentException("Use portrait or landscape");
            }
            // Resize the existing display so Android relayouts the same tasks in the new orientation.
            boolean swap = "landscape".equals(orientation) ^ (geometry().rotation % 2 != 0);
            int width = swap ? HEIGHT : WIDTH, height = swap ? WIDTH : HEIGHT;
            if (width == naturalWidth && height == naturalHeight) return;
            Geometry previous = geometry();
            display.resize(width, height, DPI);
            naturalWidth = width;
            naturalHeight = height;
            long until = SystemClock.elapsedRealtime() + 800;
            while (geometry().equals(previous) && SystemClock.elapsedRealtime() < until) SystemClock.sleep(20);
            syncGeometry();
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

        void requestSyncFrame() { pipeline.requestSyncFrame(); }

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
                try { switchMode("still"); } catch (Exception e) {
                    System.err.printf("abolt video[%s] cleanup failed: %s%n", workspaceId, e.getMessage());
                } finally { liveOwner = null; }
            }
        }
    }

    LiveVideo openLiveVideo() throws Exception {
        synchronized (modeLock) {
            if (liveOwner != null) throw new IOException("Workspace already has a browser stream");
            Object owner = new Object();
            try {
                switchMode("video");
                LiveVideo live = new LiveVideo(owner, video, video.openLiveReader());
                liveOwner = owner;
                return live;
            } catch (Exception e) {
                try { switchMode("still"); } catch (Exception ignored) { }
                throw e;
            }
        }
    }

    void requestVideoSync() {
        synchronized (modeLock) {
            if (video != null && liveOwner != null) video.requestSyncFrame();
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
        Geometry size;
        synchronized (modeLock) {
            syncGeometry();
            size = surfaceGeometry;
            if (!"still".equals(captureMode)) {
                throw new IllegalStateException(
                        "Workspace '" + workspaceId + "' is in video mode; switch to still mode for PNG capture");
            }
        }
        int width = size.width, height = size.height;
        int[] pixels = new int[width * height];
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
            for (int y = 0; y < height; y++) {
                int offset = start + y * row;
                for (int x = 0; x < width; x++, offset += stride) {
                    int r = buffer.get(offset) & 255, g = buffer.get(offset + 1) & 255;
                    int b = buffer.get(offset + 2) & 255;
                    pixels[y * width + x] = 0xff000000 | r << 16 | g << 8 | b;
                }
            }
        }
        Bitmap bitmap = Bitmap.createBitmap(pixels, width, height, Bitmap.Config.ARGB_8888);
        try {
            ByteArrayOutputStream out = new ByteArrayOutputStream();
            if (!bitmap.compress(Bitmap.CompressFormat.PNG, 100, out)) throw new IOException("PNG encoding failed");
            return out.toByteArray();
        } finally {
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
        int target = liveDisplay();
        Geometry size = geometry();
        List<AccessibilityWindowInfo> found = automation.getWindowsOnAllDisplays().get(target);
        JSONArray windows = new JSONArray();
        int[] budget = { 250 };
        if (found != null) {
            for (AccessibilityWindowInfo window : found) {
                if (budget[0] == 0) break;
                if (window.getDisplayId() != target) continue;
                Rect bounds = new Rect();
                window.getBoundsInScreen(bounds);
                JSONObject item = new JSONObject().put("window_id", window.getId())
                        .put("type", window.getType()).put("layer", window.getLayer())
                        .put("title", excerpt(window.getTitle())).put("bounds", rect(bounds));
                AccessibilityNodeInfo root = window.getRoot();
                if (root != null) {
                    JSONArray nodes = new JSONArray();
                    flatten(root, nodes, budget, 0, size);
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
                .put("node_limit_reached", budget[0] == 0)
                .put("windows", windows);
    }

    void tap(int x, int y) throws Exception {
        gesture(null, x, y, x, y, 0);
    }

    void gesture(String expected, int x, int y, int endX, int endY, int duration) throws Exception {
        synchronized (modeLock) {
            int target = liveDisplay();
            Geometry size = geometry();
            if (expected != null && (liveOwner == null || !expected.equals(geometryToken())
                    || !size.equals(surfaceGeometry))) {
                throw new IllegalStateException("Video geometry changed; wait for a new frame");
            }
            checkPoint(size, x, y);
            checkPoint(size, endX, endY);
            if (duration < 0 || duration > 700) throw new IllegalArgumentException("Invalid gesture duration");
            long down = SystemClock.uptimeMillis();
            int lastX = x, lastY = y;
            injectTouch(target, x, y, down, MotionEvent.ACTION_DOWN);
            try {
                for (int elapsed = 16; elapsed < duration; elapsed += 16) {
                    SystemClock.sleep(Math.max(0, down + elapsed - SystemClock.uptimeMillis()));
                    if (!size.equals(geometry())) throw new IOException("Display rotated during gesture");
                    lastX = x + (endX - x) * elapsed / duration;
                    lastY = y + (endY - y) * elapsed / duration;
                    injectTouch(target, lastX, lastY, down, MotionEvent.ACTION_MOVE);
                }
                SystemClock.sleep(Math.max(0, down + duration - SystemClock.uptimeMillis()));
                if (!size.equals(geometry())) throw new IOException("Display rotated during gesture");
                injectTouch(target, endX, endY, down, MotionEvent.ACTION_UP);
            } catch (Exception e) {
                try { injectTouch(target, lastX, lastY, down, MotionEvent.ACTION_CANCEL); } catch (Exception ignored) { }
                throw e;
            }
        }
    }

    private static void checkPoint(Geometry size, int x, int y) {
        if (x < 0 || x >= size.width || y < 0 || y >= size.height) {
            throw new IllegalArgumentException("Coordinates outside the frame");
        }
    }

    void back() throws Exception {
        key(KeyEvent.KEYCODE_BACK);
    }

    void key(int key) throws Exception {
        int target = liveDisplay();
        long now = SystemClock.uptimeMillis();
        inject(new KeyEvent(now, now, KeyEvent.ACTION_DOWN, key,
                0, 0, -1, 0, 0, InputDevice.SOURCE_KEYBOARD), target);
        inject(new KeyEvent(now, SystemClock.uptimeMillis(), KeyEvent.ACTION_UP, key,
                0, 0, -1, 0, 0, InputDevice.SOURCE_KEYBOARD), target);
    }

    void setFocusedText(UiAutomation automation, String text) throws IOException {
        int target = liveDisplay();
        List<AccessibilityWindowInfo> windows = automation.getWindowsOnAllDisplays().get(target);
        if (windows != null) for (AccessibilityWindowInfo window : windows) {
            if (window.getDisplayId() != target || !window.isFocused()) continue;
            AccessibilityNodeInfo root = window.getRoot();
            if (root == null) continue;
            AccessibilityNodeInfo focused = root.findFocus(AccessibilityNodeInfo.FOCUS_INPUT);
            if (focused == null || !focused.isVisibleToUser() || !focused.isEditable() || focused.isPassword()) continue;
            Bundle args = new Bundle();
            args.putCharSequence(AccessibilityNodeInfo.ACTION_ARGUMENT_SET_TEXT_CHARSEQUENCE, text);
            if (focused.performAction(AccessibilityNodeInfo.ACTION_SET_TEXT, args)) return;
        }
        throw new IOException("No supported focused text field on this workspace");
    }

    JSONObject status(List<?> runningTasks, boolean unlocked) throws Exception {
        Display logical = display.getDisplay();
        Geometry size = geometry();
        JSONObject result = new JSONObject()
                .put("workspace_id", workspaceId)
                .put("display_id", logical.getDisplayId())
                .put("display_valid", logical.isValid())
                .put("width", size.width).put("height", size.height).put("dpi", DPI)
                .put("rotation", size.rotation)
                .put("virtual_display_state", logical.getState());
        synchronized (modeLock) {
            result.put("capture_mode", captureMode)
                    .put("geometry_id", size.equals(surfaceGeometry) ? geometryToken() : JSONObject.NULL)
                    .put("last_mode_switch_ms", lastModeSwitchMs < 0 ? JSONObject.NULL : lastModeSwitchMs)
                    .put("last_first_frame_ms",
                            lastFirstFrameAfterSwitchMs < 0 ? JSONObject.NULL : lastFirstFrameAfterSwitchMs)
                    .put("video", video == null ? JSONObject.NULL : video.stats());
        }
        if (unlocked && runningTasks != null) {
            ComponentName top = null;
            for (Object candidate : runningTasks) {
                if (Main.taskDisplay(candidate) != logical.getDisplayId()) continue;
                ActivityManager.RunningTaskInfo task = (ActivityManager.RunningTaskInfo) candidate;
                if (task.topActivity != null && (boolean) task.getClass().getField("isVisible").get(task)) {
                    top = task.topActivity;
                    break;
                }
            }
            result.put("visible_top_activity", top == null ? JSONObject.NULL : top.flattenToShortString());
        }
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
        InputEvent.class.getMethod("setDisplayId", int.class).invoke(event, target);
        Class<?> input = Class.forName("android.hardware.input.InputManagerGlobal");
        Object manager = input.getMethod("getInstance").invoke(null);
        // Android InputEventInjectionSync.WAIT_FOR_RESULT.
        if (!(boolean) input.getMethod("injectInputEvent", InputEvent.class, int.class)
                .invoke(manager, event, 1)) {
            throw new IOException("Android rejected input for display " + target);
        }
    }

    private static void flatten(AccessibilityNodeInfo node, JSONArray out, int[] budget, int depth, Geometry size)
            throws Exception {
        if (budget[0] <= 0 || depth > 24) return;
        budget[0]--;
        Rect bounds = new Rect();
        node.getBoundsInScreen(bounds);
        if (node.isVisibleToUser() && bounds.intersect(0, 0, size.width, size.height)) {
            JSONObject entry = new JSONObject().put("bounds", rect(bounds)).put("depth", depth)
                    .put("class", excerpt(node.getClassName())).put("package", excerpt(node.getPackageName()))
                    .put("resource_id", excerpt(node.getViewIdResourceName()))
                    .put("password", node.isPassword()).put("clickable", node.isClickable())
                    .put("editable", node.isEditable()).put("scrollable", node.isScrollable());
            if (!node.isPassword()) {
                entry.put("text", excerpt(node.getText())).put("description", excerpt(node.getContentDescription()));
            }
            out.put(entry);
        }
        for (int i = 0; depth < 24 && i < node.getChildCount() && budget[0] > 0 && i < 250; i++) {
            AccessibilityNodeInfo child = node.getChild(i);
            if (child != null) flatten(child, out, budget, depth + 1, size);
        }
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
