package dev.abolt.bridge;

import android.accessibilityservice.AccessibilityServiceInfo;
import android.app.ActivityManager;
import android.app.KeyguardManager;
import android.app.UiAutomation;
import android.content.ComponentName;
import android.content.Context;
import android.content.Intent;
import android.content.pm.PackageManager;
import android.content.pm.ResolveInfo;
import android.hardware.display.DisplayManager;
import android.net.LocalServerSocket;
import android.net.LocalSocket;
import android.net.LocalSocketAddress;
import android.os.Build;
import android.os.HandlerThread;
import android.os.Looper;
import android.os.PowerManager;
import android.os.SystemClock;
import android.os.UserManager;
import android.system.Os;
import android.system.OsConstants;
import android.system.StructPollfd;
import android.view.Display;

import org.json.JSONArray;
import org.json.JSONObject;

import java.io.ByteArrayOutputStream;
import java.io.BufferedInputStream;
import java.io.BufferedOutputStream;
import java.io.DataInputStream;
import java.io.DataOutputStream;
import java.io.File;
import java.io.IOException;
import java.io.InputStream;
import java.lang.reflect.Method;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.security.MessageDigest;
import java.util.Comparator;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.concurrent.TimeUnit;

public final class Main {
    private static final String SOCKET = "abolt.bridge";
    private static final String VIDEO_SOCKET = "abolt.video";
    private static final String INPUT_SOCKET = "abolt.input";
    private static final int AGENT_UID = 9999;
    private static final String DEFAULT_WORKSPACE = "human";
    private static final String[] WORKSPACE_IDS = { "human", "ai" };
    private static final int MAX_RESPONSE = 10 * 1024 * 1024;
    private static final String COMPONENT = "[A-Za-z][A-Za-z0-9_]*(\\.[A-Za-z0-9_]+)+/[A-Za-z_.$][A-Za-z0-9_.$]*";

    public static void main(String[] args) {
        try {
            if (Os.getuid() != 0) {
                throw new SecurityException("abolt bridge requires local root");
            }
            boolean startupBlack = args.length == 4 && "--black-screen".equals(args[2]);
            if ((args.length == 1 || args.length == 2 || startupBlack) && "serve".equals(args[0])) {
                if (Build.VERSION.SDK_INT != 36) {
                    throw new IllegalStateException("Only Android SDK 36 is supported by this prototype");
                }
                // Bind before creating virtual displays to prevent duplicate bridge instances.
                byte[] capability = args.length >= 2 ? Files.readAllBytes(Path.of(args[1])) : new byte[0];
                if (args.length >= 2 && capability.length != 64) throw new IOException("Invalid agent capability");
                try (LocalServerSocket server = new LocalServerSocket(SOCKET);
                     LocalServerSocket video = new LocalServerSocket(VIDEO_SOCKET)) {
                    if (Looper.getMainLooper() == null) Looper.prepareMainLooper();
                    Class<?> activityThread = Class.forName("android.app.ActivityThread");
                    Object thread = activityThread.getMethod("systemMain").invoke(null);
                    Context context = (Context) activityThread.getMethod("getSystemContext").invoke(thread);
                    try (Bridge bridge = new Bridge(context)) {
                        Runtime.getRuntime().addShutdownHook(new Thread(bridge::close, "abolt-shutdown"));
                        Thread rpc = new Thread(() -> {
                            try {
                                serve(server, bridge, capability);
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
                        System.err.printf("abolt bridge ready, human=%d ai=%d%n",
                                bridge.workspace("human").displayId(), bridge.workspace("ai").displayId());
                        rpc.start();
                        Thread stream = new Thread(() -> serveVideo(video, bridge, capability), "abolt-video-rpc");
                        stream.setDaemon(true);
                        stream.start();
                        Thread input = new Thread(() -> serveInput(bridge, capability), "abolt-input-rpc");
                        input.setDaemon(true);
                        input.start();
                        if (startupBlack) bridge.startupPanel.arm(args[3]);
                        Looper.loop();
                    }
                }
                return;
            }
            if (args.length == 0) {
                throw new IllegalArgumentException("Missing command");
            }
            client(args);
        } catch (RemoteException e) {
            System.err.println(e.getMessage());
            System.exit(1);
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
            if (!success) throw new RemoteException(new String(data, StandardCharsets.UTF_8));
            System.out.write(data);
            System.out.flush();
            if (System.out.checkError()) throw new IOException("Could not write response");
        }
    }

    private static void serve(LocalServerSocket server, Bridge bridge, byte[] capability) throws IOException {
        while (true) {
            LocalSocket accepted = server.accept();
            try (LocalSocket socket = accepted) {
                socket.setSoTimeout(2000);
                DataInputStream input = new DataInputStream(socket.getInputStream());
                DataOutputStream output = new DataOutputStream(socket.getOutputStream());
                boolean agent = authenticate(socket, input, capability);
                byte[] response;
                boolean success;
                try {
                    int count = input.readInt();
                    if (count < 1 || count > 5) throw new IOException("Invalid argument count");
                    String[] args = new String[count];
                    for (int i = 0; i < count; i++) args[i] = input.readUTF();
                    if (agent && !List.of("status", "apps", "launch-app", "gesture", "pointer",
                            "scroll", "key", "text", "insert", "orient", "video-sync", "video-bitrate",
                            "ai-observe", "ai-action", "ai-launch", "ai-preview", "ai-reset").contains(args[0])) {
                        throw new SecurityException("Command unavailable");
                    }
                    response = bridge.dispatch(args, socket);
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

    // Only one outstanding request per socket. EOF or a second request before
    // the reply means the current action must not start.
    static void requireConnected(LocalSocket socket) throws Exception {
        StructPollfd poll = new StructPollfd();
        poll.fd = socket.getFileDescriptor();
        poll.events = (short) OsConstants.POLLIN;
        if (Os.poll(new StructPollfd[]{poll}, 0) != 0) throw new IOException("Request cancelled");
    }

    private static boolean authenticate(LocalSocket socket, DataInputStream input, byte[] capability) throws IOException {
        int uid = socket.getPeerCredentials().getUid();
        if (uid == 0) return false;
        if (uid != AGENT_UID || capability.length != 64) throw new SecurityException("Peer is not authorized");
        byte[] presented = new byte[capability.length];
        input.readFully(presented);
        if (!MessageDigest.isEqual(presented, capability)) throw new SecurityException("Peer is not authorized");
        return true;
    }

    // One ordered input connection for the single live video. Bind workspace
    // and geometry once. No command on this socket can change either field.
    private static void serveInput(Bridge bridge, byte[] capability) {
        try (LocalServerSocket server = new LocalServerSocket(INPUT_SOCKET)) {
            while (true) {
                try (LocalSocket socket = server.accept()) {
                    socket.setSoTimeout(2000);
                    DataInputStream in = new DataInputStream(new BufferedInputStream(socket.getInputStream()));
                    DataOutputStream out = new DataOutputStream(new BufferedOutputStream(socket.getOutputStream()));
                    if (!authenticate(socket, in, capability)) continue;
                    String id = in.readUTF(), geometry = in.readUTF();
                    try {
                        bridge.requireUnlockedOwner();
                        bridge.workspace(id).requireLive(geometry);
                    } catch (Exception e) {
                        writeReply(out, false, message(e).getBytes(StandardCharsets.UTF_8));
                        continue;
                    }
                    writeReply(out, true, new byte[0]);
                    socket.setSoTimeout(0);
                    while (true) {
                        int op = in.readUnsignedByte();
                        String[] args = switch (op) {
                            case 1 -> new String[]{"pointer", id, geometry, in.readUTF(), in.readUTF()};
                            case 2 -> new String[]{"scroll", id, geometry, in.readUTF()};
                            case 3 -> new String[]{"key", id, in.readUTF(), in.readUTF(), geometry};
                            case 4 -> new String[]{"insert", id, in.readUTF(), geometry};
                            default -> throw new IOException("Unknown input");
                        };
                        byte[] data;
                        try {
                            data = bridge.dispatchInput(op, args, socket);
                        } catch (Exception e) {
                            writeReply(out, false, message(e).getBytes(StandardCharsets.UTF_8));
                            continue;
                        }
                        writeReply(out, true, data);
                    }
                } catch (IOException | SecurityException ignored) {
                    // Stream closure cancels input. LiveVideo.close also cancels held touches.
                }
            }
        } catch (IOException e) {
            System.err.println("abolt persistent input unavailable, using control RPC");
        }
    }

    private static void serveVideo(LocalServerSocket server, Bridge bridge, byte[] capability) {
        // Dedicated channel keeps blocking frame writes away from the serialized control RPC.
        while (true) {
            try (LocalSocket socket = server.accept()) {
                socket.setSoTimeout(2000);
                DataInputStream input = new DataInputStream(socket.getInputStream());
                if (!authenticate(socket, input, capability)) throw new SecurityException("Agent required");
                DataOutputStream output = new DataOutputStream(new BufferedOutputStream(socket.getOutputStream()));
                Workspace.LiveVideo video;
                try {
                    // A bare workspace id is the original 720p30 request.
                    String id = input.readUTF();
                    VideoPipeline.Settings settings = VideoPipeline.Settings.DEFAULT;
                    if ("video/2".equals(id)) {
                        id = input.readUTF();
                        settings = new VideoPipeline.Settings(input.readInt(), input.readInt(), input.readInt());
                    }
                    bridge.requireUnlockedOwner();
                    requireConnected(socket);
                    video = bridge.workspace(id).openLiveVideo(settings);
                } catch (Workspace.VideoConfigurationException e) {
                    System.err.println("abolt video configuration failed: " + message(e.getCause()));
                    writeReply(output, false, "video_config_failed".getBytes(StandardCharsets.UTF_8));
                    continue;
                } catch (Exception e) {
                    writeReply(output, false, message(e).getBytes(StandardCharsets.UTF_8));
                    continue;
                }
                try (video) {
                    bridge.requireUnlockedOwner();
                    writeReply(output, true, json(new JSONObject().put("geometry_id", video.geometryId)
                            .put("width", video.size.width()).put("height", video.size.height())
                            .put("rotation", video.size.rotation())));
                    while (true) {
                        VideoPipeline.AccessUnit unit = video.next();
                        bridge.requireUnlockedOwner();
                        if (unit == null) {
                            output.writeInt(0); // heartbeat also detects closed clients on static pages
                        } else {
                            if (unit.data().length > MAX_RESPONSE) throw new IOException("Video unit too large");
                            output.writeInt(unit.data().length);
                            output.writeLong(unit.timeUs());
                            output.write(unit.data());
                        }
                        output.flush();
                    }
                }
            } catch (Exception ignored) {
                // Closing the stream switches the virtual display back to PNG capture.
            }
        }
    }

    private static void writeReply(DataOutputStream output, boolean ok, byte[] data) throws IOException {
        output.writeBoolean(ok);
        output.writeInt(data.length);
        output.write(data);
        output.flush();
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

    static int taskDisplay(Object task) throws Exception {
        return task.getClass().getField("displayId").getInt(task);
    }

    private static boolean hasPackage(Object task, String name) {
        ActivityManager.RunningTaskInfo info = (ActivityManager.RunningTaskInfo) task;
        return (info.topActivity != null && name.equals(info.topActivity.getPackageName()))
                || (info.baseActivity != null && name.equals(info.baseActivity.getPackageName()));
    }

    private static final class RemoteException extends Exception {
        RemoteException(String message) {
            super(message);
        }
    }

    private static final class Bridge implements AutoCloseable {
        private final DisplayManager displays;
        private final PackageManager packages;
        private final KeyguardManager keyguard;
        private volatile boolean allowSwipe = readSwipePolicy();
        private final UserManager users;
        private final PowerManager power;
        private final PowerManager.WakeLock wake;
        private final Method currentUser;
        private final Object tasks;
        private final Method getTasks;
        private final Method canLaunch;
        private final HandlerThread automationThread;
        private final TouchGuard touchGuard;
        private final EmergencyKeyWatcher emergencyKeys;
        private final StartupPanel startupPanel;
        private final Map<String, Workspace> workspaces = new LinkedHashMap<>();
        private final Object closeLock = new Object();
        private boolean closed;
        private UiAutomation automation;

        Bridge(Context context) throws Exception {
            this.displays = context.getSystemService(DisplayManager.class);
            this.packages = context.getPackageManager();
            this.keyguard = context.getSystemService(KeyguardManager.class);
            this.users = context.getSystemService(UserManager.class);
            this.power = context.getSystemService(PowerManager.class);
            // A short screen wake lease keeps system policy awake while the primary panel is off.
            this.wake = power.newWakeLock(PowerManager.SCREEN_BRIGHT_WAKE_LOCK, "abolt:p0b");
            this.wake.setReferenceCounted(false);
            this.currentUser = ActivityManager.class.getMethod("getCurrentUser");
            this.tasks = Class.forName("android.app.ActivityTaskManager").getMethod("getService").invoke(null);
            Class<?> taskManager = Class.forName("android.app.IActivityTaskManager");
            this.getTasks = taskManager.getMethod("getTasks", int.class, boolean.class, boolean.class, int.class);
            this.canLaunch = taskManager.getMethod("isActivityStartAllowedOnDisplay",
                    int.class, Intent.class, String.class, int.class);

            this.automationThread = new HandlerThread("abolt-automation");
            this.automationThread.start();
            this.touchGuard = new TouchGuard(context);
            // Always clean up any physical touchscreen disabled by a previously killed bridge.
            this.touchGuard.restoreAllPhysicalTouchscreens();
            this.emergencyKeys = new EmergencyKeyWatcher(this::emergencyRestore);
            this.startupPanel = new StartupPanel(() -> power.isInteractive() && isUnlockedOwner()
                    && !keyguard.isKeyguardLocked(), wake, touchGuard, emergencyKeys);

            try {
                for (String id : WORKSPACE_IDS) {
                    workspaces.put(id, new Workspace(id, displays));
                }
                emergencyKeys.start();
            } catch (Exception e) {
                close();
                throw e;
            }
        }

        Workspace workspace(String id) {
            Workspace ws = workspaces.get(id);
            if (ws == null) throw new IllegalArgumentException("Unknown workspace: " + id + " (use human or ai)");
            return ws;
        }

        private boolean isWorkspaceName(String arg) {
            return workspaces.containsKey(arg);
        }

        private int user() throws Exception {
            return (int) currentUser.invoke(null);
        }

        private static boolean readSwipePolicy() {
            Path path = Path.of("/data/adb/abolt/lock-policy");
            try {
                return !Files.isSymbolicLink(path) && Files.isRegularFile(path) && Files.size(path) <= 16
                        && "swipe".equals(Files.readString(path).trim());
            } catch (IOException | SecurityException e) {
                return false;
            }
        }

        // A swipe-only keyguard can be showing without a device lock. Never
        // dismiss it, change Android policy, or allow a credential/SIM lock.
        private boolean isUnlockedOwner() throws Exception {
            if (user() != 0 || !users.isUserUnlocked() || keyguard.isDeviceLocked()) return false;
            return !keyguard.isKeyguardLocked() || (allowSwipe && !keyguard.isKeyguardSecure());
        }

        private void requireLocalSession() throws Exception {
            if (!isUnlockedOwner() || keyguard.isKeyguardLocked()) {
                throw new IllegalStateException("Physical panel changes require a locally unlocked phone");
            }
        }

        private void requireUnlockedOwner() throws Exception {
            if (!isUnlockedOwner()) {
                throw new IllegalStateException("The primary user must be active and locally unlocked");
            }
        }

        private List<?> runningTasks() throws Exception {
            return (List<?>) getTasks.invoke(tasks, 128, false, false, Display.INVALID_DISPLAY);
        }

        private String describeDisplay(int displayId) {
            if (displayId == Display.DEFAULT_DISPLAY) return "primary";
            for (Workspace ws : workspaces.values()) {
                if (ws.displayId() == displayId) return "workspace " + ws.id();
            }
            return "display " + displayId;
        }

        private void emergencyRestore() {
            startupPanel.cancel();
            touchGuard.disableGuard();
            if (wake.isHeld()) {
                try { wake.release(); } catch (Exception ignored) { }
            }
            if (!StartupPanel.power("power-reset")) System.err.println("abolt emergency panel power-reset failed");
        }

        // Fast path for the persistent input socket: pointer/scroll/key only use the
        // target workspace's inputLock and do not wait on global RPCs (status, apps,
        // video-bitrate, or MCP operations on the other workspace). Only insert shares
        // the single UiAutomation instance and therefore synchronizes on Bridge.
        private byte[] dispatchInput(int op, String[] args, LocalSocket socket) throws Exception {
            if (op == 4) {
                synchronized (this) {
                    requireConnected(socket);
                    return dispatch(args, socket);
                }
            }
            requireConnected(socket);
            requireUnlockedOwner();
            switch (op) {
                case 1 -> {
                    String[] p = args[4].split(",", -1);
                    if (p.length != 2) throw new IllegalArgumentException("Invalid pointer coordinates");
                    workspace(args[1]).pointer(args[2], args[3], Integer.parseInt(p[0]), Integer.parseInt(p[1]));
                }
                case 2 -> {
                    String[] p = args[3].split(",", -1);
                    if (p.length != 4) throw new IllegalArgumentException("Invalid scroll coordinates");
                    workspace(args[1]).scroll(args[2], Integer.parseInt(p[0]), Integer.parseInt(p[1]),
                            Integer.parseInt(p[2]), Integer.parseInt(p[3]));
                }
                case 3 -> workspace(args[1]).key(args[2], Integer.parseInt(args[3]), args[4]);
                default -> throw new IllegalArgumentException("Unknown input");
            }
            return json(new JSONObject().put("injected", true));
        }

        private synchronized byte[] dispatch(String[] args, LocalSocket socket) throws Exception {
            switch (args[0]) {
                case "lock-policy":
                    // Root CLI only. Deliberately excluded from the agent command list.
                    if (args.length != 1) throw new IllegalArgumentException("Invalid policy request");
                    allowSwipe = readSwipePolicy();
                    return json(new JSONObject().put("lock_policy", allowSwipe ? "swipe" : "strict")
                            .put("keyguard_locked", keyguard.isKeyguardLocked())
                            .put("device_locked", keyguard.isDeviceLocked())
                            .put("keyguard_secure", keyguard.isKeyguardSecure())
                            .put("workspace_access", isUnlockedOwner()));
                case "ai-reset": {
                    if (args.length != 1) throw new IllegalArgumentException("Invalid reset");
                    workspace("ai").resetAI();
                    return json(new JSONObject().put("capture_mode", "still"));
                }
                case "ai-preview": {
                    if (args.length != 1) throw new IllegalArgumentException("Invalid preview");
                    requireUnlockedOwner();
                    byte[] png = workspace("ai").frame();
                    requireUnlockedOwner();
                    return png;
                }
                case "ai-observe": {
                    if (args.length != 2 || !List.of("controls", "image", "both").contains(args[1])) {
                        throw new IllegalArgumentException("Invalid observation");
                    }
                    requireConnected(socket);
                    requireUnlockedOwner();
                    Workspace ws = workspace("ai");
                    UiAutomation ui = "image".equals(args[1]) ? null : automation();
                    String top = ws.topActivity(runningTasks());
                    byte[] result = ws.observe(ui, args[1], top);
                    requireUnlockedOwner();
                    if (!java.util.Objects.equals(top, ws.topActivity(runningTasks()))) {
                        throw new IllegalStateException("stale_snapshot");
                    }
                    return result;
                }
                case "ai-action": {
                    if (args.length != 5) throw new IllegalArgumentException("Invalid action");
                    requireUnlockedOwner();
                    requireConnected(socket);
                    Workspace ws = workspace("ai");
                    boolean gesture = List.of("tap", "swipe", "key").contains(args[2]);
                    UiAutomation ui = gesture ? null : automation();
                    ws.act(ui, args[1], args[2], args[3], args[4], socket, () -> {
                        requireUnlockedOwner();
                        return ws.topActivity(runningTasks());
                    });
                    return json(new JSONObject().put("applied", true));
                }
                case "ai-launch": {
                    requireUnlockedOwner();
                    if (args.length != 2 || !launcherComponents().containsKey(args[1])) {
                        throw new SecurityException("Component is not an exported launcher activity");
                    }
                    Workspace ws = workspace("ai");
                    ws.prepareLaunch();
                    return json(launch(ws, args[1], socket));
                }
                case "status":
                    if (args.length == 1) return json(statusAll());
                    if (args.length == 2) return json(statusOne(workspace(args[1])));
                    throw new IllegalArgumentException("Usage: status [human|ai]");
                case "apps":
                    requireUnlockedOwner();
                    if (args.length != 1) throw new IllegalArgumentException("Usage: apps");
                    return json(new JSONObject().put("apps", apps()));
                case "launch-app":
                    requireUnlockedOwner();
                    if (args.length != 3) throw new IllegalArgumentException("Usage: launch-app WS COMPONENT");
                    if (!launcherComponents().containsKey(args[2])) {
                        throw new SecurityException("Component is not an exported launcher activity");
                    }
                    return json(launch(workspace(args[1]), args[2]));
                case "gesture": {
                    requireUnlockedOwner();
                    if (args.length != 4) throw new IllegalArgumentException("Usage: gesture WS GEOMETRY X,Y,X,Y,MS");
                    String[] p = args[3].split(",", -1);
                    if (p.length != 5) throw new IllegalArgumentException("Invalid gesture");
                    workspace(args[1]).gesture(args[2], Integer.parseInt(p[0]), Integer.parseInt(p[1]),
                            Integer.parseInt(p[2]), Integer.parseInt(p[3]), Integer.parseInt(p[4]));
                    return json(new JSONObject().put("injected", true));
                }
                case "pointer": {
                    requireUnlockedOwner();
                    if (args.length != 5) throw new IllegalArgumentException("Invalid pointer");
                    String[] p = args[4].split(",", -1);
                    if (p.length != 2) throw new IllegalArgumentException("Invalid pointer coordinates");
                    workspace(args[1]).pointer(args[2], args[3], Integer.parseInt(p[0]), Integer.parseInt(p[1]));
                    return json(new JSONObject().put("injected", true));
                }
                case "scroll": {
                    requireUnlockedOwner();
                    if (args.length != 4) throw new IllegalArgumentException("Invalid scroll");
                    String[] p = args[3].split(",", -1);
                    if (p.length != 4) throw new IllegalArgumentException("Invalid scroll coordinates");
                    workspace(args[1]).scroll(args[2], Integer.parseInt(p[0]), Integer.parseInt(p[1]),
                            Integer.parseInt(p[2]), Integer.parseInt(p[3]));
                    return json(new JSONObject().put("injected", true));
                }
                case "key":
                    requireUnlockedOwner();
                    if (args.length != 3 && args.length != 5) throw new IllegalArgumentException("Invalid key");
                    workspace(args[1]).key(args[2], args.length == 5 ? Integer.parseInt(args[3]) : 0,
                            args.length == 5 ? args[4] : null);
                    return json(new JSONObject().put("injected", true));
                case "text":
                case "insert": {
                    requireUnlockedOwner();
                    boolean insert = "insert".equals(args[0]);
                    if (args.length != (insert ? 4 : 3) || args[2].length() > 1000) {
                        throw new IllegalArgumentException("Invalid text");
                    }
                    workspace(args[1]).setFocusedText(automation(), args[2], insert ? args[3] : null);
                    return json(new JSONObject().put("injected", true));
                }
                case "orient":
                    requireUnlockedOwner();
                    if (args.length != 3) throw new IllegalArgumentException("Usage: orient WS portrait|landscape");
                    workspace(args[1]).resize(args[2]);
                    return json(statusOne(workspace(args[1])));
                case "video-bitrate":
                    if (args.length != 4) throw new IllegalArgumentException("Invalid rate request");
                    requireUnlockedOwner();
                    requireConnected(socket);
                    boolean applied = workspace(args[1]).setVideoBitrate(args[2], Integer.parseInt(args[3]));
                    return json(new JSONObject().put("applied", applied));
                case "video-sync":
                    requireUnlockedOwner();
                    if (args.length != 2) throw new IllegalArgumentException("Usage: video-sync WS");
                    workspace(args[1]).requestVideoSync();
                    return json(new JSONObject().put("requested", true));
                case "launch": {
                    requireUnlockedOwner();
                    Workspace ws;
                    String component;
                    if (args.length == 2) {
                        ws = workspace(DEFAULT_WORKSPACE);
                        component = args[1];
                    } else if (args.length == 3) {
                        ws = workspace(args[1]);
                        component = args[2];
                    } else {
                        throw new IllegalArgumentException("Usage: launch [human|ai] PACKAGE/ACTIVITY");
                    }
                    return json(launch(ws, component));
                }
                case "frame": {
                    requireUnlockedOwner();
                    Workspace ws = resolveOptionalWorkspace(args, 1, "Usage: frame [human|ai]");
                    byte[] png = ws.frame();
                    requireUnlockedOwner();
                    return png;
                }
                case "controls": {
                    requireUnlockedOwner();
                    Workspace ws = resolveOptionalWorkspace(args, 1, "Usage: controls [human|ai]");
                    JSONObject controls = ws.controls(automation());
                    requireUnlockedOwner();
                    return json(controls);
                }
                case "tap": {
                    requireUnlockedOwner();
                    Workspace ws;
                    int x, y;
                    if (args.length == 3) {
                        ws = workspace(DEFAULT_WORKSPACE);
                        x = Integer.parseInt(args[1]);
                        y = Integer.parseInt(args[2]);
                    } else if (args.length == 4) {
                        ws = workspace(args[1]);
                        x = Integer.parseInt(args[2]);
                        y = Integer.parseInt(args[3]);
                    } else {
                        throw new IllegalArgumentException("Usage: tap [human|ai] X Y");
                    }
                    ws.tap(x, y);
                    return json(new JSONObject()
                            .put("workspace_id", ws.id())
                            .put("display_id", ws.displayId())
                            .put("injected", true));
                }
                case "back": {
                    requireUnlockedOwner();
                    Workspace ws = resolveOptionalWorkspace(args, 1, "Usage: back [human|ai]");
                    ws.back();
                    return json(new JSONObject()
                            .put("workspace_id", ws.id())
                            .put("display_id", ws.displayId())
                            .put("injected", true));
                }
                case "mode": {
                    requireUnlockedOwner();
                    Workspace ws;
                    String targetMode;
                    if (args.length == 2) {
                        ws = workspace(DEFAULT_WORKSPACE);
                        targetMode = args[1];
                    } else if (args.length == 3) {
                        ws = workspace(args[1]);
                        targetMode = args[2];
                    } else {
                        throw new IllegalArgumentException("Usage: mode [human|ai] still|video");
                    }
                    return json(ws.setCaptureMode(targetMode));
                }
                case "video-sample": {
                    requireUnlockedOwner();
                    Workspace ws = workspace(DEFAULT_WORKSPACE);
                    int durationMs = 1500;
                    if (args.length == 2) {
                        if (isWorkspaceName(args[1])) {
                            ws = workspace(args[1]);
                        } else {
                            durationMs = Integer.parseInt(args[1]);
                        }
                    } else if (args.length == 3) {
                        ws = workspace(args[1]);
                        durationMs = Integer.parseInt(args[2]);
                    } else if (args.length != 1) {
                        throw new IllegalArgumentException("Usage: video-sample [human|ai] [MS]");
                    }
                    if (durationMs < 200 || durationMs > 5000) {
                        throw new IllegalArgumentException("Sample duration must be 200..5000 ms");
                    }
                    byte[] h264 = ws.videoSample(durationMs, MAX_RESPONSE - 64 * 1024);
                    requireUnlockedOwner();
                    return h264;
                }
                case "touch-guard": {
                    if (args.length != 2) throw new IllegalArgumentException("Usage: touch-guard on|off|status");
                    switch (args[1]) {
                        case "on":
                            requireLocalSession();
                            return json(touchGuard.enableGuard());
                        case "off":
                            // Always allow disabling touch-guard, even if locked or BFU, for safe recovery.
                            startupPanel.cancel();
                            return json(touchGuard.disableGuard());
                        case "status":
                            return json(touchGuard.status());
                        default:
                            throw new IllegalArgumentException("Usage: touch-guard on|off|status");
                    }
                }
                case "wake-for": {
                    if (args.length != 2) throw new IllegalArgumentException("Usage: wake-for SECONDS");
                    requireLocalSession();
                    int seconds = Integer.parseInt(args[1]);
                    if (seconds < 5 || seconds > 150) throw new IllegalArgumentException("Invalid wake lease");
                    if (!power.isInteractive()) throw new IllegalStateException("Device is not interactive");
                    wake.acquire(seconds * 1000L);
                    return json(new JSONObject().put("wake_lease_seconds", seconds));
                }
                case "wake-release": {
                    if (args.length != 1) throw new IllegalArgumentException("Usage: wake-release");
                    startupPanel.cancel();
                    if (wake.isHeld()) wake.release();
                    return json(new JSONObject().put("wake_lease_held", wake.isHeld()));
                }
                default:
                    throw new IllegalArgumentException("Unknown command: " + args[0]);
            }
        }

        private Map<String, ResolveInfo> launcherComponents() {
            Intent query = new Intent(Intent.ACTION_MAIN).addCategory(Intent.CATEGORY_LAUNCHER);
            Map<String, ResolveInfo> results = new LinkedHashMap<>();
            for (ResolveInfo info : packages.queryIntentActivities(query, PackageManager.ResolveInfoFlags.of(0))) {
                if (info.activityInfo == null || !info.activityInfo.exported || !info.activityInfo.enabled) continue;
                ComponentName component = new ComponentName(info.activityInfo.packageName, info.activityInfo.name);
                String name = component.flattenToShortString();
                if (name.matches(COMPONENT)) results.put(name, info);
            }
            return results;
        }

        private JSONArray apps() {
            record App(String component, String label) { }
            JSONArray result = new JSONArray();
            launcherComponents().entrySet().stream().map(entry -> {
                CharSequence value = entry.getValue().loadLabel(packages);
                String label = value == null ? entry.getKey() : value.toString();
                return new App(entry.getKey(), label.substring(0, Math.min(label.length(), 256)));
            }).sorted(Comparator.comparing(App::label, String.CASE_INSENSITIVE_ORDER).thenComparing(App::component))
                    .limit(1000).forEach(item -> {
                        try { result.put(new JSONObject().put("component", item.component()).put("label", item.label())); }
                        catch (org.json.JSONException e) { throw new IllegalStateException(e); }
                    });
            return result;
        }

        private Workspace resolveOptionalWorkspace(String[] args, int baseArity, String usage) {
            if (args.length == baseArity) return workspace(DEFAULT_WORKSPACE);
            if (args.length == baseArity + 1) return workspace(args[baseArity]);
            throw new IllegalArgumentException(usage);
        }

        private JSONObject baseSystemStatus() throws Exception {
            Display primary = displays.getDisplay(Display.DEFAULT_DISPLAY);
            return new JSONObject()
                    .put("bridge_version", "p2.2")
                    .put("startup_black", startupPanel.state())
                    .put("lock_policy", allowSwipe ? "swipe" : "strict")
                    .put("workspace_access", isUnlockedOwner())
                    .put("primary_logical_display_state", primary == null ? JSONObject.NULL : primary.getState())
                    .put("interactive", power.isInteractive())
                    .put("user_id", user())
                    .put("credential_storage_unlocked", users.isUserUnlocked())
                    .put("keyguard_locked", keyguard.isKeyguardLocked())
                    .put("device_locked", keyguard.isDeviceLocked())
                    .put("wake_lease_held", wake.isHeld())
                    .put("touch_guard", touchGuard.status())
                    .put("emergency_keys", emergencyKeys.status());
        }

        private JSONObject statusAll() throws Exception {
            boolean unlocked = isUnlockedOwner();
            List<?> running = unlocked ? runningTasks() : null;
            JSONObject result = baseSystemStatus();
            JSONObject map = new JSONObject();
            for (Workspace ws : workspaces.values()) {
                map.put(ws.id(), ws.status(running, unlocked));
            }
            result.put("workspaces", map);
            return result;
        }

        private JSONObject statusOne(Workspace ws) throws Exception {
            boolean unlocked = isUnlockedOwner();
            List<?> running = unlocked ? runningTasks() : null;
            JSONObject result = baseSystemStatus();
            JSONObject wsStatus = ws.status(running, unlocked);
            for (java.util.Iterator<String> it = wsStatus.keys(); it.hasNext(); ) {
                String k = it.next();
                result.put(k, wsStatus.get(k));
            }
            return result;
        }

        private JSONObject launch(Workspace ws, String name) throws Exception {
            return launch(ws, name, null);
        }

        private JSONObject launch(Workspace ws, String name, LocalSocket request) throws Exception {
            if (!name.matches(COMPONENT)) throw new IllegalArgumentException("Use an explicit package/activity");
            int target = ws.liveDisplay();
            ComponentName component = ComponentName.unflattenFromString(name);
            Intent intent = new Intent(Intent.ACTION_MAIN).setComponent(component);
            if (!(boolean) canLaunch.invoke(tasks, target, intent, null, 0)) {
                throw new IllegalStateException("Activity is not allowed on virtual display " + ws.id());
            }
            List<?> running = runningTasks();
            for (Object task : running) {
                int taskDisplay = taskDisplay(task);
                if (taskDisplay != target && hasPackage(task, component.getPackageName())) {
                    throw new IllegalStateException("Package already has a running task on display "
                            + taskDisplay + " (" + describeDisplay(taskDisplay) + ")");
                }
            }
            if (request != null) {
                requireUnlockedOwner();
                requireConnected(request);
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
                long until = SystemClock.elapsedRealtime() + 8000;
                while (!child.waitFor(100, TimeUnit.MILLISECONDS)) {
                    if (request != null) requireConnected(request);
                    if (SystemClock.elapsedRealtime() >= until) throw new IOException("Activity launch timed out");
                }
                try {
                    drain.join(500);
                } catch (InterruptedException e) {
                    Thread.currentThread().interrupt();
                }
                String stderr;
                synchronized (errBuf) {
                    stderr = new String(errBuf.toByteArray(), StandardCharsets.UTF_8).trim();
                }
                if (request == null && !stderr.isEmpty()) System.err.println(stderr);
                if (child.exitValue() != 0) {
                    throw new IOException("Activity manager returned " + child.exitValue()
                            + (stderr.isEmpty() ? "" : ": " + stderr));
                }
            } finally {
                if (child.isAlive()) child.destroyForcibly();
            }
            long deadline = SystemClock.elapsedRealtime() + 3000;
            do {
                if (request != null) requireConnected(request);
                requireUnlockedOwner();
                List<?> after = runningTasks();
                boolean foundOnTarget = false;
                ComponentName observedTop = null;
                for (Object task : after) {
                    if (!hasPackage(task, component.getPackageName())) continue;
                    int taskDisplay = taskDisplay(task);
                    if (taskDisplay != target) {
                        throw new IllegalStateException("Package observed on wrong display " + taskDisplay
                                + " (" + describeDisplay(taskDisplay) + "). No fallback attempted");
                    }
                    ActivityManager.RunningTaskInfo info = (ActivityManager.RunningTaskInfo) task;
                    if ((boolean) task.getClass().getField("isVisible").get(task)) {
                        foundOnTarget = true;
                        // Accept cross-package top activities (e.g. runtime permission prompts) stacked on
                        // the launched package's visible task on the target display.
                        if (observedTop == null || (info.topActivity != null
                                && info.topActivity.getPackageName().equals(component.getPackageName()))) {
                            observedTop = info.topActivity;
                        }
                    }
                }
                if (foundOnTarget) {
                    return new JSONObject()
                            .put("workspace_id", ws.id())
                            .put("display_id", target)
                            .put("component", name)
                            .put("top_activity", observedTop == null ? JSONObject.NULL : observedTop.flattenToShortString());
                }
                SystemClock.sleep(100);
            } while (SystemClock.elapsedRealtime() < deadline);
            throw new IllegalStateException("Package was not observed in a visible task on " + ws.id());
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
                AccessibilityServiceInfo serviceInfo = next.getServiceInfo();
                serviceInfo.flags |= AccessibilityServiceInfo.FLAG_RETRIEVE_INTERACTIVE_WINDOWS
                        | AccessibilityServiceInfo.FLAG_REPORT_VIEW_IDS;
                next.setServiceInfo(serviceInfo);
                automation = next;
                return next;
            } catch (Exception e) {
                disconnect(next);
                throw e;
            }
        }

        private static void disconnect(UiAutomation automation) {
            try { UiAutomation.class.getMethod("disconnect").invoke(automation); } catch (Exception ignored) { }
        }

        @Override
        public void close() {
            synchronized (closeLock) {
                if (closed) return;
                closed = true;
            }
            boolean hadStartupPanel = startupPanel.cancel();
            if (hadStartupPanel) StartupPanel.power("power-reset");
            emergencyKeys.close();
            touchGuard.disableGuard();
            if (automation != null) disconnect(automation);
            automationThread.quitSafely();
            if (wake.isHeld()) {
                try { wake.release(); } catch (Exception ignored) { }
            }
            for (Workspace ws : workspaces.values()) {
                ws.close();
            }
        }
    }
}
