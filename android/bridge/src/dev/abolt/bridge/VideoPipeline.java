package dev.abolt.bridge;

import android.media.MediaCodec;
import android.media.MediaCodecInfo;
import android.media.MediaFormat;
import android.os.Bundle;
import android.os.SystemClock;
import android.view.Surface;

import org.json.JSONObject;

import java.io.ByteArrayOutputStream;
import java.io.IOException;
import java.nio.ByteBuffer;
import java.util.ArrayDeque;

/**
 * Per-workspace H.264 hardware encoder bound to a VirtualDisplay input Surface.
 * Instantiated only while a workspace is in video mode so still mode keeps zero encoder overhead.
 */
final class VideoPipeline implements AutoCloseable {
    private static final String MIME = MediaFormat.MIMETYPE_VIDEO_AVC;
    record Settings(int size, int fps, int bitrate, String latency) {
        static final Settings DEFAULT = new Settings(720, 30, 2_000_000, "stable");

        Settings {
            if ((size != 540 && size != 720 && size != 1080 && size != 1440)
                    || (fps != 30 && fps != 60 && fps != 90 && fps != 120)
                    || !java.util.List.of("stable", "low", "ultra").contains(latency)
                    || bitrate < 500_000 || bitrate > 30_000_000 || bitrate % 500_000 != 0) {
                throw new IllegalArgumentException("Invalid video settings");
            }
        }

        int longEdge() { return size * 16 / 9; }
        int dpi() { return size * 280 / 720; }

        int level() {
            if (size == 1440) {
                if (fps >= 90) return MediaCodecInfo.CodecProfileLevel.AVCLevel52;
                return fps == 60 ? MediaCodecInfo.CodecProfileLevel.AVCLevel51
                        : MediaCodecInfo.CodecProfileLevel.AVCLevel5;
            }
            if (size == 1080) {
                if (fps >= 90) return MediaCodecInfo.CodecProfileLevel.AVCLevel51;
                return fps == 60 ? MediaCodecInfo.CodecProfileLevel.AVCLevel42
                        : MediaCodecInfo.CodecProfileLevel.AVCLevel4;
            }
            if (fps >= 90) {
                return size == 720 ? MediaCodecInfo.CodecProfileLevel.AVCLevel42
                        : MediaCodecInfo.CodecProfileLevel.AVCLevel4;
            }
            return fps == 60 ? MediaCodecInfo.CodecProfileLevel.AVCLevel32
                    : MediaCodecInfo.CodecProfileLevel.AVCLevel31;
        }
    }

    private static final int I_FRAME_INTERVAL_SEC = 1;
    // Repeat the last surface buffer after 100 ms so static pages still emit keyframes smoothly.
    private static final long REPEAT_FRAME_AFTER_US = 100_000L;

    private final String workspaceId;
    private final Settings settings;
    private final MediaCodec codec;
    private final Surface inputSurface;
    private final String codecName;
    private final long startedElapsed;
    private final Thread drainThread;

    private final Object stateLock = new Object();
    private volatile boolean closed;
    private byte[] codecConfig;
    private byte[] latestKeyFrame;
    private long latestKeyTimeUs;
    private long latestKeyNumber;
    private long framesEncoded;
    private long keyframesEncoded;
    private long syncFrameRequests;
    private long bytesEncoded;
    private int targetBitrate;
    private int bitrateUpdates;
    private boolean bitrateRejected;
    private long firstFrameElapsed = -1;
    private long lastFrameElapsed = -1;
    private String lastError;

    private SampleCollector activeCollector;
    private LiveReader liveReader;
    private long lastSync, frameInterval, maxFrameInterval, lastWriteUs, maxWriteUs;
    private long pendingSyncStartElapsed = -1;
    private long lastIdrRecoveryMs = -1;
    private long cachedKeyResends;
    private boolean realtimeHint;

    VideoPipeline(String workspaceId, int width, int height, Settings settings) throws IOException {
        this.workspaceId = workspaceId;
        this.settings = settings;
        this.targetBitrate = settings.bitrate();
        this.startedElapsed = SystemClock.elapsedRealtime();

        MediaFormat format = MediaFormat.createVideoFormat(MIME, width, height);
        format.setInteger(MediaFormat.KEY_COLOR_FORMAT, MediaCodecInfo.CodecCapabilities.COLOR_FormatSurface);
        format.setInteger(MediaFormat.KEY_BIT_RATE, settings.bitrate());
        format.setInteger(MediaFormat.KEY_FRAME_RATE, settings.fps());
        // Limit Surface input before encoding. Discarding interframes later would break the GOP.
        format.setFloat(MediaFormat.KEY_MAX_FPS_TO_ENCODER, settings.fps());
        format.setInteger(MediaFormat.KEY_I_FRAME_INTERVAL, I_FRAME_INTERVAL_SEC);
        format.setLong(MediaFormat.KEY_REPEAT_PREVIOUS_FRAME_AFTER, REPEAT_FRAME_AFTER_US);
        format.setInteger(MediaFormat.KEY_PRIORITY, 0);
        format.setInteger(MediaFormat.KEY_PROFILE, MediaCodecInfo.CodecProfileLevel.AVCProfileConstrainedBaseline);
        format.setInteger(MediaFormat.KEY_LEVEL, settings.level());

        MediaCodec created = MediaCodec.createEncoderByType(MIME);
        Surface surface = null;
        try {
            if (!"stable".equals(settings.latency())) {
                // Encoder latency is a hint in frames. Some vendor codecs reject it.
                format.setInteger(MediaFormat.KEY_LATENCY, 0);
                format.setInteger(MediaFormat.KEY_MAX_B_FRAMES, 0);
                realtimeHint = true;
            }
            boolean canOmitLevel = settings.size() >= 1440 || settings.fps() >= 90;
            while (true) {
                try {
                    created.configure(format, null, null, MediaCodec.CONFIGURE_FLAG_ENCODE);
                    break;
                } catch (RuntimeException rejected) {
                    if (realtimeHint) {
                        created.reset();
                        format.removeKey(MediaFormat.KEY_LATENCY);
                        format.removeKey(MediaFormat.KEY_MAX_B_FRAMES);
                        realtimeHint = false;
                    } else if (canOmitLevel) {
                        created.reset();
                        format.removeKey(MediaFormat.KEY_LEVEL);
                        canOmitLevel = false;
                    } else {
                        throw rejected;
                    }
                }
            }
            surface = created.createInputSurface();
            created.start();
        } catch (Exception e) {
            if (surface != null) {
                try { surface.release(); } catch (Exception ignored) { }
            }
            try { created.release(); } catch (Exception ignored) { }
            if (e instanceof IOException) throw (IOException) e;
            throw new IOException("Could not start H.264 encoder: " + e.getMessage(), e);
        }

        this.codec = created;
        this.inputSurface = surface;
        this.codecName = created.getName();
        this.drainThread = new Thread(this::drainLoop, "abolt-video-" + workspaceId);
        this.drainThread.setDaemon(true);
        this.drainThread.start();
    }

    Surface inputSurface() {
        return inputSurface;
    }

    String codecName() {
        return codecName;
    }

    // Called under Workspace.modeLock so the encoder cannot be replaced mid-change.
    boolean setTargetBitrate(int bps) throws IOException {
        if (bps < 500_000 || bps > settings.bitrate()) throw new IllegalArgumentException("Invalid target bitrate");
        synchronized (stateLock) {
            if (closed || liveReader == null) throw new IOException("Video reader closed");
            if (bitrateRejected) return false;
            if (bps == targetBitrate) return true;
        }
        Bundle params = new Bundle();
        params.putInt(MediaCodec.PARAMETER_KEY_VIDEO_BITRATE, bps);
        try {
            codec.setParameters(params);
        } catch (RuntimeException unsupported) {
            // Keep the last working rate; never interrupt a drag by restarting the encoder.
            synchronized (stateLock) { bitrateRejected = true; }
            return false;
        }
        synchronized (stateLock) {
            targetBitrate = bps;
            bitrateUpdates++;
        }
        return true;
    }

    void requestSyncFrame() {
        requestSyncFrame(false);
    }

    void requestSyncFrame(boolean force) {
        synchronized (stateLock) {
            long now = SystemClock.elapsedRealtime();
            long cooldown = force ? 100 : 200;
            if (closed || (lastSync != 0 && now - lastSync < cooldown)) return;
            lastSync = now;
            syncFrameRequests++;
            if (pendingSyncStartElapsed < 0) pendingSyncStartElapsed = now;
        }
        try {
            Bundle params = new Bundle();
            params.putInt(MediaCodec.PARAMETER_KEY_REQUEST_SYNC_FRAME, 0);
            codec.setParameters(params);
        } catch (Exception ignored) {
        }
    }

    void requestLiveSync() {
        synchronized (stateLock) {
            if (closed || liveReader == null) return;
            // A static surface can reuse its last IDR only until a newer frame arrives.
            if (latestKeyFrame != null && codecConfig != null && latestKeyNumber == framesEncoded
                    && liveReader.queue.isEmpty()) {
                liveReader.push(latestKeyTimeUs, latestKeyFrame, true, codecConfig);
                cachedKeyResends++;
                lastIdrRecoveryMs = 0;
                pendingSyncStartElapsed = -1;
                stateLock.notifyAll();
                return;
            }
        }
        requestSyncFrame(true);
    }

    boolean awaitFirstFrame(long timeoutMs) {
        long deadline = SystemClock.elapsedRealtime() + timeoutMs;
        synchronized (stateLock) {
            while (!closed && lastError == null && framesEncoded == 0) {
                long remain = deadline - SystemClock.elapsedRealtime();
                if (remain <= 0) break;
                try {
                    stateLock.wait(remain);
                } catch (InterruptedException e) {
                    Thread.currentThread().interrupt();
                    break;
                }
            }
            return framesEncoded > 0;
        }
    }

    long frameCount() {
        synchronized (stateLock) {
            return framesEncoded;
        }
    }

    record AccessUnit(long timeUs, byte[] data, byte[] config, long queuedNs) {
        int size() { return data.length + (config == null ? 0 : config.length); }
    }

    void wroteFrame(long elapsedNs) {
        synchronized (stateLock) {
            lastWriteUs = elapsedNs / 1000;
            maxWriteUs = Math.max(maxWriteUs, lastWriteUs);
        }
    }

    LiveReader openLiveReader() throws IOException {
        boolean needInitialKey;
        synchronized (stateLock) {
            if (lastError != null) throw new IOException(lastError);
            if (closed || liveReader != null) throw new IOException("Video already has a live reader");
            liveReader = new LiveReader();
            if (codecConfig != null && latestKeyFrame != null && latestKeyNumber == framesEncoded) {
                liveReader.push(latestKeyTimeUs, latestKeyFrame, true, codecConfig);
                needInitialKey = false;
            } else {
                needInitialKey = true;
            }
        }
        if (needInitialKey) requestSyncFrame(true);
        synchronized (stateLock) { return liveReader; }
    }

    final class LiveReader implements AutoCloseable {
        // Low-latency profiles also bound the age of queued frames.
        private final int limit = switch (settings.latency()) {
            case "ultra" -> settings.fps() >= 90 ? 5 : settings.fps() == 60 ? 3 : 2;
            case "low" -> settings.fps() >= 90 ? 8 : settings.fps() == 60 ? 5 : 3;
            default -> settings.fps() >= 90 ? 12 : settings.fps() == 60 ? 8 : 4;
        };
        private final long maxAgeNs = switch (settings.latency()) {
            case "ultra" -> 45_000_000L;
            case "low" -> 80_000_000L;
            default -> Long.MAX_VALUE;
        };
        private long expired, discarded, lastQueueUs, maxQueueUs;
        private final ArrayDeque<AccessUnit> queue = new ArrayDeque<>(limit);
        private int peak;
        private long overflows;
        private boolean needsKey = true;

        AccessUnit next() throws IOException, InterruptedException {
            long until = SystemClock.elapsedRealtime() + 150;
            synchronized (stateLock) {
                while (!closed && liveReader == this && lastError == null && queue.isEmpty()) {
                    long remain = until - SystemClock.elapsedRealtime();
                    if (remain <= 0) return null;
                    stateLock.wait(remain);
                }
                if (closed || liveReader != this || lastError != null) {
                    throw new IOException(lastError == null ? "Video reader closed" : lastError);
                }
                AccessUnit next = queue.remove();
                lastQueueUs = (System.nanoTime() - next.queuedNs()) / 1000;
                maxQueueUs = Math.max(lastQueueUs, maxQueueUs);
                return next;
            }
        }

        private void enqueue(AccessUnit unit) {
            queue.add(unit);
            peak = Math.max(peak, queue.size());
        }

        // Returns true exactly when losing interframes requires a fresh IDR.
        private boolean push(long timeUs, byte[] data, boolean key, byte[] config) {
            long now = System.nanoTime();
            boolean overflow = queue.size() >= limit;
            boolean old = !queue.isEmpty() && now - queue.peek().queuedNs() >= maxAgeNs;
            if (overflow || old) {
                if (overflow) overflows++;
                else expired++;
                // Retain the newest decodable suffix if it fits the budget.
                // Otherwise discard the whole chain and wait for a fresh IDR.
                do {
                    queue.remove();
                    discarded++;
                } while (!queue.isEmpty() && (key || queue.peek().config() == null
                        || now - queue.peek().queuedNs() >= maxAgeNs));
                needsKey = queue.isEmpty();
            }
            if (key && config != null) {
                needsKey = false;
                enqueue(new AccessUnit(timeUs, data, config, now));
            } else if (!needsKey) {
                enqueue(new AccessUnit(timeUs, data, null, now));
            } else {
                discarded++;
            }
            return needsKey;
        }

        @Override public void close() {
            synchronized (stateLock) {
                if (liveReader == this) liveReader = null;
                queue.clear();
                stateLock.notifyAll();
            }
        }
    }

    byte[] sample(int durationMs, int maxBytes) throws IOException {
        if (closed) throw new IllegalStateException("Video pipeline is closed");
        SampleCollector collector = new SampleCollector(maxBytes);
        synchronized (stateLock) {
            if (activeCollector != null) {
                throw new IllegalStateException("Another video sample is already in progress on " + workspaceId);
            }
            activeCollector = collector;
        }
        try {
            requestSyncFrame();
            long deadline = SystemClock.elapsedRealtime() + durationMs;
            synchronized (stateLock) {
                while (!closed && !collector.full) {
                    long remain = deadline - SystemClock.elapsedRealtime();
                    if (remain <= 0) break;
                    try {
                        stateLock.wait(Math.min(remain, 100));
                    } catch (InterruptedException e) {
                        Thread.currentThread().interrupt();
                        break;
                    }
                }
                if (collector.bytes.size() == 0) {
                    if (latestKeyFrame != null && latestKeyFrame.length > 0) {
                        ByteArrayOutputStream fallback = new ByteArrayOutputStream();
                        if (codecConfig != null && codecConfig.length > 0) {
                            fallback.write(codecConfig, 0, codecConfig.length);
                        }
                        fallback.write(latestKeyFrame, 0, latestKeyFrame.length);
                        return fallback.toByteArray();
                    }
                    String err = lastError != null ? lastError : "No H.264 frames received during sample window";
                    throw new IOException(err);
                }
                return collector.bytes.toByteArray();
            }
        } finally {
            synchronized (stateLock) {
                if (activeCollector == collector) activeCollector = null;
            }
        }
    }

    JSONObject stats() throws Exception {
        synchronized (stateLock) {
            JSONObject obj = new JSONObject()
                    .put("codec_name", codecName)
                    .put("bitrate", settings.bitrate())
                    .put("target_bitrate", targetBitrate)
                    .put("bitrate_updates", bitrateUpdates)
                    .put("bitrate_rejected", bitrateRejected)
                    .put("fps", settings.fps())
                    .put("latency", settings.latency())
                    .put("encoder_hint", realtimeHint)
                    .put("frame_interval_ms", frameInterval)
                    .put("max_frame_interval_ms", maxFrameInterval)
                    .put("idr_recovery_ms", lastIdrRecoveryMs < 0 ? JSONObject.NULL : lastIdrRecoveryMs)
                    .put("cached_key_resends", cachedKeyResends)
                    .put("socket_write_us", lastWriteUs)
                    .put("socket_write_peak_us", maxWriteUs)
                    .put("elapsed_ms", SystemClock.elapsedRealtime() - startedElapsed)
                    .put("frames_encoded", framesEncoded)
                    .put("keyframes_encoded", keyframesEncoded)
                    .put("sync_frame_requests", syncFrameRequests)
                    .put("bytes_encoded", bytesEncoded)
                    .put("has_codec_config", codecConfig != null && codecConfig.length > 0)
                    .put("first_frame_ms", firstFrameElapsed < 0 ? JSONObject.NULL : firstFrameElapsed - startedElapsed)
                    .put("last_frame_age_ms", lastFrameElapsed < 0 ? JSONObject.NULL
                            : SystemClock.elapsedRealtime() - lastFrameElapsed);
            if (liveReader != null) {
                obj.put("queue_depth", liveReader.queue.size())
                        .put("queue_capacity", liveReader.limit)
                        .put("queue_peak", liveReader.peak)
                        .put("queue_overflows", liveReader.overflows)
                        .put("queue_expirations", liveReader.expired)
                        .put("queue_drops", liveReader.discarded)
                        .put("queue_wait_us", liveReader.lastQueueUs)
                        .put("queue_wait_peak_us", liveReader.maxQueueUs);
            }
            if (lastError != null) obj.put("last_error", lastError);
            return obj;
        }
    }

    private void drainLoop() {
        MediaCodec.BufferInfo info = new MediaCodec.BufferInfo();
        while (!closed) {
            try {
                int index = codec.dequeueOutputBuffer(info, 50_000);
                if (index == MediaCodec.INFO_TRY_AGAIN_LATER) continue;
                if (index == MediaCodec.INFO_OUTPUT_FORMAT_CHANGED) continue;
                if (index < 0) continue;
                try {
                    ByteBuffer out = codec.getOutputBuffer(index);
                    if (out != null && info.size > 0) {
                        byte[] data = new byte[info.size];
                        out.position(info.offset);
                        out.limit(info.offset + info.size);
                        out.get(data);
                        onPacket(data, info.flags, info.presentationTimeUs);
                    }
                } finally {
                    codec.releaseOutputBuffer(index, false);
                }
            } catch (Exception e) {
                if (closed) break;
                synchronized (stateLock) {
                    lastError = e.getClass().getSimpleName() + ": " + e.getMessage();
                    stateLock.notifyAll();
                }
                System.err.printf("abolt video[%s] drain error: %s%n", workspaceId, e.getMessage());
                break;
            }
        }
    }

    private void onPacket(byte[] data, int flags, long timeUs) {
        boolean isConfig = (flags & MediaCodec.BUFFER_FLAG_CODEC_CONFIG) != 0;
        boolean isKey = (flags & MediaCodec.BUFFER_FLAG_KEY_FRAME) != 0;
        long now = SystemClock.elapsedRealtime();
        boolean resync;
        synchronized (stateLock) {
            if (isConfig) {
                codecConfig = data;
                return;
            }
            framesEncoded++;
            bytesEncoded += data.length;
            if (isKey) {
                keyframesEncoded++;
                latestKeyFrame = data;
                latestKeyTimeUs = timeUs;
                latestKeyNumber = framesEncoded;
                if (pendingSyncStartElapsed >= 0) {
                    lastIdrRecoveryMs = Math.max(0L, now - pendingSyncStartElapsed);
                    pendingSyncStartElapsed = -1;
                }
            }
            if (firstFrameElapsed < 0) firstFrameElapsed = now;
            if (lastFrameElapsed >= 0) {
                frameInterval = now - lastFrameElapsed;
                if (frameInterval > maxFrameInterval) maxFrameInterval = frameInterval;
            }
            lastFrameElapsed = now;
            if (activeCollector != null) {
                activeCollector.accept(data, isKey, codecConfig);
            }
            resync = liveReader != null && liveReader.push(timeUs, data, isKey, codecConfig);
            stateLock.notifyAll();
        }
        if (resync) requestSyncFrame(true);
    }

    @Override
    public void close() {
        if (closed) return;
        closed = true;
        synchronized (stateLock) {
            stateLock.notifyAll();
        }
        try {
            codec.signalEndOfInputStream();
        } catch (Exception ignored) {
        }
        try {
            drainThread.join(1000);
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
        }
        try {
            codec.stop();
        } catch (Exception ignored) {
        }
        try {
            codec.release();
        } catch (Exception ignored) {
        }
        try {
            inputSurface.release();
        } catch (Exception ignored) {
        }
    }

    private static final class SampleCollector {
        private final int maxBytes;
        final ByteArrayOutputStream bytes = new ByteArrayOutputStream();
        boolean started;
        boolean full;

        SampleCollector(int maxBytes) {
            this.maxBytes = maxBytes;
        }

        void accept(byte[] frame, boolean isKey, byte[] config) {
            if (full) return;
            if (!started) {
                if (!isKey) return;
                if (config != null && config.length > 0) {
                    if (config.length + frame.length > maxBytes) {
                        full = true;
                        return;
                    }
                    bytes.write(config, 0, config.length);
                }
                started = true;
            }
            if (bytes.size() + frame.length > maxBytes) {
                full = true;
                return;
            }
            bytes.write(frame, 0, frame.length);
        }
    }
}
