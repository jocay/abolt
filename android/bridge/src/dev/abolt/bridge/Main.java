package dev.abolt.bridge;

import android.app.ActivityManager;
import android.app.KeyguardManager;
import android.app.UiAutomation;
import android.content.ComponentName;
import android.content.Context;
import android.content.Intent;
import android.graphics.Bitmap;
import android.graphics.PixelFormat;
import android.graphics.Point;
import android.graphics.Rect;
import android.hardware.display.DisplayManager;
import android.hardware.display.VirtualDisplay;
import android.media.Image;
import android.media.ImageReader;
import android.net.LocalServerSocket;
import android.net.LocalSocket;
import android.net.LocalSocketAddress;
import android.os.Build;
import android.os.Handler;
import android.os.HandlerThread;
import android.os.Looper;
import android.os.PowerManager;
import android.os.SystemClock;
import android.os.UserManager;
import android.system.Os;
import android.view.Display;
import android.view.InputDevice;
import android.view.InputEvent;
import android.view.KeyEvent;
import android.view.MotionEvent;
import android.view.accessibility.AccessibilityNodeInfo;
import android.view.accessibility.AccessibilityWindowInfo;

import org.json.JSONArray;
import org.json.JSONObject;

import java.io.ByteArrayOutputStream;
import java.io.DataInputStream;
import java.io.DataOutputStream;
import java.io.File;
import java.io.IOException;
import java.io.InputStream;
import java.lang.reflect.Method;
import java.nio.ByteBuffer;
import java.nio.charset.StandardCharsets;
import java.util.List;
import java.util.concurrent.TimeUnit;

public final class Main {
    private static final String SOCKET = "abolt.p0a";
    private static final int WIDTH = 720, HEIGHT = 1280, DPI = 280;
    private static final int MAX_RESPONSE = 8 * 1024 * 1024;
    private static final String WORKSPACE = "human";
    private static final String COMPONENT = "[A-Za-z][A-Za-z0-9_]*(\\.[A-Za-z0-9_]+)+/[A-Za-z_.$][A-Za-z0-9_.$]*";

    public static void main(String[] args) {
        try {
            if (Os.getuid() != 0) {
                throw new SecurityException("abolt P0a requires local root");
            }
            if (args.length == 1 && "serve".equals(args[0])) {
                if (Build.VERSION.SDK_INT != 36) {
                    throw new IllegalStateException("Only Android SDK 36 is supported by this prototype");
                }
                // Bind before creating the display to prevent duplicate bridge instances.
                try (LocalServerSocket server = new LocalServerSocket(SOCKET)) {
                    if (Looper.getMainLooper() == null) Looper.prepareMainLooper();
                    Class<?> activityThread = Class.forName("android.app.ActivityThread");
                    Object thread = activityThread.getMethod("systemMain").invoke(null);
                    Context context = (Context) activityThread.getMethod("getSystemContext").invoke(thread);
                    try (Workspace workspace = new Workspace(context)) {
                        Thread rpc = new Thread(() -> {
                            try {
                                serve(server, workspace);
                            } catch (Exception e) {
                                e.printStackTrace(System.err);
                                System.exit(1);
                            }
                        }, "abolt-rpc");
                        // The main looper cannot quit. A fatal accept error ends the process for the supervisor.
                        rpc.setUncaughtExceptionHandler((t, e) -> {
                            e.printStackTrace(System.err);
                            System.exit(1);
                        });
                        System.err.printf("abolt bridge ready, workspace=%s display=%d%n", WORKSPACE, workspace.id());
                        rpc.start();
                        Looper.loop();
                    }
                }
                return;
            }
            if (args.length == 0) {
                throw new IllegalArgumentException("Missing command");
            }
            client(args);
        } catch (Exception e) {
            System.err.println(message(e));
            System.exit(1);
        }
    }

    private static void client(String[] args) throws Exception {
        try (LocalSocket socket = new LocalSocket()) {
            socket.connect(new LocalSocketAddress(SOCKET));
            requireRootPeer(socket);
            socket.setSoTimeout(30000);
            DataOutputStream output = new DataOutputStream(socket.getOutputStream());
            output.writeInt(args.length);
            for (String arg : args) output.writeUTF(arg);
            output.flush();
            DataInputStream input = new DataInputStream(socket.getInputStream());
            boolean success = input.readBoolean();
            int size = input.readInt();
            if (size < 0 || size > MAX_RESPONSE) throw new IOException("Invalid response size");
            byte[] data = new byte[size];
            input.readFully(data);
            if (!success) throw new IOException(new String(data, StandardCharsets.UTF_8));
            System.out.write(data);
            System.out.flush();
            if (System.out.checkError()) throw new IOException("Could not write response");
        }
    }

    private static void serve(LocalServerSocket server, Workspace workspace) throws IOException {
        while (true) {
            LocalSocket accepted = server.accept();
            try (LocalSocket socket = accepted) {
                requireRootPeer(socket);
                socket.setSoTimeout(2000);
                DataInputStream input = new DataInputStream(socket.getInputStream());
                DataOutputStream output = new DataOutputStream(socket.getOutputStream());
                byte[] response;
                boolean success;
                try {
                    int count = input.readInt();
                    if (count < 1 || count > 3) throw new IOException("Invalid argument count");
                    String[] args = new String[count];
                    for (int i = 0; i < count; i++) args[i] = input.readUTF();
                    response = workspace.dispatch(args);
                    if (response.length > MAX_RESPONSE) throw new IOException("Response is too large");
                    success = true;
                } catch (Exception e) {
                    response = message(e).getBytes(StandardCharsets.UTF_8);
                    success = false;
                }
                output.writeBoolean(success);
                output.writeInt(response.length);
                output.write(response);
                output.flush();
            } catch (SecurityException | IOException ignored) {
                // Never process requests from a non-root peer.
            }
        }
    }

    private static void requireRootPeer(LocalSocket socket) throws IOException {
        if (socket.getPeerCredentials().getUid() != 0) throw new SecurityException("Peer is not root");
    }

    private static String message(Throwable e) {
        while (e instanceof java.lang.reflect.InvocationTargetException && e.getCause() != null) {
            e = e.getCause();
        }
        return e.getClass().getSimpleName() + ": " + e.getMessage();
    }

    private static byte[] json(JSONObject value) {
        return (value.toString() + "\n").getBytes(StandardCharsets.UTF_8);
    }

    private static final class Workspace implements AutoCloseable {
        private final Context context;
        private final DisplayManager displays;
        private final KeyguardManager keyguard;
        private final UserManager users;
        private final PowerManager power;
        private final PowerManager.WakeLock wake;
        private final HandlerThread captureThread;
        private final HandlerThread automationThread;
        private final ImageReader reader;
        private final VirtualDisplay display;
        private final Object frameLock = new Object();
        private final Method currentUser;
        private final Object tasks;
        private final Method getTasks;
        private final Method canLaunch;
        private Image latest;
        private long frameSequence;
        private long lastFrameElapsed;
        private boolean closed;
        private UiAutomation automation;

        Workspace(Context context) throws Exception {
            this.context = context;
            displays = context.getSystemService(DisplayManager.class);
            keyguard = context.getSystemService(KeyguardManager.class);
            users = context.getSystemService(UserManager.class);
            power = context.getSystemService(PowerManager.class);
            // A short screen wake lease keeps system policy awake while the primary panel is off.
            wake = power.newWakeLock(PowerManager.SCREEN_BRIGHT_WAKE_LOCK, "abolt:p0a");
            wake.setReferenceCounted(false);
            currentUser = ActivityManager.class.getMethod("getCurrentUser");
            tasks = Class.forName("android.app.ActivityTaskManager").getMethod("getService").invoke(null);
            Class<?> taskManager = Class.forName("android.app.IActivityTaskManager");
            getTasks = taskManager.getMethod("getTasks", int.class, boolean.class, boolean.class, int.class);
            canLaunch = taskManager.getMethod("isActivityStartAllowedOnDisplay",
                    int.class, Intent.class, String.class, int.class);

            captureThread = new HandlerThread("abolt-capture");
            automationThread = new HandlerThread("abolt-automation");
            reader = ImageReader.newInstance(WIDTH, HEIGHT, PixelFormat.RGBA_8888, 3);
            captureThread.start();
            automationThread.start();
            try {
                reader.setOnImageAvailableListener(this::onFrame, new Handler(captureThread.getLooper()));
                int flags = DisplayManager.VIRTUAL_DISPLAY_FLAG_PUBLIC
                        | DisplayManager.VIRTUAL_DISPLAY_FLAG_OWN_CONTENT_ONLY
                        | displayFlag("TRUSTED") | displayFlag("SUPPORTS_TOUCH")
                        | displayFlag("DESTROY_CONTENT_ON_REMOVAL");
                display = displays.createVirtualDisplay("abolt-" + WORKSPACE, WIDTH, HEIGHT, DPI,
                        reader.getSurface(), flags);
                if (display == null || id() <= Display.DEFAULT_DISPLAY) {
                    if (display != null) display.release();
                    throw new IllegalStateException("Android did not create a secondary display");
                }
            } catch (Exception e) {
                closeFrames();
                automationThread.quitSafely();
                throw e;
            }
        }

        private static int displayFlag(String name) throws Exception {
            return DisplayManager.class.getField("VIRTUAL_DISPLAY_FLAG_" + name).getInt(null);
        }

        private int id() {
            return display.getDisplay().getDisplayId();
        }

        private int liveDisplay() {
            Display target = display.getDisplay();
            if (target.getDisplayId() <= Display.DEFAULT_DISPLAY || !target.isValid()) {
                throw new IllegalStateException("Virtual display is unavailable");
            }
            return target.getDisplayId();
        }

        private int user() throws Exception {
            return (int) currentUser.invoke(null);
        }

        private void requireUnlockedOwner() throws Exception {
            if (user() != 0 || !users.isUserUnlocked() || keyguard.isKeyguardLocked()
                    || keyguard.isDeviceLocked()) {
                throw new IllegalStateException("The primary user must be active and locally unlocked");
            }
        }

        private void onFrame(ImageReader source) {
            synchronized (frameLock) {
                if (closed) return;
                Image image = source.acquireLatestImage();
                if (image == null) return;
                if (latest != null) latest.close();
                latest = image;
                frameSequence++;
                lastFrameElapsed = SystemClock.elapsedRealtime();
            }
        }

        private byte[] dispatch(String[] args) throws Exception {
            switch (args[0]) {
                case "status":
                    arity(args, 1);
                    return json(status());
                case "launch":
                    arity(args, 2);
                    requireUnlockedOwner();
                    return json(launch(args[1]));
                case "frame":
                    arity(args, 1);
                    requireUnlockedOwner();
                    liveDisplay();
                    requirePortraitGeometry();
                    byte[] png = frame();
                    requireUnlockedOwner();
                    return png;
                case "controls":
                    arity(args, 1);
                    requireUnlockedOwner();
                    JSONObject controls = controls(liveDisplay());
                    requireUnlockedOwner();
                    return json(controls);
                case "tap":
                    arity(args, 3);
                    requireUnlockedOwner();
                    tap(liveDisplay(), Integer.parseInt(args[1]), Integer.parseInt(args[2]));
                    return json(new JSONObject().put("display_id", id()).put("injected", true));
                case "back":
                    arity(args, 1);
                    requireUnlockedOwner();
                    back(liveDisplay());
                    return json(new JSONObject().put("display_id", id()).put("injected", true));
                case "wake-for":
                    arity(args, 2);
                    requireUnlockedOwner();
                    int seconds = Integer.parseInt(args[1]);
                    if (seconds < 5 || seconds > 150) throw new IllegalArgumentException("Invalid wake lease");
                    if (!power.isInteractive()) throw new IllegalStateException("Device is not interactive");
                    wake.acquire(seconds * 1000L);
                    return json(new JSONObject().put("wake_lease_seconds", seconds));
                default:
                    throw new IllegalArgumentException("Unknown command");
            }
        }

        private static void arity(String[] args, int expected) {
            if (args.length != expected) throw new IllegalArgumentException("Invalid argument count");
        }

        private JSONObject status() throws Exception {
            Display primary = displays.getDisplay(Display.DEFAULT_DISPLAY);
            JSONObject result = new JSONObject()
                    .put("workspace_id", WORKSPACE).put("display_id", id())
                    .put("display_valid", display.getDisplay().isValid())
                    .put("width", WIDTH).put("height", HEIGHT).put("dpi", DPI)
                    .put("rotation", display.getDisplay().getRotation())
                    .put("virtual_display_state", display.getDisplay().getState())
                    .put("primary_logical_display_state", primary == null ? JSONObject.NULL : primary.getState())
                    .put("interactive", power.isInteractive())
                    .put("user_id", user()).put("credential_storage_unlocked", users.isUserUnlocked())
                    .put("keyguard_locked", keyguard.isKeyguardLocked())
                    .put("device_locked", keyguard.isDeviceLocked())
                    .put("wake_lease_held", wake.isHeld());
            if (user() == 0 && users.isUserUnlocked() && !keyguard.isKeyguardLocked()
                    && !keyguard.isDeviceLocked()) {
                ComponentName top = null;
                for (Object candidate : runningTasks()) {
                    if (taskDisplay(candidate) != id()) continue;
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

        private JSONObject launch(String name) throws Exception {
            if (!name.matches(COMPONENT)) throw new IllegalArgumentException("Use an explicit package/activity");
            int target = liveDisplay();
            ComponentName component = ComponentName.unflattenFromString(name);
            Intent intent = new Intent(Intent.ACTION_MAIN).setComponent(component);
            if (!(boolean) canLaunch.invoke(tasks, target, intent, null, 0)) {
                throw new IllegalStateException("Activity is not allowed on the virtual display");
            }
            List<?> running = runningTasks();
            for (Object task : running) {
                int taskDisplay = taskDisplay(task);
                if (taskDisplay != target && hasPackage(task, component.getPackageName())) {
                    throw new IllegalStateException("Package already has a running task on display " + taskDisplay);
                }
            }
            // Never inherit log file FDs into /system/bin/cmd: Binder transfers fds 0/1/2
            // to system_server, which SELinux denies writing to module system_file logs.
            File devNull = new File("/dev/null");
            Process child = new ProcessBuilder("/system/bin/cmd", "activity", "start-activity",
                    "--user", "0", "--display", Integer.toString(target), "-a", Intent.ACTION_MAIN,
                    "-n", component.flattenToString())
                    .redirectInput(devNull)
                    .redirectOutput(devNull)
                    .start();
            ByteArrayOutputStream errBuf = new ByteArrayOutputStream();
            Thread drain = new Thread(() -> {
                byte[] chunk = new byte[512];
                try (InputStream err = child.getErrorStream()) {
                    int n;
                    while ((n = err.read(chunk)) != -1) {
                        synchronized (errBuf) {
                            if (errBuf.size() < 4096) {
                                errBuf.write(chunk, 0, Math.min(n, 4096 - errBuf.size()));
                            }
                        }
                    }
                } catch (IOException ignored) {
                }
            }, "abolt-cmd-err");
            drain.setDaemon(true);
            drain.start();
            try {
                if (!child.waitFor(8, TimeUnit.SECONDS)) throw new IOException("Activity launch timed out");
                try {
                    drain.join(500);
                } catch (InterruptedException e) {
                    Thread.currentThread().interrupt();
                }
                String stderr;
                synchronized (errBuf) {
                    stderr = new String(errBuf.toByteArray(), StandardCharsets.UTF_8).trim();
                }
                if (!stderr.isEmpty()) System.err.println(stderr);
                if (child.exitValue() != 0) {
                    throw new IOException("Activity manager returned " + child.exitValue()
                            + (stderr.isEmpty() ? "" : ": " + stderr));
                }
            } finally {
                if (child.isAlive()) child.destroyForcibly();
            }
            long deadline = SystemClock.elapsedRealtime() + 3000;
            do {
                requireUnlockedOwner();
                List<?> after = runningTasks();
                boolean foundOnTarget = false;
                ComponentName observedTop = null;
                for (Object task : after) {
                    if (!hasPackage(task, component.getPackageName())) continue;
                    if (taskDisplay(task) != target) {
                        throw new IllegalStateException("Package observed on the wrong display. No fallback attempted");
                    }
                    ActivityManager.RunningTaskInfo info = (ActivityManager.RunningTaskInfo) task;
                    if ((boolean) task.getClass().getField("isVisible").get(task)) {
                        foundOnTarget = true;
                        // Prefer a task whose topActivity belongs to the launched package, but
                        // accept cross-package top activities (such as runtime permission prompts)
                        // stacked on the launched package's visible task on the target display.
                        if (observedTop == null || (info.topActivity != null
                                && info.topActivity.getPackageName().equals(component.getPackageName()))) {
                            observedTop = info.topActivity;
                        }
                    }
                }
                if (foundOnTarget) {
                    return new JSONObject().put("display_id", target).put("component", name)
                            .put("top_activity", observedTop == null ? JSONObject.NULL : observedTop.flattenToShortString());
                }
                SystemClock.sleep(100);
            } while (SystemClock.elapsedRealtime() < deadline);
            throw new IllegalStateException("Package was not observed in a visible task on the target display");
        }

        private List<?> runningTasks() throws Exception {
            return (List<?>) getTasks.invoke(tasks, 128, false, false, Display.INVALID_DISPLAY);
        }

        private static int taskDisplay(Object task) throws Exception {
            return task.getClass().getField("displayId").getInt(task);
        }

        private static boolean hasPackage(Object task, String name) {
            ActivityManager.RunningTaskInfo info = (ActivityManager.RunningTaskInfo) task;
            return (info.topActivity != null && name.equals(info.topActivity.getPackageName()))
                    || (info.baseActivity != null && name.equals(info.baseActivity.getPackageName()));
        }

        private byte[] frame() throws IOException {
            int[] pixels = new int[WIDTH * HEIGHT];
            synchronized (frameLock) {
                if (latest == null) throw new IOException("No compositor frame available yet");
                Image.Plane plane = latest.getPlanes()[0];
                ByteBuffer buffer = plane.getBuffer();
                int start = buffer.position();
                int row = plane.getRowStride(), stride = plane.getPixelStride();
                if (stride < 4 || row < ((WIDTH - 1) * stride + 4)
                        || start + (long) (HEIGHT - 1) * row + (long) (WIDTH - 1) * stride + 4 > buffer.limit()) {
                    throw new IOException("Unexpected RGBA frame layout");
                }
                for (int y = 0; y < HEIGHT; y++) {
                    int offset = start + y * row;
                    for (int x = 0; x < WIDTH; x++, offset += stride) {
                        int r = buffer.get(offset) & 255, g = buffer.get(offset + 1) & 255;
                        int b = buffer.get(offset + 2) & 255;
                        pixels[y * WIDTH + x] = 0xff000000 | r << 16 | g << 8 | b;
                    }
                }
            }
            Bitmap bitmap = Bitmap.createBitmap(pixels, WIDTH, HEIGHT, Bitmap.Config.ARGB_8888);
            try {
                ByteArrayOutputStream out = new ByteArrayOutputStream();
                if (!bitmap.compress(Bitmap.CompressFormat.PNG, 100, out)) throw new IOException("PNG encoding failed");
                return out.toByteArray();
            } finally {
                bitmap.recycle();
            }
        }

        private UiAutomation automation() throws Exception {
            if (automation != null) return automation;
            Object connection = Class.forName("android.app.UiAutomationConnection").getConstructor().newInstance();
            UiAutomation next = UiAutomation.class.getConstructor(Looper.class,
                    Class.forName("android.app.IUiAutomationConnection"))
                    .newInstance(automationThread.getLooper(), connection);
            try {
                int keepServices = UiAutomation.class.getField("FLAG_DONT_SUPPRESS_ACCESSIBILITY_SERVICES").getInt(null);
                UiAutomation.class.getMethod("connect", int.class).invoke(next, keepServices);
                var serviceInfo = next.getServiceInfo();
                serviceInfo.flags |= android.accessibilityservice.AccessibilityServiceInfo.FLAG_RETRIEVE_INTERACTIVE_WINDOWS
                        | android.accessibilityservice.AccessibilityServiceInfo.FLAG_REPORT_VIEW_IDS;
                next.setServiceInfo(serviceInfo);
                automation = next;
                return next;
            } catch (Exception e) {
                disconnect(next);
                throw e;
            }
        }

        private JSONObject controls(int target) throws Exception {
            requirePortraitGeometry();
            List<AccessibilityWindowInfo> found = automation().getWindowsOnAllDisplays().get(target);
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
                        flatten(root, nodes, budget, 0);
                        item.put("nodes", nodes);
                    }
                    windows.put(item);
                }
            }
            return new JSONObject().put("display_id", target).put("width", WIDTH).put("height", HEIGHT)
                    .put("rotation", display.getDisplay().getRotation())
                    .put("node_limit_reached", budget[0] == 0).put("windows", windows);
        }

        private static void flatten(AccessibilityNodeInfo node, JSONArray out, int[] budget, int depth)
                throws Exception {
            if (budget[0] <= 0 || depth > 24) return;
            budget[0]--;
            Rect bounds = new Rect();
            node.getBoundsInScreen(bounds);
            if (node.isVisibleToUser() && bounds.intersect(0, 0, WIDTH, HEIGHT)) {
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
                if (child != null) flatten(child, out, budget, depth + 1);
            }
        }

        private static String excerpt(CharSequence text) {
            return text == null ? "" : text.subSequence(0, Math.min(text.length(), 256)).toString();
        }

        private static JSONArray rect(Rect rect) {
            return new JSONArray().put(rect.left).put(rect.top).put(rect.right).put(rect.bottom);
        }

        private void tap(int target, int x, int y) throws Exception {
            requirePortraitGeometry();
            if (x < 0 || x >= WIDTH || y < 0 || y >= HEIGHT) {
                throw new IllegalArgumentException("Coordinates outside the frame");
            }
            long now = SystemClock.uptimeMillis();
            injectTouch(target, x, y, now, MotionEvent.ACTION_DOWN);
            try {
                injectTouch(target, x, y, now, MotionEvent.ACTION_UP);
            } catch (Exception e) {
                try { injectTouch(target, x, y, now, MotionEvent.ACTION_CANCEL); } catch (Exception ignored) { }
                throw e;
            }
        }

        private void injectTouch(int target, int x, int y, long down, int action) throws Exception {
            MotionEvent.PointerProperties pointer = new MotionEvent.PointerProperties();
            pointer.id = 0;
            pointer.toolType = MotionEvent.TOOL_TYPE_FINGER;
            MotionEvent.PointerCoords coords = new MotionEvent.PointerCoords();
            coords.x = x;
            coords.y = y;
            coords.pressure = action == MotionEvent.ACTION_DOWN ? 1 : 0;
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

        @SuppressWarnings("deprecation")
        private void requirePortraitGeometry() {
            Display logical = display.getDisplay();
            Point real = new Point();
            logical.getRealSize(real);
            if (logical.getRotation() != android.view.Surface.ROTATION_0
                    || real.x != WIDTH || real.y != HEIGHT) {
                throw new IllegalStateException("Display geometry differs from the P0a portrait frame");
            }
        }

        private void back(int target) throws Exception {
            long now = SystemClock.uptimeMillis();
            inject(new KeyEvent(now, now, KeyEvent.ACTION_DOWN, KeyEvent.KEYCODE_BACK,
                    0, 0, -1, 0, 0, InputDevice.SOURCE_KEYBOARD), target);
            inject(new KeyEvent(now, SystemClock.uptimeMillis(), KeyEvent.ACTION_UP, KeyEvent.KEYCODE_BACK,
                    0, 0, -1, 0, 0, InputDevice.SOURCE_KEYBOARD), target);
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

        private static void disconnect(UiAutomation automation) {
            try { UiAutomation.class.getMethod("disconnect").invoke(automation); } catch (Exception ignored) { }
        }

        private void closeFrames() {
            synchronized (frameLock) {
                closed = true;
                reader.setOnImageAvailableListener(null, null);
                if (latest != null) latest.close();
                reader.close();
            }
            captureThread.quitSafely();
        }

        @Override
        public void close() {
            if (automation != null) disconnect(automation);
            automationThread.quitSafely();
            if (wake.isHeld()) wake.release();
            display.release();
            closeFrames();
        }
    }
}
