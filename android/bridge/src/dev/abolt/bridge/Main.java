package dev.abolt.bridge;

import android.accessibilityservice.AccessibilityServiceInfo;
import android.app.ActivityManager;
import android.app.KeyguardManager;
import android.app.UiAutomation;
import android.content.ClipData;
import android.content.ComponentName;
import android.content.Context;
import android.content.Intent;
import android.content.IntentFilter;
import android.content.pm.ApplicationInfo;
import android.content.pm.PackageInfo;
import android.content.pm.PackageManager;
import android.content.pm.ResolveInfo;
import android.hardware.display.DisplayManager;
import android.net.LocalServerSocket;
import android.net.LocalSocket;
import android.net.LocalSocketAddress;
import android.os.BatteryManager;
import android.os.Build;
import android.os.HandlerThread;
import android.os.IBinder;
import android.os.Looper;
import android.os.ParcelFileDescriptor;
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
import java.io.BufferedReader;
import java.io.DataInputStream;
import java.io.DataOutputStream;
import java.io.File;
import java.io.FileDescriptor;
import java.io.IOException;
import java.io.InputStream;
import java.io.StringReader;
import java.lang.reflect.Method;
import java.net.URI;
import java.net.URISyntaxException;
import java.nio.ByteBuffer;
import java.nio.charset.CodingErrorAction;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.LinkOption;
import java.nio.file.NoSuchFileException;
import java.nio.file.Path;
import java.nio.file.StandardCopyOption;
import java.nio.file.StandardOpenOption;
import java.nio.file.attribute.BasicFileAttributes;
import java.nio.file.attribute.PosixFilePermissions;
import java.security.MessageDigest;
import java.util.ArrayList;
import java.util.Comparator;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.PriorityQueue;
import java.util.UUID;
import java.util.concurrent.ArrayBlockingQueue;
import java.util.concurrent.Executors;
import java.util.concurrent.FutureTask;
import java.util.concurrent.RejectedExecutionException;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.ThreadPoolExecutor;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

public final class Main {
    private static final String SOCKET = "abolt.bridge";
    private static final String VIDEO_SOCKET = "abolt.video";
    private static final String AUDIO_SOCKET = "abolt.audio";
    private static final String FILE_SOCKET = "abolt.file";
    private static final String INPUT_SOCKET = "abolt.input";
    private static final int AGENT_UID = 9999;
    private static final String DEFAULT_WORKSPACE = "human";
    private static final String[] WORKSPACE_IDS = { "human", "ai" };
    private static final byte[] INJECTED = "{\"injected\":true}".getBytes(StandardCharsets.UTF_8);
    private static final int MAX_RESPONSE = 10 * 1024 * 1024;
    private static final String COMPONENT = "[A-Za-z][A-Za-z0-9_]*(\\.[A-Za-z0-9_]+)+/[A-Za-z_.$][A-Za-z0-9_.$]*";

    // app_process has no Application bootstrap. Looper.prepare() alone does
    // not register the main looper needed by ActivityThread and system services.
    @SuppressWarnings("deprecation")
    private static void prepareBridgeLooper() {
        if (Looper.getMainLooper() == null) Looper.prepareMainLooper();
    }

    // This SDK 36 bridge owns no Activity window for FLAG_KEEP_SCREEN_ON.
    // A partial wake lock would let the system go to sleep during a panel lease.
    @SuppressWarnings("deprecation")
    private static PowerManager.WakeLock newPanelWakeLock(PowerManager power) {
        return power.newWakeLock(PowerManager.SCREEN_BRIGHT_WAKE_LOCK, "abolt:p0b");
    }

    public static void main(String[] args) {
        try {
            if (Os.getuid() != 0) {
                throw new SecurityException("abolt bridge requires local root");
            }
            boolean configuredBlack = args.length == 4 && "--configured-black-screen".equals(args[2]);
            boolean startupBlack = configuredBlack || (args.length == 4 && "--black-screen".equals(args[2]));
            if ((args.length == 1 || args.length == 2 || startupBlack) && "serve".equals(args[0])) {
                if (Build.VERSION.SDK_INT != 36) {
                    throw new IllegalStateException("Only Android SDK 36 is supported by this prototype");
                }
                // Bind before creating virtual displays to prevent duplicate bridge instances.
                byte[] capability = args.length >= 2 ? Files.readAllBytes(Path.of(args[1])) : new byte[0];
                if (args.length >= 2 && capability.length != 64) throw new IOException("Invalid agent capability");
                try (LocalServerSocket server = new LocalServerSocket(SOCKET);
                     LocalServerSocket video = new LocalServerSocket(VIDEO_SOCKET);
                     LocalServerSocket audio = new LocalServerSocket(AUDIO_SOCKET);
                     LocalServerSocket files = new LocalServerSocket(FILE_SOCKET)) {
                    prepareBridgeLooper();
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
                        startDaemon("abolt-audio-rpc", () -> serveAudio(audio, capability));
                        startDaemon("abolt-file-rpc", () -> serveFiles(files, capability));
                        Thread input = new Thread(() -> serveInput(bridge, capability), "abolt-input-rpc");
                        input.setDaemon(true);
                        input.start();
                        if (startupBlack) bridge.startupPanel.arm(args[3], configuredBlack);
                        Looper.loop();
                    }
                }
                return;
            }
            if (args.length == 1 && "audio-helper".equals(args[0])) {
                Os.setgid(2000);
                Os.setuid(2000);
                if (Os.getuid() != 2000 || Os.geteuid() != 2000 || Os.getgid() != 2000 || Os.getegid() != 2000) {
                    throw new SecurityException("Could not drop audio helper to shell UID");
                }
                prepareBridgeLooper();
                AudioPipeline.run();
                return;
            }
            if (args.length == 2 && "clipboard-helper".equals(args[0])) {
                clipboardHelper(args[1]);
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

    // Android 16 ClipboardService allows background primary-clip reads for
    // shell (UID 2000 / com.android.shell) but denies UID 0 without a focused
    // window. Drop from root to UID 2000 inside this short-lived helper after
    // app_process has loaded core-bridge.jar from /data/adb.
    private static void clipboardHelper(String mode) throws Exception {
        if (!"get".equals(mode) && !"set".equals(mode)) {
            throw new IllegalArgumentException("Invalid clipboard helper mode");
        }
        Os.setgid(2000);
        Os.setuid(2000);
        if (Os.getuid() != 2000 || Os.geteuid() != 2000) {
            throw new SecurityException("Could not drop clipboard helper to shell UID");
        }
        Class<?> sm = Class.forName("android.os.ServiceManager");
        IBinder binder = (IBinder) sm.getMethod("getService", String.class).invoke(null, "clipboard");
        if (binder == null) throw new IllegalStateException("Clipboard service unavailable");
        Class<?> stub = Class.forName("android.content.IClipboard$Stub");
        Object ic = stub.getMethod("asInterface", IBinder.class).invoke(null, binder);
        Class<?> iface = ic.getClass().getInterfaces()[0];
        if ("set".equals(mode)) {
            byte[] raw = System.in.readNBytes(32768);
            String text = new String(raw, StandardCharsets.UTF_8);
            if (text.length() > 4000) throw new IllegalArgumentException("Clipboard text too long");
            Method set = iface.getMethod("setPrimaryClip",
                    ClipData.class, String.class, String.class, int.class, int.class);
            set.invoke(ic, ClipData.newPlainText("abolt", text), "com.android.shell", null, 0, 0);
            return;
        }
        Method get = iface.getMethod("getPrimaryClip", String.class, String.class, int.class, int.class);
        ClipData clip = (ClipData) get.invoke(ic, "com.android.shell", null, 0, 0);
        String text = "";
        for (int i = 0; clip != null && i < clip.getItemCount(); i++) {
            ClipData.Item item = clip.getItemAt(i);
            CharSequence value = item.getText();
            if (value == null || value.length() == 0) value = item.getHtmlText();
            if ((value == null || value.length() == 0) && item.getUri() != null) {
                value = item.getUri().toString();
            }
            if (value != null && value.length() > 0) {
                text = value.toString();
                break;
            }
        }
        System.out.write(text.getBytes(StandardCharsets.UTF_8));
        System.out.flush();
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
        // Do not put a screenshot or gesture from one screen ahead of all
        // requests on the other. Bound both workers and queued descriptors.
        ThreadPoolExecutor workers = new ThreadPoolExecutor(4, 4, 0L, TimeUnit.MILLISECONDS,
                new ArrayBlockingQueue<>(12), task -> {
                    Thread t = new Thread(task, "abolt-workspace-rpc");
                    t.setDaemon(true);
                    return t;
                });
        try {
            while (true) {
                LocalSocket accepted = server.accept();
                try {
                    workers.execute(() -> handleCall(accepted, bridge, capability));
                } catch (RejectedExecutionException busy) {
                    try { accepted.close(); } catch (IOException ignored) { }
                }
            }
        } finally {
            workers.shutdown();
        }
    }

    private static void handleCall(LocalSocket accepted, Bridge bridge, byte[] capability) {
        try (LocalSocket socket = accepted) {
            socket.setSoTimeout(2000);
            DataInputStream input = new DataInputStream(socket.getInputStream());
            DataOutputStream output = new DataOutputStream(socket.getOutputStream());
            boolean agent = authenticate(socket, input, capability);
            byte[] response;
            boolean success;
            try {
                int count = input.readInt();
                if (count < 1 || count > 7) throw new IOException("Invalid argument count");
                String[] args = new String[count];
                for (int i = 0; i < count; i++) args[i] = input.readUTF();
                if (agent && !List.of("status", "apps", "launch-app", "gesture", "pointer",
                        "tasks", "task-focus", "task-close", "task-clear",
                        "scroll", "key", "text", "insert", "orient", "video-sync", "video-bitrate",
                        "ai-observe", "ai-action", "ai-launch", "ai-open-url", "ai-preview", "ai-reset",
                        "adb-packages", "adb-force-stop", "adb-downloads", "adb-install-apk",
                        "adb-clipboard", "adb-deeplink", "notifications", "admin-notifications",
                        "unattended-ensure", "admin-info", "admin-unattended", "admin-startup-black",
                        "admin-lock-policy", "admin-panel-restore", "admin-panel-off", "admin-logs",
                        "admin-logs-rotate", "admin-web-restart", "admin-wake").contains(args[0])) {
                    throw new SecurityException("Command unavailable");
                }
                response = bridge.dispatch(args, socket, agent);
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
            // Invalid credentials or a disconnected peer.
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
                    Workspace workspace;
                    try {
                        workspace = bridge.workspace(id);
                        bridge.requireActionable(workspace, false);
                        workspace.requireLive(geometry);
                    } catch (Exception e) {
                        writeReply(out, false, message(e).getBytes(StandardCharsets.UTF_8));
                        continue;
                    }
                    writeReply(out, true, new byte[]{2}); // Supports fixed-width motion frames.
                    socket.setSoTimeout(0);
                    try {
                        while (true) {
                            int op = in.readUnsignedByte();
                            if (op >= 5 && op <= 9) {
                                int x = in.readShort(), y = in.readShort();
                                int dx = op == 9 ? in.readShort() : 0;
                                int dy = op == 9 ? in.readShort() : 0;
                                try {
                                    requireConnected(socket);
                                    bridge.requireActionable(workspace, false);
                                    if (op == 9) {
                                        workspace.scroll(geometry, x, y, dx, dy);
                                    } else {
                                        String phase = switch (op) {
                                            case 5 -> "down";
                                            case 6 -> "move";
                                            case 7 -> "up";
                                            default -> "cancel";
                                        };
                                        workspace.pointer(geometry, phase, x, y, socket);
                                    }
                                } catch (Exception e) {
                                    writeReply(out, false, message(e).getBytes(StandardCharsets.UTF_8));
                                    continue;
                                }
                                writeReply(out, true, INJECTED);
                                continue;
                            }
                            String[] args = switch (op) {
                                case 1 -> new String[]{"pointer", id, geometry, in.readUTF(), in.readUTF()};
                                case 2 -> new String[]{"scroll", id, geometry, in.readUTF()};
                                case 3 -> new String[]{"key", id, in.readUTF(), in.readUTF(), geometry};
                                case 4 -> new String[]{"insert", id, in.readUTF(), geometry};
                                default -> throw new IOException("Unknown input");
                            };
                            byte[] data;
                            try {
                                data = "insert".equals(args[0]) ? bridge.dispatch(args, socket, true)
                                        : bridge.dispatchInput(args, socket, true);
                            } catch (Exception e) {
                                writeReply(out, false, message(e).getBytes(StandardCharsets.UTF_8));
                                continue;
                            }
                            writeReply(out, true, data);
                        }
                    } finally {
                        // The independent video connection may still be open.
                        workspace.cancelPointerFrom(socket);
                    }
                } catch (IOException | SecurityException ignored) {
                    // A broken input connection must not stop the listener.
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
                Workspace ws;
                boolean profiled;
                try {
                    // A bare workspace id is the original 720p30 request.
                    String id = input.readUTF();
                    VideoPipeline.Settings settings = VideoPipeline.Settings.DEFAULT;
                    boolean v4 = "video/4".equals(id);
                    profiled = v4 || "video/3".equals(id);
                    if (profiled || "video/2".equals(id)) {
                        id = input.readUTF();
                        settings = new VideoPipeline.Settings(input.readInt(), input.readInt(), input.readInt(),
                                profiled ? input.readUTF() : "stable");
                    }
                    boolean readOnly = v4 && input.readBoolean();
                    ws = bridge.workspace(id);
                    bridge.requireActionable(ws, true);
                    requireConnected(socket);
                    video = ws.openLiveVideo(settings, readOnly);
                } catch (Workspace.VideoConfigurationException e) {
                    System.err.println("abolt video configuration failed: " + message(e.getCause()));
                    writeReply(output, false, "video_config_failed".getBytes(StandardCharsets.UTF_8));
                    continue;
                } catch (Exception e) {
                    writeReply(output, false, message(e).getBytes(StandardCharsets.UTF_8));
                    continue;
                }
                try (video) {
                    bridge.requireActionable(ws, false);
                    writeReply(output, true, json(new JSONObject().put("geometry_id", video.geometryId)
                            .put("width", video.size.width()).put("height", video.size.height())
                            .put("rotation", video.size.rotation())));
                    while (true) {
                        VideoPipeline.AccessUnit unit = video.next();
                        bridge.requireUnlockedOwner();
                        bridge.requireInteractive();
                        bridge.unattended.touchIfEnabled();
                        long writeStart = System.nanoTime();
                        if (unit == null) {
                            output.writeInt(0); // heartbeat also detects closed clients on static pages
                        } else {
                            if (unit.size() > MAX_RESPONSE) throw new IOException("Video unit too large");
                            output.writeInt(unit.size());
                            output.writeLong(unit.timeUs());
                            if (profiled) {
                                long age = Math.max(0, (writeStart - unit.queuedNs()) / 1000);
                                output.writeInt((int) Math.min(Integer.MAX_VALUE, age));
                            }
                            if (unit.config() != null) output.write(unit.config());
                            output.write(unit.data());
                        }
                        output.flush();
                        if (unit != null) video.wroteFrame(System.nanoTime() - writeStart);
                    }
                }
            } catch (Exception ignored) {
                // Closing the stream switches the virtual display back to PNG capture.
            }
        }
    }

    private static Thread startDaemon(String name, Runnable task) {
        Thread thread = new Thread(task, name);
        thread.setDaemon(true);
        thread.start();
        return thread;
    }

    private static void closeSocket(LocalSocket socket) {
        synchronized (socket) {
            try { socket.shutdownInput(); } catch (IOException ignored) { }
            try { socket.shutdownOutput(); } catch (IOException ignored) { }
            try { socket.close(); } catch (IOException ignored) { }
        }
    }

    private static void serveAudio(LocalServerSocket server, byte[] capability) {
        LocalSocket active = null;
        Thread worker = null;
        while (true) {
            LocalSocket socket;
            try {
                socket = server.accept();
            } catch (IOException e) {
                if (active != null) closeSocket(active);
                return;
            }
            try {
                socket.setSoTimeout(2000);
                DataInputStream in = new DataInputStream(socket.getInputStream());
                if (!authenticate(socket, in, capability)) throw new SecurityException("Agent required");
                if (!"audio/1".equals(in.readUTF())) {
                    writeReply(new DataOutputStream(socket.getOutputStream()), false,
                            "audio_unavailable: unsupported protocol".getBytes(StandardCharsets.UTF_8));
                    closeSocket(socket);
                    continue;
                }
                requireConnected(socket);
                socket.setSoTimeout(0);
                // Only an authenticated successor may stop the current route.
                if (active != null) {
                    closeSocket(active);
                    worker.join();
                }
                active = socket;
                worker = startDaemon("abolt-audio", () -> streamAudio(socket, in));
            } catch (Exception e) {
                closeSocket(socket);
            }
        }
    }

    private static void killAudio(Process child) {
        child.destroyForcibly();
        boolean interrupted = false;
        while (true) {
            try {
                child.waitFor();
                break;
            } catch (InterruptedException ignored) {
                interrupted = true;
            }
        }
        if (interrupted) Thread.currentThread().interrupt();
    }

    private static void streamAudio(LocalSocket socket, DataInputStream in) {
        Process process = null;
        FutureTask<String> errors = null;
        boolean streaming = false;
        try {
            if (Files.isSymbolicLink(Bridge.MODULE_DIR)) throw new IOException("Unsafe module directory");
            ProcessBuilder pb = new ProcessBuilder("/system/bin/app_process", "/system/bin",
                    "dev.abolt.bridge.Main", "audio-helper");
            pb.environment().put("CLASSPATH", Bridge.MODULE_DIR.resolve("bin/core-bridge.jar").toString());
            Process child = pb.start();
            process = child;
            // No more input is legal. EOF must interrupt even a blocked codec
            // read or a helper which has not produced its magic yet.
            startDaemon("abolt-audio-disconnect", () -> {
                try { in.read(); } catch (IOException ignored) { }
                child.destroyForcibly();
            });
            errors = new FutureTask<>(() -> {
                try (InputStream err = child.getErrorStream()) {
                    byte[] reason = err.readNBytes(512);
                    byte[] discard = new byte[4096];
                    while (err.read(discard) != -1) { }
                    return new String(reason, StandardCharsets.UTF_8).trim();
                }
            });
            startDaemon("abolt-audio-err", errors);
            DataInputStream frames = new DataInputStream(child.getInputStream());
            FutureTask<Integer> magic = new FutureTask<>(frames::readInt);
            startDaemon("abolt-audio-start", magic);
            if (magic.get(4, TimeUnit.SECONDS) != AudioPipeline.MAGIC) throw new IOException("Invalid Opus header");
            DataOutputStream out = new DataOutputStream(socket.getOutputStream());
            streaming = true;
            writeReply(out, true, "{\"codec\":\"opus\",\"sample_rate\":48000,\"channels\":2}"
                    .getBytes(StandardCharsets.UTF_8));
            frames.transferTo(out);
        } catch (Exception e) {
            if (!streaming) {
                if (process != null) process.destroyForcibly();
                String reason = e instanceof java.util.concurrent.TimeoutException ? "helper startup timed out" : message(e);
                if (errors != null) {
                    try {
                        String detail = errors.get(200, TimeUnit.MILLISECONDS);
                        if (!detail.isEmpty()) reason = detail;
                    } catch (Exception ignored) { }
                }
                try {
                    writeReply(new DataOutputStream(socket.getOutputStream()), false,
                            ("audio_unavailable: " + reason).getBytes(StandardCharsets.UTF_8));
                } catch (IOException ignored) { }
            }
        } finally {
            try {
                if (process != null) killAudio(process);
            } finally {
                closeSocket(socket);
            }
        }
    }

    private static final long MAX_UPLOAD = 256L * 1024 * 1024;
    private static final Pattern FILE_NAME = Pattern.compile("[A-Za-z0-9\u4e00-\u9fff._()+ \\[\\]@-]{1,180}");

    private static boolean validFileName(String name) {
        return !name.startsWith(".") && !name.contains("..") && FILE_NAME.matcher(name).matches();
    }

    private static void serveFiles(LocalServerSocket server, byte[] capability) {
        ThreadPoolExecutor workers = new ThreadPoolExecutor(4, 4, 0L, TimeUnit.MILLISECONDS,
                new ArrayBlockingQueue<>(4), task -> {
                    Thread worker = new Thread(task, "abolt-file");
                    worker.setDaemon(true);
                    return worker;
                });
        try {
            while (true) {
                LocalSocket socket = server.accept();
                try {
                    workers.execute(() -> handleFile(socket, capability));
                } catch (RejectedExecutionException busy) {
                    closeSocket(socket);
                }
            }
        } catch (IOException ignored) {
            // Server closed.
        } finally {
            workers.shutdown();
        }
    }

    // Pin the directory for the entire operation. Renaming Download or
    // substituting a link during a long upload cannot redirect the final move.
    private static ParcelFileDescriptor openDownloads() throws Exception {
        Path dir = Bridge.DOWNLOAD_DIR;
        if (Files.isSymbolicLink(dir) || !Files.isDirectory(dir, LinkOption.NOFOLLOW_LINKS)) {
            throw new IOException("Download directory unavailable");
        }
        FileDescriptor fd = Os.open(dir.toString(), OsConstants.O_RDONLY | OsConstants.O_CLOEXEC
                | OsConstants.O_NOFOLLOW | OsConstants.O_NONBLOCK, 0);
        try {
            if (!OsConstants.S_ISDIR(Os.fstat(fd).st_mode)) throw new IOException("Invalid download directory");
            return ParcelFileDescriptor.dup(fd);
        } finally {
            Os.close(fd);
        }
    }

    private static BasicFileAttributes regularFile(Path target, boolean allowNew) throws IOException {
        if (Files.isSymbolicLink(target)) throw new IOException("Symbolic links are not allowed");
        try {
            BasicFileAttributes attrs = Files.readAttributes(target, BasicFileAttributes.class, LinkOption.NOFOLLOW_LINKS);
            if (!attrs.isRegularFile()) throw new IOException("Expected a regular file");
            return attrs;
        } catch (NoSuchFileException e) {
            if (!allowNew) throw e;
            return null;
        }
    }

    private static JSONObject listFiles(Path dir) throws Exception {
        record Entry(String name, long size, long modified) { }
        Comparator<Entry> newest = Comparator.comparingLong(Entry::modified).reversed().thenComparing(Entry::name);
        PriorityQueue<Entry> top = new PriorityQueue<>(newest.reversed());
        try (var entries = Files.newDirectoryStream(dir)) {
            for (Path path : entries) {
                String name = path.getFileName().toString();
                if (!validFileName(name)) continue;
                try {
                    BasicFileAttributes attrs = regularFile(path, false);
                    top.add(new Entry(name, attrs.size(), attrs.lastModifiedTime().toMillis()));
                    if (top.size() > 200) top.remove();
                } catch (IOException ignored) {
                    // A non-regular entry or a file removed during enumeration.
                }
            }
        }
        ArrayList<Entry> files = new ArrayList<>(top);
        files.sort(newest);
        JSONArray result = new JSONArray();
        for (Entry entry : files) {
            result.put(new JSONObject().put("name", entry.name()).put("size", entry.size())
                    .put("modified_ms", entry.modified())
                    .put("is_apk", entry.name().toLowerCase(Locale.ROOT).endsWith(".apk")));
        }
        return new JSONObject().put("dir", Bridge.DOWNLOAD_DIR.toString()).put("files", result);
    }

    private static void handleFile(LocalSocket socket, byte[] capability) {
        try (socket) {
            socket.setSoTimeout(2000);
            DataInputStream in = new DataInputStream(socket.getInputStream());
            if (!authenticate(socket, in, capability)) return;
            DataOutputStream out = new DataOutputStream(socket.getOutputStream());
            boolean sendingFile = false;
            try (ParcelFileDescriptor directory = openDownloads()) {
                Path dir = Path.of("/proc/self/fd/" + directory.getFd());
                String op = in.readUTF();
                if ("list".equals(op)) {
                    writeReply(out, true, json(listFiles(dir)));
                    return;
                }
                String name = in.readUTF();
                if (!validFileName(name)) throw new IllegalArgumentException("Invalid filename");
                Path target = dir.resolve(name);
                regularFile(target, "upload".equals(op));
                switch (op) {
                    case "delete" -> {
                        requireConnected(socket);
                        Files.delete(target);
                        writeReply(out, true, json(new JSONObject().put("deleted", true).put("name", name)));
                    }
                    case "upload" -> {
                        long size = in.readLong();
                        if (size < 0 || size > MAX_UPLOAD) throw new IllegalArgumentException("Invalid upload size");
                        socket.setSoTimeout(180000);
                        uploadFile(socket, in, out, target, size);
                        writeReply(out, true, json(new JSONObject().put("uploaded", true).put("name", name).put("size", size)));
                    }
                    case "download" -> {
                        socket.setSoTimeout(180000);
                        FileDescriptor fd = Os.open(target.toString(), OsConstants.O_RDONLY | OsConstants.O_NOFOLLOW
                                | OsConstants.O_NONBLOCK | OsConstants.O_CLOEXEC, 0);
                        try {
                            var stat = Os.fstat(fd);
                            if (!OsConstants.S_ISREG(stat.st_mode)) throw new IOException("Invalid download file");
                            long size = stat.st_size;
                            sendingFile = true;
                            writeReply(out, true, json(new JSONObject().put("name", name).put("size", size)));
                            byte[] buffer = new byte[65536];
                            for (long left = size; left > 0;) {
                                int n = Os.read(fd, buffer, 0, (int) Math.min(left, buffer.length));
                                if (n <= 0) throw new IOException("Short download");
                                out.write(buffer, 0, n);
                                left -= n;
                            }
                            out.flush();
                        } finally {
                            Os.close(fd);
                        }
                    }
                    default -> throw new IllegalArgumentException("Unknown file operation");
                }
            } catch (Exception e) {
                // Never mix a framed error into the raw download body.
                if (!sendingFile) writeReply(out, false, message(e).getBytes(StandardCharsets.UTF_8));
            }
        } catch (IOException | SecurityException ignored) {
            // Invalid credentials or a disconnected peer.
        }
    }

    private static void uploadFile(LocalSocket socket, DataInputStream in, DataOutputStream out,
                                   Path target, long size) throws Exception {
        Path temp = target.resolveSibling(".abolt-upload-" + UUID.randomUUID() + ".tmp");
        FileDescriptor fd = Os.open(temp.toString(), OsConstants.O_WRONLY | OsConstants.O_CREAT | OsConstants.O_EXCL
                | OsConstants.O_NOFOLLOW | OsConstants.O_CLOEXEC, 0600);
        boolean moved = false;
        try {
            writeReply(out, true, "{\"ready\":true}".getBytes(StandardCharsets.UTF_8));
            byte[] buffer = new byte[65536];
            for (long left = size; left > 0;) {
                int n = (int) Math.min(left, buffer.length);
                in.readFully(buffer, 0, n);
                for (int offset = 0; offset < n;) {
                    int written = Os.write(fd, buffer, offset, n - offset);
                    if (written <= 0) throw new IOException("Short upload write");
                    offset += written;
                }
                left -= n;
            }
            var open = Os.fstat(fd);
            var current = Os.lstat(temp.toString());
            if (open.st_size != size || !OsConstants.S_ISREG(current.st_mode)
                    || open.st_dev != current.st_dev || open.st_ino != current.st_ino) {
                throw new IOException("Upload file changed");
            }
            regularFile(target, true);
            requireConnected(socket);
            Files.move(temp, target, StandardCopyOption.ATOMIC_MOVE, StandardCopyOption.REPLACE_EXISTING);
            moved = true;
            try { Os.fchmod(fd, 0664); } catch (android.system.ErrnoException ignored) { }
        } finally {
            try { Os.close(fd); } finally {
                if (!moved) Files.deleteIfExists(temp);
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
        private static final Path CONFIG_DIR = Path.of("/data/adb/abolt");
        private static final Path MODULE_DIR = Path.of("/data/adb/modules/abolt");
        private static final Path RUNTIME_DIR = MODULE_DIR.resolve("runtime");
        private static final Path DOWNLOAD_DIR = Path.of("/storage/emulated/0/Download");
        private static final List<String> LOG_NAMES = List.of("bridge", "agent", "panel");
        private static final int MAX_LOG_BYTES = 128 * 1024;

        private final Context context;
        private final long startedAtMs = SystemClock.elapsedRealtime();
        private final AtomicInteger panelRecoveries = new AtomicInteger(0);
        private record HealthSample(Object temperature, Object level, Object rssKb) { }
        private volatile HealthSample healthSample = new HealthSample(JSONObject.NULL, JSONObject.NULL, JSONObject.NULL);
        private final ScheduledExecutorService healthSampler = Executors.newSingleThreadScheduledExecutor(task -> {
            Thread thread = new Thread(task, "abolt-health");
            thread.setDaemon(true);
            return thread;
        });
        private final ActivityManager activityManager;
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
        private final Method removeTask;
        private final Method canLaunch;
        private final HandlerThread automationThread;
        private final TouchGuard touchGuard;
        private final EmergencyKeyWatcher emergencyKeys;
        private final StartupPanel startupPanel;
        private final UnattendedController unattended;
        private final Map<String, Workspace> workspaces = new LinkedHashMap<>();
        private final Object closeLock = new Object();
        private boolean closed;
        private UiAutomation automation;

        Bridge(Context context) throws Exception {
            this.context = context;
            this.activityManager = context.getSystemService(ActivityManager.class);
            this.displays = context.getSystemService(DisplayManager.class);
            this.packages = context.getPackageManager();
            this.keyguard = context.getSystemService(KeyguardManager.class);
            this.users = context.getSystemService(UserManager.class);
            this.power = context.getSystemService(PowerManager.class);
            // A short screen wake lease keeps system policy awake while the primary panel is off.
            this.wake = newPanelWakeLock(power);
            this.wake.setReferenceCounted(false);
            this.currentUser = ActivityManager.class.getMethod("getCurrentUser");
            this.tasks = Class.forName("android.app.ActivityTaskManager").getMethod("getService").invoke(null);
            Class<?> taskManager = Class.forName("android.app.IActivityTaskManager");
            this.getTasks = taskManager.getMethod("getTasks", int.class, boolean.class, boolean.class, int.class);
            this.removeTask = taskManager.getMethod("removeTask", int.class);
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
            this.unattended = new UnattendedController(power, this::isUnlockedOwner);

            try {
                for (String id : WORKSPACE_IDS) {
                    workspaces.put(id, new Workspace(id, displays));
                }
                emergencyKeys.start();
                // Keep battery service calls and kernel file reads off the RPC workers.
                healthSampler.scheduleWithFixedDelay(this::sampleHealth, 0, 5, TimeUnit.SECONDS);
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
            if (!users.isUserUnlocked()) {
                throw new IllegalStateException("bfu_locked: The primary user must complete first unlock locally");
            }
            if (user() != 0) {
                throw new IllegalStateException("wrong_user: The primary user must be active and locally unlocked");
            }
            if (keyguard.isDeviceLocked()) {
                throw new IllegalStateException("device_locked: The primary user must be active and locally unlocked");
            }
            if (keyguard.isKeyguardLocked() && !(allowSwipe && !keyguard.isKeyguardSecure())) {
                throw new IllegalStateException("keyguard_locked: The primary user must be active and locally unlocked");
            }
        }

        private void requireInteractive() {
            if (!power.isInteractive()) {
                throw new IllegalStateException("device_asleep: Device is asleep; wake the phone or enable unattended mode");
            }
        }

        private String workspaceUnavailableReason(Workspace ws) throws Exception {
            if (!users.isUserUnlocked()) return "bfu_locked";
            if (user() != 0) return "wrong_user";
            if (keyguard.isDeviceLocked()) return "device_locked";
            if (keyguard.isKeyguardLocked() && !(allowSwipe && !keyguard.isKeyguardSecure())) return "keyguard_locked";
            if (!power.isInteractive()) return "device_asleep";
            if (!ws.isDisplayValid()) return "display_unavailable";
            if (!ws.isDisplayOn()) return "display_inactive";
            return "";
        }

        private static String describeUnavailable(String reason) {
            return switch (reason) {
                case "bfu_locked" -> "bfu_locked: Phone requires first local unlock after boot";
                case "wrong_user" -> "wrong_user: Switch back to the primary user locally";
                case "device_locked" -> "device_locked: The primary user must be active and locally unlocked";
                case "keyguard_locked" -> "keyguard_locked: The primary user must be active and locally unlocked";
                case "device_asleep" -> "device_asleep: Device is asleep; wake the phone or enable unattended mode";
                case "display_unavailable" -> "display_unavailable: Target virtual display is unavailable";
                case "display_inactive" -> "display_inactive: Target virtual display is not active";
                default -> reason;
            };
        }

        private void requireActionable(Workspace ws, boolean allowUnattendedWake) throws Exception {
            String reason = workspaceUnavailableReason(ws);
            if (("device_asleep".equals(reason) || "display_inactive".equals(reason))
                    && allowUnattendedWake && unattended.isEnabled()) {
                unattended.ensureAwake(ws);
                reason = workspaceUnavailableReason(ws);
            }
            if (!reason.isEmpty()) {
                ws.invalidateSnapshot();
                throw new IllegalStateException(describeUnavailable(reason));
            }
            if (unattended.isEnabled()) {
                unattended.touchIfEnabled();
            }
        }

        private List<?> runningTasks() throws Exception {
            return (List<?>) getTasks.invoke(tasks, 128, false, false, Display.INVALID_DISPLAY);
        }

        private String workspaceNameForDisplay(int displayId) {
            for (Workspace ws : workspaces.values()) {
                if (ws.displayId() == displayId) return ws.id();
            }
            return displayId == Display.DEFAULT_DISPLAY ? "primary" : "other";
        }

        private String appLabel(String pkg) {
            try {
                CharSequence label = packages.getApplicationInfo(pkg, PackageManager.ApplicationInfoFlags.of(0))
                        .loadLabel(packages);
                if (label != null && label.length() > 0) {
                    return label.subSequence(0, Math.min(label.length(), 128)).toString();
                }
            } catch (PackageManager.NameNotFoundException | RuntimeException ignored) {
                // The package or its label resource may have disappeared.
            }
            return pkg;
        }

        private static String taskPackage(ActivityManager.RunningTaskInfo info) {
            ComponentName base = info.baseActivity;
            ComponentName top = info.topActivity;
            return base != null ? base.getPackageName() : (top != null ? top.getPackageName() : null);
        }

        private JSONObject listTasks() throws Exception {
            record TaskEntry(ActivityManager.RunningTaskInfo info, int displayId, String workspace,
                             String pkg, boolean visible) {
                int priority() {
                    return switch (workspace) {
                        case "human", "ai" -> 0;
                        case "primary" -> 1;
                        default -> 2;
                    };
                }
            }
            List<TaskEntry> entries = new ArrayList<>();
            for (Object task : runningTasks()) {
                ActivityManager.RunningTaskInfo info = (ActivityManager.RunningTaskInfo) task;
                String pkg = taskPackage(info);
                if (pkg == null || pkg.isEmpty()) continue;
                int displayId = taskDisplay(task);
                boolean visible = false;
                try {
                    visible = (boolean) task.getClass().getField("isVisible").get(task);
                } catch (ReflectiveOperationException | RuntimeException ignored) {
                    // Keep the task even if this Android build omits visibility.
                }
                entries.add(new TaskEntry(info, displayId, workspaceNameForDisplay(displayId), pkg, visible));
            }
            entries.sort(Comparator.comparingInt(TaskEntry::priority)
                    .thenComparing(TaskEntry::visible, Comparator.reverseOrder()));
            JSONArray result = new JSONArray();
            for (TaskEntry entry : entries.subList(0, Math.min(entries.size(), 80))) {
                ComponentName base = entry.info().baseActivity;
                ComponentName top = entry.info().topActivity;
                result.put(new JSONObject().put("task_id", entry.info().taskId)
                        .put("display_id", entry.displayId()).put("workspace", entry.workspace())
                        .put("package_name", entry.pkg())
                        .put("base_activity", base == null ? JSONObject.NULL : base.flattenToShortString())
                        .put("top_activity", top == null ? JSONObject.NULL : top.flattenToShortString())
                        .put("label", appLabel(entry.pkg())).put("visible", entry.visible())
                        .put("protected", isProtectedPackage(entry.pkg())));
            }
            return new JSONObject().put("tasks", result);
        }

        private static int parseTaskId(String value) {
            try {
                int taskId = Integer.parseInt(value);
                if (taskId > 0) return taskId;
            } catch (NumberFormatException ignored) { }
            throw new IllegalArgumentException("Invalid task id");
        }

        private static ActivityManager.RunningTaskInfo findTask(List<?> running, int taskId) {
            for (Object task : running) {
                ActivityManager.RunningTaskInfo info = (ActivityManager.RunningTaskInfo) task;
                if (info.taskId == taskId) return info;
            }
            return null;
        }

        private ActivityManager.RunningTaskInfo requireTask(int taskId) throws Exception {
            ActivityManager.RunningTaskInfo found = findTask(runningTasks(), taskId);
            if (found == null) throw new IllegalStateException("Task not found");
            return found;
        }

        private void rejectOtherWorkspace(Workspace ws, int displayId) {
            for (Workspace other : workspaces.values()) {
                if (other != ws && other.displayId() == displayId) {
                    throw new IllegalStateException("Task is running on the other workspace");
                }
            }
        }

        private JSONObject taskFocus(Workspace ws, String id, LocalSocket socket) throws Exception {
            requireActionable(ws, true);
            int taskId = parseTaskId(id);
            ActivityManager.RunningTaskInfo found = requireTask(taskId);
            int target = ws.liveDisplay();
            int currentDisplay = taskDisplay(found);
            if (currentDisplay != target) rejectOtherWorkspace(ws, currentDisplay);

            ws.invalidateSnapshot();
            requireConnected(socket);
            if (currentDisplay == target) {
                activityManager.moveTaskToFront(taskId, 0);
            } else {
                ActivityManager.RunningTaskInfo moved = null;
                try {
                    activityManager.moveTaskToFront(taskId, 0,
                            android.app.ActivityOptions.makeBasic().setLaunchDisplayId(target).toBundle());
                    moved = findTask(runningTasks(), taskId);
                } catch (RuntimeException e) {
                    if (found.baseActivity == null) throw e;
                }
                if (found.baseActivity != null && (moved == null || taskDisplay(moved) != target)) {
                    requireConnected(socket);
                    runStartActivity(new ProcessBuilder("/system/bin/cmd", "activity", "start-activity",
                            "--user", "0", "--display", Integer.toString(target), "--activity-reorder-to-front",
                            "-n", found.baseActivity.flattenToShortString()), socket);
                }
            }

            long deadline = SystemClock.elapsedRealtime() + 1000;
            String top;
            do {
                requireConnected(socket);
                List<?> running = runningTasks();
                top = ws.topActivity(running);
                ActivityManager.RunningTaskInfo current = findTask(running, taskId);
                if (current != null && taskDisplay(current) == target && current.topActivity != null
                        && current.topActivity.flattenToShortString().equals(top)) break;
                long remaining = deadline - SystemClock.elapsedRealtime();
                if (remaining <= 0) break;
                SystemClock.sleep(Math.min(100, remaining));
            } while (SystemClock.elapsedRealtime() < deadline);
            return new JSONObject().put("workspace_id", ws.id()).put("task_id", taskId)
                    .put("focused", true).put("top_activity", top == null ? JSONObject.NULL : top);
        }

        private JSONObject taskClose(Workspace ws, String id, String mode, LocalSocket socket) throws Exception {
            requireActionable(ws, false);
            int taskId = parseTaskId(id);
            if (!"close".equals(mode) && !"force".equals(mode)) {
                throw new IllegalArgumentException("Invalid task close mode");
            }
            ActivityManager.RunningTaskInfo found = requireTask(taskId);
            rejectOtherWorkspace(ws, taskDisplay(found));
            String pkg = taskPackage(found);
            if ("force".equals(mode)) requireForceStopPackage(pkg);

            ws.invalidateSnapshot();
            requireConnected(socket);
            removeTask.invoke(tasks, taskId);
            if ("force".equals(mode)) {
                runCmd(new ProcessBuilder("/system/bin/cmd", "activity", "force-stop", "--user", "0", pkg),
                        socket, "Force-stop");
            }
            return new JSONObject().put("workspace_id", ws.id()).put("task_id", taskId)
                    .put("package_name", pkg == null ? JSONObject.NULL : pkg).put("mode", mode).put("closed", true);
        }

        private JSONObject taskClear(Workspace ws, LocalSocket socket) throws Exception {
            requireActionable(ws, false);
            int target = ws.liveDisplay();
            if (target <= Display.DEFAULT_DISPLAY) throw new IllegalStateException("Task clear requires a virtual display");
            rejectOtherWorkspace(ws, target);
            int removed = 0;
            try {
                for (Object task : runningTasks()) {
                    if (taskDisplay(task) != target) continue;
                    ActivityManager.RunningTaskInfo info = (ActivityManager.RunningTaskInfo) task;
                    requireConnected(socket);
                    if (Boolean.TRUE.equals(removeTask.invoke(tasks, info.taskId))) removed++;
                }
            } finally {
                ws.invalidateSnapshot();
            }
            return new JSONObject().put("workspace_id", ws.id()).put("display_id", target).put("removed", removed);
        }

        private void clearVisibleTasks(Workspace ws) throws Exception {
            int target = ws.liveDisplay();
            if (target <= Display.DEFAULT_DISPLAY) {
                throw new IllegalStateException("Home requires a virtual display");
            }
            for (Object task : runningTasks()) {
                if (taskDisplay(task) == target && (boolean) task.getClass().getField("isVisible").get(task)) {
                    ActivityManager.RunningTaskInfo info = (ActivityManager.RunningTaskInfo) task;
                    removeTask.invoke(tasks, info.taskId);
                }
            }
        }

        private String describeDisplay(int displayId) {
            if (displayId == Display.DEFAULT_DISPLAY) return "primary";
            for (Workspace ws : workspaces.values()) {
                if (ws.displayId() == displayId) return "workspace " + ws.id();
            }
            return "display " + displayId;
        }

        private void emergencyRestore() {
            panelRecoveries.incrementAndGet();
            startupPanel.cancel();
            if (!StartupPanel.power("power-reset")) System.err.println("abolt emergency panel power-reset failed");
            if (!touchGuard.disableGuard()) System.err.println("abolt emergency touch recovery unconfirmed");
            if (wake.isHeld()) {
                try { wake.release(); } catch (Exception ignored) { }
            }
            if (!unattended.releaseLease()) System.err.println("abolt emergency unattended wake release unconfirmed");
        }

        // Fast path for the persistent input socket: pointer/scroll/key only use the
        // target workspace's inputLock and do not wait on global RPCs (status, apps,
        // video-bitrate, or MCP operations on the other workspace). Only insert shares
        // the single UiAutomation instance and therefore synchronizes on Bridge.
        private byte[] dispatchInput(String[] args, LocalSocket socket, boolean persistent) throws Exception {
            requireConnected(socket);
            if (args.length < 2) throw new IllegalArgumentException("Missing workspace");
            Workspace ws = workspace(args[1]);
            requireActionable(ws, false);
            switch (args[0]) {
                case "pointer" -> {
                    if (args.length != 5) throw new IllegalArgumentException("Invalid pointer");
                    String[] p = args[4].split(",", -1);
                    if (p.length != 2) throw new IllegalArgumentException("Invalid pointer coordinates");
                    ws.pointer(args[2], args[3], Integer.parseInt(p[0]), Integer.parseInt(p[1]),
                            persistent ? socket : null);
                }
                case "scroll" -> {
                    if (args.length != 4) throw new IllegalArgumentException("Invalid scroll");
                    String[] p = args[3].split(",", -1);
                    if (p.length != 4) throw new IllegalArgumentException("Invalid scroll coordinates");
                    ws.scroll(args[2], Integer.parseInt(p[0]), Integer.parseInt(p[1]),
                            Integer.parseInt(p[2]), Integer.parseInt(p[3]));
                }
                case "key" -> {
                    if (args.length != 5) throw new IllegalArgumentException("Invalid key");
                    ws.key(args[2], Integer.parseInt(args[3]), args[4]);
                }
                default -> throw new IllegalArgumentException("Unknown input");
            }
            return json(new JSONObject().put("injected", true));
        }

        private final Object localCommands = new Object();
        private final Object uiLock = new Object();

        private byte[] dispatch(String[] args, LocalSocket socket, boolean agent) throws Exception {
            // Each workspace has a distinct handover barrier. Only actual
            // UiAutomation operations share the same connection.
            Object target = args.length > 1 && isWorkspaceName(args[1]) ? workspace(args[1]) : localCommands;
            synchronized (target) {
                boolean shared = switch (args[0]) {
                    case "controls", "text", "insert", "ai-observe" -> true;
                    case "ai-action" -> (args.length == 6 || args.length == 7) && !List.of("tap", "swipe", "key").contains(args[3]);
                    default -> false;
                };
                if (shared) {
                    synchronized (uiLock) { return execute(args, socket, agent); }
                }
                return execute(args, socket, agent);
            }
        }

        private byte[] execute(String[] args, LocalSocket socket, boolean agent) throws Exception {
            // Queued RPCs may outlive the browser lease or a handover.
            if (agent) requireConnected(socket);
            switch (args[0]) {
                case "adb-packages":
                    requireLocalSession();
                    if (args.length != 1 && args.length != 2) throw new IllegalArgumentException("Usage: adb-packages [QUERY]");
                    return json(adbPackages(args.length == 2 ? args[1] : ""));
                case "adb-force-stop":
                    if (args.length != 3) throw new IllegalArgumentException("Usage: adb-force-stop WS PACKAGE");
                    return json(adbForceStop(workspace(args[1]), args[2], socket));
                case "adb-downloads":
                    requireLocalSession();
                    if (args.length != 1) throw new IllegalArgumentException("Usage: adb-downloads");
                    return json(adbDownloads());
                case "adb-install-apk":
                    requireLocalSession();
                    if (args.length != 2) throw new IllegalArgumentException("Usage: adb-install-apk FILENAME");
                    return json(adbInstallApk(args[1], socket));
                case "adb-clipboard":
                    requireLocalSession();
                    return json(adbClipboard(args, socket));
                case "notifications":
                    return json(notifications(args, socket));
                case "adb-deeplink":
                    if ((args.length != 3 && !(args.length == 4 && "manual".equals(args[3])))) {
                        throw new IllegalArgumentException("Usage: adb-deeplink WS URI");
                    }
                    return json(adbDeeplink(workspace(args[1]), args[2], socket, args.length == 4));
                case "admin-info":
                    if (args.length != 1) throw new IllegalArgumentException("Usage: admin-info");
                    return json(adminInfo());
                case "admin-notifications": {
                    if (args.length != 2 || !List.of("on", "off").contains(args[1])) {
                        throw new IllegalArgumentException("Usage: admin-notifications on|off");
                    }
                    boolean enabled = "on".equals(args[1]);
                    writeConfigFile("notifications-enabled", enabled ? "1" : "0");
                    return json(new JSONObject().put("notifications_enabled", enabled));
                }
                case "admin-unattended": {
                    if ((args.length == 2 || args.length == 3) && "on".equals(args[1])) {
                        int sec = args.length == 3 ? adminInt(args[2], 30, 1800)
                                : UnattendedController.DEFAULT_IDLE_TIMEOUT_SEC;
                        writeConfigFile("unattended", "1 " + sec + "\n");
                    } else if (args.length == 2 && "off".equals(args[1])) {
                        writeConfigFile("unattended", "0\n");
                    } else {
                        throw new IllegalArgumentException("Usage: admin-unattended on [30..1800]|off");
                    }
                    unattended.reload();
                    return json(unattended.status());
                }
                case "admin-startup-black": {
                    if (args.length != 2 || !List.of("on", "off").contains(args[1])) {
                        throw new IllegalArgumentException("Usage: admin-startup-black on|off");
                    }
                    boolean enabled = "on".equals(args[1]);
                    writeConfigFile("startup-black", enabled ? "1\n" : "0\n");
                    if (!enabled) emergencyRestore();
                    return json(new JSONObject().put("startup_black_configured", args[1])
                            .put("startup_black_state", startupPanel.state()));
                }
                case "admin-lock-policy":
                    if (args.length != 2 || !List.of("strict", "swipe").contains(args[1])) {
                        throw new IllegalArgumentException("Usage: admin-lock-policy strict|swipe");
                    }
                    writeConfigFile("lock-policy", args[1] + "\n");
                    allowSwipe = "swipe".equals(args[1]);
                    return json(new JSONObject().put("lock_policy", args[1]));
                case "admin-panel-restore":
                    if (args.length != 1) throw new IllegalArgumentException("Usage: admin-panel-restore");
                    emergencyRestore();
                    return json(new JSONObject().put("restored", true)
                            .put("startup_black_state", startupPanel.state())
                            .put("touch_guard", touchGuard.status())
                            .put("wake_lease_held", wake.isHeld() || unattended.isHeld()));
                case "admin-panel-off": {
                    if (args.length != 2) throw new IllegalArgumentException("Usage: admin-panel-off 5..120");
                    int sec = adminInt(args[1], 5, 120);
                    requireLocalSession();
                    startPanelLease(sec);
                    return json(new JSONObject().put("requested", true).put("seconds", sec));
                }
                case "admin-logs": {
                    if (args.length != 3 || !("all".equals(args[1]) || LOG_NAMES.contains(args[1]))) {
                        throw new IllegalArgumentException("Usage: admin-logs all|bridge|agent|panel 1..300");
                    }
                    int lines = adminInt(args[2], 1, 300);
                    return json(new JSONObject().put("target", args[1]).put("lines", lines)
                            .put("content", readLogs(args[1], lines)));
                }
                case "admin-logs-rotate":
                    if (args.length != 1) throw new IllegalArgumentException("Usage: admin-logs-rotate");
                    return json(new JSONObject().put("rotated", true).put("output", rotateLogs()));
                case "admin-web-restart":
                    if (args.length != 1) throw new IllegalArgumentException("Usage: admin-web-restart");
                    writeConfigFile("web-enabled", "1\n");
                    writeConfigFile("web-revision", (System.currentTimeMillis() / 1000) + "-bridge\n");
                    return json(new JSONObject().put("restarting", true));
                case "admin-wake": {
                    if (args.length != 1 && args.length != 2) throw new IllegalArgumentException("Usage: admin-wake [human|ai]");
                    requireUnlockedOwner();
                    Workspace target = args.length == 2 ? workspace(args[1]) : workspace(DEFAULT_WORKSPACE);
                    boolean awake = unattended.wakeOnce(target);
                    return json(new JSONObject().put("awake", awake)
                            .put("interactive", power.isInteractive())
                            .put("unattended", unattended.status()));
                }
                case "lock-policy":
                    // Root CLI only. Deliberately excluded from the agent command list.
                    if (args.length != 1) throw new IllegalArgumentException("Invalid policy request");
                    allowSwipe = readSwipePolicy();
                    return json(new JSONObject().put("lock_policy", allowSwipe ? "swipe" : "strict")
                            .put("keyguard_locked", keyguard.isKeyguardLocked())
                            .put("device_locked", keyguard.isDeviceLocked())
                            .put("keyguard_secure", keyguard.isKeyguardSecure())
                            .put("workspace_access", isUnlockedOwner()));
                case "unattended": {
                    // Root CLI only. Excluded from the agent command list.
                    if (args.length != 2) throw new IllegalArgumentException("Usage: unattended reload|status|release");
                    return switch (args[1]) {
                        case "reload" -> json(unattended.reload());
                        case "status" -> json(unattended.status());
                        case "release" -> {
                            if (!unattended.releaseLease()) {
                                throw new IOException("Unattended wake lease release unconfirmed");
                            }
                            yield json(unattended.status());
                        }
                        default -> throw new IllegalArgumentException("Usage: unattended reload|status|release");
                    };
                }
                case "unattended-ensure": {
                    if (args.length != 2) throw new IllegalArgumentException("Usage: unattended-ensure WS");
                    Workspace ws = workspace(args[1]);
                    if (unattended.isEnabled()) {
                        unattended.ensureAwake(ws);
                    }
                    return json(statusOne(ws));
                }
                case "ai-reset": {
                    if (args.length != 2) throw new IllegalArgumentException("Invalid reset");
                    workspace(args[1]).resetAI();
                    return json(new JSONObject().put("capture_mode", "still"));
                }
                case "ai-preview": {
                    if (args.length != 2) throw new IllegalArgumentException("Invalid preview");
                    Workspace ws = workspace(args[1]);
                    requireActionable(ws, false);
                    byte[] png = ws.frame();
                    requireActionable(ws, false);
                    return png;
                }
                case "ai-observe": {
                    if ((args.length != 4 && args.length != 7) || !List.of("controls", "image", "both").contains(args[2])
                            || !List.of("true", "false", "manual").contains(args[3])) {
                        throw new IllegalArgumentException("Invalid observation");
                    }
                    String filter = args.length == 7 && !args[4].isEmpty() ? args[4] : "all";
                    String query = args.length == 7 ? args[5] : "";
                    String imageFormat = args.length == 7 && !args[6].isEmpty() ? args[6] : "png";
                    if (!List.of("all", "interactive", "text").contains(filter)
                            || !List.of("png", "jpeg").contains(imageFormat)) {
                        throw new IllegalArgumentException("Invalid observation options");
                    }
                    Workspace ws = workspace(args[1]);
                    boolean readOnly = "true".equals(args[3]);
                    boolean allowManualLive = "manual".equals(args[3]);
                    requireActionable(ws, !readOnly);
                    UiAutomation ui = automation();
                    String top = ws.topActivity(runningTasks());
                    byte[] result = ws.observe(ui, args[2], top, readOnly, filter, query, imageFormat, allowManualLive);
                    requireActionable(ws, false);
                    if (!java.util.Objects.equals(top, ws.topActivity(runningTasks()))) {
                        ws.invalidateSnapshot();
                        throw new IllegalStateException("stale_snapshot");
                    }
                    return result;
                }
                case "ai-action": {
                    if (args.length != 6 && !(args.length == 7 && "manual".equals(args[6]))) {
                        throw new IllegalArgumentException("Invalid action");
                    }
                    Workspace ws = workspace(args[1]);
                    // Never auto-wake to blindly execute a pre-sleep snapshot; reject and force re-observe.
                    requireActionable(ws, false);
                    boolean gesture = List.of("tap", "swipe", "key").contains(args[3]);
                    UiAutomation ui = gesture ? null : automation();
                    return json(ws.act(ui, args[2], args[3], args[4], args[5], socket, () -> {
                        requireActionable(ws, false);
                        return ws.topActivity(runningTasks());
                    }, () -> clearVisibleTasks(ws), args.length == 7));
                }
                case "ai-open-url": {
                    if (args.length != 3 && !(args.length == 4 && "manual".equals(args[3]))) {
                        throw new IllegalArgumentException("Usage: ai-open-url WS URL");
                    }
                    return json(openUrl(workspace(args[1]), args[2], socket, args.length == 4));
                }
                case "ai-launch": {
                    if ((args.length != 3 && !(args.length == 4 && "manual".equals(args[3])))
                            || !launcherComponents().containsKey(args[2])) {
                        throw new SecurityException("Component is not an exported launcher activity");
                    }
                    Workspace ws = workspace(args[1]);
                    requireActionable(ws, true);
                    ws.prepareLaunch(args.length == 4);
                    return json(launch(ws, args[2], socket));
                }
                case "status":
                    if (args.length == 1) return json(statusAll());
                    if (args.length == 2) return json(statusOne(workspace(args[1])));
                    throw new IllegalArgumentException("Usage: status [human|ai]");
                case "apps":
                    requireUnlockedOwner();
                    if (args.length != 1) throw new IllegalArgumentException("Usage: apps");
                    return json(new JSONObject().put("apps", apps()));
                case "tasks":
                    requireLocalSession();
                    if (args.length != 1) throw new IllegalArgumentException("Usage: tasks");
                    return json(listTasks());
                case "task-focus":
                    if (args.length != 3) throw new IllegalArgumentException("Usage: task-focus WS TASK_ID");
                    return json(taskFocus(workspace(args[1]), args[2], socket));
                case "task-close":
                    if (args.length != 4) throw new IllegalArgumentException("Usage: task-close WS TASK_ID close|force");
                    return json(taskClose(workspace(args[1]), args[2], args[3], socket));
                case "task-clear":
                    if (args.length != 2) throw new IllegalArgumentException("Usage: task-clear WS");
                    return json(taskClear(workspace(args[1]), socket));
                case "launch-app": {
                    if (args.length != (agent ? 4 : 3)) throw new IllegalArgumentException("Usage: launch-app WS COMPONENT");
                    Workspace ws = workspace(args[1]);
                    requireActionable(ws, false);
                    if (!launcherComponents().containsKey(args[2])) {
                        throw new SecurityException("Component is not an exported launcher activity");
                    }
                    return json(launch(ws, args[2], agent ? socket : null, agent ? args[3] : null));
                }
                case "gesture": {
                    if (args.length != 4) throw new IllegalArgumentException("Usage: gesture WS GEOMETRY X,Y,X,Y,MS");
                    Workspace ws = workspace(args[1]);
                    requireActionable(ws, false);
                    String[] p = args[3].split(",", -1);
                    if (p.length != 5) throw new IllegalArgumentException("Invalid gesture");
                    ws.gesture(args[2], Integer.parseInt(p[0]), Integer.parseInt(p[1]),
                            Integer.parseInt(p[2]), Integer.parseInt(p[3]), Integer.parseInt(p[4]), socket);
                    return json(new JSONObject().put("injected", true));
                }
                case "pointer":
                case "scroll":
                case "key":
                    if (!agent && "key".equals(args[0]) && args.length == 3) {
                        Workspace ws = workspace(args[1]);
                        requireActionable(ws, false);
                        ws.key(args[2], 0, null);
                        return json(new JSONObject().put("injected", true));
                    }
                    return dispatchInput(args, socket, false);
                case "text":
                case "insert": {
                    boolean insert = "insert".equals(args[0]);
                    if (args.length != (insert || agent ? 4 : 3) || args[2].length() > 1000) {
                        throw new IllegalArgumentException("Invalid text");
                    }
                    Workspace ws = workspace(args[1]);
                    requireActionable(ws, false);
                    ws.setFocusedText(automation(), args[2], insert, args.length == 4 ? args[3] : null,
                            () -> { requireActionable(ws, false); requireConnected(socket); });
                    return json(new JSONObject().put("injected", true));
                }
                case "orient": {
                    if (args.length != (agent ? 4 : 3)) throw new IllegalArgumentException("Usage: orient WS portrait|landscape");
                    Workspace ws = workspace(args[1]);
                    requireActionable(ws, false);
                    ws.resize(args[2], agent ? args[3] : null, socket);
                    return json(statusOne(ws));
                }
                case "video-bitrate": {
                    if (args.length != 4) throw new IllegalArgumentException("Invalid rate request");
                    Workspace ws = workspace(args[1]);
                    requireActionable(ws, false);
                    requireConnected(socket);
                    boolean applied = ws.setVideoBitrate(args[2], Integer.parseInt(args[3]));
                    return json(new JSONObject().put("applied", applied));
                }
                case "video-sync": {
                    if (args.length != 2) throw new IllegalArgumentException("Usage: video-sync WS");
                    Workspace ws = workspace(args[1]);
                    requireActionable(ws, false);
                    ws.requestVideoSync();
                    return json(new JSONObject().put("requested", true));
                }
                case "launch": {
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
                    requireActionable(ws, false);
                    return json(launch(ws, component));
                }
                case "frame": {
                    Workspace ws = resolveOptionalWorkspace(args, 1, "Usage: frame [human|ai]");
                    requireActionable(ws, false);
                    byte[] png = ws.frame();
                    requireActionable(ws, false);
                    return png;
                }
                case "controls": {
                    Workspace ws = resolveOptionalWorkspace(args, 1, "Usage: controls [human|ai]");
                    requireActionable(ws, false);
                    JSONObject controls = ws.controls(automation());
                    requireActionable(ws, false);
                    return json(controls);
                }
                case "tap": {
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
                    requireActionable(ws, false);
                    ws.tap(x, y);
                    return json(new JSONObject()
                            .put("workspace_id", ws.id())
                            .put("display_id", ws.displayId())
                            .put("injected", true));
                }
                case "back": {
                    Workspace ws = resolveOptionalWorkspace(args, 1, "Usage: back [human|ai]");
                    requireActionable(ws, false);
                    ws.back();
                    return json(new JSONObject()
                            .put("workspace_id", ws.id())
                            .put("display_id", ws.displayId())
                            .put("injected", true));
                }
                case "mode": {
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
                    requireActionable(ws, false);
                    return json(ws.setCaptureMode(targetMode));
                }
                case "video-sample": {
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
                    requireActionable(ws, false);
                    byte[] h264 = ws.videoSample(durationMs, MAX_RESPONSE - 64 * 1024);
                    requireActionable(ws, false);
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
                            if (startupPanel.cancel()) panelRecoveries.incrementAndGet();
                            if (!touchGuard.disableGuard()) throw new IOException("Physical touch recovery unconfirmed");
                            return json(touchGuard.status());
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
                    boolean unattendedReleased = unattended.releaseLease();
                    if (wake.isHeld() || !unattendedReleased) throw new IOException("Wake lease release unconfirmed");
                    return json(new JSONObject().put("wake_lease_held", false));
                }
                default:
                    throw new IllegalArgumentException("Unknown command: " + args[0]);
            }
        }

        private JSONObject adbPackages(String query) throws Exception {
            if (query.length() > 128 || query.codePoints().anyMatch(Character::isISOControl)) {
                throw new IllegalArgumentException("Invalid package query");
            }
            record Installed(String pkg, String label, String version, boolean system) { }
            List<Installed> matches = new ArrayList<>();
            String filter = query.toLowerCase(Locale.ROOT);
            for (PackageInfo info : packages.getInstalledPackages(PackageManager.PackageInfoFlags.of(0))) {
                String pkg = info.packageName;
                ApplicationInfo appInfo = info.applicationInfo;
                String label = pkg;
                if (appInfo != null) {
                    try {
                        CharSequence value = appInfo.loadLabel(packages);
                        if (value != null) label = value.toString();
                    } catch (RuntimeException ignored) {
                        // A broken label resource must not hide the package.
                    }
                }
                if (!filter.isEmpty() && !pkg.toLowerCase(Locale.ROOT).contains(filter)
                        && !label.toLowerCase(Locale.ROOT).contains(filter)) continue;
                matches.add(new Installed(pkg, label.substring(0, Math.min(label.length(), 256)),
                        info.versionName == null ? "" : info.versionName,
                        appInfo != null && (appInfo.flags & ApplicationInfo.FLAG_SYSTEM) != 0));
            }
            matches.sort(Comparator.comparing(Installed::system)
                    .thenComparing(Installed::label, String.CASE_INSENSITIVE_ORDER).thenComparing(Installed::pkg));
            JSONArray result = new JSONArray();
            for (Installed item : matches.subList(0, Math.min(matches.size(), 200))) {
                result.put(new JSONObject().put("package_name", item.pkg()).put("label", item.label())
                        .put("version_name", item.version()).put("system", item.system()));
            }
            return new JSONObject().put("packages", result).put("total_matched", matches.size())
                    .put("truncated", matches.size() > 200);
        }

        private static boolean isProtectedPackage(String pkg) {
            return List.of("android", "com.android.systemui", "com.android.phone", "com.android.settings",
                    "com.android.shell", "com.android.launcher", "com.android.launcher3", "com.miui.home",
                    "com.android.networkstack", "com.android.wifi", "me.weishu.kernelsu", "com.rifsxd.ksunext",
                    "com.topjohnwu.magisk").contains(pkg) || pkg.startsWith("com.android.providers.")
                    || pkg.startsWith("com.android.internal.") || pkg.startsWith("com.android.server.");
        }

        private static void requireForceStopPackage(String pkg) {
            if (pkg == null || isProtectedPackage(pkg)) {
                throw new IllegalArgumentException("Protected system package cannot be force-stopped");
            }
            if (pkg.length() > 256 || !pkg.matches("^[A-Za-z][A-Za-z0-9_]*(\\.[A-Za-z][A-Za-z0-9_]*)+$")) {
                throw new IllegalArgumentException("Invalid package name");
            }
        }

        private JSONObject adbForceStop(Workspace ws, String pkg, LocalSocket socket) throws Exception {
            requireActionable(ws, false);
            requireForceStopPackage(pkg);
            requireConnected(socket);
            try {
                runCmd(new ProcessBuilder("/system/bin/cmd", "activity", "force-stop", "--user", "0", pkg),
                        socket, "Force-stop");
            } finally {
                ws.invalidateSnapshot();
            }
            return new JSONObject().put("workspace_id", ws.id()).put("package_name", pkg).put("stopped", true);
        }

        private static JSONObject adbDownloads() throws Exception {
            if (!Files.isDirectory(DOWNLOAD_DIR)) throw new IOException("Download directory unavailable");
            record Download(String name, long size, long modified) { }
            List<Download> files = new ArrayList<>();
            try (var entries = Files.list(DOWNLOAD_DIR)) {
                var iterator = entries.iterator();
                while (iterator.hasNext()) {
                    Path entry = iterator.next();
                    String name = entry.getFileName().toString();
                    if (name.startsWith(".") || Files.isSymbolicLink(entry)
                            || !Files.isRegularFile(entry, LinkOption.NOFOLLOW_LINKS)) continue;
                    BasicFileAttributes attrs = Files.readAttributes(entry, BasicFileAttributes.class,
                            LinkOption.NOFOLLOW_LINKS);
                    if (attrs.isRegularFile()) {
                        files.add(new Download(name, attrs.size(), attrs.lastModifiedTime().toMillis()));
                    }
                }
            }
            files.sort(Comparator.comparingLong(Download::modified).reversed());
            JSONArray result = new JSONArray();
            for (Download file : files.subList(0, Math.min(files.size(), 100))) {
                result.put(new JSONObject().put("name", file.name()).put("size_bytes", file.size())
                        .put("modified_ms", file.modified())
                        .put("is_apk", file.name().toLowerCase(Locale.ROOT).endsWith(".apk")));
            }
            return new JSONObject().put("directory", "/sdcard/Download").put("files", result)
                    .put("total", files.size()).put("truncated", files.size() > 100);
        }

        private static JSONObject adbInstallApk(String fileName, LocalSocket socket) throws Exception {
            if (fileName.isEmpty() || fileName.length() > 180 || fileName.contains("/") || fileName.contains("\\")
                    || fileName.contains("..") || fileName.codePoints().anyMatch(Character::isISOControl)
                    || !fileName.matches("^[A-Za-z0-9._()+\\-\u4e00-\u9fa5 ]{1,176}\\.[Aa][Pp][Kk]$")) {
                throw new IllegalArgumentException("Invalid APK filename");
            }
            try (ParcelFileDescriptor directory = openDownloads()) {
                Path target = Path.of("/proc/self/fd/" + directory.getFd()).resolve(fileName);
                if (Files.isSymbolicLink(target) || !Files.isRegularFile(target, LinkOption.NOFOLLOW_LINKS)) {
                    throw new IllegalArgumentException("Invalid APK file");
                }
                return installApkFile(target, fileName, socket);
            }
        }

        private static JSONObject installApkFile(Path target, String fileName, LocalSocket socket) throws Exception {
            // Check the size and stream from the same open file, even if the name is replaced.
            try (var apk = Files.newByteChannel(target, StandardOpenOption.READ, LinkOption.NOFOLLOW_LINKS)) {
                long size = apk.size();
                if (size <= 0 || size > 1024L * 1024L * 1024L) throw new IllegalArgumentException("Invalid APK size");
                requireConnected(socket);
                Process child = new ProcessBuilder("/system/bin/cmd", "package", "install", "-r", "-t",
                        "--user", "0", "-S", Long.toString(size)).redirectErrorStream(true).start();
                long deadline = SystemClock.elapsedRealtime() + 80000;
                FutureTask<Boolean> copy = new FutureTask<>(() -> {
                    try (var stdin = child.getOutputStream()) {
                        ByteBuffer buffer = ByteBuffer.allocate(64 * 1024);
                        long remaining = size;
                        while (remaining > 0) {
                            buffer.clear();
                            buffer.limit((int) Math.min(buffer.capacity(), remaining));
                            int count = apk.read(buffer);
                            if (count < 0 || !child.isAlive()) return false;
                            requireConnected(socket);
                            stdin.write(buffer.array(), 0, count);
                            remaining -= count;
                        }
                        return true;
                    }
                });
                FutureTask<String> output = new FutureTask<>(() -> {
                    try (InputStream stream = child.getInputStream()) {
                        byte[] bytes = stream.readNBytes(4096);
                        byte[] discard = new byte[4096];
                        while (stream.read(discard) != -1) { }
                        return decodeTail(bytes, 4096);
                    }
                });
                try {
                    Thread drain = new Thread(output, "abolt-apk-output");
                    drain.setDaemon(true);
                    drain.start();
                    Thread writer = new Thread(copy, "abolt-apk-input");
                    writer.setDaemon(true);
                    writer.start();
                    while (true) {
                        requireConnected(socket);
                        long remaining = deadline - SystemClock.elapsedRealtime();
                        if (remaining <= 0) throw new IOException("APK install timed out");
                        if (child.isAlive()) {
                            child.waitFor(Math.min(200, remaining), TimeUnit.MILLISECONDS);
                        } else if (output.isDone() && (child.exitValue() != 0 || copy.isDone())) {
                            break;
                        } else {
                            // A pipe can outlive cmd. Keep polling the request until I/O completes.
                            Thread.sleep(Math.min(20, remaining));
                        }
                    }
                    String out = output.get();
                    if (child.exitValue() != 0 || !out.contains("Success") || !copy.get()) {
                        throw new IOException("APK install failed: " + out.trim());
                    }
                    return new JSONObject().put("installed", true).put("file_name", fileName)
                            .put("size_bytes", size).put("output", out.trim());
                } finally {
                    if (child.isAlive()) child.destroyForcibly();
                    copy.cancel(true);
                    output.cancel(true);
                }
            }
        }

        private JSONObject adbClipboard(String[] args, LocalSocket socket) throws Exception {
            boolean get = args.length == 2 && "get".equals(args[1]);
            boolean set = args.length == 3 && "set".equals(args[1]);
            if (!get && !set) throw new IllegalArgumentException("Usage: adb-clipboard get | set TEXT");
            if (set && args[2].length() > 4000) throw new IllegalArgumentException("Clipboard text too long");
            if (Files.isSymbolicLink(MODULE_DIR)) throw new IOException("Unsafe module directory");
            requireConnected(socket);
            ProcessBuilder pb = new ProcessBuilder("/system/bin/app_process", "/system/bin",
                    "dev.abolt.bridge.Main", "clipboard-helper", get ? "get" : "set");
            pb.environment().put("CLASSPATH", MODULE_DIR.resolve("bin/core-bridge.jar").toString());
            Process child = pb.start();
            FutureTask<byte[]> stdoutTask = new FutureTask<>(() -> {
                try (InputStream in = child.getInputStream()) {
                    byte[] data = in.readNBytes(32768);
                    byte[] discard = new byte[4096];
                    while (in.read(discard) != -1) { }
                    return data;
                }
            });
            FutureTask<String> stderrTask = new FutureTask<>(() -> {
                try (InputStream err = child.getErrorStream()) {
                    byte[] data = err.readNBytes(4096);
                    byte[] discard = new byte[4096];
                    while (err.read(discard) != -1) { }
                    return decodeTail(data, 4096);
                }
            });
            try {
                Thread outThread = new Thread(stdoutTask, "abolt-clip-out");
                outThread.setDaemon(true);
                outThread.start();
                Thread errThread = new Thread(stderrTask, "abolt-clip-err");
                errThread.setDaemon(true);
                errThread.start();
                try (var stdin = child.getOutputStream()) {
                    if (set) stdin.write(args[2].getBytes(StandardCharsets.UTF_8));
                }
                long deadline = SystemClock.elapsedRealtime() + 6000;
                while (!child.waitFor(50, TimeUnit.MILLISECONDS)) {
                    requireConnected(socket);
                    if (SystemClock.elapsedRealtime() >= deadline) throw new IOException("Clipboard operation timed out");
                }
                byte[] outBytes = stdoutTask.get(1, TimeUnit.SECONDS);
                String errText = stderrTask.get(1, TimeUnit.SECONDS).trim();
                if (child.exitValue() != 0) {
                    throw new IOException("Clipboard service failed: " + (errText.isEmpty() ? "exit " + child.exitValue() : errText));
                }
                if (set) return new JSONObject().put("written", true).put("length", args[2].length());
                String raw = new String(outBytes, StandardCharsets.UTF_8);
                boolean truncated = raw.length() > 4000;
                String text = truncated ? raw.substring(0, 4000) : raw;
                return new JSONObject().put("text", text).put("length", text.length()).put("truncated", truncated);
            } finally {
                if (child.isAlive()) child.destroyForcibly();
                stdoutTask.cancel(true);
                stderrTask.cancel(true);
            }
        }

        private static boolean notificationsEnabled() {
            Path path = CONFIG_DIR.resolve("notifications-enabled");
            try {
                if (Files.notExists(CONFIG_DIR, LinkOption.NOFOLLOW_LINKS)) return true;
                if (!Files.isDirectory(CONFIG_DIR, LinkOption.NOFOLLOW_LINKS)) return false;
                if (Files.notExists(path, LinkOption.NOFOLLOW_LINKS)) return true;
                if (!adminFile(path)) return false;
                try (InputStream in = Files.newInputStream(path, LinkOption.NOFOLLOW_LINKS)) {
                    return !"0".equals(new String(in.readNBytes(128), StandardCharsets.UTF_8).trim());
                }
            } catch (NoSuchFileException missing) {
                return true;
            } catch (IOException | SecurityException unsafe) {
                return false;
            }
        }

        private static String notificationDump(LocalSocket socket) throws Exception {
            // Keep Android's redaction. Never inherit stderr or include dump data in an error.
            final int maxBytes = 4 << 20;
            long deadline = SystemClock.elapsedRealtime() + 5000;
            Process child = new ProcessBuilder("/system/bin/dumpsys", "notification", "--noredact")
                    .redirectError(ProcessBuilder.Redirect.to(new File("/dev/null"))).start();
            FutureTask<byte[]> output = new FutureTask<>(() -> {
                try (InputStream stream = child.getInputStream()) {
                    return stream.readNBytes(maxBytes + 1);
                }
            });
            try {
                startDaemon("abolt-notifications", output);
                child.getOutputStream().close();
                while (!child.waitFor(50, TimeUnit.MILLISECONDS)) {
                    requireConnected(socket);
                    if (SystemClock.elapsedRealtime() >= deadline) {
                        throw new IOException("Notification service timed out");
                    }
                    if (output.isDone() && output.get().length > maxBytes) {
                        throw new IOException("Notification response too large");
                    }
                }
                byte[] data = output.get(Math.max(0L, deadline - SystemClock.elapsedRealtime()), TimeUnit.MILLISECONDS);
                if (data.length > maxBytes) throw new IOException("Notification response too large");
                if (child.exitValue() != 0) throw new IOException("Notification service unavailable");
                return new String(data, StandardCharsets.UTF_8);
            } finally {
                if (child.isAlive()) child.destroyForcibly();
                output.cancel(true);
            }
        }

        private static final Pattern NOTIFICATION_PACKAGE = Pattern.compile("\\bpkg=([A-Za-z0-9_.]+)\\b");
        private static final Pattern NOTIFICATION_USER = Pattern.compile("\\b(?:userId=(-?\\d+)\\b|UserHandle\\{(-?\\d+)\\})");
        private static final Pattern NOTIFICATION_KEY = Pattern.compile("\\bkey=(\\S+?)(?::?\\s|\\)$|$)");
        private static final Pattern NOTIFICATION_WHEN = Pattern.compile("^when=(\\d{1,19})(?:/|$)");
        private static final Pattern NOTIFICATION_EXTRA = Pattern.compile(
                "^android\\.(title|text|subText|bigText)=[\\w.]+ (?:\\((.*)\\)|\\[length=(\\d+)\\])$");
        private static final Pattern NOTIFICATION_LINE = Pattern.compile("^\\[\\d+\\]\\s+(.+)$");
        private static final Pattern OTP_HINT = Pattern.compile(
                "验证码|校验码|动态码|口令|\\b(?:code|otp|pin|verify|verification|passcode)\\b",
                Pattern.CASE_INSENSITIVE);
        private static final Pattern OTP_DIGITS = Pattern.compile("(?<!\\d)(\\d{4,8})(?!\\d)");
        private static final String REDACTED = "[redacted]";

        private static String notificationString(String value) {
            if (value.length() <= 512) return value;
            return value.substring(0, Character.isHighSurrogate(value.charAt(511)) ? 511 : 512);
        }

        private static final class ActiveNotification {
            String pkg = "", key = "", title = "", text = "", subText = "", bigText = "";
            final List<String> lines = new ArrayList<>(6);
            long when;
            boolean owner, otherUser, ongoing, inLines, hasLines, publicVersion, sensitive;

            ActiveNotification(String header) {
                Matcher packageName = NOTIFICATION_PACKAGE.matcher(header);
                if (packageName.find()) pkg = packageName.group(1);
                Matcher itemKey = NOTIFICATION_KEY.matcher(header);
                if (itemKey.find()) key = itemKey.group(1);
                readUser(header);
                int flags = header.indexOf("flags=");
                ongoing = flags >= 0 && header.indexOf("ONGOING_EVENT", flags) >= 0;
            }

            private void readUser(String line) {
                Matcher user = NOTIFICATION_USER.matcher(line);
                while (user.find()) {
                    if ("0".equals(user.group(1)) || "0".equals(user.group(2))) owner = true;
                    else otherUser = true;
                }
            }

            void read(String line) {
                if ("mSensitiveContent=true".equals(line)) sensitive = true;
                if (line.startsWith("publicNotification=")) publicVersion = true;
                if (publicVersion) return;
                if (inLines) {
                    Matcher item = NOTIFICATION_LINE.matcher(line);
                    if (item.matches()) {
                        if (lines.size() < 6) lines.add(item.group(1));
                        return;
                    }
                    inLines = false;
                }
                if (line.startsWith("uid=") || line.startsWith("userId=") || line.startsWith("user=")) {
                    readUser(line);
                } else if (line.startsWith("key=")) {
                    key = line.substring(4);
                } else if (line.startsWith("flags=")) {
                    ongoing = line.contains("ONGOING_EVENT");
                } else if (line.startsWith("when=")) {
                    Matcher time = NOTIFICATION_WHEN.matcher(line);
                    if (time.find()) {
                        try { when = Long.parseLong(time.group(1)); }
                        catch (NumberFormatException invalid) { when = 0; }
                    }
                } else if (line.startsWith("android.textLines=CharSequence[]")) {
                    inLines = true;
                    hasLines = !line.endsWith("(0)");
                } else if (line.startsWith("android.")) {
                    Matcher extra = NOTIFICATION_EXTRA.matcher(line);
                    if (!extra.matches()) return;
                    String value = extra.group(2);
                    if (value == null) value = "0".equals(extra.group(3)) ? "" : REDACTED;
                    switch (extra.group(1)) {
                        case "title" -> title = value;
                        case "text" -> text = value;
                        case "subText" -> subText = value;
                        case "bigText" -> bigText = value;
                    }
                }
            }

            boolean matches(long now, int since, String query, String packageName) {
                if (!owner || otherUser || pkg.isEmpty()
                        || (!packageName.isEmpty() && !pkg.equals(packageName))) return false;
                if (when > 0 && now - when > since * 1000L && !(ongoing && since == 3600)) return false;
                if (hasLines && lines.isEmpty()) lines.add(REDACTED);
                if (title.isBlank() && text.isBlank() && bigText.isBlank() && lines.isEmpty()) return false;
                if (query.isEmpty()) return true;
                if (pkg.toLowerCase(Locale.ROOT).contains(query)) return true;
                for (String field : List.of(title, text, subText, bigText, String.join("\n", lines))) {
                    if (!REDACTED.equals(field) && field.toLowerCase(Locale.ROOT).contains(query)) return true;
                }
                return false;
            }

            private String extractCode() {
                String combined = title + "\n" + text + "\n" + bigText + "\n" + String.join("\n", lines);
                if (!OTP_HINT.matcher(combined).find()) return "";
                Matcher m = OTP_DIGITS.matcher(combined);
                return m.find() ? m.group(1) : "";
            }

            JSONObject toJSON() throws Exception {
                JSONArray items = new JSONArray();
                for (String line : lines) items.put(notificationString(line));
                JSONObject out = new JSONObject().put("key", notificationString(key)).put("package", notificationString(pkg))
                        .put("when_ms", when).put("ongoing", ongoing).put("title", notificationString(title))
                        .put("text", notificationString(text)).put("sub_text", notificationString(subText))
                        .put("big_text", notificationString(bigText)).put("lines", items);
                String code = extractCode();
                if (!code.isEmpty()) out.put("code", code);
                return out;
            }
        }

        private static JSONObject parseNotifications(String dump, long now, int since, String query,
                                                     String packageName, int limit) throws Exception {
            List<ActiveNotification> matches = new ArrayList<>();
            int sectionIndent = -1;
            ActiveNotification current = null;
            try (BufferedReader reader = new BufferedReader(new StringReader(dump))) {
                String raw;
                while ((raw = reader.readLine()) != null) {
                    String line = raw.trim();
                    if (line.isEmpty()) continue;
                    int indent = raw.indexOf(line);
                    if (sectionIndent < 0) {
                        if ("Notification List:".equals(line)) sectionIndent = indent;
                        continue;
                    }
                    // Other sections (including enqueued and snoozed notifications)
                    // can contain the same record headers. Only read the active list.
                    if (indent <= sectionIndent) break;
                    if (line.startsWith("NotificationRecord(")) {
                        if (current != null && current.matches(now, since, query, packageName)) matches.add(current);
                        current = new ActiveNotification(line);
                    } else if (current != null) {
                        current.read(line);
                    }
                }
            }
            if (current != null && current.matches(now, since, query, packageName)) matches.add(current);
            matches.sort(Comparator.comparingLong((ActiveNotification n) -> n.when).reversed());
            JSONArray items = new JSONArray();
            for (ActiveNotification item : matches.subList(0, Math.min(limit, matches.size()))) {
                items.put(item.toJSON());
            }
            return new JSONObject().put("enabled", true).put("count", items.length()).put("notifications", items);
        }

        private JSONObject notifications(String[] args, LocalSocket socket) throws Exception {
            if (!notificationsEnabled()) throw new IllegalStateException("notifications_disabled");
            if (args.length > 5) {
                throw new IllegalArgumentException("Usage: notifications [since_sec] [query] [package] [limit]");
            }
            int since = args.length > 1 && !args[1].isEmpty() ? adminInt(args[1], 1, 3600) : 300;
            String query = args.length > 2 ? args[2] : "";
            String pkg = args.length > 3 ? args[3] : "";
            int limit = args.length > 4 && !args[4].isEmpty() ? adminInt(args[4], 1, 50) : 20;
            if (query.codePointCount(0, query.length()) > 128 || query.codePoints().anyMatch(Character::isISOControl)) {
                throw new IllegalArgumentException("Invalid notification query");
            }
            if (!pkg.isEmpty() && (pkg.length() > 256 || !pkg.matches("^[A-Za-z][A-Za-z0-9_]*(\\.[A-Za-z][A-Za-z0-9_]*)+$"))) {
                throw new IllegalArgumentException("Invalid package name");
            }
            requireUnlockedOwner();
            String dump = notificationDump(socket);
            JSONObject result = parseNotifications(dump, System.currentTimeMillis(), since,
                    query.toLowerCase(Locale.ROOT), pkg, limit);
            requireUnlockedOwner();
            if (!notificationsEnabled()) throw new IllegalStateException("notifications_disabled");
            return result;
        }

        private static int adminInt(String value, int min, int max) {
            if (value.matches("[1-9][0-9]{0,3}")) {
                int number = Integer.parseInt(value);
                if (number >= min && number <= max) return number;
            }
            throw new IllegalArgumentException("Expected an integer from " + min + " to " + max);
        }

        private static void writeConfigFile(String name, String content) throws IOException {
            if (!name.matches("[a-z0-9.-]+") || name.contains("..") ||
                    !List.of("unattended", "startup-black", "lock-policy", "web-enabled", "web-revision",
                            "notifications-enabled").contains(name)) {
                throw new IllegalArgumentException("Invalid configuration name");
            }
            Path target = CONFIG_DIR.resolve(name);
            if (!Files.isDirectory(CONFIG_DIR, LinkOption.NOFOLLOW_LINKS) || Files.isSymbolicLink(target)) {
                throw new IOException("Unsafe configuration path");
            }
            Path tmp = Files.createTempFile(CONFIG_DIR, ".write.", "",
                    PosixFilePermissions.asFileAttribute(PosixFilePermissions.fromString("rw-------")));
            try {
                Files.writeString(tmp, content, StandardCharsets.UTF_8, StandardOpenOption.WRITE, LinkOption.NOFOLLOW_LINKS);
                Files.move(tmp, target, StandardCopyOption.ATOMIC_MOVE, StandardCopyOption.REPLACE_EXISTING);
            } finally {
                Files.deleteIfExists(tmp);
            }
        }

        private static boolean adminFile(Path path) {
            return (!path.startsWith(RUNTIME_DIR) || !Files.isSymbolicLink(MODULE_DIR))
                    && !Files.isSymbolicLink(path.getParent()) && !Files.isSymbolicLink(path)
                    && Files.isRegularFile(path, LinkOption.NOFOLLOW_LINKS);
        }

        private static String readSetting(Path path, String fallback) {
            try {
                if (!adminFile(path) || Files.size(path) > 128 * 1024) return fallback;
                String value = Files.readString(path, StandardCharsets.UTF_8).trim();
                return value.isEmpty() ? fallback : value;
            } catch (IOException | SecurityException e) {
                return fallback;
            }
        }

        private static Map<String, String> readSettings(Path path) {
            Map<String, String> fields = new LinkedHashMap<>();
            for (String line : readSetting(path, "").split("\\r?\\n")) {
                int eq = line.indexOf('=');
                if (eq > 0) fields.put(line.substring(0, eq), line.substring(eq + 1).trim());
            }
            return fields;
        }

        private static Object unsignedNumber(String value, Object fallback) {
            if (value != null && value.matches("[0-9]+")) {
                try { return Long.parseLong(value); } catch (NumberFormatException ignored) { }
            }
            return fallback;
        }

        private static long logBytes(Path path) {
            try {
                return adminFile(path) ? Files.size(path) : 0;
            } catch (IOException | SecurityException e) {
                return 0;
            }
        }

        private JSONObject adminInfo() throws Exception {
            Map<String, String> module = readSettings(MODULE_DIR.resolve("module.prop"));
            String version = module.getOrDefault("version", "");
            Map<String, String> state = readSettings(RUNTIME_DIR.resolve("supervisor.state"));
            JSONObject supervisor = new JSONObject();
            for (String key : List.of("boot_started_at", "bridge_restarts", "bridge_last_exit", "bridge_last_exit_at",
                    "web_restarts", "web_last_exit", "web_last_exit_at", "panel_recoveries", "last_log_rotate_at")) {
                supervisor.put(key, unsignedNumber(state.get(key), 0));
            }
            JSONObject logs = new JSONObject();
            for (String name : LOG_NAMES) {
                logs.put(name + "_bytes", logBytes(RUNTIME_DIR.resolve(name + ".log")));
            }
            // Copy only the requested fields from one system and workspace snapshot.
            JSONObject status = statusAll();
            return new JSONObject(status, new String[]{"bridge_version", "lock_policy", "unattended", "health",
                    "touch_guard", "wake_lease_held", "workspaces"})
                    .put("module_version", version.matches("[A-Za-z0-9._+-]+") ? version : "unknown")
                    .put("version_code", unsignedNumber(module.get("versionCode"), JSONObject.NULL))
                    .put("listen", readSetting(CONFIG_DIR.resolve("listen"), "127.0.0.1"))
                    .put("public_origin", readSetting(CONFIG_DIR.resolve("public-origin"), ""))
                    .put("notifications_enabled", notificationsEnabled())
                    .put("startup_black_configured", "1".equals(readSetting(CONFIG_DIR.resolve("startup-black"), "")) ? "on" : "off")
                    .put("startup_black_state", status.get("startup_black"))
                    .put("supervisor", supervisor)
                    .put("logs", logs);
        }

        private static void startPanelLease(int sec) throws IOException {
            if (Files.isSymbolicLink(MODULE_DIR) || Files.isSymbolicLink(RUNTIME_DIR)) {
                throw new IOException("Unsafe panel runtime directory");
            }
            Path log = RUNTIME_DIR.resolve("panel.log");
            File devNull = new File("/dev/null");
            File output = Files.isSymbolicLink(log) || (Files.exists(log) && !Files.isRegularFile(log))
                    ? devNull : log.toFile();
            new ProcessBuilder("/data/adb/ksu/bin/busybox", "nohup", "/system/bin/sh",
                    MODULE_DIR.resolve("bin/panel-lease.sh").toString(), Integer.toString(sec))
                    .redirectInput(devNull)
                    .redirectOutput(ProcessBuilder.Redirect.appendTo(output))
                    .redirectErrorStream(true)
                    .start();
        }

        // A byte limit may split a UTF-8 character. Skip incomplete sequences without expanding the result.
        private static String decodeTail(byte[] bytes, int limit) throws IOException {
            int start = Math.max(0, bytes.length - limit);
            return StandardCharsets.UTF_8.newDecoder().onMalformedInput(CodingErrorAction.IGNORE)
                    .decode(ByteBuffer.wrap(bytes, start, bytes.length - start)).toString();
        }

        private static String readLogs(String target, int lines) throws IOException {
            boolean all = "all".equals(target);
            ByteArrayOutputStream text = new ByteArrayOutputStream();
            for (String name : LOG_NAMES) {
                if (!all && !name.equals(target)) continue;
                Path file = RUNTIME_DIR.resolve(name + ".log");
                if (!adminFile(file)) continue;
                try (var channel = Files.newByteChannel(file, StandardOpenOption.READ, LinkOption.NOFOLLOW_LINKS)) {
                    // Even a single unterminated line can be larger than the whole response budget.
                    long size = channel.size();
                    int length = (int) Math.min(size, MAX_LOG_BYTES);
                    channel.position(size - length);
                    ByteBuffer buffer = ByteBuffer.allocate(length);
                    while (buffer.hasRemaining() && channel.read(buffer) > 0) { }
                    int end = buffer.position();
                    if (end == 0) continue;
                    byte[] data = buffer.array();
                    int start = data[end - 1] == '\n' ? end - 1 : end;
                    int remaining = lines;
                    while (start > 0) {
                        if (data[start - 1] == '\n' && --remaining == 0) break;
                        start--;
                    }
                    if (all) text.write(("=== " + name + ".log ===\n").getBytes(StandardCharsets.UTF_8));
                    text.write(data, start, end - start);
                    if (all && data[end - 1] != '\n') text.write('\n');
                }
            }
            return decodeTail(text.toByteArray(), MAX_LOG_BYTES);
        }

        private static String rotateLogs() throws Exception {
            Process child = new ProcessBuilder("/system/bin/sh", MODULE_DIR.resolve("service.sh").toString(), "--rotate-logs")
                    .redirectInput(new File("/dev/null")).redirectErrorStream(true).start();
            try {
                long deadline = SystemClock.elapsedRealtime() + 5000;
                FutureTask<String> output = new FutureTask<>(() -> {
                    try (InputStream stream = child.getInputStream()) {
                        byte[] bytes = stream.readNBytes(4096);
                        // Keep draining after the limit so the child cannot block on a full pipe.
                        byte[] discard = new byte[4096];
                        while (stream.read(discard) != -1) { }
                        return decodeTail(bytes, 4096);
                    }
                });
                Thread drain = new Thread(output, "abolt-rotate-logs");
                drain.setDaemon(true);
                drain.start();
                if (!child.waitFor(5, TimeUnit.SECONDS)) throw new IOException("Log rotation timed out");
                String out = output.get(Math.max(0, deadline - SystemClock.elapsedRealtime()), TimeUnit.MILLISECONDS);
                if (child.exitValue() != 0) {
                    throw new IOException("Log rotation failed (" + child.exitValue() + "): " + out.trim());
                }
                return out;
            } finally {
                if (child.isAlive()) child.destroyForcibly();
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

        private static int readBatteryValue(String name, int fallback) {
            try {
                return Integer.parseInt(Files.readString(Path.of("/sys/class/power_supply/battery", name)).trim());
            } catch (IOException | RuntimeException ignored) {
                return fallback;
            }
        }

        private static Object readRssKb() {
            try (var reader = Files.newBufferedReader(Path.of("/proc/self/status"))) {
                String line;
                while ((line = reader.readLine()) != null) {
                    if (line.startsWith("VmRSS:")) {
                        long kb = Long.parseLong(line.substring(6).trim().split("\\s+", 2)[0]);
                        return kb >= 0 ? kb : JSONObject.NULL;
                    }
                }
            } catch (IOException | RuntimeException ignored) { }
            return JSONObject.NULL;
        }

        private void sampleHealth() {
            int temp = -1000, level = -1, scale = -1;
            try {
                Intent battery = context.registerReceiver(null, new IntentFilter(Intent.ACTION_BATTERY_CHANGED));
                if (battery != null) {
                    temp = battery.getIntExtra(BatteryManager.EXTRA_TEMPERATURE, -1000);
                    level = battery.getIntExtra(BatteryManager.EXTRA_LEVEL, -1);
                    scale = battery.getIntExtra(BatteryManager.EXTRA_SCALE, -1);
                }
            } catch (RuntimeException ignored) { }
            if (temp <= -1000) temp = readBatteryValue("temp", -1000);
            int percent = scale > 0 && level >= 0 && level <= scale
                    ? (int) Math.round(level * 100.0 / scale) : readBatteryValue("capacity", -1);
            healthSample = new HealthSample(
                    temp > -1000 ? Math.round(temp) / 10.0 : JSONObject.NULL,
                    percent >= 0 && percent <= 100 ? percent : JSONObject.NULL,
                    readRssKb());
        }

        private JSONObject healthStatus() throws org.json.JSONException {
            HealthSample sample = healthSample;
            return new JSONObject()
                    .put("uptime_ms", Math.max(0L, SystemClock.elapsedRealtime() - startedAtMs))
                    .put("battery_temp_c", sample.temperature())
                    .put("battery_level", sample.level())
                    .put("rss_kb", sample.rssKb())
                    .put("panel_recoveries", panelRecoveries.get());
        }

        private JSONObject baseSystemStatus() throws Exception {
            Display primary = displays.getDisplay(Display.DEFAULT_DISPLAY);
            return new JSONObject()
                    .put("bridge_version", "p5.3")
                    .put("health", healthStatus())
                    .put("startup_black", startupPanel.state())
                    .put("unattended", unattended.status())
                    .put("lock_policy", allowSwipe ? "swipe" : "strict")
                    .put("workspace_access", isUnlockedOwner())
                    .put("primary_logical_display_state", primary == null ? JSONObject.NULL : primary.getState())
                    .put("interactive", power.isInteractive())
                    .put("user_id", user())
                    .put("credential_storage_unlocked", users.isUserUnlocked())
                    .put("keyguard_locked", keyguard.isKeyguardLocked())
                    .put("device_locked", keyguard.isDeviceLocked())
                    .put("wake_lease_held", wake.isHeld() || unattended.isHeld())
                    .put("panel_wake_held", wake.isHeld())
                    .put("touch_guard", touchGuard.status())
                    .put("emergency_keys", emergencyKeys.status());
        }

        private JSONObject statusAll() throws Exception {
            boolean unlocked = isUnlockedOwner();
            List<?> running = unlocked ? runningTasks() : null;
            JSONObject result = baseSystemStatus();
            JSONObject map = new JSONObject();
            for (Workspace ws : workspaces.values()) {
                String reason = workspaceUnavailableReason(ws);
                map.put(ws.id(), ws.status(running, unlocked, reason.isEmpty(), reason));
            }
            result.put("workspaces", map);
            return result;
        }

        private JSONObject statusOne(Workspace ws) throws Exception {
            boolean unlocked = isUnlockedOwner();
            List<?> running = unlocked ? runningTasks() : null;
            JSONObject result = baseSystemStatus();
            String reason = workspaceUnavailableReason(ws);
            JSONObject wsStatus = ws.status(running, unlocked, reason.isEmpty(), reason);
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
            return launch(ws, name, request, null);
        }

        // Serialize only competing launches of the same package. A slow
        // startup on one display must not stall a different app on the other.
        private final java.util.Set<String> launching = java.util.concurrent.ConcurrentHashMap.newKeySet();

        private JSONObject launch(Workspace ws, String name, LocalSocket request, String expected) throws Exception {
            if (!name.matches(COMPONENT)) throw new IllegalArgumentException("Use an explicit package/activity");
            ComponentName component = ComponentName.unflattenFromString(name);
            if (!launching.add(component.getPackageName())) throw new IOException("display_busy");
            try {
                return launchComponent(ws, component, request, expected);
            } finally {
                launching.remove(component.getPackageName());
            }
        }

        private static URI parseViewUri(String raw) {
            if (raw == null || raw.isEmpty() || raw.length() > 2048 || raw.codePoints().anyMatch(c ->
                    Character.isWhitespace(c) || Character.isSpaceChar(c) || Character.isISOControl(c))) {
                throw new IllegalArgumentException("Invalid URL");
            }
            try {
                return new URI(raw);
            } catch (URISyntaxException e) {
                throw new IllegalArgumentException("Invalid URL");
            }
        }

        private JSONObject openUrl(Workspace ws, String url, LocalSocket request, boolean allowManualLive) throws Exception {
            URI uri = parseViewUri(url);
            if (!("http".equals(uri.getScheme()) || "https".equals(uri.getScheme()))
                    || uri.getHost() == null || uri.getHost().isEmpty()) {
                throw new IllegalArgumentException("Invalid URL");
            }
            return startView(ws, url, "url", request, allowManualLive);
        }

        private JSONObject adbDeeplink(Workspace ws, String raw, LocalSocket socket, boolean allowManualLive) throws Exception {
            URI uri = parseViewUri(raw);
            String scheme = uri.getScheme();
            if (scheme == null || !scheme.matches("^[a-z][a-z0-9+.-]{1,31}$")
                    || List.of("file", "content", "javascript", "data", "android-app", "intent").contains(scheme)) {
                throw new IllegalArgumentException("Invalid deep link scheme");
            }
            String part = ("http".equals(scheme) || "https".equals(scheme)) ? uri.getHost() : uri.getSchemeSpecificPart();
            if (part == null || part.isEmpty()) throw new IllegalArgumentException("Invalid deep link URI");
            return startView(ws, raw, "uri", socket, allowManualLive);
        }

        private JSONObject startView(Workspace ws, String raw, String field, LocalSocket request, boolean allowManualLive) throws Exception {
            requireActionable(ws, true);
            ws.prepareLaunch(allowManualLive);
            int target = ws.liveDisplay();
            requireConnected(request);
            runStartActivity(new ProcessBuilder("/system/bin/cmd", "activity", "start-activity",
                    "--user", "0", "--display", Integer.toString(target), "-a", Intent.ACTION_VIEW,
                    "-d", raw), request);

            long deadline = SystemClock.elapsedRealtime() + 2500;
            String top;
            do {
                requireConnected(request);
                requireActionable(ws, false);
                top = ws.topActivity(runningTasks());
                long remaining = deadline - SystemClock.elapsedRealtime();
                if (top != null || remaining <= 0) break;
                SystemClock.sleep(Math.min(100, remaining));
            } while (SystemClock.elapsedRealtime() < deadline);
            return new JSONObject().put("workspace_id", ws.id()).put("display_id", target)
                    .put(field, raw).put("top_activity", top == null ? JSONObject.NULL : top);
        }

        private static void runStartActivity(ProcessBuilder command, LocalSocket request) throws Exception {
            runCmd(command, request, "Activity launch");
        }

        private static void runCmd(ProcessBuilder command, LocalSocket request, String operation) throws Exception {
            // Never inherit log file FDs into /system/bin/cmd: Binder transfers fds 0/1/2
            // to system_server, which SELinux denies writing to module system_file logs.
            File devNull = new File("/dev/null");
            Process child = command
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
                    if (SystemClock.elapsedRealtime() >= until) throw new IOException(operation + " timed out");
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
        }

        private JSONObject launchComponent(Workspace ws, ComponentName component,
                                           LocalSocket request, String expected) throws Exception {
            int target = ws.liveDisplay();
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
                if (expected != null) ws.requireLive(expected);
                requireActionable(ws, false);
                requireConnected(request);
            }
            runStartActivity(new ProcessBuilder("/system/bin/cmd", "activity", "start-activity",
                    "--user", "0", "--display", Integer.toString(target), "-a", Intent.ACTION_MAIN,
                    "-n", component.flattenToString()), request);
            long deadline = SystemClock.elapsedRealtime() + 3000;
            do {
                if (request != null) requireConnected(request);
                requireActionable(ws, false);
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
                            .put("component", component.flattenToShortString())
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
            healthSampler.shutdownNow();
            if (hadStartupPanel) StartupPanel.power("power-reset");
            unattended.close();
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
